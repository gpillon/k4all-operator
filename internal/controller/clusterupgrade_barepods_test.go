package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/drain"
	"github.com/gpillon/k4all-operator/internal/readiness"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A pod that declares no controller (`kubectl run`, a `kubectl debug
// node/...` pod left running): a drain deletes it and nothing recreates it.
// Up to v0.5.7 the operator evicted it without a word. Now it does not cordon
// the node while it runs one, and names it, as `kubectl drain` without
// --force refuses it (k4all#99).
func TestClusterUpgrade_DoesNotCordonANodeThatRunsABarePod(t *testing.T) {
	b := newUpgradeTestbed(t,
		upgradeNode("cu-cp", "bootstrap", "v2.5.0"),
		upgradeNode("cu-w", "worker", "v2.5.0"))
	b.reconcile()
	debug := b.barePod("debug-x")
	app := b.pod("app")
	b.targetNextRelease()

	cu := b.reconcile()
	n := b.node("cu-cp")
	if n.Spec.Unschedulable || n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != "" || n.Labels[drainingLabel] != "" {
		t.Fatalf("cu-cp unschedulable=%v cordoned=%q labels=%v, want it left alone",
			n.Spec.Unschedulable, n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation], n.Labels)
	}
	if b.evicted(debug) || b.evicted(app) {
		t.Fatalf("evicted debug-x (%v) or app (%v) before any cordon", b.evicted(debug), b.evicted(app))
	}
	want := "cu-cp runs pods that declare no controller: default/debug-x (a drain would delete them"
	if !strings.Contains(cu.Status.Message, want) || strings.Contains(cu.Status.Message, "default/app") {
		t.Errorf("message = %q, want %q in it and app left out", cu.Status.Message, want)
	}
	if cu.Status.Phase != k4allv1alpha1.ClusterUpgradeProgressing {
		t.Errorf("phase = %s, want Progressing (waiting, not Failed)", cu.Status.Phase)
	}

	// The admin deletes the pod: the upgrade goes on.
	if err := b.c.Delete(context.Background(), debug, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	b.reconcile()
	if n := b.node("cu-cp"); !n.Spec.Unschedulable {
		t.Errorf("cu-cp not cordoned once the bare pod is gone")
	}
}

// A node an older operator cordoned before it could look: its bare pod is not
// evicted either. The drain names it and waits for it, until its timeout.
func TestClusterUpgrade_DrainDoesNotEvictABarePod(t *testing.T) {
	b := newUpgradeTestbed(t,
		upgradeNode("cu-cp", "bootstrap", "v2.5.0", k4allv1alpha1.NodeUpgradeCordonedAnnotation, "true"),
		upgradeNode("cu-w", "worker", "v2.5.0"))
	debug := b.barePod("debug-x")
	app := b.pod("app")
	time.Sleep(1100 * time.Millisecond) // creation times have a one-second resolution
	cu := &k4allv1alpha1.ClusterUpgrade{ObjectMeta: metav1.ObjectMeta{Name: k4allv1alpha1.ClusterUpgradeName},
		Spec: k4allv1alpha1.ClusterUpgradeSpec{TargetRelease: nextRelease}}
	if err := b.c.Create(context.Background(), cu); err != nil {
		t.Fatal(err)
	}

	got := b.reconcile()
	if !b.evicted(app) {
		t.Errorf("app was not evicted")
	}
	if b.evicted(debug) {
		t.Errorf("debug-x was evicted: nothing recreates it")
	}
	if msg := got.Status.Nodes[0].Message; !strings.Contains(msg, "not evicted, they declare no controller: default/debug-x") {
		t.Errorf("cu-cp message = %q, want debug-x named", msg)
	}
}

