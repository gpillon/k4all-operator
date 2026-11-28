package clusterupgrade

import (
	"fmt"
	"sort"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	drainpkg "github.com/gpillon/k4all-operator/internal/drain"
	"github.com/gpillon/k4all-operator/internal/readiness"
	"github.com/gpillon/k4all-operator/internal/remediation"
)

// The remediations of a ClusterUpgrade: which answer (an approval of the
// upgrade, a mode of the ClusterConfig) lets a finding go, which change
// k4all applies before a node's cordon, and when it puts it back. Decide
// stays pure: the controller reads the records from their targets and their
// conditions from the readiness check (Input.Records), then runs the
// ApplyRemediation and RestoreRemediation actions.
//
// A record is per remediation, target, node and hop: k4all applies it before
// that node's cordon (or, answered while the node drains, at once), keeps it
// through the hop, and restores it once the node is done (restoreWhen). The
// next node waits until every record is Restored or Superseded. A node not
// yet cordoned gets its records back at once when the upgrade is paused or
// stopped; the node in flight keeps them until it finishes its hop, or the
// restore annotation forces them back.

// remediations is the records of this Decide, and what it does to them.
type remediations struct {
	in      Input
	hop     string
	nodes   map[string]Node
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
}

// applyState is where the record a finding's answer needs stands.
type applyState int

const (
	toApply applyState = iota
	applying
	applied
	applyFailed
)

func newRemediations(in Input, hop string) *remediations {
	rm := &remediations{in: in, hop: hop, nodes: map[string]Node{}, byID: map[string]*record{}}
	for _, n := range in.Nodes {
		rm.nodes[n.Name] = n
	}
	for _, o := range in.Records {
		r := &record{Observed: o}
		rm.list = append(rm.list, r)
		rm.byID[o.ID] = r
	}
	return rm
}

func (rm *remediations) entry(id string) *readiness.Remediation {
	if rm.in.Catalog == nil {
		return nil
	}
	return rm.in.Catalog.Remediation(id)
}

// timeout is how long a record may take to be ready, or restored.
func (rm *remediations) timeout(r *record) time.Duration {
	if e := rm.entry(r.Remediation); e != nil {
		return time.Duration(e.ReadyTimeout()) * time.Minute
	}
	return readiness.DefaultReadyTimeoutMinutes * time.Minute
}

// paused, stopped: the records of a node not yet cordoned are put back at
// once. Stopped is no hop to run with the graph read (targetRelease
// emptied, reached or lowered), not a graph that cannot be read now.
func (rm *remediations) paused() bool { return rm.in.Spec.Paused }

func (rm *remediations) stopped() bool {
	return rm.hop == "" && (rm.in.Graph != nil || rm.in.Spec.TargetRelease == "")
}

// inFlight tells whether the operator has cordoned node for a hop.
func (rm *remediations) inFlight(node string) bool {
	n, ok := rm.nodes[node]
	return ok && n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != ""
}

// NodeDone tells whether node, of nodes, is done with hop: Ready, not in a
// hop of the operator, and running hop's release or a newer one. A
// record's restore waits for it (restoreWhen reads it as node.done).
func NodeDone(nodes []Node, node, hop string) bool {
	for _, n := range nodes {
		if n.Name == node {
			release := n.Annotations[k4allv1alpha1.NodeReleaseAnnotation]
			return n.Ready && n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] == "" && release != "" && !older(release, hop)
		}
	}
	return false
}

func (rm *remediations) doneWith(r *record) bool {
	return NodeDone(rm.in.Nodes, r.Node, r.Hop)
}

// restore puts r back: cleanup is the restore of a change whose apply
// failed (r stays Failed), force the restore annotation's.
func (rm *remediations) restore(r *record, cleanup bool) {
	if !cleanup {
		r.Phase = k4allv1alpha1.RemediationRestoring
		r.Message = "putting back what k4all set"
	}
	r.restoring = true
	rec := r.RemediationRecordStatus
	rm.actions = append(rm.actions, Action{Kind: RestoreRemediation, Node: r.Node, Record: &rec})
}

