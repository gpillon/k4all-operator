package engine

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The kinds of workload whose rollout follows an apply (workloadsOf).
const (
	deploymentKind  = "Deployment"
	statefulSetKind = "StatefulSet"
	daemonSetKind   = "DaemonSet"
)

// DaemonSetKind is the kind of a DaemonSet in a WorkloadReference.
const DaemonSetKind = daemonSetKind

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
// difference for a Deployment (deploymentWaits) and one for a DaemonSet
// (daemonSetWaitsOnNodesUp). When one is not, waiting
// names the first and says what it waits for, with the reason of one of its
// pods that cannot start, and counts the others.
//
// c must read the API server, not a cache: right after an apply a cache
// still has the workload as it was, rolled out.
//
// gone tells that one of them is no longer in the cluster: waiting will
// not bring it back, only an apply.
//
// It reads the cluster as it is now. It says nothing about a rollout that
// ended earlier, so the caller asks only after an apply, and stops asking
// once the answer was yes. It sees one instant: a container that starts and
// crashes is available for a moment (ContainerRestarts).
func RolloutStatus(
	ctx context.Context, c client.Reader, workloads []k4allv1alpha1.WorkloadReference,
) (done bool, waiting string, gone bool) {
	var first string
	late := 0
	nodes := &nodesUp{}
	for _, ref := range workloads {
		what, missing := workloadWaits(ctx, c, ref, nodes)
		gone = gone || missing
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
		return true, "", false
	case 1:
		return false, first, gone
	}
	return false, fmt.Sprintf("%s (and %d more not rolled out)", first, late-1), gone
}

// workloadWaits says what the rollout of one workload waits for, "" when it
// is rolled out. A workload that is not there (gone), or cannot be read,
// waits. nodes is read for a DaemonSet whose counts are short.
func workloadWaits(
	ctx context.Context, c client.Reader, ref k4allv1alpha1.WorkloadReference, nodes *nodesUp,
) (waits string, gone bool) {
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
			if what != "" && what != notSeenYet {
				what = daemonSetWaitsOnNodesUp(ctx, c, d, nodes, what)
			}
		}
	default:
		return "", false // a kind this operator does not know: not waited for
	}
	switch {
	case errors.IsNotFound(err):
		return "it is not in the cluster", true
	case err != nil:
		return fmt.Sprintf("it cannot be read: %v", err), false
	case what == "":
		return "", false
	}
	if why := podProblem(ctx, c, ref.Namespace, selector); why != "" {
		return what + "; " + why, false
	}
	return what, false
}

