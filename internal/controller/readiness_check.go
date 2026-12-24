package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/readiness"
)

// readinessCheck is one readiness check of the cluster (internal/readiness):
// what it read, with the answers to its dry-run evictions, and its result.
type readinessCheck struct {
	snap  *readiness.Snapshot
	res   *readiness.Result
	rules *readiness.RuleSet
}

// check reads the cluster past the cache, sends a dry-run eviction for each
// pod the drain would move off the nodes of dryRun, and evaluates the rules
// with o: the live check before a cordon (dryRun is that node), the check
// asked for with the check-readiness annotation (every node), the periodic
// one (none). It changes nothing: a dry run is never persisted, and
// KubeVirt's eviction webhook marks no VMI for evacuation on one. The
// ClusterUpgrade and the node-settings rollout check alike.
func (d drainer) check(ctx context.Context, dryRun []string, o readiness.Options) (*readinessCheck, error) {
	log := logf.FromContext(ctx)
	snap, err := readiness.Collect(ctx, d.APIReader)
	if err != nil {
		return nil, fmt.Errorf("readiness check: %w", err)
	}
	if len(dryRun) > 0 {
		snap.DryRuns = map[string]readiness.DryRunAnswer{}
		for i := range snap.Pods {
			p := &snap.Pods[i]
			if !slices.Contains(dryRun, p.Spec.NodeName) || p.DeletionTimestamp != nil || !drainMoves(*p, d.Self) {
				continue
			}
			answer, ok, err := d.dryRunEvict(ctx, p.Namespace, p.Name)
			if err != nil {
				return nil, err
			}
			if ok {
				snap.DryRuns[p.Namespace+"/"+p.Name] = answer
			}
		}
	}
	rules, err := readiness.Builtin()
	if err != nil {
		log.Error(err, "the embedded readiness rules do not load: built-in findings only")
		rules = nil
	}
	if d.Self.Name != "" {
		o.Self = d.Self.String()
	}
	o.DryRun = len(dryRun) > 0
	o.Log = log
	res := readiness.Evaluate(snap, rules, o)
	if err != nil {
		res.Problems = append(res.Problems, readiness.Problem{ID: "rules", File: "rules/*.yaml",
			Reason: k4allv1alpha1.ReasonRuleCompileError, Message: err.Error()})
	}
	return &readinessCheck{snap: snap, res: res, rules: rules}, nil
}

// dryRunEvict asks the API server whether it would evict the pod now,
// without evicting it: dryRun=All in the URL and in the Eviction's
// deleteOptions (KubeVirt's webhook reads the latter). False for a pod gone
// meanwhile.
func (d drainer) dryRunEvict(ctx context.Context, namespace, name string) (readiness.DryRunAnswer, bool, error) {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	eviction := &policyv1.Eviction{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		DeleteOptions: &metav1.DeleteOptions{DryRun: []string{metav1.DryRunAll}}}
	err := d.SubResource("eviction").Create(ctx, p, eviction, client.DryRunAll)
	var status apierrors.APIStatus
	switch {
	case err == nil:
		return readiness.DryRunAnswer{Code: 201}, true, nil
	case apierrors.IsNotFound(err):
		return readiness.DryRunAnswer{}, false, nil
	case errors.As(err, &status):
		r := refusalOf(namespace+"/"+name, err)
		return readiness.DryRunAnswer{Code: r.Code, Message: r.Message}, true, nil
	}
	return readiness.DryRunAnswer{}, false, fmt.Errorf("dry-run eviction of %s/%s: %w", namespace, name, err)
}

// writeDrainReadiness writes on each Node the check looked at its part of
// the report: the annotation drain-readiness, for k4all-upgrade there. A
// merge patch of that key only, when drainReadinessValue says so. It is
// never removed: k4all-upgrade judges it by its age, so a node the check left
// out (done with the hop) keeps its last one. A check with no release (no
// targetRelease, none available: one asked for with check-readiness, or one
// awaiting a record's conditions) writes none: a verdict is about the drain
// for a release, and the nodes keep their last one there too.
//
// The check for a cluster patch alone (readiness.Options.ClusterOnly) looked
// at no node: its verdict, the cluster findings for the cluster patch's
// version, goes to the sync node only, where k4all-upgrade reads it before
// a sync (k4all#300). The other nodes keep their last one.
func writeDrainReadiness(ctx context.Context, c client.Writer, res *readiness.Result, nodes []corev1.Node, sync string) error {
	if res == nil || res.Report.Release == "" {
		return nil
	}
	log := logf.FromContext(ctx)
	cluster, clusterOnly := res.ClusterReadiness()
	for _, n := range nodes {
		d, ok := res.DrainReadiness(n.Name)
		if clusterOnly {
			d, ok = cluster, n.Name == sync
		}
		if !ok {
			continue
		}
		existing, had := n.Annotations[k4allv1alpha1.NodeDrainReadinessAnnotation]
		value, write, err := drainReadinessValue(d, existing, had)
		if err != nil {
			log.Error(err, "cannot write the drain-readiness annotation", "node", n.Name)
			continue
		}
		if !write {
			continue
		}
		patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]any{
			k4allv1alpha1.NodeDrainReadinessAnnotation: value}}})
		if err != nil {
			return err
		}
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: n.Name}}
		if err := c.Patch(ctx, node, client.RawPatch(types.MergePatchType, patch), client.FieldOwner(k4allFieldManager)); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("annotate node %s with %s: %w", n.Name, k4allv1alpha1.NodeDrainReadinessAnnotation, err)
		}
	}
	return nil
}

