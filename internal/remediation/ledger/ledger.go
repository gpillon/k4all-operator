// Package ledger decides the remediations of one drain operation, a
// ClusterUpgrade or the node-settings rollout: which answer (an approval of
// the operation, a mode of the ClusterConfig) lets a finding go, which
// change k4all applies before a node's cordon, and when it puts it back.
// It does no I/O: the controller reads the records from their targets
// (remediation.Rebuild) and their conditions from the readiness check, and
// runs the Apply and Restore actions. clusterupgrade.Decide and
// nodesettings.Decide keep one Ledger each per Decide.
//
// A record is per remediation, target, node and hop: k4all applies it before
// that node's cordon (or, answered while the node drains, at once), keeps it
// through the hop, and restores it once the node is done (restoreWhen). The
// next node waits until every record is Restored or Superseded. A node not
// yet cordoned gets its records back at once when the operation is halted
// (paused, stopped) or on another hop; the node in flight keeps them until
// it finishes its hop, or the restore annotation forces them back.
package ledger

import (
	"fmt"
	"sort"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/readiness"
	"github.com/gpillon/k4all-operator/internal/remediation"
)

// Nodes is where the operation's nodes stand, for their records.
type Nodes interface {
	// Has tells whether node is in the cluster: the records of a node that
	// is gone are kept, unless the operation lets them go (Input.Gone).
	Has(node string) bool
	// InFlight tells whether the operation has node in its hop or step
	// (cordoned for it): it keeps its records until it is done.
	InFlight(node string) bool
	// Done tells whether node is done with hop: a record's restore waits
	// for it, and restoreWhen reads it as node.done.
	Done(node, hop string) bool
}

// Input is what the records' decisions depend on.
type Input struct {
	// Catalog is the remediation catalog of the readiness rules; nil when
	// they do not load: nothing is applied, records are still put back.
	Catalog *readiness.RuleSet
	// Records are the operation's records, rebuilt from their targets and
	// the previous status, with what their conditions say now.
	Records []remediation.Observed
	// Approvals are the answers bound to this operation (its release, its
	// settings hash).
	Approvals []remediation.Approval
	// Hop is the operation's current hop, the hop of what it applies now;
	// "" when it has none to run.
	Hop string
	// Halted: no node starts soon (paused, stopped, waiting for another
	// operation): the records of a node not in flight go back at once.
	Halted bool
	// Gone: the records of a node no longer in the cluster go back at once
	// (the rollout); else they are kept until the restore annotation (a
	// ClusterUpgrade's node may come back to finish its hop).
	Gone  bool
	Nodes Nodes
	Now   time.Time
	// Retry is the retry annotation: a failed restore is tried again, a
	// failed apply no longer on its target is dropped (applied again).
	Retry bool
	// RetryRestores: a failed restore is tried again at each Decide, for an
	// operation without a retry annotation (the rollout).
	RetryRestores bool
	// Restore is the restore annotation: a record id, or "all", to put back
	// now whatever restoreWhen says; "" when not set.
	Restore string
}

// ActionKind is what the controller does to a record's target.
type ActionKind string

const (
	// Apply writes Record's remediation on its target, with the record,
	// for Node's drain.
	Apply ActionKind = "Apply"
	// Restore puts back what Record changed on its target (compare and
	// restore) and removes the record.
	Restore ActionKind = "Restore"
)

// Action is one change to a record's target. Record is as the status has
// it after this Decide.
type Action struct {
	Kind   ActionKind
	Node   string
	Record k4allv1alpha1.RemediationRecordStatus
}

// Ledger is the records of one Decide, and what it does to them.
type Ledger struct {
	in      Input
	list    []*record
	byID    map[string]*record
	actions []Action
}

// record is one record and what this Decide did with it.
type record struct {
	remediation.Observed
	// Applied, or put back (restoring), in this Decide.
	fresh, restoring bool
	// Its node is done with its hop and it waits for restoreWhen.
	owed bool
	// was is the record as this Decide read it.
	was k4allv1alpha1.RemediationRecordStatus
}

// applyState is where the record a finding's answer needs stands.
type applyState int