// ContainerRestarts counts the restarts of the containers, init containers
// too, in the pods of the workloads. A pod that is being deleted is left
// out: it is on its way out, not restarting.
//
// RolloutStatus sees one instant. A container that starts, runs a few
// seconds and crashes is available in that instant, and again after each
// restart. The caller asks twice, some seconds apart: the same count on a
// rollout that is complete both times says that nothing restarted between
// the two looks.
func ContainerRestarts(ctx context.Context, c client.Reader, workloads []k4allv1alpha1.WorkloadReference) (int64, error) {
	var restarts int64
	for _, ref := range workloads {
		of, err := workloadSelector(ctx, c, ref)
		if err != nil {
			return 0, fmt.Errorf("%s %s/%s: %w", strings.ToLower(ref.Kind), ref.Namespace, ref.Name, err)
		}
		selector, err := metav1.LabelSelectorAsSelector(of)
		if err != nil || of == nil || selector.Empty() {
			continue // no selector to tell its pods by: never all the pods
		}
		pods := &corev1.PodList{}
		if err := c.List(ctx, pods, client.InNamespace(ref.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
			return 0, fmt.Errorf("the pods of %s %s/%s: %w", strings.ToLower(ref.Kind), ref.Namespace, ref.Name, err)
		}
		for i := range pods.Items {
			pod := &pods.Items[i]
			if pod.DeletionTimestamp != nil {
				continue
			}
			for _, cs := range pod.Status.InitContainerStatuses {
				restarts += int64(cs.RestartCount)
			}
			for _, cs := range pod.Status.ContainerStatuses {
				restarts += int64(cs.RestartCount)
			}
		}
	}
	return restarts, nil
}

// workloadSelector reads the selector of a workload's pods, nil for a kind
// this operator does not know.
func workloadSelector(ctx context.Context, c client.Reader, ref k4allv1alpha1.WorkloadReference) (*metav1.LabelSelector, error) {
	key := client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}
	switch ref.Kind {
	case deploymentKind:
		d := &appsv1.Deployment{}
		if err := c.Get(ctx, key, d); err != nil {
			return nil, err
		}
		return d.Spec.Selector, nil
	case statefulSetKind:
		s := &appsv1.StatefulSet{}
		if err := c.Get(ctx, key, s); err != nil {
			return nil, err
		}
		return s.Spec.Selector, nil
	case daemonSetKind:
		d := &appsv1.DaemonSet{}
		if err := c.Get(ctx, key, d); err != nil {
			return nil, err
		}
		return d.Spec.Selector, nil
	}
	return nil, nil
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

// daemonSetWaits is what `kubectl rollout status daemonset` waits for: the
// counts of its status, over every node that takes its pod. With the
// OnDelete strategy the controller replaces no pod, so only the pods that
// run are counted.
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

// nodesUp reads, once for a look at several workloads, which nodes are up.
type nodesUp struct {
	read bool
	up   map[string]bool
	err  error
}

// get tells for each node of the cluster whether it is up, and whether one
// of them is down.
func (n *nodesUp) get(ctx context.Context, c client.Reader) (up map[string]bool, someDown bool, err error) {
	if !n.read {
		n.read = true
		list := &corev1.NodeList{}
		if n.err = c.List(ctx, list); n.err == nil {
			n.up = make(map[string]bool, len(list.Items))
			for i := range list.Items {
				n.up[list.Items[i].Name] = !nodeDown(&list.Items[i])
			}
		}
	}
	for _, isUp := range n.up {
		someDown = someDown || !isUp
	}
	return n.up, someDown, n.err
}

// SomeNodeDown tells whether a node of the cluster is down (nodeDown).
func SomeNodeDown(ctx context.Context, c client.Reader) (bool, error) {
	_, down, err := (&nodesUp{}).get(ctx, c)
	return down, err
}

// nodeDown tells a node whose kubelet no longer reports: its Ready condition
// is Unknown (powered off, rebooting, cut off). Not a node that says itself
// that it is not ready: its kubelet runs, and its pods are expected to
// start. At a first install every node says so until the CNI's own
// DaemonSet runs on it, and leaving those nodes out would make the CNI
// Installed with no agent running.
func nodeDown(node *corev1.Node) bool {
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady {
			return cond.Status == corev1.ConditionUnknown
		}
	}
	return false
}

// daemonSetWaitsOnNodesUp is what the rollout of d waits for when the nodes
// that are down are left out; strict is what its counts say
// (daemonSetWaits), and is the answer whenever the nodes do not explain it.
//
// A pod on a node that is down cannot be replaced, and cannot be available,
// until the node is back: the counts of the DaemonSet stay short for as long
// as the node is in maintenance, and its component would be Failed for it.
// That a node is down is said elsewhere. So the rollout is over when every
// node that is up and takes the pod runs an available pod of the last
// revision, and the others that take it are down. The pods and the last
// revision are read only then: when a node is down and the counts are short.
//
// When the node comes back with its old pod, the DaemonSet controller
// replaces it. Nobody looks at that: the component is Installed by then.
func daemonSetWaitsOnNodesUp(ctx context.Context, c client.Reader, d *appsv1.DaemonSet, nodes *nodesUp, strict string) string {
	now := time.Now()
	runs, want, down := podsOnNodesUp(ctx, c, d, nodes, func(pod *corev1.Pod) bool {
		return podAvailable(pod, d.Spec.MinReadySeconds, now)
	})
	switch {
	case want <= 0:
		return strict
	case runs >= want:
		return ""
	}
	return fmt.Sprintf("%d of %d pods on the nodes that are up are updated and available (down: %s)", runs, want, someNames(down))
}

