package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/nodesettings"
	"github.com/gpillon/k4all-operator/internal/readiness"
	"github.com/gpillon/k4all-operator/internal/remediation"
)

// The node-settings rollout's readiness and remediations on a real API
// server (gpillon/k4all-operator#61): a drain-restart held by a Deployment
// of one replica under a budget that never allows a disruption, fixed by
// pdb-scale-up approved for the settings hash, put back after the node's
// step.

var apiDeployment = k4allv1alpha1.ObjectRef{Group: "apps", Kind: "Deployment", Namespace: "default", Name: "api"}

// apiWorkload creates default/api: a Deployment of one replica, its
// ReplicaSet and its pod on node, Running and Ready, under a budget that
// never allows a disruption (minAvailable 1 of 1), with the status the
// controllers (absent from envtest) would report.
func (b *settingsTestbed) apiWorkload(node string) *corev1.Pod {
	b.t.Helper()
	labels := map[string]string{"app": "api"}
	template := corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}}
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "api"},
		Spec: appsv1.DeploymentSpec{Replicas: ptrTo(int32(1)), Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: template}}
	b.create(d)
	rs := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "api-5d9c8", Labels: labels,
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: "api", UID: d.UID, Controller: ptrTo(true)}}},
		Spec: appsv1.ReplicaSetSpec{Replicas: ptrTo(int32(1)), Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: template}}
	b.create(rs)
	pdb := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "api"},
		Spec: policyv1.PodDisruptionBudgetSpec{MinAvailable: ptrTo(intstr.FromInt32(1)), Selector: &metav1.LabelSelector{MatchLabels: labels}}}
	b.create(pdb)
	b.observeAPIBudget(0, 1)
	return b.apiPod("api-5d9c8-0", node, rs)
}

// untaint removes the not-ready taint the API server puts on a new Node,
// as the node lifecycle controller (absent from envtest) does once it is
// Ready: the readiness check finds room for a pod there.
func (b *settingsTestbed) untaint(name string) {
	b.t.Helper()
	n := b.node(name)
	n.Spec.Taints = nil
	if err := b.c.Update(context.Background(), n); err != nil {
		b.t.Fatal(err)
	}
}

func (b *settingsTestbed) create(obj client.Object) {
	b.t.Helper()
	if err := b.c.Create(context.Background(), obj); err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { _ = b.c.Delete(context.Background(), obj, client.GracePeriodSeconds(0)) })
}

// apiPod is a Running and Ready pod of rs on node.
func (b *settingsTestbed) apiPod(name, node string, rs *appsv1.ReplicaSet) *corev1.Pod {
	b.t.Helper()
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, Labels: map[string]string{"app": "api"},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID, Controller: ptrTo(true)}}},
		Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}}
	b.create(p)
	p.Status = corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}
	if err := b.c.Status().Update(context.Background(), p); err != nil {
		b.t.Fatal(err)
	}
	return p
}

// observeAPIBudget is the disruption controller's view of default/api:
// allowed disruptions of healthy pods (one is wanted).
func (b *settingsTestbed) observeAPIBudget(allowed, healthy int32) {
	b.t.Helper()
	p := &policyv1.PodDisruptionBudget{}
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "api"}, p); err != nil {
		b.t.Fatal(err)
	}
	p.Status = policyv1.PodDisruptionBudgetStatus{ObservedGeneration: p.Generation, DisruptionsAllowed: allowed,
		CurrentHealthy: healthy, DesiredHealthy: 1, ExpectedPods: healthy}
	if err := b.c.Status().Update(context.Background(), p); err != nil {
		b.t.Fatal(err)
	}
}

func (b *settingsTestbed) deployment() *appsv1.Deployment {
	b.t.Helper()
	d := &appsv1.Deployment{}
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "api"}, d); err != nil {
		b.t.Fatal(err)
	}
	return d
}

func (b *settingsTestbed) setRollout(mutate func(cc *k4allv1alpha1.ClusterConfig)) {
	b.t.Helper()
	cc := b.clusterConfig()
	mutate(cc)
	if err := b.c.Update(context.Background(), cc); err != nil {
		b.t.Fatal(err)
	}
}

func rolloutCondition(cc *k4allv1alpha1.ClusterConfig) *metav1.Condition {
	return meta.FindStatusCondition(cc.Status.Conditions, k4allv1alpha1.ConditionNodeSettingsRollout)
}

