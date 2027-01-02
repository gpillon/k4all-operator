// Package remediation is what k4all changes on other owners' objects so that
// a drain goes through, and how it puts them back: the action primitives,
// the records each change leaves on its target, and the status rebuilt from
// them. The durable copy of a record is on the object it changed (the
// annotation k4all.magesgate.com/remediations, the label
// k4all.magesgate.com/remediated), so a new leader, a restarted operator or a
// recreated ClusterUpgrade finishes what an earlier one started.
// internal/remediation/ledger decides, for the ClusterUpgrade and the
// node-settings rollout; this package reads and writes the targets.
package remediation

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// ID is the id of the record of remediation on target for the drain of
// node in hop: "rm-" and a short hash of the four, the same for every
// operator that computes it, so that one remediation is applied once per
// finding, node and hop.
func ID(remediation string, target k4allv1alpha1.ObjectRef, node, hop string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		remediation, target.Group, target.Kind, target.Namespace, target.Name, node, hop}, "\x00")))
	return "rm-" + hex.EncodeToString(sum[:])[:10]
}

// RolloutHopPrefix starts the hop of a record of the node-settings rollout
// ("nodes-" and the settings hash): its records live on the same targets
// as the ClusterUpgrade's, and each puts back only its own.
const RolloutHopPrefix = "nodes-"

// UpgradeHop tells whether hop is a ClusterUpgrade's (a release), not the
// node-settings rollout's.
func UpgradeHop(hop string) bool { return !strings.HasPrefix(hop, RolloutHopPrefix) }

// Prefixes of a Failed record's message: whether the change failed (k4all
// put it back, the node is held by a RemediationFailed finding) or putting
// it back did (RestoreFailed: the upgrade stops).
const (
	ApplyFailedPrefix   = "apply failed: "
	RestoreFailedPrefix = "restore failed: "
)

// FailedRestore tells whether a record is Failed in its restore: the
// upgrade stops (RestoreFailed) until the retry or restore annotation.
func FailedRestore(r k4allv1alpha1.RemediationRecordStatus) bool {
	return r.Phase == k4allv1alpha1.RemediationFailed && strings.HasPrefix(r.Message, RestoreFailedPrefix)
}

// FailedApply tells whether a record is Failed in its apply: its node is
// held until an Accept, or the retry annotation applies it again.
func FailedApply(r k4allv1alpha1.RemediationRecordStatus) bool {
	return r.Phase == k4allv1alpha1.RemediationFailed && !FailedRestore(r)
}

// NotPutBackInfix starts, in the message of a record whose apply failed, why
// its change is still on the target: the API server refuses the put-back.
const NotPutBackInfix = "; not put back: "

// NotPutBack tells whether r failed its apply and the API server refuses to
// put its change back.
func NotPutBack(r k4allv1alpha1.RemediationRecordStatus) bool {
	return FailedApply(r) && strings.Contains(r.Message, NotPutBackInfix)
}

// Done tells whether a record is over: Restored or Superseded.
func Done(phase k4allv1alpha1.RemediationPhase) bool {
	return phase == k4allv1alpha1.RemediationRestored || phase == k4allv1alpha1.RemediationSuperseded
}

// Active tells whether a record counts as active (the metric
// k4all_remediations_active): neither Restored nor Superseded.
func Active(r k4allv1alpha1.RemediationRecordStatus) bool { return !Done(r.Phase) }

// Found is a record read from its target.
type Found struct {
	Target k4allv1alpha1.ObjectRef
	Record k4allv1alpha1.RemediationRecord
}

// Observed is a record as Decide reads it: its status, where it stands on
// its target, and what its catalog entry's conditions say now.
type Observed struct {
	k4allv1alpha1.RemediationRecordStatus
	// The record is on its target: k4all's change is there.
	OnTarget bool
	// The target is gone.
	TargetGone bool
	// Applying: readyWhen holds, and the primitive's own readiness (the
	// migration succeeded). Failure: the primitive failed (the migration
	// failed): the apply failed.
	Ready   bool
	Failure string
	// restoreWhen holds; restoredWhen holds.
	RestoreWhen, Restored bool
	// When the operator put it back, waiting restoredWhen since, or put
	// back the change of an apply that failed; zero when not known (the
	// operator restarted since).
	RestoreStarted time.Time
}

