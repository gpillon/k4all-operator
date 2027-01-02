package clusterupgrade

import (
	"fmt"
	"slices"
	"strings"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The tries of the k4all-operator's own update (k4all ADR-0029). A new version
// that does not get Ready is taken back by the release controller, which also
// counts the tries and keeps why each one failed (ReleaseManifest
// status.operator.wentBack). When the next one starts is decided here, where
// what holds an upgrade is known: a try asks what the start of a cluster step
// asks.

const (
	// OperatorTries is how many tries a version of the operator gets before
	// only a person starts it again.
	OperatorTries = 3
	// OperatorTryPause is the time from the end of a way back to the next try.
	OperatorTryPause = 15 * time.Minute
)

// SyncRequest is the release that a node was asked for and whose manifest it
// syncs now, or stopped in the middle of: "" when no node does that on a
// request of the operator.
func SyncRequest(nodes []Node) string {
	for _, n := range byName(nodes) {
		if n.External {
			continue // no k4all-upgrade runs there
		}
		phase := n.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation]
		if target := n.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]; target != "" && (phase == hostSync || phase == hostHold) {
			return target
		}
	}
	return ""
}

// OperatorTryAhead tells whether the operator's own update has a try left that
// nobody has to ask for, so the upgrade is looked at often in every phase.
func OperatorTryAhead(in Input) bool {
	o := in.Operator
	return o != nil && o.Tries < OperatorTries && (o.Release == "" || carrier(in.Nodes, o.Release) >= 0)
}

// carrier is the node whose upgrade-target is release, -1 when none has it.
func carrier(nodes []Node, release string) int {
	return slices.IndexFunc(nodes, func(n Node) bool {
		target := n.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]
		return target != "" && same(target, release)
	})
}

// operatorTry says in the status how the update of the k4all-operator goes that
// was taken back, and starts its next try. The upgrade is Progressing until the
// last try failed, and then Failed (failed); waits tells that the next try is
// due and something holds it.
func operatorTry(in Input, nodes []Node, status *k4allv1alpha1.ClusterUpgradeStatus, rm *remediations) (actions []Action, failed, waits bool) {
	o := in.Operator
	if o == nil || o.Release == "" && asksAny(nodes) {
		return nil, false, false // a request of now, and not of these tries
	}
	u := triedUpdate{in: in, nodes: nodes, status: status, asked: carrier(nodes, o.Release)}
	switch {
	case !u.spokenOf():
		return nil, false, false
	case o.Trying() && !u.wanted():
		return nil, false, false
	case o.Trying() && in.Retry:
		u.say(k4allv1alpha1.ClusterUpgradeProgressing, "the try of k4all-operator "+o.Version+" that runs is the first one now: a person asked for it again")
		return []Action{{Kind: TryOperator, Release: o.Version}}, false, false
	case o.Trying():
		u.say(k4allv1alpha1.ClusterUpgradeProgressing, fmt.Sprintf("try %d of %d of k4all-operator %s runs", o.Tries, OperatorTries, o.Version))
		return nil, false, false
	case u.stopped():
		if len(o.Reasons) > 0 || o.WaitsForUpgrade {
			u.say(status.Phase, "k4all-operator "+o.Version+" is not tried again: nothing asks for "+o.Release+" any more")
		}
		return nil, false, false
	}
	if why := u.over(); why != "" {
		u.say(k4allv1alpha1.ClusterUpgradeFailed, why)
		return nil, status.Phase == k4allv1alpha1.ClusterUpgradeFailed, false
	}
	if in.Retry {
		u.say(k4allv1alpha1.ClusterUpgradeProgressing, "it is tried again from the start")
		return []Action{{Kind: TryOperator, Release: o.Version}}, false, false
	}
	next := fmt.Sprintf("try %d of %d of k4all-operator %s ", o.Tries+1, OperatorTries, o.Version)
	if phase, why := u.notDue(); why != "" {
		u.say(phase, next+why)
		return nil, false, false
	}
	sync, why := u.held(rm)
	if why != "" {
		u.say(k4allv1alpha1.ClusterUpgradeProgressing, next+"waits: "+why)
		return nil, false, true
	}
	u.say(k4allv1alpha1.ClusterUpgradeProgressing, next+"starts now")
	return []Action{{Kind: TryOperator, Node: sync, Release: o.Version, Try: o.Tries + 1}}, false, false
}

// asksAny tells whether a node is asked for a release.
func asksAny(nodes []Node) bool {
	return slices.ContainsFunc(nodes, func(n Node) bool { return n.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation] != "" })
}

