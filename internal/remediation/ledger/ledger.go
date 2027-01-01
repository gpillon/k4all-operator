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
	"slices"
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
	// ApprovedAt is when the approvals were last changed, zero when nobody
	// knows: an Accept lets no drain delete a pod that was made after it.
	ApprovedAt time.Time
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
	// failed apply no longer on its target is dropped (applied again),
	// unless its finding is answered otherwise (answeredOtherwise).
	Retry bool
	// RetryIDs are the records the retry-remediation annotation names: as
	// Retry, for those records only. An id that names no record retries
	// nothing.
	RetryIDs []string
	// Offered are a node's latest findings, with their options (the
	// readiness report, the node's blockers): a retry leaves a failed fix
	// whose finding an Accept answers, or that has another option
	// approved. nil: none known.
	Offered func(node string) []k4allv1alpha1.Finding
	// RetryRestores: a failed restore is tried again at each Decide, without
	// the retry annotation (the rollout).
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
// the retry-remediation annotation does the same for the records it names.
// Neither drops a failed apply whose finding is answered otherwise
// (answeredOtherwise). RetryRestores tries a failed restore again at every
// Decide after the one that found it failed, so that the failure shows.
// The restore annotation forces the restore of the records it names.
func (l *Ledger) progress() {
	keepFailed := l.answeredFailures()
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
		case (l.retried(r) || (l.in.RetryRestores && !failedNow)) && remediation.FailedRestore(r.RemediationRecordStatus) && !r.restoring:
			l.restore(r, false)
		case l.retried(r) && remediation.FailedApply(r.RemediationRecordStatus) && !r.OnTarget && !keepFailed[r.ID]:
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

// answeredFailures are the ids of the records a retry asks for whose apply
// failed and that are answered otherwise (answeredOtherwise): the retry
// keeps them. Decided on the records as read, before any is dropped.
func (l *Ledger) answeredFailures() map[string]bool {
	out := map[string]bool{}
	for _, r := range l.list {
		if l.retried(r) && remediation.FailedApply(r.RemediationRecordStatus) && l.answeredOtherwise(r) {
			out[r.ID] = true
		}
	}
	return out
}

// retried tells whether a retry asks for r: the retry annotation, or the
// retry-remediation annotation naming it.
func (l *Ledger) retried(r *record) bool {
	return l.in.Retry || slices.Contains(l.in.RetryIDs, r.ID)
}

// answeredOtherwise tells whether r, whose apply failed, is answered
// without it on its node: an Accept of any option of a finding that offers
// it (Input.Offered), or an Apply approval of another option of such a
// finding whose own apply has not failed; with no such finding known, an
// Accept of r itself, as failedUnanswered counts it. A retry keeps its
// record then: dropped, r would be chosen again, first in offer order,
// over the Accept and over the other option (#100).
func (l *Ledger) answeredOtherwise(r *record) bool {
	own := l.option(r)
	var offered []k4allv1alpha1.Finding
	if l.in.Offered != nil {
		offered = l.in.Offered(r.Node)
	}
	known := false
	for _, f := range offered {
		if !offers(f, own) {
			continue
		}
		known = true
		for _, o := range f.Remediations {
			entry := l.entry(o.Remediation)
			for _, ap := range l.in.Approvals {
				switch {
				case !answers(ap, o, r.Node, f.Kind):
				case l.accepts(ap, readiness.Finding{Finding: f}):
					return true
				case o.Remediation == own.Remediation && o.Target == own.Target:
				case entry.Changes() && o.Mode != k4allv1alpha1.RemediationModeOff &&
					l.failedFor(o.Remediation, o.Target, r.Node) == nil:
					return true
				}
			}
		}
	}
	if known {
		return false
	}
	for _, ap := range l.in.Approvals {
		if ap.Decision == k4allv1alpha1.ApprovalAccept && answers(ap, own, r.Node, "") {
			return true
		}
	}
	return false
}

// offers tells whether finding f offers option o.
func offers(f k4allv1alpha1.Finding, o k4allv1alpha1.RemediationOption) bool {
	for _, x := range f.Remediations {
		if x.Remediation == o.Remediation && x.Target == o.Target {
			return true
		}
	}
	return false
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
// due, or when the restore annotation still names it, else someone removed
// it: Superseded.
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
			case due || l.forced(r):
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

// InPlace names the changes made for node that stay on their targets:
// "<remediation> on <target>, ...". "" when there are none.
func (l *Ledger) InPlace(node string) string {
	var names []string
	for _, r := range l.list {
		if r.Node == node && !r.restoring && (r.fresh || r.OnTarget) {
			names = append(names, recordText(r))
		}
	}
	return strings.Join(names, ", ")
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
	// approval names, else, without an Accept, the first in mode auto that
	// allows it; an option whose apply failed for the node in this hop is
	// skipped.
	chosen *k4allv1alpha1.RemediationOption
	by     k4allv1alpha1.RemediationTrigger
	// An Accept of any of its options (accepts): the drain goes on without
	// a change.
	accepted bool
	// refused says why an approval that names one of its options and gives
	// no change does not count as its Accept. "" when there is none.
	refused string
	// failed are the options an Apply approval or a mode auto asks for
	// whose record failed its apply for the node in this hop, skipped. With
	// no option chosen and no Accept, the first holds the node with its
	// RemediationFailed finding.
	failed []failedOption
}

// failedOption is an option the answer skipped, and its record, Failed in
// its apply.
type failedOption struct {
	r *record
	o *k4allv1alpha1.RemediationOption
}

// answer is the answer to finding f of node: the approvals that name one
// of its options, for every node or this one, then the options in mode
// auto: an Apply wins over an Accept, and an Accept over auto. An approval
// of an option in mode off applies nothing. Ceph's health gate is accepted
// only for one node (node set). An option whose apply failed for node in
// this hop is not chosen again (failed): the retry annotation drops its
// record, so that the next answer chooses it again, and an Apply approval
// of another option chooses that one.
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
			case l.accepts(ap, f):
				a.accepted = true
			case ap.Decision == k4allv1alpha1.ApprovalAccept:
				a.refused = "the Accept of " + ap.Remediation + notForThis(ap, f)
			case entry != nil && entry.Action.Type == readiness.ActionAcknowledge:
				a.refused = "the approval of " + ap.Remediation + " needs decision: Accept"
			case a.chosen == nil && entry.Changes() && o.Mode != k4allv1alpha1.RemediationModeOff && !a.skipFailed(l, o, node):
				a.chosen, a.by = o, k4allv1alpha1.RemediationByApproval
			}
		}
	}
	if a.chosen != nil {
		return a
	}
	a.accepted = a.accepted || l.acceptedEarlier(f, node)
	for i := range f.Remediations {
		o := &f.Remediations[i]
		if e := l.entry(o.Remediation); e.Changes() && e.AutoAllowed && o.Mode == k4allv1alpha1.RemediationModeAuto &&
			!a.skipFailed(l, o, node) {
			// Accepted: go on without it. The loop runs all the same: an
			// option that failed counts as answered (a.failed).
			if a.accepted {
				continue
			}
			a.chosen, a.by = o, k4allv1alpha1.RemediationByAuto
			break
		}
	}
	return a
}

