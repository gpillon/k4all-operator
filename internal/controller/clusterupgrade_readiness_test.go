package controller

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/readiness"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// The readiness check of the ClusterUpgrade (OP-05): before each cordon,
// with dry-run evictions of the node's pods; on the check-readiness
// annotation, of every node's; every 30 minutes, with none.

// evictionCount counts the evictions the reconciler sends, the dry runs
// apart.
type evictionCount struct {
	mu        sync.Mutex
	dry, real int
}

func (e *evictionCount) get() (dry, real int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.dry, e.real
}

// countEvictions puts a client that counts the evictions under the
// reconciler.
func (b *upgradeTestbed) countEvictions() *evictionCount {
	b.t.Helper()
	ww, err := client.NewWithWatch(envtestConfig(b.t), client.Options{Scheme: gateScheme(b.t)})
	if err != nil {
		b.t.Fatal(err)
	}
	count := &evictionCount{}
	b.r.Client = interceptor.NewClient(ww, interceptor.Funcs{
		SubResourceCreate: func(ctx context.Context, c client.Client, sub string, obj, sobj client.Object, opts ...client.SubResourceCreateOption) error {
			if sub == "eviction" {
				o := (&client.SubResourceCreateOptions{}).ApplyOptions(opts)
				count.mu.Lock()
				if len(o.DryRun) > 0 {
					count.dry++
				} else {
					count.real++
				}
				count.mu.Unlock()
			}
			return c.SubResource(sub).Create(ctx, obj, sobj, opts...)
		},
	})
	return count
}

// recordedEvent is an Event the reconciler recorded.
type recordedEvent struct {
	regarding, related, eventType, reason, note string
}

// eventLog is an events.EventRecorder that keeps the Events.
type eventLog struct {
	mu     sync.Mutex
	events []recordedEvent
}

func objectKey(o runtime.Object) string {
	m, ok := o.(metav1.Object)
	if o == nil || !ok {
		return ""
	}
	kind := o.GetObjectKind().GroupVersionKind().Kind
	if kind == "" {
		kind = reflect.TypeOf(o).Elem().Name()
	}
	if m.GetNamespace() == "" {
		return kind + " " + m.GetName()
	}
	return kind + " " + m.GetNamespace() + "/" + m.GetName()
}

func (l *eventLog) Eventf(regarding, related runtime.Object, eventType, reason, _, note string, args ...interface{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, recordedEvent{objectKey(regarding), objectKey(related), eventType, reason, fmt.Sprintf(note, args...)})
}

func (l *eventLog) take() []recordedEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.events
	l.events = nil
	return out
}

// annotate sets an annotation on the ClusterUpgrade.
func (b *upgradeTestbed) annotate(key, value string) {
	b.t.Helper()
	cu := &k4allv1alpha1.ClusterUpgrade{}
	if err := b.c.Get(context.Background(), types.NamespacedName{Name: k4allv1alpha1.ClusterUpgradeName}, cu); err != nil {
		b.t.Fatal(err)
	}
	if cu.Annotations == nil {
		cu.Annotations = map[string]string{}
	}
	cu.Annotations[key] = value
	if err := b.c.Update(context.Background(), cu); err != nil {
		b.t.Fatal(err)
	}
}

// verdict is the drain-readiness annotation of a node.
func (b *upgradeTestbed) verdict(name string) (k4allv1alpha1.DrainReadiness, string) {
	b.t.Helper()
	value, ok := b.node(name).Annotations[k4allv1alpha1.NodeDrainReadinessAnnotation]
	if !ok {
		b.t.Fatalf("%s has no %s annotation", name, k4allv1alpha1.NodeDrainReadinessAnnotation)
	}
	d, err := k4allv1alpha1.DecodeDrainReadiness(value)
	if err != nil {
		b.t.Fatalf("%s: %v", name, err)
	}
	return d, value
}

