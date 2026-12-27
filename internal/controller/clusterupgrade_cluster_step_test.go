package controller

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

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
		bridge.Status.Phase, bridge.Status.ObservedGeneration = phase, bridge.Generation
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

// An upgrade and a network change never wait for each other. The network
// rollout waits while a ClusterUpgrade is Progressing; the upgrade waits
// while a network change is not confirmed, or is being undone. With both
// objects in that state the upgrade says that it waits for the network
// (condition WaitingForNetwork), and the network rollout no longer reads it
// as busy nodes: the undoing of a change that nobody confirmed can run.
// Once the network is done the upgrade starts its node, and the network
// waits for that node.
func TestClusterUpgrade_AnUpgradeThatWaitsForTheNetworkDoesNotHoldIt(t *testing.T) {
	b, _ := clusterStepBed(t, "wn")
	ctx := context.Background()
	names := []string{"wn-cp", "wn-cp2", "wn-w"}
	bridge := &k4allv1alpha1.NetworkBridge{ObjectMeta: metav1.ObjectMeta{Name: "wnbr"},
		Spec: k4allv1alpha1.NetworkBridgeSpec{Uplink: &k4allv1alpha1.BridgeUplink{Interfaces: []string{"eth1"}}}}
	if err := b.c.Create(ctx, bridge); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.c.Delete(context.Background(), bridge) })
	// The change of the bridge was not confirmed in time: the operator put
	// its spec back, and the nodes wait for the upgrade.
	set := func(phase, confirmation, nodePhase, reason string) {
		t.Helper()
		if err := b.c.Get(ctx, types.NamespacedName{Name: bridge.Name}, bridge); err != nil {
			t.Fatal(err)
		}
		bridge.Status.Phase, bridge.Status.ObservedGeneration = phase, bridge.Generation
		bridge.Status.Confirmation = &k4allv1alpha1.NetworkConfirmation{Generation: bridge.Generation, State: confirmation}
		bridge.Status.Nodes = nil
		for _, name := range names {
			bridge.Status.Nodes = append(bridge.Status.Nodes, k4allv1alpha1.BridgeNodeStatus{Name: name, Phase: nodePhase, Reason: reason})
		}
		if err := b.c.Status().Update(ctx, bridge); err != nil {
			t.Fatal(err)
		}
	}
	nodes := func() []corev1.Node {
		out := make([]corev1.Node, 0, len(names))
		for _, name := range names {
			out = append(out, *b.node(name))
		}
		return out
	}
	network := &NetworkReconciler{Client: b.c, APIReader: b.c}
	busyForNetwork := func() string {
		t.Helper()
		busy, _, err := network.nodesBusy(ctx, nodes())
		if err != nil {
			t.Fatal(err)
		}
		return busy
	}

	set(k4allv1alpha1.NetworkPhasePending, confirmationReverting, k4allv1alpha1.NetworkPhasePending, k4allv1alpha1.NetworkReasonNodesBusy)
	b.reconcile()
	b.target("v2.8.3") // a hop: every node is on v2.8.0

	cu := b.reconcile()
	if cu.Status.Phase != k4allv1alpha1.ClusterUpgradeProgressing || !strings.Contains(cu.Status.Message, "the NetworkBridge wnbr") {
		t.Fatalf("phase %s %q, want Progressing, held by the bridge", cu.Status.Phase, cu.Status.Message)
	}
	for _, name := range names {
		if n := b.node(name); n.Spec.Unschedulable || n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != "" {
			t.Fatalf("node %s is cordoned while the bridge is being undone", name)
		}
	}
	if !clusterupgrade.WaitsForNetwork(cu.Status) {
		t.Errorf("conditions %+v, want WaitingForNetwork True", cu.Status.Conditions)
	}
	// What the network read before: an upgrade in progress, so both waited.
	if busy := upgradeBusy(&cu, nodes()); !strings.Contains(busy, "is progressing") {
		t.Fatalf("upgradeBusy = %q, want the ClusterUpgrade in progress: the node-settings rollout still waits for it", busy)
	}
	if busy := busyForNetwork(); busy != "" {
		t.Errorf("the network rollout waits for %q, and the upgrade waits for the network: neither moves", busy)
	}

	// The undoing reached every node: the upgrade starts, and now the
	// network waits for the node in its hop.
	set(k4allv1alpha1.NetworkPhaseReady, confirmationReverted, k4allv1alpha1.NetworkPhaseReady, "")
	cu = b.reconcile()
	if clusterupgrade.WaitsForNetwork(cu.Status) {
		t.Errorf("conditions %+v, want WaitingForNetwork False once the network is done", cu.Status.Conditions)
	}
	if n := b.node("wn-cp"); !n.Spec.Unschedulable {
		t.Fatalf("wn-cp is not cordoned once the network is done (%s %q)", cu.Status.Phase, cu.Status.Message)
	}
	if busy := busyForNetwork(); busy == "" {
		t.Error("the network rollout does not wait for a node in its hop")
	}
}