// triedUpdate is the update of the k4all-operator that was taken back
// (in.Operator), next to the upgrade as it is now (status).
type triedUpdate struct {
	in     Input
	nodes  []Node
	status *k4allv1alpha1.ClusterUpgradeStatus
	// asked is the node that is asked for the release of that update, -1 when
	// none is.
	asked int
}

// inPhase is the first node whose k4all-upgrade is in phase, -1 when none is.
func (u triedUpdate) inPhase(phase string) int {
	return slices.IndexFunc(u.nodes, func(n Node) bool { return n.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation] == phase })
}

// mine tells whether the sync that brought the version is the one of now: a
// node is asked for its release, or k4all-upgrade took it by itself.
func (u triedUpdate) mine() bool { return u.asked >= 0 || u.in.Operator.Release == "" }

// spokenOf tells whether the status says how the tries go.
//
// It does for the upgrade that asked for that version, while a node syncs its
// release or stopped in that (k4all-upgrade waits for the version up to its own
// time limit, which is shorter than three tries, and then is in HOLD). It does
// so too with no upgrade asked for here, when k4all-upgrade on a node synced
// the release by itself. An upgrade that Succeeded stays so, since its target
// was reached, and adds the text; one that is under way for something else says
// how that goes.
func (u triedUpdate) spokenOf() bool {
	switch u.status.Phase {
	case k4allv1alpha1.ClusterUpgradeIdle, k4allv1alpha1.ClusterUpgradeSucceeded:
		return true
	case k4allv1alpha1.ClusterUpgradeProgressing:
		return u.mine() && u.inPhase(hostSync) >= 0
	case k4allv1alpha1.ClusterUpgradeFailed:
		return u.asked >= 0 && u.stoppedWaiting() >= 0
	}
	return false
}

// stoppedWaiting is the node whose k4all-upgrade waited for the version up to
// its time limit, and is in HOLD since; -1 when none is. It is the node that is
// asked for the release, or any one when k4all-upgrade took it by itself. Only
// its message tells this HOLD from one for another cause, which is not of the
// tries: that one is shown as every HOLD is.
func (u triedUpdate) stoppedWaiting() int {
	return slices.IndexFunc(u.nodes, func(n Node) bool {
		return u.mine() && (u.asked < 0 || n.Name == u.nodes[u.asked].Name) &&
			n.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation] == hostHold &&
			strings.Contains(hostMessage(n, ""), fmt.Sprintf(hostNotRunning, u.in.Operator.Version))
	})
}

// hostNotRunning is how k4all-upgrade says that it waited for a version of the
// k4all-operator up to its time limit: "k4all-operator v0.10.1 not running
// after 45 minutes (state Failed): ...", all its releases (_wait_operator).
const hostNotRunning = "k4all-operator %s not running after "

// wanted tells whether the upgrade still asks for the release of that version,
// as far as it is known.
func (u triedUpdate) wanted() bool {
	release := u.in.Operator.Release
	return u.mine() && (release == "" || graphUnreadable(u.in) ||
		slices.ContainsFunc(u.status.Path, func(h k4allv1alpha1.Hop) bool { return same(h.Release, release) }))
}

// stopped tells whether nothing asks for that version any more. A release that
// is blocked has no path either, but its upgrade is not stopped: it failed.
func (u triedUpdate) stopped() bool {
	return !u.wanted() && (withdrawn(u.in, u.in.Operator.Release) == "" || u.in.Spec.TargetRelease == "" || len(u.status.Path) > 0)
}

// over says why there is no other try, "" when there is one: the release is
// withdrawn, or the last try failed and no person asks for more.
func (u triedUpdate) over() string {
	if gone := withdrawn(u.in, u.in.Operator.Release); gone != "" {
		return "it is not tried again: " + gone
	}
	if u.in.Operator.Tries >= OperatorTries && !u.in.Retry {
		return "it is not tried again by itself; a newer version is. To try it again, once the cause is gone: " +
			"kubectl annotate clusterupgrade " + k4allv1alpha1.ClusterUpgradeName + " " + k4allv1alpha1.ClusterUpgradeRetryAnnotation + "=now --overwrite"
	}
	return ""
}

