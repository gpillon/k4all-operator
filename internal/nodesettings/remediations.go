package nodesettings

import (
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/readiness"
	"github.com/gpillon/k4all-operator/internal/remediation"
	"github.com/gpillon/k4all-operator/internal/remediation/ledger"
)

// The readiness and the remediations of the rollout (gpillon/k4all-operator
// #61), as a ClusterUpgrade's: before the step of a node that drains, its
// live check holds it on every finding that blocks, unless an answer lets
// it go or a remediation is applied for it; the change is put back once the
// node has its settings. The decisions are internal/remediation/ledger's;
// this file binds them to the rollout: its approvals
// (spec.nodes.rollout.approvals of the settings hash), its hop
// (nodes-<settings hash>), when a node is in its step and done, and where
// the outcome goes in status.nodes and the condition. A finding that
// disrupts never waits: the rollout has no confirmDisruptions.

// Reasons of the NodeSettingsRollout condition from the readiness and the
// remediations; DrainBlocked is v0.6.1's.
const (
	ReasonDrainBlocked       = string(k4allv1alpha1.NodeReasonDrainBlocked)
	ReasonWaitingForApproval = string(k4allv1alpha1.NodeReasonWaitingForApproval)
	ReasonRemediating        = string(k4allv1alpha1.NodeReasonRemediating)
	ReasonRestoring          = string(k4allv1alpha1.NodeReasonRestoring)
	ReasonRestoreFailed      = string(k4allv1alpha1.NodeReasonRestoreFailed)
	// ReasonUpgradeInProgress: a ClusterUpgrade runs, or has changes to
	// put back; the rollout waits for it.
	ReasonUpgradeInProgress = "UpgradeInProgress"
	// ReasonNetworkChangeInWork: a NetworkBridge or a ClusterNetwork is in
	// the middle of a change; the rollout waits for it, as an upgrade does.
	ReasonNetworkChangeInWork = k4allv1alpha1.ReasonNetworkChangeInWork
	// ReasonControlPlaneJoining: a control plane joins the cluster; the
	// rollout waits for it, as an upgrade does.
	ReasonControlPlaneJoining = "ControlPlaneJoining"
)

// The phrases drain.BlockedMessage starts with: the rollout's message says
// "<node> cannot be drained: ...", as in v0.6.1.
const (
	budgetsPhrase  = "cannot be drained: "
	barePodsPhrase = "runs pods that declare no controller: "
)

// Actions of the remediations, besides the node steps.
const (
	// ApplyRemediation writes Record's remediation on its target, with the
	// record, for Node's drain (internal/remediation).
	ApplyRemediation ActionKind = "ApplyRemediation"
	// RestoreRemediation puts back what Record changed on its target
	// (compare and restore) and removes the record.
	RestoreRemediation ActionKind = "RestoreRemediation"
)

// rolloutNodes is where the rollout's nodes stand, for their records.
type rolloutNodes map[string]Node

func (r rolloutNodes) Has(node string) bool { _, ok := r[node]; return ok }

// InFlight tells whether node is in its rollout step.
func (r rolloutNodes) InFlight(node string) bool {
	_, ok := r[node].Annotations[StepAnnotation]
	return ok
}

func (r rolloutNodes) Done(node, hop string) bool {
	n, ok := r[node]
	return ok && nodeDone(n, hop)
}

// NodeDone tells whether node, of nodes, is done with the rollout hop
// (nodes-<settings hash>): it reports the hop's settings hash applied, is
// Ready, and is out of its step (uncordoned by k4all). A record's restore
// waits for it (restoreWhen reads it as node.done).
func NodeDone(nodes []Node, node, hop string) bool {
	for _, n := range nodes {
		if n.Name == node {
			return nodeDone(n, hop)
		}
	}
	return false
}

func nodeDone(n Node, hop string) bool {
	hash := remediation.RolloutHash(hop)
	return hash != "" && n.Ready && !StepRunning(n.Annotations) && applied(n) == hash
}

// approvals are spec.nodes.rollout.approvals.
func approvals(spec *k4allv1alpha1.NodesConfig) []k4allv1alpha1.NodeRolloutApproval {
	if spec == nil || spec.Rollout == nil {
		return nil
	}
	return spec.Rollout.Approvals
}

