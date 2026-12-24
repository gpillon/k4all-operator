package controller

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
)

// The cluster step in the ClusterUpgrade controller (k4all#300, "Managed
// mode: the request and the answer").

// target sets spec.targetRelease.
func (b *upgradeTestbed) target(release string) {
	b.t.Helper()
	cu := &k4allv1alpha1.ClusterUpgrade{}
	if err := b.c.Get(context.Background(), types.NamespacedName{Name: k4allv1alpha1.ClusterUpgradeName}, cu); err != nil {
		b.t.Fatal(err)
	}
	cu.Spec.TargetRelease = release
	if err := b.c.Update(context.Background(), cu); err != nil {
		b.t.Fatal(err)
	}
}

// report writes annotations on a Node, as k4all-upgrade does there; an empty
// value removes one.
func (b *upgradeTestbed) report(name string, kv ...string) {
	b.t.Helper()
	n := b.node(name)
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] == "" {
			delete(n.Annotations, kv[i])
			continue
		}
		n.Annotations[kv[i]] = kv[i+1]
	}
	if err := b.c.Update(context.Background(), n); err != nil {
		b.t.Fatal(err)
	}
}

// clusterStepBed is a cluster of three nodes on imageRelease with its
// ReleaseManifest, and the graph with the cluster patches.
func clusterStepBed(t *testing.T, prefix string) (*upgradeTestbed, *k4allv1alpha1.ReleaseManifest) {
	t.Helper()
	cp := upgradeNode(prefix+"-cp", "bootstrap", imageRelease, "example.com/kept", "yes")
	cp.Labels = map[string]string{"example.com/kept": "yes"}
	b := newUpgradeTestbed(t, cp, upgradeNode(prefix+"-cp2", "control", imageRelease), upgradeNode(prefix+"-w", "worker", imageRelease))
	b.r.Graphs = staticGraph{clusterPatchGraph(t)}
	return b, b.releaseManifest(imageRelease)
}

// expectUntouched fails when the Node carries anything of a hop: a cordon,
// upgrade-cordoned or the draining label.
func expectUntouched(t *testing.T, n *corev1.Node) {
	t.Helper()
	if n.Spec.Unschedulable {
		t.Errorf("%s is cordoned: a cluster step cordons no node", n.Name)
	}
	if v, ok := n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation]; ok {
		t.Errorf("%s has upgrade-cordoned = %q: a cluster step sets none", n.Name, v)
	}
	if v, ok := n.Labels[clusterupgrade.DrainingLabel]; ok {
		t.Errorf("%s has the draining label (%q): a cluster step drains no node", n.Name, v)
	}
}

// The whole cluster step: the request on the sync node and nothing else on
// any node, the verdict for the cluster patch on the sync node only, the
// node's answer, and the request taken off once the manifest says the same.
func TestClusterUpgrade_TheClusterStep(t *testing.T) {
	b, rm := clusterStepBed(t, "cs")
	pod := b.pod("cs-app")
	b.reconcile()
	b.target(clusterPatch)

	cu := b.reconcile()
	cp := b.node("cs-cp")
	if got := cp.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]; got != clusterPatch {
		t.Fatalf("cs-cp has upgrade-target = %q, want %s (%s: %s)", got, clusterPatch, cu.Status.Phase, cu.Status.Message)
	}
	expectUntouched(t, cp)
	for _, name := range []string{"cs-cp2", "cs-w"} {
		n := b.node(name)
		expectUntouched(t, n)
		if v, ok := n.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]; ok {
			t.Errorf("%s has upgrade-target = %q: only the sync node is asked", name, v)
		}
		// It keeps its last verdict, the one for the node patch that was
		// the newest release before the target was set.
		if d, v := b.verdict(name); d.Release != "v2.8.3" {
			t.Errorf("%s has the verdict %s: for a cluster patch alone only the sync node gets one", name, v)
		}
	}
	if b.evicted(pod) {
		t.Error("a pod was evicted: a cluster step drains no node")
	}
	if cu.Status.Phase != k4allv1alpha1.ClusterUpgradeProgressing || cu.Status.CurrentHop != clusterPatch {
		t.Errorf("phase %s at %q, want Progressing at %s", cu.Status.Phase, cu.Status.CurrentHop, clusterPatch)
	}

	// The verdict and the report: for the cluster patch, with no hop and no node.
	d, _ := b.verdict("cs-cp")
	if d.Release != clusterPatch || d.Blocks != 0 {
		t.Errorf("verdict on cs-cp = %+v, want one for %s with no Blocks", d, clusterPatch)
	}
	if r := cu.Status.Readiness; r == nil || r.Release != clusterPatch || r.Hops != 0 || len(r.Nodes) != 0 || r.DryRun {
		t.Errorf("report = %+v, want %s with hops 0, no node and no dry run", r, clusterPatch)
	}

	// k4all-upgrade syncs.
	b.report("cs-cp", k4allv1alpha1.NodeUpgradePhaseAnnotation, "SYNC")
	cu = b.reconcile()
	if cu.Status.Phase != k4allv1alpha1.ClusterUpgradeProgressing || !strings.Contains(cu.Status.Message, "cs-cp syncs the cluster patch (SYNC)") {
		t.Errorf("phase %s %q, want Progressing while cs-cp syncs", cu.Status.Phase, cu.Status.Message)
	}
	expectUntouched(t, b.node("cs-cp"))

	// It answers; the manifest is at the cluster patch.
	b.setImageTag(rm, clusterPatch)
	b.report("cs-cp", k4allv1alpha1.NodeUpgradePhaseAnnotation, "", k4allv1alpha1.NodeUpgradeDoneAnnotation, clusterPatch)
	cu = b.reconcile()
	cp = b.node("cs-cp")
	for _, key := range []string{k4allv1alpha1.NodeUpgradeTargetAnnotation, k4allv1alpha1.NodeUpgradeDoneAnnotation} {
		if v, ok := cp.Annotations[key]; ok {
			t.Errorf("%s = %q left on cs-cp", key, v)
		}
	}
	expectUntouched(t, cp)
	if cp.Annotations["example.com/kept"] != "yes" || cp.Labels["example.com/kept"] != "yes" ||
		cp.Annotations[k4allv1alpha1.NodeReleaseAnnotation] != imageRelease {
		t.Errorf("cs-cp lost something of its own: annotations %v, labels %v", cp.Annotations, cp.Labels)
	}
	if cu.Status.Phase == k4allv1alpha1.ClusterUpgradeSucceeded {
		t.Error("Succeeded in the reconcile that takes the request off: the status is ahead of the Node")
	}

	cu = b.reconcile()
	if cu.Status.Phase != k4allv1alpha1.ClusterUpgradeSucceeded || cu.Status.CurrentRelease != clusterPatch || cu.Status.NodeRelease != imageRelease {
		t.Errorf("phase %s %q, currentRelease %q, nodeRelease %q; want Succeeded on %s over %s", cu.Status.Phase, cu.Status.Message,
			cu.Status.CurrentRelease, cu.Status.NodeRelease, clusterPatch, imageRelease)
	}
	if v, ok := b.node("cs-cp").Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]; ok {
		t.Errorf("upgrade-target = %q written again after the step", v)
	}
}

