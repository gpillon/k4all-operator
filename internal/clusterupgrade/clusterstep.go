package clusterupgrade

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/readiness"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The cluster step of a ClusterUpgrade (k4all#300, "Managed mode: the
// request and the answer"): the last step of a path to a cluster patch. The
// operator writes upgrade-target: <cluster patch> on the sync node, and
// nothing else: no cordon, no upgrade-cordoned, no draining label, no
// eviction. k4all-upgrade on that node syncs the cluster patch's manifest
// (upgrade-phase: SYNC) and answers upgrade-done: <cluster patch>. The step
// is done when that answer is there and the cluster's ReleaseManifest is at
// the cluster patch or after it; then the operator removes upgrade-target
// and upgrade-done. A node's release never becomes a cluster patch.

// Node types (the node-type annotation) of a control plane.
const (
	nodeTypeBootstrap = "bootstrap"
	nodeTypeControl   = "control"
)

// SyncNode is the one answer to "which Node is the sync node": the node
// whose k4all-upgrade syncs a release manifest into the cluster, and so the
// node the operator asks for a cluster patch. It keeps no state and reads
// the Nodes only:
//
//  1. The candidates are the Nodes annotated node-type: bootstrap. When
//     there is none, they are all the control planes: the Nodes annotated
//     bootstrap or control, and those the control-plane label names. An
//     external node is none.
//  2. The sync node is the first Ready candidate by name. A Node that is
//     being deleted is not Ready.
//  3. With no Ready candidate there is no sync node (name is ""), and wait
//     says why: a wait, never a failure.
//
// A bootstrap Node that is there and not Ready is not passed by: the admin
// deletes the Node of a lost machine, and then rule 1 gives the control
// planes. fallback is true when the sync node is no bootstrap node, and the
// status says so.
//
// Nothing else here depends on the node that created the cluster: a request
// in flight is found by its annotations, on whatever node carries it.
func SyncNode(nodes []Node) (name string, fallback bool, wait string) {
	var bootstrap, control []Node
	for _, n := range byName(nodes) {
		if n.External {
			continue // no k4all-upgrade runs there
		}
		role := n.Annotations[k4allv1alpha1.NodeTypeAnnotation]
		if role == nodeTypeBootstrap {
			bootstrap = append(bootstrap, n)
		}
		if role == nodeTypeBootstrap || role == nodeTypeControl || n.ControlPlane {
			control = append(control, n)
		}
	}
	candidates, what := bootstrap, "no bootstrap node"
	if len(bootstrap) == 0 {
		candidates, what = control, "no control plane"
	}
	var out []string
	for _, n := range candidates {
		switch {
		case n.Deleting:
			out = append(out, n.Name+" is being deleted")
		case !n.Ready:
			out = append(out, n.Name+" is not Ready")
		default:
			return n.Name, len(bootstrap) == 0, ""
		}
	}
	if len(candidates) == 0 {
		return "", false, "no Node is a control plane: nothing can sync the manifest"
	}
	return "", false, what + " can sync the manifest: " + strings.Join(out, ", ")
}

// byName is nodes in the plain string order of their names.
func byName(nodes []Node) []Node {
	out := append([]Node(nil), nodes...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// clusterRequest tells whether a Node carries the request of a cluster step:
// an upgrade-target with no upgrade-cordoned. A hop's target is written
// only on a node the operator cordoned, and that mark stays until the hop's
// Finish removes both.
func clusterRequest(n Node) bool {
	return n.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation] != "" &&
		n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] == ""
}

