package engine

import (
	"context"
	"fmt"
	"sort"
	"strings"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The kinds of workload whose rollout follows an apply (workloadsOf).
const (
	deploymentKind  = "Deployment"
	statefulSetKind = "StatefulSet"
	daemonSetKind   = "DaemonSet"
)

// workloadsOf names the Deployments, StatefulSets and DaemonSets among
// objects, each once, in the order they come. One without a namespace is in
// defaultNamespace.
//
// These are the objects whose pods an apply starts or replaces. Not a Job:
// it may delete itself when it ends (ttlSecondsAfterFinished), and Helm
// waits for the Jobs of its hooks in the apply. Not a custom resource: the
// operator that owns it rolls its workloads out later, and only the
// component's hook knows how to read that.
func workloadsOf(objects []unstructured.Unstructured, defaultNamespace string) []k4allv1alpha1.WorkloadReference {
	var refs []k4allv1alpha1.WorkloadReference
	seen := map[k4allv1alpha1.WorkloadReference]bool{}
	for _, obj := range objects {
		if !isWorkload(&obj) {
			continue
		}
		ref := k4allv1alpha1.WorkloadReference{Kind: obj.GetKind(), Namespace: obj.GetNamespace(), Name: obj.GetName()}
		if ref.Namespace == "" {
			ref.Namespace = defaultNamespace
		}
		if !seen[ref] {
			seen[ref] = true
			refs = append(refs, ref)
		}
	}
	return refs
}

// isWorkload tells whether obj is a Deployment, a StatefulSet or a
// DaemonSet of the apps group.
func isWorkload(obj *unstructured.Unstructured) bool {
	if obj.GroupVersionKind().Group != appsv1.GroupName {
		return false
	}
	switch obj.GetKind() {
	case deploymentKind, statefulSetKind, daemonSetKind:
		return true
	}
	return false
}

// helmWorkloads names the workloads in the rendered manifest of a Helm
// release. A manifest that cannot be read names none: the release is
// applied, and its rollout is then not waited for.
func helmWorkloads(manifest, namespace string) []k4allv1alpha1.WorkloadReference {
	objects, err := decodeMultiDoc([]byte(manifest))
	if err != nil {
		return nil
	}
	return workloadsOf(objects, namespace)
}

// RolloutStatus tells whether every workload is rolled out: its controller
// has seen the last spec, every pod is of the last revision, and the pods
// are available. That is what `kubectl rollout status` reads, with one
// difference for a Deployment (deploymentWaits). When one is not, waiting
// names the first and says what it waits for, with the reason of one of its
// pods that cannot start, and counts the others.
//
// c must read the API server, not a cache: right after an apply a cache
// still has the workload as it was, rolled out.
//
// It reads the cluster as it is now. It says nothing about a rollout that
// ended earlier, so the caller asks only after an apply, and stops asking
// once the answer was yes.
func RolloutStatus(ctx context.Context, c client.Reader, workloads []k4allv1alpha1.WorkloadReference) (done bool, waiting string) {
	var first string
	late := 0
	for _, ref := range workloads {
		what := workloadWaits(ctx, c, ref)
		if what == "" {
			continue
		}
		late++
		if first == "" {
			first = fmt.Sprintf("%s %s/%s: %s", strings.ToLower(ref.Kind), ref.Namespace, ref.Name, what)
		}
	}
	switch late {
	case 0:
		return true, ""
	case 1:
		return false, first
	}
	return false, fmt.Sprintf("%s (and %d more not rolled out)", first, late-1)
}

// workloadWaits says what the rollout of one workload waits for, "" when it
// is rolled out. A workload that is not there, or cannot be read, waits.
func workloadWaits(ctx context.Context, c client.Reader, ref k4allv1alpha1.WorkloadReference) string {
	key := client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}
	var (
		what     string
		selector *metav1.LabelSelector
		err      error
	)
	switch ref.Kind {
	case deploymentKind:
		d := &appsv1.Deployment{}
		if err = c.Get(ctx, key, d); err == nil {
			what, selector = deploymentWaits(d), d.Spec.Selector
		}
	case statefulSetKind:
		s := &appsv1.StatefulSet{}
		if err = c.Get(ctx, key, s); err == nil {
			what, selector = statefulSetWaits(s), s.Spec.Selector
		}
	case daemonSetKind:
		d := &appsv1.DaemonSet{}
		if err = c.Get(ctx, key, d); err == nil {
			what, selector = daemonSetWaits(d), d.Spec.Selector
		}
	default:
		return "" // a kind this operator does not know: not waited for
	}
	switch {
	case errors.IsNotFound(err):
		return "it is not in the cluster"
	case err != nil:
		return fmt.Sprintf("it cannot be read: %v", err)
	case what == "":
		return ""
	}
	if why := podProblem(ctx, c, ref.Namespace, selector); why != "" {
		return what + "; " + why
	}
	return what
}