// A NetworkBridge in the middle of a change holds the cluster step, and a
// CNI switch does: nothing is asked until they are over.
func TestClusterUpgrade_TheClusterStepWaitsForTheNetwork(t *testing.T) {
	b, _ := clusterStepBed(t, "csn")
	ctx := context.Background()
	bridge := &k4allv1alpha1.NetworkBridge{ObjectMeta: metav1.ObjectMeta{Name: "csnbr"},
		Spec: k4allv1alpha1.NetworkBridgeSpec{Uplink: &k4allv1alpha1.BridgeUplink{Interfaces: []string{"eth1"}}}}
	if err := b.c.Create(ctx, bridge); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.c.Delete(context.Background(), bridge) })
	setPhase := func(phase string) {
		t.Helper()
		if err := b.c.Get(ctx, types.NamespacedName{Name: bridge.Name}, bridge); err != nil {
			t.Fatal(err)
		}
		bridge.Status.Phase = phase
		if err := b.c.Status().Update(ctx, bridge); err != nil {
			t.Fatal(err)
		}
	}
	setPhase(k4allv1alpha1.NetworkPhaseApplying)
	b.reconcile()
	b.target(clusterPatch)

	cu := b.reconcile()
	if v, ok := b.node("csn-cp").Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]; ok {
		t.Fatalf("upgrade-target = %q while the bridge is being applied", v)
	}
	if cu.Status.Phase != k4allv1alpha1.ClusterUpgradeProgressing ||
		!strings.Contains(cu.Status.Message, "the NetworkBridge csnbr is being applied to the nodes (phase Applying)") {
		t.Errorf("phase %s %q, want Progressing, waiting for the bridge", cu.Status.Phase, cu.Status.Message)
	}
	blocked := false
	for _, c := range cu.Status.Conditions {
		blocked = blocked || (c.Type == k4allv1alpha1.ConditionBlocked && c.Status == metav1.ConditionTrue &&
			c.Reason == k4allv1alpha1.ReasonClusterStepWaiting)
	}
	if !blocked {
		t.Errorf("conditions %+v, want Blocked with reason ClusterStepWaiting", cu.Status.Conditions)
	}

	// The bridge is Ready; a CNI switch is in work.
	setPhase(k4allv1alpha1.NetworkPhaseReady)
	b.report("csn-w", k4allv1alpha1.NodeCNISwitchAnnotation, "calico-to-cilium")
	cu = b.reconcile()
	if v, ok := b.node("csn-cp").Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]; ok {
		t.Fatalf("upgrade-target = %q during a CNI switch", v)
	}
	if !strings.Contains(cu.Status.Message, "a CNI switch is in work (node csn-w)") {
		t.Errorf("message %q, want the CNI switch", cu.Status.Message)
	}

	b.report("csn-w", k4allv1alpha1.NodeCNISwitchAnnotation, "")
	b.reconcile()
	if got := b.node("csn-cp").Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]; got != clusterPatch {
		t.Errorf("upgrade-target = %q, want %s once nothing is in work", got, clusterPatch)
	}
}