func perNodeStatus(cc *k4allv1alpha1.ClusterConfig, name string) k4allv1alpha1.NodeSettingsStatus {
	for _, n := range cc.Status.Nodes.PerNode {
		if n.Name == name {
			return n
		}
	}
	return k4allv1alpha1.NodeSettingsStatus{}
}

func rolloutRecord(cc *k4allv1alpha1.ClusterConfig, id string) *k4allv1alpha1.RemediationRecordStatus {
	for i := range cc.Status.Nodes.Remediations {
		if cc.Status.Nodes.Remediations[i].ID == id {
			return &cc.Status.Nodes.Remediations[i]
		}
	}
	return nil
}

// expectCondition checks the NodeSettingsRollout condition's reason, and
// its message when message is not empty.
func expectCondition(t *testing.T, cc *k4allv1alpha1.ClusterConfig, reason, message string) {
	t.Helper()
	cond := rolloutCondition(cc)
	if cond == nil || cond.Reason != reason || (message != "" && cond.Message != message) {
		t.Fatalf("condition %+v, want %s %q", cond, reason, message)
	}
}

// expectRecord checks the phase of the rollout's record id.
func expectRecord(t *testing.T, cc *k4allv1alpha1.ClusterConfig, id string, phase k4allv1alpha1.RemediationPhase) *k4allv1alpha1.RemediationRecordStatus {
	t.Helper()
	rec := rolloutRecord(cc, id)
	if rec == nil || rec.Phase != phase {
		t.Fatalf("record %s = %+v, want %s (records %+v)", id, rec, phase, cc.Status.Nodes.Remediations)
	}
	return rec
}

// hasEvent tells whether the log has an Event of reason regarding the
// object named regarding ("<Kind> <namespace>/<name>").
func hasEvent(events []recordedEvent, reason, regarding string) bool {
	for _, e := range events {
		if e.reason == reason && e.regarding == regarding {
			return true
		}
	}
	return false
}

// v061Held is v0.6.1's message for ns-w held by default/api's budget.
const v061Held = "ns-w cannot be drained: PDB default/api allows no disruption of pod default/api-5d9c8-0 " +
	"(a single-instance CloudNativePG cluster? see docs/upgrades.md, Drains that never end); the node is not cordoned"

// heldByTheBudget checks the rollout held before ns-w's drain-restart by
// default/api's budget: pdb-scale-up can be approved, so the node waits for
// an answer; v0.6.1's words stay. With the budget's fixes off nothing can be
// approved: DrainBlocked. An approval for another settings hash answers
// nothing.
func heldByTheBudget(t *testing.T, b *settingsTestbed, events *eventLog, hash string) {
	cc := b.reconcile()
	if cc.Status.Nodes.Rollout.Phase != k4allv1alpha1.NodeRolloutBlocked || cc.Status.Nodes.SettingsHash != hash {
		t.Fatalf("rollout %+v, settingsHash %s (want %s)", cc.Status.Nodes.Rollout, cc.Status.Nodes.SettingsHash, hash)
	}
	expectCondition(t, cc, nodesettings.ReasonWaitingForApproval, v061Held)
	w := perNodeStatus(cc, "ns-w")
	if len(w.Blockers) != 1 || w.Blockers[0].Kind != readiness.KindPDBNeverAllows || w.Message != strings.TrimPrefix(v061Held, "ns-w ") {
		t.Fatalf("ns-w %+v", w)
	}
	offered := false
	for _, o := range w.Blockers[0].Remediations {
		offered = offered || (o.Remediation == "pdb-scale-up" && o.Target == apiDeployment && o.Mode == k4allv1alpha1.RemediationModeAsk)
	}
	if !offered {
		t.Fatalf("pdb-scale-up not offered: %+v", w.Blockers[0].Remediations)
	}
	if b.node("ns-w").Spec.Unschedulable || b.node("ns-cp").Spec.Unschedulable {
		t.Fatal("a node cordoned while held")
	}
	if _, ok := b.kubeletConfig().Annotations[nodesettings.ConfigMapAnnotation]; ok {
		t.Error("kubelet-config written while the first node is held")
	}
	if !hasEvent(events.take(), nodesettings.ReasonDrainBlocked, "ClusterConfig "+b.config) {
		t.Error("no DrainBlocked Event on the ClusterConfig")
	}

	b.setRollout(func(cc *k4allv1alpha1.ClusterConfig) {
		cc.Spec.Upgrades = &k4allv1alpha1.UpgradesConfig{Remediations: map[string]k4allv1alpha1.RemediationMode{
			"pdb-scale-up": k4allv1alpha1.RemediationModeOff, "pdb-relax-for-node": k4allv1alpha1.RemediationModeOff}}
	})
	expectCondition(t, b.reconcile(), nodesettings.ReasonDrainBlocked, v061Held)

	b.setRollout(func(cc *k4allv1alpha1.ClusterConfig) {
		cc.Spec.Upgrades = nil
		cc.Spec.Nodes.Rollout = &k4allv1alpha1.NodeRollout{Approvals: []k4allv1alpha1.NodeRolloutApproval{{Remediation: "pdb-scale-up",
			Target: apiDeployment, Decision: k4allv1alpha1.ApprovalApply, SettingsHash: "0123456789abcdef"}}}
	})
	cc = b.reconcile()
	expectCondition(t, cc, nodesettings.ReasonWaitingForApproval, "")
	if got := *b.deployment().Spec.Replicas; got != 1 || len(cc.Status.Nodes.Remediations) != 0 {
		t.Fatalf("replicas %d, records %+v after a stale approval", got, cc.Status.Nodes.Remediations)
	}
}