// accepts tells whether approval ap, which names an option of finding f,
// goes on without a change: an Accept; of acknowledge any decision, but on a
// finding that blocks the word Accept, as before a cluster patch: a decision
// left out reads as Apply, and says nothing about what is lost. What the drain
// loses for good (Finding.UID) has an Accept for that object alone: the one
// that the approval's uid names or, without it, one that was there when the
// approvals were last changed. A later one has the name alone in common with it.
func (l *Ledger) accepts(ap remediation.Approval, f readiness.Finding) bool {
	if ap.Decision != k4allv1alpha1.ApprovalAccept {
		e := l.entry(ap.Remediation)
		return e != nil && e.Action.Type == readiness.ActionAcknowledge && f.Severity != k4allv1alpha1.FindingBlocks
	}
	if ap.UID != "" && f.UID != "" {
		return ap.UID == f.UID
	}
	return l.in.ApprovedAt.IsZero() || !f.Created.After(l.in.ApprovedAt)
}

// notForThis says why Accept ap, which names the object of finding f, is not
// for it (accepts), and what makes it so: without a uid the same entry written
// again changes nothing. The addon of k4all v2.8.5 looks for "is older than
// this pod".
func notForThis(ap remediation.Approval, f readiness.Finding) string {
	const (
		again   = ": approve it again for this one"
		rewrite = ": remove that approval, then write it again for this one"
	)
	vm := f.Object.Kind == readiness.VirtualMachineInstanceGVK.Kind
	switch {
	case ap.UID != "" && vm:
		return " is for another VirtualMachineInstance, which had this name before" + again
	case ap.UID != "":
		return " is for another pod, which had this name before" + again
	case vm:
		return " is older than this pod and its VirtualMachineInstance" + rewrite
	}
	return " is older than this pod" + rewrite
}

