package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	resourcehelper "k8s.io/component-helpers/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
	"github.com/gpillon/k4all-operator/internal/drain"
	"github.com/gpillon/k4all-operator/internal/nodesettings"
	"github.com/gpillon/k4all-operator/internal/readiness"
)

// drainer reads and evicts the pods of a node the operator drains: for a
// ClusterUpgrade hop and for a node-settings step, with the same rules.
type drainer struct {
	client.Client
	// APIReader lists the pods of a node without caching every pod.
	APIReader client.Reader
	// Self is the operator's own pod: the drain never counts it.
	Self types.NamespacedName
}

// pods is podsToEvict as the drain package sees them.
func (d drainer) pods(ctx context.Context, nodeName string) ([]drain.Pod, error) {
	pods, err := d.podsToEvict(ctx, nodeName)
	if err != nil {
		return nil, err
	}
	out := make([]drain.Pod, 0, len(pods))
	for _, p := range pods {
		out = append(out, drain.Pod{Namespace: p.Namespace, Name: p.Name, UID: p.UID, Created: p.CreationTimestamp.Time,
			Terminating: p.DeletionTimestamp != nil, NoController: declaresNoController(p)})
	}
	return out, nil
}

// staying are the pods of nodeName that its drain leaves there, and why
// (readiness.Stay): on the only control plane of several nodes, those that no
// other node can take. Nothing is read for any other node.
func (d drainer) staying(ctx context.Context, nodes []corev1.Node, nodeName string, now time.Time) (map[string]string, error) {
	if !readiness.OnlyControlPlane(nodes, nodeName) {
		return nil, nil
	}
	snap, err := readiness.CollectPlacement(ctx, d.APIReader)
	if err != nil {
		return nil, fmt.Errorf("which pods stay on %s: %w", nodeName, err)
	}
	return readiness.Stay(snap, nodeName, now), nil
}

// apiHere is why the operator's own pod stays on the only control plane.
const apiHere = "the API is on this node alone"

// markStaying marks the pods of nodeName that stay (staying). It reads the
// cluster again at each look, so a pod whose last other node is lost while the
// node is drained stays from then on.
func (d drainer) markStaying(ctx context.Context, nodes []corev1.Node, nodeName string, pods []drain.Pod, now time.Time) error {
	if len(pods) == 0 {
		return nil
	}
	stay, err := d.staying(ctx, nodes, nodeName, now)
	if err != nil {
		return err
	}
	for i := range pods {
		pods[i].Stays = stay[pods[i].String()]
	}
	return nil
}

// self is the operator's own pod and its node; nil when Self is not set or
// the pod cannot be read (it is then never evicted).
func (d drainer) self(ctx context.Context) *drain.Self {
	if d.Self.Name == "" {
		return nil
	}
	p := &corev1.Pod{}
	if err := d.APIReader.Get(ctx, d.Self, p); err != nil || p.Spec.NodeName == "" {
		return nil
	}
	return &drain.Self{Node: p.Spec.NodeName, Pod: drain.Pod{Namespace: p.Namespace, Name: p.Name,
		Created: p.CreationTimestamp.Time, Terminating: p.DeletionTimestamp != nil}}
}

// podsToEvict lists the pods the drain moves off nodeName: not the
// DaemonSet ones (they would come back), not the static ones, not finished
// ones, not the operator itself. Terminating pods count, as they are still
// there.
func (d drainer) podsToEvict(ctx context.Context, nodeName string) ([]corev1.Pod, error) {
	pods, err := d.podsOn(ctx, nodeName)
	if err != nil {
		return nil, err
	}
	out := make([]corev1.Pod, 0, len(pods))
	for _, p := range pods {
		if drainMoves(p, d.Self) {
			out = append(out, p)
		}
	}
	return out, nil
}

// podsOn lists every pod bound to nodeName.
func (d drainer) podsOn(ctx context.Context, nodeName string) ([]corev1.Pod, error) {
	pods := &corev1.PodList{}
	if err := d.APIReader.List(ctx, pods, client.MatchingFields{"spec.nodeName": nodeName}); err != nil {
		return nil, fmt.Errorf("list pods on %s: %w", nodeName, err)
	}
	out := make([]corev1.Pod, 0, len(pods.Items))
	for _, p := range pods.Items {
		if p.Spec.NodeName == nodeName { // the fake client ignores field selectors
			out = append(out, p)
		}
	}
	return out, nil
}