const (
	toApply applyState = iota
	applying
	applied
	applyFailed
)

// New is the ledger of this Decide: each record moved on by what its
// conditions say (progress), and the changes that are due put back
// (settle).
func New(in Input) *Ledger {
	l := &Ledger{in: in, byID: map[string]*record{}}
	for _, o := range in.Records {
		r := &record{Observed: o, was: o.RemediationRecordStatus}
		l.list = append(l.list, r)
		l.byID[o.ID] = r
	}
	l.progress()
	l.settle()
	return l
}

// Actions are the Apply and Restore actions of this Decide, in order.
func (l *Ledger) Actions() []Action { return l.actions }

// InFlight tells whether the operation has node in its hop or step.
func (l *Ledger) InFlight(node string) bool { return l.in.Nodes.InFlight(node) }

func (l *Ledger) entry(id string) *readiness.Remediation {
	if l.in.Catalog == nil {
		return nil
	}
	return l.in.Catalog.Remediation(id)
}

// timeout is how long a record may take to be ready, or restored.
func (l *Ledger) timeout(r *record) time.Duration {
	if e := l.entry(r.Remediation); e != nil {
		return time.Duration(e.ReadyTimeout()) * time.Minute
	}
	return readiness.DefaultReadyTimeoutMinutes * time.Minute
}

func (l *Ledger) doneWith(r *record) bool {
	return l.in.Nodes.Done(r.Node, r.Hop)
}

// restore puts r back: cleanup is the restore of a change whose apply
// failed (r stays Failed).
func (l *Ledger) restore(r *record, cleanup bool) {
	if !cleanup {
		r.Phase = k4allv1alpha1.RemediationRestoring
		r.Message = "putting back what k4all set"
	}
	r.restoring = true
	l.actions = append(l.actions, Action{Kind: Restore, Node: r.Node, Record: r.RemediationRecordStatus})
}

// apply writes r, a new record of this Decide.
func (l *Ledger) apply(r *record) {
	at := metav1.NewTime(l.in.Now.UTC().Truncate(time.Second))
	r.AppliedAt, r.Phase, r.Message, r.fresh = &at, k4allv1alpha1.RemediationApplying, "applying", true
	if old, ok := l.byID[r.ID]; ok {
		*old = *r
	} else {
		l.list = append(l.list, r)
		l.byID[r.ID] = r
	}
	l.actions = append(l.actions, Action{Kind: Apply, Node: r.Node, Record: r.RemediationRecordStatus})
}

func (l *Ledger) failApply(r *record, why string) {
	r.Phase, r.Message = k4allv1alpha1.RemediationFailed, Cut(remediation.ApplyFailedPrefix+why)
	if r.OnTarget {
		l.restore(r, true)
	}
}

// progress moves each record on by what its conditions say: an applied
// change is ready, failed (put back, its node held) or late; a restored one
// is done, or late (the restore failed). The retry annotation tries again a
// failed restore, and drops a failed apply, so that it is applied again;
// RetryRestores tries a failed restore again at every Decide after the one
// that found it failed, so that the failure shows. The restore annotation
// forces the restore of the records it names.
func (l *Ledger) progress() {
	kept := l.list[:0]
	for _, r := range l.list {
		failedNow := false
		switch {
		case r.Phase == k4allv1alpha1.RemediationApplying && r.OnTarget:
			late := r.AppliedAt != nil && l.in.Now.Sub(r.AppliedAt.Time) > l.timeout(r)
			switch {
			case r.Failure != "":
				l.failApply(r, r.Failure)
			case r.Ready:
				r.Phase = k4allv1alpha1.RemediationApplied
			case late:
				l.failApply(r, fmt.Sprintf("not ready after %d minutes (readyWhen: %s)", int(l.timeout(r)/time.Minute), l.readyWhen(r)))
			}
		case r.Phase == k4allv1alpha1.RemediationRestoring:
			switch {
			case r.Restored:
				r.Phase, r.Message = k4allv1alpha1.RemediationRestored, "put back"
			case !r.RestoreStarted.IsZero() && l.in.Now.Sub(r.RestoreStarted) > l.timeout(r):
				failedNow = true
				r.Phase = k4allv1alpha1.RemediationFailed
				r.Message = Cut(fmt.Sprintf("%snot back after %d minutes (restoredWhen: %s)",
					remediation.RestoreFailedPrefix, int(l.timeout(r)/time.Minute), l.restoredWhen(r)))
			}
		case remediation.FailedApply(r.RemediationRecordStatus) && r.OnTarget:
			l.restore(r, true)
		}
		switch {
		case (l.in.Retry || (l.in.RetryRestores && !failedNow)) && remediation.FailedRestore(r.RemediationRecordStatus) && !r.restoring:
			l.restore(r, false)
		case l.in.Retry && remediation.FailedApply(r.RemediationRecordStatus) && !r.OnTarget:
			delete(l.byID, r.ID)
			continue
		}
		if l.forced(r) && !r.restoring && (r.OnTarget || remediation.FailedRestore(r.RemediationRecordStatus)) {
			l.restore(r, false)
		}
		kept = append(kept, r)
	}
	l.list = kept
}