// acceptedEarlier tells whether an Accept answers finding f of node through
// an option that f does not offer any more: vm-migrate-first goes when no
// node has room for the VM, and the Accept of it still says that the VM may
// shut down.
func (l *Ledger) acceptedEarlier(f readiness.Finding, node string) bool {
	for _, ap := range l.in.Approvals {
		e := l.entry(ap.Remediation)
		if ap.Decision != k4allv1alpha1.ApprovalAccept || e == nil || !slices.Contains(e.For, f.Kind) ||
			!answers(ap, k4allv1alpha1.RemediationOption{Remediation: ap.Remediation, Target: ap.Target}, node, f.Kind) ||
			!l.accepts(ap, f) {
			continue
		}
		for _, o := range f.Remediations {
			if o.Target == ap.Target {
				return true
			}
		}
	}
	return false
}

// skipFailed tells whether option o has a record for node in this hop
// whose apply failed, and notes it in a.failed (once).
func (a *answer) skipFailed(l *Ledger, o *k4allv1alpha1.RemediationOption, node string) bool {
	r := l.failedFor(o.Remediation, o.Target, node)
	if r == nil {
		return false
	}
	for _, x := range a.failed {
		if x.r == r {
			return true
		}
	}
	a.failed = append(a.failed, failedOption{r: r, o: o})
	return true
}

// failedFor is the record of remediation on target for node in this hop
// when its apply failed; nil otherwise.
func (l *Ledger) failedFor(id string, target k4allv1alpha1.ObjectRef, node string) *record {
	if r := l.byID[remediation.ID(id, target, node, l.in.Hop)]; r != nil && remediation.FailedApply(r.RemediationRecordStatus) {
		return r
	}
	return nil
}

// failedUnanswered holds node with the RemediationFailed finding of each
// record of node in this hop whose apply failed and that no finding
// answered in this Decide (not in w.seen), while the check may not show
// what it answered (mayHide) and an answer still asks for it: an Apply
// approval of it, for every node or this one, or the mode auto that
// applied it. A change on its target can make the finding it answered go:
// a budget short of a healthy pod, while a replica k4all added never gets
// ready, is no finding until the change is put back. Once it is back, the
// findings answer alone, as after a refused write: the finding back holds
// the node with the failed fix again, a finding gone (another fix took
// effect, or the cause went) holds nothing. Its ways out meanwhile: an
// Accept of it, the retry annotation, or withdrawing the approval.
func (l *Ledger) failedUnanswered(w *weighing, node string) {
	for _, r := range l.list {
		if r.Node != node || r.Hop != l.in.Hop || !remediation.FailedApply(r.RemediationRecordStatus) || w.seen[r.ID] ||
			!l.mayHide(r) {
			continue
		}
		o := l.option(r)
		asked, accepted := r.By == k4allv1alpha1.RemediationByAuto, false
		for _, ap := range l.in.Approvals {
			switch {
			case !answers(ap, o, node, ""):
			case ap.Decision == k4allv1alpha1.ApprovalAccept:
				accepted = true
			default:
				asked = true
			}
		}
		if !asked || accepted {
			continue
		}
		w.seen[r.ID] = true
		w.fail(failedFinding(r, readiness.Finding{Node: node}, o))
	}
}

