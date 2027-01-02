// Package clusterupgrade decides the next step of a ClusterUpgrade from the
// cluster's nodes and the upgrade graph. It does no I/O: the controller reads
// the Nodes, runs the returned actions and writes the returned status.
package clusterupgrade

import (
	"cmp"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	drainpkg "github.com/gpillon/k4all-operator/internal/drain"
	"github.com/gpillon/k4all-operator/internal/external"
	"github.com/gpillon/k4all-operator/internal/nodesettings"
	"github.com/gpillon/k4all-operator/internal/readiness"
	"github.com/gpillon/k4all-operator/internal/remediation"
	"github.com/gpillon/k4all-operator/internal/remediation/ledger"
	"github.com/gpillon/k4all-operator/internal/upgradegraph"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Node is what Decide needs of a cluster Node.
type Node struct {
	Name          string
	Annotations   map[string]string
	Ready         bool
	Unschedulable bool
	// ControlPlane: the Node has the label node-role.kubernetes.io/control-plane.
	// Deleting: it has a deletionTimestamp. Only SyncNode reads the two.
	ControlPlane bool
	Deleting     bool
	// KubeletVersion: status.nodeInfo.kubeletVersion.
	KubeletVersion string
	// External: not installed with k4all. No hop is asked of it, and it has
	// no release (externalAside); it counts where any node does: for Ready,
	// and as a place for the pods of a drain.
	External bool
}

// ActionKind is a change the controller makes to a Node.
type ActionKind string

const (
	// AskDownload writes upgrade-download: Release, whose image the node
	// downloads before its cordon. ForgetDownload takes it back.
	AskDownload    ActionKind = "AskDownload"
	ForgetDownload ActionKind = "ForgetDownload"
	// Cordon the node, mark it upgrade-cordoned and label it draining.
	Cordon ActionKind = "Cordon"
	// Evict the pods the drain moves off the node.
	Evict ActionKind = "Evict"
	// Write upgrade-target: Release, the hop k4all-upgrade runs. For a
	// cluster step, on the sync node and alone: Release is the cluster patch
	// whose manifest k4all-upgrade syncs, with no Cordon before it.
	SetTarget ActionKind = "SetTarget"
	// Uncordon the node past its reboot, mark it upgrade-cordoned: released
	// and remove the draining label.
	Uncordon ActionKind = "Uncordon"
	// Uncordon the node if the operator cordoned it, clear the
	// upgrade-target, upgrade-done and upgrade-cordoned annotations, and
	// upgrade-asked but with KeepAsked, and remove the draining label.
	Finish ActionKind = "Finish"
	// NoteAsked writes upgrade-asked for the step Release that the node was
	// asked for already: by an older operator, or before spec.targetRelease
	// was changed while the step goes on.
	NoteAsked ActionKind = "NoteAsked"
	// ForgetAsked removes upgrade-asked from a node whose step was given up:
	// the request that asked for it is over, or a person retries; or the step
	// is done after all.
	ForgetAsked ActionKind = "ForgetAsked"
	// EvictSelf evicts the operator's own pod (Pods) from the node it
	// drained, so the leader moves before the node's reboot (k4all#97).
	EvictSelf ActionKind = "EvictSelf"
	// ApplyRemediation writes Record's remediation on its target, with the
	// record, for Node's drain (internal/remediation).
	ApplyRemediation ActionKind = "ApplyRemediation"
	// RestoreRemediation puts back what Record changed on its target
	// (compare and restore) and removes the record.
	RestoreRemediation ActionKind = "RestoreRemediation"
	// ClearRequest removes upgrade-target and upgrade-done from the node
	// that was asked for a cluster patch, and touches nothing else there:
	// that node was never cordoned, marked or labeled for it.
	ClearRequest ActionKind = "ClearRequest"
	// TryOperator allows a try of the k4all-operator's version Release that
	// did not get Ready: Try is its number, and the release controller makes
	// it. 0 is a person who retries: the count starts at zero, and the first
	// try then comes with its number, as the others. It changes no Node.
	TryOperator ActionKind = "TryOperator"
	// ForgetTries starts that count at zero for a request that is made now:
	// the entry that its sync writes is the first try. It changes no Node.
	ForgetTries ActionKind = "ForgetTries"
)

// Action is one change to one Node.
type Action struct {
	Kind    ActionKind
	Node    string
	Release string   // SetTarget, NoteAsked, AskDownload, TryOperator and ForgetTries only
	Try     int32    // TryOperator only
	Pods    []string // Evict and EvictSelf only: namespace/name
	// KeepAsked, for a Finish: the node is let go, and the request that it
	// gave up still stands.
	KeepAsked bool
	// ApplyRemediation and RestoreRemediation only: the record, as the
	// status has it after this Decide.
	Record *k4allv1alpha1.RemediationRecordStatus
}

// Pod is a pod the drain moves off its node: not a DaemonSet, static or
// finished pod, nor the operator itself.
type Pod = drainpkg.Pod

// PDB is a PodDisruptionBudget with fewer healthy pods than it wants.
type PDB = drainpkg.PDB

// Self is the operator's own pod and its node.
type Self = drainpkg.Self

// Input is the state Decide works from.
type Input struct {
	Spec     k4allv1alpha1.ClusterUpgradeSpec
	Previous k4allv1alpha1.ClusterUpgradeStatus
	Nodes    []Node
	// The pods on the nodes the operator cordoned.
	Pods map[string][]Pod
	// PodDisruptionBudgets short of healthy pods, sorted.
	UnhealthyPDBs []PDB
	// Readiness is this reconcile's readiness check, nil when none ran. It
	// is status.readiness. Before the next node's cordon (PlanReadiness.Next)
	// it is that node's live check, with dry-run evictions: what it finds
	// that blocks holds the node, not cordoned (readiness.Result.Hold).
	Readiness *readiness.Result
	// CheckAsked: a person asked for that check (the check-readiness
	// annotation). One about no release that nobody asked for is for the facts
	// of the remediation records alone, and is not status.readiness.
	CheckAsked bool
	// Graph is nil when it could not be read (GraphErr).
	Graph    *upgradegraph.Graph
	GraphErr error
	GraphURL string
	Now      time.Time
	// Retry asks again for the nodes that failed, and for the remediation
	// records that failed: the retry annotation.
	Retry bool
	// RetryRecords are the remediation records the retry-remediation
	// annotation names: retried alone, no node asked again.
	RetryRecords []string
	// Generation of the ClusterUpgrade, for the conditions.
	Generation int64
	// SelfNode is the node that runs the operator: last among the nodes of
	// its type (k4all#97). Self is the operator's pod there (nil: unknown),
	// SelfEvictTried that this drain of SelfNode evicted it once already.
	SelfNode       string
	Self           *Self
	SelfEvictTried bool
	// Catalog is the remediation catalog of the readiness rules: what each
	// entry does, whether auto may run it, its ready timeout. Nil when the
	// rules do not load: nothing is applied, records are still put back.
	Catalog *readiness.RuleSet
	// Records are the remediation records, rebuilt from their targets and
	// the previous status (remediation.Rebuild), with what their conditions
	// say at this reconcile.
	Records []remediation.Observed
	// ApprovedAt is when spec.approvals was last changed, zero when nobody
	// knows (ledger.Input).
	ApprovedAt time.Time
	// Restore is the restore annotation: a record id, or "all", to put back
	// now whatever restoreWhen says; "" when not set.
	Restore string
	// RolloutBusy names the node-settings rollout's records still on their
	// targets: no node starts until the rollout has put them back (the two
	// never run together). "" when there are none.
	RolloutBusy string
	// ManifestRelease is spec.osImage.imageTag of the cluster's
	// ReleaseManifest: the release whose manifest the cluster last synced.
	// "" when there is no ReleaseManifest, or it names none.
	ManifestRelease string
	// ManifestHeld is the message of the ReleaseManifest's Ready condition
	// while it is False with the reason ManifestHeldReason: the operator
	// leaves components as they are (a CNI half removed, two CNIs present)
	// until a person acts, so the release is not settled. The cluster step
	// waits with that message: it does not start, and it is not done. ""
	// when nothing is held.
	ManifestHeld string
	// ManifestUnsettled is the reason and message of the ReleaseManifest's
	// Ready condition while it is False for components that failed or
	// still change (ManifestUnsettled). k4all-upgrade waits for them before
	// it answers upgrade-done; it answers at once when the cluster already
	// runs the cluster patch (a request made again after a sync that was
	// abandoned with failed components). So the answer does not end the
	// cluster step while this says something. It does not hold the start:
	// the cluster patch may be what repairs the component.
	ManifestUnsettled string
	// NetworkBusy says which NetworkBridge or ClusterNetwork is in the
	// middle of a change (NetworkBusy): no node starts a hop and the cluster
	// step does not start until it is over. "" when none is.
	NetworkBusy string
	// JoinBusy says which control plane joins the cluster: etcd takes a
	// member, and that stops halfway when another control plane reboots. No
	// node starts a hop and the cluster step does not start. "" when none does.
	JoinBusy string
	// Components are the components of the ReleaseManifest that roll out or
	// are Failed (Components), sorted. The next node waits for the first
	// kind, for a time (waitForComponents); the status names the others.
	Components []Component
	// ManifestPaused: the release controller stands still for a hop, or has
	// not looked again since (ManifestPausedReason): Components are from
	// before that hop.
	ManifestPaused bool
	// Operator is the version of the k4all-operator that did not get Ready,
	// with its tries (ReleaseManifest status.operator.wentBack), nil when
	// there is none, or when the release asks for another one now: operatorTry.
	Operator *k4allv1alpha1.OperatorWentBack
	// Ceph is what Rook does with Ceph's daemons, nil without a Ceph of
	// Rook's, and while it does not matter (ReadsCeph): the next node waits
	// for it, for a time (waitForCeph).
	Ceph *CephRollout
	// Agents are the DaemonSet pods, and on a control plane the etcd member,
	// that are not Ready on the node that finished last (LastDone): the next node
	// waits for them, for a time. After that a member still away holds a control
	// plane by its finding (readiness.KindEtcdMemberAway).
	Agents []AgentPod
}

// ManifestHeldReason is the reason of a ReleaseManifest's Ready condition,
// False, while the release controller holds components (its
// componentsHeldReason, which a test of the controller compares with this):
// see Input.ManifestHeld.
const ManifestHeldReason = "ComponentsHeld"

// ManifestInWorkReason is the reason of a ReleaseManifest's Ready condition,
// False, while the release controller works on the components and has not
// looked at all of them: see Input.ManifestUnsettled.
const ManifestInWorkReason = "ComponentsInWork"

// ManifestUnsettled tells whether reason is one the release controller gives
// a ReleaseManifest's Ready condition, False, while a component failed or
// still changes: see Input.ManifestUnsettled. UninstallRefused is none: that
// component waits for a person, and k4all-upgrade takes it as settled.
func ManifestUnsettled(reason string) bool {
	switch reason {
	case "ComponentsFailed", "ComponentsUpgrading", "ComponentsUninstalling", ManifestInWorkReason:
		return true
	}
	return false
}

var roleOrder = map[string]int{"bootstrap": 0, "control": 1, "worker": 2}

// Decide returns the ClusterUpgrade status and the actions to run now. It
// moves at most one node: the one the operator cordoned, or else the next
// one behind the current hop. The last step of a path to a cluster patch is
// the cluster step (clusterstep.go): the sync node is asked for it, and no
// node is cordoned.
func Decide(in Input) (k4allv1alpha1.ClusterUpgradeStatus, []Action) {
	status, actions, why := decide(in)
	// The last report stays until a new check, or until its upgrade is over.
	status.Readiness = in.Previous.Readiness
	if in.Readiness != nil && (in.CheckAsked || in.Readiness.Report.Release != "") {
		report := in.Readiness.Report
		status.Readiness = &report
	} else if reportIsOver(in, status) {
		status.Readiness = nil
	}
	setConditions(in, &status, why)
	return status, actions
}

// decide returns the status, the actions and what the conditions need
// besides the status.
func decide(in Input) (k4allv1alpha1.ClusterUpgradeStatus, []Action, outcome) {
	var letGo []Action
	in.Nodes, letGo = externalAside(in.Nodes)
	nodes := sortedNodes(in.Nodes, in.SelfNode)
	status := observe(in, nodes)

	// In flight: for a hop, the node the operator cordoned; for a cluster
	// step, which cordons nothing, the node that carries its request.
	inFlight, syncing := -1, -1
	for i, n := range nodes {
		switch {
		case n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != "":
			inFlight = i
		case clusterRequest(n):
			syncing = i
		}
	}

	next := plan(in, &status)
	// The cluster step is no hop: no node is behind it, none is cordoned for
	// it, and the records of the hops before it are put back.
	hop := next.hop
	if hop != "" {
		for i := range status.Nodes {
			if !nodes[i].External && older(status.Nodes[i].Release, hop) {
				status.Nodes[i].Phase = k4allv1alpha1.NodeUpgradePending
			}
		}
	}

	status.Phase, status.Message = next.phase, next.message
	rm := newRemediations(in, hop)
	actions, why := advance(in, nodes, flight{hop: inFlight, sync: syncing}, next, &status, rm)
	rm.finish(&status)
	if note := NotInstalled(in, status); note != "" && hop != "" && status.Phase == k4allv1alpha1.ClusterUpgradeProgressing {
		// They hold nothing, and a drain can take one more of their pods.
		status.Message = strings.TrimPrefix(status.Message+"; "+note, "; ")
	}
	actions = slices.Concat(letGo, startsOver(in, actions), askedNotes(in, nodes, status, actions),
		forgetDownloads(in, nodes, status, hop, actions), rm.actions(), actions)
	try, failed, waits := operatorTry(in, nodes, &status, rm)
	if failed {
		why.failed = k4allv1alpha1.ConditionOperatorWentBack
	}
	why.stepWaits = why.stepWaits || waits
	return status, append(actions, try...), why
}

// outcome is what the conditions need besides the status: for a Failed
// upgrade with no failed node, or for which the operator's own update failed
// its last try, the reason of the Failed condition (failed); and whether the
// cluster step waits (stepWaits), to start, or after the node's answer for a
// release that is not settled, which the condition Blocked says.
type outcome struct {
	failed    string
	stepWaits bool
}

// nextStep is what plan found to run next: a hop (hop), the cluster step
// (clusterPatch), or neither, with the phase and message of the upgrade and,
// for a Failed one with no failed node, the reason.
type nextStep struct {
	hop, clusterPatch string
	phase             k4allv1alpha1.ClusterUpgradePhase
	message, reason   string
	// passed: every node runs a release after the target.
	passed bool
}

// flight is the index of the node in flight for a hop (cordoned) and of the
// node that carries the request of a cluster step; -1 when there is none.
type flight struct{ hop, sync int }

// advance moves the node in flight on, or starts the next one, and returns
// the node actions and what the conditions need.
func advance(in Input, nodes []Node, at flight, next nextStep, status *k4allv1alpha1.ClusterUpgradeStatus,
	rm *remediations) ([]Action, outcome) {
	if at.hop < 0 && at.sync < 0 && (next.hop != "" || next.clusterPatch != "") {
		// A step that was given up stops the upgrade, not its node alone:
		// nothing starts on any node, and no change is made for one. The
		// cluster step tells its own.
		if i := gaveUpBefore(in, nodes, next.clusterPatch); i >= 0 && !in.Retry {
			stopped(in, nodes[i], &status.Nodes[i])
			status.Phase, status.Message = k4allv1alpha1.ClusterUpgradeFailed, failedMessage(status.Nodes[i])
			return nil, outcome{}
		}
	}
	if at.hop < 0 && at.sync < 0 && next.clusterPatch != "" {
		actions, waits := startClusterStep(in, nodes, status, next.clusterPatch, rm)
		return actions, outcome{stepWaits: waits}
	}
	if release := pathClusterPatch(*status); at.hop < 0 && at.sync < 0 && next.phase == k4allv1alpha1.ClusterUpgradeSucceeded &&
		!next.passed && release != "" && (abandonedAfterApply(in, nodes, release) || neverSettled(in, nodes, release)) {
		// The manifest names the cluster patch, and the step is not done:
		// the node gave the sync up (clear-hold --abandon, after an apply
		// whose components failed), and nothing is asked until a person
		// retries; or the step never was done, the release is not settled
		// and a node still says HOLD or ABANDONED, and the node is asked. It
		// is open again in the path. Not for a target the nodes went past:
		// that cluster patch no longer comes to them.
		reopenClusterStep(in, status, release)
		status.Phase = k4allv1alpha1.ClusterUpgradeProgressing
		actions, waits := startClusterStep(in, nodes, status, release, rm)
		return actions, outcome{stepWaits: waits}
	}
	if at.hop < 0 && at.sync >= 0 {
		// The request of a cluster step comes to its end, or is taken back,
		// before anything else starts.
		actions, waits := moveClusterStep(in, nodes[at.sync], status, at.sync, pathClusterPatch(*status))
		return actions, outcome{failed: next.reason, stepWaits: waits}
	}
	actions, reason := advanceHop(in, nodes, at, next, status, rm)
	return actions, outcome{failed: reason}
}

// advanceHop is advance for everything but the start of the cluster step.
func advanceHop(in Input, nodes []Node, at flight, next nextStep, status *k4allv1alpha1.ClusterUpgradeStatus,
	rm *remediations) ([]Action, string) {
	hop, reason := next.hop, next.reason
	if at.hop >= 0 {
		// Before the cluster step a node still cordoned is let go, or
		// finishes its hop, as when the upgrade has no hop left.
		return moveInFlight(in, nodes[at.hop], status, at.hop, hop, rm), reason
	}
	if hop == "" {
		return nil, reason
	}
	if in.Spec.Paused {
		status.Phase = k4allv1alpha1.ClusterUpgradePaused
		return nil, ""
	}
	if why := refusesHop(nodes, hop); why != "" {
		status.Phase, status.Message = k4allv1alpha1.ClusterUpgradeFailed, why
		return nil, "NotSynced"
	}
	if wait, i := waitFor(nodes); wait != "" {
		status.Message = hop + ": " + wait
		if i >= 0 && !nodes[i].Ready {
			status.Nodes[i].Reason = k4allv1alpha1.NodeReasonNotReady
		}
		return nil, ""
	}
	if wait := waitForPDBs(in, *status); wait != "" {
		status.Message = hop + ": " + wait
		return nil, ""
	}
	if in.RolloutBusy != "" {
		msg := rolloutBusyMessage(in.RolloutBusy)
		if i := nextPending(*status); i >= 0 {
			status.Nodes[i].Message = cut(msg)
		}
		status.Message = hop + ": " + msg
		return nil, ""
	}
	if busy := cmp.Or(in.NetworkBusy, in.JoinBusy); busy != "" {
		if i := nextPending(*status); i >= 0 {
			status.Nodes[i].Message = cut(busy)
		}
		status.Message = hop + ": " + busy
		return nil, ""
	}
	for _, wait := range []string{waitForAgents(in, *status), waitForLook(in, *status), waitForComponents(in), waitForCeph(in, *status)} {
		if wait != "" {
			status.Message = hop + ": " + wait
			return nil, ""
		}
	}
	// A restore that failed stops the upgrade: nothing new is applied, no
	// node is cordoned, until the retry or restore annotation. A node done
	// with its hop gets its changes back before the next one starts.
	if wait := rm.Gate(); wait != "" {
		status.Message = hop + ": " + wait
		return nil, ""
	}
	// Before the node's live check and the changes made for its drain: they
	// are for a drain that comes next, not after a download of minutes.
	if wait, ask := downloadFirst(in, nodes, status, hop); wait != "" {
		status.Message = hop + ": " + wait
		return ask, ""
	}
	if wait := holdNext(in, status, rm); wait != "" {
		status.Message = hop + ": " + wait
		return nil, ""
	}
	return cordonNext(in, status, hop), ""
}

// rolloutBusyMessage says why the next node waits for the node-settings
// rollout, whose records still on their targets are busy ("<remediation> on
// <target> for <node>"), and what to do.
func rolloutBusyMessage(busy string) string {
	return "waiting for the node-settings rollout to put back what it changed (" + busy + "): it does once that node " +
		"has its settings; if its restore failed (NodeSettingsRollout RestoreFailed), fix the cause and it tries again"
}

// The phrases drain.BlockedMessage starts with.
const (
	budgetsPhrase  = "cannot be drained: "
	barePodsPhrase = "runs pods that declare no controller: "
)

// waitForPDBs names the PodDisruptionBudget the next node waits for. After a
// node finishes its hop its pods start again elsewhere; until every budget
// has its healthy pods back, the next drain would be refused. The wait ends
// settleMinutes after the operator last let a node go (its completedAt):
// after its hop, or after a drain that a Stop ended.
func waitForPDBs(in Input, status k4allv1alpha1.ClusterUpgradeStatus) string {
	var last time.Time
	for _, n := range status.Nodes {
		if n.CompletedAt != nil && n.CompletedAt.After(last) {
			last = n.CompletedAt.Time
		}
	}
	return drainpkg.WaitForPDBs(in.UnhealthyPDBs, last, in.Now, DrainSettings(in.Spec).Settle)
}

// DrainSettings is spec.drain: the timeout (30 minutes when unset), the PDB
// settle time (10 minutes when unset) and continueOnTimeout. The
// node-settings rollout drains with the same ones.
func DrainSettings(spec k4allv1alpha1.ClusterUpgradeSpec) drainpkg.Settings {
	return drainpkg.SettingsFrom(spec.Drain.TimeoutMinutes, spec.Drain.SettleMinutes, spec.Drain.ContinueOnTimeout)
}

// setConditions derives the conditions from the phase, keeping the
// transition times of the previous ones.
func setConditions(in Input, status *k4allv1alpha1.ClusterUpgradeStatus, why outcome) {
	reason := why.failed
	status.Conditions = append([]metav1.Condition(nil), in.Previous.Conditions...)
	set := func(typ string, on bool, reason, message string) {
		c := metav1.Condition{Type: typ, Status: metav1.ConditionFalse, Reason: reason, Message: message,
			ObservedGeneration: in.Generation, LastTransitionTime: metav1.NewTime(in.Now)}
		if on {
			c.Status = metav1.ConditionTrue
		}
		meta.SetStatusCondition(&status.Conditions, c)
	}
	if in.Graph != nil {
		set(k4allv1alpha1.ConditionGraphAvailable, true, "Read", in.GraphURL)
	} else {
		set(k4allv1alpha1.ConditionGraphAvailable, false, "ReadFailed", fmt.Sprint(in.GraphErr))
	}
	phase := string(status.Phase)
	failed := phase
	if status.Phase == k4allv1alpha1.ClusterUpgradeFailed {
		failed = reason
		for _, n := range status.Nodes {
			// The HOLD of the node that waited for the operator's version is
			// not why the upgrade failed: its last try is (operatorTry).
			if n.Phase == k4allv1alpha1.NodeUpgradeFailed && n.Reason != "" &&
				(n.Reason != k4allv1alpha1.NodeReasonHostHold || reason != k4allv1alpha1.ConditionOperatorWentBack) {
				failed = string(n.Reason)
			}
		}
	}
	if failed == "" { // a Condition reason may not be empty
		failed = string(k4allv1alpha1.ClusterUpgradeFailed)
	}
	set(k4allv1alpha1.ConditionProgressing, status.Phase == k4allv1alpha1.ClusterUpgradeProgressing, phase, status.Message)
	set(k4allv1alpha1.ConditionSucceeded, status.Phase == k4allv1alpha1.ClusterUpgradeSucceeded, phase, status.Message)
	set(k4allv1alpha1.ConditionFailed, status.Phase == k4allv1alpha1.ClusterUpgradeFailed, failed, status.Message)
	if in.Readiness != nil {
		reason, message, invalid := in.Readiness.RulesInvalid()
		if !invalid {
			reason = rulesValid
		}
		set(k4allv1alpha1.ConditionRulesInvalid, invalid, reason, message)
	}
	setBlocked(in, status, why.stepWaits)
	setWaitingForNetwork(in, status)
}

// setWaitingForNetwork sets the condition WaitingForNetwork: a network
// change holds the upgrade (in.NetworkBusy) and no node is in its hop or
// asked for a sync. The network rollout waits while the upgrade is
// Progressing or Paused, and the upgrade waits while a network change is in
// its middle or not confirmed: with both, neither would move, and the
// undoing of a change that nobody confirmed could not run. So the one that
// waits says so here, and the network rollout does not wait for it
// (WaitsForNetwork). A node in its hop, or asked for a sync, still keeps
// the network off the nodes: its annotations say that, not this status.
func setWaitingForNetwork(in Input, status *k4allv1alpha1.ClusterUpgradeStatus) {
	on := in.NetworkBusy != "" &&
		(status.Phase == k4allv1alpha1.ClusterUpgradeProgressing || status.Phase == k4allv1alpha1.ClusterUpgradePaused)
	for _, n := range in.Nodes {
		if n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != "" || clusterRequest(n) {
			on = false
		}
	}
	reason, message := string(status.Phase), ""
	if on {
		reason, message = k4allv1alpha1.ReasonNetworkChangeInWork, in.NetworkBusy
	}
	if reason == "" { // a Condition reason may not be empty
		reason = string(k4allv1alpha1.ClusterUpgradeIdle)
	}
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: k4allv1alpha1.ConditionWaitingForNetwork,
		Status: conditionStatus(on), Reason: reason, Message: message, ObservedGeneration: in.Generation,
		LastTransitionTime: metav1.NewTime(in.Now)})
}

