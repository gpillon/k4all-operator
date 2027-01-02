package clusterupgrade

import (
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/remediation"
)

// CheckInterval is how often the readiness is checked while a release is
// available or an upgrade runs: status.readiness and the Node annotation
// drain-readiness, which k4all-upgrade takes as stale after 35 minutes. The
// check before a cordon and the one asked for with the check-readiness
// annotation come on top.
const CheckInterval = 30 * time.Minute

// ReadinessPlan is what this reconcile's readiness check is about.
type ReadinessPlan struct {
	// The node Decide cordons next when nothing holds it; "" when no cordon
	// is due (a node in flight, paused, a node not Ready, the budgets
	// settling, or nothing to do). Its live check, with dry-run evictions
	// of its pods, comes before Decide.
	Next string
	// The node Decide asks for a cluster patch next when nothing holds the
	// cluster step; "" when no request is due. Its check comes before
	// Decide too: the cluster findings that block hold the request. So it is
	// before the next try of the operator's own update.
	Sync string
	// The report's release: targetRelease while the upgrade has a hop to
	// run, else the newest of availableReleases, "" when nothing is ahead;
	// and the hops to it. The cluster step of a path to a cluster patch is
	// no hop: no node is drained or rebooted for it.
	Release string
	Hops    int32
	// ClusterOnly: all that is left to Release is a cluster patch alone, so
	// the check is about the cluster and about no node's drain (hops: 0).
	// Its verdict goes to the sync node (SyncNode), for the cluster patch's
	// version.
	ClusterOnly bool
	// The nodes done with the first of those hops, and the external ones: not
	// checked.
	Done []string
	// Periodic: checks run every CheckInterval (a release is available, or
	// an upgrade runs); Due: one is due now (the report is that old or for
	// another release, or there is none).
	Periodic, Due bool
}

// PlanReadiness says what the readiness check of this reconcile is about,
// from the state Decide works from (in.Readiness is not read).
func PlanReadiness(in Input) ReadinessPlan {
	in.Readiness = nil
	// The records' conditions are read on this check's facts: plan as if
	// they held, so that the node a restore lets start next is checked with
	// its dry runs. Decide, with the check, is the one that waits.
	records := make([]remediation.Observed, len(in.Records))
	for i, o := range in.Records {
		o.Ready, o.Restored, o.RestoreWhen, o.Failure = true, true, true, ""
		records[i] = o
	}
	in.Records = records
	status, actions, _ := decide(in)
	var p ReadinessPlan
	for _, n := range in.Nodes {
		if n.External {
			p.Done = append(p.Done, n.Name) // never drained: nothing to check
		}
	}
	for _, a := range actions {
		switch {
		case a.Kind == Cordon:
			p.Next = a.Node
		case a.Kind == SetTarget && a.Release != "" && a.Release == pathClusterPatch(status),
			a.Kind == TryOperator && a.Try > 0:
			p.Sync = a.Node
		}
	}
	first := ""
	switch {
	case in.Spec.TargetRelease != "" && status.CurrentHop != "":
		p.Release, first = in.Spec.TargetRelease, status.CurrentHop
		for _, h := range status.Path {
			if h.Phase != k4allv1alpha1.HopDone && !h.ClusterPatch {
				p.Hops++
			}
		}
		p.ClusterOnly = p.Hops == 0 && status.CurrentHop == pathClusterPatch(status)
	case len(status.AvailableReleases) > 0:
		newest := status.AvailableReleases[len(status.AvailableReleases)-1]
		p.Release, p.Hops = newest.Version, int32(len(newest.Path))
		if newest.ClusterPatch && p.Hops > 0 {
			p.Hops--
		}
		p.ClusterOnly = newest.ClusterPatch && p.Hops == 0
		if len(newest.Path) > 0 {
			first = newest.Path[0]
		}
	default:
		if status.Phase != k4allv1alpha1.ClusterUpgradeSucceeded {
			p.Release = in.Spec.TargetRelease
		}
		return p
	}
	if first != "" && !p.ClusterOnly {
		for _, n := range sortedNodes(in.Nodes, in.SelfNode) {
			if release := n.Annotations[k4allv1alpha1.NodeReleaseAnnotation]; !n.External && release != "" && !older(release, first) {
				p.Done = append(p.Done, n.Name)
			}
		}
	}
	p.Periodic = true
	last := in.Previous.Readiness
	p.Due = last == nil || last.Release != p.Release || !in.Now.Before(NextCheck(last))
	return p
}

// reportIsOver tells whether the last report is about an upgrade that is over,
// and no other is ahead: it says what a drain would do that nobody plans. One
// that a person asks for then (check-readiness) names no release, and stays.
func reportIsOver(in Input, status k4allv1alpha1.ClusterUpgradeStatus) bool {
	last := in.Previous.Readiness
	ended := status.Phase == k4allv1alpha1.ClusterUpgradeSucceeded || status.Phase == k4allv1alpha1.ClusterUpgradeIdle
	return last != nil && last.Release != "" && in.Graph != nil && ended && len(status.AvailableReleases) == 0 &&
		status.CurrentRelease != "" && !after(last.Release, status.CurrentRelease)
}

// NextCheck is when the periodic check after report is due.
func NextCheck(report *k4allv1alpha1.ReadinessReport) time.Time {
	return report.CheckedAt.Add(CheckInterval)
}