// forced tells whether the restore annotation names r.
func (l *Ledger) forced(r *record) bool {
	return l.in.Restore != "" && (l.in.Restore == k4allv1alpha1.ClusterUpgradeRestoreAll || l.in.Restore == r.ID)
}

func (l *Ledger) readyWhen(r *record) string {
	if e := l.entry(r.Remediation); e != nil && e.ReadyWhenCond != nil {
		return e.ReadyWhenCond.String()
	}
	return "the change in effect"
}

func (l *Ledger) restoredWhen(r *record) string {
	if e := l.entry(r.Remediation); e != nil && e.RestoredWhenCond != nil {
		return e.RestoredWhenCond.String()
	}
	return "the change put back"
}

// settle puts back the changes that are due: those of a node done with the
// record's hop, once restoreWhen holds; those of a node not in flight when
// the operation is halted, or on another hop. The node in flight keeps its
// own, and so does a node that is gone (until the restore annotation),
// unless Input.Gone lets them go. A record no longer on its target is put
// back already (the restore ran, its status was not written) when it was
// due, else someone removed it: Superseded.
func (l *Ledger) settle() {
	for _, r := range l.list {
		if r.fresh || r.restoring || (r.Phase != k4allv1alpha1.RemediationApplying && r.Phase != k4allv1alpha1.RemediationApplied) {
			continue
		}
		exists := l.in.Nodes.Has(r.Node)
		atOnce := l.in.Halted || (l.in.Hop != "" && r.Hop != l.in.Hop) || (!exists && l.in.Gone)
		due := (exists || l.in.Gone) && !l.in.Nodes.InFlight(r.Node) && (l.doneWith(r) || atOnce)
		if !r.OnTarget {
			switch {
			case r.TargetGone:
				r.Phase, r.Message = k4allv1alpha1.RemediationSuperseded, RefName(r.Target)+" is gone"
			case due:
				l.restore(r, false)
			default:
				r.Phase = k4allv1alpha1.RemediationSuperseded
				r.Message = "the record is no longer on " + RefName(r.Target) + ": someone removed it, k4all put nothing back"
			}
			continue
		}
		switch {
		case !due:
		case l.doneWith(r) && !atOnce && !r.RestoreWhen:
			r.owed = true
		default:
			l.restore(r, false)
		}
	}
}

// Gate says why the next node does not start: a restore failed (nothing
// new starts until it is back), or k4all is putting back what it changed
// for a node done with its hop. "" when nothing holds it.
func (l *Ledger) Gate() string {
	var failed, back []string
	for _, r := range l.list {
		switch {
		case remediation.FailedRestore(r.RemediationRecordStatus):
			failed = append(failed, r.Node+": "+recordText(r))
		case r.Phase == k4allv1alpha1.RemediationRestoring || r.owed:
			back = append(back, recordText(r)+" for "+r.Node)
		}
	}
	switch {
	case len(failed) > 0 && l.in.RetryRestores:
		return "k4all could not put back what it changed (" + strings.Join(failed, "; ") +
			"): it tries again, and no node starts until it is back"
	case len(failed) > 0:
		return "k4all could not put back what it changed (" + strings.Join(failed, "; ") +
			"): no node starts until the retry or restore annotation"
	case len(back) > 0:
		return "putting back what k4all changed: " + strings.Join(back, "; ")
	}
	return ""
}