// apply writes r, a new record of this Decide.
func (rm *remediations) apply(r *record) {
	at := metav1.NewTime(rm.in.Now.UTC().Truncate(time.Second))
	r.AppliedAt, r.Phase, r.Message, r.fresh = &at, k4allv1alpha1.RemediationApplying, "applying", true
	if old, ok := rm.byID[r.ID]; ok {
		*old = *r
	} else {
		rm.list = append(rm.list, r)
		rm.byID[r.ID] = r
	}
	rec := r.RemediationRecordStatus
	rm.actions = append(rm.actions, Action{Kind: ApplyRemediation, Node: r.Node, Record: &rec})
}

func (rm *remediations) failApply(r *record, why string) {
	r.Phase, r.Message = k4allv1alpha1.RemediationFailed, cut(remediation.ApplyFailedPrefix+why)
	if r.OnTarget {
		rm.restore(r, true)
	}
}

// progress moves each record on by what its conditions say: an applied
// change is ready, failed (put back, its node held) or late; a restored one
// is done, or late (the restore failed). The retry annotation tries again a
// failed restore, and drops a failed apply, so that it is applied again.
// The restore annotation forces the restore of the records it names.
func (rm *remediations) progress() {
	kept := rm.list[:0]
	for _, r := range rm.list {
		switch {
		case r.Phase == k4allv1alpha1.RemediationApplying && r.OnTarget:
			late := r.AppliedAt != nil && rm.in.Now.Sub(r.AppliedAt.Time) > rm.timeout(r)
			switch {
			case r.Failure != "":
				rm.failApply(r, r.Failure)
			case r.Ready:
				r.Phase = k4allv1alpha1.RemediationApplied
			case late:
				rm.failApply(r, fmt.Sprintf("not ready after %d minutes (readyWhen: %s)", int(rm.timeout(r)/time.Minute), rm.readyWhen(r)))
			}
		case r.Phase == k4allv1alpha1.RemediationRestoring:
			switch {
			case r.Restored:
				r.Phase, r.Message = k4allv1alpha1.RemediationRestored, "put back"
			case !r.RestoreStarted.IsZero() && rm.in.Now.Sub(r.RestoreStarted) > rm.timeout(r):
				r.Phase = k4allv1alpha1.RemediationFailed
				r.Message = cut(fmt.Sprintf("%snot back after %d minutes (restoredWhen: %s)",
					remediation.RestoreFailedPrefix, int(rm.timeout(r)/time.Minute), rm.restoredWhen(r)))
			}
		case remediation.FailedApply(r.RemediationRecordStatus) && r.OnTarget:
			rm.restore(r, true)
		}
		switch {
		case rm.in.Retry && remediation.FailedRestore(r.RemediationRecordStatus) && !r.restoring:
			rm.restore(r, false)
		case rm.in.Retry && remediation.FailedApply(r.RemediationRecordStatus) && !r.OnTarget:
			delete(rm.byID, r.ID)
			continue
		}
		if rm.forced(r) && !r.restoring && (r.OnTarget || remediation.FailedRestore(r.RemediationRecordStatus)) {
			rm.restore(r, false)
		}
		kept = append(kept, r)
	}
	rm.list = kept
}

// forced tells whether the restore annotation names r.
func (rm *remediations) forced(r *record) bool {
	return rm.in.Restore != "" && (rm.in.Restore == k4allv1alpha1.ClusterUpgradeRestoreAll || rm.in.Restore == r.ID)
}

func (rm *remediations) readyWhen(r *record) string {
	if e := rm.entry(r.Remediation); e != nil && e.ReadyWhenCond != nil {
		return e.ReadyWhenCond.String()
	}
	return "the change in effect"
}

func (rm *remediations) restoredWhen(r *record) string {
	if e := rm.entry(r.Remediation); e != nil && e.RestoredWhenCond != nil {
		return e.RestoredWhenCond.String()
	}
	return "the change put back"
}

// settle puts back the changes that are due: those of a node done with the
// record's hop, once restoreWhen holds; those of a node not in flight when
// the upgrade is paused, stopped, or on another hop. The node in flight
// keeps its own, and so does a node that is gone (until the restore
// annotation). A record no longer on its target is put back already (the
// restore ran, its status was not written) when it was due, else someone
// removed it: Superseded.
func (rm *remediations) settle() {
	for _, r := range rm.list {
		if r.fresh || r.restoring || (r.Phase != k4allv1alpha1.RemediationApplying && r.Phase != k4allv1alpha1.RemediationApplied) {
			continue
		}
		_, exists := rm.nodes[r.Node]
		atOnce := rm.paused() || rm.stopped() || (rm.hop != "" && r.Hop != rm.hop)
		due := exists && !rm.inFlight(r.Node) && (rm.doneWith(r) || atOnce)
		if !r.OnTarget {
			switch {
			case r.TargetGone:
				r.Phase, r.Message = k4allv1alpha1.RemediationSuperseded, refName(r.Target)+" is gone"
			case due:
				rm.restore(r, false)
			default:
				r.Phase = k4allv1alpha1.RemediationSuperseded
				r.Message = "the record is no longer on " + refName(r.Target) + ": someone removed it, k4all put nothing back"
			}
			continue
		}
		switch {
		case !due:
		case rm.doneWith(r) && !atOnce && !r.RestoreWhen:
			r.owed = true
		default:
			rm.restore(r, false)
		}
	}
}