// WaitsForNetwork tells whether the upgrade with this status waits for a
// network change (the condition WaitingForNetwork): the network rollout
// then does not read its phase as busy nodes.
func WaitsForNetwork(status k4allv1alpha1.ClusterUpgradeStatus) bool {
	return meta.IsStatusConditionTrue(status.Conditions, k4allv1alpha1.ConditionWaitingForNetwork)
}

// rulesValid is the reason of RulesInvalid False.
const rulesValid = "Valid"

// setBlocked sets the condition Blocked from the nodes' reasons: True while a
// node waits on a blocker or an answer, with that reason. Pending nodes:
// DrainBlocked before the cordon (CephNotHealthy when only Ceph holds it),
// WaitingForApproval, DownloadFailed. A node Draining is DrainBlocked while an eviction is
// refused (NoteRefusedEvictions). The remediations (OP-06) add Remediating
// (Pending), Restoring (Done) and RestoreFailed: a node whose restore failed
// is Failed with reason RestoreFailed, the upgrade Failed, so that neither it
// nor the next node goes on until the retry or restore annotation. While the
// cluster step waits to start (stepWaits) it is True too, with the reason
// ClusterStepWaiting, or CephNotHealthy when only Ceph holds the step: the
// sync node lists the findings that hold it.
func setBlocked(in Input, status *k4allv1alpha1.ClusterUpgradeStatus, stepWaits bool) {
	on, reason := false, string(status.Phase)
	for _, n := range status.Nodes {
		switch n.Reason {
		case k4allv1alpha1.NodeReasonDrainBlocked, k4allv1alpha1.NodeReasonWaitingForApproval,
			k4allv1alpha1.NodeReasonRemediating, k4allv1alpha1.NodeReasonRestoring, k4allv1alpha1.NodeReasonRestoreFailed,
			k4allv1alpha1.NodeReasonDownloadFailed:
			on, reason = true, string(n.Reason)
			if n.Reason == k4allv1alpha1.NodeReasonDrainBlocked && onlyCeph(n.Blockers) {
				reason = k4allv1alpha1.ReasonCephNotHealthy
			}
		}
		if on {
			break
		}
	}
	if !on && stepWaits {
		on, reason = true, k4allv1alpha1.ReasonClusterStepWaiting
		for _, n := range status.Nodes {
			if n.Reason == "" && onlyCeph(n.Blockers) {
				reason = k4allv1alpha1.ReasonCephNotHealthy
			}
		}
	}
	if reason == "" { // a Condition reason may not be empty
		reason = string(k4allv1alpha1.ClusterUpgradeIdle)
	}
	message := ""
	if on {
		message = status.Message
	}
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: k4allv1alpha1.ConditionBlocked,
		Status: conditionStatus(on), Reason: reason, Message: message, ObservedGeneration: in.Generation,
		LastTransitionTime: metav1.NewTime(in.Now)})
}