func TestClusterUpgrade_CheckReadinessSendsDryRunEvictionsOnly(t *testing.T) {
	b := newUpgradeTestbed(t,
		upgradeNode("cu-cp", "bootstrap", "v2.5.0"),
		upgradeNode("cu-w", "worker", "v2.5.0"))
	count := b.countEvictions()
	b.reconcile()
	app := b.pod("app")
	b.runningPod(app, map[string]string{"app": "web"})
	debug := b.barePod("debug-y")
	b.operatorPod("k4all-operator", "cu-w")
	if dry, real := count.get(); dry+real != 0 {
		t.Fatalf("%d dry-run and %d evictions before the ask", dry, real)
	}

	b.annotate(k4allv1alpha1.ClusterUpgradeCheckReadinessAnnotation, "now")
	cu := b.reconcile()

	if v, ok := cu.Annotations[k4allv1alpha1.ClusterUpgradeCheckReadinessAnnotation]; ok {
		t.Errorf("check-readiness annotation %q left after the check", v)
	}
	r := cu.Status.Readiness
	if r == nil || !r.DryRun || r.Release != nextRelease || len(r.Nodes) != 2 {
		t.Fatalf("readiness = %+v, want a dry-run report for v2.6.0 on both nodes", r)
	}
	if dry, real := count.get(); dry != 2 || real != 0 {
		t.Errorf("%d dry-run evictions and %d evictions, want 2 dry runs (app, debug-y; not the operator) and none", dry, real)
	}
	for _, p := range []*corev1.Pod{app, debug} {
		got := &corev1.Pod{}
		if err := b.c.Get(context.Background(), client.ObjectKeyFromObject(p), got); err != nil {
			t.Fatalf("%s: %v", p.Name, err)
		}
		if got.UID != p.UID || got.DeletionTimestamp != nil {
			t.Errorf("%s: uid %s (was %s), deletionTimestamp %v: a dry run changed it", p.Name, got.UID, p.UID, got.DeletionTimestamp)
		}
	}
	evts := &corev1.EventList{}
	if err := b.c.List(context.Background(), evts, client.InNamespace("default")); err != nil {
		t.Fatal(err)
	}
	for _, e := range evts.Items {
		if e.Reason == "Evicted" {
			t.Errorf("Evicted event: %+v", e)
		}
	}
	if n := b.node("cu-cp"); n.Spec.Unschedulable {
		t.Errorf("cu-cp cordoned by a check")
	}
	// The bare pod blocks cu-cp's drain: the report and the verdict say so.
	if got := r.Nodes[0]; got.Name != "cu-cp" || got.Summary.Blocks != 1 {
		t.Errorf("report of %s: %+v", got.Name, got.Summary)
	}
}

// Every 30 minutes, while a release is available or an upgrade runs, the
// report and each Node's verdict are refreshed: static analysis only, no
// eviction.
func TestClusterUpgrade_ChecksEveryThirtyMinutesWithoutEvicting(t *testing.T) {
	b := newUpgradeTestbed(t,
		upgradeNode("cu-cp", "bootstrap", "v2.5.0"),
		upgradeNode("cu-w", "worker", "v2.5.0"))
	count := b.countEvictions()
	clock := time.Now().UTC().Truncate(time.Second)
	b.r.Now = func() time.Time { return clock }
	b.barePod("debug-x")

	cu := b.reconcile()
	if r := cu.Status.Readiness; r == nil || r.DryRun || !r.CheckedAt.Time.Equal(clock) || r.Release != nextRelease {
		t.Fatalf("readiness = %+v, want a static report at %v", r, clock)
	}
	cp, value := b.verdict("cu-cp")
	if cp.V != 1 || !cp.At.Time.Equal(clock) || cp.Release != nextRelease || cp.Blocks != 1 || len(cp.First) != 1 ||
		!strings.HasPrefix(cp.First[0], "BarePod default/debug-x: ") || len(value) > k4allv1alpha1.DrainReadinessMaxBytes {
		t.Errorf("cu-cp verdict = %s", value)
	}
	if w, value := b.verdict("cu-w"); w.Blocks != 0 || len(w.First) != 0 || !strings.Contains(value, `"first":[]`) {
		t.Errorf("cu-w verdict = %s", value)
	}

	clock = clock.Add(10 * time.Minute)
	res, err := b.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: k4allv1alpha1.ClusterUpgradeName}})
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > 20*time.Minute {
		t.Errorf("requeue after %v, want at most the 20 minutes to the next check", res.RequeueAfter)
	}
	if cp, _ := b.verdict("cu-cp"); !cp.At.Time.Equal(clock.Add(-10 * time.Minute)) {
		t.Errorf("verdict rewritten after 10 minutes: %v", cp.At)
	}

	clock = clock.Add(21 * time.Minute)
	cu = b.reconcile()
	if r := cu.Status.Readiness; r == nil || !r.CheckedAt.Time.Equal(clock) {
		t.Errorf("readiness checked at %v after 31 minutes, want %v", r, clock)
	}
	for _, n := range []string{"cu-cp", "cu-w"} {
		if d, _ := b.verdict(n); !d.At.Time.Equal(clock) {
			t.Errorf("%s verdict at %v, want the new check's %v", n, d.At, clock)
		}
	}
	if dry, real := count.get(); dry+real != 0 {
		t.Errorf("%d dry-run and %d evictions from the periodic checks, want none", dry, real)
	}
}