// PutBackSettle is how long after k4all put back a change whose apply
// failed a check may still not show what the change answered: the
// target's controllers follow the change back (a ReplicaSet's pods, a
// budget's status).
const PutBackSettle = time.Minute

// mayHide tells whether this Decide's check may not show the finding that
// r, whose apply failed, answered: its change is on its target (the check
// ran before it is put back), or was put back less than PutBackSettle ago.
func (l *Ledger) mayHide(r *record) bool {
	return r.OnTarget || (!r.RestoreStarted.IsZero() && l.in.Now.Sub(r.RestoreStarted) < PutBackSettle)
}

// option is r's remediation as a finding's option, from the catalog: its
// default mode (auto when auto applied it), risk and summary.
func (l *Ledger) option(r *record) k4allv1alpha1.RemediationOption {
	o := k4allv1alpha1.RemediationOption{Remediation: r.Remediation, Target: r.Target,
		Mode: k4allv1alpha1.RemediationModeAsk, Risk: k4allv1alpha1.RemediationRiskNone}
	if e := l.entry(r.Remediation); e != nil {
		if e.DefaultMode != "" {
			o.Mode = e.DefaultMode
		}
		if e.Risk != "" {
			o.Risk = e.Risk
		}
		o.Summary = e.Summary
	}
	if r.By == k4allv1alpha1.RemediationByAuto {
		o.Mode = k4allv1alpha1.RemediationModeAuto
	}
	return o
}

