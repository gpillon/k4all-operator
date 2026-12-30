package engine

import (
	"context"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// What a hook asks about the workloads that a component's own operator makes
// (hooks.RolloutReporter), where RolloutStatus alone would wait for ever for
// something that k4all allows.

// SomeNodeTakesPods tells whether a node that is up can get a new pod: one
// that is not cordoned. true when the nodes cannot be read.
func SomeNodeTakesPods(ctx context.Context, c client.Reader) bool {
	nodes := &corev1.NodeList{}
	if err := c.List(ctx, nodes); err != nil {
		return true
	}
	for i := range nodes.Items {
		if !nodes.Items[i].Spec.Unschedulable && !nodeDown(&nodes.Items[i]) {
			return true
		}
	}
	return len(nodes.Items) == 0
}

// RunsOnNodesUp tells, while a node is down, whether every node that is up
// and takes the pod of d has one of the last revision whose containers run
// for as long as after at least. Such a pod need not be ready: what it needs
// for that may be on the node that is down (calico-node, whose only BGP peer
// is gone). One that crashes, or that is of the revision before, does not
// run. false when no node is down.
func RunsOnNodesUp(ctx context.Context, c client.Reader, d *appsv1.DaemonSet, after time.Duration) bool {
	if d.Generation > d.Status.ObservedGeneration {
		return false
	}
	runs, want, _ := podsOnNodesUp(ctx, c, d, &nodesUp{}, func(pod *corev1.Pod) bool { return podReady(pod) || runsFor(pod, after) })
	return want > 0 && runs >= want
}

// runsFor tells whether every container of the pod runs since long enough.
func runsFor(pod *corev1.Pod, after time.Duration) bool {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.State.Running == nil || time.Since(cs.State.Running.StartedAt.Time) < after {
			return false
		}
	}
	return len(pod.Status.ContainerStatuses) > 0
}

// OnlyVolumesMissing tells whether d has its last revision on every node, and
// each of its pods that does not run, on a node that is up, has waited longer
// than after for a volume: the node does not have what the pod mounts from
// it. It is for a DaemonSet on the host's network, whose pods wait for
// nothing else before their containers are made.
func OnlyVolumesMissing(ctx context.Context, c client.Reader, d *appsv1.DaemonSet, after time.Duration) bool {
	if d.Generation > d.Status.ObservedGeneration || d.Status.UpdatedNumberScheduled < d.Status.DesiredNumberScheduled ||
		!d.Spec.Template.Spec.HostNetwork {
		return false
	}
	up, _, err := (&nodesUp{}).get(ctx, c)
	if err != nil {
		return false
	}
	selector, err := metav1.LabelSelectorAsSelector(d.Spec.Selector)
	if err != nil || selector.Empty() {
		return false
	}
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, client.InNamespace(d.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return false
	}
	missing := false
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !metav1.IsControlledBy(pod, d) || !up[pod.Spec.NodeName] || podReady(pod) {
			continue
		}
		if pod.DeletionTimestamp != nil || time.Since(pod.CreationTimestamp.Time) < after || !waitsForItsVolumes(pod) {
			return false
		}
		missing = true
	}
	return missing
}

// waitsForItsVolumes tells whether the kubelet says of the pod that its
// containers cannot be made yet. A pod that names no such condition does not
// say it.
func waitsForItsVolumes(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReadyToStartContainers {
			return cond.Status == corev1.ConditionFalse
		}
	}
	return false
}
