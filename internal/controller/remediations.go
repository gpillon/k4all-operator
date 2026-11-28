package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
	"github.com/gpillon/k4all-operator/internal/readiness"
	"github.com/gpillon/k4all-operator/internal/remediation"
)

// The remediations of a ClusterUpgrade, on the controller's side: read the
// records from their targets, say what their conditions say on the
// readiness check's facts, run Decide's ApplyRemediation and
// RestoreRemediation, and record their Events. Decide decides.

// remediationEventAction is the action of the remediations' Events.
const remediationEventAction = "Remediate"

// actuator changes the targets with this reconciler's clients.
func (r *ClusterUpgradeReconciler) actuator() remediation.Actuator {
	return remediation.Actuator{Client: r.Client, Reader: r.nodeReader()}
}

// readRecords is status.remediations rebuilt from the records on the
// targets and the previous status, and whether the targets of the records
// not on them are gone.
func (r *ClusterUpgradeReconciler) readRecords(ctx context.Context, act remediation.Actuator, cu *k4allv1alpha1.ClusterUpgrade) ([]remediation.Observed, error) {
	log := logf.FromContext(ctx)
	found, problems, err := act.Read(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range problems {
		log.Info("a remediation record cannot be read: it is left alone", "record", p)
	}
	// The node-settings rollout's records are its own.
	mine := found[:0]
	for _, f := range found {
		if remediation.UpgradeHop(f.Record.Hop) {
			mine = append(mine, f)
		}
	}
	records := remediation.Rebuild(cu.Status.Remediations, mine, cu.Spec.Approvals, cu.Spec.TargetRelease)
	for i := range records {
		o := &records[i]
		if o.OnTarget || (o.Phase != k4allv1alpha1.RemediationApplying && o.Phase != k4allv1alpha1.RemediationApplied) {
			continue
		}
		exists, err := act.Exists(ctx, o.Target)
		if err != nil {
			return nil, err
		}
		o.TargetGone = !exists
	}
	return records, nil
}

// recordsNeedFacts tells whether a record's conditions are to be read at
// this reconcile, from a readiness check: one waits to be ready, to be put
// back, or to be back.
func recordsNeedFacts(records []remediation.Observed, nodes []clusterupgrade.Node) bool {
	for _, o := range records {
		switch {
		case o.Phase == k4allv1alpha1.RemediationRestoring:
			return true
		case !o.OnTarget:
		case o.Phase == k4allv1alpha1.RemediationApplying:
			return true
		case o.Phase == k4allv1alpha1.RemediationApplied && clusterupgrade.NodeDone(nodes, o.Node, o.Hop):
			return true
		}
	}
	return false
}

// observeRecords says what each record's catalog entry's conditions say
// now, on the facts of its target at the check (none: they do not hold
// yet): readyWhen and the primitive's own readiness for a change applied,
// restoreWhen (node.done when the entry has none) for a change on its
// target, restoredWhen for one put back. A Restoring record's wait starts
// at its restore, or at the first reconcile after a restart.
func (r *ClusterUpgradeReconciler) observeRecords(ctx context.Context, act remediation.Actuator, in *clusterupgrade.Input, check *readinessCheck) error {
	log := logf.FromContext(ctx)
	if r.restoreStarted == nil {
		r.restoreStarted = map[string]metav1.Time{}
	}
	live := map[string]bool{}
	for i := range in.Records {
		o := &in.Records[i]
		live[o.ID] = true
		var entry *readiness.Remediation
		if in.Catalog != nil {
			entry = in.Catalog.Remediation(o.Remediation)
		}
		done := clusterupgrade.NodeDone(in.Nodes, o.Node, o.Hop)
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
			ready, failure, err := act.Ready(ctx, o.RemediationRecordStatus, entry)
			if err != nil {
				return fmt.Errorf("readiness of remediation %s: %w", o.ID, err)
			}
			o.Failure = failure
			o.Ready = ready && eval(func(e *readiness.Remediation) *readiness.Condition { return e.ReadyWhenCond }, true)
		case k4allv1alpha1.RemediationRestoring:
			o.Restored = eval(func(e *readiness.Remediation) *readiness.Condition { return e.RestoredWhenCond }, true)
			started, ok := r.restoreStarted[o.ID]
			if !ok {
				started = metav1.NewTime(in.Now)
				r.restoreStarted[o.ID] = started
			}
			o.RestoreStarted = started.Time
		}
	}
	for id := range r.restoreStarted {
		if !live[id] {
			delete(r.restoreStarted, id)
		}
	}
	return nil
}