// RestoringMessage is the message of a node whose records k4all puts back.
const RestoringMessage = "k4all is putting back what it changed for its drain"

// Owed is a record that holds its node after its hop: k4all puts it back,
// or could not.
type Owed struct {
	Node string
	// Failed: its restore failed; Message says what k4all could not put
	// back and why.
	Failed  bool
	Message string
}

// Owed are the records k4all puts back, or failed to, in the order they
// were applied.
func (l *Ledger) Owed() []Owed {
	var out []Owed
	for _, r := range l.list {
		switch {
		case remediation.FailedRestore(r.RemediationRecordStatus):
			out = append(out, Owed{Node: r.Node, Failed: true, Message: "k4all could not put back " + recordText(r) + ": " +
				strings.TrimPrefix(r.Message, remediation.RestoreFailedPrefix)})
		case r.Phase == k4allv1alpha1.RemediationRestoring || r.owed:
			out = append(out, Owed{Node: r.Node, Message: RestoringMessage})
		}
	}
	return out
}

// Status is the records as the status lists them, in the order they were
// applied. ended: the operation is over (Succeeded, stopped, rolled out):
// the records done go (Restored, Superseded, a failed apply no longer on
// its target), but only once a status has shown them so: a record that
// ends in this Decide stays with its final phase until the next one, so
// that its Event is recorded (the controller announces what changed
// between two statuses).
func (l *Ledger) Status(ended bool) []k4allv1alpha1.RemediationRecordStatus {
	var out []k4allv1alpha1.RemediationRecordStatus
	over := func(rec k4allv1alpha1.RemediationRecordStatus, onTarget bool) bool {
		return remediation.Done(rec.Phase) || (remediation.FailedApply(rec) && !onTarget)
	}
	for _, r := range l.list {
		if ended && over(r.RemediationRecordStatus, r.OnTarget) && over(r.was, r.OnTarget) && r.was.Phase == r.Phase {
			continue
		}
		out = append(out, r.RemediationRecordStatus)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].AppliedAt, out[j].AppliedAt
		switch {
		case a == nil || b == nil:
			return a != nil && b == nil
		case !a.Equal(b):
			return a.Before(b)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// answer is how the approvals and modes answer a finding of a node.
type answer struct {
	// The option to apply: the first, in offer order, that an Apply
	// approval names, else the first in mode auto that allows it.
	chosen *k4allv1alpha1.RemediationOption
	by     k4allv1alpha1.RemediationTrigger
	// An Accept of any of its options (any answer of acknowledge): the
	// drain goes on without a change.
	accepted bool
}

// answer is the answer to finding f of node: the approvals that name one
// of its options, for every node or this one, then the options in mode
// auto. An approval of an option in mode off applies nothing. Ceph's
// health gate is accepted only for one node (node set).
func (l *Ledger) answer(f readiness.Finding, node string) answer {
	var a answer
	for i := range f.Remediations {
		o := &f.Remediations[i]
		entry := l.entry(o.Remediation)
		for _, ap := range l.in.Approvals {
			if !answers(ap, *o, node, f.Kind) {
				continue
			}
			switch {
			case entry != nil && entry.Action.Type == readiness.ActionAcknowledge:
				a.accepted = true
			case ap.Decision == k4allv1alpha1.ApprovalAccept:
				a.accepted = true
			case a.chosen == nil && entry.Changes() && o.Mode != k4allv1alpha1.RemediationModeOff:
				a.chosen, a.by = o, k4allv1alpha1.RemediationByApproval
			}
		}
	}
	if a.chosen != nil {
		return a
	}
	for i := range f.Remediations {
		o := &f.Remediations[i]
		if e := l.entry(o.Remediation); e.Changes() && e.AutoAllowed && o.Mode == k4allv1alpha1.RemediationModeAuto {
			a.chosen, a.by = o, k4allv1alpha1.RemediationByAuto
			break
		}
	}
	return a
}

// answers tells whether approval ap answers option o of a finding of kind
// on node.
func answers(ap remediation.Approval, o k4allv1alpha1.RemediationOption, node, kind string) bool {
	if ap.Remediation != o.Remediation || ap.Target != o.Target {
		return false
	}
	if kind == readiness.KindCephNotHealthy {
		return ap.Node == node
	}
	return ap.Node == "" || ap.Node == node
}

// Accepted tells whether an approval of the operation answers option o of
// a finding of kind on node (an Accept of acknowledge, for a pod that
// declares no controller).
func (l *Ledger) Accepted(o k4allv1alpha1.RemediationOption, node, kind string) bool {
	for _, ap := range l.in.Approvals {
		if answers(ap, o, node, kind) {
			return true
		}
	}
	return false
}

// forApply is the record option needs on node in this hop, and where it
// stands. A record done (put back at a pause or stop) is applied again.
func (l *Ledger) forApply(o k4allv1alpha1.RemediationOption, by k4allv1alpha1.RemediationTrigger, node string) (*record, applyState) {
	id := remediation.ID(o.Remediation, o.Target, node, l.in.Hop)
	r := l.byID[id]
	switch {
	case r == nil || remediation.Done(r.Phase):
		return &record{Observed: remediation.Observed{RemediationRecordStatus: k4allv1alpha1.RemediationRecordStatus{
			ID: id, Remediation: o.Remediation, Target: o.Target, Node: node, Hop: l.in.Hop, By: by}}}, toApply
	case r.Phase == k4allv1alpha1.RemediationApplied:
		return r, applied
	case r.Phase == k4allv1alpha1.RemediationFailed:
		return r, applyFailed
	}
	return r, applying
}

// hasAskFix tells whether a finding has a change a person may approve: an
// option in mode ask that changes something.
func (l *Ledger) hasAskFix(f readiness.Finding) bool {
	for _, o := range f.Remediations {
		if o.Mode == k4allv1alpha1.RemediationModeAsk && l.entry(o.Remediation).Changes() {
			return true
		}
	}
	return false
}

// allOff tells whether every option of f is in mode off: report only, a
// finding that disrupts does not wait for an answer.
func allOff(f readiness.Finding) bool {
	for _, o := range f.Remediations {
		if o.Mode != k4allv1alpha1.RemediationModeOff {
			return false
		}
	}
	return len(f.Remediations) > 0
}

// failedFinding is the RemediationFailed finding (Blocks) of a record whose
// apply failed, about the target, with its option: an Accept of it lets
// the node go without it, the retry annotation applies it again.
func failedFinding(r *record, f readiness.Finding, o k4allv1alpha1.RemediationOption) readiness.Finding {
	why := strings.TrimPrefix(r.Message, remediation.ApplyFailedPrefix)
	return readiness.Finding{Finding: k4allv1alpha1.Finding{Severity: k4allv1alpha1.FindingBlocks, Kind: readiness.KindRemediationFailed,
		Object: o.Target, Message: Cut(o.Remediation + " failed: " + why), Remediations: []k4allv1alpha1.RemediationOption{o}},
		Node: f.Node, Pods: f.Pods}
}

// Next is what the findings of the next node come to before its cordon,
// once answered.
type Next struct {
	// Held are the findings that still hold it; Waits that every one of
	// them waits for an answer (a change in mode ask to approve, or a
	// finding that disrupts).
	Held  []readiness.Finding
	Waits bool
	// Remediations are the records applied for it in this Decide or
	// awaited ("<remediation> on <target>"), and Remedied the findings they
	// answer (at most readiness.MaxFindings): it waits for them, Remediating.
	Remediations []string
	Remedied     []k4allv1alpha1.Finding
}

// Next answers each finding that may hold node before its cordon (found:
// readiness.Result.Holding with every Disrupts finding); holds says
// whether one holds it unanswered. A finding that holds it does unless an
// Accept answers it or a remediation is applied for it. While something
// holds the node nothing new is applied for it; else the remediations its
// answers choose are applied (Apply actions) and their readyWhen awaited.
func (l *Ledger) Next(found []readiness.Finding, node string, holds func(readiness.Finding) bool) Next {
	w := &weighing{waits: true, seen: map[string]bool{}}
	for _, f := range found {
		a := l.answer(f, node)
		switch {
		case a.chosen != nil:
			w.remedy(l, f, a, node)
		case a.accepted, !holds(f):
		case f.Severity == k4allv1alpha1.FindingDisrupts && allOff(f):
		default:
			w.held = append(w.held, f)
			if f.Severity != k4allv1alpha1.FindingDisrupts && !l.hasAskFix(f) {
				w.waits = false
			}
		}
	}
	// A change applied for the node that its findings no longer name (it
	// took effect) is still awaited.
	for _, r := range l.list {
		if r.Node == node && r.Hop == l.in.Hop && r.Phase == k4allv1alpha1.RemediationApplying && !w.seen[r.ID] {
			w.seen[r.ID] = true
			w.pending = append(w.pending, r)
		}
	}
	if len(w.held) > 0 {
		return Next{Held: w.held, Waits: w.waits}
	}
	var nx Next
	for _, r := range w.want {
		l.apply(r)
		nx.Remediations = append(nx.Remediations, recordText(r))
	}
	for _, r := range w.pending {
		nx.Remediations = append(nx.Remediations, recordText(r))
	}
	if len(nx.Remediations) == 0 {
		return Next{}
	}
	nx.Remedied = w.remedied
	if len(nx.Remedied) > readiness.MaxFindings {
		nx.Remedied = nx.Remedied[:readiness.MaxFindings]
	}
	return nx
}

// weighing is what the findings of the next node come to, once answered:
// those that still hold it (all of them waiting for an answer, or not), the
// records to apply for it and those applied and awaited, and the findings
// they answer.
type weighing struct {
	held          []readiness.Finding
	waits         bool
	want, pending []*record
	remedied      []k4allv1alpha1.Finding
	seen          map[string]bool
}

// remedy counts finding f, whose answer a chooses a remediation: applied
// already, to apply, awaited, or failed (then it holds the node, unless an
// Accept answers it too).
func (w *weighing) remedy(l *Ledger, f readiness.Finding, a answer, node string) {
	r, state := l.forApply(*a.chosen, a.by, node)
	switch {
	case state == applied, state == applyFailed && a.accepted:
		return
	case state == applyFailed:
		w.held, w.waits = append(w.held, failedFinding(r, f, *a.chosen)), false
		return
	case w.seen[r.ID]:
	case state == toApply:
		w.want = append(w.want, r)
	default:
		w.pending = append(w.pending, r)
	}
	w.seen[r.ID] = true
	w.remedied = append(w.remedied, f.Finding)
}

// AnswerWhileDraining applies at once the remediations the answers choose
// for blockers, those of node while it drains (refused evictions, with the
// options of the node's findings): an approval given then, or a mode auto.
func (l *Ledger) AnswerWhileDraining(blockers []k4allv1alpha1.Finding, node string) {
	for _, b := range blockers {
		a := l.answer(readiness.Finding{Finding: b, Node: node}, node)
		if a.chosen == nil {
			continue
		}
		if r, state := l.forApply(*a.chosen, a.by, node); state == toApply {
			l.apply(r)
		}
	}
}

// recordText names a record in messages: "<remediation> on <target>".
func recordText(r *record) string {
	return RecordText(r.RemediationRecordStatus)
}

// RecordText names a record in messages: "<remediation> on <target>".
func RecordText(r k4allv1alpha1.RemediationRecordStatus) string {
	return r.Remediation + " on " + RefName(r.Target)
}

// RefName names an object in messages: "<kind> <namespace>/<name>".
func RefName(ref k4allv1alpha1.ObjectRef) string {
	name := ref.Name
	if ref.Namespace != "" {
		name = ref.Namespace + "/" + name
	}
	return ref.Kind + " " + name
}

// Cut keeps a status message within readiness.MaxMessage characters.
func Cut(msg string) string {
	r := []rune(msg)
	if len(r) <= readiness.MaxMessage {
		return msg
	}
	return string(r[:readiness.MaxMessage-1]) + "…"
}