// While the release controller holds components (the ReleaseManifest is
// Ready False with the reason ComponentsHeld), the cluster step waits with
// the operator's message, and starts once nothing is held.
func TestClusterUpgrade_TheClusterStepWaitsWhileComponentsAreHeld(t *testing.T) {
	b, rm := clusterStepBed(t, "ch")
	ctx := context.Background()
	ready := func(status metav1.ConditionStatus, reason, message string) {
		t.Helper()
		if err := b.c.Get(ctx, client.ObjectKeyFromObject(rm), rm); err != nil {
			t.Fatal(err)
		}
		meta.SetStatusCondition(&rm.Status.Conditions, metav1.Condition{Type: manifestReady, Status: status, Reason: reason, Message: message})
		if err := b.c.Status().Update(ctx, rm); err != nil {
			t.Fatal(err)
		}
	}
	// The reason is the release controller's own.
	if clusterupgrade.ManifestPausedReason != pausedReason {
		t.Fatalf("ManifestPausedReason is %q, and the release controller says %q", clusterupgrade.ManifestPausedReason, pausedReason)
	}
	if clusterupgrade.ManifestHeldReason != componentsHeldReason {
		t.Fatalf("ManifestHeldReason is %q, and the release controller says %q", clusterupgrade.ManifestHeldReason, componentsHeldReason)
	}
	const held = "calico: left as it is, half removed (condition CNISwitch)"
	ready(metav1.ConditionFalse, componentsHeldReason, held)
	b.reconcile()
	b.target(clusterPatch)

	cu := b.reconcile()
	if v, ok := b.node("ch-cp").Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]; ok {
		t.Fatalf("upgrade-target = %q while the operator holds components", v)
	}
	if cu.Status.Phase != k4allv1alpha1.ClusterUpgradeProgressing || !strings.Contains(cu.Status.Message, "the operator holds components") ||
		!strings.Contains(cu.Status.Message, held) {
		t.Errorf("phase %s %q, want Progressing with the operator's message", cu.Status.Phase, cu.Status.Message)
	}

	// Ready False for another reason holds nothing here.
	ready(metav1.ConditionFalse, "Reconciling", "installing")
	b.reconcile()
	if got := b.node("ch-cp").Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]; got != clusterPatch {
		t.Errorf("upgrade-target = %q, want %s once no component is held", got, clusterPatch)
	}

	// The node answers and the manifest is past the cluster patch, with a
	// component that failed (the node answers at once, without a look at
	// the components, when it is asked for what the cluster runs or is
	// past): the step is not done.
	const failed = "one or more components failed to reconcile"
	b.setImageTag(rm, nextPatch)
	if err := b.c.Get(ctx, client.ObjectKeyFromObject(rm), rm); err != nil {
		t.Fatal(err)
	}
	rm.Status.Components = map[string]k4allv1alpha1.ComponentStatus{
		"metallb":  {State: k4allv1alpha1.ComponentStateFailed},
		"longhorn": {State: k4allv1alpha1.ComponentStateUpgrading},
		"calico":   {State: k4allv1alpha1.ComponentStateInstalled},
	}
	if err := b.c.Status().Update(ctx, rm); err != nil {
		t.Fatal(err)
	}
	ready(metav1.ConditionFalse, componentsFailedReason, failed)
	b.report("ch-cp", k4allv1alpha1.NodeUpgradeDoneAnnotation, clusterPatch)
	cu = b.reconcile()
	if got := b.node("ch-cp").Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]; got != clusterPatch {
		t.Errorf("upgrade-target = %q, want %s still: a component failed", got, clusterPatch)
	}
	if cu.Status.Phase != k4allv1alpha1.ClusterUpgradeProgressing ||
		!strings.Contains(cu.Status.Message, "the release is not settled: ComponentsFailed: "+failed+" (failed: metallb; still changing: longhorn)") {
		t.Errorf("phase %s %q, want Progressing with the release controller's reason and message, and the components by name",
			cu.Status.Phase, cu.Status.Message)
	}
	if c := meta.FindStatusCondition(cu.Status.Conditions, k4allv1alpha1.ConditionBlocked); c == nil || c.Status != metav1.ConditionTrue ||
		c.Reason != k4allv1alpha1.ReasonClusterStepWaiting {
		t.Errorf("Blocked = %+v, want True %s", c, k4allv1alpha1.ReasonClusterStepWaiting)
	}
	ready(metav1.ConditionTrue, "AllComponentsReconciled", "")
	b.reconcile()
	if v, ok := b.node("ch-cp").Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]; ok {
		t.Errorf("upgrade-target = %q, want none once the components are reconciled", v)
	}
}