// SyncInWork says what of a manifest sync is in work on the nodes, "" when
// nothing: on any Node, the request of a cluster step, or the phase SYNC or
// HOLD (a sync k4all-upgrade runs, on the operator's request or on its own,
// or anything of an upgrade that stopped there). The node-settings rollout
// starts nothing while it says something (k4all#300, "One large thing at a
// time"); the network rollout does the same, but for a HOLD with no request
// (HoldPhase).
func SyncInWork(nodes []Node) string {
	sorted := byName(nodes)
	for _, n := range sorted {
		if clusterRequest(n) {
			return fmt.Sprintf("node %s is asked for the cluster patch %s", n.Name, n.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation])
		}
	}
	for _, n := range sorted {
		switch n.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation] {
		case hostSync:
			return fmt.Sprintf("node %s syncs a release manifest (%s)", n.Name, hostSync)
		case hostHold:
			return fmt.Sprintf("node %s is in %s: %s", n.Name, hostHold, holdWayOut)
		}
	}
	return ""
}

// NotStarted tells whether the node n carries the request of a cluster step
// that it had the time to read, and has not started: no sync runs there. It
// may not be Ready, its agent may not run, it may wait for something, or it
// refused the target. Nothing gives such a request up by time (noAnswer), so
// the undo of a network change that nobody confirmed goes past it: that
// change may be why the node does not answer. status says since when the
// request is there.
func NotStarted(status k4allv1alpha1.ClusterUpgradeStatus, n Node, now time.Time) bool {
	if !clusterRequest(n) || same(n.Annotations[k4allv1alpha1.NodeUpgradeDoneAnnotation], n.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]) {
		return false
	}
	switch n.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation] {
	case "", hostAbandoned, hostPreflight:
	case hostHold:
		// A refused target is the one HOLD in which nothing was applied.
		if k4allv1alpha1.NodeUpgradeReason(n.Annotations[k4allv1alpha1.NodeUpgradeReasonAnnotation]) != k4allv1alpha1.NodeReasonTargetRejected {
			return false
		}
	default:
		return false
	}
	for _, s := range status.Nodes {
		if s.Name == n.Name {
			// With no time, the status that had it was lost: the request is
			// older than this one.
			read := s.StartedAt == nil || now.Sub(s.StartedAt.Time) >= 2*agentPeriod
			return read && (s.Phase == k4allv1alpha1.NodeUpgradeUpgrading || s.Reason == k4allv1alpha1.NodeReasonTargetRejected)
		}
	}
	return false
}

// CNISwitchInWork says that a CNI switch is in work, "" when none is: any
// Node carries the cni-switch annotation with a value. The value is never
// read. The words are k4all-upgrade's.
func CNISwitchInWork(nodes []Node) string {
	for _, n := range byName(nodes) {
		if n.Annotations[k4allv1alpha1.NodeCNISwitchAnnotation] != "" {
			return fmt.Sprintf("a CNI switch is in work (node %s)", n.Name)
		}
	}
	return ""
}

// startClusterStep asks the sync node for the cluster patch release, when
// nothing holds the step; else it says in the status what the step waits
// for, and returns waits. Waiting changes nothing: it is no failure, and the
// next reconcile looks again.
func startClusterStep(in Input, nodes []Node, status *k4allv1alpha1.ClusterUpgradeStatus, release string,
	rm *remediations) (actions []Action, waits bool) {
	if i := abandonedSync(in, nodes, release); i >= 0 {
		n := &status.Nodes[i]
		n.Phase, n.Reason = k4allv1alpha1.NodeUpgradeFailed, k4allv1alpha1.NodeReasonAbandoned
		n.Message = "upgrade-target was removed before the sync of " + release + " was done"
		if nodes[i].Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation] == hostAbandoned {
			// k4all-upgrade gave the sync up on the node, and says so.
			n.Message = cut(hostMessage(nodes[i], "the sync of "+release+" was abandoned on the node"))
		}
		status.Phase, status.Message = k4allv1alpha1.ClusterUpgradeFailed, n.Name+": "+n.Message+wayOn(*n)
		return nil, false
	}
	if in.Spec.Paused {
		status.Phase = k4allv1alpha1.ClusterUpgradePaused
		return nil, false
	}
	sync, fallback, noSync := SyncNode(nodes)
	at := -1
	for i, n := range nodes {
		if n.Name == sync && sync != "" {
			at = i
		}
	}
	if w := clusterStepWait(in, nodes, status, release, syncChoice{node: sync, wait: noSync}, rm); w.message != "" {
		status.Message = release + ": " + w.message
		if at >= 0 {
			noteWait(&status.Nodes[at], w)
		}
		return nil, true
	}
	n := &status.Nodes[at]
	started := metav1.NewTime(in.Now)
	n.Phase, n.StartedAt, n.CompletedAt, n.DrainStartedAt = k4allv1alpha1.NodeUpgradeUpgrading, &started, nil, nil
	n.Message = "asked for the cluster patch " + release
	status.Message = fmt.Sprintf("%s: asked %s to sync the cluster patch", release, n.Name) + fallbackNote(n.Name, fallback)
	return []Action{{Kind: SetTarget, Node: n.Name, Release: release}}, false
}