// onlyCeph tells whether Ceph's health is all that holds a node.
func onlyCeph(blockers []k4allv1alpha1.Finding) bool {
	for _, b := range blockers {
		if b.Kind != readiness.KindCephNotHealthy {
			return false
		}
	}
	return len(blockers) > 0
}

func conditionStatus(on bool) metav1.ConditionStatus {
	if on {
		return metav1.ConditionTrue
	}
	return metav1.ConditionFalse
}

// observe fills in what the nodes and the graph say, before any decision.
func observe(in Input, nodes []Node) k4allv1alpha1.ClusterUpgradeStatus {
	status := k4allv1alpha1.ClusterUpgradeStatus{
		Phase:    k4allv1alpha1.ClusterUpgradeIdle,
		GraphURL: in.GraphURL,
	}
	for _, n := range nodes {
		release := n.Annotations[k4allv1alpha1.NodeReleaseAnnotation]
		prev := previous(in, n.Name)
		status.Nodes = append(status.Nodes, k4allv1alpha1.NodeUpgradeStatus{
			Name:        n.Name,
			Role:        n.Annotations[k4allv1alpha1.NodeTypeAnnotation],
			Release:     release,
			Phase:       k4allv1alpha1.NodeUpgradeDone,
			HostPhase:   n.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation],
			StartedAt:   prev.StartedAt,
			CompletedAt: completedAt(in, n, prev),
			// Of a request that stands, whatever holds the upgrade meanwhile.
			DownloadStartedAt: downloadStartedAt(n, prev),
		})
		if n.External {
			status.Nodes[len(status.Nodes)-1].Message = externalMessage(n)
		}
		if release != "" && (status.NodeRelease == "" || older(release, status.NodeRelease)) {
			status.NodeRelease = release
		}
	}
	status.CurrentRelease = settledRelease(in, status.NodeRelease)
	if in.Graph != nil && status.NodeRelease != "" {
		if r, ok := in.Graph.Find(status.CurrentRelease); ok {
			info := releaseInfo(r)
			status.CurrentReleaseInfo = &info
		}
		synced := syncedRelease(in, status.NodeRelease)
		for _, r := range in.Graph.Newer(status.NodeRelease) {
			if r.ClusterPatch && (!older(synced, r.Version) || after(status.NodeRelease, r.ImageRelease)) {
				// The cluster's manifest is at it, or past it: no sync
				// moves the cluster's release back. Or the nodes are past
				// its image release: it never comes to them.
				continue
			}
			info := releaseInfo(r)
			if hops, err := in.Graph.Plan(status.NodeRelease, r.Version); err == nil {
				for _, h := range hops {
					info.Path = append(info.Path, h.Version)
				}
			}
			status.AvailableReleases = append(status.AvailableReleases, info)
		}
	}
	return status
}

