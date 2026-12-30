package nodesettings

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/drain"
	"github.com/gpillon/k4all-operator/internal/readiness"
	"github.com/gpillon/k4all-operator/internal/remediation"
)

// The rollout's readiness and remediations (gpillon/k4all-operator#61): the
// live check holds a node that drains, an answer applies a remediation
// before its step, and k4all puts it back after.

var (
	shopAPI    = k4allv1alpha1.ObjectRef{Group: "apps", Kind: "Deployment", Namespace: "shop", Name: "api"}
	shopBudget = k4allv1alpha1.ObjectRef{Group: "policy", Kind: "PodDisruptionBudget", Namespace: "shop", Name: "api"}
	pgCluster  = k4allv1alpha1.ObjectRef{Group: "postgresql.cnpg.io", Kind: "Cluster", Namespace: "db", Name: "app-pg"}
)

// checked is a readiness check of the nodes of cluster(), with findings.
func checked(findings map[string][]readiness.Finding) *readiness.Result {
	r := &readiness.Result{Report: k4allv1alpha1.ReadinessReport{CheckedAt: metav1.NewTime(now), DryRun: true}}
	for _, name := range []string{"cp-0", "w-1", w0} {
		fs := findings[name]
		for i := range fs {
			fs[i].Node = name
		}
		r.Nodes = append(r.Nodes, readiness.NodeResult{Name: name, Findings: fs})
	}
	return r
}

func neverAllows(namespace, pdb string, pods ...string) readiness.Finding {
	return readiness.Finding{Finding: k4allv1alpha1.Finding{Severity: k4allv1alpha1.FindingBlocks, Kind: readiness.KindPDBNeverAllows,
		Object:  k4allv1alpha1.ObjectRef{Group: "policy", Kind: "PodDisruptionBudget", Namespace: namespace, Name: pdb},
		Message: "allows no disruption of pod " + strings.Join(pods, ", ") + ": its drain would wait for ever"}, Pods: pods}
}

// barePod is the finding of default/debug-x, which declares no controller.
func barePod() readiness.Finding {
	ref := k4allv1alpha1.ObjectRef{Kind: "Pod", Namespace: "default", Name: "debug-x"}
	return readiness.Finding{Finding: k4allv1alpha1.Finding{Severity: k4allv1alpha1.FindingBlocks, Kind: readiness.KindBarePod,
		Object: ref, Message: "declares no controller: a drain would delete it for good",
		Remediations: []k4allv1alpha1.RemediationOption{opt(readiness.AcknowledgeID, ref, k4allv1alpha1.RemediationModeAsk)}},
		Pods: []string{"default/debug-x"}}
}

func opt(id string, target k4allv1alpha1.ObjectRef, mode k4allv1alpha1.RemediationMode) k4allv1alpha1.RemediationOption {
	return k4allv1alpha1.RemediationOption{Remediation: id, Target: target, Mode: mode}
}

// apiBudget is shop/api's budget, which never allows a disruption of its
// one pod on w-0, with the two options the engine offers for it.
func apiBudget(scaleUp k4allv1alpha1.RemediationMode) readiness.Finding {
	f := neverAllows("shop", "api", "shop/api-5d9c8-0")
	f.Remediations = []k4allv1alpha1.RemediationOption{
		opt("pdb-scale-up", shopAPI, scaleUp), opt("pdb-relax-for-node", shopBudget, k4allv1alpha1.RemediationModeAsk)}
	return f
}

// v061Budget is v0.6.1's message for apiBudget (drain.BlockedMessage).
const v061Budget = "w-0 cannot be drained: PDB shop/api allows no disruption of pod shop/api-5d9c8-0 " +
	"(a single-instance CloudNativePG cluster? see docs/upgrades.md, Drains that never end); the node is not cordoned"