// manifestHeld says that the operator holds components of the release, with
// the release controller's own message.
func manifestHeld(in Input) string {
	return "the operator holds components, the release is not settled: " + in.ManifestHeld
}

// notSettled says why the manifest at the cluster patch is not the end of
// the sync, "" when it is: the operator holds components, or a component
// failed or still changes.
func notSettled(in Input) string {
	switch {
	case in.ManifestHeld != "":
		return manifestHeld(in)
	case in.ManifestUnsettled != "":
		return "the release is not settled: " + in.ManifestUnsettled +
			" (repair the component or set it Unmanaged; emptying spec.targetRelease takes the request back)"
	}
	return ""
}

// neverSettled tells whether the cluster step to release counts as done by
// the manifest alone although it never was: the last status does not have
// it done, the release is not settled, and a node still says that its
// upgrade stopped (HOLD) or was given up (ABANDONED). So a sync that was
// held, taken back and asked for again is not Succeeded at once on the
// manifest it left: the node is asked, and its answer ends the step when the
// release is settled. A step the last status has done stays done: a
// component that fails later does not open a finished upgrade again. And
// with no such node the manifest is enough, as for a cluster that got there
// otherwise.
func neverSettled(in Input, nodes []Node, release string) bool {
	h := previousHop(in, release)
	if wasDone := h.ClusterPatch && h.Phase == k4allv1alpha1.HopDone; wasDone || notSettled(in) == "" {
		return false
	}
	for _, n := range nodes {
		if phase := n.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation]; phase == hostAbandoned || phase == hostHold {
			return true
		}
	}
	return false
}

// fallbackNote says that name syncs in place of the bootstrap node.
func fallbackNote(name string, fallback bool) string {
	if !fallback {
		return ""
	}
	return fmt.Sprintf(" (no Node is annotated as the bootstrap node: %s, the first Ready control plane by name, syncs)", name)
}

// syncChoice is SyncNode's answer: the sync node, or why there is none. syncs:
// a sync runs on a node already, and what waits is a part of it (operatorTry).
type syncChoice struct {
	node, wait string
	syncs      bool
}

// stepWait is what the cluster step waits for before the sync node is
// asked: no message when nothing; the cluster findings among it, which the
// sync node lists as its blockers; answer when an approval is all it takes.
type stepWait struct {
	message  string
	blockers []k4allv1alpha1.Finding
	answer   bool
}

// noteWait says in n, the sync node, what the cluster step waits for.
func noteWait(n *k4allv1alpha1.NodeUpgradeStatus, w stepWait) {
	if n.Reason != "" {
		return
	}
	n.Message, n.Blockers = cut(w.message), w.blockers
	if w.answer {
		n.Reason = k4allv1alpha1.NodeReasonWaitingForApproval
	}
}