// settledRelease is the cluster's release (status.currentRelease):
// clusterRelease, but while a node syncs that cluster patch, the last status's
// answer. A sync writes the ReleaseManifest first, and its components change
// after that, for minutes: whoever waits for the cluster patch in the status
// would go on too early, and a sync that then stops would have been named all
// the time (k4all-operator#186).
//
// Only the nodes say that a sync is in work. A component that changes, or
// that failed, can do so weeks after it: then the cluster runs the cluster
// patch, whatever the last status said.
func settledRelease(in Input, nodeRelease string) string {
	release := clusterRelease(in, nodeRelease)
	if in.Graph == nil && after(in.ManifestRelease, nodeRelease) {
		release = in.ManifestRelease // nothing tells what it is, but a node that syncs it
	}
	if !beingSynced(in, release) {
		return clusterRelease(in, nodeRelease)
	}
	last := in.Previous.CurrentRelease
	if same(in.Previous.NodeRelease, nodeRelease) && after(last, nodeRelease) && !older(release, last) {
		return last // it, or an earlier cluster patch of the same nodes
	}
	return nodeRelease
}

// beingSynced tells whether a node is asked for the cluster patch release,
// which the manifest names, or syncs with no request of the operator
// (k4all-upgrade by hand), or stopped in the middle of that.
func beingSynced(in Input, release string) bool {
	for _, n := range in.Nodes {
		if n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != "" {
			continue // a hop
		}
		target := n.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]
		phase := n.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation]
		if target != "" && same(target, release) || target == "" && (phase == hostSync || phase == hostHold) {
			return true
		}
	}
	return false
}

// clusterRelease is the release the cluster is at or being brought to, with
// nodeRelease the oldest release among the nodes: the ReleaseManifest's
// imageTag when that is a cluster patch of nodeRelease, else nodeRelease
// (k4all#300, section 4). A cluster patch of nodeRelease is an entry of the
// graph's clusterPatches with that image release, blocked or not; or, when
// the graph lists the version in neither list (the release that listed it is
// no longer Latest), a version after nodeRelease and before the next node
// release. So the status never names a cluster patch the cluster did not
// sync: in the middle of a hop the ReleaseManifest is at the new node
// release, which is no cluster patch, and the cluster's release stays
// nodeRelease until every node runs it.
//
// Without a graph nothing tells a cluster patch from a node release: the
// last status's answer stays while neither the nodes' release nor the
// imageTag moved, else it is nodeRelease.
func clusterRelease(in Input, nodeRelease string) string {
	tag := in.ManifestRelease
	if nodeRelease == "" || !after(tag, nodeRelease) {
		return nodeRelease
	}
	if in.Graph == nil {
		if same(in.Previous.NodeRelease, nodeRelease) && same(in.Previous.CurrentRelease, tag) {
			return in.Previous.CurrentRelease
		}
		return nodeRelease
	}
	if r, ok := in.Graph.Find(tag); ok {
		if r.ClusterPatch && same(r.ImageRelease, nodeRelease) {
			return r.Version
		}
		return nodeRelease
	}
	if next, ok := in.Graph.NextNodeRelease(nodeRelease); ok && !older(tag, next.Version) {
		return nodeRelease
	}
	for _, n := range in.Nodes {
		// A node runs a release after nodeRelease that is the tag or before
		// it: that one is an OS image, and the tag is its release or a
		// cluster patch of it, not of nodeRelease. So it is in the middle of
		// a hop to a release the graph no longer lists.
		if r := n.Annotations[k4allv1alpha1.NodeReleaseAnnotation]; after(r, nodeRelease) && !after(r, tag) {
			return nodeRelease
		}
	}
	return tag
}

// ended says, without the graph, that the upgrade is over: it had Succeeded
// for this target, and the cluster still runs it or a cluster patch after it,
// with a node that joined since then too. The server of the graph not
// answering is no reason to call it Progressing, which holds the node settings
// and a new control plane.
//
// A status with no path (no node had a hop to make, or an older operator lost
// it) does not name its target, and an edit of the spec makes its condition one
// of another generation. The upgrade is over all the same when every node ran
// the target then, and still does. A status with a message is of a target that
// the nodes went past: nothing looked at how they got to where they are.
func ended(in Input, status k4allv1alpha1.ClusterUpgradeStatus) bool {
	target, last := in.Spec.TargetRelease, in.Previous
	stays := last.Message == "" && same(last.NodeRelease, target) && same(status.NodeRelease, target)
	return last.Phase == k4allv1alpha1.ClusterUpgradeSucceeded && (stays || accepted(in, target)) &&
		!older(clusterRelease(in, status.NodeRelease), target) && !slices.ContainsFunc(in.Nodes, syncPending)
}

// syncedRelease is the release the cluster's manifest is at, whatever kind
// of release that is: the ReleaseManifest's imageTag when it is a version
// after nodeRelease, else nodeRelease. A cluster patch at or before it has
// nothing left to sync.
func syncedRelease(in Input, nodeRelease string) string {
	if after(in.ManifestRelease, nodeRelease) {
		return in.ManifestRelease
	}
	return nodeRelease
}

// completedAt is the node's completedAt: the last status's, or now when the
// operator let the node go in a pass whose status write was lost (a stale
// read, a failed patch, a manager stopped before it). The last status then
// has the node Draining or Upgrading with no completedAt, or one older than
// its startedAt (an earlier hop's), and the Node is no longer in flight: its
// Finish erased what that pass saw, so no later pass can write the real time
// (k4all-operator#120). An entry Done with startedAt only stays open:
// nothing tells when it ended.
func completedAt(in Input, node Node, prev k4allv1alpha1.NodeUpgradeStatus) *metav1.Time {
	moving := prev.Phase == k4allv1alpha1.NodeUpgradeDraining || prev.Phase == k4allv1alpha1.NodeUpgradeUpgrading
	open := prev.CompletedAt == nil || (prev.StartedAt != nil && prev.CompletedAt.Before(prev.StartedAt))
	if !moving || !open || node.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != "" || clusterRequest(node) {
		return prev.CompletedAt
	}
	completed := metav1.NewTime(in.Now)
	return &completed
}

func releaseInfo(r upgradegraph.Release) k4allv1alpha1.ReleaseInfo {
	return k4allv1alpha1.ReleaseInfo{
		Version: r.Version, Kind: r.Kind, MinFrom: r.MinFrom, Kubernetes: r.Kubernetes, Crio: r.Crio,
		Fedora: int32(r.Fedora), Notes: r.Notes, ClusterPatch: r.ClusterPatch,
	}
}