// loadOf is what the pods of a node take of it, as kubelet counts them when
// it starts: all but the finished ones. stays is the part of the pods that a
// drain leaves there: the static and the DaemonSet ones, and those of kept
// (staying).
func loadOf(pods []corev1.Pod, kept map[string]string) (all, stays nodesettings.Load) {
	add := func(l *nodesettings.Load, requests corev1.ResourceList) {
		l.Pods++
		l.CPU += requests.Cpu().MilliValue()
		l.Memory += requests.Memory().Value()
		for size, bytes := range hugepagesOf(requests) {
			if l.Hugepages == nil {
				l.Hugepages = map[string]int64{}
			}
			l.Hugepages[size] += bytes
		}
	}
	for i := range pods {
		p := &pods[i]
		if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		requests := resourcehelper.PodRequests(p, resourcehelper.PodResourcesOptions{})
		add(&all, requests)
		if _, mirror := p.Annotations[corev1.MirrorPodAnnotationKey]; mirror || ownedByDaemonSet(*p) || kept[p.Namespace+"/"+p.Name] != "" {
			add(&stays, requests)
		}
	}
	return all, stays
}

// roomOf is what n has for its pods now.
func roomOf(n *corev1.Node) nodesettings.Room {
	a := n.Status.Allocatable
	return nodesettings.Room{Pods: a.Pods().Value(), CPU: a.Cpu().MilliValue(), Memory: a.Memory().Value(), Hugepages: hugepagesOf(a)}
}

// hugepagesOf is the hugepages in list (bytes) by page size.
func hugepagesOf(list corev1.ResourceList) map[string]int64 {
	out := map[string]int64{}
	for name, q := range list {
		if size, ok := strings.CutPrefix(string(name), corev1.ResourceHugePagesPrefix); ok {
			out[size] = q.Value()
		}
	}
	return out
}

// drainMoves tells whether the drain moves p off its node: not a finished,
// static (mirror) or DaemonSet pod, nor the operator itself.
func drainMoves(p corev1.Pod, self types.NamespacedName) bool {
	if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed ||
		(p.Namespace == self.Namespace && p.Name == self.Name) {
		return false
	}
	if _, mirror := p.Annotations[corev1.MirrorPodAnnotationKey]; mirror {
		return false
	}
	return !ownedByDaemonSet(p)
}

// declaresNoController tells whether no ownerReference of p is its
// controller, so nothing recreates it once evicted: `kubectl drain` refuses
// it without --force (unreplicatedFilter, k8s.io/kubectl pkg/drain). A
// finished, static (mirror) or terminating pod does not count.
func declaresNoController(p corev1.Pod) bool {
	if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed || p.DeletionTimestamp != nil {
		return false
	}
	if _, mirror := p.Annotations[corev1.MirrorPodAnnotationKey]; mirror {
		return false
	}
	return metav1.GetControllerOf(&p) == nil
}

// agentsNotReady lists the DaemonSet pods and the etcd member on nodeName that
// are not Ready, and since when. None for "". One that is being deleted does not count: its
// DaemonSet makes the next.
func (d drainer) agentsNotReady(ctx context.Context, nodeName string) ([]clusterupgrade.AgentPod, error) {
	if nodeName == "" {
		return nil, nil
	}
	pods := &corev1.PodList{}
	if err := d.APIReader.List(ctx, pods, client.MatchingFields{"spec.nodeName": nodeName}); err != nil {
		return nil, fmt.Errorf("list pods on %s: %w", nodeName, err)
	}
	var out []clusterupgrade.AgentPod
	for _, p := range pods.Items {
		// The fake client ignores field selectors.
		if p.Spec.NodeName != nodeName || (!ownedByDaemonSet(p) && !readiness.IsEtcdMember(&p)) || p.DeletionTimestamp != nil {
			continue
		}
		since, ready := p.CreationTimestamp.Time, false
		for _, c := range p.Status.Conditions {
			if c.Type == corev1.PodReady {
				since, ready = c.LastTransitionTime.Time, c.Status == corev1.ConditionTrue
			}
		}
		if !ready {
			out = append(out, clusterupgrade.AgentPod{Namespace: p.Namespace, Name: p.Name, Since: since})
		}
	}
	return out, nil
}

func ownedByDaemonSet(p corev1.Pod) bool {
	for _, o := range p.OwnerReferences {
		if o.Kind == "DaemonSet" {
			return true
		}
	}
	return false
}

// evict asks the API server to evict the pods Decide chose (namespace/name).
// It returns why evictions were refused: a PodDisruptionBudget refusing one
// (429) is retried at the next reconcile, until the drain timeout.
func (d drainer) evict(ctx context.Context, pods []string, seen []drain.Pod) ([]string, error) {
	refused, err := d.evictions(ctx, pods, seen)
	return drain.Causes(refused), err
}