// scaledUpForTheHash approves pdb-scale-up for hash: one replica more, the
// record on the Deployment, the node not cordoned yet. Once the second
// replica runs on ns-cp and the budget lets one go, the change is ready and
// ns-w starts its step.
func scaledUpForTheHash(t *testing.T, b *settingsTestbed, hash, id string) {
	b.setRollout(func(cc *k4allv1alpha1.ClusterConfig) {
		cc.Spec.Nodes.Rollout.Approvals = append(cc.Spec.Nodes.Rollout.Approvals, k4allv1alpha1.NodeRolloutApproval{
			Remediation: "pdb-scale-up", Target: apiDeployment, SettingsHash: hash})
	})
	cc := b.reconcile()
	d := b.deployment()
	recs, err := k4allv1alpha1.DecodeRemediationRecords(d.Annotations[k4allv1alpha1.RemediationsAnnotation])
	if *d.Spec.Replicas != 2 || err != nil || len(recs) != 1 || recs[0].ID != id || recs[0].Hop != "nodes-"+hash ||
		d.Labels[k4allv1alpha1.RemediatedLabel] == "" {
		t.Fatalf("replicas %d, records %+v (%v), labels %v", *d.Spec.Replicas, recs, err, d.Labels)
	}
	if rec := expectRecord(t, cc, id, k4allv1alpha1.RemediationApplying); rec.By != k4allv1alpha1.RemediationByApproval {
		t.Errorf("record by %s", rec.By)
	}
	expectCondition(t, cc, nodesettings.ReasonRemediating, "")
	if b.node("ns-w").Spec.Unschedulable {
		t.Fatal("ns-w cordoned before the second replica runs")
	}

	rs := &appsv1.ReplicaSet{}
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "api-5d9c8"}, rs); err != nil {
		t.Fatal(err)
	}
	b.apiPod("api-5d9c8-1", "ns-cp", rs)
	b.observeAPIBudget(1, 2)
	expectRecord(t, b.reconcile(), id, k4allv1alpha1.RemediationApplied)
	if n := b.node("ns-w"); !n.Spec.Unschedulable || n.Annotations[nodesettings.StepAnnotation] == "" {
		t.Fatalf("ns-w not in its step: unschedulable=%v annotations=%v", n.Spec.Unschedulable, n.Annotations)
	}
}

