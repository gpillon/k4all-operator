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
//
// It speaks for the upgrade that asked for that version, while a node syncs its
// release or stopped in that (k4all-upgrade waits for the version up to its own
// time limit, which is shorter than three tries, and then is in HOLD). It does
// so too with no upgrade asked for here, when k4all-upgrade on a node synced
// the release by itself. An upgrade that Succeeded stays so, since its target
// was reached, and adds the text; one that is under way for something else says
// how that goes.
func operatorTry(in Input, nodes []Node, status *k4allv1alpha1.ClusterUpgradeStatus, rm *remediations) (actions []Action, failed, waits bool) {
	o := in.Operator
	if o == nil {
		return nil, false, false
	}
	at, mine := -1, o.Release == ""
	if mine && slices.ContainsFunc(nodes, func(n Node) bool { return n.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation] != "" }) {
		return nil, false, false // a request of now, and not of these tries
	}
	if !mine {
		at = carrier(nodes, o.Release)
		mine = at >= 0
	}
	inPhase := func(phase string) int {
		return slices.IndexFunc(nodes, func(n Node) bool { return n.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation] == phase })
	}
	switch {
	case status.Phase == k4allv1alpha1.ClusterUpgradeIdle, status.Phase == k4allv1alpha1.ClusterUpgradeSucceeded:
	case status.Phase == k4allv1alpha1.ClusterUpgradeProgressing && mine && inPhase(hostSync) >= 0:
	case status.Phase == k4allv1alpha1.ClusterUpgradeFailed && at >= 0 && inPhase(hostHold) == at:
	default:
		return nil, false, false
	}

	gone := withdrawn(in, o.Release)
	wanted := mine && (o.Release == "" || graphUnreadable(in) ||
		slices.ContainsFunc(status.Path, func(h k4allv1alpha1.Hop) bool { return same(h.Release, o.Release) }))
	// A release that is blocked has no path either, but its upgrade is not
	// stopped: it failed.
	stopped := !wanted && (gone == "" || in.Spec.TargetRelease == "" || len(status.Path) > 0)
	// say adds what to the message of a phase that stays, and is the message
	// of another one.
	say := func(phase k4allv1alpha1.ClusterUpgradePhase, what string) {
		if o.Message != "" {
			what = o.Message + "; " + what
		}
		if i := inPhase(hostHold); i >= 0 && mine && !stopped {
			what += fmt.Sprintf("; k4all-upgrade on %s has stopped waiting for it (%s): once the new version runs, "+
				"run there: sudo k4all-upgrade clear-hold && sudo k4all-upgrade resume", nodes[i].Name, hostHold)
		}
		if status.Phase == phase || status.Phase == k4allv1alpha1.ClusterUpgradeSucceeded {
			status.Message = strings.TrimPrefix(status.Message+"; "+what, "; ")
			return
		}
		status.Phase, status.Message = phase, what
	}
	next := fmt.Sprintf("try %d of %d of k4all-operator %s", o.Tries+1, OperatorTries, o.Version)
	switch {
	case o.Trying():
		if wanted {
			say(k4allv1alpha1.ClusterUpgradeProgressing, fmt.Sprintf("try %d of %d of k4all-operator %s runs", o.Tries, OperatorTries, o.Version))
		}
	case stopped:
		if len(o.Reasons) > 0 {
			say(status.Phase, "it is not tried again: nothing asks for "+o.Release+" any more")
		}
	case gone != "":
		say(k4allv1alpha1.ClusterUpgradeFailed, "it is not tried again: "+gone)
		return nil, status.Phase == k4allv1alpha1.ClusterUpgradeFailed, false
	case in.Retry:
		say(k4allv1alpha1.ClusterUpgradeProgressing, "it is tried again from the start")
		return []Action{{Kind: TryOperator, Release: o.Version}}, false, false
	case o.Tries >= OperatorTries:
		say(k4allv1alpha1.ClusterUpgradeFailed, "it is not tried again by itself; a newer version is. To try it again, once the cause is gone: "+
			"kubectl annotate clusterupgrade "+k4allv1alpha1.ClusterUpgradeName+" "+k4allv1alpha1.ClusterUpgradeRetryAnnotation+"=now --overwrite")
		return nil, status.Phase == k4allv1alpha1.ClusterUpgradeFailed, false
	case o.DoneAt == nil:
		say(k4allv1alpha1.ClusterUpgradeProgressing, fmt.Sprintf("%s starts %d minutes after the way back, which is not over",
			next, int(OperatorTryPause.Minutes())))
	case in.Spec.Paused:
		say(k4allv1alpha1.ClusterUpgradePaused, next+" waits: the upgrade is paused")
	case o.Tries > 0 && in.Now.Before(o.DoneAt.Add(OperatorTryPause)):
		say(k4allv1alpha1.ClusterUpgradeProgressing, next+" starts at "+o.DoneAt.Add(OperatorTryPause).UTC().Format(time.RFC3339))
	case o.Release != "" && in.Graph == nil:
		say(k4allv1alpha1.ClusterUpgradeProgressing, fmt.Sprintf("%s waits: cannot read the upgrade graph: %v", next, in.GraphErr))
	default:
		sync, _, noSync := SyncNode(nodes)
		// Only a cluster patch needs every node on one release: the nodes come
		// to another release one after the other, and its manifest is synced
		// with the first.
		patch := ""
		if o.Release != "" {
			if r, _ := in.Graph.Find(o.Release); r.ClusterPatch {
				patch = o.Release
			}
		}
		if w := clusterStepWait(in, nodes, status, patch, syncChoice{node: sync, wait: noSync, syncs: true}, rm); w.message != "" {
			if i := slices.IndexFunc(nodes, func(n Node) bool { return n.Name == sync && sync != "" }); i >= 0 {
				noteWait(&status.Nodes[i], w)
			}
			say(k4allv1alpha1.ClusterUpgradeProgressing, next+" waits: "+w.message)
			return nil, false, true
		}
		say(k4allv1alpha1.ClusterUpgradeProgressing, next+" starts now")
		return []Action{{Kind: TryOperator, Node: sync, Release: o.Version, Try: o.Tries + 1}}, false, false
	}
	return nil, false, false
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
// person. nil when there is nothing to forget, or nothing is asked.
func startsOver(in Input, actions []Action) []Action {
	if in.Operator == nil || in.Operator.Tries == 0 ||
		!slices.ContainsFunc(actions, func(a Action) bool { return a.Kind == SetTarget }) {
		return nil
	}
	return []Action{{Kind: TryOperator, Release: in.Operator.Version}}
}