// halted tells whether the rollout starts no step soon: paused, waiting
// for a ClusterUpgrade, a network change or a new control plane, for a person's word about a node
// that was rolled back, or with settings it cannot roll out (kubelet-config
// missing, settings that do not fit). The records of a node not in its step
// are then put back at once.
func (d *decision) halted() bool {
	if d.in.UpgradeBusy != "" || d.in.NetworkBusy != "" || d.in.JoinBusy != "" || d.in.KubeletConfigMissing {
		return true
	}
	if d.in.Spec != nil && d.in.Spec.Rollout != nil && d.in.Spec.Rollout.Paused {
		return true
	}
	return slices.ContainsFunc(d.nodes, d.rolledBack) || d.unfit() != ""
}

// newLedger is the ledger of this Decide: the rollout's records, the
// approvals of the desired settings hash. A node gone takes its records
// back at once (it will not finish a step), and a failed restore is tried
// again at each Decide, without an annotation. The retry annotations are for
// the fixes whose apply failed, with the ClusterUpgrade's rules.
func (d *decision) newLedger() *ledger.Ledger {
	nodes := rolloutNodes{}
	for _, n := range d.in.Nodes {
		nodes[n.Name] = n
	}
	return ledger.New(ledger.Input{
		Catalog:       d.in.Catalog,
		Records:       d.in.Records,
		Approvals:     remediation.RolloutApprovals(approvals(d.in.Spec), d.hash),
		ApprovedAt:    d.in.ApprovedAt,
		Hop:           remediation.RolloutHop(d.hash),
		Halted:        d.halted(),
		Gone:          true,
		Nodes:         nodes,
		Now:           d.in.Now,
		RetryRestores: true,
		Retry:         d.in.Retry,
		RetryIDs:      d.in.RetryRecords,
		Offered:       d.offeredOn,
	})
}

// hold tells whether node i, whose step drains, is held before its
// cordon: by what its live check found (in.Readiness) once the answers are
// counted, or by the remediations applied for it. A finding that blocks
// holds it unless an Accept answers it or a remediation is applied for it:
// DrainBlocked, WaitingForApproval when every one has a change to approve.
// Then the remediations its answers choose are applied (Remediating) and
// their readyWhen awaited; then the step starts. The budgets and the pods
// that declare no controller keep v0.6.1's words, the messages of the other
// findings before them.
func (d *decision) hold(i int) bool {
	n, ps := d.nodes[i], &d.status.PerNode[i]
	if d.in.Readiness == nil || d.in.Readiness.Node(n.Name) == nil {
		return false
	}
	nx := d.rm.Next(d.in.Readiness.Holding(n.Name, true), n.Name, func(f readiness.Finding) bool {
		return f.Severity == k4allv1alpha1.FindingBlocks
	})
	if len(nx.Held) > 0 {
		h := d.in.Readiness.HoldOf(nx.Held)
		ps.Message, ps.Blockers = h.Message, h.Blockers
		reason := ReasonDrainBlocked
		if nx.Waits {
			reason = ReasonWaitingForApproval
		}
		msg := n.Name + " is held: " + h.Message
		if strings.HasPrefix(h.Message, budgetsPhrase) || strings.HasPrefix(h.Message, barePodsPhrase) {
			msg = n.Name + " " + h.Message
		}
		d.block(reason, msg)
		return true
	}
	if len(nx.Remediations) == 0 {
		return false
	}
	ps.Blockers = nx.Remedied
	ps.Message = ledger.Cut("applying " + strings.Join(nx.Remediations, ", ") + " before its drain")
	d.setPhase(k4allv1alpha1.NodeRolloutRolling, ReasonRemediating, n.Name+" waits for its remediations: "+ps.Message)
	return true
}

// offeredOn are node's latest findings, with their options: of this
// reconcile's readiness check, and its last blockers.
func (d *decision) offeredOn(node string) []k4allv1alpha1.Finding {
	out := append([]k4allv1alpha1.Finding(nil), d.previousBlockers(node)...)
	if d.in.Readiness == nil {
		return out
	}
	for _, f := range d.in.Readiness.Cluster {
		out = append(out, f.Finding)
	}
	if n := d.in.Readiness.Node(node); n != nil {
		for _, f := range n.Findings {
			out = append(out, f.Finding)
		}
	}
	return out
}