// runRemediation runs one ApplyRemediation or RestoreRemediation, and
// notes in status what it did. A refusal (of the primitive, or the API
// server's: forbidden, invalid) fails the record; another error (a
// concurrent change) leaves it to the next reconcile.
func (r *ClusterUpgradeReconciler) runRemediation(ctx context.Context, act remediation.Actuator, in clusterupgrade.Input,
	check *readinessCheck, status *k4allv1alpha1.ClusterUpgradeStatus, a clusterupgrade.Action) {
	log := logf.FromContext(ctx)
	rec := *a.Record
	switch a.Kind {
	case clusterupgrade.ApplyRemediation:
		req := remediation.Request{Record: rec, Now: in.Now}
		if in.Catalog != nil {
			req.Entry = in.Catalog.Remediation(rec.Remediation)
		}
		if check != nil {
			req.Facts, _ = check.res.TargetFacts(rec.Target, rec.Node, false)
		}
		out, err := act.Apply(ctx, req)
		switch {
		case err == nil:
			clusterupgrade.NoteRecord(status, rec.ID, "", out.Message)
		case remediation.IsRefused(err):
			log.Info("a remediation failed", "record", rec.ID, "remediation", rec.Remediation, "error", err.Error())
			clusterupgrade.NoteRemediationFailed(in, status, rec.ID, err.Error())
		default:
			log.Info("a remediation did not go through, tried again next time", "record", rec.ID, "error", err.Error())
			clusterupgrade.DropRecord(status, rec.ID)
		}
	case clusterupgrade.RestoreRemediation:
		out, err := act.Restore(ctx, rec)
		switch {
		case err == nil:
			r.restoreStarted[rec.ID] = metav1.NewTime(in.Now)
			switch {
			case rec.Phase == k4allv1alpha1.RemediationFailed: // the cleanup of a failed apply
			case out.Superseded:
				clusterupgrade.NoteRecord(status, rec.ID, k4allv1alpha1.RemediationSuperseded, out.Message)
			default:
				clusterupgrade.NoteRecord(status, rec.ID, "", out.Message)
			}
		case remediation.IsRefused(err) && rec.Phase != k4allv1alpha1.RemediationFailed:
			log.Info("a restore failed", "record", rec.ID, "remediation", rec.Remediation, "error", err.Error())
			clusterupgrade.NoteRestoreFailed(in, status, rec.ID, err.Error())
		default:
			log.Info("a restore did not go through, tried again next time", "record", rec.ID, "error", err.Error())
			for _, o := range in.Records {
				if o.ID == rec.ID {
					clusterupgrade.NoteRecord(status, rec.ID, o.Phase, o.Message)
				}
			}
		}
	}
}

// announceRemediations records an Event, on the ClusterUpgrade and on the
// target, for each record that the previous status did not have in its
// phase: RemediationApplied (a change written), RemediationRestored,
// RemediationSuperseded, RemediationFailed (Warning).
func (r *ClusterUpgradeReconciler) announceRemediations(ctx context.Context, act remediation.Actuator, cu *k4allv1alpha1.ClusterUpgrade,
	previous []k4allv1alpha1.RemediationRecordStatus) {
	if r.Recorder == nil {
		return
	}
	was := map[string]k4allv1alpha1.RemediationPhase{}
	for _, p := range previous {
		was[p.ID] = p.Phase
	}
	for _, rec := range cu.Status.Remediations {
		if was[rec.ID] == rec.Phase {
			continue
		}
		typ, reason := corev1.EventTypeNormal, ""
		switch rec.Phase {
		case k4allv1alpha1.RemediationApplying:
			if prev, ok := was[rec.ID]; ok && !remediation.Done(prev) {
				continue
			}
			reason = "RemediationApplied"
		case k4allv1alpha1.RemediationRestored:
			reason = "RemediationRestored"
		case k4allv1alpha1.RemediationSuperseded:
			reason = "RemediationSuperseded"
		case k4allv1alpha1.RemediationFailed:
			typ, reason = corev1.EventTypeWarning, "RemediationFailed"
		default:
			continue
		}
		note := eventNote(fmt.Sprintf("node %s, hop %s: %s on %s %s (%s): %s", rec.Node, rec.Hop, rec.Remediation,
			rec.Target.Kind, objectText(rec.Target), rec.By, rec.Message))
		r.Recorder.Eventf(cu, nil, typ, reason, remediationEventAction, "%s", note)
		if obj := act.Object(ctx, rec.Target); obj != nil {
			r.Recorder.Eventf(obj, cu, typ, reason, remediationEventAction, "%s", note)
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