// drainedWithTheChange runs ns-w's step: the drain evicts the first
// replica (the kubelet finishes it), the node gets its settings and is
// finished; the change stays through the step.
func drainedWithTheChange(t *testing.T, b *settingsTestbed, first *corev1.Pod, hash string) {
	b.reconcile()
	if !(&upgradeTestbed{t: t, c: b.c}).evicted(first) {
		t.Fatal("api-5d9c8-0 not evicted")
	}
	if err := b.c.Delete(context.Background(), first, client.GracePeriodSeconds(0)); client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
	b.observeAPIBudget(0, 1)
	b.reconcile()
	if got := b.node("ns-w").Annotations[nodesettings.TargetAnnotation]; got != hash {
		t.Fatalf("node-settings-target %q", got)
	}
	b.agentApplies("ns-w", hash)
	cc := b.reconcile()
	if n := b.node("ns-w"); n.Spec.Unschedulable || perNodeStatus(cc, "ns-w").Phase != nodesettings.PhaseDone {
		t.Fatalf("ns-w not finished: unschedulable=%v, %+v", n.Spec.Unschedulable, perNodeStatus(cc, "ns-w"))
	}
	if *b.deployment().Spec.Replicas != 2 {
		t.Fatal("put back before the node is out of its step")
	}
}

func TestNodeSettings_ABudgetHoldsTheRolloutUntilAnApprovedScaleUp(t *testing.T) {
	b := newSettingsTestbed(t, settingsNode("ns-cp", "bootstrap"), settingsNode("ns-w", "worker"))
	events := &eventLog{}
	b.r.Recorder = events
	b.untaint("ns-cp")
	b.untaint("ns-w")
	first := b.apiWorkload("ns-w")
	spec := &k4allv1alpha1.NodesConfig{Kubelet: &k4allv1alpha1.KubeletSettings{TopologyManagerScope: "pod"}} // drain-restart
	hash := nodesettings.FromSpec(spec).Hash()
	b.setNodes(spec)
	id := remediation.ID("pdb-scale-up", apiDeployment, "ns-w", remediation.RolloutHop(hash))

	heldByTheBudget(t, b, events, hash)
	scaledUpForTheHash(t, b, hash, id)
	drainedWithTheChange(t, b, first, hash)

	// ns-w has its settings: the replica count goes back, and ns-cp waits
	// for that.
	cc := b.reconcile()
	d := b.deployment()
	if *d.Spec.Replicas != 1 || d.Annotations[k4allv1alpha1.RemediationsAnnotation] != "" || d.Labels[k4allv1alpha1.RemediatedLabel] != "" {
		t.Fatalf("replicas %d, annotations %v, labels %v: not put back", *d.Spec.Replicas, d.Annotations, d.Labels)
	}
	expectCondition(t, cc, nodesettings.ReasonRestoring, "")
	if b.node("ns-cp").Spec.Unschedulable {
		t.Fatal("ns-cp cordoned before the change is back")
	}

	// Restored: the next node goes on. Its replica is alone again under
	// the budget, and the approval (for every node) scales up for it.
	cc = b.reconcile()
	expectRecord(t, cc, id, k4allv1alpha1.RemediationRestored)
	expectRecord(t, cc, remediation.ID("pdb-scale-up", apiDeployment, "ns-cp", remediation.RolloutHop(hash)), k4allv1alpha1.RemediationApplying)
	if got := *b.deployment().Spec.Replicas; got != 2 {
		t.Errorf("replicas %d for ns-cp's drain", got)
	}
	if !hasEvent(events.take(), "RemediationRestored", "Deployment default/api") {
		t.Error("no RemediationRestored Event on the Deployment")
	}
}