// A check asked for on a cluster with no release ahead (no targetRelease,
// none available) is reported on the ClusterUpgrade, but writes no verdict
// on the Nodes: a verdict is about a drain for a release, and there is none.
// A verdict already on a node stays as it is (k4all-operator#112).
func TestClusterUpgrade_CheckWithNoReleaseWritesNoVerdict(t *testing.T) {
	// A verdict of an earlier check that had no release (v0.7.0 wrote one).
	const earlier = `{"v":1,"at":"2026-11-30T10:00:00Z","release":"","blocks":0,"disrupts":0,"first":[]}`
	b := newUpgradeTestbed(t,
		upgradeNode("cu-cp", "bootstrap", nextRelease, k4allv1alpha1.NodeDrainReadinessAnnotation, earlier),
		upgradeNode("cu-w", "worker", nextRelease))
	clock := time.Now().UTC().Truncate(time.Second)
	b.r.Now = func() time.Time { return clock }
	cu := b.reconcile()
	if len(cu.Status.AvailableReleases) != 0 || cu.Spec.TargetRelease != "" || cu.Status.Readiness != nil {
		t.Fatalf("availableReleases %+v, targetRelease %q, readiness %+v: want none of them",
			cu.Status.AvailableReleases, cu.Spec.TargetRelease, cu.Status.Readiness)
	}
	b.barePod("debug-z")

	b.annotate(k4allv1alpha1.ClusterUpgradeCheckReadinessAnnotation, "now")
	cu = b.reconcile()

	if v, ok := cu.Annotations[k4allv1alpha1.ClusterUpgradeCheckReadinessAnnotation]; ok {
		t.Errorf("check-readiness annotation %q left after the check", v)
	}
	r := cu.Status.Readiness
	if r == nil || !r.CheckedAt.Time.Equal(clock) || !r.DryRun || r.Release != "" || len(r.Nodes) != 2 {
		t.Fatalf("readiness = %+v, want a dry-run report at %v for no release on both nodes", r, clock)
	}
	if got := r.Nodes[0]; got.Name != "cu-cp" || got.Summary.Blocks != 1 {
		t.Errorf("report of %s: %+v, want the bare pod", got.Name, got.Summary)
	}
	if cu.Status.Phase != k4allv1alpha1.ClusterUpgradeIdle {
		t.Errorf("phase %s, want Idle", cu.Status.Phase)
	}
	for _, c := range []string{k4allv1alpha1.ConditionBlocked, k4allv1alpha1.ConditionRulesInvalid} {
		if got := meta.FindStatusCondition(cu.Status.Conditions, c); got == nil || got.Status != metav1.ConditionFalse {
			t.Errorf("condition %s = %+v, want False", c, got)
		}
	}
	if v, ok := b.node("cu-w").Annotations[k4allv1alpha1.NodeDrainReadinessAnnotation]; ok {
		t.Errorf("cu-w got a verdict for no release: %s", v)
	}
	if v := b.node("cu-cp").Annotations[k4allv1alpha1.NodeDrainReadinessAnnotation]; v != earlier {
		t.Errorf("cu-cp verdict = %s, want the earlier one kept: %s", v, earlier)
	}
}