func catalog(t *testing.T) *readiness.RuleSet {
	t.Helper()
	rs, err := readiness.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

// scaleUp approves pdb-scale-up of shop/api for the settings hash.
func scaleUp(hash string) k4allv1alpha1.NodeRolloutApproval {
	return k4allv1alpha1.NodeRolloutApproval{Remediation: "pdb-scale-up", Target: shopAPI, Decision: k4allv1alpha1.ApprovalApply,
		SettingsHash: hash}
}

// world drives Decide as the controller does: it runs the node actions on
// the nodes, keeps the records on their targets as the actions write them,
// and says what their conditions say (ready, restored).
type world struct {
	t        *testing.T
	in       Input
	onTarget map[string]bool
	ready    bool
	restored bool
	r        Result
}

func newWorld(t *testing.T, spec *k4allv1alpha1.NodesConfig, findings map[string][]readiness.Finding) *world {
	in := input(spec, cluster()...)
	in.Record, in.Catalog = rolled(spec), catalog(t)
	in.Readiness = checked(findings)
	return &world{t: t, in: in, onTarget: map[string]bool{}}
}

func (w *world) approve(approvals ...k4allv1alpha1.NodeRolloutApproval) *world {
	w.in.Spec.Rollout = &k4allv1alpha1.NodeRollout{Approvals: approvals}
	return w
}

func (w *world) node(name string) *Node {
	for i := range w.in.Nodes {
		if w.in.Nodes[i].Name == name {
			return &w.in.Nodes[i]
		}
	}
	w.t.Fatalf("no node %s", name)
	return nil
}

// decide runs one Decide on the records as the last one left them, then
// its actions.
func (w *world) decide() *world {
	w.t.Helper()
	w.in.Records = nil
	if w.r.Status != nil {
		for _, rec := range w.r.Status.Remediations {
			w.in.Records = append(w.in.Records, remediation.Observed{RemediationRecordStatus: rec, OnTarget: w.onTarget[rec.ID],
				Ready: w.ready, RestoreWhen: true, Restored: w.restored})
		}
	}
	w.r = Decide(w.in)
	for _, a := range w.r.Actions {
		switch a.Kind {
		case ApplyRemediation:
			w.onTarget[a.Remediation.ID] = true
		case RestoreRemediation:
			w.onTarget[a.Remediation.ID] = false
		case Start:
			n := w.node(a.Node)
			n.Annotations[StepAnnotation] = a.Step.Encode()
			n.Unschedulable = a.Step.Cordon != CordonNone
		case SetTarget:
			w.node(a.Node).Annotations[TargetAnnotation] = a.Hash
		case Finish:
			n := w.node(a.Node)
			delete(n.Annotations, StepAnnotation)
			n.Unschedulable = false
		}
	}
	w.in.Previous = w.r.Status
	w.in.Now = w.in.Now.Add(30 * time.Second)
	return w
}

func (w *world) record(id string) *k4allv1alpha1.RemediationRecordStatus {
	for i := range w.r.Status.Remediations {
		if w.r.Status.Remediations[i].ID == id {
			return &w.r.Status.Remediations[i]
		}
	}
	return nil
}

// w0 is w-0's status, the node every case drains first.
func (w *world) w0() k4allv1alpha1.NodeSettingsStatus {
	for _, ps := range w.r.Status.PerNode {
		if ps.Name == w0 {
			return ps
		}
	}
	w.t.Fatalf("no status of %s", w0)
	return k4allv1alpha1.NodeSettingsStatus{}
}

// A budget that never allows a disruption, with a change to approve: the
// node waits for an answer, with v0.6.1's words and the finding listed.
func TestRollout_ABudgetWithAFixWaitsForAnAnswer(t *testing.T) {
	w := newWorld(t, hugepagesSpec(4), map[string][]readiness.Finding{w0: {apiBudget(k4allv1alpha1.RemediationModeAsk)}}).decide()
	expectKinds(t, w.r.Actions)
	expectRollout(t, w.r, k4allv1alpha1.NodeRolloutBlocked, ReasonWaitingForApproval)
	if w.r.Status.Rollout.Message != v061Budget || w.r.Condition.Message != v061Budget {
		t.Errorf("message %q: v0.6.1's words", w.r.Status.Rollout.Message)
	}
	ps := w.w0()
	if ps.Phase != PhasePending || len(ps.Blockers) != 1 || ps.Blockers[0].Kind != readiness.KindPDBNeverAllows ||
		ps.Blockers[0].Remediations[0].Remediation != "pdb-scale-up" {
		t.Errorf("w-0 %s %+v", ps.Phase, ps.Blockers)
	}

	// With its fixes off, nothing can be approved: DrainBlocked, the same
	// words.
	w = newWorld(t, hugepagesSpec(4), map[string][]readiness.Finding{w0: {apiBudget(k4allv1alpha1.RemediationModeOff)}})
	w.in.Readiness.Nodes[2].Findings[0].Remediations[1].Mode = k4allv1alpha1.RemediationModeOff
	w.decide()
	expectRollout(t, w.r, k4allv1alpha1.NodeRolloutBlocked, ReasonDrainBlocked)
	if w.r.Status.Rollout.Message != v061Budget {
		t.Errorf("message %q", w.r.Status.Rollout.Message)
	}
}

// An approval bound to this settings hash: Remediating while the change is
// applied and until its readyWhen holds, then the step. Once the node has
// the settings the change is put back, and the next node waits for that.
func TestRollout_ApprovedScaleUpThenStepThenRestore(t *testing.T) {
	spec := hugepagesSpec(4)
	hash := FromSpec(spec).Hash()
	w := newWorld(t, spec, map[string][]readiness.Finding{w0: {apiBudget(k4allv1alpha1.RemediationModeAsk)}}).
		approve(scaleUp(hash)).decide()
	expectKinds(t, w.r.Actions, "ApplyRemediation w-0")
	expectRollout(t, w.r, k4allv1alpha1.NodeRolloutRolling, ReasonRemediating)
	id := remediation.ID("pdb-scale-up", shopAPI, w0, remediation.RolloutHopPrefix+hash)
	a := w.r.Actions[0].Remediation
	if a.ID != id || a.Hop != "nodes-"+hash || a.By != k4allv1alpha1.RemediationByApproval || a.Target != shopAPI {
		t.Errorf("record %+v", a)
	}
	if ps := w.w0(); ps.Phase != PhasePending || !strings.Contains(ps.Message, "applying pdb-scale-up on Deployment shop/api") {
		t.Errorf("w-0 %s %q", ps.Phase, ps.Message)
	}
	if b := w.node(w0); b.Unschedulable {
		t.Fatal("w-0 cordoned before its remediation is ready")
	}

	w.decide() // not ready yet
	expectKinds(t, w.r.Actions)
	expectRollout(t, w.r, k4allv1alpha1.NodeRolloutRolling, ReasonRemediating)

	// Two replicas: the budget lets one go, the finding is gone.
	w.ready = true
	w.in.Readiness = checked(nil)
	w.decide()
	expectKinds(t, w.r.Actions, "Start w-0")
	if rec := w.record(id); rec == nil || rec.Phase != k4allv1alpha1.RemediationApplied {
		t.Fatalf("record %+v", rec)
	}
	w.in.Readiness = nil // a node in its step is not checked
	w.decide()
	expectKinds(t, w.r.Actions, "SetTarget w-0")
	w.node(w0).Annotations[AppliedAnnotation] = hash
	w.decide()
	expectKinds(t, w.r.Actions, "Finish w-0", "WriteConfig ")
	if rec := w.record(id); rec == nil || rec.Phase != k4allv1alpha1.RemediationApplied {
		t.Fatalf("record %+v: kept until the node is out of its step", rec)
	}

	// Done: the change goes back first, the next node waits.
	w.in.Readiness = checked(nil)
	w.decide()
	expectKinds(t, w.r.Actions, "RestoreRemediation w-0")
	expectRollout(t, w.r, k4allv1alpha1.NodeRolloutRolling, ReasonRestoring)
	if !strings.Contains(w.r.Status.Rollout.Message, "putting back what k4all changed: pdb-scale-up on Deployment shop/api for w-0") {
		t.Errorf("message %q", w.r.Status.Rollout.Message)
	}
	w.restored = true
	w.decide()
	expectKinds(t, w.r.Actions, "Start w-1")
	if rec := w.record(id); rec == nil || rec.Phase != k4allv1alpha1.RemediationRestored {
		t.Errorf("record %+v", rec)
	}
}

// An approval for another settings hash answers nothing: approvals never
// carry over to the next change of spec.nodes.
func TestRollout_AnApprovalForAnotherHashIsIgnored(t *testing.T) {
	w := newWorld(t, hugepagesSpec(4), map[string][]readiness.Finding{w0: {apiBudget(k4allv1alpha1.RemediationModeAsk)}}).
		approve(scaleUp(FromSpec(hugepagesSpec(2)).Hash())).decide()
	expectKinds(t, w.r.Actions)
	expectRollout(t, w.r, k4allv1alpha1.NodeRolloutBlocked, ReasonWaitingForApproval)
}

// A remediation the catalog allows in auto, in mode auto, is applied
// without an approval.
func TestRollout_AnAutoAllowedEntryInAutoIsApplied(t *testing.T) {
	f := readiness.Finding{Finding: k4allv1alpha1.Finding{Severity: k4allv1alpha1.FindingBlocks, Kind: readiness.KindCNPGSingleInstance,
		Object: pgCluster, Message: "single-instance CloudNativePG primary app-pg-1: PDB app-pg-primary allows no disruption",
		Remediations: []k4allv1alpha1.RemediationOption{
			opt("cnpg-disable-pdb", pgCluster, k4allv1alpha1.RemediationModeAsk),
			opt("cnpg-maintenance-window", pgCluster, k4allv1alpha1.RemediationModeAuto),
		}}, Pods: []string{"db/app-pg-1"}}
	w := newWorld(t, hugepagesSpec(4), map[string][]readiness.Finding{w0: {f}}).decide()
	expectKinds(t, w.r.Actions, "ApplyRemediation w-0")
	if a := w.r.Actions[0].Remediation; a.Remediation != "cnpg-maintenance-window" || a.By != k4allv1alpha1.RemediationByAuto {
		t.Errorf("record %+v", a)
	}
	expectRollout(t, w.r, k4allv1alpha1.NodeRolloutRolling, ReasonRemediating)
}

// A finding that disrupts does not wait: the rollout has no
// confirmDisruptions.
func TestRollout_AFindingThatDisruptsDoesNotWait(t *testing.T) {
	f := readiness.Finding{Finding: k4allv1alpha1.Finding{Severity: k4allv1alpha1.FindingDisrupts, Kind: readiness.KindPinnedToNode,
		Object: shopAPI, Message: "pinned to w-0",
		Remediations: []k4allv1alpha1.RemediationOption{opt(readiness.AcknowledgeID, shopAPI, k4allv1alpha1.RemediationModeAsk)}}}
	w := newWorld(t, hugepagesSpec(4), map[string][]readiness.Finding{w0: {f}}).decide()
	expectKinds(t, w.r.Actions, "Start w-0")
}

// The settings change before the node's step: what was applied for the old
// hash goes back at once, and the new hash needs its own answer.
func TestRollout_ChangedSettingsPutTheChangeBack(t *testing.T) {
	spec := hugepagesSpec(4)
	w := newWorld(t, spec, map[string][]readiness.Finding{w0: {apiBudget(k4allv1alpha1.RemediationModeAsk)}}).
		approve(scaleUp(FromSpec(spec).Hash())).decide()
	expectKinds(t, w.r.Actions, "ApplyRemediation w-0")

	approvals := w.in.Spec.Rollout
	w.in.Spec = hugepagesSpec(8)
	w.in.Spec.Rollout = approvals
	w.decide()
	expectKinds(t, w.r.Actions, "RestoreRemediation w-0")
	expectRollout(t, w.r, k4allv1alpha1.NodeRolloutRolling, ReasonRestoring)
	w.restored = true
	w.decide()
	expectKinds(t, w.r.Actions)
	expectRollout(t, w.r, k4allv1alpha1.NodeRolloutBlocked, ReasonWaitingForApproval)
}

// Paused, the change made for a node not in its step goes back at once.
func TestRollout_PausedPutsTheChangeBack(t *testing.T) {
	spec := hugepagesSpec(4)
	w := newWorld(t, spec, map[string][]readiness.Finding{w0: {apiBudget(k4allv1alpha1.RemediationModeAsk)}}).
		approve(scaleUp(FromSpec(spec).Hash())).decide()
	w.in.Spec.Rollout.Paused = true
	w.decide()
	expectKinds(t, w.r.Actions, "RestoreRemediation w-0")
	expectRollout(t, w.r, k4allv1alpha1.NodeRolloutPaused, "Paused")
}

// So it does when a network change begins before the step: that can take long.
func TestRollout_ANetworkChangePutsTheChangeBack(t *testing.T) {
	spec := hugepagesSpec(4)
	w := newWorld(t, spec, map[string][]readiness.Finding{w0: {apiBudget(k4allv1alpha1.RemediationModeAsk)}}).
		approve(scaleUp(FromSpec(spec).Hash())).decide()
	w.in.NetworkBusy = "the NetworkBridge br-vm is being applied to the nodes"
	w.decide()
	expectKinds(t, w.r.Actions, "RestoreRemediation w-0")
	expectRollout(t, w.r, k4allv1alpha1.NodeRolloutBlocked, ReasonNetworkChangeInWork)
}

// w-1, done before, is rolled back by hand: nothing goes on until a person
// decides, and the change made for w-0 does not stay meanwhile.
func TestRollout_ARolledBackNodePutsTheChangeOfAnotherBack(t *testing.T) {
	spec := hugepagesSpec(4)
	w := newWorld(t, spec, map[string][]readiness.Finding{w0: {apiBudget(k4allv1alpha1.RemediationModeAsk)}}).
		approve(scaleUp(FromSpec(spec).Hash())).decide()
	expectKinds(t, w.r.Actions, "ApplyRemediation w-0")
	w.ready = true
	*w.node("w-1") = rolledBackNode(*w.node("w-1"), spec)
	for range 5 {
		w.decide()
	}
	expectKinds(t, w.r.Actions)
	for id, on := range w.onTarget {
		if on {
			t.Errorf("%s stays on its target while a person decides on w-1", id)
		}
	}
}

// The restart of a Cilium agent holds the step for a minute, and one can come
// after the other: the change is not put back, and not made again in between.
func TestRollout_AnAgentsRestartLeavesTheChange(t *testing.T) {
	const restarts = "k4all restarts the Cilium agent of node w-1 after a change of the network: the node settings wait until it is ready"
	spec := hugepagesSpec(4)
	w := newWorld(t, spec, map[string][]readiness.Finding{w0: {apiBudget(k4allv1alpha1.RemediationModeAsk)}}).
		approve(scaleUp(FromSpec(spec).Hash())).decide()
	expectKinds(t, w.r.Actions, "ApplyRemediation w-0")
	for _, busy := range []string{restarts, "", restarts} {
		w.in.AgentRestart = busy
		w.decide()
		expectKinds(t, w.r.Actions)
		if busy != "" {
			expectRollout(t, w.r, k4allv1alpha1.NodeRolloutBlocked, ReasonNetworkChangeInWork)
		}
	}
}

// A restore that fails holds the rollout, RestoreFailed, and is tried
// again at the next Decide, without the retry annotation.
func TestRollout_AFailedRestoreHoldsAndIsTriedAgain(t *testing.T) {
	spec := hugepagesSpec(4)
	w := newWorld(t, spec, map[string][]readiness.Finding{w0: {apiBudget(k4allv1alpha1.RemediationModeAsk)}}).
		approve(scaleUp(FromSpec(spec).Hash())).decide()
	id := w.r.Actions[0].Remediation.ID
	w.in.Spec.Rollout.Paused = true
	w.decide()
	expectKinds(t, w.r.Actions, "RestoreRemediation w-0")
	NoteRestoreFailed(&w.r, id, `deployments.apps "api" is forbidden`)
	w.onTarget[id] = true // nothing was put back
	expectRollout(t, w.r, k4allv1alpha1.NodeRolloutBlocked, ReasonRestoreFailed)
	if rec := w.record(id); rec == nil || !remediation.FailedRestore(*rec) {
		t.Fatalf("record %+v", rec)
	}

	w.decide()
	expectKinds(t, w.r.Actions, "RestoreRemediation w-0")
	if rec := w.record(id); rec == nil || rec.Phase != k4allv1alpha1.RemediationRestoring {
		t.Errorf("record %+v: tried again", rec)
	}
}

// A refused apply fails the record: a RemediationFailed finding holds the
// node.
func TestRollout_ARefusedApplyHoldsTheNode(t *testing.T) {
	spec := hugepagesSpec(4)
	w := newWorld(t, spec, map[string][]readiness.Finding{w0: {apiBudget(k4allv1alpha1.RemediationModeAsk)}}).
		approve(scaleUp(FromSpec(spec).Hash())).decide()
	id := w.r.Actions[0].Remediation.ID
	NoteRemediationFailed(&w.r, id, "Shop shop controls the replicas")
	w.onTarget[id] = false
	expectRollout(t, w.r, k4allv1alpha1.NodeRolloutBlocked, ReasonDrainBlocked)
	if b := w.w0().Blockers; len(b) == 0 || b[0].Kind != readiness.KindRemediationFailed {
		t.Errorf("blockers %+v", b)
	}
	w.decide()
	expectKinds(t, w.r.Actions)
	expectRollout(t, w.r, k4allv1alpha1.NodeRolloutBlocked, ReasonDrainBlocked)
	if !strings.Contains(w.r.Status.Rollout.Message, "pdb-scale-up failed: Shop shop controls the replicas") {
		t.Errorf("message %q", w.r.Status.Rollout.Message)
	}
}

// An Accept of a pod that declares no controller lets the step start, and
// the drain evicts (deletes) the pod.
func TestRollout_AnAcceptedBarePodIsEvicted(t *testing.T) {
	spec := hugepagesSpec(4)
	debug := k4allv1alpha1.ObjectRef{Kind: "Pod", Namespace: "default", Name: "debug-x"}
	w := newWorld(t, spec, map[string][]readiness.Finding{w0: {barePod()}})
	w.approve(k4allv1alpha1.NodeRolloutApproval{Remediation: readiness.AcknowledgeID, Target: debug, Node: w0,
		Decision: k4allv1alpha1.ApprovalAccept, SettingsHash: FromSpec(spec).Hash()}).decide()
	expectKinds(t, w.r.Actions, "Start w-0")
	w.in.Readiness = nil
	w.in.Pods = map[string][]drain.Pod{w0: {{Namespace: "default", Name: "debug-x", Created: now.Add(-time.Hour), NoController: true}}}
	w.decide()
	expectKinds(t, w.r.Actions, "Evict w-0")
	if p := w.r.Actions[0].Pods; len(p) != 1 || p[0] != "default/debug-x" {
		t.Errorf("evicts %v", p)
	}
}

// Without the word Accept, or with one that is older than the pod, the step
// does not start, and a drain that runs leaves the pod (k4all-operator#232).
func TestRollout_ABarePodWithoutItsAcceptStays(t *testing.T) {
	spec := hugepagesSpec(4)
	made := now.Add(-time.Hour)
	for name, tc := range map[string]struct {
		decision k4allv1alpha1.ApprovalDecision
		approved time.Time
		uid      types.UID
	}{
		"left out":                     {"", now, ""},
		"Apply":                        {k4allv1alpha1.ApprovalApply, now, ""},
		"for the last pod of its name": {k4allv1alpha1.ApprovalAccept, made.Add(-time.Minute), ""},
		"with the uid of another":      {k4allv1alpha1.ApprovalAccept, now, "u-0"},
	} {
		t.Run(name, func(t *testing.T) {
			bare := barePod()
			bare.Created, bare.UID = made, "u-1"
			w := newWorld(t, spec, map[string][]readiness.Finding{w0: {bare}})
			w.in.ApprovedAt = tc.approved
			w.approve(k4allv1alpha1.NodeRolloutApproval{Remediation: readiness.AcknowledgeID, Target: bare.Object, Node: w0,
				Decision: tc.decision, UID: tc.uid, SettingsHash: FromSpec(spec).Hash()}).decide()
			expectKinds(t, w.r.Actions)
			expectRollout(t, w.r, k4allv1alpha1.NodeRolloutBlocked, ReasonDrainBlocked)

			w.in.Readiness = nil // cordoned without a look at its pods
			w.decide()
			expectKinds(t, w.r.Actions, "Start w-0")
			w.in.Pods = map[string][]drain.Pod{w0: {{Namespace: "default", Name: "debug-x", UID: "u-1", Created: made, NoController: true}}}
			w.decide()
			for _, a := range w.r.Actions {
				if len(a.Pods) > 0 {
					t.Errorf("%s of %v", a.Kind, a.Pods)
				}
			}
		})
	}
}

// An answer to a refused eviction while the node drains applies at once.
func TestRollout_AnAnswerWhileDrainingAppliesAtOnce(t *testing.T) {
	spec := hugepagesSpec(4)
	hash := FromSpec(spec).Hash()
	w := newWorld(t, spec, nil).decide()
	expectKinds(t, w.r.Actions, "Start w-0")
	refused := k4allv1alpha1.Finding{Severity: k4allv1alpha1.FindingBlocks, Kind: readiness.KindEvictionRefused, Object: shopBudget,
		Message:      "the eviction of pod shop/api-5d9c8-0 is refused",
		Remediations: []k4allv1alpha1.RemediationOption{opt("pdb-scale-up", shopAPI, k4allv1alpha1.RemediationModeAsk)}}
	w.in.Readiness = nil
	w.in.Pods = map[string][]drain.Pod{w0: {{Namespace: "shop", Name: "api-5d9c8-0", Created: now.Add(-time.Hour)}}}
	w.decide()
	expectKinds(t, w.r.Actions, "Evict w-0")
	NoteRefusedEvictions(&w.r, w0, []string{"PDB shop/api allows no disruption"}, []k4allv1alpha1.Finding{refused})
	if b := w.w0().Blockers; len(b) != 1 || b[0].Kind != readiness.KindEvictionRefused {
		t.Fatalf("blockers %+v", b)
	}
	w.in.Previous = w.r.Status
	w.approve(scaleUp(hash)).decide()
	expectKinds(t, w.r.Actions, "ApplyRemediation w-0", "Evict w-0")
}

// The check before a step is planned for the node whose step drains.
func TestPlanReadiness(t *testing.T) {
	in := input(hugepagesSpec(4), cluster()...)
	if p := PlanReadiness(in); p.Next != w0 || p.NoReboot {
		t.Errorf("drain-reboot: %+v", p)
	}
	in = input(&k4allv1alpha1.NodesConfig{Kubelet: &k4allv1alpha1.KubeletSettings{TopologyManagerScope: "pod"}}, cluster()...)
	if p := PlanReadiness(in); p.Next != w0 || !p.NoReboot {
		t.Errorf("drain-restart: %+v", p)
	}
	in = input(maxPodsSpec(200), cluster()...)
	if p := PlanReadiness(in); p.Next != "" {
		t.Errorf("a restart drains nothing: %+v", p)
	}
	in = input(hugepagesSpec(4), node("only", "bootstrap"))
	if p := PlanReadiness(in); p.Next != "" {
		t.Errorf("a single node is not drained: %+v", p)
	}
	// Held, it is planned again: the next check may let it go.
	in = input(hugepagesSpec(4), cluster()...)
	in.Readiness = checked(map[string][]readiness.Finding{w0: {apiBudget(k4allv1alpha1.RemediationModeAsk)}})
	if p := PlanReadiness(in); p.Next != w0 {
		t.Errorf("held: %+v", p)
	}
}

// The node is done with its hop once it has the hop's settings, is Ready
// and out of its step.
func TestNodeDone(t *testing.T) {
	hash := FromSpec(hugepagesSpec(4)).Hash()
	hop := remediation.RolloutHop(hash)
	n := node(w0, "worker")
	n.Annotations[AppliedAnnotation] = hash
	if !NodeDone([]Node{n}, w0, hop) {
		t.Error("not done with its settings")
	}
	if NodeDone([]Node{n}, w0, remediation.RolloutHop(FromSpec(hugepagesSpec(2)).Hash())) || NodeDone([]Node{n}, w0, "v2.7.2") {
		t.Error("done with another hop")
	}
	n.Annotations[StepAnnotation] = Step{Hash: hash, Class: DrainReboot, Cordon: CordonByK4all}.Encode()
	if NodeDone([]Node{n}, w0, hop) {
		t.Error("done in its step")
	}
	delete(n.Annotations, StepAnnotation)
	n.Ready = false
	if NodeDone([]Node{n}, w0, hop) {
		t.Error("done while not Ready")
	}
}

// A node gone takes its records back at once: it will not finish a step.
func TestRollout_ANodeGoneGetsItsChangeBack(t *testing.T) {
	spec := hugepagesSpec(4)
	w := newWorld(t, spec, map[string][]readiness.Finding{w0: {apiBudget(k4allv1alpha1.RemediationModeAsk)}}).
		approve(scaleUp(FromSpec(spec).Hash())).decide()
	expectKinds(t, w.r.Actions, "ApplyRemediation w-0")
	w.in.Nodes = w.in.Nodes[:2] // cp-0, w-1
	w.in.Readiness = checked(nil)
	w.decide()
	expectKinds(t, w.r.Actions, "RestoreRemediation w-0")
}

// The rollout's records are put back after the last node too: Restoring,
// then Idle.
func TestRollout_RestoringAfterTheLastNode(t *testing.T) {
	spec := hugepagesSpec(4)
	hash := FromSpec(spec).Hash()
	in := input(spec, cluster()...)
	in.Record, in.Catalog = rolled(spec), catalog(t)
	for i := range in.Nodes {
		in.Nodes[i].Annotations[AppliedAnnotation] = hash
	}
	at := metav1.NewTime(now.Add(-time.Hour))
	rec := k4allv1alpha1.RemediationRecordStatus{ID: remediation.ID("pdb-scale-up", shopAPI, "cp-0", remediation.RolloutHop(hash)),
		Remediation: "pdb-scale-up", Target: shopAPI, Node: "cp-0", Hop: remediation.RolloutHop(hash),
		By: k4allv1alpha1.RemediationByApproval, Phase: k4allv1alpha1.RemediationApplied, AppliedAt: &at}
	in.Records = []remediation.Observed{{RemediationRecordStatus: rec, OnTarget: true, RestoreWhen: true}}
	r := Decide(in)
	expectKinds(t, r.Actions, "RestoreRemediation cp-0")
	expectRollout(t, r, k4allv1alpha1.NodeRolloutRolling, ReasonRestoring)

	// Back: rolled out. The record shows Restored in the status that ends
	// the rollout, so that its RemediationRestored Event is recorded; the
	// next Decide drops it.
	rec.Phase = k4allv1alpha1.RemediationRestoring
	in.Records = []remediation.Observed{{RemediationRecordStatus: rec, Restored: true}}
	r = Decide(in)
	expectKinds(t, r.Actions)
	expectRollout(t, r, k4allv1alpha1.NodeRolloutIdle, "RolledOut")
	if len(r.Status.Remediations) != 1 || r.Status.Remediations[0].Phase != k4allv1alpha1.RemediationRestored {
		t.Fatalf("records %+v: the last one put back shows Restored once", r.Status.Remediations)
	}
	in.Records = []remediation.Observed{{RemediationRecordStatus: r.Status.Remediations[0]}}
	if r = Decide(in); len(r.Status.Remediations) != 0 {
		t.Errorf("records %+v once rolled out", r.Status.Remediations)
	}
}

// A change that is not back in time fails its restore: the rollout shows
// RestoreFailed, then tries again at the next Decide.
func TestRollout_ARestoreNotBackInTimeShowsThenIsTriedAgain(t *testing.T) {
	spec := hugepagesSpec(4)
	hash := FromSpec(spec).Hash()
	in := input(spec, cluster()...)
	in.Record, in.Catalog = rolled(spec), catalog(t)
	for i := range in.Nodes {
		in.Nodes[i].Annotations[AppliedAnnotation] = hash
	}
	at := metav1.NewTime(now.Add(-time.Hour))
	rec := k4allv1alpha1.RemediationRecordStatus{ID: "rm-0123456789", Remediation: "cnpg-maintenance-window", Target: pgCluster,
		Node: "cp-0", Hop: remediation.RolloutHop(hash), By: k4allv1alpha1.RemediationByAuto,
		Phase: k4allv1alpha1.RemediationRestoring, AppliedAt: &at}
	in.Records = []remediation.Observed{{RemediationRecordStatus: rec, RestoreStarted: now.Add(-time.Hour)}}
	r := Decide(in)
	expectKinds(t, r.Actions)
	expectRollout(t, r, k4allv1alpha1.NodeRolloutBlocked, ReasonRestoreFailed)
	if m := r.Status.Remediations[0].Message; !strings.Contains(m, "restore failed: not back after 10 minutes") {
		t.Errorf("record message %q", m)
	}
	if !strings.Contains(r.Status.Rollout.Message, "k4all could not put back what it changed (cp-0: cnpg-maintenance-window on Cluster db/app-pg)") {
		t.Errorf("message %q", r.Status.Rollout.Message)
	}

	in.Records = []remediation.Observed{{RemediationRecordStatus: r.Status.Remediations[0]}}
	r = Decide(in)
	expectKinds(t, r.Actions, "RestoreRemediation cp-0")
	expectRollout(t, r, k4allv1alpha1.NodeRolloutRolling, ReasonRestoring)
}

// relax approves pdb-relax-for-node of shop/api's budget for the settings
// hash.
func relax(hash string) k4allv1alpha1.NodeRolloutApproval {
	return k4allv1alpha1.NodeRolloutApproval{Remediation: "pdb-relax-for-node", Target: shopBudget, Decision: k4allv1alpha1.ApprovalApply,
		SettingsHash: hash}
}

// scaledNeverReady is the world once the approved scale-up has been
// applied for w-0 and not met its readyWhen for 11 minutes, the check made
// meanwhile finding nothing about the budget (short of a healthy pod).
func scaledNeverReady(t *testing.T) (*world, string) {
	t.Helper()
	spec := hugepagesSpec(4)
	hash := FromSpec(spec).Hash()
	w := newWorld(t, spec, map[string][]readiness.Finding{w0: {apiBudget(k4allv1alpha1.RemediationModeAsk)}}).
		approve(scaleUp(hash)).decide()
	expectKinds(t, w.r.Actions, "ApplyRemediation w-0")
	w.in.Readiness = checked(nil)
	w.decide()
	expectRollout(t, w.r, k4allv1alpha1.NodeRolloutRolling, ReasonRemediating)
	w.in.Now = w.in.Now.Add(11 * time.Minute)
	return w, hash
}

func (w *world) expectFailedHold() {
	w.t.Helper()
	expectRollout(w.t, w.r, k4allv1alpha1.NodeRolloutBlocked, ReasonDrainBlocked)
	ps := w.w0()
	if ps.Phase != PhasePending || len(ps.Blockers) == 0 || ps.Blockers[0].Kind != readiness.KindRemediationFailed ||
		ps.Blockers[0].Object != shopAPI || !strings.HasPrefix(ps.Blockers[0].Message, "pdb-scale-up failed: not ready after 10 minutes") {
		w.t.Errorf("w-0 %s %+v", ps.Phase, ps.Blockers)
	}
	if b := w.node(w0); b.Unschedulable {
		w.t.Error("w-0 cordoned with a failed fix")
	}
}

// gpillon/k4all-operator#96 in the rollout: a fix that fails its readyWhen
// is put back and holds the node before its step with RemediationFailed;
// the failed fix is not chosen again. An Accept, or an approval of another
// option, lets it go.
func TestRollout_AReadyWhenFailureHoldsTheNode(t *testing.T) {
	w, hash := scaledNeverReady(t)
	w.decide()
	expectKinds(t, w.r.Actions, "RestoreRemediation w-0")
	w.expectFailedHold()

	w.in.Readiness = checked(map[string][]readiness.Finding{w0: {apiBudget(k4allv1alpha1.RemediationModeAsk)}})
	w.decide()
	expectKinds(t, w.r.Actions)
	w.expectFailedHold()

	// Another option, the failed approval still standing: applied.
	w.approve(scaleUp(hash), relax(hash)).decide()
	expectKinds(t, w.r.Actions, "ApplyRemediation w-0")
	if a := w.r.Actions[0].Remediation; a.Remediation != "pdb-relax-for-node" {
		t.Errorf("applied %+v", a)
	}
	expectRollout(t, w.r, k4allv1alpha1.NodeRolloutRolling, ReasonRemediating)
	// The relax in effect, the budget's finding gone: the step starts.
	w.ready = true
	w.in.Readiness = checked(nil)
	w.decide()
	expectKinds(t, w.r.Actions, "Start w-0")

	// An Accept of the failed fix: the step starts.
	w, hash = scaledNeverReady(t)
	w.decide()
	w.in.Readiness = checked(map[string][]readiness.Finding{w0: {apiBudget(k4allv1alpha1.RemediationModeAsk)}})
	w.approve(scaleUp(hash), k4allv1alpha1.NodeRolloutApproval{Remediation: "pdb-scale-up", Target: shopAPI, Node: w0,
		Decision: k4allv1alpha1.ApprovalAccept, SettingsHash: hash}).decide()
	expectKinds(t, w.r.Actions, "Start w-0")
}

// A fix approved while the node drains that then fails: listed first among
// its blockers while the drain goes on, the refusals after it.
func TestRollout_AFixThatFailsWhileDraining(t *testing.T) {
	spec := hugepagesSpec(4)
	hash := FromSpec(spec).Hash()
	w := newWorld(t, spec, nil).decide()
	expectKinds(t, w.r.Actions, "Start w-0")
	refused := k4allv1alpha1.Finding{Severity: k4allv1alpha1.FindingBlocks, Kind: readiness.KindEvictionRefused, Object: shopBudget,
		Message: "the eviction of pod shop/api-5d9c8-0 is refused", Remediations: apiBudget(k4allv1alpha1.RemediationModeAsk).Remediations}
	w.in.Readiness = nil
	w.in.Pods = map[string][]drain.Pod{w0: {{Namespace: "shop", Name: "api-5d9c8-0", Created: now.Add(-time.Hour)}}}
	w.decide()
	NoteRefusedEvictions(&w.r, w0, []string{"PDB shop/api allows no disruption"}, []k4allv1alpha1.Finding{refused})
	w.in.Previous = w.r.Status
	w.approve(scaleUp(hash)).decide()
	expectKinds(t, w.r.Actions, "ApplyRemediation w-0", "Evict w-0")
	NoteRefusedEvictions(&w.r, w0, []string{"PDB shop/api allows no disruption"}, []k4allv1alpha1.Finding{refused})
	w.in.Previous = w.r.Status

	w.in.Now = w.in.Now.Add(11 * time.Minute)
	w.decide()
	expectKinds(t, w.r.Actions, "RestoreRemediation w-0", "Evict w-0")
	ps := w.w0()
	if ps.Phase != PhaseDraining || len(ps.Blockers) != 1 || ps.Blockers[0].Kind != readiness.KindRemediationFailed ||
		!strings.Contains(ps.Message, "pdb-scale-up failed: not ready") {
		t.Fatalf("w-0 %s %q %+v", ps.Phase, ps.Message, ps.Blockers)
	}
	NoteRefusedEvictions(&w.r, w0, []string{"PDB shop/api allows no disruption"}, []k4allv1alpha1.Finding{refused})
	if b := w.w0().Blockers; len(b) != 2 || b[0].Kind != readiness.KindRemediationFailed || b[1].Kind != readiness.KindEvictionRefused {
		t.Fatalf("blockers %+v", b)
	}
	w.in.Previous = w.r.Status
	w.approve(scaleUp(hash), relax(hash)).decide()
	expectKinds(t, w.r.Actions, "ApplyRemediation w-0", "Evict w-0")
	if a := w.r.Actions[0].Remediation; a.Remediation != "pdb-relax-for-node" {
		t.Errorf("applied %+v", a)
	}
}

// The rollout reads the answers with the same code: an Accept wins over a
// fix in mode auto here too.
func TestRollout_AcceptWinsOverAuto(t *testing.T) {
	spec := hugepagesSpec(4)
	hash := FromSpec(spec).Hash()
	f := readiness.Finding{Finding: k4allv1alpha1.Finding{Severity: k4allv1alpha1.FindingBlocks, Kind: readiness.KindCNPGSingleInstance,
		Object: pgCluster, Message: "single-instance CloudNativePG primary", Remediations: []k4allv1alpha1.RemediationOption{
			opt("cnpg-disable-pdb", pgCluster, k4allv1alpha1.RemediationModeAuto)}}, Pods: []string{"db/app-pg-1"}}
	w := newWorld(t, spec, map[string][]readiness.Finding{w0: {f}}).approve(k4allv1alpha1.NodeRolloutApproval{
		Remediation: "cnpg-disable-pdb", Target: pgCluster, Decision: k4allv1alpha1.ApprovalAccept, Node: w0, SettingsHash: hash}).decide()
	for _, a := range w.r.Actions {
		if a.Kind == ApplyRemediation {
			t.Errorf("k4all applied %s on a finding that was accepted", a.Remediation.Remediation)
		}
	}
	if len(w.r.Actions) == 0 || w.r.Actions[0].Kind != Start {
		t.Errorf("actions %+v, want the start of the step", w.r.Actions)
	}
}

// k4all-operator#102: the retry annotations of the ClusterConfig apply a fix
// that failed again, with the ClusterUpgrade's rules: of every record or of
// the one named, and not one that an Accept answers.
func TestRollout_ARetryAppliesAFailedFixAgain(t *testing.T) {
	accept := func(hash string) k4allv1alpha1.NodeRolloutApproval {
		return k4allv1alpha1.NodeRolloutApproval{Remediation: "pdb-relax-for-node", Target: shopBudget, Node: w0,
			Decision: k4allv1alpha1.ApprovalAccept, SettingsHash: hash}
	}
	for name, tc := range map[string]struct {
		ask      func(w *world, id string)
		accepted bool
		want     string
	}{
		"retry":              {ask: func(w *world, _ string) { w.in.Retry = true }, want: "ApplyRemediation w-0"},
		"the record's retry": {ask: func(w *world, id string) { w.in.RetryRecords = []string{id} }, want: "ApplyRemediation w-0"},
		"another record's":   {ask: func(w *world, _ string) { w.in.RetryRecords = []string{"rm-0000000000"} }},
		"accepted":           {ask: func(w *world, _ string) { w.in.Retry = true }, accepted: true, want: "Start w-0"},
	} {
		t.Run(name, func(t *testing.T) {
			w, hash := scaledNeverReady(t)
			w.decide()
			w.in.Readiness = checked(map[string][]readiness.Finding{w0: {apiBudget(k4allv1alpha1.RemediationModeAsk)}})
			w.decide()
			w.expectFailedHold()
			if tc.accepted {
				w.approve(scaleUp(hash), accept(hash))
			}
			tc.ask(w, w.r.Status.Remediations[0].ID)
			w.decide()
			if tc.want == "" {
				expectKinds(t, w.r.Actions)
				w.expectFailedHold()
				return
			}
			expectKinds(t, w.r.Actions, tc.want)
		})
	}
}