// Rebuild is status.remediations rebuilt from the records on the targets
// (found) and the previous status, in the order they were applied. A record
// on its target is there for good: its phase is the previous status's when
// that says the change is on (Applying, Applied, Failed), else Applying, so
// that its conditions are looked at again. A record applied after the one the
// status has as Failed is a retry whose status was not read: Applying. The
// rest of the previous status
// stays, not on its target. A record without by reads as approval when an
// Apply approval of the operation answers it, else as auto.
func Rebuild(previous []k4allv1alpha1.RemediationRecordStatus, found []Found, approvals []Approval) []Observed {
	prev := map[string]k4allv1alpha1.RemediationRecordStatus{}
	for _, r := range previous {
		prev[r.ID] = r
	}
	var out []Observed
	seen := map[string]bool{}
	for _, f := range found {
		rec := f.Record
		if seen[rec.ID] {
			continue
		}
		seen[rec.ID] = true
		st, had := prev[rec.ID]
		at := rec.At
		if st.Phase == k4allv1alpha1.RemediationFailed && st.AppliedAt != nil && at.After(st.AppliedAt.Time) {
			st.Phase, st.Message = k4allv1alpha1.RemediationApplying, ""
		}
		st.ID, st.Remediation, st.Target, st.Node, st.Hop, st.AppliedAt = rec.ID, rec.Remediation, f.Target, rec.Node, rec.Hop, &at
		switch st.Phase {
		case k4allv1alpha1.RemediationApplying, k4allv1alpha1.RemediationApplied, k4allv1alpha1.RemediationFailed:
		default:
			st.Phase = k4allv1alpha1.RemediationApplying
		}
		switch {
		case rec.By != "":
			st.By = rec.By
		case !had || st.By == "":
			st.By = TriggerOf(st, approvals)
		}
		if st.Message == "" || !had {
			st.Message = "set " + Describe(rec.Set)
		}
		out = append(out, Observed{RemediationRecordStatus: st, OnTarget: true})
	}
	for _, r := range previous {
		if !seen[r.ID] {
			out = append(out, Observed{RemediationRecordStatus: r})
		}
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

// TriggerOf is what applied a record that does not say: approval when an
// Apply approval of the operation answers its remediation, target and
// node, else auto.
func TriggerOf(r k4allv1alpha1.RemediationRecordStatus, approvals []Approval) k4allv1alpha1.RemediationTrigger {
	for _, a := range approvals {
		if a.Remediation == r.Remediation && a.Target == r.Target && (a.Node == "" || a.Node == r.Node) &&
			a.Decision == k4allv1alpha1.ApprovalApply {
			return k4allv1alpha1.RemediationByApproval
		}
	}
	return k4allv1alpha1.RemediationByAuto
}

// Approval is a person's answer to one remediation of one object, for the
// operation that reads it: a ClusterUpgrade's approval of its
// targetRelease (UpgradeApprovals), the node-settings rollout's of its
// settings hash (RolloutApprovals). An approval given for another release
// or hash is not one: approvals never carry over.
type Approval struct {
	Remediation string
	Target      k4allv1alpha1.ObjectRef
	// Only for this node's drain; empty: every node of the operation.
	Node string
	// Apply or Accept, Apply when the approval leaves it out.
	Decision k4allv1alpha1.ApprovalDecision
	// The object it is for; empty: whichever has the target's name.
	UID types.UID
}

// UpgradeApprovals are the approvals of a ClusterUpgrade whose
// targetRelease is release: none when it has none.
func UpgradeApprovals(approvals []k4allv1alpha1.RemediationApproval, release string) []Approval {
	var out []Approval
	for _, a := range approvals {
		if release != "" && a.Release == release {
			out = append(out, Approval{Remediation: a.Remediation, Target: a.Target, Node: a.Node, Decision: a.EffectiveDecision(), UID: a.UID})
		}
	}
	return out
}

// RolloutApprovals are the approvals of the node-settings rollout of the
// settings hash (status.nodes.settingsHash): none when it is empty.
func RolloutApprovals(approvals []k4allv1alpha1.NodeRolloutApproval, hash string) []Approval {
	var out []Approval
	for _, a := range approvals {
		if hash != "" && a.SettingsHash == hash {
			out = append(out, Approval{Remediation: a.Remediation, Target: a.Target, Node: a.Node, Decision: a.EffectiveDecision(), UID: a.UID})
		}
	}
	return out
}

// RolloutHop is the hop of the node-settings rollout's records for the
// settings hash.
func RolloutHop(hash string) string { return RolloutHopPrefix + hash }

// RolloutHash is the settings hash of a rollout hop; "" for a
// ClusterUpgrade's.
func RolloutHash(hop string) string {
	if UpgradeHop(hop) {
		return ""
	}
	return strings.TrimPrefix(hop, RolloutHopPrefix)
}

// Describe says what part sets, leaf by leaf: "spec.enablePDB=false,
// spec.instances=2"; "nothing" for none.
func Describe(part map[string]interface{}) string {
	ls := leaves(part)
	if len(ls) == 0 {
		return "nothing"
	}
	out := make([]string, 0, len(ls))
	for _, l := range ls {
		out = append(out, l.String())
	}
	return strings.Join(out, ", ")
}

func (l leaf) String() string {
	if !l.present {
		return strings.Join(l.path, ".") + " removed"
	}
	v, err := json.Marshal(l.value)
	if err != nil {
		return fmt.Sprintf("%s=%v", strings.Join(l.path, "."), l.value)
	}
	return strings.Join(l.path, ".") + "=" + string(v)
}