// plan sets the path towards spec.targetRelease and returns its first step,
// a hop or the cluster step, or neither with the phase and message of an
// upgrade that has nothing to run, and the reason when that phase is Failed.
// Hops are planned from the nodes' release (status.nodeRelease). The cluster
// step, the last one of a path to a cluster patch, is done once the
// cluster's manifest is at the cluster patch or after it.
func plan(in Input, status *k4allv1alpha1.ClusterUpgradeStatus) nextStep {
	target := in.Spec.TargetRelease
	noGraph := fmt.Sprintf("cannot read the upgrade graph: %v", in.GraphErr)
	switch {
	case target == "" && in.Graph == nil:
		return nextStep{phase: k4allv1alpha1.ClusterUpgradeIdle, message: noGraph}
	case target == "":
		return nextStep{phase: k4allv1alpha1.ClusterUpgradeIdle}
	case status.NodeRelease == "" && !slices.ContainsFunc(in.Nodes, func(n Node) bool { return !n.External }):
		return nextStep{phase: k4allv1alpha1.ClusterUpgradeFailed, reason: "NodeNotReported",
			message: "no node of the cluster was installed with k4all: nothing can bring it to " + target}
	case missingAnnotation(in.Nodes) != "":
		return nextStep{phase: k4allv1alpha1.ClusterUpgradeFailed, message: missingAnnotation(in.Nodes), reason: "NodeNotReported"}
	case older(target, status.NodeRelease) && accepted(in, target):
		// Every node went past the target another way (k4all-upgrade run on
		// the nodes): the upgrade is done, and nothing is asked of a node.
		// No graph is needed to say so.
		status.Path = passedPath(in, status.NodeRelease, target)
		if in.Graph != nil && notSynced(in, status.NodeRelease) != "" {
			return arrived(in, status.NodeRelease)
		}
		return nextStep{phase: k4allv1alpha1.ClusterUpgradeSucceeded, passed: true,
			message: fmt.Sprintf("the cluster runs %s, past targetRelease %s: nothing to do", status.CurrentRelease, target)}
	case in.Graph == nil && ended(in, *status):
		status.Path = reachedPath(in, target)
		return nextStep{phase: k4allv1alpha1.ClusterUpgradeSucceeded}
	case in.Graph == nil && begunHop(in) != "":
		status.Path, status.CurrentHop = slices.Clone(in.Previous.Path), begunHop(in)
		return nextStep{hop: status.CurrentHop, phase: k4allv1alpha1.ClusterUpgradeProgressing}
	case in.Graph == nil:
		status.Path = lastPath(in, status.NodeRelease, target)
		return nextStep{phase: k4allv1alpha1.ClusterUpgradeProgressing, message: noGraph}
	case older(target, status.NodeRelease):
		return nextStep{phase: k4allv1alpha1.ClusterUpgradeFailed, reason: "Downgrade",
			message: fmt.Sprintf("targetRelease %s is older than the cluster's release %s", target, status.CurrentRelease)}
	}
	hops, err := in.Graph.Plan(status.NodeRelease, target)
	if err != nil && reached(in, *status, target) {
		// No path, and none is needed. Blocking a cluster patch, or taking
		// it out of the graph, is the way out of a bad one (k4all#300,
		// R-9): the clusters that synced it did what was asked, and are
		// not Failed.
		status.Path = reachedPath(in, target)
		return arrived(in, status.NodeRelease)
	}
	if err != nil {
		return nextStep{phase: k4allv1alpha1.ClusterUpgradeFailed, message: err.Error(), reason: "NoPath"}
	}
	if why := olderKubernetes(in.Nodes, hops, target); why != "" {
		return nextStep{phase: k4allv1alpha1.ClusterUpgradeFailed, message: why, reason: "OlderKubernetes"}
	}
	synced := syncedRelease(in, status.NodeRelease)
	status.Path = doneHops(in, status.NodeRelease, target)
	var first *upgradegraph.Release
	for i, r := range hops {
		hop := k4allv1alpha1.Hop{Release: r.Version, Kind: r.Kind, ClusterPatch: r.ClusterPatch, Phase: k4allv1alpha1.HopPending}
		prev := previousHop(in, r.Version)
		switch {
		case r.ClusterPatch && !older(synced, r.Version):
			hop.Phase, hop.StartedAt, hop.CompletedAt = k4allv1alpha1.HopDone, prev.StartedAt, prev.CompletedAt
			if prev.Phase != k4allv1alpha1.HopDone || hop.CompletedAt == nil {
				completed := metav1.NewTime(in.Now)
				hop.CompletedAt = &completed
			}
		case first == nil:
			first = &hops[i]
			hop.Phase = k4allv1alpha1.HopInProgress
			hop.StartedAt = prev.StartedAt
			if hop.StartedAt == nil {
				started := metav1.NewTime(in.Now)
				hop.StartedAt = &started
			}
		}
		status.Path = append(status.Path, hop)
	}
	if first == nil {
		return arrived(in, status.NodeRelease)
	}
	status.CurrentHop = first.Version
	if first.ClusterPatch {
		return nextStep{clusterPatch: first.Version, phase: k4allv1alpha1.ClusterUpgradeProgressing}
	}
	return nextStep{hop: first.Version, phase: k4allv1alpha1.ClusterUpgradeProgressing}
}

// begunHop is the hop that a node is cordoned for, from the last status, when
// that status is of this target; "" when there is none. What the node goes to
// was decided before its cordon, so the rest of its hop needs no graph. Without
// this the drain could stand still for good: what it moved may be what the graph
// is read through (the cluster's DNS, a VPN), and nothing comes back on a
// cordoned node. No other node starts without the graph, and k4all-upgrade
// plans the hop on a graph that it reads itself.
func begunHop(in Input) string {
	path, hop := in.Previous.Path, in.Previous.CurrentHop
	if len(path) == 0 || path[len(path)-1].Release != in.Spec.TargetRelease || previousHop(in, hop).ClusterPatch ||
		!slices.ContainsFunc(in.Nodes, func(n Node) bool { return n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != "" }) {
		return ""
	}
	return hop
}

// arrived is the end of an upgrade whose nodes all run release: Succeeded, or
// Failed while the sync of its manifest is not done. A node that applies it
// now (a hop by hand has no node in flight) is at work: nobody has to run it.
func arrived(in Input, release string) nextStep {
	if why := notSynced(in, release); why != "" {
		for _, n := range sortedNodes(in.Nodes, "") {
			if n.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation] == hostSync && !stoppedByItself(n) {
				return nextStep{phase: k4allv1alpha1.ClusterUpgradeProgressing, message: fmt.Sprintf(
					"every node runs %s, and %s applies its release manifest (%s). If that does not end, look there: sudo k4all-upgrade status",
					release, n.Name, hostSync)}
			}
		}
		return nextStep{phase: k4allv1alpha1.ClusterUpgradeFailed, message: why, reason: reasonNotSynced}
	}
	return nextStep{phase: k4allv1alpha1.ClusterUpgradeSucceeded}
}

// reasonNotSynced is the reason of the Failed condition while notSynced says so.
const reasonNotSynced = "NotSynced"

// notSynced says that every node runs release and the cluster does not have its
// manifest, or that a node gave the sync up in the middle; "" when neither is
// so. Only a person can make up for it: no node has a hop left, and
// k4all-upgrade applies the manifest at the end of a hop. A release that syncs
// no manifest leaves the one before.
//
// Three things tell it. A control plane says that it gave the sync up
// (syncPending). A bootstrap node says ABANDONED alone, and the manifest is
// older. Or no node says anything, and the manifest is older: the bootstrap node
// was lost, and the k4all-upgrade of release applies the manifest on that node
// only (before v2.8.6).
func notSynced(in Input, release string) string {
	r, ok := in.Graph.Find(release)
	older := ok && r.SyncManifest && after(release, in.ManifestRelease)
	for _, n := range sortedNodes(in.Nodes, "") {
		bootstrap := n.Annotations[k4allv1alpha1.NodeTypeAnnotation] == nodeTypeBootstrap
		pending := syncPending(n)
		abandoned := bootstrap && n.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation] == hostAbandoned
		switch {
		case older && (pending || abandoned):
			return fmt.Sprintf("every node runs %s, but the cluster's components are still those of %s: the hop was abandoned on %s "+
				"before they were updated. To update them, run there: sudo k4all-upgrade sync-manifest", release, in.ManifestRelease, n.Name)
		case pending:
			why := fmt.Sprintf("every node runs %s, but the hop was abandoned on %s before the update of the cluster's components had ended", release, n.Name)
			if in.ManifestUnsettled != "" {
				why += " (" + in.ManifestUnsettled + ")"
			}
			return why + ". To finish it, run there: sudo k4all-upgrade sync-manifest"
		}
	}
	if !older {
		return ""
	}
	where, _, _ := SyncNode(in.Nodes)
	if where == "" {
		where = "a control plane"
	}
	return fmt.Sprintf("every node runs %s, but the cluster's components are still those of %s: no node applied the release manifest. "+
		"To update them, run on %s: sudo k4all-upgrade sync-manifest", release, in.ManifestRelease, where)
}

// refusesHop says that a node which has hop ahead takes none, because the sync
// of its last one was given up (syncPending); "" when none is. It would be
// drained for nothing: k4all-upgrade refuses only then.
func refusesHop(nodes []Node, hop string) string {
	for _, n := range nodes {
		if at := n.Annotations[k4allv1alpha1.NodeReleaseAnnotation]; syncPending(n) && older(at, hop) {
			return fmt.Sprintf("%s does not start the hop to %s: its last hop was abandoned before the update of the cluster's "+
				"components had ended. To finish it, run there: sudo k4all-upgrade sync-manifest", n.Name, hop)
		}
	}
	return ""
}

// syncPending tells whether the node says that it gave a hop up after its reboot
// and before the end of the sync (syncPending in its state.json): it takes no
// other hop until then, whatever manifest the cluster has. k4all-upgrade says it
// in upgrade-message only, which begins so (its sync_pending_message).
func syncPending(node Node) bool {
	message := node.Annotations[k4allv1alpha1.NodeUpgradeMessageAnnotation]
	return strings.HasPrefix(message, "the ReleaseManifest of ") && strings.Contains(message, " is not synced: its hop was abandoned")
}

// olderKubernetes says why the nodes cannot make a hop to an older Kubernetes
// minor, "" when none has to. A k4all minor that was given up can have a newer
// Kubernetes than the minor that takes its place, and the graph does not know
// the given-up one. k4all-upgrade refuses such a hop too, but only on a node
// that was drained for it. A node at the hop or past it does not make it: a
// worker that is behind has an older Kubernetes than the control plane.
func olderKubernetes(nodes []Node, hops []upgradegraph.Release, target string) string {
	for _, hop := range hops {
		to, err := semver.NewVersion(hop.Kubernetes)
		if err != nil || hop.ClusterPatch {
			continue
		}
		for _, n := range sortedNodes(nodes, "") {
			runs, err := semver.NewVersion(n.KubeletVersion)
			if err != nil || n.External || !older(n.Annotations[k4allv1alpha1.NodeReleaseAnnotation], hop.Version) {
				continue
			}
			if runs.Major() > to.Major() || runs.Major() == to.Major() && runs.Minor() > to.Minor() {
				return fmt.Sprintf("%s has Kubernetes %s, and %s runs %s. Kubernetes does not go back to an older minor: "+
					"this cluster cannot go to %s, and has to be installed again", hop.Version, to, n.Name, runs, target)
			}
		}
	}
	return ""
}

// pathClusterPatch is the cluster patch the path ends with, done or not; ""
// when the path has no cluster step.
func pathClusterPatch(status k4allv1alpha1.ClusterUpgradeStatus) string {
	for _, h := range status.Path {
		if h.ClusterPatch {
			return h.Release
		}
	}
	return ""
}

// accepted tells whether target was a legal target when the operator first
// saw it, from the last status alone: a path to it was planned (the last
// path ends with it), or the upgrade to it succeeded and the spec has not
// changed since (the Succeeded condition is True for this generation), or it
// only lacks the sync of the manifest (Failed, NotSynced). A
// target older than the release every node runs is then a target the
// cluster has passed, not a request to go back. Without either sign it is a downgrade
// request, and it is refused: a status that already says so has neither.
func accepted(in Input, target string) bool {
	if path := in.Previous.Path; len(path) > 0 && path[len(path)-1].Release == target {
		return true
	}
	for _, kind := range []string{k4allv1alpha1.ConditionSucceeded, k4allv1alpha1.ConditionFailed} {
		c := meta.FindStatusCondition(in.Previous.Conditions, kind)
		if c != nil && c.Status == metav1.ConditionTrue && c.ObservedGeneration == in.Generation &&
			(kind == k4allv1alpha1.ConditionSucceeded || c.Reason == reasonNotSynced) {
			return true
		}
	}
	return false
}

