package hooks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// A Cilium value k4all changes (the ClusterConfig, componentOverrides.cilium)
// rewrites kube-system/cilium-config, not the DaemonSet's pod template: k4all
// does not roll the agents (rollOutCiliumPods off, BuildCiliumValues). Each
// agent takes the new configuration at its next restart, which can be days
// later, and a wrong value stays hidden until then (k4all-operator#52). The
// hook says so: after an apply that changed the ConfigMap's data it records
// when, and while an agent started before that runs, the component's message
// says how many. cilium-operator reads the same ConfigMap at its start, and
// registers the CRDs a setting needs (gatewayAPI: the Envoy configs): an
// agent restarted before it waits for them, and gives up (k4all-operator
// #97). The advice restarts the operator first. The release reconciler
// watches the agents' pods (CiliumAgentChange), so the message goes once
// they run the new configuration.
const (
	// ciliumConfigHashAnnotation on cilium-config is the hash of its data the
	// operator last saw after an apply.
	ciliumConfigHashAnnotation = "k4all.magesgate.com/config-hash"
	// ciliumConfigChangedAtAnnotation is when an apply last changed that
	// data (RFC 3339, UTC).
	ciliumConfigChangedAtAnnotation = "k4all.magesgate.com/config-changed-at"

	// ciliumAgentLabel and ciliumAgentContainer select the agents: the pods
	// of DaemonSet cilium, the container that reads the configuration.
	ciliumAgentLabel     = "k8s-app"
	ciliumAgentContainer = "cilium-agent"

	ciliumConfigChangedReason = "CiliumConfigChanged"
	ciliumApplyAction         = "ApplyComponent"
)

// ciliumSettings are the Cilium Helm values k4all sets from fields of its
// own in the ClusterConfig (BuildCiliumValues).
var ciliumSettings = map[string]string{
	"l2announcements.enabled": "networking.cni.cilium.l2announcements",
	"hubble.relay.enabled":    "networking.cni.cilium.hubble",
	"hubble.ui.enabled":       "networking.cni.cilium.hubble",
	"gatewayAPI.enabled":      "networking.cni.cilium.gatewayAPI",
	"devices":                 "networking.cni.cilium.additionalDevices",
}

// ValuesSetting implements ValuesSettings.
func (h *CiliumHook) ValuesSetting(path string) string {
	return ciliumSettings[path]
}

func (h *CiliumHook) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// ciliumConfig is the component's cilium-config; nil when there is none.
func (h *CiliumHook) ciliumConfig(ctx context.Context, spec k4allv1alpha1.ComponentSpec) (*corev1.ConfigMap, error) {
	cm := &corev1.ConfigMap{}
	err := h.client.Get(ctx, types.NamespacedName{Namespace: ciliumNamespaceOf(spec), Name: ciliumConfigName}, cm)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s/%s: %w", ciliumNamespaceOf(spec), ciliumConfigName, err)
	}
	return cm, nil
}

func ciliumNamespaceOf(spec k4allv1alpha1.ComponentSpec) string {
	if spec.Namespace != "" {
		return spec.Namespace
	}
	return ciliumNamespace
}

// configHash is the hash of a ConfigMap's data.
func configHash(data map[string]string) string {
	raw, _ := json.Marshal(data) // map keys sorted
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// PostInstall records, after an apply, whether it changed cilium-config's
// data: a hash other than the one recorded, or, on a ConfigMap no operator
// annotated yet, other than the one before the apply. A change is recorded
// with its time and an Event; a ConfigMap seen for the first time without a
// change gets its hash only.
func (h *CiliumHook) PostInstall(ctx context.Context, spec k4allv1alpha1.ComponentSpec, _ k4allv1alpha1.ClusterConfigSpec) error {
	before := h.preApply
	h.preApply = ""
	cm, err := h.ciliumConfig(ctx, spec)
	if err != nil || cm == nil {
		return err
	}
	sum := configHash(cm.Data)
	recorded := cm.Annotations[ciliumConfigHashAnnotation]
	if recorded == sum {
		return nil
	}
	annotations := map[string]interface{}{ciliumConfigHashAnnotation: sum}
	changed := recorded != "" || (before != "" && before != sum)
	var changedAt time.Time
	if changed {
		changedAt = h.clock().UTC().Truncate(time.Second)
		annotations[ciliumConfigChangedAtAnnotation] = changedAt.Format(time.RFC3339)
	}
	patch, err := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{"annotations": annotations}})
	if err != nil {
		return err
	}
	if err := h.client.Patch(ctx, cm, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("record the hash of %s/%s: %w", cm.Namespace, cm.Name, err)
	}
	if !changed {
		return nil
	}
	note := fmt.Sprintf("%s/%s changed", cm.Namespace, cm.Name)
	if stale, total, err := h.staleAgents(ctx, spec, changedAt); err == nil && stale > 0 {
		note += ": " + staleAgentsMessage(stale, total, changedAt, ciliumNamespaceOf(spec))
	}
	h.log.Info("cilium-config changed: the agents take it at their next restart", "configMap", cm.Namespace+"/"+cm.Name,
		"changedAt", changedAt.Format(time.RFC3339))
	if h.recorder != nil {
		h.recorder.Eventf(cm, nil, corev1.EventTypeNormal, ciliumConfigChangedReason, ciliumApplyAction, "%s", note)
	}
	return nil
}

