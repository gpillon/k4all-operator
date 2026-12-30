package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/readiness"
	"github.com/gpillon/k4all-operator/internal/remediation"
)

// The remediations on a real API server (OP-06): the record is written on
// its target with the change, so a manager that stops before the status
// write, or a ClusterUpgrade deleted meanwhile, loses nothing.

var webPDB = k4allv1alpha1.ObjectRef{Group: "policy", Kind: "PodDisruptionBudget", Namespace: "default", Name: "web"}

// relaxForNode is the remediation heldByABudget approves.
const relaxForNode = "pdb-relax-for-node"

// heldByABudget is a testbed whose cu-cp runs web-0, under a budget that
// never allows a disruption, with pdb-relax-for-node approved for it.
func heldByABudget(t *testing.T) *upgradeTestbed {
	b := newUpgradeTestbed(t,
		upgradeNode("cu-cp", "bootstrap", "v2.5.0"),
		upgradeNode("cu-w", "worker", "v2.5.0"))
	b.reconcile()
	b.runningPod(b.pod("web-0"), map[string]string{"app": "web"})
	b.pdb("web", map[string]string{"app": "web"}, policyv1.PodDisruptionBudgetStatus{
		DisruptionsAllowed: 0, CurrentHealthy: 1, DesiredHealthy: 1, ExpectedPods: 1})
	cu := &k4allv1alpha1.ClusterUpgrade{}
	if err := b.c.Get(context.Background(), types.NamespacedName{Name: k4allv1alpha1.ClusterUpgradeName}, cu); err != nil {
		t.Fatal(err)
	}
	cu.Spec.TargetRelease = nextRelease
	cu.Spec.Approvals = []k4allv1alpha1.RemediationApproval{{Remediation: "pdb-relax-for-node", Target: webPDB,
		Decision: k4allv1alpha1.ApprovalApply, Release: nextRelease}}
	if err := b.c.Update(context.Background(), cu); err != nil {
		t.Fatal(err)
	}
	return b
}

// observeBudget does what the disruption controller (absent from envtest)
// does after a change of the budget's spec: its status follows it.
func (b *upgradeTestbed) observeBudget(name string, allowed, desired int32) {
	b.t.Helper()
	p := b.budget(name)
	p.Status.ObservedGeneration, p.Status.DisruptionsAllowed, p.Status.DesiredHealthy = p.Generation, allowed, desired
	if err := b.c.Status().Update(context.Background(), p); err != nil {
		b.t.Fatal(err)
	}
}

func (b *upgradeTestbed) budget(name string) *policyv1.PodDisruptionBudget {
	b.t.Helper()
	p := &policyv1.PodDisruptionBudget{}
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, p); err != nil {
		b.t.Fatal(err)
	}
	return p
}

