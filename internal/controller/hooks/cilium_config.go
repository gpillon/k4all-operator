package hooks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
//
// Which values changed is recorded too, each with its time: the network
// rollout restarts an agent by itself only when all the agent has not read is
// the bridges k4all put among the devices (cilium_restart.go).
const (
	// ciliumConfigHashAnnotation on cilium-config is the hash of its data the
	// operator last saw after an apply.
	ciliumConfigHashAnnotation = "k4all.magesgate.com/config-hash"
	// ciliumConfigChangedAtAnnotation is when an apply last changed that
	// data (RFC 3339, UTC).
	ciliumConfigChangedAtAnnotation = "k4all.magesgate.com/config-changed-at"
	// ciliumConfigChangedKeysAnnotation is when an apply last changed each key
	// of that data (JSON, key to RFC 3339): of the devices, ciliumBridgeKey
	// when only NetworkBridges came or went, and ciliumBridgeGoneKey too when
	// one went; ciliumUnknownKey for changes nobody recorded.
	ciliumConfigChangedKeysAnnotation = "k4all.magesgate.com/config-changed-keys"
	ciliumBridgeKey                   = "bridge-devices"
	// ciliumBridgeGoneKey is when a NetworkBridge that no node is to have
	// any more (deleted, or selecting none) last left the devices, and k4all restarts the agents
	// that have not read that, one node at a time (cilium_restart.go).
	ciliumBridgeGoneKey = "bridge-devices-gone"
	ciliumUnknownKey    = "unknown"
	// ciliumBridgeDevicesAnnotation are the NetworkBridges k4all named among
	// the devices at its last apply, joined by spaces: when one of them
	// leaves the devices later, that is known to be a bridge of k4all's.
	ciliumBridgeDevicesAnnotation = "k4all.magesgate.com/bridge-devices"

	// ciliumAgentLabel and ciliumAgentContainer select the agents: the pods
	// of DaemonSet cilium, the container that reads the configuration.
	ciliumAgentLabel     = "k8s-app"
	ciliumAgentContainer = "cilium-agent"
	// ciliumConfigContainer is the agent's init container that reads
	// cilium-config, for the whole life of the pod.
	ciliumConfigContainer = "config"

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

// ciliumConfigBefore is cilium-config as it was before an apply.
type ciliumConfigBefore struct {
	data map[string]string
	// writtenAt is when the data was last written, as the API server says.
	writtenAt time.Time
}

// remember keeps cilium-config as it is before an apply. An apply that
// changed it and failed was not recorded: the one tried after it still
// compares with what was recorded.
func (h *CiliumHook) remember(cm *corev1.ConfigMap, err error) {
	if err != nil || cm == nil {
		h.before = nil
		return
	}
	recorded := cm.Annotations[ciliumConfigHashAnnotation]
	if h.before != nil && recorded != "" && recorded != configHash(cm.Data) && recorded == configHash(h.before.data) {
		return
	}
	h.before = &ciliumConfigBefore{data: cm.Data, writtenAt: dataWrittenAt(cm)}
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
	var reader client.Reader = h.client
	if h.reader != nil {
		reader = h.reader
	}
	err := reader.Get(ctx, types.NamespacedName{Namespace: ciliumNamespaceOf(spec), Name: ciliumConfigName}, cm)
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
// change gets its hash only. The NetworkBridges k4all names among the devices
// are recorded at every apply, changed or not: a bridge may come to be named
// by a NetworkBridge while the devices stay the same (the bridge of
// features.ovsBridge, once a NetworkBridge has it).
func (h *CiliumHook) PostInstall(ctx context.Context, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) error {
	before := h.before
	h.before = nil
	cm, err := h.ciliumConfig(ctx, spec)
	if err != nil || cm == nil {
		return err
	}
	sum := configHash(cm.Data)
	recorded := cm.Annotations[ciliumConfigHashAnnotation]
	if recorded == sum {
		return h.recordBridges(ctx, cm)
	}
	annotations := map[string]interface{}{ciliumConfigHashAnnotation: sum}
	changed := recorded != "" || (before != nil && configHash(before.data) != sum)
	var changedAt time.Time
	if changed {
		changedAt = h.clock().UTC().Truncate(time.Second)
		annotations[ciliumConfigChangedAtAnnotation] = changedAt.Format(time.RFC3339)
		keys, _ := json.Marshal(h.changedKeys(cm, before, changedAt))
		annotations[ciliumConfigChangedKeysAnnotation] = string(keys)
		if h.bridgesRead {
			annotations[ciliumBridgeDevicesAnnotation] = strings.Join(h.bridges, " ")
		}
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
	for k, v := range annotations {
		metav1.SetMetaDataAnnotation(&cm.ObjectMeta, k, v.(string))
	}
	note := fmt.Sprintf("%s/%s changed", cm.Namespace, cm.Name)
	if stale, _, err := h.staleMessage(ctx, spec, cm, config.Features.OVSCNI.Enabled); err == nil && stale != "" {
		note += ": " + stale
	}
	h.log.Info("cilium-config changed: the agents take it at their next restart", "configMap", cm.Namespace+"/"+cm.Name,
		"changedAt", changedAt.Format(time.RFC3339))
	if h.recorder != nil {
		h.recorder.Eventf(cm, nil, corev1.EventTypeNormal, ciliumConfigChangedReason, ciliumApplyAction, "%s", EventNote(note))
	}
	return nil
}

// recordBridges records the NetworkBridges the apply named among the devices,
// on a cilium-config whose data it did not change. What an apply of an
// earlier operator named stays (k4all-operator#225): with nothing there, a
// bridge that leaves the devices later would count as a change of theirs, and
// an admin would have to restart the agents.
func (h *CiliumHook) recordBridges(ctx context.Context, cm *corev1.ConfigMap) error {
	if !h.bridgesRead {
		return nil
	}
	bridges := strings.Join(h.bridges, " ")
	if cm.Annotations[ciliumBridgeDevicesAnnotation] == bridges {
		return nil
	}
	patch, err := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{
		"annotations": map[string]interface{}{ciliumBridgeDevicesAnnotation: bridges}}})
	if err != nil {
		return err
	}
	if err := h.client.Patch(ctx, cm, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("record the bridges among the devices of %s/%s: %w", cm.Namespace, cm.Name, err)
	}
	return nil
}

// changedKeys is when each key of cilium-config last changed, after an apply
// at changedAt that found it as before.
func (h *CiliumHook) changedKeys(cm *corev1.ConfigMap, before *ciliumConfigBefore, changedAt time.Time) map[string]string {
	at := changedAt.Format(time.RFC3339)
	recorded := cm.Annotations[ciliumConfigHashAnnotation]
	if before == nil || (recorded != "" && recorded != configHash(before.data)) {
		// Somebody else changed it too, or this operator did not see it before.
		return map[string]string{ciliumUnknownKey: at}
	}
	keys := map[string]string{}
	for key, last := range changesOf(cm) {
		keys[key] = last.UTC().Format(time.RFC3339)
	}
	if len(keys) == 0 {
		// The first change recorded: an agent from before the data was last
		// written may have not read more than this one.
		keys[ciliumUnknownKey] = at
		if !before.writtenAt.IsZero() {
			keys[ciliumUnknownKey] = before.writtenAt.UTC().Format(time.RFC3339)
		}
	}
	devices := false
	for _, key := range differentKeys(before.data, cm.Data) {
		if key == ciliumDevicesKey || key == ciliumForceDetectionKey {
			devices = true
			continue
		}
		keys[key] = at
	}
	was, is := deviceNames(before.data), deviceNames(cm.Data)
	switch {
	case !devices:
	case onlyBridges(was, is, append(strings.Fields(cm.Annotations[ciliumBridgeDevicesAnnotation]), h.bridges...)):
		keys[ciliumBridgeKey] = at
		// A bridge is gone when no node is to have it any more: its
		// NetworkBridge is deleted, or selects no node. One that leaves the
		// devices while it keeps a node (h.staying) was named there by a
		// status that said so only for the time of an apply (k4all before
		// v0.8.0 said it of every bridge it made), or carries no address
		// any more on nodes that still have it: the agents keep a name
		// that is harmless to them, and k4all restarts none.
		if slices.ContainsFunc(was, func(name string) bool { return !slices.Contains(is, name) && !slices.Contains(h.staying, name) }) {
			keys[ciliumBridgeGoneKey] = at
		}
	default:
		keys[ciliumDevicesKey] = at
	}
	return keys
}

// differentKeys are the keys that are in one map and not the other, or not
// the same in both.
func differentKeys(a, b map[string]string) []string {
	var out []string
	for k, v := range a {
		if w, ok := b[k]; !ok || v != w {
			out = append(out, k)
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			out = append(out, k)
		}
	}
	return out
}

// deviceNames are the devices cilium-config names.
func deviceNames(data map[string]string) []string {
	return strings.FieldsFunc(data[ciliumDevicesKey], func(r rune) bool { return r == ' ' || r == ',' })
}

// onlyBridges tells whether some names came or went between two lists of
// devices, and all of them are bridges.
func onlyBridges(before, after, bridges []string) bool {
	moved := 0
	for _, lists := range [][2][]string{{before, after}, {after, before}} {
		for _, name := range lists[0] {
			if slices.Contains(lists[1], name) {
				continue
			}
			if !slices.Contains(bridges, name) {
				return false
			}
			moved++
		}
	}
	return moved > 0
}

// Sync implements Syncer: while an agent started before the last change of
// cilium-config, the component waits for the agents' restart, and its
// message says how many run the configuration from before. The component
// stays Installed (Waiting).
func (h *CiliumHook) Sync(ctx context.Context, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) (time.Duration, error) {
	cm, err := h.ciliumConfig(ctx, spec)
	if err != nil || cm == nil {
		return 0, err
	}
	if err := h.restartOperatorForLBIPAM(ctx, cm); err != nil {
		return 0, err
	}
	if config.Features.OVSCNI.Enabled {
		if err := h.restartMultus(ctx, cm); err != nil {
			return 0, err
		}
	}
	stale, asks, err := h.staleMessage(ctx, spec, cm, config.Features.OVSCNI.Enabled)
	if err != nil || !asks {
		return 0, err
	}
	return 0, Waiting{Reason: stale}
}

// staleMessage says how many Cilium agents run a configuration from before
// the changes cilium-config records, and who restarts them; "" when none
// does. asks: the admin is to restart them. What waits only for a bridge's
// turn is said by the bridge, and an agent whose node no bridge touches may
// never restart for it: the component does not wait on that. Nor does it wait
// for the agents that have not read that a bridge left the devices: k4all
// restarts those itself (CiliumAgents.RemovalWait). An agent not running yet
// takes the new one when it starts. multus: k4all runs Multus here, and the
// agents that have not read cni-exclusive turned off are to restart, their
// nodes named; without Multus nothing asks for that (withoutExclusiveOff).
// The pods of cilium-operator count too: they read the configuration when
// they start, and a restart of the agents alone leaves them on the one from
// before.
func (h *CiliumHook) staleMessage(ctx context.Context, spec k4allv1alpha1.ComponentSpec, cm *corev1.ConfigMap, multus bool) (message string, asks bool, err error) {
	changes := changesOf(cm)
	if len(changes) == 0 {
		return "", false, nil
	}
	pods := &corev1.PodList{}
	if err := h.client.List(ctx, pods, client.InNamespace(ciliumNamespaceOf(spec)),
		client.MatchingLabels{ciliumAgentLabel: "cilium"}); err != nil {
		return "", false, fmt.Errorf("list the Cilium agents: %w", err)
	}
	gone, left := changes[ciliumBridgeGoneKey]
	total, behind, onBridges, onGone := 0, 0, 0, 0
	var renaming []string
	for i := range pods.Items {
		if pods.Items[i].DeletionTimestamp != nil {
			continue
		}
		total++
		read := configRead(&pods.Items[i])
		if read.IsZero() {
			continue
		}
		bridges, others := changes.notReadBy(read)
		others, renames := withoutExclusiveOff(cm, others)
		renames = renames && multus
		if renames {
			renaming = append(renaming, pods.Items[i].Spec.NodeName)
		}
		switch {
		case len(others) > 0 || renames:
			behind++
		case left && read.Before(gone):
			onGone++
		case bridges:
			onBridges++
		}
	}
	operatorsBehind, operators, err := h.staleOperators(ctx, spec, cm, changes)
	if err != nil {
		return "", false, err
	}
	switch {
	case behind > 0:
		return staleAgentsMessage(behind, total, changes.last(), ciliumNamespaceOf(spec), renaming), true, nil
	case operatorsBehind > 0:
		return staleOperatorsMessage(operatorsBehind, operators, changes.last(), ciliumNamespaceOf(spec)), true, nil
	case onGone > 0:
		return fmt.Sprintf("%d of %d Cilium agents started before %s, when a bridge left Cilium's devices: no node has that bridge any more, "+
			"and k4all restarts these agents itself, one node at a time", onGone, total, gone.UTC().Format(time.RFC3339)), false, nil
	case onBridges > 0 && cm.Annotations[ciliumBridgeDevicesAnnotation] != "":
		return fmt.Sprintf("%d of %d Cilium agents started before %s, when the bridges among Cilium's devices last changed: k4all restarts "+
			"the agent of a node itself, before a bridge takes that node's address; the others need nothing, and read it at their next start",
			onBridges, total, changes[ciliumBridgeKey].UTC().Format(time.RFC3339)), false, nil
	}
	return "", false, nil
}

// staleOperators counts the pods of cilium-operator, and those that started
// before a change that is not only of the bridges among the devices, which
// cilium-operator does not use. Nor does it use cni-exclusive, with Multus or
// without (withoutExclusiveOff). Who serves LoadBalancer Services is not
// counted either: k4all restarts cilium-operator for it
// (restartOperatorForLBIPAM). A pod that does not run is not behind.
func (h *CiliumHook) staleOperators(
	ctx context.Context, spec k4allv1alpha1.ComponentSpec, cm *corev1.ConfigMap, changes ciliumChanges,
) (behind, total int, err error) {
	pods := &corev1.PodList{}
	if err := h.client.List(ctx, pods, client.InNamespace(ciliumNamespaceOf(spec)),
		client.MatchingLabels{ciliumOperatorLabel: ciliumOperatorLabelValue}); err != nil {
		return 0, 0, fmt.Errorf("list the pods of cilium-operator: %w", err)
	}
	for i := range pods.Items {
		if pods.Items[i].DeletionTimestamp != nil {
			continue
		}
		total++
		for _, c := range pods.Items[i].Status.ContainerStatuses {
			if c.Name != ciliumOperatorContainer || c.State.Running == nil {
				continue
			}
			_, others := changes.notReadBy(c.State.Running.StartedAt.Time)
			if others, _ = withoutExclusiveOff(cm, others); len(others) > 0 {
				behind++
			}
		}
	}
	return behind, total, nil
}

// ciliumChanges is when the keys of cilium-config last changed
// (ciliumConfigChangedKeysAnnotation).
type ciliumChanges map[string]time.Time

// changesOf are the changes cilium-config records; none when it records none.
func changesOf(cm *corev1.ConfigMap) ciliumChanges {
	out := ciliumChanges{}
	at, err := time.Parse(time.RFC3339, cm.Annotations[ciliumConfigChangedAtAnnotation])
	if err != nil {
		return out
	}
	keys := map[string]string{}
	if json.Unmarshal([]byte(cm.Annotations[ciliumConfigChangedKeysAnnotation]), &keys) == nil {
		for key, text := range keys {
			if when, err := time.Parse(time.RFC3339, text); err == nil {
				out[key] = when
			}
		}
	}
	if len(out) == 0 || out.last().Before(at) {
		// Recorded by an operator that knew no keys.
		out[ciliumUnknownKey] = at
	}
	return out
}

func (c ciliumChanges) last() time.Time {
	var last time.Time
	for _, at := range c {
		if at.After(last) {
			last = at
		}
	}
	return last
}

// notReadBy is what an agent that read cilium-config at read does not have:
// a change of the bridges among the devices, and the other keys, sorted.
func (c ciliumChanges) notReadBy(read time.Time) (bridges bool, others []string) {
	for key, at := range c {
		if slices.Contains(ciliumOperatorOnlyKeys, key) {
			continue
		}
		switch {
		case !read.Before(at):
		case key == ciliumBridgeKey || key == ciliumBridgeGoneKey:
			bridges = true
		default:
			others = append(others, key)
		}
	}
	slices.Sort(others)
	return bridges, others
}

// staleAgentsMessage says that stale of total agents run the configuration
// from before changedAt, and how to restart them: cilium-operator first,
// which registers the CRDs the new configuration may need, then the agents.
// renaming are the nodes whose agent renames Multus's CNI configuration until
// then: the message names them, and what does not work there.
func staleAgentsMessage(stale, total int, changedAt time.Time, namespace string, renaming []string) string {
	message := fmt.Sprintf("%d of %d Cilium agents run the configuration from before %s; they take the new one "+
		"at their next restart, after cilium-operator's: it registers the CRDs the new one may need "+
		"(`%s`)", stale, total, changedAt.UTC().Format(time.RFC3339), CiliumRestartCommand(namespace))
	if len(renaming) > 0 {
		slices.Sort(renaming)
		message += ". " + renamingNote(renaming)
	}
	return message + ". " + CiliumRestartRetryNote
}

// staleOperatorsMessage says that stale of total pods of cilium-operator run
// the configuration from before changedAt, while every agent has it, and how
// to restart them.
func staleOperatorsMessage(stale, total int, changedAt time.Time, namespace string) string {
	return fmt.Sprintf("%d of %d cilium-operator pods run the configuration from before %s; the agents have the new one, "+
		"and cilium-operator takes it at its next restart (`%s`). %s", stale, total, changedAt.UTC().Format(time.RFC3339),
		ciliumOperatorRestartCommand(namespace), CiliumRestartRetryNote)
}

// ciliumOperatorRestartCommand is the first part of CiliumRestartCommand:
// cilium-operator alone.
func ciliumOperatorRestartCommand(namespace string) string {
	return fmt.Sprintf("kubectl -n %[1]s delete pods -l %[2]s=%[3]s --timeout=2m && "+
		"kubectl -n %[1]s wait --for=condition=Available deploy/cilium-operator --timeout=5m",
		namespace, ciliumOperatorLabel, ciliumOperatorLabelValue)
}

// CiliumRestartCommand restarts Cilium in namespace on its configuration:
// cilium-operator, then the agents once one cilium-operator is available, and
// waits for them. One command for a cluster of one node and of several: the
// pods of cilium-operator are deleted, as restartOperatorForLBIPAM does, and
// the wait is for the Deployment to be Available, which it is with one of its
// two replicas. A rollout of the Deployment cannot end on one node: the chart
// keeps two replicas apart, so the new pods find no place next to the old
// one, and the old one stays while no new one is available. Seen there with
// v0.8.0-rc.2: `rollout status` failed at the progress deadline, and nothing
// had restarted. The agents need one cilium-operator that runs the new
// configuration, not both: it registers the CRDs they wait for
// (k4all-operator#97).
//
// The wait is a floor, not a proof: Available can still be the answer from
// before the delete (seen: met 2 s after it), and a pod that is ready has not
// said that its CRDs are registered. That is enough: an agent waits 5 minutes
// for them, and cilium-operator registers them in seconds. Every step that
// waits has a timeout.
func CiliumRestartCommand(namespace string) string {
	return ciliumOperatorRestartCommand(namespace) + fmt.Sprintf(" && kubectl -n %[1]s rollout restart ds/cilium && "+
		"kubectl -n %[1]s rollout status ds/cilium --timeout=30m", namespace)
}

// CiliumRestartRetryNote follows the command in every message that gives it:
// its steps are joined by &&, so one that runs out of time ends it there, and
// none of them does harm when it runs a second time (cilium-operator and the
// agents restart once more).
const CiliumRestartRetryNote = "A step that times out stops the command; it is safe to run again"

// CiliumConfigRecorded passes the events of cilium-config that say k4all
// recorded a change of its data, in any namespace: the network rollout waits
// for a bridge to be among the devices, and restarts the agents after one
// left them.
var CiliumConfigRecorded = predicate.Funcs{
	CreateFunc: func(e event.CreateEvent) bool { return isCiliumConfig(e.Object) },
	UpdateFunc: func(e event.UpdateEvent) bool {
		if !isCiliumConfig(e.ObjectNew) || e.ObjectOld == nil {
			return false
		}
		was, is := e.ObjectOld.GetAnnotations(), e.ObjectNew.GetAnnotations()
		return was[ciliumConfigHashAnnotation] != is[ciliumConfigHashAnnotation] ||
			was[ciliumConfigChangedKeysAnnotation] != is[ciliumConfigChangedKeysAnnotation]
	},
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
}

func isCiliumConfig(obj client.Object) bool {
	return obj != nil && obj.GetName() == ciliumConfigName
}

// CiliumAgentChange passes the Pod events of the Cilium agents that can end
// the stale-agents wait: an agent created or deleted, its agent container
// started again. Not the other status updates of the agents, nor any event
// of another pod.
var CiliumAgentChange = agentChange(func(before, after *corev1.Pod) bool {
	return !configRead(before).Equal(configRead(after)) || (before.DeletionTimestamp == nil) != (after.DeletionTimestamp == nil)
})

// CiliumAgentReady passes the Pod events of a Cilium agent that becomes ready,
// or is no longer: the network rollout waits for the agent it restarted.
var CiliumAgentReady = agentChange(func(before, after *corev1.Pod) bool { return podReady(before) != podReady(after) })

func agentChange(changed func(before, after *corev1.Pod) bool) predicate.Funcs {
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return isCiliumAgent(e.Object) },
		DeleteFunc:  func(e event.DeleteEvent) bool { return isCiliumAgent(e.Object) },
		GenericFunc: func(event.GenericEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			before, okBefore := e.ObjectOld.(*corev1.Pod)
			after, okAfter := e.ObjectNew.(*corev1.Pod)
			return okBefore && okAfter && isCiliumAgent(after) && changed(before, after)
		},
	}
}

func isCiliumAgent(obj client.Object) bool {
	return obj != nil && obj.GetLabels()[ciliumAgentLabel] == "cilium"
}

// configRead is when the agent of a pod read cilium-config; zero when it does
// not run. The init container "config" reads it into a volume of the pod: an
// agent container that starts again in the same pod runs what was read then.
// Without that container, the agent reads it at its own start.
func configRead(pod *corev1.Pod) time.Time {
	var started time.Time
	for _, c := range pod.Status.ContainerStatuses {
		if c.Name == ciliumAgentContainer && c.State.Running != nil {
			started = c.State.Running.StartedAt.Time
		}
	}
	for _, c := range pod.Status.InitContainerStatuses {
		if c.Name == ciliumConfigContainer && c.State.Terminated != nil && !started.IsZero() && !c.State.Terminated.StartedAt.IsZero() {
			return c.State.Terminated.StartedAt.Time
		}
	}
	return started
}