// previousBlockers are the blockers the last status listed for node: the
// refused evictions of its drain, with their options.
func (d *decision) previousBlockers(node string) []k4allv1alpha1.Finding {
	if d.in.Previous == nil {
		return nil
	}
	for _, ps := range d.in.Previous.PerNode {
		if ps.Name == node {
			return ps.Blockers
		}
	}
	return nil
}

// finishRecords writes the records into the status, the nodes they hold
// and the rollout's phase: Blocked with RestoreFailed on a failed restore
// (k4all tries again; no step starts meanwhile), Rolling with Restoring
// while k4all puts things back after the last node. Records done go once
// the rollout is Idle.
func (d *decision) finishRecords() {
	byNode := map[string]*k4allv1alpha1.NodeSettingsStatus{}
	for i := range d.status.PerNode {
		byNode[d.status.PerNode[i].Name] = &d.status.PerNode[i]
	}
	failed, restoring := false, false
	for _, o := range d.rm.Owed() {
		ps := byNode[o.Node]
		switch {
		case o.Failed:
			failed = true
			if ps != nil && !d.rm.InFlight(o.Node) {
				ps.Message = ledger.Cut(o.Message)
			}
		default:
			restoring = true
			if ps != nil && ps.Phase == PhaseDone && ps.Message == "" {
				ps.Message = o.Message
			}
		}
	}
	switch {
	case failed && d.status.Rollout.CurrentNode == "":
		d.block(ReasonRestoreFailed, d.rm.Gate())
	case restoring && d.status.Rollout.Phase == k4allv1alpha1.NodeRolloutIdle:
		d.setPhase(k4allv1alpha1.NodeRolloutRolling, ReasonRestoring, d.rm.Gate())
	}
	d.status.Remediations = d.rm.Status(d.status.Rollout.Phase == k4allv1alpha1.NodeRolloutIdle)
	for _, a := range d.rm.Actions() {
		rec := a.Record
		kind := ApplyRemediation
		if a.Kind == ledger.Restore {
			kind = RestoreRemediation
		}
		d.recordActions = append(d.recordActions, Action{Kind: kind, Node: a.Node, Remediation: &rec})
	}
}

// ReadinessPlan is what the rollout's readiness check of this reconcile is
// about.
type ReadinessPlan struct {
	// Next is the node whose step drains and starts now, when nothing
	// holds it: its live check, with dry-run evictions of its pods, comes
	// before Decide. "" when none: a node in its step, a step that does not
	// drain, a single node, or nothing to do.
	Next string
	// NoReboot: Next's step restarts kubelet and reboots nothing
	// (drain-restart).
	NoReboot bool
	// Done are the nodes that have the settings.
	Done []string
}

// PlanReadiness says what the readiness check of this reconcile is about,
// from the state Decide works from (in.Readiness is not read). The records'
// conditions are read on this check's facts: it plans as if they held, so
// that the node a restore lets start next is checked with its dry runs.
// Decide, with the check, is the one that waits.
func PlanReadiness(in Input) ReadinessPlan {
	in.Readiness = nil
	records := make([]remediation.Observed, len(in.Records))
	for i, o := range in.Records {
		o.Ready, o.Restored, o.RestoreWhen, o.Failure = true, true, true, ""
		records[i] = o
	}
	in.Records = records
	r := Decide(in)
	var p ReadinessPlan
	for _, a := range r.Actions {
		if a.Kind == Start && a.Step != nil && a.Step.Class.Drains() && len(in.Nodes) > 1 {
			p.Next, p.NoReboot = a.Node, a.Step.Class == DrainRestart
		}
	}
	if r.Status != nil {
		for _, ps := range r.Status.PerNode {
			if ps.Phase == PhaseDone {
				p.Done = append(p.Done, ps.Name)
			}
		}
	}
	return p
}

