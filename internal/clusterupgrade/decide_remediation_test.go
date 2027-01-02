package clusterupgrade

import (
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/readiness"
	"github.com/gpillon/k4all-operator/internal/remediation"
	"github.com/gpillon/k4all-operator/internal/remediation/ledger"
)

// The remediations of the readiness spec §6 and §8 (OP-06): how the answers
// (approvals of the upgrade, modes of the ClusterConfig) let a finding go or
// apply a change before the cordon, and when the change is put back.

func catalog(t *testing.T) *readiness.RuleSet {
	t.Helper()
	rs, err := readiness.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

var pgCluster = ref("postgresql.cnpg.io", "Cluster", "db", "app-pg")

// window is the remediation most cases approve.
const window = "cnpg-maintenance-window"

func opt(id string, target k4allv1alpha1.ObjectRef, mode k4allv1alpha1.RemediationMode) k4allv1alpha1.RemediationOption {
	return k4allv1alpha1.RemediationOption{Remediation: id, Target: target, Mode: mode, Risk: k4allv1alpha1.RemediationRiskDowntime}
}

// cnpgWith is the single-instance CNPG finding with the seed options, in
// the modes given (ask when left out).
func cnpgWith(modes ...k4allv1alpha1.RemediationMode) readiness.Finding {
	f := cnpgSingle
	ids := []string{"cnpg-disable-pdb", "cnpg-maintenance-window", "cnpg-add-replica"}
	f.Remediations = nil
	for i, id := range ids {
		m := k4allv1alpha1.RemediationModeAsk
		if i < len(modes) {
			m = modes[i]
		}
		f.Remediations = append(f.Remediations, opt(id, pgCluster, m))
	}
	return f
}

func approve(id string, target k4allv1alpha1.ObjectRef, decision k4allv1alpha1.ApprovalDecision, node string) k4allv1alpha1.RemediationApproval {
	return k4allv1alpha1.RemediationApproval{Remediation: id, Target: target, Decision: decision, Node: node, Release: lastRelease}
}

// world drives Decide as the controller does: it keeps the records on
// their targets as the actions write them, and says what their conditions
// say (ready, restored).
type world struct {
	t        *testing.T
	in       Input
	onTarget map[string]bool
	// When each record was put back.
	restoredAt map[string]time.Time
	ready      bool
	restored   bool
	status     k4allv1alpha1.ClusterUpgradeStatus
	actions    []Action
}

func newWorld(t *testing.T, findings map[string][]readiness.Finding, approvals ...k4allv1alpha1.RemediationApproval) *world {
	in := Input{Spec: target(lastRelease), Nodes: threeNodes("v2.5.0"), Graph: graph(t), Now: now, Catalog: catalog(t)}
	in.Spec.Approvals = approvals
	in.Readiness = checked(findings)
	return &world{t: t, in: in, onTarget: map[string]bool{}, restoredAt: map[string]time.Time{}}
}

// decide runs one Decide on the records as the last one left them.
func (w *world) decide() *world {
	w.t.Helper()
	w.in.Records = nil
	for _, r := range w.status.Remediations {
		o := remediation.Observed{RemediationRecordStatus: r, OnTarget: w.onTarget[r.ID], Ready: w.ready,
			RestoreWhen: true, Restored: w.restored}
		if r.Phase == k4allv1alpha1.RemediationRestoring {
			o.RestoreStarted = w.restoredAt[r.ID]
		}
		w.in.Records = append(w.in.Records, o)
	}
	w.status, w.actions = Decide(w.in)
	for _, a := range w.actions {
		switch a.Kind {
		case ApplyRemediation:
			w.onTarget[a.Record.ID] = true
		case RestoreRemediation:
			w.onTarget[a.Record.ID] = false
			w.restoredAt[a.Record.ID] = w.in.Now
		}
	}
	w.in.Previous = w.status
	return w
}

func (w *world) kinds() []ActionKind {
	out := make([]ActionKind, 0, len(w.actions))
	for _, a := range w.actions {
		out = append(out, a.Kind)
	}
	return out
}

// window is the record of cnpg-maintenance-window, the remediation most
// cases approve.
func (w *world) windowRecord() *k4allv1alpha1.RemediationRecordStatus {
	for i := range w.status.Remediations {
		if w.status.Remediations[i].Remediation == window {
			return &w.status.Remediations[i]
		}
	}
	return nil
}

// cp0 is cp-0's status, the node every case drains first.
func (w *world) cp0() k4allv1alpha1.NodeUpgradeStatus {
	for _, n := range w.status.Nodes {
		if n.Name == opNode {
			return n
		}
	}
	w.t.Fatalf("no node %s", opNode)
	return k4allv1alpha1.NodeUpgradeStatus{}
}

// expectNode checks cp-0, the node every case drains first.
func (w *world) expectNode(phase k4allv1alpha1.NodeUpgradePhase, reason k4allv1alpha1.NodeUpgradeReason) {
	w.t.Helper()
	if n := w.cp0(); n.Phase != phase || n.Reason != reason {
		w.t.Errorf("%s = %s/%s (%s), want %s/%s", opNode, n.Phase, n.Reason, n.Message, phase, reason)
	}
}

func (w *world) expectKinds(want ...ActionKind) {
	w.t.Helper()
	got := w.kinds()
	if strings.Join(kindStrings(got), ",") != strings.Join(kindStrings(want), ",") {
		w.t.Errorf("actions %v, want %v", got, want)
	}
}

func kindStrings(ks []ActionKind) []string {
	out := make([]string, 0, len(ks))
	for _, k := range ks {
		out = append(out, string(k))
	}
	return out
}

func TestRemediation_WaitsForAnAnswer(t *testing.T) {
	w := newWorld(t, map[string][]readiness.Finding{"cp-0": {cnpgWith()}}).decide()
	w.expectKinds()
	w.expectNode(k4allv1alpha1.NodeUpgradePending, k4allv1alpha1.NodeReasonWaitingForApproval)
	if c := condition(w.status, k4allv1alpha1.ConditionBlocked); c == nil || c.Reason != string(k4allv1alpha1.NodeReasonWaitingForApproval) {
		t.Errorf("Blocked = %+v", c)
	}
	// v0.6.1's words for the budget stay: the k4all addon 0.2.1 reads them.
	if w.status.Message != "v2.6.0: cp-0 "+budgetMessage {
		t.Errorf("message %q", w.status.Message)
	}
	if b := w.cp0().Blockers; len(b) != 1 || len(b[0].Remediations) != 3 {
		t.Errorf("blockers %+v", b)
	}
}

// A finding that blocks with no change to approve (only an Accept) is
// DrainBlocked, as in OP-05.
func TestRemediation_BlocksWithoutAFixIsDrainBlocked(t *testing.T) {
	bare := barePod
	bare.Remediations = []k4allv1alpha1.RemediationOption{opt(readiness.AcknowledgeID, bare.Object, k4allv1alpha1.RemediationModeAsk)}
	w := newWorld(t, map[string][]readiness.Finding{"cp-0": {bare}}).decide()
	w.expectKinds()
	w.expectNode(k4allv1alpha1.NodeUpgradePending, k4allv1alpha1.NodeReasonDrainBlocked)
	if w.cp0().Message != barePodMessage {
		t.Errorf("message %q: v0.6.1's words", w.cp0().Message)
	}
}

// An approved Apply: Remediating while the change is applied and until its
// readyWhen holds, then the cordon. Through the hop the record stays; once
// the node is done it is put back, and the next node waits for that.
func TestRemediation_ApprovedApplyThenCordonThenRestore(t *testing.T) {
	w := newWorld(t, map[string][]readiness.Finding{"cp-0": {cnpgWith()}},
		approve("cnpg-maintenance-window", pgCluster, k4allv1alpha1.ApprovalApply, ""))
	w.decide()
	w.expectKinds(ApplyRemediation)
	w.expectNode(k4allv1alpha1.NodeUpgradePending, k4allv1alpha1.NodeReasonRemediating)
	a := w.actions[0]
	if a.Node != opNode || a.Record.Remediation != window || a.Record.Target != pgCluster ||
		a.Record.Hop != firstHop || a.Record.By != k4allv1alpha1.RemediationByApproval ||
		a.Record.ID != remediation.ID("cnpg-maintenance-window", pgCluster, "cp-0", firstHop) {
		t.Errorf("apply %+v", a.Record)
	}
	if r := w.windowRecord(); r == nil || r.Phase != k4allv1alpha1.RemediationApplying || r.AppliedAt == nil {
		t.Fatalf("record %+v", r)
	}

	// Not ready yet: it waits, and applies nothing more.
	w.decide()
	w.expectKinds()
	w.expectNode(k4allv1alpha1.NodeUpgradePending, k4allv1alpha1.NodeReasonRemediating)

	// readyWhen holds: Applied, and the node is cordoned.
	w.ready = true
	w.decide()
	w.expectKinds(Cordon)
	if r := w.windowRecord(); r.Phase != k4allv1alpha1.RemediationApplied {
		t.Errorf("record %s", r.Phase)
	}

	// Through the hop the record stays.
	cp0 := &w.in.Nodes[2]
	cp0.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] = k4allv1alpha1.NodeCordonedByOperator
	w.in.Readiness = nil
	w.decide()
	if r := w.windowRecord(); r.Phase != k4allv1alpha1.RemediationApplied || len(w.kinds()) != 1 {
		t.Errorf("while it drains: %s, %v", r.Phase, w.kinds())
	}

	// Done with the hop: put back; the next node waits until it is.
	delete(cp0.Annotations, k4allv1alpha1.NodeUpgradeCordonedAnnotation)
	cp0.Annotations[k4allv1alpha1.NodeReleaseAnnotation] = firstHop
	w.in.Readiness = checked(nil)
	w.decide()
	w.expectKinds(RestoreRemediation)
	w.expectNode(k4allv1alpha1.NodeUpgradeDone, k4allv1alpha1.NodeReasonRestoring)
	if c := condition(w.status, k4allv1alpha1.ConditionBlocked); c == nil || c.Reason != string(k4allv1alpha1.NodeReasonRestoring) {
		t.Errorf("Blocked = %+v", c)
	}
	w.decide()
	w.expectKinds()
	w.restored = true
	w.decide()
	if r := w.windowRecord(); r.Phase != k4allv1alpha1.RemediationRestored {
		t.Errorf("record %s", r.Phase)
	}
	w.expectKinds(Cordon)
	if w.actions[0].Node != "cp-1" {
		t.Errorf("cordon %s, want cp-1", w.actions[0].Node)
	}
}