// clusterStepWait says what the cluster step waits for before the sync node
// is asked. The checks are an upgrade's without the drain (k4all#300,
// "Checks: the same as an upgrade, without the drain"): nothing of one
// node's drain or reboot counts, nor the wait for budgets to settle. With no
// release, the nodes' releases are not asked.
func clusterStepWait(in Input, nodes []Node, status *k4allv1alpha1.ClusterUpgradeStatus, release string, sync syncChoice,
	rm *remediations) stepWait {
	if wait, i := waitFor(nodes); wait != "" {
		if i >= 0 && !nodes[i].Ready {
			status.Nodes[i].Reason = k4allv1alpha1.NodeReasonNotReady
		}
		return stepWait{message: wait}
	}
	image := release
	if in.Graph != nil {
		if r, ok := in.Graph.Find(release); ok && r.ImageRelease != "" {
			image = r.ImageRelease
		}
	}
	for _, n := range nodes {
		if n.External {
			continue
		}
		// A node that is behind gets its hops first (the path); one that is
		// ahead holds cluster patches for the whole cluster.
		if got := n.Annotations[k4allv1alpha1.NodeReleaseAnnotation]; release != "" && !same(got, image) {
			if after(got, image) {
				// No hop goes back: the cluster patch never comes to this
				// cluster.
				return stepWait{message: fmt.Sprintf("node %s runs %s, and %s is a cluster patch of %s: choose a release of %s",
					n.Name, got, release, image, got)}
			}
			return stepWait{message: fmt.Sprintf("node %s reports %s, every node must run %s", n.Name, got, image)}
		}
	}
	for _, n := range nodes {
		// A node in auto or manual mode sets no other mark while it
		// downloads its image. ABANDONED is no work: it stays after a hop
		// was given up. PREFLIGHT is a hop that has not started, and may
		// itself wait for what is in work in the cluster: waiting for it
		// could make the two wait for each other. A HOLD on the sync node
		// does not hold a new request: k4all-upgrade supersedes a held sync,
		// or says why it cannot.
		phase := n.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation]
		switch {
		case phase == "" || phase == hostAbandoned || phase == hostPreflight || (n.Name == sync.node && phase == hostHold) ||
			(sync.syncs && phase == hostSync):
		case phase == hostHold:
			return stepWait{message: fmt.Sprintf("node %s is in %s: %s", n.Name, hostHold, holdWayOut)}
		default:
			return stepWait{message: fmt.Sprintf("waiting for the upgrade that %s runs on its own (%s)", n.Name, phase)}
		}
	}
	switch {
	case in.RolloutBusy != "":
		return stepWait{message: rolloutBusyMessage(in.RolloutBusy)}
	case in.NetworkBusy != "":
		return stepWait{message: in.NetworkBusy}
	case in.JoinBusy != "":
		return stepWait{message: in.JoinBusy}
	case rm.Gate() != "":
		return stepWait{message: rm.Gate()}
	case in.ManifestHeld != "":
		return stepWait{message: manifestHeld(in)}
	case sync.node == "":
		return stepWait{message: sync.wait}
	}
	held, answer := clusterFindingsHeld(in, sync.node)
	if len(held) == 0 {
		return stepWait{}
	}
	lines := make([]string, 0, len(held))
	for _, f := range held {
		lines = append(lines, k4allv1alpha1.DrainReadinessLine(f))
	}
	what := "held by the cluster: "
	if answer {
		what = "waits for an answer before the sync: "
	}
	return stepWait{message: what + strings.Join(lines, "; "), blockers: held, answer: answer}
}

// clusterFindingsHeld are the cluster findings of this reconcile's check
// that hold the cluster step, and whether an answer is all they wait for:
//
//   - Those that block (a node not Ready, Ceph not healthy), unless an
//     approval of this upgrade with decision Accept names one of the
//     finding's options for the sync node, as for a hop.
//   - With drain.confirmDisruptions, those that disrupt (a Ceph pool that
//     stops while an OSD is away), until an approval of this upgrade names
//     one of the finding's options, for the sync node or for no node. As
//     for a node's findings, one whose options are all off does not wait;
//     nor does one with no option, which nobody could answer.
//
// Without confirmDisruptions the findings that disrupt are in the report,
// for the admin to read before the upgrade is started, and hold nothing.
func clusterFindingsHeld(in Input, sync string) (held []k4allv1alpha1.Finding, answer bool) {
	if in.Readiness == nil {
		return nil, false
	}
	answer = true
	for _, f := range in.Readiness.Cluster {
		switch {
		case len(held) == readiness.MaxFindings:
		case f.Severity == k4allv1alpha1.FindingBlocks && !approved(in, f, sync, true):
			held, answer = append(held, f.Finding), false
		case f.Severity == k4allv1alpha1.FindingDisrupts && in.Spec.Drain.ConfirmDisruptions &&
			answerable(f) && !approved(in, f, sync, false):
			held = append(held, f.Finding)
		}
	}
	return held, answer && len(held) > 0
}

