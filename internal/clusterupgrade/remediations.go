package clusterupgrade

import (
	"strings"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	drainpkg "github.com/gpillon/k4all-operator/internal/drain"
	"github.com/gpillon/k4all-operator/internal/readiness"
	"github.com/gpillon/k4all-operator/internal/remediation"
	"github.com/gpillon/k4all-operator/internal/remediation/ledger"
)

// The remediations of a ClusterUpgrade: which answer (an approval of the
// upgrade, a mode of the ClusterConfig) lets a finding go, which change
// k4all applies before a node's cordon, and when it puts it back. The
// decisions are internal/remediation/ledger's, shared with the
// node-settings rollout; this file binds them to the upgrade: its approvals
// (spec.approvals of targetRelease), its hop (a release), when a node is in
// flight and done, and where the outcome goes in the status. Decide stays
// pure: the controller reads the records from their targets and their
// conditions from the readiness check (Input.Records), then runs the
// ApplyRemediation and RestoreRemediation actions.

// remediations is the ledger of this Decide, bound to the upgrade.
type remediations struct {
	*ledger.Ledger
}

// upgradeNodes is where the upgrade's nodes stand, for their records.
type upgradeNodes map[string]Node

func (u upgradeNodes) Has(node string) bool { _, ok := u[node]; return ok }

// InFlight tells whether the operator has cordoned node for a hop.
func (u upgradeNodes) InFlight(node string) bool {
	n, ok := u[node]
	return ok && n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != ""
}

func (u upgradeNodes) Done(node, hop string) bool {
	n, ok := u[node]
	return ok && nodeDone(n, hop)
}

// newRemediations is the ledger of this Decide for hop ("" when the upgrade
// has none to run): paused or stopped, the records of a node not yet
// cordoned are put back at once. Stopped is no hop to run with the graph
// read (targetRelease emptied, reached or lowered), not a graph that cannot
// be read now.
func newRemediations(in Input, hop string) *remediations {
	nodes := upgradeNodes{}
	for _, n := range in.Nodes {
		nodes[n.Name] = n
	}
	stopped := hop == "" && (in.Graph != nil || in.Spec.TargetRelease == "")
	return &remediations{Ledger: ledger.New(ledger.Input{
		Catalog:    in.Catalog,
		Records:    in.Records,
		Approvals:  remediation.UpgradeApprovals(in.Spec.Approvals, in.Spec.TargetRelease),
		ApprovedAt: in.ApprovedAt,
		Hop:        hop,
		Halted:     in.Spec.Paused || stopped,
		Nodes:      nodes,
		Now:        in.Now,
		Retry:      in.Retry,
		RetryIDs:   in.RetryRecords,
		Offered:    func(node string) []k4allv1alpha1.Finding { return offeredOn(in, node) },
		Restore:    in.Restore,
	})}
}

// offeredOn are node's latest findings, with their options: the cluster's
// and the node's of this reconcile's readiness check, else of the previous
// report, and the node's blockers while it drains (refused evictions with
// the options of its findings).
func offeredOn(in Input, node string) []k4allv1alpha1.Finding {
	var out []k4allv1alpha1.Finding
	switch {
	case in.Readiness != nil:
		for _, f := range in.Readiness.Cluster {
			out = append(out, f.Finding)
		}
		if n := in.Readiness.Node(node); n != nil {
			for _, f := range n.Findings {
				out = append(out, f.Finding)
			}
		}
	case in.Previous.Readiness != nil:
		out = append(out, in.Previous.Readiness.Cluster...)
		for _, n := range in.Previous.Readiness.Nodes {
			if n.Name == node {
				out = append(out, n.Findings...)
			}
		}
	}
	for _, n := range in.Previous.Nodes {
		if n.Name == node {
			out = append(out, n.Blockers...)
		}
	}
	return out
}

// actions are the ledger's actions as the upgrade's.
func (rm *remediations) actions() []Action {
	out := make([]Action, 0, len(rm.Actions()))
	for _, a := range rm.Actions() {
		rec := a.Record
		kind := ApplyRemediation
		if a.Kind == ledger.Restore {
			kind = RestoreRemediation
		}
		out = append(out, Action{Kind: kind, Node: a.Node, Record: &rec})
	}
	return out
}

