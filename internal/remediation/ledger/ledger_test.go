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

// #100: Retry on one failed-fix card retried every failed fix of the node,
// and an Accept or another option approved lost to it.

var apiDep = k4allv1alpha1.ObjectRef{Group: "apps", Kind: "Deployment", Namespace: "shop", Name: "api"}

// failedOn is the record of remediation id on target for held1, Failed in
// its apply and put back.
func failedOn(id string, target k4allv1alpha1.ObjectRef) remediation.Observed {
	at := metav1.NewTime(at0.Add(-20 * time.Minute))
	return remediation.Observed{RemediationRecordStatus: k4allv1alpha1.RemediationRecordStatus{
		ID: remediation.ID(id, target, held1, theHop), Remediation: id, Target: target, Node: held1, Hop: theHop,
		By: k4allv1alpha1.RemediationByApproval, Phase: k4allv1alpha1.RemediationFailed, AppliedAt: &at,
		Message: remediation.ApplyFailedPrefix + "not ready after 10 minutes"}}
}

// apiNeverAllows is the finding of a second budget, on api, with its
// scale-up only.
func apiNeverAllows() readiness.Finding {
	f := neverAllows()
	f.Object = k4allv1alpha1.ObjectRef{Group: "policy", Kind: "PodDisruptionBudget", Namespace: "shop", Name: "api"}
	f.Remediations = []k4allv1alpha1.RemediationOption{offer(scaleUp, apiDep)}
	f.Pods = []string{"shop/api-1"}
	return f
}

// offered is the node's findings as the readiness report lists them.
func offered(found ...readiness.Finding) func(string) []k4allv1alpha1.Finding {
	return func(node string) []k4allv1alpha1.Finding {
		var out []k4allv1alpha1.Finding
		for _, f := range found {
			if f.Node == node {
				out = append(out, f.Finding)
			}
		}
		return out
	}
}

// A retry of one record (the retry-remediation annotation) retries that
// fix, and only that one: the other failed fix still holds the node, and
// nothing is applied while it does. Once it is answered (an Accept), the
// retried fix is applied again; the other is not.
func TestARetryOfOneRecordRetriesItOnly(t *testing.T) {
	found := []readiness.Finding{neverAllows(), apiNeverAllows()}
	in := Input{Catalog: catalog(t), Records: []remediation.Observed{failedOn(scaleUp, webDep), failedOn(scaleUp, apiDep)},
		Approvals: []remediation.Approval{apply(scaleUp, webDep), apply(scaleUp, apiDep)}, Hop: theHop, Nodes: nodes{}, Now: at0,
		RetryIDs: []string{remediation.ID(scaleUp, webDep, held1, theHop)}, Offered: offered(found...)}
	l := New(in)
	nx := l.Next(found, held1, blocks)
	if len(nx.Held) != 1 || nx.Held[0].Kind != readiness.KindRemediationFailed || nx.Held[0].Object != apiDep {
		t.Errorf("held %+v, want api's failed scale-up only", nx.Held)
	}
	st := l.Status(false)
	if len(st) != 1 || st[0].Target != apiDep || !remediation.FailedApply(st[0]) {
		t.Fatalf("records %+v, want api's failed record only", st)
	}

	in.Records, in.RetryIDs = []remediation.Observed{{RemediationRecordStatus: st[0]}}, nil
	in.Approvals = append(in.Approvals, accept(scaleUp, apiDep))
	l = New(in)
	l.Next(found, held1, blocks)
	if got := appliedBy(l); len(got) != 1 || got[0] != scaleUp+" on Deployment shop/web" {
		t.Errorf("applied %v, want the scale-up of web only", got)
	}
}

// An id that names no record retries nothing: never every record.
func TestARetryOfAnUnknownRecordRetriesNothing(t *testing.T) {
	l := New(Input{Catalog: catalog(t), Records: []remediation.Observed{failedRecord(t)},
		Approvals: []remediation.Approval{apply(scaleUp, webDep)}, Hop: theHop, Nodes: nodes{}, Now: at0,
		RetryIDs: []string{"rm-0000000000", "2026-12-07T10:00:00.000Z"}})
	expectFailedHold(t, l.Next([]readiness.Finding{neverAllows()}, held1, blocks))
	if len(l.Actions()) != 0 {
		t.Errorf("actions %+v", l.Actions())
	}
}

// A retry, of the upgrade or of that record, leaves a failed fix an Accept
// answers for its node: the node goes on without it. The Accept of the
// failed fix's card, and an Accept of the finding (acknowledge or another
// option), next to the standing Apply approval of the fix for every node.
func TestARetryLeavesAnAcceptedFix(t *testing.T) {
	webID := remediation.ID(scaleUp, webDep, held1, theHop)
	for name, accepted := range map[string]remediation.Approval{
		"the fix accepted":           accept(scaleUp, webDep),
		"another option accepted":    accept(relax, webPDB),
		"accepted for every node":    {Remediation: scaleUp, Target: webDep, Decision: k4allv1alpha1.ApprovalAccept},
		"the fix accepted (retried)": accept(scaleUp, webDep),
	} {
		t.Run(name, func(t *testing.T) {
			in := Input{Catalog: catalog(t), Records: []remediation.Observed{failedRecord(t)},
				Approvals: []remediation.Approval{apply(scaleUp, webDep), accepted}, Hop: theHop, Nodes: nodes{}, Now: at0,
				Offered: offered(neverAllows()), Retry: true}
			if strings.HasSuffix(name, "(retried)") {
				in.Retry, in.RetryIDs = false, []string{webID}
			}
			l := New(in)
			if nx := l.Next([]readiness.Finding{neverAllows()}, held1, blocks); len(nx.Held) != 0 || len(nx.Remediations) != 0 {
				t.Errorf("next %+v, want the node let go", nx)
			}
			if got := appliedBy(l); len(got) != 0 {
				t.Errorf("applied %v, want nothing", got)
			}
		})
	}
}