// answerable tells whether finding f has an option that is not off.
func answerable(f readiness.Finding) bool {
	for _, o := range f.Remediations {
		if o.Mode != k4allv1alpha1.RemediationModeOff {
			return true
		}
	}
	return false
}

// approved tells whether an approval of this upgrade (for targetRelease)
// names one of f's options. A finding that blocks (blocks) needs the
// decision Accept and the sync node by name, as Ceph's gate does for a
// node's hop. One that disrupts takes any decision (its option, the
// catalog's acknowledge, changes nothing: the approval is the answer) for
// the sync node or for no node.
func approved(in Input, f readiness.Finding, node string, blocks bool) bool {
	for _, a := range in.Spec.Approvals {
		switch {
		case a.Release != in.Spec.TargetRelease:
			continue
		case blocks && (a.EffectiveDecision() != k4allv1alpha1.ApprovalAccept || a.Node != node):
			continue
		case !blocks && a.Node != "" && a.Node != node:
			continue
		}
		for _, o := range f.Remediations {
			if o.Remediation == a.Remediation && o.Target == a.Target {
				return true
			}
		}
	}
	return false
}

// abandonedSync is the node that gave the cluster patch release up
// (gaveUpSync): the step stops, as a hop does, until the retry annotation
// asks again; a new targetRelease starts over too. -1 when there is none.
func abandonedSync(in Input, nodes []Node, release string) int {
	if in.Retry {
		return -1
	}
	return gaveUpSync(in, nodes, release)
}

// abandonedAfterApply tells whether the cluster step to release was given up
// after its apply: it is not done although the manifest names release. The
// retry annotation asks again from here, as after any abandon.
func abandonedAfterApply(in Input, nodes []Node, release string) bool {
	return gaveUpSync(in, nodes, release) >= 0
}

// gaveUpSync is the node that this request asked for the cluster patch
// release, and whose request is gone although the step is not done (gaveUp),
// -1 when there is none.
//
// A node that an older operator asked says it with the last status (asked, or
// failed there) and its phase. k4all-upgrade's clear-hold --abandon removes
// the request itself and says ABANDONED; between the two, in either order,
// the node still says HOLD. Without its phase nothing tells it from a step
// that was done or taken back, in a pass whose status write was lost.
func gaveUpSync(in Input, nodes []Node, release string) int {
	return slices.IndexFunc(nodes, func(n Node) bool {
		if asked, _ := askedFor(n); asked != "" {
			return gaveUp(in, n) && same(asked, release)
		}
		phase := n.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation]
		if in.Previous.CurrentHop != release || phase != hostAbandoned && phase != hostHold {
			return false
		}
		prev := previous(in, n.Name)
		return prev.Phase == k4allv1alpha1.NodeUpgradeUpgrading || prev.Phase == k4allv1alpha1.NodeUpgradeFailed &&
			(prev.Reason == k4allv1alpha1.NodeReasonHostHold || prev.Reason == k4allv1alpha1.NodeReasonTargetRejected ||
				prev.Reason == k4allv1alpha1.NodeReasonAbandoned)
	})
}