func recordsOnBudget(t *testing.T, p *policyv1.PodDisruptionBudget) []k4allv1alpha1.RemediationRecord {
	t.Helper()
	value, ok := p.Annotations[k4allv1alpha1.RemediationsAnnotation]
	if !ok {
		return nil
	}
	recs, err := k4allv1alpha1.DecodeRemediationRecords(value)
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

func findRecord(cu k4allv1alpha1.ClusterUpgrade, id string) *k4allv1alpha1.RemediationRecordStatus {
	for i := range cu.Status.Remediations {
		if cu.Status.Remediations[i].ID == id {
			return &cu.Status.Remediations[i]
		}
	}
	return nil
}

// failingStatusWrites is a client whose ClusterUpgrade status writes fail:
// the manager stops between the actions and the status write.
func failingStatusWrites(t *testing.T) client.Client {
	t.Helper()
	ww, err := client.NewWithWatch(envtestConfig(t), client.Options{Scheme: gateScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	return interceptor.NewClient(ww, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if _, ok := obj.(*k4allv1alpha1.ClusterUpgrade); ok && sub == "status" {
				return errors.New("the manager stopped")
			}
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		},
	})
}

func TestClusterUpgrade_RecordsSurviveARestartBeforeTheStatusWrite(t *testing.T) {
	b := heldByABudget(t)
	events := &eventLog{}
	normal := b.r.Client
	b.r.Client = failingStatusWrites(t)
	if _, err := b.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: k4allv1alpha1.ClusterUpgradeName}}); err == nil {
		t.Fatal("the status write went through")
	}

	// The change and its record are on the budget; the status knows nothing.
	pdb := b.budget("web")
	recs := recordsOnBudget(t, pdb)
	id := remediation.ID("pdb-relax-for-node", webPDB, "cu-cp", nextRelease)
	if len(recs) != 1 || recs[0].ID != id || recs[0].By != k4allv1alpha1.RemediationByApproval || pdb.Labels[k4allv1alpha1.RemediatedLabel] != "true" {
		t.Fatalf("records on the budget %+v, labels %v", recs, pdb.Labels)
	}
	if pdb.Spec.MaxUnavailable == nil || pdb.Spec.MaxUnavailable.IntValue() != 1 || pdb.Spec.MinAvailable != nil {
		t.Errorf("budget spec %+v, want maxUnavailable 1 and no minAvailable", pdb.Spec)
	}
	managed := false
	for _, f := range pdb.ManagedFields {
		managed = managed || f.Manager == k4allv1alpha1.RemediationFieldManager
	}
	if !managed {
		t.Errorf("no field manager %s on the budget", k4allv1alpha1.RemediationFieldManager)
	}
	cu := &k4allv1alpha1.ClusterUpgrade{}
	if err := normal.Get(context.Background(), types.NamespacedName{Name: k4allv1alpha1.ClusterUpgradeName}, cu); err != nil {
		t.Fatal(err)
	}
	if len(cu.Status.Remediations) != 0 {
		t.Fatalf("status %+v before the restart", cu.Status.Remediations)
	}
	b.observeBudget("web", 1, 0)

	// A new manager reads the record back from the budget, and applies
	// nothing twice.
	b.r = &ClusterUpgradeReconciler{Client: normal, Scheme: normal.Scheme(), APIReader: normal, Graphs: b.r.Graphs,
		Self: b.r.Self, Recorder: events}
	got := b.reconcile()
	rec := findRecord(got, id)
	if rec == nil {
		t.Fatalf("status.remediations %+v: the record is not read back", got.Status.Remediations)
	}
	if rec.Remediation != "pdb-relax-for-node" || rec.Target != webPDB || rec.Node != b.node("cu-cp").Name || rec.Hop != nextRelease ||
		rec.By != k4allv1alpha1.RemediationByApproval || rec.AppliedAt == nil ||
		(rec.Phase != k4allv1alpha1.RemediationApplying && rec.Phase != k4allv1alpha1.RemediationApplied) {
		t.Errorf("record %+v", rec)
	}
	if recs := recordsOnBudget(t, b.budget("web")); len(recs) != 1 {
		t.Errorf("records on the budget %+v after the restart, want the one", recs)
	}
	b.reconcile()
	if n := b.node("cu-cp"); !n.Spec.Unschedulable {
		t.Errorf("cu-cp not cordoned once the budget is relaxed")
	}
}