// drainReadinessRefresh is how old the drain-readiness annotation may get
// before a check writes it again with the same verdict. k4all-upgrade takes
// a verdict as fresh for 35 minutes: this keeps a wide margin, and a node
// held before its cordon, checked every 30 s, is not written at each check.
const drainReadinessRefresh = 10 * time.Minute

// drainReadinessValue is the annotation value of d, and whether to write it
// over existing (had: the node has one): when the verdict changed (all but
// at), when existing is drainReadinessRefresh old or ahead of d.At, and when
// it cannot be read (malformed, another format version).
func drainReadinessValue(d k4allv1alpha1.DrainReadiness, existing string, had bool) (string, bool, error) {
	value, err := d.Encode()
	if err != nil {
		return "", false, err
	}
	if !had {
		return value, true, nil
	}
	old, err := k4allv1alpha1.DecodeDrainReadiness(existing)
	if err != nil {
		return value, true, nil
	}
	age := d.At.Sub(old.At.Time)
	if age < 0 || age >= drainReadinessRefresh {
		return value, true, nil
	}
	same := d
	same.At = old.At
	unchanged, err := same.Encode()
	return value, err != nil || unchanged != existing, nil
}

// onlyDrainReadinessChanged tells whether a Node update changed nothing but
// the drain-readiness annotation the operator writes at each check: no
// reason to reconcile the upgrade again.
func onlyDrainReadinessChanged(old, updated client.Object) bool {
	a, aok := old.(*corev1.Node)
	b, bok := updated.(*corev1.Node)
	if !aok || !bok || a.Annotations[k4allv1alpha1.NodeDrainReadinessAnnotation] == b.Annotations[k4allv1alpha1.NodeDrainReadinessAnnotation] {
		return false
	}
	a, b = a.DeepCopy(), b.DeepCopy()
	for _, n := range []*corev1.Node{a, b} {
		delete(n.Annotations, k4allv1alpha1.NodeDrainReadinessAnnotation)
		n.ResourceVersion, n.ManagedFields, n.Generation = "", nil, 0
	}
	return equalJSON(a, b)
}

func equalJSON(a, b any) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && string(x) == string(y)
}

// snapshotObject is the object ref names in a check's snapshot, for its
// Events (kubectl describe finds them by uid); nil when the check did not
// read it.
func snapshotObject(s *readiness.Snapshot, ref k4allv1alpha1.ObjectRef) runtime.Object {
	if s == nil {
		return nil
	}
	is := func(m metav1.Object) bool { return m.GetNamespace() == ref.Namespace && m.GetName() == ref.Name }
	switch (schema.GroupKind{Group: ref.Group, Kind: ref.Kind}) {
	case schema.GroupKind{Kind: "Pod"}:
		for i := range s.Pods {
			if is(&s.Pods[i]) {
				return &s.Pods[i]
			}
		}
	case schema.GroupKind{Kind: "Node"}:
		for i := range s.Nodes {
			if is(&s.Nodes[i]) {
				return &s.Nodes[i]
			}
		}
	case schema.GroupKind{Kind: "PersistentVolumeClaim"}:
		for i := range s.PVCs {
			if is(&s.PVCs[i]) {
				return &s.PVCs[i]
			}
		}
	case schema.GroupKind{Group: "policy", Kind: "PodDisruptionBudget"}:
		for i := range s.PDBs {
			if is(&s.PDBs[i]) {
				return &s.PDBs[i]
			}
		}
	case schema.GroupKind{Group: "apps", Kind: "Deployment"}:
		for i := range s.Deployments {
			if is(&s.Deployments[i]) {
				return &s.Deployments[i]
			}
		}
	case schema.GroupKind{Group: "apps", Kind: "StatefulSet"}:
		for i := range s.StatefulSets {
			if is(&s.StatefulSets[i]) {
				return &s.StatefulSets[i]
			}
		}
	case schema.GroupKind{Group: "apps", Kind: "ReplicaSet"}:
		for i := range s.ReplicaSets {
			if is(&s.ReplicaSets[i]) {
				return &s.ReplicaSets[i]
			}
		}
	}
	for _, list := range [][]unstructured.Unstructured{s.VMs, s.VMIs, s.CNPGClusters, s.CephClusters, s.CephBlockPools, s.KubeVirts} {
		for i := range list {
			u := &list[i]
			if gk := u.GroupVersionKind().GroupKind(); gk.Group == ref.Group && gk.Kind == ref.Kind && is(u) {
				return u
			}
		}
	}
	return nil
}