// An Accept is for the pod that is there when it is given: the API server's
// record of the last change of spec.approvals tells a pod made later under the
// same name from it (k4all-operator#232).
func TestClusterUpgrade_AnAcceptIsForThatBarePod(t *testing.T) {
	ctx := context.Background()
	b := newUpgradeTestbed(t,
		upgradeNode("cu-cp", "bootstrap", "v2.5.0"),
		upgradeNode("cu-w", "worker", "v2.5.0"))
	b.reconcile()
	accept := func(node string) {
		t.Helper()
		cu := &k4allv1alpha1.ClusterUpgrade{}
		if err := b.c.Get(ctx, client.ObjectKey{Name: k4allv1alpha1.ClusterUpgradeName}, cu); err != nil {
			t.Fatal(err)
		}
		cu.Spec.Approvals = []k4allv1alpha1.RemediationApproval{{Remediation: readiness.AcknowledgeID, Node: node, Release: nextRelease,
			Target: k4allv1alpha1.ObjectRef{Kind: "Pod", Namespace: "default", Name: "debug-x"}, Decision: k4allv1alpha1.ApprovalAccept}}
		if err := b.c.Update(ctx, cu); err != nil {
			t.Fatal(err)
		}
	}
	b.targetNextRelease()
	accept("")
	time.Sleep(1100 * time.Millisecond) // creation times have a one-second resolution
	debug := b.barePod("debug-x")

	cu := b.reconcile()
	if b.node("cu-cp").Spec.Unschedulable {
		t.Fatal("cu-cp is cordoned for a pod that nobody accepted to lose")
	}
	if got := cu.Status.Nodes[0].Blockers; len(got) != 1 || !strings.Contains(got[0].Message, "is older than this pod") {
		t.Errorf("blockers %+v, want one that says that the Accept is older than debug-x", got)
	}

	accept("cu-cp")
	b.reconcile()
	if !b.node("cu-cp").Spec.Unschedulable {
		t.Fatal("cu-cp is not cordoned after an Accept of the pod that is there")
	}
	b.reconcile()
	if !b.evicted(debug) {
		t.Error("the drain did not evict the pod that was accepted")
	}
}

// With the uid of the pod that the person saw, the Accept is for that pod even
// when it is given after another one took the name: the write of a page that was
// open for a while. And the eviction itself asks for the pod that was seen.
func TestClusterUpgrade_AnAcceptWithAUIDIsForThatPodAlone(t *testing.T) {
	ctx := context.Background()
	b := newUpgradeTestbed(t,
		upgradeNode("cu-cp", "bootstrap", "v2.5.0"),
		upgradeNode("cu-w", "worker", "v2.5.0"))
	b.reconcile()
	b.targetNextRelease()
	debug := b.barePod("debug-x")
	b.reconcile()
	accept := func(uid types.UID) k4allv1alpha1.ClusterUpgrade {
		t.Helper()
		cu := &k4allv1alpha1.ClusterUpgrade{}
		if err := b.c.Get(ctx, client.ObjectKey{Name: k4allv1alpha1.ClusterUpgradeName}, cu); err != nil {
			t.Fatal(err)
		}
		cu.Spec.Approvals = []k4allv1alpha1.RemediationApproval{{Remediation: readiness.AcknowledgeID, Release: nextRelease, UID: uid,
			Target: k4allv1alpha1.ObjectRef{Kind: "Pod", Namespace: "default", Name: "debug-x"}, Decision: k4allv1alpha1.ApprovalAccept}}
		if err := b.c.Update(ctx, cu); err != nil {
			t.Fatal(err)
		}
		return b.reconcile()
	}

	cu := accept("the-one-before")
	if b.node("cu-cp").Spec.Unschedulable {
		t.Fatal("cu-cp is cordoned for a pod that nobody accepted to lose")
	}
	got := cu.Status.Nodes[0].Blockers
	if len(got) != 1 || !strings.Contains(got[0].Message, "is for another pod, which had this name before") || got[0].UID != debug.UID {
		t.Fatalf("blockers %+v, want one that says so, with the uid %s of the pod that is there", got, debug.UID)
	}

	d := drainer{Client: b.c}
	if refused, err := d.evictions(ctx, []string{"default/debug-x"}, []drain.Pod{{Namespace: "default", Name: "debug-x", UID: "the-one-before"}}); err != nil || len(refused) != 0 {
		t.Errorf("the eviction of a pod that is gone: refused %v, error %v; want none", refused, err)
	}
	if b.evicted(debug) {
		t.Fatal("evicted another pod than the one that was seen")
	}

	accept(got[0].UID)
	b.reconcile()
	if !b.evicted(debug) {
		t.Error("the drain did not evict the pod that was accepted")
	}
}
