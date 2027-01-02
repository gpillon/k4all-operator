package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/gpillon/k4all-operator/internal/engine"
)

// Multus next to Cilium (features.ovsCni).
//
// k4all gives every Cilium cni.exclusive off (BuildCiliumValues), which
// reaches cilium-config as cni-exclusive. So agents that started with it leave
// Multus's CNI configuration alone, and the feature can be turned on at any
// time with no restart of theirs.
//
// The agents read it at their start only, and a cluster that an operator up
// to v0.8.x installed has it on. An agent from before the change watches
// /etc/cni/net.d and renames every CNI configuration but its own, Multus's
// too, as soon as it is written. That matters only where Multus runs, so
// without the feature nothing asks for a restart: a node takes the value at
// its next restart, which an upgrade of the host brings. With the feature
// turned on before that, the component's message names the nodes and gives the
// command (staleMessage). k4all does not restart the agents for it: that can
// interrupt pods whose policies have DNS rules.
//
// Multus writes its configuration once, when its pod starts, and never looks
// at it again. One that started next to an agent from before has lost it, and
// nobody writes it again after the agent's restart: every component says
// Installed, and a pod that asks for a secondary network runs with its first
// interface only. So k4all restarts Multus's pod on each node after the
// node's agent (restartMultus). That interrupts nothing: the pod only copies
// a binary and writes the file.

const (
	// ciliumExclusiveKey is the key of cilium-config that tells an agent to
	// keep /etc/cni/net.d for Cilium alone ("true", the chart's default).
	// ciliumExclusiveOff is its value when Cilium leaves the others' files
	// alone.
	ciliumExclusiveKey = "cni-exclusive"
	ciliumExclusiveOff = "false"

	// ciliumMultusDoneAnnotation on cilium-config is the change of
	// cni-exclusive (RFC 3339) that every agent has read, with Multus started
	// after each of them: restartMultus has nothing more to do for it, and an
	// agent that restarts later does not take Multus with it.
	ciliumMultusDoneAnnotation = "k4all.magesgate.com/multus-after-agents"

	// multusNamespace and multusDaemonSet are Multus's DaemonSet,
	// multusLabel its pods and multusContainer the container that writes the
	// configuration, as its published manifest names them (component
	// multus-cni).
	multusNamespace  = "kube-system"
	multusDaemonSet  = "kube-multus-ds"
	multusLabel      = "name"
	multusLabelValue = "multus"
	multusContainer  = "kube-multus"
)

// withoutOwnValues takes two values of k4all's own out of the keys of
// cilium-config that an agent has not read: they ask for no restart.
//
// The rate at which an agent makes new endpoints (ciliumEndpointRate) is for
// the boot of a node, and an agent that boots with it has read it.
//
// cni-exclusive turned off: nothing but Multus needs it (renames: the agent
// still renames Multus's configuration). No agent has to restart for it on a
// cluster without Multus, and one that restarts for something else may take
// it. Turned on, which only componentOverrides.cilium does, it is a change
// like the others, and so is a rate of the user's.
func withoutOwnValues(cm *corev1.ConfigMap, unread []string) (others []string, renames bool) {
	if cm != nil && cm.Data[ciliumRateLimitKey] == ciliumEndpointRate {
		unread = slices.DeleteFunc(slices.Clone(unread), func(key string) bool { return key == ciliumRateLimitKey })
	}
	if cm == nil || cm.Data[ciliumExclusiveKey] != ciliumExclusiveOff || !slices.Contains(unread, ciliumExclusiveKey) {
		return unread, false
	}
	return slices.DeleteFunc(slices.Clone(unread), func(key string) bool { return key == ciliumExclusiveKey }), true
}

// renamingNote says what does not work on nodes whose agent renames Multus's
// configuration, and what ends it.
func renamingNote(nodes []string) string {
	return fmt.Sprintf("Until then pods and VMs get no secondary network on these nodes: %s. The agents there started with %s on, "+
		"and rename Multus's CNI configuration. The command is the quick way; a restart of the node, as in an upgrade, does it too. "+
		"k4all then restarts Multus there; pods and VMs that asked for a secondary network before that must be made again",
		firstNames(nodes), ciliumExclusiveKey)
}