func TestRemediation_AutoAppliesWithoutAnApproval(t *testing.T) {
	w := newWorld(t, map[string][]readiness.Finding{"cp-0": {cnpgWith(k4allv1alpha1.RemediationModeAsk, k4allv1alpha1.RemediationModeAuto)}}).decide()
	w.expectKinds(ApplyRemediation)
	if r := w.actions[0].Record; r.Remediation != window || r.By != k4allv1alpha1.RemediationByAuto {
		t.Errorf("apply %+v", r)
	}

	// An Apply approval wins over auto.
	w = newWorld(t, map[string][]readiness.Finding{"cp-0": {cnpgWith(k4allv1alpha1.RemediationModeAsk, k4allv1alpha1.RemediationModeAuto)}},
		approve("cnpg-add-replica", pgCluster, "", "")).decide()
	if r := w.actions[0].Record; r.Remediation != "cnpg-add-replica" || r.By != k4allv1alpha1.RemediationByApproval {
		t.Errorf("apply %+v, want the approval's (no decision is Apply)", r)
	}

	// Several in auto: the first in offer order.
	w = newWorld(t, map[string][]readiness.Finding{"cp-0": {cnpgWith(k4allv1alpha1.RemediationModeAuto, k4allv1alpha1.RemediationModeAuto)}}).decide()
	if r := w.actions[0].Record; r.Remediation != "cnpg-disable-pdb" {
		t.Errorf("apply %+v, want the first in auto", r)
	}
}

// auto on an entry the catalog does not mark autoAllowed is never applied
// by itself (the readiness check reads it as ask; Decide checks again).
func TestRemediation_AutoNotAllowedWaits(t *testing.T) {
	f := cnpgWith(k4allv1alpha1.RemediationModeAsk, k4allv1alpha1.RemediationModeAsk, k4allv1alpha1.RemediationModeAuto)
	w := newWorld(t, map[string][]readiness.Finding{"cp-0": {f}}).decide()
	w.expectKinds()
	w.expectNode(k4allv1alpha1.NodeUpgradePending, k4allv1alpha1.NodeReasonWaitingForApproval)
}

// Accept on a finding that blocks: cordoned and drained anyway, up to the
// drain timeout.
func TestRemediation_AcceptCordonsAnyway(t *testing.T) {
	w := newWorld(t, map[string][]readiness.Finding{"cp-0": {cnpgWith()}},
		approve("cnpg-disable-pdb", pgCluster, k4allv1alpha1.ApprovalAccept, "cp-0")).decide()
	w.expectKinds(Cordon)
	if len(w.status.Remediations) != 0 {
		t.Errorf("records %+v: an Accept changes nothing", w.status.Remediations)
	}
	// Then the drain runs as before #87, up to its timeout.
	in := draining(t, now.Add(-31*time.Minute), 1)
	in.Catalog, in.Spec = catalog(t), w.in.Spec
	status, _ := Decide(in)
	if n := status.Nodes[0]; n.Phase != k4allv1alpha1.NodeUpgradeFailed || n.Reason != k4allv1alpha1.NodeReasonDrainTimeout {
		t.Errorf("cp-0 = %s/%s", n.Phase, n.Reason)
	}
}

func TestRemediation_ApprovalsAreBoundToTheReleaseAndTheNode(t *testing.T) {
	other := approve("cnpg-maintenance-window", pgCluster, k4allv1alpha1.ApprovalApply, "")
	other.Release = "v2.6.1"
	w := newWorld(t, map[string][]readiness.Finding{"cp-0": {cnpgWith()}}, other).decide()
	w.expectKinds()
	w.expectNode(k4allv1alpha1.NodeUpgradePending, k4allv1alpha1.NodeReasonWaitingForApproval)

	w = newWorld(t, map[string][]readiness.Finding{"cp-0": {cnpgWith()}},
		approve("cnpg-maintenance-window", pgCluster, k4allv1alpha1.ApprovalApply, "w-0")).decide()
	w.expectKinds()
	w.expectNode(k4allv1alpha1.NodeUpgradePending, k4allv1alpha1.NodeReasonWaitingForApproval)

	w = newWorld(t, map[string][]readiness.Finding{"cp-0": {cnpgWith()}},
		approve("cnpg-maintenance-window", pgCluster, k4allv1alpha1.ApprovalApply, "cp-0")).decide()
	w.expectKinds(ApplyRemediation)

	// An approval of another target answers nothing.
	w = newWorld(t, map[string][]readiness.Finding{"cp-0": {cnpgWith()}},
		approve("cnpg-maintenance-window", ref("postgresql.cnpg.io", "Cluster", "db", "other"), k4allv1alpha1.ApprovalApply, "")).decide()
	w.expectKinds()
}

func TestRemediation_ConfirmDisruptions(t *testing.T) {
	vm := vmShutdown
	vm.Remediations = []k4allv1alpha1.RemediationOption{opt("vm-stop-start", vm.Object, k4allv1alpha1.RemediationModeAsk)}
	findings := map[string][]readiness.Finding{"cp-0": {vm}}

	// Without confirmDisruptions it does not wait.
	w := newWorld(t, findings).decide()
	w.expectKinds(Cordon)

	w = newWorld(t, findings)
	w.in.Spec.Drain.ConfirmDisruptions = true
	w.decide()
	w.expectKinds()
	w.expectNode(k4allv1alpha1.NodeUpgradePending, k4allv1alpha1.NodeReasonWaitingForApproval)

	// Accept (the addon writes it on acknowledge, or the first option).
	w.in.Spec.Approvals = []k4allv1alpha1.RemediationApproval{approve("vm-stop-start", vm.Object, k4allv1alpha1.ApprovalAccept, "cp-0")}
	w.decide()
	w.expectKinds(Cordon)

	// Mode off: report only, it does not wait.
	off := vm
	off.Remediations = []k4allv1alpha1.RemediationOption{opt("vm-stop-start", vm.Object, k4allv1alpha1.RemediationModeOff)}
	w = newWorld(t, map[string][]readiness.Finding{"cp-0": {off}})
	w.in.Spec.Drain.ConfirmDisruptions = true
	w.decide()
	w.expectKinds(Cordon)

	// An approved fix of a finding that disrupts runs before the cordon,
	// with or without confirmDisruptions.
	w = newWorld(t, findings, approve("vm-stop-start", vm.Object, k4allv1alpha1.ApprovalApply, ""))
	w.decide()
	w.expectKinds(ApplyRemediation)
	w.expectNode(k4allv1alpha1.NodeUpgradePending, k4allv1alpha1.NodeReasonRemediating)
}

// Mode off on a finding that blocks: it still holds, and an Apply approval
// of it applies nothing.
func TestRemediation_OffOnABlockingFindingStillHolds(t *testing.T) {
	f := cnpgWith(k4allv1alpha1.RemediationModeOff, k4allv1alpha1.RemediationModeOff, k4allv1alpha1.RemediationModeOff)
	w := newWorld(t, map[string][]readiness.Finding{"cp-0": {f}},
		approve("cnpg-maintenance-window", pgCluster, k4allv1alpha1.ApprovalApply, "")).decide()
	w.expectKinds()
	w.expectNode(k4allv1alpha1.NodeUpgradePending, k4allv1alpha1.NodeReasonDrainBlocked)
}