// Sync implements Syncer: while an agent started before the last change of
// cilium-config, the component waits for the agents' restart, and its
// message says how many run the configuration from before. The component
// stays Installed (Waiting).
func (h *CiliumHook) Sync(ctx context.Context, spec k4allv1alpha1.ComponentSpec, _ k4allv1alpha1.ClusterConfigSpec) (time.Duration, error) {
	cm, err := h.ciliumConfig(ctx, spec)
	if err != nil || cm == nil {
		return 0, err
	}
	at, ok := cm.Annotations[ciliumConfigChangedAtAnnotation]
	if !ok {
		return 0, nil
	}
	changedAt, err := time.Parse(time.RFC3339, at)
	if err != nil {
		h.log.Info("cannot read when cilium-config changed", "annotation", ciliumConfigChangedAtAnnotation, "value", at)
		return 0, nil
	}
	stale, total, err := h.staleAgents(ctx, spec, changedAt)
	if err != nil {
		return 0, err
	}
	if stale == 0 {
		return 0, nil
	}
	return 0, Waiting{Reason: staleAgentsMessage(stale, total, changedAt, ciliumNamespaceOf(spec))}
}

// staleAgents counts the Cilium agents, and those whose agent container
// started before changedAt: they run the configuration from before. An
// agent not running yet takes the new one when it starts.
func (h *CiliumHook) staleAgents(ctx context.Context, spec k4allv1alpha1.ComponentSpec, changedAt time.Time) (stale, total int, err error) {
	pods := &corev1.PodList{}
	if err := h.client.List(ctx, pods, client.InNamespace(ciliumNamespaceOf(spec)),
		client.MatchingLabels{ciliumAgentLabel: "cilium"}); err != nil {
		return 0, 0, fmt.Errorf("list the Cilium agents: %w", err)
	}
	for _, pod := range pods.Items {
		if pod.DeletionTimestamp != nil {
			continue
		}
		total++
		if started := agentStarted(&pod); !started.IsZero() && started.Before(changedAt) {
			stale++
		}
	}
	return stale, total, nil
}

// staleAgentsMessage says that stale of total agents run the configuration
// from before changedAt, and how to restart them: cilium-operator first,
// which registers the CRDs the new configuration may need, then the agents.
func staleAgentsMessage(stale, total int, changedAt time.Time, namespace string) string {
	return fmt.Sprintf("%d of %d Cilium agents run the configuration from before %s; they take the new one "+
		"at their next restart, after cilium-operator's: it registers the CRDs the new one may need "+
		"(`%s`)", stale, total, changedAt.UTC().Format(time.RFC3339), CiliumRestartCommand(namespace))
}

// CiliumRestartCommand restarts Cilium in namespace on its configuration:
// cilium-operator, once it runs, then the agents, and waits for them.
func CiliumRestartCommand(namespace string) string {
	return fmt.Sprintf("kubectl -n %[1]s rollout restart deploy/cilium-operator && "+
		"kubectl -n %[1]s rollout status deploy/cilium-operator && "+
		"kubectl -n %[1]s rollout restart ds/cilium && "+
		"kubectl -n %[1]s rollout status ds/cilium", namespace)
}

// CiliumAgentChange passes the Pod events of the Cilium agents that can end
// the stale-agents wait: an agent created or deleted, its agent container
// started again. Not the other status updates of the agents, nor any event
// of another pod.
var CiliumAgentChange = predicate.Funcs{
	CreateFunc:  func(e event.CreateEvent) bool { return isCiliumAgent(e.Object) },
	DeleteFunc:  func(e event.DeleteEvent) bool { return isCiliumAgent(e.Object) },
	GenericFunc: func(event.GenericEvent) bool { return false },
	UpdateFunc: func(e event.UpdateEvent) bool {
		before, okBefore := e.ObjectOld.(*corev1.Pod)
		after, okAfter := e.ObjectNew.(*corev1.Pod)
		if !okBefore || !okAfter || !isCiliumAgent(after) {
			return false
		}
		return !agentStarted(before).Equal(agentStarted(after)) ||
			(before.DeletionTimestamp == nil) != (after.DeletionTimestamp == nil)
	},
}

func isCiliumAgent(obj client.Object) bool {
	return obj != nil && obj.GetLabels()[ciliumAgentLabel] == "cilium"
}

// agentStarted is when the pod's agent container started running; zero
// when it does not run.
func agentStarted(pod *corev1.Pod) time.Time {
	for _, c := range pod.Status.ContainerStatuses {
		if c.Name == ciliumAgentContainer && c.State.Running != nil {
			return c.State.Running.StartedAt.Time
		}
	}
	return time.Time{}
}