// passedPath is the path of an upgrade whose target the nodes went past: the
// last path when it ended at target, with its hops done (doneHops) and its
// cluster step as it ended. The path stays, so that the next status still
// tells a target that was passed from a request to go back (accepted).
func passedPath(in Input, current, target string) []k4allv1alpha1.Hop {
	path := doneHops(in, current, target)
	if prev := in.Previous.Path; len(prev) > 0 && prev[len(prev)-1].ClusterPatch && same(prev[len(prev)-1].Release, target) {
		step := prev[len(prev)-1]
		if step.Phase != k4allv1alpha1.HopDone {
			// It never came to its end, and it no longer comes to these
			// nodes: nothing of it is in progress.
			step.Phase, step.StartedAt, step.CompletedAt = k4allv1alpha1.HopPending, nil, nil
		}
		path = append(path, step)
	}
	return path
}

// previousHop is the hop of the previous path with that release.
func previousHop(in Input, release string) k4allv1alpha1.Hop {
	for _, h := range in.Previous.Path {
		if h.Release == release {
			return h
		}
	}
	return k4allv1alpha1.Hop{Release: release}
}

// missingAnnotation names the first node k4all-upgrade has not described.
func missingAnnotation(nodes []Node) string {
	for _, n := range sortedNodes(nodes, "") {
		if n.External {
			continue
		}
		for _, key := range []string{k4allv1alpha1.NodeReleaseAnnotation, k4allv1alpha1.NodeTypeAnnotation} {
			if n.Annotations[key] == "" {
				return fmt.Sprintf("%s has no %s annotation: is k4all-upgrade v2.4.0 or later running there? %s",
					n.Name, key, external.Undecided(n.Name))
			}
		}
	}
	return ""
}

// moveInFlight moves on the node the operator cordoned. Without a hop to run
// (target emptied, reached or unreachable) a node still draining is let go,
// unless the graph is only unreadable for now and the last status does not
// tell the hop (begunHop), and a node in the middle of its hop finishes it:
// the upgrade is stopping, or, when the graph is only unreadable, the message
// says so (#124). A node let go gets its
// completedAt: its drain moved pods, so the next drain waits the settle time
// after it too.
//
// A hop that was given up, and then done another way (k4all-upgrade run by
// hand), is over too: the operator's marks come off, and nothing is drained.
func moveInFlight(in Input, node Node, status *k4allv1alpha1.ClusterUpgradeStatus, i int, hop string, rm *remediations) []Action {
	n := &status.Nodes[i]
	if release, _ := askedFor(node); node.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation] == "" &&
		askedNow(in, node) && stepDone(in, node, release) {
		n.Phase = k4allv1alpha1.NodeUpgradeDone
		completed := metav1.NewTime(in.Now)
		n.CompletedAt = &completed
		if hop != "" {
			status.Phase = k4allv1alpha1.ClusterUpgradeProgressing
		}
		return []Action{{Kind: Finish, Node: n.Name}}
	}
	if hop == "" && node.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation] == "" {
		if graphUnreadable(in) {
			if in.Retry || !stopped(in, node, n) {
				n.Phase = k4allv1alpha1.NodeUpgradeDraining
			}
			return nil
		}
		n.Phase = k4allv1alpha1.NodeUpgradeDone
		completed := metav1.NewTime(in.Now)
		n.CompletedAt = &completed
		keep := !in.Retry && gaveUp(in, node) && status.Phase != k4allv1alpha1.ClusterUpgradeSucceeded
		if keep && status.Phase == k4allv1alpha1.ClusterUpgradeProgressing {
			// Its hop was the last one before the cluster step, which does
			// not start either.
			stopped(in, node, n)
			status.Phase, status.Message = k4allv1alpha1.ClusterUpgradeFailed, failedMessage(*n)
		}
		return []Action{{Kind: Finish, Node: n.Name, KeepAsked: keep}}
	}
	if node.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation] == "" && syncPending(node) {
		// Asked again before the sync is made up for, by a retry or another
		// target: it takes no hop (refusesHop), and is not drained for one.
		n.Phase, n.Reason, n.Message = k4allv1alpha1.NodeUpgradeFailed, k4allv1alpha1.NodeReasonAbandoned, hostMessage(node, "")
		status.Phase, status.Message = k4allv1alpha1.ClusterUpgradeFailed, failedMessage(*n)
		return nil
	}

	actions := step(in, node, n, hop, rm)
	status.Phase = k4allv1alpha1.ClusterUpgradeProgressing
	switch {
	case n.Phase == k4allv1alpha1.NodeUpgradeFailed:
		nameFixesInPlace(n, rm)
		status.Phase, status.Message = k4allv1alpha1.ClusterUpgradeFailed, failedMessage(*n)
	case n.Phase == k4allv1alpha1.NodeUpgradeUpgrading && stoppedByItself(node):
		// The hop does not end before a person goes on with it, whatever the
		// upgrade wants next.
		status.Message = fmt.Sprintf("%s: stopped on %s in %s: %s", askedHop(node, hop), n.Name, n.HostPhase, hostStopped(node))
		if n.Message == "" {
			n.Message = cut(hostStopped(node))
		}
	case hop == "" && n.Phase != k4allv1alpha1.NodeUpgradeDone && !graphUnreadable(in):
		status.Message = "stopping after " + n.Name + " finishes its hop"
	case n.Phase == k4allv1alpha1.NodeUpgradeDraining:
		status.Message = fmt.Sprintf("%s: draining %s, %s", hop, n.Name, n.Message)
	case n.Phase == k4allv1alpha1.NodeUpgradeUpgrading && n.HostPhase == hostAbandoned:
		// The mark of an earlier hop, until k4all-upgrade reads the target.
		status.Message = fmt.Sprintf("%s: waiting for %s to start the hop", askedHop(node, hop), n.Name)
	case n.Phase == k4allv1alpha1.NodeUpgradeUpgrading:
		status.Message = upgradingMessage(node, n, hop)
	}
	status.Message += graphNote(in, node, n.Phase)
	return actions
}

// graphNote says, while node is in its hop, that the graph cannot be read; ""
// when it can, and for a hop that waits for a person whatever comes next.
func graphNote(in Input, node Node, phase k4allv1alpha1.NodeUpgradePhase) string {
	if !graphUnreadable(in) || stoppedByItself(node) ||
		phase != k4allv1alpha1.NodeUpgradeDraining && phase != k4allv1alpha1.NodeUpgradeUpgrading {
		return ""
	}
	return fmt.Sprintf(" (cannot read the upgrade graph: %v; what comes next is decided once it can be read)", in.GraphErr)
}

// upgradingMessage is the message of an upgrade while node makes its hop, with
// what k4all-upgrade says next to a phase that is no HOLD: why the hop has not
// started ("waiting: ...", in PREFLIGHT, with the node cordoned and drained
// already), what it asks to fix meanwhile, or why its last step waits.
func upgradingMessage(node Node, n *k4allv1alpha1.NodeUpgradeStatus, hop string) string {
	message := fmt.Sprintf("%s: %s is upgrading %s", askedHop(node, hop), n.Name, n.HostPhase)
	says := node.Annotations[k4allv1alpha1.NodeUpgradeMessageAnnotation]
	if says == "" {
		return message
	}
	if n.Message == "" {
		n.Message = cut(says)
	}
	return message + ": " + says
}

// failedMessage is the message of an upgrade that stops for the Failed node n.
func failedMessage(n k4allv1alpha1.NodeUpgradeStatus) string {
	if n.HostPhase != "" && n.Reason != k4allv1alpha1.NodeReasonDrainTimeout {
		return n.Name + ": " + n.HostPhase + ": " + n.Message + wayOn(n)
	}
	return n.Name + ": " + n.Message + wayOn(n)
}

// graphUnreadable tells that the upgrade has no hop to run only because the
// graph cannot be read for now: the target is still set. That is no Stop.
func graphUnreadable(in Input) bool {
	return in.Graph == nil && in.Spec.TargetRelease != ""
}

// askedHop is the hop the node was asked for, or the current one.
func askedHop(node Node, hop string) string {
	if asked := node.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]; asked != "" {
		return asked
	}
	return hop
}

// waitFor says what keeps the next node, or the cluster step, from starting,
// and which node: a CNI switch in work (no node: -1), a node not Ready, one
// running a hop of its own, or one in a node-settings step (a ClusterUpgrade
// and the node-settings rollout never change two nodes at once).
func waitFor(nodes []Node) (string, int) {
	if wait := CNISwitchInWork(nodes); wait != "" {
		return wait, -1
	}
	for i, n := range nodes {
		if !n.Ready {
			return "waiting for " + n.Name + " to be Ready", i
		}
		if hop := n.Annotations[upgradeInProgressAnnotation]; hop != "" {
			return fmt.Sprintf("waiting for the hop %s runs on its own (%s)", n.Name, hop), i
		}
		if nodesettings.StepRunning(n.Annotations) {
			return "waiting for the node-settings step on " + n.Name, i
		}
	}
	return "", -1
}

// upgradeInProgressAnnotation is the pause gate k4all-upgrade sets during any hop.
const upgradeInProgressAnnotation = "k4all.magesgate.com/upgrade-in-progress"

// DrainingLabel is on a Node from its Cordon to its Uncordon or Finish
// (drainpkg.Label).
const DrainingLabel = drainpkg.Label

// nextPending is the index of the first node behind the current hop, -1
// when there is none.
func nextPending(status k4allv1alpha1.ClusterUpgradeStatus) int {
	for i := range status.Nodes {
		if status.Nodes[i].Phase == k4allv1alpha1.NodeUpgradePending {
			return i
		}
	}
	return -1
}