// While something else holds the node, nothing is applied for it: a
// stopped VM must not stay off while the node waits.
func TestRemediation_NothingAppliedWhileTheNodeIsHeld(t *testing.T) {
	w := newWorld(t, map[string][]readiness.Finding{"cp-0": {cnpgWith(k4allv1alpha1.RemediationModeAuto), pdbExhausted}}).decide()
	w.expectKinds()
	w.expectNode(k4allv1alpha1.NodeUpgradePending, k4allv1alpha1.NodeReasonDrainBlocked)
}

// withApplied is a world whose cp-0 has the maintenance window Applied.
func withApplied(t *testing.T) *world {
	w := newWorld(t, map[string][]readiness.Finding{"cp-0": {cnpgWith()}},
		approve("cnpg-maintenance-window", pgCluster, k4allv1alpha1.ApprovalApply, ""))
	w.decide()
	w.ready = true
	w.decide()
	if r := w.windowRecord(); r == nil || r.Phase != k4allv1alpha1.RemediationApplied {
		t.Fatalf("record %+v", r)
	}
	return w
}

func TestRemediation_PauseAndStopRestoreANodeNotYetCordoned(t *testing.T) {
	w := newWorld(t, map[string][]readiness.Finding{"cp-0": {cnpgWith()}},
		approve("cnpg-maintenance-window", pgCluster, k4allv1alpha1.ApprovalApply, "")).decide()
	w.in.Spec.Paused = true
	w.decide()
	w.expectKinds(RestoreRemediation)
	if w.status.Phase != k4allv1alpha1.ClusterUpgradePaused {
		t.Errorf("phase %s", w.status.Phase)
	}
	w.restored = true
	w.decide()
	if r := w.windowRecord(); r.Phase != k4allv1alpha1.RemediationRestored {
		t.Errorf("record %s", r.Phase)
	}
	// Unpaused: applied again before the cordon.
	w.in.Spec.Paused, w.restored = false, false
	w.decide()
	w.expectKinds(ApplyRemediation)

	// Stopped (targetRelease emptied): put back at once, and dropped once
	// done, the upgrade being over: the status that ends it shows it
	// Restored (its Event), the next one drops it.
	w = withApplied(t)
	w.in.Spec.TargetRelease = ""
	w.decide()
	w.expectKinds(RestoreRemediation)
	if w.status.Phase != k4allv1alpha1.ClusterUpgradeProgressing || !strings.Contains(w.status.Message, "putting back") {
		t.Errorf("upgrade %s %q, want Progressing while k4all puts things back", w.status.Phase, w.status.Message)
	}
	w.restored = true
	w.decide()
	if r := w.windowRecord(); r == nil || r.Phase != k4allv1alpha1.RemediationRestored || w.status.Phase != k4allv1alpha1.ClusterUpgradeIdle {
		t.Errorf("records %+v, phase %s: want it Restored as the upgrade ends", w.status.Remediations, w.status.Phase)
	}
	w.decide()
	if len(w.status.Remediations) != 0 || w.status.Phase != k4allv1alpha1.ClusterUpgradeIdle {
		t.Errorf("records %+v, phase %s: want none once the upgrade ended", w.status.Remediations, w.status.Phase)
	}
}

// The node in flight keeps its records through a pause, a failed drain and
// a stop, until it finishes; the operator finishing an abandoned node puts
// them back.
func TestRemediation_TheNodeInFlightKeepsItsRecords(t *testing.T) {
	w := withApplied(t)
	cp0 := &w.in.Nodes[2]
	cp0.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] = k4allv1alpha1.NodeCordonedByOperator
	started := metav1.NewTime(now.Add(-31 * time.Minute))
	w.in.Previous.Nodes[0].Phase, w.in.Previous.Nodes[0].DrainStartedAt = k4allv1alpha1.NodeUpgradeDraining, &started
	w.in.Pods = map[string][]Pod{"cp-0": appPods(1, started.Time)}
	w.in.Readiness = nil

	w.in.Spec.Paused = true
	w.decide()
	if r := w.windowRecord(); r.Phase != k4allv1alpha1.RemediationApplied {
		t.Errorf("paused: %s", r.Phase)
	}
	// DrainTimeout: kept, the retry drains again.
	w.in.Spec.Paused = false
	w.decide()
	w.expectNode(k4allv1alpha1.NodeUpgradeFailed, k4allv1alpha1.NodeReasonDrainTimeout)
	if r := w.windowRecord(); r.Phase != k4allv1alpha1.RemediationApplied {
		t.Errorf("drain timed out: %s", r.Phase)
	}
	// The node's message names them (#102), the same at the next Decide.
	message := w.cp0().Message
	if !strings.Contains(message, "; still in place for it: "+recordText(w)+" (put back after its hop, or when spec.targetRelease is emptied)") ||
		!strings.Contains(w.status.Message, recordText(w)) || len([]rune(message)) > readiness.MaxMessage {
		t.Errorf("cp-0 %q, upgrade %q", message, w.status.Message)
	}
	w.decide()
	if got := w.cp0().Message; got != message {
		t.Errorf("cp-0 %q, then %q", message, got)
	}
	// Asked for the hop after a retry, abandoned on the node, then stopped:
	// the operator finishes it, and puts its records back.
	w.in.Previous.Nodes[0].Phase, w.in.Previous.Nodes[0].Reason = k4allv1alpha1.NodeUpgradeUpgrading, ""
	cp0.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation] = "ABANDONED"
	w.decide()
	w.expectNode(k4allv1alpha1.NodeUpgradeFailed, k4allv1alpha1.NodeReasonAbandoned)
	if r := w.windowRecord(); r.Phase != k4allv1alpha1.RemediationApplied {
		t.Errorf("abandoned, not finished: %s", r.Phase)
	}
	w.in.Spec.TargetRelease = ""
	w.decide()
	w.expectKinds(Finish)
	delete(cp0.Annotations, k4allv1alpha1.NodeUpgradeCordonedAnnotation)
	w.decide()
	w.expectKinds(RestoreRemediation)
}

func recordText(w *world) string { return ledger.RecordText(*w.windowRecord()) }

// A refused put-back: the record says what was refused and what a person can
// do, and so do its node and the upgrade, at the next Decide too.
func TestRemediation_ARefusedPutBackSaysWhatToDo(t *testing.T) {
	w := withApplied(t)
	w.in.Nodes[2].Annotations[k4allv1alpha1.NodeReleaseAnnotation] = firstHop
	w.in.Readiness = checked(nil)
	w.decide()
	id := w.windowRecord().ID
	NoteRestoreFailed(w.in, &w.status, id, `clusters "app-pg" is forbidden: `+strings.Repeat("k4all-operator cannot patch it, ", 10))
	w.onTarget[id] = true // nothing was put back
	w.in.Previous = w.status
	for _, when := range []string{"refused", "the next Decide"} {
		for what, message := range map[string]string{"record": w.windowRecord().Message, "node": w.cp0().Message, "upgrade": w.status.Message} {
			if !strings.Contains(message, `clusters "app-pg" is forbidden`) ||
				(what == "record" && !strings.HasSuffix(message, "Let k4all-operator change it, then set the retry annotation")) {
				t.Errorf("%s: the %s says %q", when, what, message)
			}
		}
		w.decide()
	}
}

func TestRemediation_RestoreFailedStopsTheNextNode(t *testing.T) {
	w := withApplied(t)
	cp0 := &w.in.Nodes[2]
	cp0.Annotations[k4allv1alpha1.NodeReleaseAnnotation] = firstHop
	w.in.Readiness = checked(nil)
	w.decide()
	w.expectKinds(RestoreRemediation)

	// restoredWhen does not hold in time.
	w.in.Now = now.Add(time.Hour)
	w.decide()
	r := w.windowRecord()
	if !remediation.FailedRestore(*r) {
		t.Fatalf("record %s %q", r.Phase, r.Message)
	}
	w.expectKinds()
	w.expectNode(k4allv1alpha1.NodeUpgradeFailed, k4allv1alpha1.NodeReasonRestoreFailed)
	if w.status.Phase != k4allv1alpha1.ClusterUpgradeFailed {
		t.Errorf("upgrade %s", w.status.Phase)
	}
	for _, typ := range []string{k4allv1alpha1.ConditionBlocked, k4allv1alpha1.ConditionFailed} {
		if c := condition(w.status, typ); c == nil || c.Status != metav1.ConditionTrue || c.Reason != string(k4allv1alpha1.NodeReasonRestoreFailed) {
			t.Errorf("%s = %+v", typ, c)
		}
	}
	// Still failed: nothing starts.
	w.decide()
	w.expectKinds()

	// retry tries the restore again.
	w.in.Retry = true
	w.decide()
	w.expectKinds(RestoreRemediation)
	w.in.Retry = false
	w.restored = true
	w.decide()
	w.expectKinds(Cordon)
}

