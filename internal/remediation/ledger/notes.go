package ledger

import (
	"slices"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/drain"
	"github.com/gpillon/k4all-operator/internal/readiness"
	"github.com/gpillon/k4all-operator/internal/remediation"
)

// What an operation notes in its status records after the controller ran
// an action, and the pods that an answer lets the drain delete.

// NoteApplyFailed marks the record id of records, which an Apply of this
// reconcile could not write (why: a refusal of its primitive, or the API
// server's, e.g. forbidden), Failed, and returns it with the
// RemediationFailed finding (Blocks) about its target that holds its node:
// an Accept lets the node go without it. False when records has no id.
func NoteApplyFailed(records []k4allv1alpha1.RemediationRecordStatus, id, why string) (k4allv1alpha1.RemediationRecordStatus, k4allv1alpha1.Finding, bool) {
	for i := range records {
		rec := &records[i]
		if rec.ID != id {
			continue
		}
		rec.Phase, rec.Message = k4allv1alpha1.RemediationFailed, Cut(remediation.ApplyFailedPrefix+why)
		return *rec, k4allv1alpha1.Finding{Severity: k4allv1alpha1.FindingBlocks, Kind: readiness.KindRemediationFailed,
			Object: rec.Target, Message: Cut(rec.Remediation + " failed: " + why)}, true
	}
	return k4allv1alpha1.RemediationRecordStatus{}, k4allv1alpha1.Finding{}, false
}

// NoteRestoreFailed marks the record id of records, which a Restore of this
// reconcile could not put back (why), Failed in its restore, and returns it
// with what k4all could not put back, in words. False when records has no
// id.
func NoteRestoreFailed(records []k4allv1alpha1.RemediationRecordStatus, id, why string) (k4allv1alpha1.RemediationRecordStatus, string, bool) {
	for i := range records {
		rec := &records[i]
		if rec.ID != id {
			continue
		}
		rec.Phase, rec.Message = k4allv1alpha1.RemediationFailed, Cut(remediation.RestoreFailedPrefix+why)
		return *rec, "k4all could not put back " + RecordText(*rec) + ": " + why, true
	}
	return k4allv1alpha1.RemediationRecordStatus{}, "", false
}

// NoteRecord sets the phase and message of the record id of records after
// its action ran: Superseded when a restore left a changed leaf alone, the
// message of what the action did otherwise. An empty phase or message
// leaves it.
func NoteRecord(records []k4allv1alpha1.RemediationRecordStatus, id string, phase k4allv1alpha1.RemediationPhase, message string) {
	for i := range records {
		if rec := &records[i]; rec.ID == id {
			if phase != "" {
				rec.Phase = phase
			}
			if message != "" {
				rec.Message = Cut(message)
			}
		}
	}
}

// DropRecord is records without the record id: an Apply that did not get
// through for now (a conflict), applied again next time.
func DropRecord(records []k4allv1alpha1.RemediationRecordStatus, id string) []k4allv1alpha1.RemediationRecordStatus {
	out := records[:0]
	for _, r := range records {
		if r.ID != id {
			out = append(out, r)
		}
	}
	return out
}

// AcceptedBarePods are pods with the ones that declare no controller and
// that an Accept of acknowledge lets go (accepts: the drain deletes them),
// marked to be evicted.
func (l *Ledger) AcceptedBarePods(pods []drain.Pod, node string) []drain.Pod {
	out := make([]drain.Pod, 0, len(pods))
	for _, p := range pods {
		if p.NoController {
			f := readiness.Finding{Created: p.Created, Finding: k4allv1alpha1.Finding{Severity: k4allv1alpha1.FindingBlocks,
				Kind: readiness.KindBarePod, Object: k4allv1alpha1.ObjectRef{Kind: "Pod", Namespace: p.Namespace, Name: p.Name}}}
			o := k4allv1alpha1.RemediationOption{Remediation: readiness.AcknowledgeID, Target: f.Object}
			if slices.ContainsFunc(l.in.Approvals, func(ap remediation.Approval) bool {
				return answers(ap, o, node, f.Kind) && l.accepts(ap, f)
			}) {
				p.NoController = false
			}
		}
		out = append(out, p)
	}
	return out
}