func TestClusterUpgrade_ADeletedClusterUpgradeIsRecreatedWithItsRecords(t *testing.T) {
	b := heldByABudget(t)
	events := &eventLog{}
	b.r.Recorder = events
	b.reconcile()
	b.observeBudget("web", 1, 0)
	cu := b.reconcile()
	id := remediation.ID("pdb-relax-for-node", webPDB, "cu-cp", nextRelease)
	if rec := findRecord(cu, id); rec == nil || rec.Phase != k4allv1alpha1.RemediationApplied {
		t.Fatalf("records %+v", cu.Status.Remediations)
	}
	if n := b.node("cu-cp"); !n.Spec.Unschedulable {
		t.Fatalf("cu-cp not cordoned")
	}

	// Events: applied, on the ClusterUpgrade and on the budget.
	applied := map[string]bool{}
	for _, e := range events.take() {
		if e.reason == "RemediationApplied" && e.eventType == corev1.EventTypeNormal && strings.Contains(e.note, "pdb-relax-for-node") {
			applied[e.regarding] = true
		}
	}
	if !applied["ClusterUpgrade k4all"] || !applied["PodDisruptionBudget default/web"] {
		t.Errorf("RemediationApplied events on %v, want the ClusterUpgrade and the budget", applied)
	}

	if err := b.c.Delete(context.Background(), &cu); err != nil {
		t.Fatal(err)
	}
	got := b.reconcile()
	if got.UID == cu.UID {
		t.Fatal("not recreated")
	}
	rec := findRecord(got, id)
	if rec == nil || rec.Remediation != "pdb-relax-for-node" || rec.Node != b.node("cu-cp").Name || rec.Target != webPDB {
		t.Fatalf("recreated with records %+v", got.Status.Remediations)
	}
	// Recreated without a target, the upgrade has stopped: the node in
	// flight is let go, then its change is put back.
	got = b.reconcile()
	got = b.reconcile()
	if rec := findRecord(got, id); rec != nil && rec.Phase != k4allv1alpha1.RemediationRestoring && rec.Phase != k4allv1alpha1.RemediationRestored {
		t.Errorf("record %s after the stop", rec.Phase)
	}
	pdb := b.budget("web")
	if len(recordsOnBudget(t, pdb)) != 0 || pdb.Labels[k4allv1alpha1.RemediatedLabel] != "" {
		t.Errorf("budget still carries the record: %v", pdb.Annotations)
	}
	if pdb.Spec.MinAvailable == nil || pdb.Spec.MinAvailable.IntValue() != 1 || pdb.Spec.MaxUnavailable != nil {
		t.Errorf("budget spec %+v, want minAvailable 1 back", pdb.Spec)
	}
}