// #100: a retry, of the upgrade or of the failed record, leaves a failed
// fix that an Accept answers for its node, or whose finding has another
// option approved: the Accept, or that option, goes on. The retry of one
// record touches no other.
func TestRemediation_ARetryLeavesTheOtherAnswers(t *testing.T) {
	const addReplica = "cnpg-add-replica"
	failed := func(approvals ...k4allv1alpha1.RemediationApproval) *world {
		w := newWorld(t, map[string][]readiness.Finding{"cp-0": {cnpgWith()}},
			approve(window, pgCluster, k4allv1alpha1.ApprovalApply, ""))
		w.decide()
		w.in.Now = now.Add(11 * time.Minute)
		w.decide()
		if r := w.windowRecord(); r == nil || !remediation.FailedApply(*r) {
			t.Fatalf("record %+v", r)
		}
		w.in.Now = now.Add(13 * time.Minute)
		w.in.Spec.Approvals = append(w.in.Spec.Approvals, approvals...)
		return w
	}
	retries := map[string]func(*world){
		"the upgrade's retry": func(w *world) { w.in.Retry = true },
		"that record's retry": func(w *world) { w.in.RetryRecords = []string{w.windowRecord().ID} },
	}
	for name, retry := range retries {
		t.Run(name, func(t *testing.T) {
			// Accepted on its card: cordoned without it.
			w := failed(approve(window, pgCluster, k4allv1alpha1.ApprovalAccept, "cp-0"))
			retry(w)
			w.decide()
			w.expectKinds(Cordon)

			// Another option approved next to it: that option is applied.
			w = failed(approve(addReplica, pgCluster, k4allv1alpha1.ApprovalApply, ""))
			retry(w)
			w.decide()
			if len(w.actions) != 1 || w.actions[0].Kind != ApplyRemediation || w.actions[0].Record.Remediation != addReplica {
				t.Errorf("actions %+v, want %s applied", w.actions, addReplica)
			}
		})
	}

	// Nothing else answers it: both retries apply it again.
	for name, retry := range retries {
		w := failed()
		retry(w)
		w.decide()
		if len(w.actions) != 1 || w.actions[0].Kind != ApplyRemediation || w.actions[0].Record.Remediation != window {
			t.Errorf("%s: actions %+v, want %s applied again", name, w.actions, window)
		}
	}
	// The retry of another record: nothing.
	w := failed()
	w.in.RetryRecords = []string{"rm-0000000000"}
	w.decide()
	w.expectKinds()

	// No check at this reconcile: the options are the last report's (the
	// engine writes its findings; checked leaves them out).
	for _, other := range []bool{true, false} {
		w := failed()
		if other {
			w.in.Spec.Approvals = append(w.in.Spec.Approvals, approve(addReplica, pgCluster, k4allv1alpha1.ApprovalApply, ""))
		}
		w.in.Readiness = nil
		w.in.Previous.Readiness.Nodes = []k4allv1alpha1.NodeReadiness{{Name: "cp-0",
			Findings: []k4allv1alpha1.Finding{cnpgWith().Finding}}}
		w.in.RetryRecords = []string{w.windowRecord().ID}
		w.decide()
		if r := w.windowRecord(); other != (r != nil && remediation.FailedApply(*r)) {
			t.Errorf("another option approved %v, no check: record %+v", other, r)
		}
	}
}

// #100: the retry of one of two failed fixes of a node retries that one:
// the other still holds the node, and the fix retried waits for it; once
// the other is answered (an Accept), the fix retried is applied.
func TestRemediation_ARetryOfOneOfTwoFailedFixes(t *testing.T) {
	pg2 := ref("postgresql.cnpg.io", "Cluster", "db", "app-pg2")
	second := cnpgWith()
	second.Object = pg2
	second.Remediations = nil
	for _, o := range cnpgWith().Remediations {
		o.Target = pg2
		second.Remediations = append(second.Remediations, o)
	}
	w := newWorld(t, map[string][]readiness.Finding{"cp-0": {cnpgWith(), second}},
		approve(window, pgCluster, k4allv1alpha1.ApprovalApply, ""), approve(window, pg2, k4allv1alpha1.ApprovalApply, ""))
	w.decide()
	w.in.Now = now.Add(11 * time.Minute)
	w.decide()
	if len(w.status.Remediations) != 2 {
		t.Fatalf("records %+v", w.status.Remediations)
	}
	for _, r := range w.status.Remediations {
		if !remediation.FailedApply(r) {
			t.Fatalf("record %+v", r)
		}
	}
	w.in.Now = now.Add(13 * time.Minute)

	w.in.RetryRecords = []string{w.windowRecord().ID}
	w.decide()
	w.in.RetryRecords = nil
	w.expectKinds()
	if len(w.status.Remediations) != 1 || w.status.Remediations[0].Target != pg2 {
		t.Errorf("records %+v, want pg2's failed record only", w.status.Remediations)
	}
	if b := w.cp0().Blockers; len(b) != 1 || b[0].Kind != readiness.KindRemediationFailed || b[0].Object != pg2 {
		t.Errorf("blockers %+v, want pg2's failed fix", b)
	}

	w.in.Spec.Approvals = append(w.in.Spec.Approvals, approve(window, pg2, k4allv1alpha1.ApprovalAccept, "cp-0"))
	w.decide()
	if len(w.actions) != 1 || w.actions[0].Kind != ApplyRemediation || w.actions[0].Record.Target != pgCluster {
		t.Errorf("actions %+v, want the window on app-pg applied", w.actions)
	}
}

// The retry of a record whose restore failed tries it again; the retry of
// another record does not.
func TestRemediation_ARetryOfTheRecordTriesItsRestoreAgain(t *testing.T) {
	w := withApplied(t)
	w.in.Nodes[2].Annotations[k4allv1alpha1.NodeReleaseAnnotation] = firstHop
	w.in.Readiness = checked(nil)
	w.decide()
	w.expectKinds(RestoreRemediation)
	w.in.Now = now.Add(time.Hour)
	w.decide()
	r := w.windowRecord()
	if !remediation.FailedRestore(*r) {
		t.Fatalf("record %s %q", r.Phase, r.Message)
	}
	w.in.RetryRecords = []string{"rm-0000000000"}
	w.decide()
	w.expectKinds()
	w.in.RetryRecords = []string{r.ID}
	w.decide()
	w.expectKinds(RestoreRemediation)
	w.in.RetryRecords = nil
	w.restored = true
	w.decide()
	w.expectKinds(Cordon)
}

// The restore annotation puts records back now, whatever restoreWhen says:
// a node that will not come back.
func TestRemediation_RestoreAnnotationForcesIt(t *testing.T) {
	w := withApplied(t)
	cp0 := &w.in.Nodes[2]
	cp0.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] = k4allv1alpha1.NodeCordonedByOperator
	cp0.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation] = firstHop
	cp0.Annotations[k4allv1alpha1.NodeUpgradeAskedAnnotation] = Asked(firstHop, w.in.Spec.TargetRelease)
	cp0.Ready = false
	w.in.Readiness = nil
	w.decide()
	w.expectKinds()
	id := w.windowRecord().ID
	w.in.Restore = id
	w.decide()
	w.expectKinds(RestoreRemediation)

	w = withApplied(t)
	w.in.Restore = "rm-other"
	w.decide()
	if len(w.actions) != 1 || w.actions[0].Kind != Cordon {
		t.Errorf("another id: %v", w.kinds())
	}
}

// A change that does not take effect in time is put back and holds its
// node with a RemediationFailed finding; an Accept lets the node go
// without it, the retry annotation applies it again.
func TestRemediation_ApplyThatFailsHoldsTheNode(t *testing.T) {
	w := newWorld(t, map[string][]readiness.Finding{"cp-0": {cnpgWith()}},
		approve("cnpg-maintenance-window", pgCluster, k4allv1alpha1.ApprovalApply, ""))
	w.decide()
	w.in.Now = now.Add(11 * time.Minute)
	w.decide()
	w.expectKinds(RestoreRemediation)
	r := w.windowRecord()
	if !remediation.FailedApply(*r) || !strings.Contains(r.Message, "not ready after 10 minutes") {
		t.Fatalf("record %s %q", r.Phase, r.Message)
	}
	w.expectNode(k4allv1alpha1.NodeUpgradePending, k4allv1alpha1.NodeReasonDrainBlocked)
	if b := w.cp0().Blockers; len(b) != 1 || b[0].Kind != readiness.KindRemediationFailed || b[0].Object != pgCluster {
		t.Errorf("blockers %+v", b)
	}
	w.decide()
	w.expectKinds()

	// retry: applied again.
	w.in.Retry = true
	w.decide()
	w.expectKinds(ApplyRemediation)
	w.in.Retry = false

	// An Accept goes on without it.
	w = newWorld(t, map[string][]readiness.Finding{"cp-0": {cnpgWith()}},
		approve("cnpg-maintenance-window", pgCluster, k4allv1alpha1.ApprovalApply, ""))
	w.decide()
	w.in.Now = now.Add(11 * time.Minute)
	w.decide()
	w.in.Spec.Approvals = append(w.in.Spec.Approvals, approve("cnpg-maintenance-window", pgCluster, k4allv1alpha1.ApprovalAccept, "cp-0"))
	w.decide()
	w.expectKinds(Cordon)
}

