package engine

import (
	"context"
	"fmt"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// imageReasons are the reasons of a container whose image the node cannot
// get.
var imageReasons = map[string]bool{
	"ErrImagePull": true, "ImagePullBackOff": true, "InvalidImageName": true, "ErrImageNeverPull": true,
	"RegistryUnavailable": true, "ImageInspectError": true, "SignatureValidationFailed": true,
}

// ImagesWait is what the rollout of DaemonSets waits for whose pods are never
// ready on some nodes, for a reason that is allowed (RolloutSkipper): that the
// nodes get the images. "" when they have them, as far as the pods tell.
//
// The first pods of the last revision show it: the DaemonSet controller
// replaces no more pods that run while those do not. So it waits until there
// is one, and until no pod still loads its image. A pod that runs, that
// crashes, or that waits for a volume of its node has nothing to say here,
// and neither has a pod on a node that is down. Without a pod of the last
// revision a node that is down can be why: then nothing is waited for.
func ImagesWait(ctx context.Context, c client.Reader, sets []appsv1.DaemonSet) string {
	nodes := &nodesUp{}
	for i := range sets {
		d := &sets[i]
		if what := imagesWait(ctx, c, d, nodes); what != "" {
			return fmt.Sprintf("daemonset %s/%s: %s", d.Namespace, d.Name, what)
		}
	}
	return ""
}

func imagesWait(ctx context.Context, c client.Reader, d *appsv1.DaemonSet, nodes *nodesUp) string {
	if d.Generation > d.Status.ObservedGeneration {
		return notSeenYet
	}
	up, someDown, err := nodes.get(ctx, c)
	if err != nil {
		return fmt.Sprintf("the nodes cannot be read: %v", err)
	}
	selector, err := metav1.LabelSelectorAsSelector(d.Spec.Selector)
	if err != nil || selector.Empty() {
		return ""
	}
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, client.InNamespace(d.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return fmt.Sprintf("its pods cannot be read: %v", err)
	}
	loading := ""
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.DeletionTimestamp != nil || !metav1.IsControlledBy(pod, d) || !up[pod.Spec.NodeName] {
			continue
		}
		failed, loads := podImage(pod)
		if failed != "" {
			return failed
		}
		if loads != "" && loading == "" {
			loading = loads
		}
	}
	if loading != "" {
		return loading
	}
	if d.Status.DesiredNumberScheduled > 0 && d.Status.UpdatedNumberScheduled == 0 && !someDown &&
		d.Spec.UpdateStrategy.Type != appsv1.OnDeleteDaemonSetStrategyType {
		return "none of its pods is updated yet"
	}
	return ""
}

// podImage says which image the node of the pod cannot get, and which one it
// may still load: the pod has its volumes and its network, and a container
// is not there yet.
func podImage(pod *corev1.Pod) (failed, loads string) {
	hasAllElse := false
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReadyToStartContainers {
			hasAllElse = cond.Status == corev1.ConditionTrue
		}
	}
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, cs := range statuses {
			w := cs.State.Waiting
			switch {
			case w == nil:
			case imageReasons[w.Reason]:
				return fmt.Sprintf("pod %s on node %s: container %s: %s (image %s)", pod.Name, pod.Spec.NodeName, cs.Name, w.Reason, cs.Image), ""
			case w.Reason == "ContainerCreating" && hasAllElse && loads == "":
				loads = fmt.Sprintf("pod %s on node %s: container %s is being created (image %s)", pod.Name, pod.Spec.NodeName, cs.Name, cs.Image)
			}
		}
	}
	return "", loads
}

// DaemonSetsOf are the DaemonSets of namespace that match accepts.
func DaemonSetsOf(ctx context.Context, c client.Reader, namespace string, match func(k4allv1alpha1.WorkloadReference) bool) ([]appsv1.DaemonSet, error) {
	list := &appsv1.DaemonSetList{}
	if err := c.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	var out []appsv1.DaemonSet
	for _, d := range list.Items {
		if match(k4allv1alpha1.WorkloadReference{Kind: DaemonSetKind, Namespace: d.Namespace, Name: d.Name}) {
			out = append(out, d)
		}
	}
	return out, nil
}