// evictions is evict, with each refusal: the pod, the answer, the budget.
// seen are the pods as Decide saw them: one that has its name from another pod
// since is not evicted (409), and the next reconcile looks at it.
func (d drainer) evictions(ctx context.Context, pods []string, seen []drain.Pod) ([]drain.Refusal, error) {
	log := logf.FromContext(ctx)
	uids := map[string]types.UID{}
	for _, p := range seen {
		uids[p.String()] = p.UID
	}
	var refused []drain.Refusal
	for _, key := range pods {
		namespace, name, _ := strings.Cut(key, "/")
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
		eviction := &policyv1.Eviction{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
		if uid := uids[key]; uid != "" {
			eviction.DeleteOptions = &metav1.DeleteOptions{Preconditions: metav1.NewUIDPreconditions(string(uid))}
		}
		err := d.SubResource("eviction").Create(ctx, p, eviction)
		switch {
		case err == nil, apierrors.IsNotFound(err), apierrors.IsConflict(err):
		case apierrors.IsTooManyRequests(err):
			r := refusalOf(key, err)
			log.Info("eviction refused for now", "pod", key, "reason", r.Why)
			refused = append(refused, r)
		default:
			return refused, fmt.Errorf("evict %s: %w", key, err)
		}
	}
	return refused, nil
}

// disruptionBudgetCause is how the eviction API names the budget it applies,
// e.g. "The disruption budget calico-apiserver needs 1 healthy pods and has 0 currently".
var disruptionBudgetCause = regexp.MustCompile(`^The disruption budget (\S+) (.+)$`)

// refusalOf is the refused eviction of pod (namespace/name): the answer, the
// budget the API server names, and why in the drain's words, e.g. "PDB
// db/pg-primary needs 1 healthy pods and has 1 currently".
func refusalOf(pod string, err error) drain.Refusal {
	namespace, _, _ := strings.Cut(pod, "/")
	r := drain.Refusal{Pod: pod, Message: err.Error(), Why: err.Error()}
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		s := status.Status()
		r.Code, r.Message = s.Code, s.Message
		if s.Details != nil {
			for _, c := range s.Details.Causes {
				if m := disruptionBudgetCause.FindStringSubmatch(c.Message); m != nil {
					r.Message, r.PDB = c.Message, namespace+"/"+m[1]
					r.Why = fmt.Sprintf("PDB %s/%s %s", namespace, m[1], m[2])
					break
				}
			}
		}
	}
	return r
}

// unhealthyPDBs lists, sorted, the PodDisruptionBudgets with fewer healthy
// pods than they want, among the ones the disruption controller has seen.
// A budget that expects no pod is left out: it selects none (its workload
// is gone, or scaled to zero), so it refuses no eviction and has no healthy
// pods to get back; waiting for it would only cost the settle time (#123).
func (d drainer) unhealthyPDBs(ctx context.Context) ([]drain.PDB, error) {
	list := &policyv1.PodDisruptionBudgetList{}
	if err := d.List(ctx, list); err != nil {
		return nil, fmt.Errorf("list PodDisruptionBudgets: %w", err)
	}
	out := make([]drain.PDB, 0, len(list.Items))
	for _, p := range list.Items {
		if p.Status.ObservedGeneration < p.Generation || p.Status.CurrentHealthy >= p.Status.DesiredHealthy ||
			p.Status.ExpectedPods == 0 {
			continue
		}
		out = append(out, drain.PDB{Namespace: p.Namespace, Name: p.Name,
			Healthy: p.Status.CurrentHealthy, Desired: p.Status.DesiredHealthy})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Namespace+"/"+out[i].Name < out[j].Namespace+"/"+out[j].Name
	})
	return out, nil
}

// evictSelf evicts the operator's own pod (k4all#97) and tells whether it
// is on its way out. A refusal or an error is only logged: the drain goes
// on without it, and the operator goes down with the node, as before.
func evictSelf(ctx context.Context, d drainer, pods []string) bool {
	log := logf.FromContext(ctx)
	refused, err := d.evict(ctx, pods, nil)
	switch {
	case err != nil:
		log.Error(err, "cannot evict the operator's own pod: it stays on the node")
		return false
	case len(refused) > 0:
		log.Info("the operator's own pod may not be evicted: it stays on the node", "reason", strings.Join(refused, "; "))
		return false
	}
	log.Info("evicted the operator's own pod: the next leader goes on", "pod", strings.Join(pods, ","))
	return true
}

// fieldChangedAt is when the field at path of o was last changed, as its
// managedFields tell: the last write of a manager that owns the field. That is
// never before its last change, and after it when the manager has changed
// another field since. Zero when they do not tell.
func fieldChangedAt(o client.Object, path ...string) time.Time {
	var at time.Time
	for _, entry := range o.GetManagedFields() {
		if entry.Subresource == "" && entry.Time != nil && entry.FieldsV1 != nil && ownsField(entry.FieldsV1.GetRawBytes(), path) {
			at = latest(at, entry.Time.Time)
		}
	}
	return at
}

// ownsField tells whether fields, a FieldsV1, holds the field at path, or a
// field above it as a whole.
func ownsField(fields []byte, path []string) bool {
	for i, name := range path {
		var in map[string]json.RawMessage
		if json.Unmarshal(fields, &in) != nil {
			return false
		}
		if len(in) == 0 {
			return i > 0
		}
		next, ok := in["f:"+name]
		if !ok {
			return false
		}
		fields = next
	}
	return true
}