// A forbidden or refused apply (the controller notes it): Failed, and the
// node held with the API's message.
func TestRemediation_NoteRemediationFailed(t *testing.T) {
	w := newWorld(t, map[string][]readiness.Finding{"cp-0": {cnpgWith()}},
		approve("cnpg-maintenance-window", pgCluster, k4allv1alpha1.ApprovalApply, "")).decide()
	id := w.actions[0].Record.ID
	NoteRemediationFailed(w.in, &w.status, id, `clusters.postgresql.cnpg.io "app-pg" is forbidden`)
	w.onTarget[id] = false // never written
	r := w.windowRecord()
	if !remediation.FailedApply(*r) || !strings.Contains(r.Message, "forbidden") {
		t.Errorf("record %s %q", r.Phase, r.Message)
	}
	n := w.cp0()
	if n.Reason != k4allv1alpha1.NodeReasonDrainBlocked || len(n.Blockers) == 0 || n.Blockers[0].Kind != readiness.KindRemediationFailed ||
		!strings.Contains(n.Blockers[0].Message, "forbidden") {
		t.Errorf("cp-0 %+v", n)
	}
	// The next Decide keeps the node held, without applying again.
	w.in.Previous = w.status
	w.decide()
	w.expectKinds()
	w.expectNode(k4allv1alpha1.NodeUpgradePending, k4allv1alpha1.NodeReasonDrainBlocked)
}

// k4all#97 with records: the operator's node drains, the operator evicts
// itself last, and the records stay for the next leader.
func TestRemediation_SelfEvictionLastWithRecordsApplied(t *testing.T) {
	in := selfDraining(t)
	in.Catalog = catalog(t)
	in.Records = []remediation.Observed{{OnTarget: true, RemediationRecordStatus: k4allv1alpha1.RemediationRecordStatus{
		ID: "rm-1", Remediation: "cnpg-maintenance-window", Target: pgCluster, Node: opNode, Hop: firstHop,
		Phase: k4allv1alpha1.RemediationApplied}}}
	status, actions := Decide(in)
	expectActions(t, actions, Action{Kind: EvictSelf, Node: opNode, Pods: []string{in.Self.String()}})
	if len(status.Remediations) != 1 || status.Remediations[0].Phase != k4allv1alpha1.RemediationApplied {
		t.Errorf("records %+v", status.Remediations)
	}
}

// An approval given while the node drains applies at once, on the
// cordoned node.
func TestRemediation_AnswerWhileDraining(t *testing.T) {
	in := draining(t, now.Add(-time.Minute), 1)
	in.Catalog = catalog(t)
	pdb := ref("policy", "PodDisruptionBudget", "default", "app")
	in.Previous.Nodes[0].Blockers = []k4allv1alpha1.Finding{{Severity: k4allv1alpha1.FindingBlocks, Kind: readiness.KindEvictionRefused,
		Object: pdb, Remediations: []k4allv1alpha1.RemediationOption{opt("pdb-relax-for-node", pdb, k4allv1alpha1.RemediationModeAsk)}}}
	in.Spec.TargetRelease = lastRelease
	in.Spec.Approvals = []k4allv1alpha1.RemediationApproval{approve("pdb-relax-for-node", pdb, k4allv1alpha1.ApprovalApply, "")}
	_, actions := Decide(in)
	if len(actions) != 2 || actions[0].Kind != ApplyRemediation || actions[1].Kind != Evict {
		t.Fatalf("actions %+v", actions)
	}
	if r := actions[0].Record; r.Node != opNode || r.Target != pdb || r.Hop != firstHop {
		t.Errorf("record %+v", r)
	}
}

// Accept of acknowledge on a pod that declares no controller: the drain
// deletes it with the eviction.
func TestRemediation_AcceptedBarePodIsEvicted(t *testing.T) {
	drainStart := now.Add(-time.Minute)
	in := draining(t, drainStart, 1)
	in.Catalog = catalog(t)
	in.Spec.TargetRelease = lastRelease
	in.Pods["cp-0"] = append(in.Pods["cp-0"], Pod{Namespace: "default", Name: "debug-x", Created: drainStart.Add(-time.Hour), NoController: true})
	in.Spec.Approvals = []k4allv1alpha1.RemediationApproval{approve(readiness.AcknowledgeID, ref("", "Pod", "default", "debug-x"),
		k4allv1alpha1.ApprovalAccept, "cp-0")}
	_, actions := Decide(in)
	expectActions(t, actions, Action{Kind: Evict, Node: "cp-0", Pods: []string{"default/app-0", "default/debug-x"}})

	// Before the cordon the Accept lets the node go.
	bare := barePod
	bare.Remediations = []k4allv1alpha1.RemediationOption{opt(readiness.AcknowledgeID, bare.Object, k4allv1alpha1.RemediationModeAsk)}
	w := newWorld(t, map[string][]readiness.Finding{"cp-0": {bare}}, approve(readiness.AcknowledgeID, bare.Object, k4allv1alpha1.ApprovalAccept, "cp-0"))
	w.decide()
	w.expectKinds(Cordon)
}

// On a finding that blocks, acknowledge needs the word Accept: a decision
// left out reads as Apply, and must not let a drain delete a pod that nothing
// makes again (k4all-operator#232). And the Accept is for the pod that was
// there: one made after the approvals were last changed, under the same name,
// needs its own.
func TestRemediation_OnlyAnAcceptOfThatPodLetsTheDrainDeleteIt(t *testing.T) {
	const (
		older   = "; the Accept of acknowledge is older than this pod: remove that approval, then write it again for this one"
		another = "; the Accept of acknowledge is for another pod, which had this name before: approve it again for this one"
	)
	made := now.Add(-time.Hour)
	for name, tc := range map[string]struct {
		decision k4allv1alpha1.ApprovalDecision
		approved time.Time
		uid      types.UID
		held     string // "" when the pod goes
	}{
		"left out":                     {"", made.Add(time.Minute), "", "; the approval of acknowledge needs decision: Accept"},
		"Apply":                        {k4allv1alpha1.ApprovalApply, made.Add(time.Minute), "", "; the approval of acknowledge needs decision: Accept"},
		"its uid without Accept":       {"", made.Add(time.Minute), "u-1", "; the approval of acknowledge needs decision: Accept"},
		"Accept":                       {k4allv1alpha1.ApprovalAccept, made.Add(time.Minute), "", ""},
		"in the second it was made":    {k4allv1alpha1.ApprovalAccept, made, "", ""},
		"nobody knows when":            {k4allv1alpha1.ApprovalAccept, time.Time{}, "", ""},
		"for the last pod of its name": {k4allv1alpha1.ApprovalAccept, made.Add(-time.Minute), "", older},
		"with its uid":                 {k4allv1alpha1.ApprovalAccept, made.Add(time.Minute), "u-1", ""},
		"with another uid":             {k4allv1alpha1.ApprovalAccept, made.Add(time.Minute), "u-0", another},
	} {
		t.Run(name, func(t *testing.T) {
			bare := barePod
			bare.Created, bare.UID = made, "u-1"
			bare.Remediations = []k4allv1alpha1.RemediationOption{opt(readiness.AcknowledgeID, bare.Object, k4allv1alpha1.RemediationModeAsk)}
			answer := approve(readiness.AcknowledgeID, bare.Object, tc.decision, "")
			answer.UID = tc.uid

			w := newWorld(t, map[string][]readiness.Finding{"cp-0": {bare}}, answer)
			w.in.ApprovedAt = tc.approved
			w.decide()
			if tc.held == "" {
				w.expectKinds(Cordon)
			} else {
				w.expectKinds()
				w.expectNode(k4allv1alpha1.NodeUpgradePending, k4allv1alpha1.NodeReasonDrainBlocked)
				if got := w.status.Nodes[0].Blockers[0].Message; !strings.HasSuffix(got, tc.held) {
					t.Errorf("the blocker says %q, want %q at its end", got, tc.held)
				}
			}

			in := draining(t, now.Add(-time.Minute), 1)
			in.Catalog, in.ApprovedAt = catalog(t), tc.approved
			in.Spec.TargetRelease = lastRelease
			in.Pods["cp-0"] = []Pod{{Namespace: "default", Name: "debug-x", UID: "u-1", Created: made, NoController: true}}
			in.Spec.Approvals = []k4allv1alpha1.RemediationApproval{answer}
			_, actions := Decide(in)
			evicted := false
			for _, a := range actions {
				evicted = evicted || a.Kind == Evict && len(a.Pods) > 0
			}
			if evicted != (tc.held == "") {
				t.Errorf("the drain evicts default/debug-x: %v, want %v", evicted, tc.held == "")
			}
		})
	}
}