// notDue says why the next try does not start yet, with the phase of the
// upgrade until then; "" when the try is due.
func (u triedUpdate) notDue() (k4allv1alpha1.ClusterUpgradePhase, string) {
	in, o := u.in, u.in.Operator
	switch {
	case o.DoneAt == nil && o.Tries == 0:
		return k4allv1alpha1.ClusterUpgradeProgressing, "starts when the way back is over"
	case o.DoneAt == nil:
		return k4allv1alpha1.ClusterUpgradeProgressing, fmt.Sprintf("starts %d minutes after the way back, which is not over",
			int(OperatorTryPause.Minutes()))
	case in.Spec.Paused:
		return k4allv1alpha1.ClusterUpgradePaused, "waits: the upgrade is paused"
	case o.Tries > 0 && in.Now.Before(o.DoneAt.Add(OperatorTryPause)):
		return k4allv1alpha1.ClusterUpgradeProgressing, "starts at " + o.DoneAt.Add(OperatorTryPause).UTC().Format(time.RFC3339)
	case o.Release != "" && in.Graph == nil:
		return k4allv1alpha1.ClusterUpgradeProgressing, fmt.Sprintf("waits: cannot read the upgrade graph: %v", in.GraphErr)
	}
	return "", ""
}

// held says what holds a try that is due, "" when it may start: a try asks what
// the start of a cluster step asks. sync is the node that would do that step,
// and it says too what it waits for.
func (u triedUpdate) held(rm *remediations) (sync, why string) {
	sync, _, noSync := SyncNode(u.nodes)
	// Only a cluster patch needs every node on one release: the nodes come to
	// another release one after the other, and its manifest is synced with the
	// first.
	patch := ""
	if release := u.in.Operator.Release; release != "" {
		if r, _ := u.in.Graph.Find(release); r.ClusterPatch {
			patch = release
		}
	}
	w := clusterStepWait(u.in, u.nodes, u.status, patch, syncChoice{node: sync, wait: noSync, syncs: true}, rm)
	if i := slices.IndexFunc(u.nodes, func(n Node) bool { return n.Name == sync && sync != "" }); i >= 0 && w.message != "" {
		noteWait(&u.status.Nodes[i], w)
	}
	return sync, w.message
}

// say adds what, after the message of the version that failed, to the message
// of a phase that stays, and makes it the message of another one. It takes the
// place of what k4all-upgrade says of its HOLD: that is from the try before.
func (u triedUpdate) say(phase k4allv1alpha1.ClusterUpgradePhase, what string) {
	if message := u.in.Operator.Message; message != "" {
		what = message + "; " + what
	}
	old := false
	if i := u.stoppedWaiting(); i >= 0 {
		n := &u.status.Nodes[i]
		hold := u.endsHold(n.Name)
		if old = n.Reason == k4allv1alpha1.NodeReasonHostHold; old {
			if _, fixes, some := strings.Cut(n.Message, fixesInPlace); some {
				hold += fixesInPlace + fixes
			}
			n.Message = cut(hold)
		}
		what += "; " + hold
	}
	if !old && u.status.Phase == phase || u.status.Phase == k4allv1alpha1.ClusterUpgradeSucceeded {
		u.status.Message = strings.TrimPrefix(u.status.Message+"; "+what, "; ")
		return
	}
	u.status.Phase, u.status.Message = phase, what
}

// endsHold says what ends the HOLD of node, where k4all-upgrade waited for the
// version. Its resume writes the entry again and waits for the version: with one
// that runs it goes on with the release, and without one it ends in HOLD again.
func (u triedUpdate) endsHold(node string) string {
	if u.stopped() || withdrawn(u.in, u.in.Operator.Release) != "" {
		return fmt.Sprintf("node %s is in %s: %s", node, hostHold, holdWayOut)
	}
	return fmt.Sprintf("k4all-upgrade on %s has stopped waiting for k4all-operator %s (%s): once that version runs, "+
		"run there: sudo k4all-upgrade clear-hold && sudo k4all-upgrade resume", node, u.in.Operator.Version, hostHold)
}

// withdrawn says why release is offered to no cluster any more, "" when it is,
// or when that cannot be told.
func withdrawn(in Input, release string) string {
	if release == "" || in.Graph == nil {
		return ""
	}
	r, ok := in.Graph.Find(release)
	switch {
	case !ok:
		return "the upgrade graph no longer lists " + release
	case r.Blocked:
		return "the upgrade graph blocks " + release + " now"
	}
	return ""
}

// startsOver is the action that starts the count of the operator's tries at
// zero, for a request that is made now: whoever asks a node for a release is a
// person, and the request just asked what a try asks. nil when there is nothing
// to forget, or nothing is asked.
func startsOver(in Input, actions []Action) []Action {
	if in.Operator == nil || in.Operator.Tries == 0 && !in.Operator.WaitsForUpgrade ||
		!slices.ContainsFunc(actions, func(a Action) bool { return a.Kind == SetTarget }) {
		return nil
	}
	return []Action{{Kind: ForgetTries, Release: in.Operator.Version}}
}