// A ClusterUpgrade's record still on its target holds the rollout: the two
// never run together, and a node has one set of records at a time.
func TestNodeSettings_WaitsWhileAClusterUpgradeHasChangesToPutBack(t *testing.T) {
	b := newSettingsTestbed(t, settingsNode("ns-cp", "bootstrap"), settingsNode("ns-w", "worker"))
	b.untaint("ns-cp")
	b.untaint("ns-w")
	b.apiWorkload("ns-w")
	value, err := k4allv1alpha1.EncodeRemediationRecords([]k4allv1alpha1.RemediationRecord{{V: 1,
		ID: remediation.ID("pdb-scale-up", apiDeployment, "ns-w", "v2.7.2"), Remediation: "pdb-scale-up", Node: "ns-w",
		Hop: "v2.7.2", At: metav1.Now(), Saved: map[string]interface{}{"spec": map[string]interface{}{"replicas": int64(1)}},
		Set: map[string]interface{}{"spec": map[string]interface{}{"replicas": int64(2)}}}})
	if err != nil {
		t.Fatal(err)
	}
	d := b.deployment()
	d.Labels = map[string]string{k4allv1alpha1.RemediatedLabel: "true"}
	d.Annotations = map[string]string{k4allv1alpha1.RemediationsAnnotation: value}
	if err := b.c.Update(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	b.setNodes(&k4allv1alpha1.NodesConfig{Hugepages: map[string]int32{"1Gi": 2}})

	cc := b.reconcile()
	cond := rolloutCondition(cc)
	if cond == nil || cond.Reason != nodesettings.ReasonUpgradeInProgress || !strings.Contains(cond.Message, "pdb-scale-up on Deployment default/api for ns-w") ||
		!strings.Contains(cond.Message, "fix the cause, then annotate the ClusterUpgrade with "+k4allv1alpha1.ClusterUpgradeRetryAnnotation) {
		t.Fatalf("condition %+v", cond)
	}
	if len(cc.Status.Nodes.Remediations) != 0 {
		t.Errorf("the upgrade's record taken as the rollout's: %+v", cc.Status.Nodes.Remediations)
	}
	if b.node("ns-w").Spec.Unschedulable {
		t.Error("ns-w cordoned while the upgrade has changes to put back")
	}
}

// remediatedDeployment creates default/api at 2 replicas, with the record of
// pdb-scale-up for node in hop on it, as k4all leaves it before the restore.
func remediatedDeployment(t *testing.T, c client.Client, node, hop string) string {
	t.Helper()
	id := remediation.ID("pdb-scale-up", apiDeployment, node, hop)
	value, err := k4allv1alpha1.EncodeRemediationRecords([]k4allv1alpha1.RemediationRecord{{V: 1, ID: id, Remediation: "pdb-scale-up",
		Node: node, Hop: hop, At: metav1.Now(), By: k4allv1alpha1.RemediationByApproval,
		Saved: map[string]interface{}{"spec": map[string]interface{}{"replicas": int64(1)}},
		Set:   map[string]interface{}{"spec": map[string]interface{}{"replicas": int64(2)}}}})
	if err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{"app": "api"}
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "api",
		Labels:      map[string]string{k4allv1alpha1.RemediatedLabel: "true"},
		Annotations: map[string]string{k4allv1alpha1.RemediationsAnnotation: value}},
		Spec: appsv1.DeploymentSpec{Replicas: ptrTo(int32(2)), Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "busybox"}}}}}}
	if err := c.Create(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), d) })
	return id
}

// restoredOnceThenDropped checks, over the statuses of three reconciles,
// that a record is put back, shows Restored as the operation ends (with its
// RemediationRestored Event on the operation and on the Deployment), and is
// dropped at the next one.
func restoredOnceThenDropped(t *testing.T, c client.Client, events *eventLog, regarding string, reconcile func() []k4allv1alpha1.RemediationRecordStatus, id string) {
	t.Helper()
	find := func(recs []k4allv1alpha1.RemediationRecordStatus) *k4allv1alpha1.RemediationRecordStatus {
		for i := range recs {
			if recs[i].ID == id {
				return &recs[i]
			}
		}
		return nil
	}
	if rec := find(reconcile()); rec == nil || rec.Phase != k4allv1alpha1.RemediationRestoring {
		t.Fatalf("record %+v, want Restoring", rec)
	}
	d := &appsv1.Deployment{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "api"}, d); err != nil {
		t.Fatal(err)
	}
	if *d.Spec.Replicas != 1 {
		t.Fatalf("replicas %d, want the saved 1 back", *d.Spec.Replicas)
	}
	if rec := find(reconcile()); rec == nil || rec.Phase != k4allv1alpha1.RemediationRestored {
		t.Fatalf("record %+v: the last one put back shows Restored as the operation ends", rec)
	}
	got := events.take()
	if !hasEvent(got, "RemediationRestored", regarding) || !hasEvent(got, "RemediationRestored", "Deployment default/api") {
		t.Errorf("RemediationRestored Events %+v, want on %s and on the Deployment", got, regarding)
	}
	if rec := find(reconcile()); rec != nil {
		t.Errorf("record %+v: dropped once the operation has ended", rec)
	}
}