// exclusiveOffSince is when cni-exclusive was turned off in cilium-config, as
// far as k4all recorded it: a change it has no record of may be that one too.
// false when it is not off, or was off from the start.
func exclusiveOffSince(cm *corev1.ConfigMap) (time.Time, bool) {
	if cm.Data[ciliumExclusiveKey] != ciliumExclusiveOff {
		return time.Time{}, false
	}
	changes := changesOf(cm)
	since, ok := changes[ciliumExclusiveKey]
	if at, unknown := changes[ciliumUnknownKey]; unknown && at.After(since) {
		since, ok = at, true
	}
	return since, ok
}

// restartMultus restarts Multus's pod on each node where it started before
// the node's agent read cni-exclusive turned off: the agent before that one
// may have renamed its configuration. The start of both is their kubelet's
// clock. Once no agent is left that has not read it, that is recorded, and
// nothing more is done for this change. A Multus that k4all did not apply is
// left alone.
func (h *CiliumHook) restartMultus(ctx context.Context, cm *corev1.ConfigMap) error {
	since, ok := exclusiveOffSince(cm)
	if !ok || cm.Annotations[ciliumMultusDoneAnnotation] == since.UTC().Format(time.RFC3339) {
		return nil
	}
	if ours, err := h.multusIsOurs(ctx); err != nil || !ours {
		return err
	}
	agents := &corev1.PodList{}
	if err := h.client.List(ctx, agents, client.InNamespace(cm.Namespace), client.MatchingLabels{ciliumAgentLabel: "cilium"}); err != nil {
		return fmt.Errorf("list the Cilium agents: %w", err)
	}
	pods := &corev1.PodList{}
	if err := h.client.List(ctx, pods, client.InNamespace(multusNamespace), client.MatchingLabels{multusLabel: multusLabelValue}); err != nil {
		return fmt.Errorf("list the pods of Multus: %w", err)
	}
	done := true
	readOn := map[string]time.Time{}
	for i := range agents.Items {
		agent := &agents.Items[i]
		if read := configRead(agent); agent.DeletionTimestamp == nil && !read.IsZero() && !read.Before(since) {
			readOn[agent.Spec.NodeName] = read
			continue
		}
		done = false
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		read, ok := readOn[pod.Spec.NodeName]
		started := runningSince(pod, multusContainer)
		if !ok || pod.DeletionTimestamp != nil || started.IsZero() || !started.Before(read) {
			continue
		}
		h.log.Info("restarting Multus, which writes its CNI configuration at its start: the Cilium agent of the node restarted after it",
			"pod", pod.Namespace+"/"+pod.Name, "node", pod.Spec.NodeName)
		err := h.client.Delete(ctx, pod, client.Preconditions{UID: &pod.UID})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return fmt.Errorf("restart Multus (pod %s/%s): %w", pod.Namespace, pod.Name, err)
		}
	}
	if !done {
		return nil
	}
	patch, err := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{
		"annotations": map[string]interface{}{ciliumMultusDoneAnnotation: since.UTC().Format(time.RFC3339)}}})
	if err != nil {
		return err
	}
	if err := h.client.Patch(ctx, cm, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("record on %s/%s that Multus started after the agents: %w", cm.Namespace, cm.Name, err)
	}
	return nil
}

// multusIsOurs tells whether the cluster has a Multus that k4all applied.
func (h *CiliumHook) multusIsOurs(ctx context.Context) (bool, error) {
	ds := &appsv1.DaemonSet{}
	err := h.client.Get(ctx, types.NamespacedName{Namespace: multusNamespace, Name: multusDaemonSet}, ds)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the DaemonSet %s/%s: %w", multusNamespace, multusDaemonSet, err)
	}
	return ds.DeletionTimestamp == nil && slices.ContainsFunc(ds.ManagedFields, func(m metav1.ManagedFieldsEntry) bool {
		return m.Manager == engine.FieldManager && m.Subresource == ""
	}), nil
}

// runningSince is when a container of a pod started; zero when it does not
// run.
func runningSince(pod *corev1.Pod, container string) time.Time {
	for _, c := range pod.Status.ContainerStatuses {
		if c.Name == container && c.State.Running != nil {
			return c.State.Running.StartedAt.Time
		}
	}
	return time.Time{}
}