// notSeenYet is what a workload waits for right after an apply changed it:
// its counts are still those of the rollout before.
const notSeenYet = "its controller has not seen the last change yet"

// deploymentWaits is what the rollout of a Deployment waits for: every pod
// is of the last revision, no pod of an older one is left, and enough of
// them are available.
//
// Enough is what the Deployment itself asks for: its replicas less the
// maxUnavailable of its rolling update, and one at least. That is the rule
// of Helm's wait, with the floor of one added. `kubectl rollout status`
// wants every replica, and so would never end for a Deployment that runs
// short by design: cilium-operator has two replicas that the chart keeps on
// different nodes, so on a cluster of one node the second is Pending for
// good, and the chart's maxUnavailable of one says that is fine.
//
// A progress deadline that was exceeded does not count against a rollout
// whose counts are right (that same cilium-operator has it for good); it is
// said next to counts that are not.
func deploymentWaits(d *appsv1.Deployment) string {
	if d.Generation > d.Status.ObservedGeneration {
		return notSeenYet
	}
	want := int32(1)
	if d.Spec.Replicas != nil {
		want = *d.Spec.Replicas
	}
	need := deploymentNeeds(d, want)
	st := d.Status
	var what string
	switch {
	case st.UpdatedReplicas < want:
		what = fmt.Sprintf("%d of %d replicas are updated", st.UpdatedReplicas, want)
	case st.Replicas > st.UpdatedReplicas:
		what = fmt.Sprintf("old replicas not terminated yet: %d", st.Replicas-st.UpdatedReplicas)
	case st.AvailableReplicas < need && need < st.UpdatedReplicas:
		what = fmt.Sprintf("%d of %d updated replicas are available, it needs %d", st.AvailableReplicas, st.UpdatedReplicas, need)
	case st.AvailableReplicas < need:
		what = fmt.Sprintf("%d of %d updated replicas are available", st.AvailableReplicas, st.UpdatedReplicas)
	default:
		return ""
	}
	for _, cond := range d.Status.Conditions {
		if cond.Type == appsv1.DeploymentProgressing && cond.Reason == "ProgressDeadlineExceeded" {
			return what + " (it exceeded its progress deadline)"
		}
	}
	return what
}

// deploymentNeeds is how many of the want replicas of d must be available
// for its rollout to be over: all but the maxUnavailable of its rolling
// update (a percentage is rounded down, as the Deployment controller does),
// and one at least when it has replicas.
func deploymentNeeds(d *appsv1.Deployment, want int32) int32 {
	if want <= 0 {
		return 0
	}
	need := want
	if ru := d.Spec.Strategy.RollingUpdate; d.Spec.Strategy.Type == appsv1.RollingUpdateDeploymentStrategyType &&
		ru != nil && ru.MaxUnavailable != nil {
		if spare, err := intstr.GetScaledValueFromIntOrPercent(ru.MaxUnavailable, int(want), false); err == nil && spare > 0 {
			need = want - int32(min(spare, int(want)))
		}
	}
	return max(need, 1)
}