// Before the cordon the next node is checked with dry runs; a finding that
// blocks holds it, with one DrainBlocked Event on the ClusterUpgrade and one
// on the object, and the condition Blocked. Once it is gone the node is
// cordoned.
func TestClusterUpgrade_HoldsTheNodeWithAnEventPerBlocker(t *testing.T) {
	b := newUpgradeTestbed(t,
		upgradeNode("cu-cp", "bootstrap", "v2.5.0"),
		upgradeNode("cu-w", "worker", "v2.5.0"))
	events := &eventLog{}
	b.r.Recorder = events
	count := b.countEvictions()
	b.reconcile()
	debug := b.barePod("debug-x")
	b.pod("app")
	b.targetNextRelease()

	cu := b.reconcile()
	if n := b.node("cu-cp"); n.Spec.Unschedulable {
		t.Fatalf("cu-cp cordoned with a bare pod on it")
	}
	cp := cu.Status.Nodes[0]
	if cp.Phase != k4allv1alpha1.NodeUpgradePending || cp.Reason != k4allv1alpha1.NodeReasonDrainBlocked ||
		len(cp.Blockers) != 1 || cp.Blockers[0].Kind != readiness.KindBarePod || cp.Blockers[0].Object.Name != "debug-x" {
		t.Errorf("cu-cp = %s/%s %+v", cp.Phase, cp.Reason, cp.Blockers)
	}
	if c := meta.FindStatusCondition(cu.Status.Conditions, k4allv1alpha1.ConditionBlocked); c == nil ||
		c.Status != metav1.ConditionTrue || c.Reason != string(k4allv1alpha1.NodeReasonDrainBlocked) {
		t.Errorf("Blocked = %+v", c)
	}
	if r := cu.Status.Readiness; r == nil || !r.DryRun {
		t.Errorf("readiness = %+v, want the live check's, with dry runs", r)
	}
	if dry, real := count.get(); dry != 2 || real != 0 {
		t.Errorf("%d dry runs, %d evictions; want one dry run per pod of cu-cp and no eviction", dry, real)
	}
	got := events.take()
	want := map[string]bool{"ClusterUpgrade k4all": true, "Pod default/debug-x": true}
	for _, e := range got {
		if e.eventType != corev1.EventTypeWarning || e.reason != "DrainBlocked" || !strings.Contains(e.note, "BarePod default/debug-x") {
			t.Errorf("event %+v", e)
		}
		delete(want, e.regarding)
	}
	if len(got) != 2 || len(want) != 0 {
		t.Errorf("events %+v, want one on the ClusterUpgrade and one on the pod", got)
	}

	b.reconcile()
	if again := events.take(); len(again) != 0 {
		t.Errorf("events at the next reconcile: %+v, want none (once per blocker)", again)
	}

	if err := b.c.Delete(context.Background(), debug, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	cu = b.reconcile()
	if n := b.node("cu-cp"); !n.Spec.Unschedulable {
		t.Errorf("cu-cp not cordoned once the bare pod is gone")
	}
	if c := meta.FindStatusCondition(cu.Status.Conditions, k4allv1alpha1.ConditionBlocked); c == nil || c.Status != metav1.ConditionFalse {
		t.Errorf("Blocked = %+v, want False", c)
	}
	if cp := cu.Status.Nodes[0]; len(cp.Blockers) != 0 || cp.Reason != "" {
		t.Errorf("cu-cp = %+v, want its blockers emptied", cp)
	}
	// Each reconcile checks again: two pods held twice, then app alone.
	if dry, real := count.get(); real != 0 || dry != 5 {
		t.Errorf("%d dry runs, %d evictions: want a dry run per pod at each check before the cordon, and no eviction yet", dry, real)
	}
}