// answers tells whether approval ap answers option o of a finding of kind
// on node. Of Ceph's health and of an etcd member that is away it must name the
// node: what was right for one reboot is not for the next.
func answers(ap remediation.Approval, o k4allv1alpha1.RemediationOption, node, kind string) bool {
	if ap.Remediation != o.Remediation || ap.Target != o.Target {
		return false
	}
	if kind == readiness.KindCephNotHealthy || kind == readiness.KindEtcdMemberAway {
		return ap.Node == node
	}
	return ap.Node == "" || ap.Node == node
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
// Accept answers it or a remediation is applied for it. A remediation
// whose apply failed for the node in this hop (a refused write, a primitive
// that failed, readyWhen not met in time) holds it with its
// RemediationFailed finding while an answer asks for it, whatever the
// check finds now, until an Accept, the retry annotation, or an Apply
// approval of another option of the finding. While something holds the
// node nothing new is applied for it; else the remediations its answers
// choose are applied (Apply actions) and their readyWhen awaited.
func (l *Ledger) Next(found []readiness.Finding, node string, holds func(readiness.Finding) bool) Next {
	w := &weighing{waits: true, seen: map[string]bool{}}
	for _, f := range found {
		a := l.answer(f, node)
		w.note(a)
		switch {
		case a.chosen != nil:
			w.remedy(l, f, a, node)
		case a.accepted:
		case len(a.failed) > 0:
			w.failOn(a, f)
		case !holds(f):
		case f.Severity == k4allv1alpha1.FindingDisrupts && allOff(f):
		default:
			if a.refused != "" {
				f.Message = CutBefore(f.Message, "; "+a.refused)
			}
			w.held = append(w.held, f)
			if f.Severity != k4allv1alpha1.FindingDisrupts && !l.hasAskFix(f) {
				w.waits = false
			}
		}
	}
	l.failedUnanswered(w, node)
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
	// The records whose RemediationFailed finding holds the node.
	failed map[string]bool
}

// note counts the options answer a skipped as failed: their records are
// answered by this finding (it holds the node with them, an Accept lets it
// go, or another option is chosen), not by failedUnanswered.
func (w *weighing) note(a answer) {
	for _, x := range a.failed {
		w.seen[x.r.ID] = true
	}
}

// fail holds the node with f, a RemediationFailed finding: it waits for
// no approval, but for an answer to a change that failed.
func (w *weighing) fail(f readiness.Finding) {
	w.held, w.waits = append(w.held, f), false
}

// failOn holds the node with the RemediationFailed finding of the first
// option answer a skipped as failed, for finding f: once per record (a
// budget has a finding for each of its pods on the node).
func (w *weighing) failOn(a answer, f readiness.Finding) {
	x := a.failed[0]
	if w.failed[x.r.ID] {
		return
	}
	if w.failed == nil {
		w.failed = map[string]bool{}
	}
	w.failed[x.r.ID] = true
	w.fail(failedFinding(x.r, f, *x.o))
}

// remedy counts finding f, whose answer a chooses a remediation: applied
// already, to apply, awaited, or failed (then it holds the node, unless an
// Accept answers it too; the answer skips a failed apply, so only a
// failed restore, which stops every node first, gets here).
func (w *weighing) remedy(l *Ledger, f readiness.Finding, a answer, node string) {
	r, state := l.forApply(*a.chosen, a.by, node)
	switch {
	case state == applied, state == applyFailed && a.accepted:
		return
	case state == applyFailed:
		w.fail(failedFinding(r, f, *a.chosen))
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
// It returns the RemediationFailed findings of the remediations whose
// apply failed for node in this hop, as Next holds a node with them: the
// node lists them first among its blockers while its drain goes on, up to
// its timeout (the drain's clock cannot stop without a status field of its
// own). Their ways out are Next's: an Accept, the retry annotation (which
// restarts the drain too), or an Apply approval of another option, applied
// at once.
func (l *Ledger) AnswerWhileDraining(blockers []k4allv1alpha1.Finding, node string) []k4allv1alpha1.Finding {
	w := &weighing{seen: map[string]bool{}}
	for _, b := range blockers {
		if b.Kind == readiness.KindRemediationFailed {
			continue // its record says again, below
		}
		f := readiness.Finding{Finding: b, Node: node}
		a := l.answer(f, node)
		w.note(a)
		switch {
		case a.chosen != nil:
			if r, state := l.forApply(*a.chosen, a.by, node); state == toApply {
				l.apply(r)
			}
		case a.accepted:
		case len(a.failed) > 0:
			w.failOn(a, f)
		}
	}
	l.failedUnanswered(w, node)
	out := make([]k4allv1alpha1.Finding, 0, len(w.held))
	for _, f := range w.held {
		out = append(out, f.Finding)
	}
	return out
}

// RemediationFailedOnly are the RemediationFailed findings of blockers.
func RemediationFailedOnly(blockers []k4allv1alpha1.Finding) []k4allv1alpha1.Finding {
	var out []k4allv1alpha1.Finding
	for _, b := range blockers {
		if b.Kind == readiness.KindRemediationFailed {
			out = append(out, b)
		}
	}
	return out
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
	return cutAt(msg, readiness.MaxMessage)
}

// CutBefore is Cut of msg and tail, where msg makes room for tail.
func CutBefore(msg, tail string) string {
	return Cut(cutAt(msg, max(readiness.MaxMessage-len([]rune(tail)), readiness.MaxMessage/3)) + tail)
}

func cutAt(msg string, n int) string {
	r := []rune(msg)
	if len(r) <= n {
		return msg
	}
	return string(r[:n-1]) + "…"
}