// gate says why the next node does not start: a restore failed (the
// upgrade is Failed until the retry or restore annotation), or k4all is
// putting back what it changed for a node done with its hop.
func (rm *remediations) gate() string {
	var failed, back []string
	for _, r := range rm.list {
		switch {
		case remediation.FailedRestore(r.RemediationRecordStatus):
			failed = append(failed, r.Node+": "+recordText(r))
		case r.Phase == k4allv1alpha1.RemediationRestoring || r.owed:
			back = append(back, recordText(r)+" for "+r.Node)
		}
	}
	switch {
	case len(failed) > 0:
		return "k4all could not put back what it changed (" + strings.Join(failed, "; ") +
			"): no node starts until the retry or restore annotation"
	case len(back) > 0:
		return "putting back what k4all changed: " + strings.Join(back, "; ")
	}
	return ""
}

// finish writes the records into the status, sets the nodes they hold
// (Restoring, RestoreFailed) and the upgrade's phase: Failed on a failed
// restore, Progressing while k4all puts things back after the last hop.
// Records done go once the upgrade has ended (Succeeded or stopped).
func (rm *remediations) finish(status *k4allv1alpha1.ClusterUpgradeStatus) {
	byNode := map[string]*k4allv1alpha1.NodeUpgradeStatus{}
	for i := range status.Nodes {
		byNode[status.Nodes[i].Name] = &status.Nodes[i]
	}
	restoring := false
	for _, r := range rm.list {
		n := byNode[r.Node]
		switch {
		case remediation.FailedRestore(r.RemediationRecordStatus):
			msg := "k4all could not put back " + recordText(r) + ": " + strings.TrimPrefix(r.Message, remediation.RestoreFailedPrefix)
			if n != nil && !rm.inFlight(r.Node) {
				n.Phase, n.Reason, n.Message = k4allv1alpha1.NodeUpgradeFailed, k4allv1alpha1.NodeReasonRestoreFailed, cut(msg)
			}
			status.Phase, status.Message = k4allv1alpha1.ClusterUpgradeFailed, r.Node+": "+msg
		case r.Phase == k4allv1alpha1.RemediationRestoring || r.owed:
			restoring = true
			if n != nil && n.Reason == "" {
				n.Reason, n.Message = k4allv1alpha1.NodeReasonRestoring, "k4all is putting back what it changed for its drain"
			}
		}
	}
	if restoring && (status.Phase == k4allv1alpha1.ClusterUpgradeSucceeded || status.Phase == k4allv1alpha1.ClusterUpgradeIdle) {
		status.Phase, status.Message = k4allv1alpha1.ClusterUpgradeProgressing, rm.gate()
	}
	ended := status.Phase == k4allv1alpha1.ClusterUpgradeSucceeded || status.Phase == k4allv1alpha1.ClusterUpgradeIdle
	status.Remediations = nil
	for _, r := range rm.list {
		if ended && (remediation.Done(r.Phase) || (remediation.FailedApply(r.RemediationRecordStatus) && !r.OnTarget)) {
			continue
		}
		status.Remediations = append(status.Remediations, r.RemediationRecordStatus)
	}
	sort.SliceStable(status.Remediations, func(i, j int) bool {
		a, b := status.Remediations[i].AppliedAt, status.Remediations[j].AppliedAt
		switch {
		case a == nil || b == nil:
			return a != nil && b == nil
		case !a.Equal(b):
			return a.Before(b)
		}
		return status.Remediations[i].ID < status.Remediations[j].ID
	})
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

// answer is the answer to finding f of node: the approvals of this upgrade
// (spec.approvals with release targetRelease) that name one of its options,
// for every node or this one, then the options in mode auto. An approval of
// an option in mode off applies nothing. Ceph's health gate is accepted only
// for one node (node set).
func (rm *remediations) answer(f readiness.Finding, node string) answer {
	var a answer
	for i := range f.Remediations {
		o := &f.Remediations[i]
		entry := rm.entry(o.Remediation)
		for _, ap := range rm.in.Spec.Approvals {
			if !rm.answers(ap, *o, node, f.Kind) {
				continue
			}
			switch {
			case entry != nil && entry.Action.Type == readiness.ActionAcknowledge:
				a.accepted = true
			case ap.EffectiveDecision() == k4allv1alpha1.ApprovalAccept:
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
		if e := rm.entry(o.Remediation); e.Changes() && e.AutoAllowed && o.Mode == k4allv1alpha1.RemediationModeAuto {
			a.chosen, a.by = o, k4allv1alpha1.RemediationByAuto
			break
		}
	}
	return a
}

// answers tells whether approval ap answers option o of a finding of kind
// on node.
func (rm *remediations) answers(ap k4allv1alpha1.RemediationApproval, o k4allv1alpha1.RemediationOption, node, kind string) bool {
	target := rm.in.Spec.TargetRelease
	if target == "" || ap.Release != target || ap.Remediation != o.Remediation || ap.Target != o.Target {
		return false
	}
	if kind == readiness.KindCephNotHealthy {
		return ap.Node == node
	}
	return ap.Node == "" || ap.Node == node
}

// forApply is the record option needs on node in this hop, and where it
// stands. A record done (put back at a pause or stop) is applied again.
func (rm *remediations) forApply(o k4allv1alpha1.RemediationOption, by k4allv1alpha1.RemediationTrigger, node string) (*record, applyState) {
	id := remediation.ID(o.Remediation, o.Target, node, rm.hop)
	r := rm.byID[id]
	switch {
	case r == nil || remediation.Done(r.Phase):
		return &record{Observed: remediation.Observed{RemediationRecordStatus: k4allv1alpha1.RemediationRecordStatus{
			ID: id, Remediation: o.Remediation, Target: o.Target, Node: node, Hop: rm.hop, By: by}}}, toApply
	case r.Phase == k4allv1alpha1.RemediationApplied:
		return r, applied
	case r.Phase == k4allv1alpha1.RemediationFailed:
		return r, applyFailed
	}
	return r, applying
}

// hasAskFix tells whether a finding has a change a person may approve: an
// option in mode ask that changes something.
func (rm *remediations) hasAskFix(f readiness.Finding) bool {
	for _, o := range f.Remediations {
		if o.Mode == k4allv1alpha1.RemediationModeAsk && rm.entry(o.Remediation).Changes() {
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
		Object: o.Target, Message: cut(o.Remediation + " failed: " + why), Remediations: []k4allv1alpha1.RemediationOption{o}},
		Node: f.Node, Pods: f.Pods}
}

// holdNext says why the next node is not cordoned: what its live check
// found that holds it (in.Readiness), once the answers are counted, or the
// remediations being applied for it. A finding that blocks holds it unless
// an Accept answers it or a remediation is applied for it; with
// drain.confirmDisruptions a finding that disrupts waits for an answer too,
// unless its options are all off. While something holds the node nothing
// new is applied for it. Then the remediations its answers choose are
// applied (Remediating) and their readyWhen awaited; then it is cordoned.
// Before v0.7.0 only budgets that never allow a disruption (k4all#87) and
// pods that declare no controller (k4all#99) held it, and their words
// stay. A single node is not drained: nothing holds it, but the
// remediations answered for it (vm-stop-start) run before its hop.
func holdNext(in Input, status *k4allv1alpha1.ClusterUpgradeStatus, rm *remediations) string {
	i := nextPending(*status)
	if i < 0 || in.Readiness == nil {
		return ""
	}
	n := &status.Nodes[i]
	nr := in.Readiness.Node(n.Name)
	if nr == nil {
		return ""
	}
	w := rm.weigh(in, n.Name, nr.Single || len(in.Nodes) <= 1)
	held, want, pending, remedied := w.held, w.want, w.pending, w.remedied

	if len(held) > 0 {
		h := in.Readiness.HoldOf(held)
		n.Message, n.Blockers, n.Reason = h.Message, h.Blockers, k4allv1alpha1.NodeReasonDrainBlocked
		if w.waits {
			n.Reason = k4allv1alpha1.NodeReasonWaitingForApproval
		}
		if h.Waiting {
			return n.Name + " waits for an answer: " + n.Message
		}
		// v0.6.1's words for the budgets and the bare pods: "cp-0 cannot be
		// drained: ...".
		if strings.HasPrefix(n.Message, budgetsPhrase) || strings.HasPrefix(n.Message, barePodsPhrase) {
			return n.Name + " " + n.Message
		}
		return n.Name + " is held: " + n.Message
	}
	if len(want)+len(pending) == 0 {
		return ""
	}
	names := make([]string, 0, len(want)+len(pending))
	for _, r := range want {
		rm.apply(r)
		names = append(names, recordText(r))
	}
	for _, r := range pending {
		names = append(names, recordText(r))
	}
	if len(remedied) > readiness.MaxFindings {
		remedied = remedied[:readiness.MaxFindings]
	}
	n.Reason, n.Blockers = k4allv1alpha1.NodeReasonRemediating, remedied
	n.Message = cut("applying " + strings.Join(names, ", ") + " before its drain")
	return n.Name + " waits for its remediations: " + n.Message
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

// weigh answers each finding that may hold node (single: a single node,
// which nothing holds) and lists what it comes to.
func (rm *remediations) weigh(in Input, node string, single bool) *weighing {
	w := &weighing{waits: true, seen: map[string]bool{}}
	confirm := in.Spec.Drain.ConfirmDisruptions
	for _, f := range in.Readiness.Holding(node, true) {
		holds := !single && (f.Severity == k4allv1alpha1.FindingBlocks || (confirm && f.Severity == k4allv1alpha1.FindingDisrupts))
		a := rm.answer(f, node)
		switch {
		case a.chosen != nil:
			w.remedy(rm, f, a, node)
		case a.accepted, !holds:
		case f.Severity == k4allv1alpha1.FindingDisrupts && allOff(f):
		default:
			w.held = append(w.held, f)
			if f.Severity != k4allv1alpha1.FindingDisrupts && !rm.hasAskFix(f) {
				w.waits = false
			}
		}
	}
	// A change applied for the node that its findings no longer name (it
	// took effect) is still awaited.
	for _, r := range rm.list {
		if r.Node == node && r.Hop == rm.hop && r.Phase == k4allv1alpha1.RemediationApplying && !w.seen[r.ID] {
			w.seen[r.ID] = true
			w.pending = append(w.pending, r)
		}
	}
	return w
}

// remedy counts finding f, whose answer a chooses a remediation: applied
// already, to apply, awaited, or failed (then it holds the node, unless an
// Accept answers it too).
func (w *weighing) remedy(rm *remediations, f readiness.Finding, a answer, node string) {
	r, state := rm.forApply(*a.chosen, a.by, node)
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

// answerWhileDraining applies at once the remediations the answers choose
// for the blockers of node n while it drains (refused evictions, with the
// options of the node's findings): an approval given then, or a mode auto.
func answerWhileDraining(in Input, n *k4allv1alpha1.NodeUpgradeStatus, rm *remediations) {
	for _, b := range previous(in, n.Name).Blockers {
		a := rm.answer(readiness.Finding{Finding: b, Node: n.Name}, n.Name)
		if a.chosen == nil {
			continue
		}
		if r, state := rm.forApply(*a.chosen, a.by, n.Name); state == toApply {
			rm.apply(r)
		}
	}
}

// acceptedBarePods are pods with the ones that declare no controller and
// that an answer of acknowledge lets go (Accept: the drain deletes them),
// marked to be evicted.
func acceptedBarePods(pods []drainpkg.Pod, node string, rm *remediations) []drainpkg.Pod {
	out := make([]drainpkg.Pod, 0, len(pods))
	for _, p := range pods {
		if p.NoController {
			o := k4allv1alpha1.RemediationOption{Remediation: readiness.AcknowledgeID,
				Target: k4allv1alpha1.ObjectRef{Kind: "Pod", Namespace: p.Namespace, Name: p.Name}}
			for _, ap := range rm.in.Spec.Approvals {
				if rm.answers(ap, o, node, readiness.KindBarePod) {
					p.NoController = false
				}
			}
		}
		out = append(out, p)
	}
	return out
}

// recordText names a record in messages: "<remediation> on <target>".
func recordText(r *record) string {
	return r.Remediation + " on " + refName(r.Target)
}

func refName(ref k4allv1alpha1.ObjectRef) string {
	name := ref.Name
	if ref.Namespace != "" {
		name = ref.Namespace + "/" + name
	}
	return ref.Kind + " " + name
}

// cut keeps a status message within readiness.MaxMessage characters.
func cut(msg string) string {
	r := []rune(msg)
	if len(r) <= readiness.MaxMessage {
		return msg
	}
	return string(r[:readiness.MaxMessage-1]) + "…"
}

// NoteRemediationFailed marks the record id, which an ApplyRemediation of
// this reconcile could not write (why: a refusal of its primitive, or the
// API server's, e.g. forbidden), Failed, and its node held by a
// RemediationFailed finding (Blocks) about the target: an Accept lets the
// node go without it, the retry annotation applies it again.
func NoteRemediationFailed(in Input, status *k4allv1alpha1.ClusterUpgradeStatus, id, why string) {
	var rec *k4allv1alpha1.RemediationRecordStatus
	for i := range status.Remediations {
		if status.Remediations[i].ID == id {
			rec = &status.Remediations[i]
		}
	}
	if rec == nil {
		return
	}
	rec.Phase, rec.Message = k4allv1alpha1.RemediationFailed, cut(remediation.ApplyFailedPrefix+why)
	f := k4allv1alpha1.Finding{Severity: k4allv1alpha1.FindingBlocks, Kind: readiness.KindRemediationFailed, Object: rec.Target,
		Message: cut(rec.Remediation + " failed: " + why)}
	for i := range status.Nodes {
		n := &status.Nodes[i]
		if n.Name != rec.Node {
			continue
		}
		n.Blockers = append([]k4allv1alpha1.Finding{f}, n.Blockers...)
		if n.Phase == k4allv1alpha1.NodeUpgradePending {
			n.Reason, n.Message = k4allv1alpha1.NodeReasonDrainBlocked, f.Message
			status.Message = n.Name + " is held: " + k4allv1alpha1.DrainReadinessLine(f)
		}
	}
	setBlocked(in, status)
}

// NoteRestoreFailed marks the record id, which a RestoreRemediation of this
// reconcile could not put back (why), Failed in its restore: its node is
// Failed with reason RestoreFailed, the upgrade Failed, until the retry or
// restore annotation.
func NoteRestoreFailed(in Input, status *k4allv1alpha1.ClusterUpgradeStatus, id, why string) {
	for i := range status.Remediations {
		rec := &status.Remediations[i]
		if rec.ID != id {
			continue
		}
		rec.Phase, rec.Message = k4allv1alpha1.RemediationFailed, cut(remediation.RestoreFailedPrefix+why)
		msg := "k4all could not put back " + rec.Remediation + " on " + refName(rec.Target) + ": " + why
		for j := range status.Nodes {
			if n := &status.Nodes[j]; n.Name == rec.Node && n.Phase != k4allv1alpha1.NodeUpgradeDraining && n.Phase != k4allv1alpha1.NodeUpgradeUpgrading {
				n.Phase, n.Reason, n.Message = k4allv1alpha1.NodeUpgradeFailed, k4allv1alpha1.NodeReasonRestoreFailed, cut(msg)
			}
		}
		status.Phase, status.Message = k4allv1alpha1.ClusterUpgradeFailed, rec.Node+": "+msg
	}
	setConditions(in, status, string(k4allv1alpha1.NodeReasonRestoreFailed))
}

// NoteRecord sets the phase and message of the record id after its action
// ran: Superseded when a restore left a changed leaf alone, the message of
// what the action did otherwise.
func NoteRecord(status *k4allv1alpha1.ClusterUpgradeStatus, id string, phase k4allv1alpha1.RemediationPhase, message string) {
	for i := range status.Remediations {
		if rec := &status.Remediations[i]; rec.ID == id {
			if phase != "" {
				rec.Phase = phase
			}
			if message != "" {
				rec.Message = cut(message)
			}
		}
	}
}

// DropRecord removes the record id from status: an ApplyRemediation that
// did not get through for now (a conflict), applied again next time.
func DropRecord(status *k4allv1alpha1.ClusterUpgradeStatus, id string) {
	out := status.Remediations[:0]
	for _, r := range status.Remediations {
		if r.ID != id {
			out = append(out, r)
		}
	}
	status.Remediations = out
}