// statefulSetWaits is what `kubectl rollout status statefulset` waits for.
// With the OnDelete strategy the controller replaces no pod, so only the
// pods that run are counted.
func statefulSetWaits(s *appsv1.StatefulSet) string {
	if s.Generation > s.Status.ObservedGeneration {
		return notSeenYet
	}
	want := int32(1)
	if s.Spec.Replicas != nil {
		want = *s.Spec.Replicas
	}
	st := s.Status
	if st.ReadyReplicas < want {
		return fmt.Sprintf("%d of %d replicas are ready", st.ReadyReplicas, want)
	}
	if s.Spec.UpdateStrategy.Type == appsv1.OnDeleteStatefulSetStrategyType {
		return ""
	}
	if ru := s.Spec.UpdateStrategy.RollingUpdate; ru != nil && ru.Partition != nil && *ru.Partition > 0 {
		// Only the pods from the partition up are replaced.
		if toUpdate := want - *ru.Partition; st.UpdatedReplicas < toUpdate {
			return fmt.Sprintf("%d of %d replicas are updated", st.UpdatedReplicas, toUpdate)
		}
		return ""
	}
	if st.UpdateRevision != st.CurrentRevision {
		return fmt.Sprintf("%d of %d replicas are updated", st.UpdatedReplicas, want)
	}
	return ""
}

// daemonSetWaits is what `kubectl rollout status daemonset` waits for. With
// the OnDelete strategy the controller replaces no pod, so only the pods
// that run are counted.
func daemonSetWaits(d *appsv1.DaemonSet) string {
	if d.Generation > d.Status.ObservedGeneration {
		return notSeenYet
	}
	st := d.Status
	if d.Spec.UpdateStrategy.Type != appsv1.OnDeleteDaemonSetStrategyType && st.UpdatedNumberScheduled < st.DesiredNumberScheduled {
		return fmt.Sprintf("%d of %d pods are updated", st.UpdatedNumberScheduled, st.DesiredNumberScheduled)
	}
	if st.NumberAvailable < st.DesiredNumberScheduled {
		return fmt.Sprintf("%d of %d pods are available", st.NumberAvailable, st.DesiredNumberScheduled)
	}
	return ""
}

// quietWaiting are the reasons of a container that waits as every container
// does for a moment: they say nothing about why a rollout is late.
var quietWaiting = map[string]bool{"": true, "ContainerCreating": true, "PodInitializing": true}

// podProblemLimit bounds the message of a pod that cannot be scheduled.
const podProblemLimit = 200

// podProblem is the reason of one pod of the workload that cannot start:
// the newest pod that is not ready and whose container waits with a reason
// (ImagePullBackOff, CrashLoopBackOff), or that cannot be scheduled. "" when
// no pod says why, or the pods cannot be listed: the reason is a help, the
// counts of the workload are the answer.
func podProblem(ctx context.Context, c client.Reader, namespace string, labels *metav1.LabelSelector) string {
	selector, err := metav1.LabelSelectorAsSelector(labels)
	if err != nil || labels == nil || selector.Empty() {
		return ""
	}
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, client.InNamespace(namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return ""
	}
	// The newest first: after an apply they are the pods of the new revision.
	sort.SliceStable(pods.Items, func(i, j int) bool {
		return pods.Items[j].CreationTimestamp.Before(&pods.Items[i].CreationTimestamp)
	})
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.DeletionTimestamp != nil || podReady(pod) {
			continue
		}
		statuses := append(append([]corev1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...)
		for _, cs := range statuses {
			if w := cs.State.Waiting; w != nil && !quietWaiting[w.Reason] {
				return fmt.Sprintf("pod %s: container %s: %s (image %s)", pod.Name, cs.Name, w.Reason, cs.Image)
			}
		}
		for _, cond := range pod.Status.Conditions {
			if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionFalse {
				return fmt.Sprintf("pod %s: %s: %s", pod.Name, cond.Reason, cutMessage(cond.Message, podProblemLimit))
			}
		}
	}
	return ""
}

func podReady(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

// cutMessage is message on one line, cut to limit characters.
func cutMessage(message string, limit int) string {
	runes := []rune(strings.Join(strings.Fields(message), " "))
	if len(runes) <= limit {
		return string(runes)
	}
	return string(runes[:limit]) + "..."
}