// The Accept of a VMI that nothing makes again is for that VMI, as the one of a
// pod is, and a long message leaves room for why it does not count.
func TestRemediation_AnAcceptOfAVMIIsForThatOne(t *testing.T) {
	lost := found(k4allv1alpha1.FindingBlocks, readiness.KindVMShutdown, ref("kubevirt.io", "VirtualMachineInstance", "default", "ci"),
		strings.Repeat("it is lost ", 23), "default/virt-launcher-ci-abcde")
	lost.Created, lost.UID = now.Add(-time.Hour), "u-1"
	lost.Remediations = []k4allv1alpha1.RemediationOption{opt(readiness.AcknowledgeID, lost.Object, k4allv1alpha1.RemediationModeAsk)}
	for name, tc := range map[string]struct {
		uid      types.UID
		approved time.Time
		held     string
	}{
		"with its uid":  {"u-1", now, ""},
		"without":       {"", now, ""},
		"another uid":   {"u-0", now, "the Accept of acknowledge is for another VirtualMachineInstance, which had this name before: approve it again for this one"},
		"older, no uid": {"", now.Add(-2 * time.Hour), "the Accept of acknowledge is older than this pod and its VirtualMachineInstance: remove that approval, then write it again for this one"},
	} {
		t.Run(name, func(t *testing.T) {
			answer := approve(readiness.AcknowledgeID, lost.Object, k4allv1alpha1.ApprovalAccept, "")
			answer.UID = tc.uid
			w := newWorld(t, map[string][]readiness.Finding{"cp-0": {lost}}, answer)
			w.in.ApprovedAt = tc.approved
			w.decide()
			if tc.held == "" {
				w.expectKinds(Cordon)
				return
			}
			w.expectKinds()
			if got := w.status.Nodes[0].Blockers[0].Message; !strings.HasSuffix(got, tc.held) {
				t.Errorf("the blocker says %q, want %q at its end", got, tc.held)
			}
		})
	}
}

// On a finding that only disrupts any decision is the answer, as before a
// cluster patch.
func TestRemediation_AcknowledgeOfADisruptionTakesAnyDecision(t *testing.T) {
	pinned := found(k4allv1alpha1.FindingDisrupts, readiness.KindPinnedToNode, ref("apps", "Deployment", "shop", "api"), "pinned to cp-0")
	pinned.Remediations = []k4allv1alpha1.RemediationOption{opt(readiness.AcknowledgeID, pinned.Object, k4allv1alpha1.RemediationModeAsk)}
	for _, d := range []k4allv1alpha1.ApprovalDecision{"", k4allv1alpha1.ApprovalApply, k4allv1alpha1.ApprovalAccept} {
		w := newWorld(t, map[string][]readiness.Finding{"cp-0": {pinned}}, approve(readiness.AcknowledgeID, pinned.Object, d, ""))
		w.in.Spec.Drain.ConfirmDisruptions = true
		w.decide().expectKinds(Cordon)
	}
}

// Ceph's health gate is never forced: an Accept of it for one node lets
// that node go on a HEALTH_WARN outside the allowlist; without node it
// counts for none.
func TestRemediation_CephAcceptForOneNode(t *testing.T) {
	ceph := cephNotHealthy
	ceph.Remediations = []k4allv1alpha1.RemediationOption{opt(readiness.CephWaitHealthID, ceph.Object, k4allv1alpha1.RemediationModeAsk)}
	w := newWorld(t, nil, approve(readiness.CephWaitHealthID, ceph.Object, k4allv1alpha1.ApprovalAccept, ""))
	w.in.Readiness = checked(nil, ceph)
	w.decide()
	w.expectKinds()
	w.expectNode(k4allv1alpha1.NodeUpgradePending, k4allv1alpha1.NodeReasonDrainBlocked)

	w.in.Spec.Approvals = []k4allv1alpha1.RemediationApproval{approve(readiness.CephWaitHealthID, ceph.Object, k4allv1alpha1.ApprovalAccept, "cp-0")}
	w.decide()
	w.expectKinds(Cordon)

	// An Apply of it waits as before: it changes nothing.
	w.in.Spec.Approvals = []k4allv1alpha1.RemediationApproval{approve(readiness.CephWaitHealthID, ceph.Object, k4allv1alpha1.ApprovalApply, "cp-0")}
	w.decide()
	w.expectKinds()
}

// So does the Accept of an etcd member that is away: it is for one reboot (#260).
func TestRemediation_EtcdAcceptForOneNode(t *testing.T) {
	etcd := found(k4allv1alpha1.FindingBlocks, readiness.KindEtcdMemberAway,
		k4allv1alpha1.ObjectRef{Kind: "Pod", Namespace: "kube-system", Name: "etcd-cp-1"}, "etcd is not Ready on cp-1")
	etcd.Remediations = []k4allv1alpha1.RemediationOption{opt(readiness.AcknowledgeID, etcd.Object, k4allv1alpha1.RemediationModeAsk)}
	for node, goesOn := range map[string]bool{"": false, "cp-2": false, "cp-0": true} {
		w := newWorld(t, map[string][]readiness.Finding{"cp-0": {etcd}}, approve(readiness.AcknowledgeID, etcd.Object, k4allv1alpha1.ApprovalAccept, node))
		w.decide()
		if on := len(w.actions) == 1 && w.actions[0].Kind == Cordon; on != goesOn {
			t.Errorf("accepted for node %q: %v, want it to go on: %v", node, w.kinds(), goesOn)
		}
	}
}

// A single node is only cordoned: the VMs approved for vm-stop-start stop
// before upgrade-target, and start once the node is done.
func TestRemediation_SingleNodeStopsTheVMsAroundTheHop(t *testing.T) {
	vmRef := ref("kubevirt.io", "VirtualMachine", "vms", "web-01")
	f := readiness.Finding{Finding: k4allv1alpha1.Finding{Severity: k4allv1alpha1.FindingDisrupts, Kind: readiness.KindVMShutdown,
		Object: vmRef, Remediations: []k4allv1alpha1.RemediationOption{opt("vm-stop-start", vmRef, k4allv1alpha1.RemediationModeAsk)}}, Node: "solo"}
	in := Input{Spec: target(lastRelease), Nodes: []Node{node("solo", "bootstrap", "v2.5.0")}, Graph: graph(t), Now: now, Catalog: catalog(t)}
	in.Spec.Approvals = []k4allv1alpha1.RemediationApproval{approve("vm-stop-start", vmRef, k4allv1alpha1.ApprovalApply, "")}
	in.Readiness = &readiness.Result{Nodes: []readiness.NodeResult{{Name: "solo", Single: true, Findings: []readiness.Finding{f}}}}
	w := &world{t: t, in: in, onTarget: map[string]bool{}, restoredAt: map[string]time.Time{}}
	w.decide()
	w.expectKinds(ApplyRemediation)
	w.ready = true
	w.decide()
	w.expectKinds(Cordon, SetTarget)

	// After COMMIT: done, the VM started again.
	solo := &w.in.Nodes[0]
	solo.Annotations[k4allv1alpha1.NodeReleaseAnnotation] = firstHop
	w.decide()
	w.expectKinds(RestoreRemediation)

	// Without an approval nothing waits on a single node.
	in.Spec.Approvals = nil
	if _, actions := Decide(in); len(actions) != 2 || actions[0].Kind != Cordon {
		t.Errorf("actions %+v", actions)
	}
}

// A record no longer on its target: put back already when it was due (the
// restore ran, the status was lost), else someone removed it.
func TestRemediation_ARecordGoneFromItsTarget(t *testing.T) {
	w := withApplied(t)
	w.in.Nodes[2].Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] = k4allv1alpha1.NodeCordonedByOperator
	for id := range w.onTarget {
		w.onTarget[id] = false
	}
	w.decide()
	if r := w.windowRecord(); r.Phase != k4allv1alpha1.RemediationSuperseded || !strings.Contains(r.Message, "someone removed it") {
		t.Errorf("record %s %q", r.Phase, r.Message)
	}
}

// The node-settings rollout's records still on their targets: no node
// starts, the two never run together (gpillon/k4all-operator#61).
func TestRemediation_WaitsForTheRolloutsRecords(t *testing.T) {
	w := newWorld(t, map[string][]readiness.Finding{})
	w.in.RolloutBusy = "pdb-scale-up on Deployment shop/api for w-0"
	w.decide()
	w.expectKinds()
	for _, msg := range []string{w.status.Message, w.cp0().Message} {
		if !strings.Contains(msg, "waiting for the node-settings rollout to put back what it changed (pdb-scale-up on Deployment shop/api for w-0)") ||
			!strings.Contains(msg, "if its restore failed (NodeSettingsRollout RestoreFailed), fix the cause and it tries again") {
			t.Errorf("message %q: the record that holds the node, and what to do", msg)
		}
	}
	w.in.RolloutBusy = ""
	w.decide()
	w.expectKinds(Cordon)
}

