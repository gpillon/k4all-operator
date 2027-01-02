package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/readiness"
	"github.com/gpillon/k4all-operator/internal/remediation"
	"github.com/gpillon/k4all-operator/internal/remediation/ledger"
)

// The remediations of an operation (the ClusterUpgrade, the node-settings
// rollout), on the controller's side: read the records from their targets,
// say what their conditions say on the readiness check's facts, run
// Decide's apply and restore actions, and record their Events. Decide
// decides (internal/remediation/ledger).

// remediationEventAction is the action of the remediations' Events.
const remediationEventAction = "Remediate"

// remediator reads, observes and runs the records of one operation for one
// reconcile.
type remediator struct {
	act     remediation.Actuator
	catalog *readiness.RuleSet
	now     time.Time
	// done tells whether node is done with a record's hop (the operation's
	// own NodeDone): restoreWhen reads it as node.done.
	done func(node, hop string) bool
	// started is the reconciler's, kept across reconciles: when each record
	// being restored was put back, its restoredWhen awaited from then
	// (after a restart, from the first reconcile that sees it). Not nil.
	started map[string]metav1.Time
}

// read is the operation's status records (previous) rebuilt from the records
// on the targets whose hop is the operation's (mine), and whether the
// targets of the records not on them are gone; others are the records of
// the other operation found on their targets.
func (m remediator) read(ctx context.Context, previous []k4allv1alpha1.RemediationRecordStatus, approvals []remediation.Approval,
	mine func(hop string) bool) ([]remediation.Observed, []remediation.Found, error) {
	log := logf.FromContext(ctx)
	found, problems, err := m.act.Read(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, p := range problems {
		log.Info("a remediation record cannot be read: it is left alone", "record", p)
	}
	var own, others []remediation.Found
	for _, f := range found {
		if mine(f.Record.Hop) {
			own = append(own, f)
		} else {
			others = append(others, f)
		}
	}
	records := remediation.Rebuild(previous, own, approvals)
	for i := range records {
		o := &records[i]
		if o.OnTarget || (o.Phase != k4allv1alpha1.RemediationApplying && o.Phase != k4allv1alpha1.RemediationApplied) {
			continue
		}
		exists, err := m.act.Exists(ctx, o.Target)
		if err != nil {
			return nil, nil, err
		}
		o.TargetGone = !exists
	}
	return records, others, nil
}

// othersBusy names the other operation's records found on their targets,
// which keep a node of this one from starting: "" when there are none.
func othersBusy(others []remediation.Found) string {
	names := make([]string, 0, 4)
	for i, f := range others {
		if i == 3 {
			names = append(names, fmt.Sprintf("and %d more", len(others)-3))
			break
		}
		names = append(names, f.Record.Remediation+" on "+ledger.RefName(f.Target)+" for "+f.Record.Node)
	}
	return strings.Join(names, "; ")
}

// needFacts tells whether a record's conditions are to be read at this
// reconcile, from a readiness check: one waits to be ready, to be put back,
// or to be back.
func (m remediator) needFacts(records []remediation.Observed) bool {
	for _, o := range records {
		switch {
		case o.Phase == k4allv1alpha1.RemediationRestoring:
			return true
		case !o.OnTarget:
		case o.Phase == k4allv1alpha1.RemediationApplying:
			return true
		case o.Phase == k4allv1alpha1.RemediationApplied && m.done(o.Node, o.Hop):
			return true
		}
	}
	return false
}

func (m remediator) entry(id string) *readiness.Remediation {
	if m.catalog == nil {
		return nil
	}
	return m.catalog.Remediation(id)
}

// observe says what each record's catalog entry's conditions say now, on
// the facts of its target at the check (none: they do not hold yet):
// readyWhen and the primitive's own readiness for a change applied,
// restoreWhen (node.done when the entry has none) for a change on its
// target, restoredWhen for one put back. A Restoring record's wait starts
// at its restore, or at the first reconcile after a restart.
func (m remediator) observe(ctx context.Context, records []remediation.Observed, check *readinessCheck) error {
	log := logf.FromContext(ctx)
	live := map[string]bool{}
	for i := range records {
		o := &records[i]
		live[o.ID] = true
		entry := m.entry(o.Remediation)
		done := m.done(o.Node, o.Hop)
		var facts readiness.Facts
		haveFacts := false
		if check != nil {
			facts, haveFacts = check.res.TargetFacts(o.Target, o.Node, done)
		}
		eval := func(which func(*readiness.Remediation) *readiness.Condition, otherwise bool) bool {
			if entry == nil || which(entry) == nil {
				return otherwise
			}
			if !haveFacts {
				return false
			}
			ok, err := which(entry).Eval(facts)
			if err != nil {
				log.Info("a remediation's condition cannot be evaluated", "record", o.ID, "condition", which(entry).String(), "error", err.Error())
				return false
			}
			return ok
		}
		if o.OnTarget {
			o.RestoreWhen = eval(func(e *readiness.Remediation) *readiness.Condition { return e.RestoreWhenCond }, done)
		}
		switch o.Phase {
		case k4allv1alpha1.RemediationApplying:
			if !o.OnTarget {
				continue
			}
			ready, failure, err := m.act.Ready(ctx, o.RemediationRecordStatus, entry)
			if err != nil {
				return fmt.Errorf("readiness of remediation %s: %w", o.ID, err)
			}
			o.Failure = failure
			o.Ready = ready && eval(func(e *readiness.Remediation) *readiness.Condition { return e.ReadyWhenCond }, true)
		case k4allv1alpha1.RemediationRestoring:
			o.Restored = eval(func(e *readiness.Remediation) *readiness.Condition { return e.RestoredWhenCond }, true)
			started, ok := m.started[o.ID]
			if !ok {
				started = metav1.NewTime(m.now)
				m.started[o.ID] = started
			}
			o.RestoreStarted = started.Time
		case k4allv1alpha1.RemediationFailed:
			// The change of an apply that failed, put back by this
			// operator: the ledger lets the target's controllers follow.
			if started, ok := m.started[o.ID]; ok && !o.OnTarget && remediation.FailedApply(o.RemediationRecordStatus) {
				o.RestoreStarted = started.Time
			}
		}
	}
	for id := range m.started {
		if !live[id] {
			delete(m.started, id)
		}
	}
	return nil
}

// recordNotes are what the run of a record's action notes in its
// operation's status.
type recordNotes interface {
	// noteRecord sets the record's phase and message ("" leaves them).
	noteRecord(id string, phase k4allv1alpha1.RemediationPhase, message string)
	// applyFailed: the apply was refused (why); the record fails and holds
	// its node.
	applyFailed(id, why string)
	// restoreFailed: the restore was refused (why); the record fails in its
	// restore, and no node starts.
	restoreFailed(id, why string)
	// dropRecord: the apply did not get through for now; it is applied
	// again next time.
	dropRecord(id string)
}

// run runs the apply (apply true) or the restore of rec, and notes in the
// status what it did. A refusal (of the primitive, or the API server's:
// forbidden, invalid) fails the record; another error (a concurrent
// change) leaves it to the next reconcile. records are the records Decide
// read: a restore that did not go through keeps the phase it had. check
// gives the facts of an apply (nil: none).
//
// The change of an apply that failed is put back only once the status says
// that it failed, at the next reconcile: put back, the record is gone from
// its target, and if the status were not written then, nothing would tell the
// failure and the fix would be applied again.
func (m remediator) run(ctx context.Context, check *readinessCheck, rec k4allv1alpha1.RemediationRecordStatus, apply bool,
	notes recordNotes, records []remediation.Observed) {
	log := logf.FromContext(ctx)
	log.Info("remediation", "record", rec.ID, "remediation", rec.Remediation, "target", rec.Target.Kind+" "+objectText(rec.Target),
		"apply", apply)
	if apply {
		req := remediation.Request{Record: rec, Entry: m.entry(rec.Remediation), Now: m.now}
		if check != nil {
			req.Facts, _ = check.res.TargetFacts(rec.Target, rec.Node, false)
		}
		out, err := m.act.Apply(ctx, req)
		switch {
		case err == nil:
			notes.noteRecord(rec.ID, "", out.Message)
		case remediation.IsRefused(err):
			log.Info("a remediation failed", "record", rec.ID, "remediation", rec.Remediation, "error", err.Error())
			notes.applyFailed(rec.ID, err.Error())
		default:
			log.Info("a remediation did not go through, tried again next time", "record", rec.ID, "error", err.Error())
			notes.dropRecord(rec.ID)
		}
		return
	}
	cleanup := rec.Phase == k4allv1alpha1.RemediationFailed
	if cleanup && slices.ContainsFunc(records, func(o remediation.Observed) bool {
		return o.ID == rec.ID && o.Phase != k4allv1alpha1.RemediationFailed
	}) {
		return
	}
	out, err := m.act.Restore(ctx, rec)
	switch {
	case err == nil:
		m.started[rec.ID] = metav1.NewTime(m.now)
		switch {
		case cleanup:
			failed, _, _ := strings.Cut(rec.Message, remediation.NotPutBackInfix)
			notes.noteRecord(rec.ID, "", failed)
		case out.Superseded:
			notes.noteRecord(rec.ID, k4allv1alpha1.RemediationSuperseded, out.Message)
		default:
			notes.noteRecord(rec.ID, "", out.Message)
		}
	case remediation.IsRefused(err) && cleanup:
		log.Info("the change of a failed remediation cannot be put back", "record", rec.ID, "remediation", rec.Remediation, "error", err.Error())
		if cause := errors.Unwrap(err); cause != nil {
			err = cause // the record names its target
		}
		notes.noteRecord(rec.ID, "", ledger.NotPutBackMessage(rec, err.Error()))
	case remediation.IsRefused(err):
		log.Info("a restore failed", "record", rec.ID, "remediation", rec.Remediation, "error", err.Error())
		notes.restoreFailed(rec.ID, err.Error())
	default:
		log.Info("a restore did not go through, tried again next time", "record", rec.ID, "error", err.Error())
		for _, o := range records {
			if o.ID == rec.ID {
				notes.noteRecord(rec.ID, o.Phase, o.Message)
			}
		}
	}
}

// announceRemediations records an Event, on the operation's object
// (regarding) and on the target, for each record of current that previous
// did not have in its phase: RemediationApplied (a change written),
// RemediationRestored, RemediationSuperseded, RemediationFailed (Warning).
// And RemediationNotPutBack (Warning) once the API server refuses to take
// back the change of one that failed: k4all tries again at every reconcile,
// and the record's message says so meanwhile.
func announceRemediations(ctx context.Context, recorder events.EventRecorder, act remediation.Actuator, regarding runtime.Object,
	previous, current []k4allv1alpha1.RemediationRecordStatus) {
	if recorder == nil {
		return
	}
	was := map[string]k4allv1alpha1.RemediationRecordStatus{}
	for _, p := range previous {
		was[p.ID] = p
	}
	for _, rec := range current {
		prev := was[rec.ID]
		refused := remediation.NotPutBack(rec) && !remediation.NotPutBack(prev)
		if prev.Phase == rec.Phase && !refused {
			continue
		}
		typ, reason := corev1.EventTypeNormal, ""
		switch rec.Phase {
		case k4allv1alpha1.RemediationApplying:
			if prev.ID != "" && !remediation.Done(prev.Phase) {
				continue
			}
			reason = "RemediationApplied"
		case k4allv1alpha1.RemediationRestored:
			reason = "RemediationRestored"
		case k4allv1alpha1.RemediationSuperseded:
			reason = "RemediationSuperseded"
		case k4allv1alpha1.RemediationFailed:
			typ, reason = corev1.EventTypeWarning, "RemediationFailed"
			if refused {
				reason = "RemediationNotPutBack"
			}
		default:
			continue
		}
		note := eventNote(fmt.Sprintf("node %s, hop %s: %s on %s %s (%s): %s", rec.Node, rec.Hop, rec.Remediation,
			rec.Target.Kind, objectText(rec.Target), rec.By, rec.Message))
		recorder.Eventf(regarding, nil, typ, reason, remediationEventAction, "%s", note)
		if obj := act.Object(ctx, rec.Target); obj != nil {
			recorder.Eventf(obj, regarding, typ, reason, remediationEventAction, "%s", note)
		}
	}
}

// putBackSoon is after, or a second when current has a fix that failed and
// previous did not say so yet: the next reconcile puts its change back
// (remediator.run).
func putBackSoon(after time.Duration, previous, current []k4allv1alpha1.RemediationRecordStatus) time.Duration {
	for _, rec := range current {
		if remediation.FailedApply(rec) && !slices.ContainsFunc(previous, func(p k4allv1alpha1.RemediationRecordStatus) bool {
			return p.ID == rec.ID && p.Phase == rec.Phase
		}) {
			return min(after, time.Second)
		}
	}
	return after
}

// nodeBlockers are the blockers a status lists for one node.
type nodeBlockers struct {
	node     string
	blockers []k4allv1alpha1.Finding
}

// drainEventAction is the action of the drain blockers' Events.
const drainEventAction = "Drain"

// announceBlockers records an Event for each blocker of current that
// previous did not list for its node: DrainBlocked (Warning), or
// WaitingForApproval for a finding that only disrupts, on the operation's
// object (regarding) and on the blocker's object, found in the snapshots of
// the checks, so that kubectl describe shows it there. Once per blocker,
// not at every reconcile: the status keeps the blockers, across restarts
// too.
func announceBlockers(recorder events.EventRecorder, regarding runtime.Object, previous, current []nodeBlockers, checks []*readinessCheck) {
	if recorder == nil {
		return
	}
	type key struct {
		node, kind string
		object     k4allv1alpha1.ObjectRef
	}
	told := map[key]bool{}
	for _, n := range previous {
		for _, b := range n.blockers {
			told[key{n.node, b.Kind, b.Object}] = true
		}
	}
	for _, n := range current {
		for _, b := range n.blockers {
			if told[key{n.node, b.Kind, b.Object}] {
				continue
			}
			told[key{n.node, b.Kind, b.Object}] = true
			typ, reason := corev1.EventTypeWarning, string(k4allv1alpha1.NodeReasonDrainBlocked)
			if b.Severity != k4allv1alpha1.FindingBlocks {
				typ, reason = corev1.EventTypeNormal, string(k4allv1alpha1.NodeReasonWaitingForApproval)
			}
			note := eventNote(fmt.Sprintf("node %s: %s", n.node, k4allv1alpha1.DrainReadinessLine(b)))
			recorder.Eventf(regarding, nil, typ, reason, drainEventAction, "%s", note)
			for _, c := range checks {
				if c == nil {
					continue
				}
				if obj := snapshotObject(c.snap, b.Object); obj != nil {
					recorder.Eventf(obj, regarding, typ, reason, drainEventAction, "%s", note)
					break
				}
			}
		}
	}
}

func objectText(ref k4allv1alpha1.ObjectRef) string {
	if ref.Namespace == "" {
		return ref.Name
	}
	return ref.Namespace + "/" + ref.Name
}

// unknownRemediationCondition is the ClusterConfig condition
// UnknownRemediation: True while an entry of spec.upgrades.remediations is
// ignored (an id the catalog does not have) or read as its default (auto on
// a remediation the catalog does not mark autoAllowed). None while the
// ClusterConfig sets no mode.
func unknownRemediationCondition(config *k4allv1alpha1.ClusterConfig) (metav1.Condition, bool) {
	if config.Spec.Upgrades == nil || len(config.Spec.Upgrades.Remediations) == 0 {
		return metav1.Condition{}, false
	}
	rules, err := readiness.Builtin()
	if err != nil {
		return metav1.Condition{}, false
	}
	cond := metav1.Condition{Type: k4allv1alpha1.ConditionUnknownRemediation, ObservedGeneration: config.Generation,
		Status: metav1.ConditionFalse, Reason: "Known", Message: "every mode of spec.upgrades.remediations is in effect"}
	if reason, message, unknown := rules.UnknownModes(config.Spec.Upgrades.Remediations); unknown {
		cond.Status, cond.Reason, cond.Message = metav1.ConditionTrue, reason, message
	}
	return cond, true
}

// setUnknownRemediation sets or removes the UnknownRemediation condition.
func setUnknownRemediation(config *k4allv1alpha1.ClusterConfig) {
	if cond, ok := unknownRemediationCondition(config); ok {
		meta.SetStatusCondition(&config.Status.Conditions, cond)
	} else {
		meta.RemoveStatusCondition(&config.Status.Conditions, k4allv1alpha1.ConditionUnknownRemediation)
	}
}
