package hooks

import (
	"context"
	"fmt"
	"strings"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/drain"
	"github.com/gpillon/k4all-operator/internal/nodesettings"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// MetalLB's speaker announces nothing from a node labelled
// node.kubernetes.io/exclude-from-external-load-balancers, which kubeadm puts
// on every control-plane node. On a cluster of control planes only (k4all of
// one node) no LoadBalancer address would answer from the network. The hook
// gives the speaker --ignore-exclude-lb instead of taking the label off: the
// nodes stay as kubeadm made them, and only MetalLB is concerned.
const (
	metalLBNamespace     = "metallb-system"
	speakerName          = "speaker" // the DaemonSet and its container
	ignoreExcludeLBFlag  = "--ignore-exclude-lb"
	controlPlaneRoleName = "node-role.kubernetes.io/control-plane"
)

// MutatesManifest implements ManifestMutator: the speaker's DaemonSet.
func (h *MetalLBHook) MutatesManifest(obj *unstructured.Unstructured) bool {
	gvk := obj.GroupVersionKind()
	return gvk.Group == "apps" && gvk.Kind == daemonSetKind &&
		obj.GetNamespace() == metalLBNamespace && obj.GetName() == speakerName
}

// MutateManifest implements ManifestMutator: the speaker gets
// --ignore-exclude-lb when it may announce from control-plane nodes, and
// loses it otherwise.
func (h *MetalLBHook) MutateManifest(ctx context.Context, _ k4allv1alpha1.ComponentSpec,
	config k4allv1alpha1.ClusterConfigSpec, desired, _ *unstructured.Unstructured) error {
	on, err := announceFromControlPlane(ctx, h.client, config)
	if err != nil {
		return err
	}
	return setSpeakerFlag(desired, on)
}

// ClusterInputs implements ClusterInputs: the decision, so that MetalLB is
// applied again when it changes (a first worker joins, the setting changes).
func (h *MetalLBHook) ClusterInputs(ctx context.Context, _ k4allv1alpha1.ComponentSpec,
	config k4allv1alpha1.ClusterConfigSpec) (string, error) {
	on, err := announceFromControlPlane(ctx, h.client, config)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("announce-from-control-plane=%t", on), nil
}

// announceFromControlPlane is networking.loadBalancer.announceFromControlPlane
// when set. Left out, it is true while no node outside the control plane can
// run pods: then the control plane is the only place MetalLB can announce
// from. The answer does not change while a node restarts or is drained
// (announcingWorker): each change restarts every speaker.
func announceFromControlPlane(ctx context.Context, c client.Reader, config k4allv1alpha1.ClusterConfigSpec) (bool, error) {
	if lb := config.Networking.LoadBalancer; lb != nil && lb.AnnounceFromControlPlane != nil {
		return *lb.AnnounceFromControlPlane, nil
	}
	nodes := &corev1.NodeList{}
	if err := c.List(ctx, nodes); err != nil {
		return false, fmt.Errorf("list nodes: %w", err)
	}
	for i := range nodes.Items {
		if announcingWorker(&nodes.Items[i], time.Now()) {
			return false, nil
		}
	}
	return true, nil
}

// workerAwayFor is how long a worker that is not Ready still counts: longer
// than a restart, also one into a new image. After that the control plane
// announces in its place.
const workerAwayFor = 15 * time.Minute

// announcingWorker tells a node that is not a control plane and takes pods. One
// that k4all drains counts: it is back in minutes. So does one with a taint that
// comes and goes with a node's condition (passingTaint). A cordon by hand can
// stay for days, with the pods on the control plane: such a node does not count.
func announcingWorker(n *corev1.Node, now time.Time) bool {
	if _, cp := n.Labels[controlPlaneRoleName]; cp {
		return false
	}
	// k4all marks a node that it drains, and notes a cordon that was there.
	if n.Spec.Unschedulable && (n.Labels[drain.Label] == "" ||
		n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] == k4allv1alpha1.NodeCordonedAlready ||
		nodesettings.CordonedByHand(n.Annotations[nodesettings.StepAnnotation])) {
		return false
	}
	for _, t := range n.Spec.Taints {
		if (t.Effect == corev1.TaintEffectNoSchedule || t.Effect == corev1.TaintEffectNoExecute) && !passingTaint(t.Key) {
			return false
		}
	}
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady && c.Status != corev1.ConditionTrue {
			return now.Sub(c.LastTransitionTime.Time) < workerAwayFor
		}
	}
	return true
}

// setSpeakerFlag writes --ignore-exclude-lb into the speaker container's
// args, or takes it out, whatever form it had (--ignore-exclude-lb=true).
func setSpeakerFlag(ds *unstructured.Unstructured, on bool) error {
	containers, _, err := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "containers")
	if err != nil {
		return fmt.Errorf("MetalLB speaker containers: %w", err)
	}
	for i, raw := range containers {
		container, ok := raw.(map[string]interface{})
		if !ok || container["name"] != speakerName {
			continue
		}
		args, _, err := unstructured.NestedStringSlice(container, "args")
		if err != nil {
			return fmt.Errorf("MetalLB speaker args: %w", err)
		}
		kept := make([]interface{}, 0, len(args)+1)
		for _, a := range args {
			if a != ignoreExcludeLBFlag && !strings.HasPrefix(a, ignoreExcludeLBFlag+"=") {
				kept = append(kept, a)
			}
		}
		if on {
			kept = append(kept, ignoreExcludeLBFlag)
		}
		container["args"] = kept
		containers[i] = container
		return unstructured.SetNestedSlice(ds.Object, containers, "spec", "template", "spec", "containers")
	}
	return fmt.Errorf("MetalLB's DaemonSet %s has no container %s", speakerName, speakerName)
}