// podsOnNodesUp counts, while a node that takes the pod of d is down, the
// nodes that are up and take it (want), and those of them with a pod of the
// last revision that runs, as podRuns says it. down are the names of the
// nodes that are down. want 0: the nodes do not explain what the counts of d
// say.
func podsOnNodesUp(
	ctx context.Context, c client.Reader, d *appsv1.DaemonSet, nodes *nodesUp, podRuns func(*corev1.Pod) bool,
) (runs, want int, down []string) {
	up, someDown, err := nodes.get(ctx, c)
	// A pod on a node that should not run it: the counts do not say which
	// nodes they are about.
	if err != nil || !someDown || d.Status.NumberMisscheduled > 0 {
		return 0, 0, nil
	}
	selector, err := metav1.LabelSelectorAsSelector(d.Spec.Selector)
	if err != nil || selector.Empty() {
		return 0, 0, nil
	}
	revision := ""
	if d.Spec.UpdateStrategy.Type != appsv1.OnDeleteDaemonSetStrategyType {
		if revision = daemonSetRevision(ctx, c, d, selector); revision == "" {
			return 0, 0, nil
		}
	}
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, client.InNamespace(d.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return 0, 0, nil
	}
	rolledOut, isDown := map[string]bool{}, map[string]bool{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		node := pod.Spec.NodeName
		isUp, known := up[node]
		switch {
		case !metav1.IsControlledBy(pod, d) || !known:
			// Not its pod, or a pod of a node that is gone.
		case !isUp:
			isDown[node] = true
		case pod.DeletionTimestamp == nil && podRuns(pod) &&
			(revision == "" || pod.Labels[appsv1.DefaultDaemonSetUniqueLabelKey] == revision):
			rolledOut[node] = true
		}
	}
	if len(isDown) == 0 {
		return 0, 0, nil
	}
	// The nodes that take the pod and are up. None: nothing runs it.
	return len(rolledOut), int(d.Status.DesiredNumberScheduled) - len(isDown), slices.Sorted(maps.Keys(isDown))
}

// someNames is names in one line, the first three of them.
func someNames(names []string) string {
	if len(names) > 3 {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:3], ", "), len(names)-3)
	}
	return strings.Join(names, ", ")
}

// daemonSetRevision is the controller-revision-hash label of the pods of
// d's last revision, "" when it cannot be read.
func daemonSetRevision(ctx context.Context, c client.Reader, d *appsv1.DaemonSet, selector labels.Selector) string {
	revisions := &appsv1.ControllerRevisionList{}
	if err := c.List(ctx, revisions, client.InNamespace(d.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return ""
	}
	var last *appsv1.ControllerRevision
	for i := range revisions.Items {
		rev := &revisions.Items[i]
		if metav1.IsControlledBy(rev, d) && (last == nil || rev.Revision > last.Revision) {
			last = rev
		}
	}
	if last == nil {
		return ""
	}
	return last.Labels[appsv1.DefaultDaemonSetUniqueLabelKey]
}

// podAvailable tells a pod that has been ready for minReadySeconds.
func podAvailable(pod *corev1.Pod, minReadySeconds int32, now time.Time) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady {
			return cond.Status == corev1.ConditionTrue &&
				!cond.LastTransitionTime.Add(time.Duration(minReadySeconds)*time.Second).After(now)
		}
	}
	return false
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
func podProblem(ctx context.Context, c client.Reader, namespace string, of *metav1.LabelSelector) string {
	selector, err := metav1.LabelSelectorAsSelector(of)
	if err != nil || of == nil || selector.Empty() {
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