// A 403 on the target is a RemediationFailed finding with the API's
// message, and an Event; the node stays held.
func TestClusterUpgrade_AForbiddenTargetFailsTheRemediation(t *testing.T) {
	b := heldByABudget(t)
	events := &eventLog{}
	b.r.Recorder = events
	ww, err := client.NewWithWatch(envtestConfig(t), client.Options{Scheme: gateScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	b.r.Client = interceptor.NewClient(ww, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if obj.GetObjectKind().GroupVersionKind().Kind == "PodDisruptionBudget" {
				return apierrors.NewForbidden(schema.GroupResource{Group: "policy", Resource: "poddisruptionbudgets"}, obj.GetName(),
					errors.New("k4all-operator may not patch it"))
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	cu := b.reconcile()
	id := remediation.ID("pdb-relax-for-node", webPDB, "cu-cp", nextRelease)
	rec := findRecord(cu, id)
	if rec == nil || !remediation.FailedApply(*rec) || !strings.Contains(rec.Message, "forbidden") {
		t.Fatalf("record %+v", rec)
	}
	cp := cu.Status.Nodes[0]
	if cp.Reason != k4allv1alpha1.NodeReasonDrainBlocked || len(cp.Blockers) == 0 || cp.Blockers[0].Kind != readiness.KindRemediationFailed ||
		!strings.Contains(cp.Blockers[0].Message, "forbidden") {
		t.Errorf("cu-cp %s %+v", cp.Reason, cp.Blockers)
	}
	warned := false
	for _, e := range events.take() {
		warned = warned || (e.reason == "RemediationFailed" && e.eventType == corev1.EventTypeWarning && e.regarding == "ClusterUpgrade k4all")
	}
	if !warned {
		t.Error("no RemediationFailed Warning")
	}
	if n := b.node("cu-cp"); n.Spec.Unschedulable {
		t.Error("cu-cp cordoned with its remediation failed")
	}
	cu = b.reconcile()
	if rec := findRecord(cu, id); rec == nil || !remediation.FailedApply(*rec) {
		t.Errorf("record %+v at the next reconcile: want it still failed, not applied again", rec)
	}
}

// gpillon/k4all-operator#96: a change that is not ready in time is put
// back and holds its node, not cordoned, with RemediationFailed and its
// Events; a restarted operator rebuilds the hold from the status (the
// record is no longer on its target), and an Accept lets the node go.
func TestClusterUpgrade_AChangeNeverReadyHoldsTheNode(t *testing.T) {
	b := heldByABudget(t)
	events := &eventLog{}
	b.r.Recorder = events
	b.reconcile()
	id := remediation.ID(relaxForNode, webPDB, "cu-cp", nextRelease)
	if len(recordsOnBudget(t, b.budget("web"))) != 1 {
		t.Fatal("the relax is not applied")
	}

	// The disruption controller never lets the pod go: not ready after the
	// entry's 10 minutes.
	pdb := b.budget("web")
	pdb.Status.ObservedGeneration = pdb.Generation
	if err := b.c.Status().Update(context.Background(), pdb); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(11 * time.Minute)
	b.r.Now = func() time.Time { return later }
	events.take()
	// The failure is in the status before the change goes back (#102).
	if rec := findRecord(b.reconcile(), id); rec == nil || !remediation.FailedApply(*rec) || len(recordsOnBudget(t, b.budget("web"))) != 1 {
		t.Errorf("record %+v, want it failed with its change still there", rec)
	}
	cu := b.reconcile()
	b.expectFailedRelax(cu, id)
	pdb = b.budget("web")
	if pdb.Spec.MinAvailable == nil || pdb.Spec.MinAvailable.IntValue() != 1 || pdb.Spec.MaxUnavailable != nil {
		t.Errorf("budget %+v: want its spec back", pdb.Spec)
	}
	warned, blocked := false, false
	for _, e := range events.take() {
		warned = warned || (e.reason == "RemediationFailed" && e.eventType == corev1.EventTypeWarning && e.regarding == "ClusterUpgrade k4all")
		blocked = blocked || (e.reason == string(k4allv1alpha1.NodeReasonDrainBlocked) && strings.Contains(e.note, "RemediationFailed"))
	}
	if !warned || !blocked {
		t.Errorf("events: RemediationFailed %v, DrainBlocked %v", warned, blocked)
	}

	// The disruption controller sees the spec put back. A new leader: the
	// record, gone from its target, is the status's, and the budget's
	// finding holds the node with it again.
	pdb = b.budget("web")
	pdb.Status.ObservedGeneration = pdb.Generation
	if err := b.c.Status().Update(context.Background(), pdb); err != nil {
		t.Fatal(err)
	}
	b.r = &ClusterUpgradeReconciler{Client: b.c, Scheme: b.c.Scheme(), APIReader: b.c, Graphs: b.r.Graphs, Self: b.r.Self,
		Now: func() time.Time { return later.Add(time.Minute) }}
	cu = b.reconcile()
	b.expectFailedRelax(cu, id)

	// Accept: the node is cordoned and drained without it.
	cu.Spec.Approvals = append(cu.Spec.Approvals, k4allv1alpha1.RemediationApproval{Remediation: relaxForNode, Target: webPDB,
		Node: "cu-cp", Decision: k4allv1alpha1.ApprovalAccept, Release: nextRelease})
	if err := b.c.Update(context.Background(), &cu); err != nil {
		t.Fatal(err)
	}
	b.reconcile()
	if n := b.node("cu-cp"); !n.Spec.Unschedulable {
		t.Error("cu-cp not cordoned after the Accept")
	}
}

// neverReady has b's relax applied and its ready timeout over: the
// disruption controller never let the pod go. It returns the record's id.
func (b *upgradeTestbed) neverReady() string {
	b.t.Helper()
	b.reconcile()
	pdb := b.budget("web")
	if len(recordsOnBudget(b.t, pdb)) != 1 {
		b.t.Fatal("the relax is not applied")
	}
	pdb.Status.ObservedGeneration = pdb.Generation
	if err := b.c.Status().Update(context.Background(), pdb); err != nil {
		b.t.Fatal(err)
	}
	later := time.Now().Add(11 * time.Minute)
	b.r.Now = func() time.Time { return later }
	return remediation.ID(relaxForNode, webPDB, "cu-cp", nextRelease)
}

// k4all-operator#102: the status write that says a fix failed is lost. The
// fix is not applied a second time: the next reconcile finds it failed again,
// and only then puts it back.
func TestClusterUpgrade_AFailureWhoseStatusWasLostIsNotAppliedAgain(t *testing.T) {
	b := heldByABudget(t)
	id := b.neverReady()
	at := recordsOnBudget(t, b.budget("web"))[0].At
	normal := b.r.Client
	b.r.Client = failingStatusWrites(t)
	if _, err := b.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: k4allv1alpha1.ClusterUpgradeName}}); err == nil {
		t.Fatal("the status write went through")
	}
	b.r.Client = normal
	rec := findRecord(b.reconcile(), id)
	if rec == nil || !remediation.FailedApply(*rec) || !rec.AppliedAt.Equal(&at) {
		t.Fatalf("record %+v, want the one of %s failed", rec, at)
	}
	b.expectFailedRelax(b.reconcile(), id)
}

// k4all-operator#102: the API server refuses to take back the change of a fix
// that failed. The record says so and what a person can do, an Event says it
// once, and k4all goes on trying.
func TestClusterUpgrade_ARefusedPutBackIsSaidOnce(t *testing.T) {
	b := heldByABudget(t)
	events := &eventLog{}
	b.r.Recorder = events
	id := b.neverReady()
	normal := b.r.Client
	ww, err := client.NewWithWatch(envtestConfig(t), client.Options{Scheme: gateScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	refused := 0
	b.r.Client = interceptor.NewClient(ww, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if obj.GetObjectKind().GroupVersionKind().Kind == "PodDisruptionBudget" {
				refused++
				return apierrors.NewForbidden(schema.GroupResource{Group: "policy", Resource: "poddisruptionbudgets"}, obj.GetName(),
					errors.New("a policy denies it"))
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	b.reconcile()
	events.take()
	for range 3 {
		rec := findRecord(b.reconcile(), id)
		if rec == nil || !remediation.FailedApply(*rec) || !strings.Contains(rec.Message, "not ready after 10 minutes") ||
			!strings.Contains(rec.Message, `not put back: poddisruptionbudgets.policy "web" is forbidden: a policy denies it`) ||
			!strings.Contains(rec.Message, "Let k4all-operator change it") || !strings.Contains(rec.Message, "Accept the fix") {
			t.Fatalf("record %+v", rec)
		}
	}
	said := map[string]int{}
	for _, e := range events.take() {
		if e.reason == "RemediationNotPutBack" && e.eventType == corev1.EventTypeWarning && strings.Contains(e.note, "is forbidden") {
			said[e.regarding]++
		}
	}
	if refused != 3 || said["ClusterUpgrade k4all"] != 1 || said["PodDisruptionBudget default/web"] != 1 || len(said) != 2 {
		t.Errorf("refused %d times, Events %v, want one on the ClusterUpgrade and one on the budget", refused, said)
	}

	b.r.Client = normal
	cu := b.reconcile()
	b.expectFailedRelax(cu, id)
	if rec := findRecord(cu, id); rec == nil || remediation.NotPutBack(*rec) {
		t.Errorf("record %+v once it is put back", rec)
	}
}

// expectFailedRelax: the relax record id is Failed in its apply, not on
// the budget, and cu-cp is held, not cordoned, by its RemediationFailed
// finding.
func (b *upgradeTestbed) expectFailedRelax(cu k4allv1alpha1.ClusterUpgrade, id string) {
	b.t.Helper()
	if rec := findRecord(cu, id); rec == nil || !remediation.FailedApply(*rec) || !strings.Contains(rec.Message, "not ready after 10 minutes") {
		b.t.Errorf("record %+v", rec)
	}
	if recs := recordsOnBudget(b.t, b.budget("web")); len(recs) != 0 {
		b.t.Errorf("records on the budget %+v: want the change put back, not applied again", recs)
	}
	cp := cu.Status.Nodes[0]
	if cp.Phase != k4allv1alpha1.NodeUpgradePending || cp.Reason != k4allv1alpha1.NodeReasonDrainBlocked || len(cp.Blockers) == 0 ||
		cp.Blockers[0].Kind != readiness.KindRemediationFailed || cp.Blockers[0].Object != webPDB ||
		len(cp.Blockers[0].Remediations) != 1 || cp.Blockers[0].Remediations[0].Remediation != relaxForNode {
		b.t.Errorf("cu-cp %s/%s %+v", cp.Phase, cp.Reason, cp.Blockers)
	}
	if n := b.node("cu-cp"); n.Spec.Unschedulable {
		b.t.Error("cu-cp cordoned with its remediation failed")
	}
}

// #100: the retry-remediation annotation retries the record it names, and
// the operator removes it. An id that names no record retries nothing.
func TestClusterUpgrade_RetriesTheRecordTheAnnotationNames(t *testing.T) {
	b := heldByABudget(t)
	b.reconcile()
	id := remediation.ID(relaxForNode, webPDB, "cu-cp", nextRelease)
	pdb := b.budget("web")
	pdb.Status.ObservedGeneration = pdb.Generation
	if err := b.c.Status().Update(context.Background(), pdb); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(11 * time.Minute)
	b.r.Now = func() time.Time { return later }
	b.reconcile()
	b.expectFailedRelax(b.reconcile(), id)
	pdb = b.budget("web")
	pdb.Status.ObservedGeneration = pdb.Generation
	if err := b.c.Status().Update(context.Background(), pdb); err != nil {
		t.Fatal(err)
	}
	b.r.Now = func() time.Time { return later.Add(2 * time.Minute) }

	b.annotate(k4allv1alpha1.ClusterUpgradeRetryRemediationAnnotation, "rm-0000000000")
	cu := b.reconcile()
	if _, ok := cu.Annotations[k4allv1alpha1.ClusterUpgradeRetryRemediationAnnotation]; ok {
		t.Error("retry-remediation annotation left")
	}
	b.expectFailedRelax(cu, id)

	b.annotate(k4allv1alpha1.ClusterUpgradeRetryRemediationAnnotation, " "+id+",rm-0000000000")
	cu = b.reconcile()
	if _, ok := cu.Annotations[k4allv1alpha1.ClusterUpgradeRetryRemediationAnnotation]; ok {
		t.Error("retry-remediation annotation left")
	}
	if rec := findRecord(cu, id); rec == nil || rec.Phase != k4allv1alpha1.RemediationApplying {
		t.Errorf("record %+v, want the relax applied again", rec)
	}
	if len(recordsOnBudget(t, b.budget("web"))) != 1 {
		t.Error("the relax is not on the budget again")
	}
}

// The restore annotation is the admin's ask: the operator removes it.
func TestClusterUpgrade_ConsumesTheRestoreAnnotation(t *testing.T) {
	b := heldByABudget(t)
	b.reconcile()
	b.observeBudget("web", 1, 0)
	b.annotate(k4allv1alpha1.ClusterUpgradeRestoreAnnotation, k4allv1alpha1.ClusterUpgradeRestoreAll)
	cu := b.reconcile()
	if _, ok := cu.Annotations[k4allv1alpha1.ClusterUpgradeRestoreAnnotation]; ok {
		t.Error("restore annotation left")
	}
	if len(recordsOnBudget(t, b.budget("web"))) != 0 {
		t.Error("the record is still on the budget")
	}
}

func TestUnknownRemediationCondition(t *testing.T) {
	config := &k4allv1alpha1.ClusterConfig{ObjectMeta: metav1.ObjectMeta{Generation: 3}}
	if _, ok := unknownRemediationCondition(config); ok {
		t.Error("a condition without modes")
	}
	config.Spec.Upgrades = &k4allv1alpha1.UpgradesConfig{Remediations: map[string]k4allv1alpha1.RemediationMode{
		"cnpg-add-replica": k4allv1alpha1.RemediationModeAuto}}
	c, ok := unknownRemediationCondition(config)
	if !ok || c.Status != metav1.ConditionTrue || c.Reason != k4allv1alpha1.ReasonAutoNotAllowed || c.ObservedGeneration != 3 {
		t.Errorf("%+v", c)
	}
	config.Spec.Upgrades.Remediations = map[string]k4allv1alpha1.RemediationMode{"no-such": k4allv1alpha1.RemediationModeAsk}
	if c, _ := unknownRemediationCondition(config); c.Reason != k4allv1alpha1.ReasonUnknownRemediationID {
		t.Errorf("%+v", c)
	}
	config.Spec.Upgrades.Remediations = map[string]k4allv1alpha1.RemediationMode{"cnpg-disable-pdb": k4allv1alpha1.RemediationModeAuto}
	if c, _ := unknownRemediationCondition(config); c.Status != metav1.ConditionFalse {
		t.Errorf("%+v", c)
	}
}

// The three metrics are in controller-runtime's registry, the one /metrics
// serves.
// gaugeValue is the gauge name{labels} of the operator's registry; -1 when
// there is none.
func gaugeValue(t *testing.T, name string, labels ...string) float64 {
	t.Helper()
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			got := map[string]string{}
			for _, l := range m.GetLabel() {
				got[l.GetName()] = l.GetValue()
			}
			match := true
			for i := 0; i+1 < len(labels); i += 2 {
				match = match && got[labels[i]] == labels[i+1]
			}
			if match {
				return m.GetGauge().GetValue()
			}
		}
	}
	return -1
}

func TestUpgradeMetrics(t *testing.T) {
	recordUpgradeMetrics(k4allv1alpha1.ClusterUpgradeStatus{
		Readiness: &k4allv1alpha1.ReadinessReport{Nodes: []k4allv1alpha1.NodeReadiness{
			{Name: "cp-0", Summary: k4allv1alpha1.ReadinessSummary{Blocks: 1, Disrupts: 2}}}},
		Nodes: []k4allv1alpha1.NodeUpgradeStatus{{Name: "cp-0", Reason: k4allv1alpha1.NodeReasonWaitingForApproval}, {Name: "w-0"}},
		Remediations: []k4allv1alpha1.RemediationRecordStatus{
			{ID: "rm-1", Phase: k4allv1alpha1.RemediationApplied}, {ID: "rm-2", Phase: k4allv1alpha1.RemediationRestored}},
	})
	recordActiveRemediations(rolloutOperation, []k4allv1alpha1.RemediationRecordStatus{
		{ID: "rm-3", Phase: k4allv1alpha1.RemediationApplied}, {ID: "rm-4", Phase: k4allv1alpha1.RemediationFailed}})
	value := func(name string, labels ...string) float64 { return gaugeValue(t, name, labels...) }
	if v := value("k4all_upgrade_findings", "node", "cp-0", "severity", "Disrupts"); v != 2 {
		t.Errorf("findings cp-0 Disrupts = %v", v)
	}
	if v := value("k4all_upgrade_node_blocked", "node", "cp-0", "reason", "WaitingForApproval"); v != 1 {
		t.Errorf("cp-0 blocked = %v", v)
	}
	if v := value("k4all_upgrade_node_blocked", "node", "w-0", "reason", "WaitingForApproval"); v != 0 {
		t.Errorf("w-0 blocked = %v", v)
	}
	if v := value("k4all_remediations_active", "operation", ""); v != 1 {
		t.Errorf("active = %v", v)
	}
	if v := value("k4all_remediations_active", "operation", "node-settings"); v != 2 {
		t.Errorf("active of the rollout = %v", v)
	}
}