// A retry leaves a failed fix whose finding has another option approved
// for its node: that option goes on, the failed one is not applied again
// (it is first in offer order).
func TestARetryLeavesAFixWithAnotherOptionApproved(t *testing.T) {
	for name, retry := range map[string]func(*Input){
		"the upgrade's retry": func(in *Input) { in.Retry = true },
		"that record's retry": func(in *Input) { in.RetryIDs = []string{remediation.ID(scaleUp, webDep, held1, theHop)} },
	} {
		t.Run(name, func(t *testing.T) {
			in := Input{Catalog: catalog(t), Records: []remediation.Observed{failedRecord(t)},
				Approvals: []remediation.Approval{apply(scaleUp, webDep), apply(relax, webPDB)}, Hop: theHop, Nodes: nodes{},
				Now: at0, Offered: offered(neverAllows())}
			retry(&in)
			l := New(in)
			l.Next([]readiness.Finding{neverAllows()}, held1, blocks)
			if got := appliedBy(l); len(got) != 1 || got[0] != relax+" on PodDisruptionBudget shop/web" {
				t.Errorf("applied %v, want the relax", got)
			}
			if st := l.Status(false); len(st) != 2 || !remediation.FailedApply(st[0]) {
				t.Errorf("records %+v, want the failed scale-up kept", st)
			}
		})
	}
}

// Both options failed: the retry tries them again, the first in offer
// order first, as before.
func TestARetryOfTwoFailedOptions(t *testing.T) {
	l := New(Input{Catalog: catalog(t), Records: []remediation.Observed{failedOn(scaleUp, webDep), failedOn(relax, webPDB)},
		Approvals: []remediation.Approval{apply(scaleUp, webDep), apply(relax, webPDB)}, Hop: theHop, Nodes: nodes{},
		Now: at0, Offered: offered(neverAllows()), Retry: true})
	l.Next([]readiness.Finding{neverAllows()}, held1, blocks)
	if got := appliedBy(l); len(got) != 1 || got[0] != scaleUp+" on Deployment shop/web" {
		t.Errorf("applied %v, want the scale-up", got)
	}
}

// k4all-operator#102: the restore annotation put a change back while its
// node drains, and the status was not written: the annotation is still there
// and the record is not. It is k4all's own put-back, and the fix is not
// applied again in the same Decide.
func TestAForcedPutBackWhoseStatusWasLost(t *testing.T) {
	r := scaled(k4allv1alpha1.RemediationByApproval)
	r.Phase, r.OnTarget = k4allv1alpha1.RemediationApplied, false
	l := New(Input{Catalog: catalog(t), Records: []remediation.Observed{r}, Approvals: []remediation.Approval{apply(scaleUp, webDep)},
		Hop: theHop, Nodes: nodes{inFlight: map[string]bool{held1: true}}, Now: at0, Restore: r.ID})
	l.AnswerWhileDraining([]k4allv1alpha1.Finding{neverAllows().Finding}, held1)
	if got := appliedBy(l); len(got) != 0 {
		t.Errorf("applied %v", got)
	}
	if st := l.Status(false); len(st) != 1 || st[0].Phase != k4allv1alpha1.RemediationRestoring {
		t.Errorf("records %+v, want the put-back gone on with", st)
	}
}

// The message of a fix that failed and that the API server does not let k4all
// put back: what failed, what is refused and what a person can do, whole in
// the finding too, and the same at every reconcile.
func TestNotPutBackMessage(t *testing.T) {
	rec := failedRecord(t).RemediationRecordStatus
	why := `deployments.apps "web" is forbidden: ` + strings.Repeat("User k4all-operator cannot patch it, ", 10)
	rec.Message = NotPutBackMessage(rec, why)
	if !remediation.NotPutBack(rec) || NotPutBackMessage(rec, why) != rec.Message {
		t.Errorf("message %q, then %q", rec.Message, NotPutBackMessage(rec, why))
	}
	const wayOut = "or Accept the fix"
	for _, part := range []string{"apply failed: not ready after 10 minutes", `not put back: deployments.apps "web" is forbidden`, wayOut} {
		if !strings.Contains(rec.Message, part) {
			t.Errorf("message %q without %q", rec.Message, part)
		}
	}
	l := newLedger(t, []remediation.Observed{{RemediationRecordStatus: rec, OnTarget: true}}, false, apply(scaleUp, webDep))
	nx := l.Next(nil, held1, blocks)
	if len(nx.Held) != 1 || !strings.HasSuffix(nx.Held[0].Message, wayOut) {
		t.Errorf("held %+v", nx.Held)
	}
}