// moveClusterStep moves on the request of a cluster step that node carries.
// wanted is the cluster patch the path ends with ("" when it ends with
// none: the upgrade stopped, the target changed, or the cluster patch is
// blocked now). While the request is on the node the upgrade is not
// Succeeded, also when the manifest is at the cluster patch already: the
// node has not answered, and may still say HOLD.
func moveClusterStep(in Input, node Node, status *k4allv1alpha1.ClusterUpgradeStatus, i int, wanted string) (actions []Action, waits bool) {
	n := &status.Nodes[i]
	target := node.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]
	answered := same(node.Annotations[k4allv1alpha1.NodeUpgradeDoneAnnotation], target)
	synced := !older(syncedRelease(in, status.NodeRelease), target)
	takeBack := []Action{{Kind: ClearRequest, Node: n.Name}}
	completed := metav1.NewTime(in.Now)
	n.StartedAt, n.CompletedAt, n.DrainStartedAt = previous(in, n.Name).StartedAt, &completed, nil

	// Done: the node answered, and the manifest says the same. A node's
	// release is its image's and never reaches a cluster patch, so the
	// manifest's imageTag stands in for it here. The upgrade is Succeeded
	// once the request is off the node: at the next reconcile.
	stillWanted := same(wanted, target) || graphUnreadable(in)
	if why := notSettled(in); answered && synced && why != "" && stillWanted {
		// Components the operator holds are not applied, and one that
		// failed or still changes is not the release: the manifest is at
		// the cluster patch, and the release is not settled. The request
		// stays until it is, as long as the plan still asks for it: a
		// target that was emptied or changed takes it back, as it does for
		// a sync that has not started.
		n.Phase, n.CompletedAt = k4allv1alpha1.NodeUpgradeUpgrading, nil
		n.Message = cut(why)
		reopenClusterStep(in, status, target)
		status.Phase = k4allv1alpha1.ClusterUpgradeProgressing
		status.Message = fmt.Sprintf("%s: %s answered upgrade-done; %s", target, n.Name, why)
		return nil, true
	}
	if answered && synced {
		if status.Phase == k4allv1alpha1.ClusterUpgradeSucceeded {
			status.Phase = k4allv1alpha1.ClusterUpgradeProgressing
			status.Message = fmt.Sprintf("%s: synced; taking the request off %s", target, n.Name)
		}
		return takeBack, false
	}
	// How long the request has been on the node, as far as the status
	// tells. Before one period of the agent the node may not have read it:
	// a HOLD it shows is what an earlier sync left, with that sync's
	// message, and no answer to this request.
	var waited time.Duration
	if n.StartedAt != nil {
		waited = in.Now.Sub(n.StartedAt.Time)
	}
	unread := n.StartedAt != nil && waited < agentPeriod
	// ABANDONED is what an earlier hop left on the node: no answer to this
	// request.
	held := n.HostPhase == hostHold && !unread
	running := n.HostPhase != "" && n.HostPhase != hostHold && n.HostPhase != hostAbandoned && n.HostPhase != hostPreflight
	rejected := k4allv1alpha1.NodeUpgradeReason(node.Annotations[k4allv1alpha1.NodeUpgradeReasonAnnotation]) == k4allv1alpha1.NodeReasonTargetRejected
	switch {
	case !stillWanted && !running:
		// Not started, or stopped: a request the plan no longer makes is
		// taken back at once, so a held sync is superseded by what the plan
		// asks for now, at the next reconcile.
		return takeBack, false
	case held && rejected && in.Retry:
		// The retry annotation asks again a node that refused the target:
		// nothing was applied there.
		status.Message = fmt.Sprintf("%s: asking %s again", target, n.Name)
		return takeBack, false
	}
	n.Phase, n.CompletedAt = k4allv1alpha1.NodeUpgradeUpgrading, nil
	n.Message = "syncs the cluster patch " + target
	if !stillWanted {
		status.Phase = k4allv1alpha1.ClusterUpgradeProgressing
		status.Message = fmt.Sprintf("stopping after %s finishes the sync of %s", n.Name, target)
		return nil, false
	}
	reopenClusterStep(in, status, target)
	status.Phase = k4allv1alpha1.ClusterUpgradeProgressing
	switch {
	case held:
		n.Phase, n.Reason = k4allv1alpha1.NodeUpgradeFailed, k4allv1alpha1.NodeReasonHostHold
		if rejected {
			n.Reason = k4allv1alpha1.NodeReasonTargetRejected
		}
		n.Message = hostMessage(node, "k4all-upgrade stopped the sync")
		status.Phase, status.Message = k4allv1alpha1.ClusterUpgradeFailed, n.Name+": "+n.HostPhase+": "+n.Message
	case answered:
		status.Message = fmt.Sprintf("%s: %s answered upgrade-done; waiting for the cluster's ReleaseManifest to be at %s", target, n.Name, target)
	case !running:
		// A sync that waits on the node sets no phase: it says why in
		// upgrade-message.
		status.Message = fmt.Sprintf("%s: waiting for %s to start the sync of the cluster patch", target, n.Name)
		if why := node.Annotations[k4allv1alpha1.NodeUpgradeMessageAnnotation]; why != "" && n.HostPhase != hostHold {
			n.Message = cut(why)
			status.Message = fmt.Sprintf("%s: %s has not started the sync of the cluster patch: %s", target, n.Name, why)
		}
		status.Message += noAnswer(node, waited)
	default:
		status.Message = fmt.Sprintf("%s: %s syncs the cluster patch (%s)", target, n.Name, n.HostPhase)
	}
	return nil, false
}

