package ledger

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/readiness"
	"github.com/gpillon/k4all-operator/internal/remediation"
)

// A remediation that fails, its readyWhen not met in time or its write
// refused, holds its node with a RemediationFailed finding until an Accept,
// the retry annotation, or an Apply approval of another option of the
// finding (gpillon/k4all-operator#96).

const (
	held1   = "w-1" // the node held
	theHop  = "v2.7.0"
	scaleUp = "pdb-scale-up"
	relax   = "pdb-relax-for-node"
)

var (
	at0    = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	webDep = k4allv1alpha1.ObjectRef{Group: "apps", Kind: "Deployment", Namespace: "shop", Name: "web"}
	webPDB = k4allv1alpha1.ObjectRef{Group: "policy", Kind: "PodDisruptionBudget", Namespace: "shop", Name: "web"}
)

func catalog(t *testing.T) *readiness.RuleSet {
	t.Helper()
	rs, err := readiness.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

// nodes: every node is in the cluster, none in flight or done.
type nodes struct{ inFlight map[string]bool }

func (nodes) Has(string) bool             { return true }
func (n nodes) InFlight(name string) bool { return n.inFlight[name] }
func (nodes) Done(string, string) bool    { return false }
func blocks(f readiness.Finding) bool     { return f.Severity == k4allv1alpha1.FindingBlocks }
func offer(id string, target k4allv1alpha1.ObjectRef) k4allv1alpha1.RemediationOption {
	return k4allv1alpha1.RemediationOption{Remediation: id, Target: target, Mode: k4allv1alpha1.RemediationModeAsk,
		Risk: k4allv1alpha1.RemediationRiskNone}
}

// neverAllows is the budget's finding when its one pod is healthy: both
// options offered, the scale-up first.
func neverAllows() readiness.Finding {
	return readiness.Finding{Finding: k4allv1alpha1.Finding{Severity: k4allv1alpha1.FindingBlocks, Kind: readiness.KindPDBNeverAllows,
		Object: webPDB, Message: "allows no disruption of pod shop/web-1 (1 of 1 pods healthy, 1 needed): its drain would wait for ever",
		Remediations: []k4allv1alpha1.RemediationOption{offer(scaleUp, webDep), offer(relax, webPDB)}},
		Node: held1, Pods: []string{"shop/web-1"}}
}

func apply(id string, target k4allv1alpha1.ObjectRef) remediation.Approval {
	return remediation.Approval{Remediation: id, Target: target, Decision: k4allv1alpha1.ApprovalApply}
}

func accept(id string, target k4allv1alpha1.ObjectRef) remediation.Approval {
	return remediation.Approval{Remediation: id, Target: target, Node: held1, Decision: k4allv1alpha1.ApprovalAccept}
}

// scaled is the scale-up record, applied 11 minutes ago and never ready:
// its ready timeout (10 minutes) is over.
func scaled(by k4allv1alpha1.RemediationTrigger) remediation.Observed {
	at := metav1.NewTime(at0.Add(-11 * time.Minute))
	return remediation.Observed{OnTarget: true, RemediationRecordStatus: k4allv1alpha1.RemediationRecordStatus{
		ID: remediation.ID(scaleUp, webDep, held1, theHop), Remediation: scaleUp, Target: webDep, Node: held1, Hop: theHop, By: by,
		Phase: k4allv1alpha1.RemediationApplying, AppliedAt: &at, Message: "set spec.replicas=2"}}
}

// failedRecord is the approved scale-up record once put back: Failed, no
// longer on its target.
func failedRecord(t *testing.T) remediation.Observed {
	t.Helper()
	l := New(Input{Catalog: catalog(t), Records: []remediation.Observed{scaled(k4allv1alpha1.RemediationByApproval)}, Hop: theHop,
		Nodes: nodes{}, Now: at0})
	st := l.Status(false)
	if len(st) != 1 || !remediation.FailedApply(st[0]) {
		t.Fatalf("records %+v", st)
	}
	return remediation.Observed{RemediationRecordStatus: st[0]}
}

func newLedger(t *testing.T, records []remediation.Observed, retry bool, approvals ...remediation.Approval) *Ledger {
	t.Helper()
	return New(Input{Catalog: catalog(t), Records: records, Approvals: approvals, Hop: theHop, Nodes: nodes{}, Now: at0, Retry: retry})
}

func expectFailedHold(t *testing.T, nx Next) {
	t.Helper()
	if len(nx.Held) != 1 || nx.Waits || len(nx.Remediations) != 0 {
		t.Fatalf("next %+v, want held by one RemediationFailed finding, waiting for no approval", nx)
	}
	f := nx.Held[0]
	if f.Kind != readiness.KindRemediationFailed || f.Severity != k4allv1alpha1.FindingBlocks || f.Object != webDep ||
		f.Node != held1 || len(f.Remediations) != 1 || f.Remediations[0].Remediation != scaleUp || f.Remediations[0].Target != webDep ||
		!strings.HasPrefix(f.Message, scaleUp+" failed: not ready after 10 minutes (readyWhen: ") {
		t.Errorf("finding %+v", f)
	}
}

func appliedBy(l *Ledger) []string {
	var out []string
	for _, a := range l.Actions() {
		if a.Kind == Apply {
			out = append(out, a.Record.Remediation+" on "+RefName(a.Record.Target))
		}
	}
	return out
}

// The readyWhen of the scale-up is not met in time: k4all puts it back and
// holds the node with RemediationFailed, though the check, made with the
// replica still there, finds nothing about the budget (it is short of a
// healthy pod, not a budget that never allows).
func TestReadyWhenFailureHoldsTheNode(t *testing.T) {
	for _, by := range []k4allv1alpha1.RemediationTrigger{k4allv1alpha1.RemediationByApproval, k4allv1alpha1.RemediationByAuto} {
		t.Run(string(by), func(t *testing.T) {
			var approvals []remediation.Approval
			if by == k4allv1alpha1.RemediationByApproval {
				approvals = append(approvals, apply(scaleUp, webDep))
			}
			l := newLedger(t, []remediation.Observed{scaled(by)}, false, approvals...)
			if a := l.Actions(); len(a) != 1 || a[0].Kind != Restore || !remediation.FailedApply(a[0].Record) {
				t.Fatalf("actions %+v, want the failed change put back", a)
			}
			expectFailedHold(t, l.Next(nil, held1, blocks))
			if got := appliedBy(l); len(got) != 0 {
				t.Errorf("applied %v", got)
			}
		})
	}
}

// Put back, the budget's finding is there again: the failed option is not
// chosen again, and the node stays held by RemediationFailed, as when the
// write was refused.
func TestAFailedOptionIsNotChosenAgain(t *testing.T) {
	l := newLedger(t, []remediation.Observed{failedRecord(t)}, false, apply(scaleUp, webDep))
	expectFailedHold(t, l.Next([]readiness.Finding{neverAllows()}, held1, blocks))
	if len(l.Actions()) != 0 {
		t.Errorf("actions %+v", l.Actions())
	}
}

// A budget has a finding for each of its pods on the node: the failed fix
// holds the node once.
func TestOneHoldPerFailedRecord(t *testing.T) {
	second := neverAllows()
	second.Pods = []string{"shop/web-2"}
	l := newLedger(t, []remediation.Observed{failedRecord(t)}, false, apply(scaleUp, webDep))
	expectFailedHold(t, l.Next([]readiness.Finding{neverAllows(), second}, held1, blocks))
}

// The retry annotation drops the failed record: the scale-up is applied
// again.
func TestRetryAppliesItAgain(t *testing.T) {
	l := newLedger(t, []remediation.Observed{failedRecord(t)}, true, apply(scaleUp, webDep))
	nx := l.Next([]readiness.Finding{neverAllows()}, held1, blocks)
	if len(nx.Held) != 0 || len(nx.Remediations) != 1 {
		t.Fatalf("next %+v", nx)
	}
	if got := appliedBy(l); len(got) != 1 || got[0] != scaleUp+" on Deployment shop/web" {
		t.Errorf("applied %v", got)
	}
}

// An Accept of the failed fix lets the node go without it, the finding
// there or not.
func TestAcceptLetsTheNodeGo(t *testing.T) {
	for _, found := range [][]readiness.Finding{nil, {neverAllows()}} {
		l := newLedger(t, []remediation.Observed{failedRecord(t)}, false,
			apply(scaleUp, webDep), accept(scaleUp, webDep))
		if nx := l.Next(found, held1, blocks); len(nx.Held) != 0 || len(nx.Remediations) != 0 || len(l.Actions()) != 0 {
			t.Errorf("found %d: next %+v, actions %+v", len(found), nx, l.Actions())
		}
	}
}

// An Apply approval of another option of the finding applies that one,
// the failed approval still standing.
func TestAnotherOptionIsApplied(t *testing.T) {
	l := newLedger(t, []remediation.Observed{failedRecord(t)}, false,
		apply(scaleUp, webDep), apply(relax, webPDB))
	nx := l.Next([]readiness.Finding{neverAllows()}, held1, blocks)
	if len(nx.Held) != 0 || len(nx.Remediations) != 1 {
		t.Fatalf("next %+v", nx)
	}
	if got := appliedBy(l); len(got) != 1 || got[0] != relax+" on PodDisruptionBudget shop/web" {
		t.Errorf("applied %v", got)
	}
	st := l.Status(false)
	if len(st) != 2 || !remediation.FailedApply(st[0]) || st[1].Remediation != relax {
		t.Errorf("records %+v", st)
	}
}

// The approval withdrawn (the addon's "Apply instead" does): the failed
// record holds nothing, the finding holds the node as any finding does
// until it is answered.
func TestAWithdrawnApprovalLetsTheFindingAnswer(t *testing.T) {
	l := newLedger(t, []remediation.Observed{failedRecord(t)}, false)
	if nx := l.Next(nil, held1, blocks); len(nx.Held) != 0 {
		t.Errorf("no finding: next %+v", nx)
	}
	l = newLedger(t, []remediation.Observed{failedRecord(t)}, false)
	nx := l.Next([]readiness.Finding{neverAllows()}, held1, blocks)
	if len(nx.Held) != 1 || nx.Held[0].Kind != readiness.KindPDBNeverAllows || !nx.Waits {
		t.Errorf("next %+v, want the budget's finding waiting for an approval", nx)
	}
}

// Put back, the failed fix holds the node without a finding only while the
// check may not show the finding yet: for PutBackSettle after this
// operator put it back. Then the findings answer alone, as after a
// refused write.
func TestAFailedFixWithoutAFindingHoldsOnlyAsItIsPutBack(t *testing.T) {
	for name, tc := range map[string]struct {
		putBack time.Duration // ago; 0: not known (another operator put it back)
		holds   bool
	}{
		"just put back":  {30 * time.Second, true},
		"put back since": {2 * time.Minute, false},
		"not known":      {0, false},
	} {
		rec := failedRecord(t)
		if tc.putBack > 0 {
			rec.RestoreStarted = at0.Add(-tc.putBack)
		}
		l := newLedger(t, []remediation.Observed{rec}, false, apply(scaleUp, webDep))
		if nx := l.Next(nil, held1, blocks); (len(nx.Held) > 0) != tc.holds {
			t.Errorf("%s: next %+v, want held %v", name, nx, tc.holds)
		}
	}
}

// The other fix took effect, and the budget's finding is gone: the failed
// fix, its approval still standing, holds nothing.
func TestAnotherFixInEffectLetsTheNodeGo(t *testing.T) {
	relaxed := remediation.Observed{OnTarget: true, Ready: true, RemediationRecordStatus: k4allv1alpha1.RemediationRecordStatus{
		ID: remediation.ID(relax, webPDB, held1, theHop), Remediation: relax, Target: webPDB, Node: held1, Hop: theHop,
		By: k4allv1alpha1.RemediationByApproval, Phase: k4allv1alpha1.RemediationApplied}}
	l := newLedger(t, []remediation.Observed{failedRecord(t), relaxed}, false, apply(scaleUp, webDep), apply(relax, webPDB))
	if nx := l.Next(nil, held1, blocks); len(nx.Held) != 0 || len(nx.Remediations) != 0 {
		t.Errorf("next %+v, want nothing holding the node", nx)
	}
}

// A record of another node, or of another hop, holds nothing here.
func TestOnlyTheNodesRecordsOfThisHop(t *testing.T) {
	other := failedRecord(t)
	other.Node, other.ID = "w-2", remediation.ID(scaleUp, webDep, "w-2", theHop)
	old := failedRecord(t)
	old.Hop, old.ID = "v2.6.0", remediation.ID(scaleUp, webDep, held1, "v2.6.0")
	l := newLedger(t, []remediation.Observed{other, old}, false, apply(scaleUp, webDep))
	nx := l.Next([]readiness.Finding{neverAllows()}, held1, blocks)
	if len(nx.Held) != 0 || len(appliedBy(l)) != 1 {
		t.Errorf("next %+v, applied %v: want the scale-up applied for this node and hop", nx, appliedBy(l))
	}
}

// While the node drains (a fix approved then, failed): the failed fix is
// listed first among its blockers; an approval of another option is
// applied at once; an Accept drops it.
func TestWhileDraining(t *testing.T) {
	refused := k4allv1alpha1.Finding{Severity: k4allv1alpha1.FindingBlocks, Kind: readiness.KindEvictionRefused, Object: webPDB,
		Message: "Cannot evict pod as it would violate the pod's disruption budget.", Remediations: neverAllows().Remediations}
	failedBefore := k4allv1alpha1.Finding{Severity: k4allv1alpha1.FindingBlocks, Kind: readiness.KindRemediationFailed, Object: webDep,
		Message: scaleUp + " failed: not ready after 10 minutes"}
	inFlight := nodes{inFlight: map[string]bool{held1: true}}
	newLedger := func(records []remediation.Observed, approvals ...remediation.Approval) *Ledger {
		return New(Input{Catalog: catalog(t), Records: records, Approvals: approvals, Hop: theHop, Nodes: inFlight, Now: at0})
	}

	// It fails now: put back, and listed.
	l := newLedger([]remediation.Observed{scaled(k4allv1alpha1.RemediationByApproval)}, apply(scaleUp, webDep))
	held := l.AnswerWhileDraining(nil, held1)
	if len(held) != 1 || held[0].Kind != readiness.KindRemediationFailed || held[0].Object != webDep {
		t.Fatalf("held %+v", held)
	}
	if a := l.Actions(); len(a) != 1 || a[0].Kind != Restore {
		t.Errorf("actions %+v", a)
	}

	// Next time, with the refusals: still listed, nothing applied.
	l = newLedger([]remediation.Observed{failedRecord(t)}, apply(scaleUp, webDep))
	if held := l.AnswerWhileDraining([]k4allv1alpha1.Finding{failedBefore, refused}, held1); len(held) != 1 || len(l.Actions()) != 0 {
		t.Errorf("held %+v, actions %+v", held, l.Actions())
	}

	// Another option approved: applied at once, the failed fix no longer listed.
	l = newLedger([]remediation.Observed{failedRecord(t)}, apply(scaleUp, webDep), apply(relax, webPDB))
	if held := l.AnswerWhileDraining([]k4allv1alpha1.Finding{failedBefore, refused}, held1); len(held) != 0 ||
		len(appliedBy(l)) != 1 || appliedBy(l)[0] != relax+" on PodDisruptionBudget shop/web" {
		t.Errorf("held %+v, applied %v", held, appliedBy(l))
	}

	// Accepted: not listed.
	l = newLedger([]remediation.Observed{failedRecord(t)}, apply(scaleUp, webDep), accept(scaleUp, webDep))
	if held := l.AnswerWhileDraining([]k4allv1alpha1.Finding{failedBefore, refused}, held1); len(held) != 0 || len(l.Actions()) != 0 {
		t.Errorf("held %+v, actions %+v", held, l.Actions())
	}
}

// RemediationFailedOnly keeps a node's failed fixes among its blockers.
func TestRemediationFailedOnly(t *testing.T) {
	got := RemediationFailedOnly([]k4allv1alpha1.Finding{{Kind: readiness.KindEvictionRefused}, {Kind: readiness.KindRemediationFailed}})
	if len(got) != 1 || got[0].Kind != readiness.KindRemediationFailed {
		t.Errorf("got %+v", got)
	}
}