// NodeDone tells whether node, of nodes, is done with hop: Ready, not in a
// hop of the operator, and running hop's release or a newer one. A
// record's restore waits for it (restoreWhen reads it as node.done).
func NodeDone(nodes []Node, node, hop string) bool {
	for _, n := range nodes {
		if n.Name == node {
			return nodeDone(n, hop)
		}
	}
	return false
}

func nodeDone(n Node, hop string) bool {
	release := n.Annotations[k4allv1alpha1.NodeReleaseAnnotation]
	return n.Ready && n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] == "" && release != "" && !older(release, hop)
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
	for _, o := range rm.Owed() {
		n := byNode[o.Node]
		switch {
		case o.Failed:
			if n != nil && !rm.InFlight(o.Node) {
				n.Phase, n.Reason, n.Message = k4allv1alpha1.NodeUpgradeFailed, k4allv1alpha1.NodeReasonRestoreFailed, cut(o.Message)
			}
			status.Phase, status.Message = k4allv1alpha1.ClusterUpgradeFailed, o.Node+": "+o.Message
		default:
			restoring = true
			if n != nil && n.Reason == "" {
				n.Reason, n.Message = k4allv1alpha1.NodeReasonRestoring, o.Message
			}
		}
	}
	if restoring && (status.Phase == k4allv1alpha1.ClusterUpgradeSucceeded || status.Phase == k4allv1alpha1.ClusterUpgradeIdle) {
		status.Phase, status.Message = k4allv1alpha1.ClusterUpgradeProgressing, rm.Gate()
	}
	ended := status.Phase == k4allv1alpha1.ClusterUpgradeSucceeded || status.Phase == k4allv1alpha1.ClusterUpgradeIdle
	status.Remediations = rm.Status(ended)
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
	single := nr.Single || len(in.Nodes) <= 1
	confirm := in.Spec.Drain.ConfirmDisruptions
	nx := rm.Next(in.Readiness.Holding(n.Name, true), n.Name, func(f readiness.Finding) bool {
		return !single && (f.Severity == k4allv1alpha1.FindingBlocks || (confirm && f.Severity == k4allv1alpha1.FindingDisrupts))
	})

	if len(nx.Held) > 0 {
		h := in.Readiness.HoldOf(nx.Held)
		n.Message, n.Blockers, n.Reason = h.Message, h.Blockers, k4allv1alpha1.NodeReasonDrainBlocked
		if nx.Waits {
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
	if len(nx.Remediations) == 0 {
		return ""
	}
	n.Reason, n.Blockers = k4allv1alpha1.NodeReasonRemediating, nx.Remedied
	n.Message = cut("applying " + strings.Join(nx.Remediations, ", ") + " before its drain")
	return n.Name + " waits for its remediations: " + n.Message
}

// answerWhileDraining applies at once the remediations the answers choose
// for the blockers of node n while it drains (refused evictions, with the
// options of the node's findings): an approval given then, or a mode auto.
// It returns the RemediationFailed findings of the changes whose apply
// failed for n in this hop and that an answer still asks for: n lists them
// first among its blockers, DrainBlocked, while its drain goes on.
func answerWhileDraining(in Input, n *k4allv1alpha1.NodeUpgradeStatus, rm *remediations) []k4allv1alpha1.Finding {
	return rm.AnswerWhileDraining(previous(in, n.Name).Blockers, n.Name)
}

// heldWhileDraining lists failed, the RemediationFailed findings of node n
// while it drains, as its blockers (DrainBlocked), and says the first in
// its message: the drain goes on, up to its timeout, until an Accept, the
// retry annotation (applied again, the drain restarted) or an Apply
// approval of another option (applied at once).
func heldWhileDraining(n *k4allv1alpha1.NodeUpgradeStatus, failed []k4allv1alpha1.Finding) {
	if len(failed) == 0 {
		return
	}
	n.Blockers, n.Reason = failed, k4allv1alpha1.NodeReasonDrainBlocked
	n.Message = cut(n.Message + "; " + failed[0].Message + " (" + failedWaysOut + ")")
}

// fixesInPlace starts, in the message of a node that failed, the changes
// made for its drain that stay in place: a retry drains it again and needs
// them.
const fixesInPlace = "; still in place for it: "

// nameFixesInPlace has the message of node n, which failed in its hop, name
// the changes that stay in place and when they go back.
func nameFixesInPlace(n *k4allv1alpha1.NodeUpgradeStatus, rm *remediations) {
	n.Message, _, _ = strings.Cut(n.Message, fixesInPlace) // of the last pass
	if names := rm.InPlace(n.Name); names != "" {
		n.Message = ledger.CutBefore(n.Message, fixesInPlace+names+" (put back after its hop, or when spec.targetRelease is emptied)")
	}
}

// failedWaysOut is what lets a node go on whose remediation failed.
const failedWaysOut = "the retry annotation applies it again, an Accept goes on without it, an approval of another fix applies that one"

// acceptedBarePods are pods with the ones that declare no controller and
// that an answer of acknowledge lets go (Accept: the drain deletes them),
// marked to be evicted.
func acceptedBarePods(pods []drainpkg.Pod, node string, rm *remediations) []drainpkg.Pod {
	return rm.AcceptedBarePods(pods, node)
}

// cut keeps a status message within readiness.MaxMessage characters.
func cut(msg string) string { return ledger.Cut(msg) }

// NoteRemediationFailed marks the record id, which an ApplyRemediation of
// this reconcile could not write (why: a refusal of its primitive, or the
// API server's, e.g. forbidden), Failed, and its node held by a
// RemediationFailed finding (Blocks) about the target: an Accept lets the
// node go without it, the retry annotation applies it again.
func NoteRemediationFailed(in Input, status *k4allv1alpha1.ClusterUpgradeStatus, id, why string) {
	rec, f, ok := ledger.NoteApplyFailed(status.Remediations, id, why)
	if !ok {
		return
	}
	for i := range status.Nodes {
		n := &status.Nodes[i]
		if n.Name != rec.Node {
			continue
		}
		n.Blockers = append([]k4allv1alpha1.Finding{f}, n.Blockers...)
		switch n.Phase {
		case k4allv1alpha1.NodeUpgradePending:
			n.Reason, n.Message = k4allv1alpha1.NodeReasonDrainBlocked, f.Message
			status.Message = n.Name + " is held: " + k4allv1alpha1.DrainReadinessLine(f)
		case k4allv1alpha1.NodeUpgradeDraining:
			n.Reason = k4allv1alpha1.NodeReasonDrainBlocked
		}
	}
	setBlocked(in, status, false)
}

// NoteRestoreFailed marks the record id, which a RestoreRemediation of this
// reconcile could not put back (why), Failed in its restore: its node is
// Failed with reason RestoreFailed, the upgrade Failed, until the retry or
// restore annotation.
func NoteRestoreFailed(in Input, status *k4allv1alpha1.ClusterUpgradeStatus, id, why string) {
	if rec, msg, ok := ledger.NoteRestoreFailed(status.Remediations, id, why,
		". Let k4all-operator change it, then set the retry annotation"); ok {
		for j := range status.Nodes {
			if n := &status.Nodes[j]; n.Name == rec.Node && n.Phase != k4allv1alpha1.NodeUpgradeDraining && n.Phase != k4allv1alpha1.NodeUpgradeUpgrading {
				n.Phase, n.Reason, n.Message = k4allv1alpha1.NodeUpgradeFailed, k4allv1alpha1.NodeReasonRestoreFailed, cut(msg)
			}
		}
		status.Phase, status.Message = k4allv1alpha1.ClusterUpgradeFailed, rec.Node+": "+msg
	}
	setConditions(in, status, outcome{failed: string(k4allv1alpha1.NodeReasonRestoreFailed)})
}

// NoteRecord sets the phase and message of the record id after its action
// ran: Superseded when a restore left a changed leaf alone, the message of
// what the action did otherwise.
func NoteRecord(status *k4allv1alpha1.ClusterUpgradeStatus, id string, phase k4allv1alpha1.RemediationPhase, message string) {
	ledger.NoteRecord(status.Remediations, id, phase, message)
}

// DropRecord removes the record id from status: an ApplyRemediation that
// did not get through for now (a conflict), applied again next time.
func DropRecord(status *k4allv1alpha1.ClusterUpgradeStatus, id string) {
	status.Remediations = ledger.DropRecord(status.Remediations, id)
}