// HoldPhase is the upgrade-phase of a node whose upgrade or sync stopped and
// waits for a person. Alone on a node, with no request and no cordon, it
// changes nothing by itself, and it does not hold a network change: the undo
// of a change nobody confirmed must run while it lasts, since the person who
// would end the HOLD may reach the node only after that undo.
const HoldPhase = hostHold

// holdWayOut says what a HOLD on a node is and how it ends: it never ends by
// itself.
const holdWayOut = "its upgrade stopped and waits for a person (k4all-upgrade status on the node says why; " +
	"k4all-upgrade resume or clear-hold --abandon there ends it)"

// agentPeriod is the longest time between two passes of k4all-upgrade's agent
// on a node: its timer runs every minute, with a delay of up to 20 seconds.
const agentPeriod = 90 * time.Second

// noAnswer is what the message of a request that has not started adds: that
// the node is not Ready, and, once the agent had two periods to answer, how
// long the request has waited and how it is taken back. Nothing gives the
// request up by time: the node may be off for an hour and sync when it is
// back.
func noAnswer(node Node, waited time.Duration) string {
	out := ""
	if !node.Ready {
		out = fmt.Sprintf("; %s is not Ready", node.Name)
	}
	if waited < 2*agentPeriod {
		return out
	}
	return out + fmt.Sprintf("; asked %s ago (emptying spec.targetRelease takes the request back)", ago(waited))
}

// ago is d in whole minutes, hours from one hour on, days from two days on:
// a message with it changes that often.
func ago(d time.Duration) string {
	count := func(n int, unit string) string {
		if n == 1 {
			return "1 " + unit
		}
		return fmt.Sprintf("%d %ss", n, unit)
	}
	switch {
	case d < time.Hour:
		return count(int(d/time.Minute), "minute")
	case d < 48*time.Hour:
		return count(int(d/time.Hour), "hour")
	}
	return count(int(d/(24*time.Hour)), "day")
}

// reopenClusterStep keeps the cluster step to release in progress in the
// path while its request is on a node: plan takes it as done as soon as the
// manifest is at release, and the step is done only when the node answered.
func reopenClusterStep(in Input, status *k4allv1alpha1.ClusterUpgradeStatus, release string) {
	status.CurrentHop = release
	for i := range status.Path {
		h := &status.Path[i]
		if !h.ClusterPatch || !same(h.Release, release) || h.Phase != k4allv1alpha1.HopDone {
			continue
		}
		h.Phase, h.CompletedAt = k4allv1alpha1.HopInProgress, nil
		if h.StartedAt = previousHop(in, h.Release).StartedAt; h.StartedAt == nil {
			started := metav1.NewTime(in.Now)
			h.StartedAt = &started
		}
	}
}