// NoteRefusedEvictions adds to the status of node, in its step, why its
// evictions were refused (refused: the drain's words, unchanged since
// v0.5), and lists them as blockers (readiness.Result.EvictionRefused),
// with the options of the node's findings: an answer to one is applied at
// the next reconcile, while the drain goes on, up to its timeout.
func NoteRefusedEvictions(r *Result, node string, refused []string, blockers []k4allv1alpha1.Finding) {
	if r.Status == nil {
		return
	}
	if len(refused) > 0 {
		why := strings.Join(refused, "; ")
		for i := range r.Status.PerNode {
			if r.Status.PerNode[i].Name == node {
				r.Status.PerNode[i].Message += "; " + why
			}
		}
		r.Status.Rollout.Message += "; " + why
	}
	for i := range r.Status.PerNode {
		if ps := &r.Status.PerNode[i]; ps.Name == node && ps.Phase == PhaseDraining && len(blockers) > 0 {
			// A remediation that failed stays first: its answers let the node go.
			ps.Blockers = append(ledger.RemediationFailedOnly(ps.Blockers), blockers...)
		}
	}
}

// failedWaysOut is what lets a node go on whose remediation failed.
const failedWaysOut = "the retry annotation on the ClusterConfig applies it again, an Accept goes on without it, an approval of another fix applies that one"

// NoteRemediationFailed marks the record id, which an ApplyRemediation of
// this reconcile could not write (why: a refusal of its primitive, or the
// API server's, e.g. forbidden), Failed, and its node held by a
// RemediationFailed finding (Blocks) about the target: an Accept lets the
// node go without it, the retry annotation applies it again.
func NoteRemediationFailed(r *Result, id, why string) {
	if r.Status == nil {
		return
	}
	rec, f, ok := ledger.NoteApplyFailed(r.Status.Remediations, id, why)
	if !ok {
		return
	}
	for i := range r.Status.PerNode {
		ps := &r.Status.PerNode[i]
		if ps.Name != rec.Node {
			continue
		}
		ps.Blockers = append([]k4allv1alpha1.Finding{f}, ps.Blockers...)
		if ps.Phase == PhasePending {
			ps.Message = f.Message
			r.setPhase(k4allv1alpha1.NodeRolloutBlocked, ReasonDrainBlocked, ps.Name+" is held: "+k4allv1alpha1.DrainReadinessLine(f))
		}
	}
}

// NoteRestoreFailed marks the record id, which a RestoreRemediation of this
// reconcile could not put back (why), Failed in its restore: the rollout is
// Blocked with reason RestoreFailed, and k4all tries again at the next
// reconcile.
func NoteRestoreFailed(r *Result, id, why string) {
	if r.Status == nil {
		return
	}
	rec, msg, ok := ledger.NoteRestoreFailed(r.Status.Remediations, id, why, ". Let k4all-operator change it")
	if !ok {
		return
	}
	for i := range r.Status.PerNode {
		if ps := &r.Status.PerNode[i]; ps.Name == rec.Node && ps.Phase != PhaseDraining && ps.Phase != PhaseApplying {
			ps.Message = ledger.Cut(msg)
		}
	}
	if r.Status.Rollout.CurrentNode == "" {
		r.setPhase(k4allv1alpha1.NodeRolloutBlocked, ReasonRestoreFailed, rec.Node+": "+msg+": k4all tries again, and no node starts until it is back")
	}
}

// NoteRecord sets the phase and message of the record id after its action
// ran: Superseded when a restore left a changed leaf alone, the message of
// what the action did otherwise.
func NoteRecord(r *Result, id string, phase k4allv1alpha1.RemediationPhase, message string) {
	if r.Status != nil {
		ledger.NoteRecord(r.Status.Remediations, id, phase, message)
	}
}

// DropRecord removes the record id: an ApplyRemediation that did not get
// through for now (a conflict), applied again next time.
func DropRecord(r *Result, id string) {
	if r.Status != nil {
		r.Status.Remediations = ledger.DropRecord(r.Status.Remediations, id)
	}
}

// setPhase sets the rollout's phase, and the condition's reason and
// message, after Decide.
func (r *Result) setPhase(phase, reason, message string) {
	r.Status.Rollout.Phase, r.Status.Rollout.Message = phase, message
	if r.Condition != nil {
		r.Condition.Reason, r.Condition.Message = reason, message
		r.Condition.Status = metav1.ConditionFalse
		if phase == k4allv1alpha1.NodeRolloutIdle {
			r.Condition.Status = metav1.ConditionTrue
		}
	}
}