// The rollout's last record put back has its RemediationRestored Event.
func TestNodeSettings_TheLastRestoreHasItsEvent(t *testing.T) {
	b := newSettingsTestbed(t, settingsNode("ns-only", "bootstrap"))
	events := &eventLog{}
	b.r.Recorder = events
	spec := &k4allv1alpha1.NodesConfig{Hugepages: map[string]int32{"1Gi": 2}}
	hash := nodesettings.FromSpec(spec).Hash()
	b.agentApplies("ns-only", hash)
	id := remediatedDeployment(t, b.c, "ns-only", remediation.RolloutHop(hash))
	b.setNodes(spec)
	restoredOnceThenDropped(t, b.c, events, "ClusterConfig "+b.config, func() []k4allv1alpha1.RemediationRecordStatus {
		return b.reconcile().Status.Nodes.Remediations
	}, id)
}

// The ClusterUpgrade's last record put back has its RemediationRestored
// Event.
func TestClusterUpgrade_TheLastRestoreHasItsEvent(t *testing.T) {
	b := newUpgradeTestbed(t, upgradeNode("cu-cp", "bootstrap", nextRelease), upgradeNode("cu-w", "worker", nextRelease))
	events := &eventLog{}
	b.r.Recorder = events
	b.reconcile()
	id := remediatedDeployment(t, b.c, "cu-cp", nextRelease)
	b.targetNextRelease()
	restoredOnceThenDropped(t, b.c, events, "ClusterUpgrade k4all", func() []k4allv1alpha1.RemediationRecordStatus {
		return b.reconcile().Status.Remediations
	}, id)
}

// k4all-operator#102: a fix that the API server refused is applied again when
// an admin sets the retry annotation on the ClusterConfig, which goes, and
// the metric counts it as the rollout's.
func TestNodeSettings_TheRetryAnnotationAppliesAFailedFixAgain(t *testing.T) {
	b := newSettingsTestbed(t, settingsNode("ns-cp", "bootstrap"), settingsNode("ns-w", "worker"))
	b.untaint("ns-cp")
	b.untaint("ns-w")
	b.apiWorkload("ns-w")
	spec := &k4allv1alpha1.NodesConfig{Kubelet: &k4allv1alpha1.KubeletSettings{TopologyManagerScope: "pod"}} // drain-restart
	hash := nodesettings.FromSpec(spec).Hash()
	spec.Rollout = &k4allv1alpha1.NodeRollout{Approvals: []k4allv1alpha1.NodeRolloutApproval{{Remediation: "pdb-scale-up",
		Target: apiDeployment, SettingsHash: hash}}}
	b.setNodes(spec)
	id := remediation.ID("pdb-scale-up", apiDeployment, "ns-w", remediation.RolloutHop(hash))

	normal := b.r.Client
	ww, err := client.NewWithWatch(envtestConfig(t), client.Options{Scheme: gateScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	b.r.Client = interceptor.NewClient(ww, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if obj.GetObjectKind().GroupVersionKind().Kind == apiDeployment.Kind {
				return apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "deployments"}, obj.GetName(), errors.New("a policy denies it"))
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	expectRecord(t, b.reconcile(), id, k4allv1alpha1.RemediationFailed)
	b.r.Client = normal
	expectRecord(t, b.reconcile(), id, k4allv1alpha1.RemediationFailed)

	for _, ask := range []struct {
		name, value string
		want        k4allv1alpha1.RemediationPhase
	}{
		{k4allv1alpha1.ClusterUpgradeRetryRemediationAnnotation, "rm-0000000000", k4allv1alpha1.RemediationFailed},
		{k4allv1alpha1.ClusterUpgradeRetryAnnotation, "now", k4allv1alpha1.RemediationApplying},
	} {
		b.setRollout(func(cc *k4allv1alpha1.ClusterConfig) {
			metav1.SetMetaDataAnnotation(&cc.ObjectMeta, ask.name, ask.value)
		})
		b.reconcile()
		cc := b.clusterConfig()
		expectRecord(t, cc, id, ask.want)
		if _, ok := cc.Annotations[ask.name]; ok {
			t.Errorf("annotation %s left", ask.name)
		}
	}
	if got := *b.deployment().Spec.Replicas; got != 2 {
		t.Errorf("replicas %d after the retry", got)
	}
	if got := gaugeValue(t, "k4all_remediations_active", "operation", "node-settings"); got != 1 {
		t.Errorf("active of the rollout = %v", got)
	}
}