// The last record put back as the upgrade ends keeps its final phase in the
// status that ends it, so that its RemediationRestored Event is recorded;
// the next Decide drops it.
func TestRemediation_TheLastRestoreShowsBeforeTheRecordGoes(t *testing.T) {
	at := metav1.NewTime(now.Add(-time.Hour))
	rec := k4allv1alpha1.RemediationRecordStatus{ID: remediation.ID(window, pgCluster, opNode, lastRelease), Remediation: window,
		Target: pgCluster, Node: opNode, Hop: lastRelease, By: k4allv1alpha1.RemediationByApproval,
		Phase: k4allv1alpha1.RemediationRestoring, AppliedAt: &at}
	in := Input{Spec: target(lastRelease), Nodes: threeNodes(lastRelease), Graph: graph(t), Now: now, Catalog: catalog(t),
		Records: []remediation.Observed{{RemediationRecordStatus: rec, Restored: true, RestoreStarted: now.Add(-time.Minute)}}}
	status, _ := Decide(in)
	if status.Phase != k4allv1alpha1.ClusterUpgradeSucceeded {
		t.Fatalf("phase %s (%s)", status.Phase, status.Message)
	}
	if len(status.Remediations) != 1 || status.Remediations[0].Phase != k4allv1alpha1.RemediationRestored {
		t.Fatalf("records %+v: the last one put back shows Restored once", status.Remediations)
	}

	in.Previous = status
	in.Records = []remediation.Observed{{RemediationRecordStatus: status.Remediations[0]}}
	if status, _ = Decide(in); len(status.Remediations) != 0 {
		t.Errorf("records %+v: a record done goes once the upgrade has ended", status.Remediations)
	}
}

// gpillon/k4all-operator#96: a budget that never lets its one pod go, and
// its two fixes, one replica more first.
var (
	shopWeb    = ref("apps", "Deployment", "shop", "web")
	shopWebPDB = ref("policy", "PodDisruptionBudget", "shop", "web")
)

const (
	scaleUp = "pdb-scale-up"
	relax   = "pdb-relax-for-node"
)

func webBudget() readiness.Finding {
	f := found(k4allv1alpha1.FindingBlocks, readiness.KindPDBNeverAllows, shopWebPDB,
		"allows no disruption of pod shop/web-0 (1 of 1 pods healthy, 1 needed): its drain would wait for ever", "shop/web-0")
	f.Remediations = []k4allv1alpha1.RemediationOption{opt(scaleUp, shopWeb, k4allv1alpha1.RemediationModeAsk),
		opt(relax, shopWebPDB, k4allv1alpha1.RemediationModeAsk)}
	return f
}

// scaledNeverReady is the world once the approved scale-up has been
// applied for cp-0 and its readyWhen not met for 11 minutes: the check made
// meanwhile finds nothing about the budget (its second pod never gets
// ready: short of a healthy pod, the budget is no finding).
func scaledNeverReady(t *testing.T, approvals ...k4allv1alpha1.RemediationApproval) *world {
	t.Helper()
	w := newWorld(t, map[string][]readiness.Finding{"cp-0": {webBudget()}},
		append([]k4allv1alpha1.RemediationApproval{approve(scaleUp, shopWeb, k4allv1alpha1.ApprovalApply, "")}, approvals...)...)
	w.decide()
	w.expectKinds(ApplyRemediation)
	w.in.Readiness = checked(nil)
	w.in.Now = now.Add(5 * time.Minute)
	w.decide()
	w.expectKinds()
	w.expectNode(k4allv1alpha1.NodeUpgradePending, k4allv1alpha1.NodeReasonRemediating)
	w.in.Now = now.Add(11 * time.Minute)
	return w
}

func (w *world) scaleUpRecord() k4allv1alpha1.RemediationRecordStatus {
	for _, r := range w.status.Remediations {
		if r.Remediation == scaleUp {
			return r
		}
	}
	w.t.Fatalf("no %s record in %+v", scaleUp, w.status.Remediations)
	return k4allv1alpha1.RemediationRecordStatus{}
}

// expectFailedHold: cp-0 held before its cordon by the RemediationFailed
// finding of the scale-up, as a refused write holds it.
func (w *world) expectFailedHold() {
	w.t.Helper()
	w.expectNode(k4allv1alpha1.NodeUpgradePending, k4allv1alpha1.NodeReasonDrainBlocked)
	b := w.cp0().Blockers
	if len(b) == 0 || b[0].Kind != readiness.KindRemediationFailed || b[0].Object != shopWeb ||
		len(b[0].Remediations) != 1 || b[0].Remediations[0].Remediation != scaleUp ||
		!strings.HasPrefix(b[0].Message, scaleUp+" failed: not ready after 10 minutes") {
		w.t.Errorf("blockers %+v", b)
	}
	if !strings.Contains(w.status.Message, "cp-0 is held: RemediationFailed shop/web: "+scaleUp+" failed: not ready after 10 minutes") {
		w.t.Errorf("message %q", w.status.Message)
	}
	if c := meta.FindStatusCondition(w.status.Conditions, k4allv1alpha1.ConditionBlocked); c == nil ||
		c.Status != metav1.ConditionTrue || c.Reason != string(k4allv1alpha1.NodeReasonDrainBlocked) {
		w.t.Errorf("Blocked %+v", c)
	}
}

// A fix that fails its readyWhen is put back and holds the node before its
// cordon, in the same Decide, with RemediationFailed: it is never cordoned
// with it. Put back, the budget's finding is there again, and the failed
// fix is not chosen again.
func TestRemediation_ReadyWhenFailureHoldsBeforeTheCordon(t *testing.T) {
	w := scaledNeverReady(t).decide()
	w.expectKinds(RestoreRemediation)
	if r := w.scaleUpRecord(); !remediation.FailedApply(r) || !strings.Contains(r.Message, "not ready after 10 minutes") {
		t.Fatalf("record %s %q", r.Phase, r.Message)
	}
	w.expectFailedHold()

	w.in.Readiness = checked(map[string][]readiness.Finding{"cp-0": {webBudget()}})
	w.in.Now = now.Add(12 * time.Minute)
	w.decide()
	w.expectKinds()
	w.expectFailedHold()
	w.in.Now = now.Add(time.Hour)
	w.decide()
	w.expectKinds()
	w.expectFailedHold()
}

// The ways out: the retry annotation applies the fix again, an Accept
// drains the node without it, an Apply approval of the other option applies
// that one, with the failed approval still standing.
func TestRemediation_AReadyWhenFailureWaysOut(t *testing.T) {
	back := func(w *world) *world {
		w.decide()
		w.in.Readiness = checked(map[string][]readiness.Finding{"cp-0": {webBudget()}})
		w.in.Now = now.Add(12 * time.Minute)
		return w
	}

	w := back(scaledNeverReady(t))
	w.in.Retry = true
	w.decide()
	w.expectKinds(ApplyRemediation)
	if a := w.actions[0].Record; a.Remediation != scaleUp || a.Phase != k4allv1alpha1.RemediationApplying {
		t.Errorf("retry applied %+v", a)
	}
	w.expectNode(k4allv1alpha1.NodeUpgradePending, k4allv1alpha1.NodeReasonRemediating)

	w = back(scaledNeverReady(t))
	w.in.Spec.Approvals = append(w.in.Spec.Approvals, approve(scaleUp, shopWeb, k4allv1alpha1.ApprovalAccept, "cp-0"))
	w.decide()
	w.expectKinds(Cordon)

	w = back(scaledNeverReady(t))
	w.in.Spec.Approvals = append(w.in.Spec.Approvals, approve(relax, shopWebPDB, k4allv1alpha1.ApprovalApply, ""))
	w.decide()
	w.expectKinds(ApplyRemediation)
	if a := w.actions[0].Record; a.Remediation != relax || a.Target != shopWebPDB {
		t.Errorf("applied %+v, want the relax", a)
	}
	w.expectNode(k4allv1alpha1.NodeUpgradePending, k4allv1alpha1.NodeReasonRemediating)
	if r := w.scaleUpRecord(); !remediation.FailedApply(r) {
		t.Errorf("scale-up %+v: still Failed", r)
	}
	// The relax in effect, the budget's finding gone: cordoned, the failed
	// approval still standing.
	w.ready = true
	w.in.Readiness = checked(nil)
	w.decide()
	w.expectKinds(Cordon)
}

// An Accept given before the fix fails lets the node go as soon as it
// fails; an approval withdrawn lets the findings answer alone.
func TestRemediation_AReadyWhenFailureAcceptedOrWithdrawn(t *testing.T) {
	w := scaledNeverReady(t, approve(scaleUp, shopWeb, k4allv1alpha1.ApprovalAccept, "cp-0")).decide()
	w.expectKinds(RestoreRemediation, Cordon)

	w = scaledNeverReady(t)
	w.in.Spec.Approvals = nil
	w.decide()
	w.expectKinds(RestoreRemediation, Cordon)
}