// cordonNext starts the first node behind hop.
func cordonNext(in Input, status *k4allv1alpha1.ClusterUpgradeStatus, hop string) []Action {
	i := nextPending(*status)
	if i < 0 {
		return nil
	}
	n := &status.Nodes[i]
	n.Phase = k4allv1alpha1.NodeUpgradeDraining
	started := metav1.NewTime(in.Now)
	n.DrainStartedAt, n.StartedAt, n.CompletedAt, n.DownloadStartedAt = &started, &started, nil, nil
	actions := []Action{{Kind: Cordon, Node: n.Name}}
	if len(in.Nodes) == 1 {
		n.Phase = k4allv1alpha1.NodeUpgradeUpgrading
		actions = append(actions, Action{Kind: SetTarget, Node: n.Name, Release: hop})
	}
	return actions
}

// step moves on the node the operator cordoned: drain it, ask for the hop,
// uncordon it once k4all-upgrade is past the reboot, then finish it.
func step(in Input, node Node, n *k4allv1alpha1.NodeUpgradeStatus, hop string, rm *remediations) []Action {
	target := node.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]
	if target == "" {
		return drain(in, node, n, hop, rm)
	}
	n.DrainStartedAt = previous(in, n.Name).DrainStartedAt
	if node.Annotations[k4allv1alpha1.NodeUpgradeDoneAnnotation] == target && !older(n.Release, target) {
		n.Phase = k4allv1alpha1.NodeUpgradeDone
		completed := metav1.NewTime(in.Now)
		n.CompletedAt = &completed
		return []Action{{Kind: Finish, Node: n.Name}}
	}
	n.Phase = k4allv1alpha1.NodeUpgradeUpgrading
	if prev := previous(in, n.Name).Message; strings.HasPrefix(prev, backMessagePrefix) {
		n.Message = prev
	}
	switch n.HostPhase {
	case hostHold:
		n.Phase = k4allv1alpha1.NodeUpgradeFailed
		n.Message = hostMessage(node, "k4all-upgrade stopped the hop")
		n.Reason = k4allv1alpha1.NodeReasonHostHold
		switch r := k4allv1alpha1.NodeUpgradeReason(node.Annotations[k4allv1alpha1.NodeUpgradeReasonAnnotation]); r {
		case k4allv1alpha1.NodeReasonTargetRejected, k4allv1alpha1.NodeReasonRollbackRebooted:
			n.Reason = r
		}
	case hostSync, hostCommit:
		// Past the reboot: the node is Ready on the new release, and the
		// SYNC may start pods that only fit on it.
		if node.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] == k4allv1alpha1.NodeCordonedByOperator {
			return []Action{{Kind: Uncordon, Node: n.Name}}
		}
	}
	return nil
}

// Phases of k4all-upgrade: the ones that stop a hop, and the ones after the
// node rebooted healthy on the new release.
const (
	hostHold      = "HOLD"
	hostAbandoned = "ABANDONED"
	hostSync      = "SYNC"
	// A hop that has not started: nothing changed on the node yet, and it
	// may be waiting.
	hostPreflight = "PREFLIGHT"
	hostCommit    = "COMMIT"

	// upgrade-reason next to a phase that is no HOLD: see stoppedByItself. It
	// is no NodeUpgradeReason: the status says it in the message.
	hostReasonStopped = "Stopped"
)

// stoppedByItself tells whether the node says that no k4all-upgrade works on its
// hop any more, with no HOLD: the tool was killed, or its terminal went away. A
// k4all-upgrade before v2.8.6 does not say it: its phase looks like work.
func stoppedByItself(node Node) bool {
	return node.Annotations[k4allv1alpha1.NodeUpgradeReasonAnnotation] == hostReasonStopped &&
		node.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation] != hostHold
}

// hostStopped is what a stopped node says goes on with its hop.
func hostStopped(node Node) string {
	return strings.TrimPrefix(hostMessage(node, "run there: sudo k4all-upgrade resume"), "stopped: ")
}

func hostMessage(node Node, fallback string) string {
	if msg := node.Annotations[k4allv1alpha1.NodeUpgradeMessageAnnotation]; msg != "" {
		return msg
	}
	return fallback
}

// reached tells whether the cluster is at target, or past it on the same
// image, whatever the graph says of target now: the cluster's release
// (clusterRelease) is target or after it, and the nodes are not past
// target (plan checked that). A cluster's release is after the nodes' only
// by a cluster patch of the nodes' image, so target lies on that image too.
//
// A node release is reached by the nodes, never by the manifest: when every
// node runs it. The first node of a hop writes the manifest, and the others
// still run the release before (k4all#300: the fast stop of a bad release
// takes it out of the graph in the middle of its rollout). Target is a node
// release when the graph lists it so; or, when the graph does not list it
// any more, when the last path had it as a hop, or when a node runs target
// or a release after it: that node runs another image, and then nothing
// tells that target was a cluster patch.
func reached(in Input, status k4allv1alpha1.ClusterUpgradeStatus, target string) bool {
	if current := clusterRelease(in, status.NodeRelease); current == "" || older(current, target) {
		return false
	}
	everyNode := same(status.NodeRelease, target)
	if r, ok := in.Graph.Find(target); ok {
		return r.ClusterPatch || everyNode
	}
	if h := previousHop(in, target); h.Phase != "" && !h.ClusterPatch {
		return everyNode
	}
	for _, n := range in.Nodes {
		if !older(n.Annotations[k4allv1alpha1.NodeReleaseAnnotation], target) {
			return everyNode
		}
	}
	return true
}

// reachedPath is the path of an upgrade whose target was reached and has no
// path any more: the last status's, when it ended at target with every step
// done; else none.
func reachedPath(in Input, target string) []k4allv1alpha1.Hop {
	path := in.Previous.Path
	if len(path) == 0 || !same(path[len(path)-1].Release, target) {
		return nil
	}
	for _, h := range path {
		if h.Phase != k4allv1alpha1.HopDone {
			return nil
		}
	}
	return append([]k4allv1alpha1.Hop(nil), path...)
}

// doneHops keeps the hops of the previous path the nodes have finished (they
// run current or a newer release), as long as the path still leads to
// target. The cluster step is not one of them: plan adds it, done or not.
func doneHops(in Input, current, target string) []k4allv1alpha1.Hop {
	path := in.Previous.Path
	if len(path) == 0 || path[len(path)-1].Release != target {
		return nil
	}
	var done []k4allv1alpha1.Hop
	for _, h := range path {
		if !h.ClusterPatch && !older(current, h.Release) {
			if h.Phase != k4allv1alpha1.HopDone || h.CompletedAt == nil {
				completed := metav1.NewTime(in.Now)
				h.CompletedAt = &completed
			}
			h.Phase = k4allv1alpha1.HopDone
			done = append(done, h)
		}
	}
	return done
}

// lastPath is the path while the graph cannot be read: the last status's, when
// it leads to target, with the hops done that the nodes have finished since
// (doneHops). The end of the path is what tells later that target was planned
// (accepted).
func lastPath(in Input, current, target string) []k4allv1alpha1.Hop {
	path := in.Previous.Path
	if len(path) == 0 || path[len(path)-1].Release != target {
		return nil
	}
	done := doneHops(in, current, target)
	return append(done, path[len(done):]...)
}

// drain moves the cordoned node n on: evict its pods, then ask for the hop.
// An answer given while it drains applies at once (answerWhileDraining),
// and the pods that declare no controller an Accept lets go are evicted.
func drain(in Input, node Node, n *k4allv1alpha1.NodeUpgradeStatus, hop string, rm *remediations) []Action {
	prev := previous(in, n.Name)
	n.DrainStartedAt = prev.DrainStartedAt
	switch {
	case in.Retry, askedBefore(in, node):
		n.DrainStartedAt = nil
	case stopped(in, node, n):
		return nil
	}
	if n.Release != "" && !older(n.Release, hop) {
		// It made the reboot of this hop already, and gave up after it: there is
		// nothing to drain for, k4all-upgrade answers upgrade-done.
		n.Phase = k4allv1alpha1.NodeUpgradeUpgrading
		return []Action{{Kind: SetTarget, Node: n.Name, Release: hop}}
	}
	if n.DrainStartedAt == nil {
		started := metav1.NewTime(in.Now)
		n.DrainStartedAt = &started
	}
	single := len(in.Nodes) <= 1
	failed := answerWhileDraining(in, n, rm)
	p := drainpkg.Drain(acceptedBarePods(in.Pods[n.Name], n.Name, rm), n.DrainStartedAt.Time, in.Now, DrainSettings(in.Spec), single)
	switch p.Outcome {
	case drainpkg.Evicting:
		n.Phase, n.Message = k4allv1alpha1.NodeUpgradeDraining, p.Message
		heldWhileDraining(n, failed)
		return []Action{{Kind: Evict, Node: n.Name, Pods: p.Evict}}
	case drainpkg.TimedOut:
		n.Phase, n.Message = k4allv1alpha1.NodeUpgradeFailed, p.Message
		n.Reason = k4allv1alpha1.NodeReasonDrainTimeout
		return nil
	}
	if (drainpkg.SelfEviction{Node: n.Name, Self: in.Self, Started: n.DrainStartedAt.Time, Single: single,
		Elsewhere: elsewhere(in.Nodes, n.Name), Tried: in.SelfEvictTried}).Now() {
		n.Phase, n.Message = k4allv1alpha1.NodeUpgradeDraining, "moving the k4all-operator off the node before its hop"
		return []Action{{Kind: EvictSelf, Node: n.Name, Pods: []string{in.Self.String()}}}
	}
	n.Phase = k4allv1alpha1.NodeUpgradeUpgrading
	if len(p.Back) > 0 {
		n.Message = backMessagePrefix + drainpkg.Names(p.Back)
	}
	return []Action{{Kind: SetTarget, Node: n.Name, Release: hop}}
}