// A fix approved while the node drains that fails its readyWhen: put back,
// listed first among the node's blockers (DrainBlocked) while the drain
// goes on, up to its timeout; the refusals listed after it. An approval of
// the other option is applied at once.
func TestRemediation_AFixThatFailsWhileDraining(t *testing.T) {
	in := draining(t, now.Add(-15*time.Minute), 1)
	in.Catalog = catalog(t)
	in.Spec.TargetRelease = lastRelease
	in.Spec.Approvals = []k4allv1alpha1.RemediationApproval{approve(scaleUp, shopWeb, k4allv1alpha1.ApprovalApply, "")}
	refused := k4allv1alpha1.Finding{Severity: k4allv1alpha1.FindingBlocks, Kind: readiness.KindEvictionRefused, Object: shopWebPDB,
		Message: "Cannot evict pod as it would violate the pod's disruption budget.", Remediations: webBudget().Remediations}
	in.Previous.Nodes[0].Blockers = []k4allv1alpha1.Finding{refused}
	applied := metav1.NewTime(now.Add(-11 * time.Minute))
	in.Records = []remediation.Observed{{OnTarget: true, RemediationRecordStatus: k4allv1alpha1.RemediationRecordStatus{
		ID: remediation.ID(scaleUp, shopWeb, "cp-0", firstHop), Remediation: scaleUp, Target: shopWeb, Node: "cp-0", Hop: firstHop,
		By: k4allv1alpha1.RemediationByApproval, Phase: k4allv1alpha1.RemediationApplying, AppliedAt: &applied}}}

	status, actions := Decide(in)
	if len(actions) != 2 || actions[0].Kind != RestoreRemediation || actions[1].Kind != Evict {
		t.Fatalf("actions %+v", actions)
	}
	n := status.Nodes[0]
	if n.Phase != k4allv1alpha1.NodeUpgradeDraining || n.Reason != k4allv1alpha1.NodeReasonDrainBlocked || len(n.Blockers) != 1 ||
		n.Blockers[0].Kind != readiness.KindRemediationFailed || !strings.Contains(n.Message, scaleUp+" failed: not ready") {
		t.Fatalf("cp-0 %s/%s %q %+v", n.Phase, n.Reason, n.Message, n.Blockers)
	}
	NoteRefusedEvictions(in, &status, "cp-0", []string{"PDB shop/web allows no disruption"}, []k4allv1alpha1.Finding{refused})
	if b := status.Nodes[0].Blockers; len(b) != 2 || b[0].Kind != readiness.KindRemediationFailed || b[1].Kind != readiness.KindEvictionRefused {
		t.Fatalf("blockers %+v, want the failed fix first", b)
	}

	// The next Decide, the fix put back: still listed, nothing applied.
	in.Previous = status
	in.Records = []remediation.Observed{{RemediationRecordStatus: status.Remediations[0]}}
	status, actions = Decide(in)
	if len(actions) != 1 || actions[0].Kind != Evict || len(status.Nodes[0].Blockers) != 1 {
		t.Fatalf("actions %+v, blockers %+v", actions, status.Nodes[0].Blockers)
	}

	// The other option approved: applied at once.
	in.Spec.Approvals = append(in.Spec.Approvals, approve(relax, shopWebPDB, k4allv1alpha1.ApprovalApply, ""))
	status, actions = Decide(in)
	if len(actions) != 2 || actions[0].Kind != ApplyRemediation || actions[0].Record.Remediation != relax || actions[1].Kind != Evict {
		t.Fatalf("actions %+v", actions)
	}
	if n := status.Nodes[0]; len(n.Blockers) != 0 {
		t.Errorf("blockers %+v", n.Blockers)
	}
}

// An Accept goes on without the fix, also when a fix of the finding is in
// mode auto: nothing is changed, and the node is cordoned.
func TestRemediation_AcceptWinsOverAuto(t *testing.T) {
	const ask, auto = k4allv1alpha1.RemediationModeAsk, k4allv1alpha1.RemediationModeAuto
	webVM := ref("kubevirt.io", "VirtualMachine", "vms", "web-01")
	db, vm := cnpgWith(ask, auto, ask), vmShutdown
	vm.Remediations = []k4allv1alpha1.RemediationOption{opt("vm-migrate-first", webVM, ask), opt("vm-stop-start", webVM, auto)}
	accept := func(id string, target k4allv1alpha1.ObjectRef, node string) k4allv1alpha1.RemediationApproval {
		return approve(id, target, k4allv1alpha1.ApprovalAccept, node)
	}
	otherRelease := accept(window, pgCluster, "cp-0")
	otherRelease.Release = "v2.6.0"
	noRoom := vmShutdown // vm-migrate-first is not offered now
	noRoom.Remediations = []k4allv1alpha1.RemediationOption{opt("vm-stop-start", webVM, auto)}
	otherVM := ref("kubevirt.io", "VirtualMachine", "vms", "web-02")
	otherDB := pgCluster
	otherDB.Name = "other-pg"
	for name, tc := range map[string]struct {
		finding readiness.Finding
		answer  k4allv1alpha1.RemediationApproval
		applied string // the fix that is applied all the same; "" none
	}{
		"a database, the fix in auto accepted":           {db, accept(window, pgCluster, "cp-0"), ""},
		"a database, another fix of the finding":         {db, accept("cnpg-disable-pdb", pgCluster, "cp-0"), ""},
		"a database, accepted for every node":            {db, accept(window, pgCluster, ""), ""},
		"a VM, the fix in auto accepted":                 {vm, accept("vm-stop-start", webVM, "cp-0"), ""},
		"a VM, another fix of the finding":               {vm, accept("vm-migrate-first", webVM, "cp-0"), ""},
		"a VM, a fix that is not offered any more":       {noRoom, accept("vm-migrate-first", webVM, "cp-0"), ""},
		"not offered any more, for another VM":           {noRoom, accept("vm-migrate-first", otherVM, "cp-0"), "vm-stop-start"},
		"a fix that is for another finding":              {noRoom, accept("cnpg-disable-pdb", webVM, "cp-0"), "vm-stop-start"},
		"an Accept for another node answers nothing":     {db, accept(window, pgCluster, "w-0"), window},
		"an Accept for another release answers nothing":  {db, otherRelease, window},
		"an Accept about another object answers nothing": {db, accept(window, otherDB, "cp-0"), window},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, map[string][]readiness.Finding{"cp-0": {tc.finding}}, tc.answer).decide()
			if tc.applied != "" {
				w.expectKinds(ApplyRemediation)
				if len(w.actions) == 1 && w.actions[0].Record.Remediation != tc.applied {
					t.Errorf("applied %s, want %s", w.actions[0].Record.Remediation, tc.applied)
				}
				return
			}
			w.expectKinds(Cordon)
			for _, r := range w.status.Remediations {
				t.Errorf("k4all applied %s (by %s) on a finding that was accepted", r.Remediation, r.By)
			}
		})
	}
}

// While the node drains, too.
func TestRemediation_AcceptWinsOverAutoWhileDraining(t *testing.T) {
	in := draining(t, now.Add(-time.Minute), 1)
	in.Catalog = catalog(t)
	in.Spec.TargetRelease = lastRelease
	in.Spec.Approvals = []k4allv1alpha1.RemediationApproval{approve(window, pgCluster, k4allv1alpha1.ApprovalAccept, "cp-0")}
	in.Previous.Nodes[0].Blockers = []k4allv1alpha1.Finding{{Severity: k4allv1alpha1.FindingBlocks, Kind: readiness.KindEvictionRefused,
		Object:       pgCluster,
		Remediations: cnpgWith(k4allv1alpha1.RemediationModeAsk, k4allv1alpha1.RemediationModeAuto).Remediations}}
	_, actions := Decide(in)
	for _, a := range actions {
		if a.Kind == ApplyRemediation {
			t.Errorf("k4all applied %s on a finding that was accepted", a.Record.Remediation)
		}
	}
}

// The fix in mode auto failed, and k4all has just put it back: an Accept of
// another fix of the finding lets the node go at once.
func TestRemediation_AcceptOfAnotherFixAfterAutoFailed(t *testing.T) {
	w := newWorld(t, map[string][]readiness.Finding{"cp-0": {cnpgWith(k4allv1alpha1.RemediationModeAsk, k4allv1alpha1.RemediationModeAuto)}}).decide()
	w.expectKinds(ApplyRemediation)
	putBack := now.Add(11 * time.Minute)
	w.in.Now = putBack
	w.decide()
	w.expectKinds(RestoreRemediation)
	r := w.windowRecord()
	if r == nil || !remediation.FailedApply(*r) {
		t.Fatalf("record %+v, want a failed apply", r)
	}
	in := w.in
	in.Now = putBack.Add(10 * time.Second)
	in.Spec.Approvals = []k4allv1alpha1.RemediationApproval{approve("cnpg-disable-pdb", pgCluster, k4allv1alpha1.ApprovalAccept, "cp-0")}
	in.Records = []remediation.Observed{{RemediationRecordStatus: *r, RestoreStarted: putBack}}
	status, actions := Decide(in)
	if len(actions) != 1 || actions[0].Kind != Cordon {
		t.Errorf("actions %+v (%q), want the cordon", actions, status.Message)
	}
}