// stopped tells whether the node, with no upgrade-target, stopped in this
// request: its hop was given up, or its drain failed. It says so in n. Such a
// node is not asked again until a person retries, or makes another request.
//
// ABANDONED stays on the Node until its next hop: on a node that this request
// only drains it is of an earlier one, which a person gave up and then took
// back (#223). What this request asked for is on the Node (gaveUp): the last
// status can be of a pass that could not read the graph, or let the node go,
// or be lost. The status tells it for a node that an older operator asked,
// which did not write that, and only next to ABANDONED: after a write that was
// lost the status is still of the hop before.
func stopped(in Input, node Node, n *k4allv1alpha1.NodeUpgradeStatus) bool {
	prev := previous(in, n.Name)
	abandoned := node.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation] == hostAbandoned
	switch {
	case abandoned && (gaveUp(in, node) || askedInStatus(prev)):
		n.Message, n.Reason = hostMessage(node, "the hop was abandoned on the node"), k4allv1alpha1.NodeReasonAbandoned
	case gaveUp(in, node):
		n.Message, n.Reason = "upgrade-target was removed before the hop was done", k4allv1alpha1.NodeReasonAbandoned
	case prev.Phase == k4allv1alpha1.NodeUpgradeFailed:
		n.Message, n.Reason = prev.Message, prev.Reason
	default:
		return false
	}
	n.Phase = k4allv1alpha1.NodeUpgradeFailed
	return true
}

// askedInStatus tells whether the last status has the node past its drain:
// asked for its hop, or stopped in it.
func askedInStatus(prev k4allv1alpha1.NodeUpgradeStatus) bool {
	return prev.Phase == k4allv1alpha1.NodeUpgradeUpgrading ||
		prev.Phase == k4allv1alpha1.NodeUpgradeFailed && prev.Reason != k4allv1alpha1.NodeReasonDrainTimeout
}

// Asked is the value of upgrade-asked for the request of release on the way to
// target (spec.targetRelease).
func Asked(release, target string) string { return release + askedSeparator + target }

const askedSeparator = " for "

// askedFor is what a request asked the node for, and that request's target;
// both "" when nothing was, or the step is done.
func askedFor(node Node) (release, target string) {
	release, target, _ = strings.Cut(node.Annotations[k4allv1alpha1.NodeUpgradeAskedAnnotation], askedSeparator)
	return release, target
}

// askedNow tells whether the request that stands asked the node for a step,
// and askedBefore whether one that is over did, which spec.targetRelease was
// changed from.
//
// The last pass saw the step go on, and since then the target was changed and
// the step given up: nothing tells in which order. It counts as given up in
// the request that stands: a node that is asked again though a person has just
// given its hop up drains and reboots, and one that is not says how to go on.
func askedNow(in Input, node Node) bool {
	release, target := askedFor(node)
	if release == "" || target == in.Spec.TargetRelease {
		return release != ""
	}
	prev := previous(in, node.Name)
	return in.Spec.TargetRelease != "" && node.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation] == "" &&
		node.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation] == hostAbandoned &&
		askedInStatus(prev) && prev.Reason != k4allv1alpha1.NodeReasonAbandoned
}

func askedBefore(in Input, node Node) bool {
	release, _ := askedFor(node)
	return release != "" && !askedNow(in, node)
}

// gaveUp tells whether the request that stands asked the node for a step, and
// upgrade-target is gone although the step is not done: k4all-upgrade
// clear-hold --abandon, or a person, took it off. The operator takes both off
// in one patch. The retry annotation asks for the step again.
func gaveUp(in Input, node Node) bool {
	release, _ := askedFor(node)
	return askedNow(in, node) && node.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation] == "" && !stepDone(in, node, release)
}

// gaveUpBefore is the node that gave up a step of this request which comes
// before clusterPatch, -1 when there is none.
func gaveUpBefore(in Input, nodes []Node, clusterPatch string) int {
	return slices.IndexFunc(nodes, func(n Node) bool {
		release, _ := askedFor(n)
		return gaveUp(in, n) && !same(release, clusterPatch)
	})
}

// stepDone tells whether the step to release that the node was asked for came
// to its end, on the operator's request or another way (k4all-upgrade run by
// hand, or its timer): the node, or for a cluster patch the cluster's
// manifest, is at release, and the node says nothing of a hop. It says
// ABANDONED or HOLD after the reboot of a hop that did not end, too.
func stepDone(in Input, node Node, release string) bool {
	at := node.Annotations[k4allv1alpha1.NodeReleaseAnnotation]
	patch := previousHop(in, release).ClusterPatch
	if in.Graph != nil {
		if r, ok := in.Graph.Find(release); ok {
			patch = r.ClusterPatch
		}
	}
	if patch {
		at = syncedRelease(in, at)
	}
	return node.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation] == "" && !older(at, release)
}

// askedNotes keeps upgrade-asked true on the nodes that no action writes it
// on. A step that goes on belongs to the request that stands, whoever asked
// for it, so that giving it up is known later (NoteAsked). What a node gave
// up is forgotten (ForgetAsked) once it no longer counts: a person retries,
// the step or the upgrade is done, or the request is another one, which
// Decide has read when it could read the graph.
func askedNotes(in Input, nodes []Node, status k4allv1alpha1.ClusterUpgradeStatus, actions []Action) []Action {
	var out []Action
	for _, n := range nodes {
		release, _ := askedFor(n)
		over := in.Retry || status.Phase == k4allv1alpha1.ClusterUpgradeSucceeded || askedBefore(in, n) && !graphUnreadable(in) ||
			stepDone(in, n, release)
		going := n.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]
		switch asked := askedOf(in, n); {
		case slices.ContainsFunc(actions, func(a Action) bool {
			return a.Node == n.Name && (a.Kind == Finish && !a.KeepAsked || a.Kind == ClearRequest)
		}):
		case asked != "" && in.Spec.TargetRelease != "" && n.Annotations[k4allv1alpha1.NodeUpgradeAskedAnnotation] != Asked(asked, in.Spec.TargetRelease):
			out = append(out, Action{Kind: NoteAsked, Node: n.Name, Release: asked})
		case release != "" && going == "" && over:
			out = append(out, Action{Kind: ForgetAsked, Node: n.Name})
		}
	}
	return out
}

// askedOf is the step the node is asked for now, or gave up in the request
// that stands (gaveUp); also under an older operator, which the last status
// alone tells. "" when none.
func askedOf(in Input, node Node) string {
	if going := node.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]; going != "" || in.Retry {
		return going
	}
	if release, _ := askedFor(node); release != "" {
		if gaveUp(in, node) {
			return release
		}
		return ""
	}
	path := in.Previous.Path
	if len(path) == 0 || !same(path[len(path)-1].Release, in.Spec.TargetRelease) ||
		node.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation] != hostAbandoned || !askedInStatus(previous(in, node.Name)) {
		return ""
	}
	return in.Previous.CurrentHop
}

// wayOn is what the upgrade's message adds for a node that gave its step up:
// nothing asks it again but a person.
func wayOn(n k4allv1alpha1.NodeUpgradeStatus) string {
	if n.Reason != k4allv1alpha1.NodeReasonAbandoned {
		return ""
	}
	return ". To ask the node again: kubectl annotate clusterupgrade " + k4allv1alpha1.ClusterUpgradeName + " " +
		k4allv1alpha1.ClusterUpgradeRetryAnnotation + "=now --overwrite. To give the upgrade up, empty spec.targetRelease"
}

// elsewhere tells whether a node other than name is Ready and schedulable:
// somewhere for the operator's next pod.
func elsewhere(nodes []Node, name string) bool {
	for _, n := range nodes {
		if n.Name != name && n.Ready && !n.Unschedulable {
			return true
		}
	}
	return false
}

// NoteRefusedEvictions adds to the status of a node being drained, and to the
// upgrade's, why its evictions were refused, e.g. by a PodDisruptionBudget:
// refused, the drain's words, unchanged since v0.5. blockers are the same
// refusals as findings (readiness.Result.EvictionRefused): while one is
// listed the node's reason is DrainBlocked, and the condition Blocked True.
// The drain goes on meanwhile, up to its timeout.
func NoteRefusedEvictions(in Input, status *k4allv1alpha1.ClusterUpgradeStatus, node string, refused []string, blockers []k4allv1alpha1.Finding) {
	if len(refused) > 0 {
		why := strings.Join(refused, "; ")
		for i := range status.Nodes {
			if status.Nodes[i].Name == node {
				status.Nodes[i].Message += "; " + why
			}
		}
		status.Message += "; " + why
	}
	for i := range status.Nodes {
		if n := &status.Nodes[i]; n.Name == node && n.Phase == k4allv1alpha1.NodeUpgradeDraining && len(blockers) > 0 {
			// A remediation that failed stays first: its answers let the node go.
			n.Blockers = append(ledger.RemediationFailedOnly(n.Blockers), blockers...)
			n.Reason = k4allv1alpha1.NodeReasonDrainBlocked
		}
	}
	setBlocked(in, status, false)
}

// backMessagePrefix starts the node message that names the pods put back on
// it after the drain started; it stays for the rest of the hop.
const backMessagePrefix = "back on the node after the drain started: "

// previous is the node's entry in the last status written.
func previous(in Input, name string) k4allv1alpha1.NodeUpgradeStatus {
	for _, n := range in.Previous.Nodes {
		if n.Name == name {
			return n
		}
	}
	return k4allv1alpha1.NodeUpgradeStatus{Name: name}
}

// sortedNodes orders nodes as they are upgraded: bootstrap, control, worker,
// then by name, except that self, the node running the operator, goes last
// among the nodes of its type: the operator moves once, onto a node done
// already (k4all#97). The bootstrap node still goes first.
func sortedNodes(nodes []Node, self string) []Node {
	out := append([]Node(nil), nodes...)
	rank := func(n Node) int {
		if r, ok := roleOrder[n.Annotations[k4allv1alpha1.NodeTypeAnnotation]]; ok {
			return r
		}
		return len(roleOrder)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if rank(out[i]) != rank(out[j]) {
			return rank(out[i]) < rank(out[j])
		}
		if (out[i].Name == self) != (out[j].Name == self) {
			return out[j].Name == self
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// older tells whether release a comes before b. Unparsable versions sort first,
// so a node with a broken annotation holds the cluster back.
func older(a, b string) bool {
	c, err := upgradegraph.Compare(a, b)
	return err != nil || c < 0
}

// after tells whether a and b are release versions and a comes after b.
func after(a, b string) bool {
	c, err := upgradegraph.Compare(a, b)
	return err == nil && c > 0
}

// same tells whether a and b are the same release version.
func same(a, b string) bool {
	c, err := upgradegraph.Compare(a, b)
	return err == nil && c == 0
}
