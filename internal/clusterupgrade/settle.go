package clusterupgrade

import (
	"fmt"
	"slices"
	"strings"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// Before the next node is drained, the upgrade waits for what the cluster is
// still busy with, and each wait has an end: the budgets (waitForPDBs), the
// pods of the DaemonSets on the node that finished last (waitForAgents), the
// release controller's first look at the components after that node's hop
// (waitForLook), the components that roll out (waitForComponents), and the
// Ceph daemons that Rook replaces (waitForCeph). What is broken holds
// nothing: the upgrade may be what repairs it.
//
// A single node waits for Ceph alone. It is not drained, but it is cordoned
// until its reboot is over, and there is no other node: a daemon that Rook
// stops to replace it stays away for all that time, and the volumes stand
// still. The other components start again with the node.

// componentWait is how long after the apply of a component the next node
// waits for its rollout: the time after which most components are Failed.
// KubeVirt and CDI may take longer. The release controller stands still
// during a hop, and that time starts again after it: so it is for each node.
const componentWait = 10 * time.Minute

// agentWait is how long after a node finished the next one waits for its
// DaemonSet pods.
const agentWait = 5 * time.Minute

// lookWait is how long after a node finished the next one waits for the
// release controller's first look at the components: it applies each chart
// that changed before it writes their states.
const lookWait = 10 * time.Minute

// cephWait is how long after Rook last replaced a Ceph daemon the next node
// waits for the others: a big cluster gets the time it needs, and one where
// Rook never finishes does not hold the upgrade. cephWaitMax, after the last
// node's hop, is the end of that in every case: for a Rook that goes on making
// pods, as for a mon that never joins, or a CephCluster that two tools change
// in turn.
const (
	cephWait    = 10 * time.Minute
	cephWaitMax = time.Hour
)

// ManifestPausedReason is the reason of a ReleaseManifest's Ready condition,
// False, while the release controller stands still for a hop (its
// pausedReason, which a test of the controller compares with this): see
// Input.ManifestPaused.
const ManifestPausedReason = "UpgradeInProgress"

// Component is a component of the cluster's ReleaseManifest that is not
// Installed: one that rolls out or is about to (Pending, Installing,
// Upgrading), or that is Failed.
type Component struct {
	Name  string
	State k4allv1alpha1.ComponentState
	// Since is when it was applied, or came to this state.
	Since time.Time
}

// Components are the components of status that Input.Components lists,
// sorted by name.
func Components(status map[string]k4allv1alpha1.ComponentStatus) []Component {
	var out []Component
	for name, c := range status {
		switch c.State {
		case k4allv1alpha1.ComponentStatePending, k4allv1alpha1.ComponentStateInstalling,
			k4allv1alpha1.ComponentStateUpgrading, k4allv1alpha1.ComponentStateFailed:
			since := c.LastTransitionTime.Time
			if c.Rollout != nil && c.State != k4allv1alpha1.ComponentStatePending {
				since = c.Rollout.Since.Time
			}
			out = append(out, Component{Name: name, State: c.State, Since: since})
		}
	}
	slices.SortFunc(out, func(a, b Component) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// rollsOut tells whether the next node still waits for the rollout of c.
func (c Component) rollsOut(now time.Time) bool {
	return c.State != k4allv1alpha1.ComponentStateFailed && now.Sub(c.Since) < componentWait
}

// waitForComponents names the components whose rollout the next node waits
// for (k4all-operator#205): a drain takes a second pod away from a component
// that is replacing one. A single node waits for none.
func waitForComponents(in Input) string {
	var names []string
	for _, c := range in.Components {
		if c.rollsOut(in.Now) {
			names = append(names, c.Name)
		}
	}
	if len(names) == 0 || len(in.Nodes) <= 1 {
		return ""
	}
	return fmt.Sprintf("waiting for the rollout of %s, for %d minutes at most", strings.Join(names, ", "), int(componentWait.Minutes()))
}

// NotInstalled names the components an upgrade goes on with although they
// are not Installed: the Failed ones, and those whose rollout it no longer
// waits for; and the Ceph daemons that Rook has not replaced, once it no
// longer waits for them. "" when there are none.
func NotInstalled(in Input, status k4allv1alpha1.ClusterUpgradeStatus) string {
	var names []string
	for _, c := range in.Components {
		if !c.rollsOut(in.Now) || len(in.Nodes) <= 1 {
			names = append(names, fmt.Sprintf("%s (%s)", c.Name, c.State))
		}
	}
	var notes []string
	if len(names) > 0 {
		notes = append(notes, "components that are not Installed: "+strings.Join(names, ", "))
	}
	if c := in.Ceph; c != nil && len(c.Old) > 0 && waitForCeph(in, status) == "" {
		notes = append(notes, "Ceph daemons that Rook has not replaced: "+strings.Join(c.Old, ", "))
	}
	return strings.Join(notes, "; ")
}

// CephRollout is what Rook does with the daemons of the cluster's Ceph.
type CephRollout struct {
	// Progressing: Rook works on the CephCluster, or tries again.
	Progressing bool
	// Old are the daemons (mon, mgr, mds, OSD, rgw) that still have another
	// Rook or Ceph than the cluster is to have, sorted.
	Old []string
	// Changed is when Rook's Deployment or the CephCluster was last changed.
	Changed time.Time
	// Replaced is when the last pod of a daemon, or of Rook, was made.
	Replaced time.Time
}

// ReadsCeph tells whether Input.Ceph matters now: a node may be next. In
// the middle of a hop, or with nothing to do, nobody waits for Rook.
func ReadsCeph(in Input) bool {
	if in.Spec.TargetRelease == "" {
		return false
	}
	return !slices.ContainsFunc(in.Nodes, func(n Node) bool {
		return n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != ""
	})
}

// waitForCeph says that the next node waits for Rook, which replaces Ceph's
// daemons one by one (k4all-operator#241). Ceph is healthy between two of
// them, but a drain takes a mon away next to the one that Rook replaces, and
// the volumes stand still; and Rook leaves out the OSD of a node that is
// cordoned. On a single node the cordon alone does that: the daemon that Rook
// has stopped finds no node, until the reboot is over (k4all-operator#266).
//
// Its time begins when Rook got something to do: at a change of it or of the
// CephCluster, or at the end of the last node's hop, which held Rook up. Its
// end counts only from what the upgrade itself did: that hop, or the start of
// the hop to this release.
func waitForCeph(in Input, status k4allv1alpha1.ClusterUpgradeStatus) string {
	c := in.Ceph
	if c == nil || !c.Progressing && len(c.Old) == 0 {
		return ""
	}
	last := c.Changed
	if c.Replaced.After(last) {
		last = c.Replaced
	}
	var hop time.Time
	for _, n := range status.Nodes {
		if n.CompletedAt != nil && n.CompletedAt.After(hop) {
			hop = n.CompletedAt.Time
		}
	}
	if hop.After(last) {
		last = hop
	}
	for _, h := range status.Path {
		if h.Phase == k4allv1alpha1.HopInProgress && h.StartedAt != nil && h.StartedAt.After(hop) {
			hop = h.StartedAt.Time
		}
	}
	if in.Now.Sub(last) >= cephWait || in.Now.Sub(hop) >= cephWaitMax {
		return ""
	}
	what := "to finish its work on Ceph"
	if len(c.Old) > 0 {
		what = "to replace " + c.Old[0]
		if len(c.Old) > 1 {
			what += fmt.Sprintf(" and %d more", len(c.Old)-1)
		}
	}
	after := "node"
	if len(in.Nodes) == 1 {
		after = "hop"
	}
	return fmt.Sprintf("waiting for Rook %s: until %d minutes after the last Ceph daemon it replaced, and for %d minutes at most after the last %s",
		what, int(cephWait.Minutes()), int(cephWaitMax.Minutes()), after)
}

// AgentPod is the pod of a DaemonSet that is not Ready.
type AgentPod struct {
	Namespace, Name string
	// Since is when it stopped being Ready, or was made.
	Since time.Time
}

// LastDone is the node of status that finished last, while the next one may
// wait for its DaemonSet pods: Input.Agents are those of this node. "" when
// that time is over, or no node has finished.
func LastDone(status k4allv1alpha1.ClusterUpgradeStatus, now time.Time) string {
	if n := lastDone(status, now, agentWait); n != nil {
		return n.Name
	}
	return ""
}

func lastDone(status k4allv1alpha1.ClusterUpgradeStatus, now time.Time, wait time.Duration) *k4allv1alpha1.NodeUpgradeStatus {
	var last *k4allv1alpha1.NodeUpgradeStatus
	for i := range status.Nodes {
		n := &status.Nodes[i]
		if n.CompletedAt != nil && now.Sub(n.CompletedAt.Time) < wait &&
			(last == nil || n.CompletedAt.After(last.CompletedAt.Time)) {
			last = n
		}
	}
	return last
}

// justDone is the node whose hop ended less than wait ago, nil when there is
// none, on a single node, or when that node is the one to be drained next:
// its drain was stopped, and starts again.
func justDone(in Input, status k4allv1alpha1.ClusterUpgradeStatus, wait time.Duration) *k4allv1alpha1.NodeUpgradeStatus {
	node := lastDone(status, in.Now, wait)
	if i := nextPending(status); node == nil || len(in.Nodes) <= 1 || i >= 0 && status.Nodes[i].Name == node.Name {
		return nil
	}
	return node
}

// waitForLook says that the release controller has not looked at the
// components since the last node's hop: their states are from before it.
func waitForLook(in Input, status k4allv1alpha1.ClusterUpgradeStatus) string {
	node := justDone(in, status, lookWait)
	if node == nil || !in.ManifestPaused {
		return ""
	}
	return "waiting for k4all to look at the components after the hop of " + node.Name
}

// waitForAgents names the DaemonSet pod that the next node waits for, on the
// node that finished last (k4all-operator#184): the Ingress and the storage
// of a node come back some time after it is Ready. A pod that was not Ready
// before that node's hop does not count.
//
// in.Agents are the pods of the node that the previous status names. An
// operator that stopped before it wrote that status leaves the node to this
// pass (completedAt): its pods are read at the next one.
func waitForAgents(in Input, status k4allv1alpha1.ClusterUpgradeStatus) string {
	node := justDone(in, status, agentWait)
	if node == nil {
		return ""
	}
	if LastDone(in.Previous, in.Now) != node.Name {
		return "waiting for a look at the DaemonSet pods on " + node.Name
	}
	var late []string
	for _, p := range in.Agents {
		if node.StartedAt == nil || !p.Since.Before(node.StartedAt.Time) {
			late = append(late, p.Namespace+"/"+p.Name)
		}
	}
	if len(late) == 0 {
		return ""
	}
	slices.Sort(late)
	more := ""
	if len(late) > 1 {
		more = fmt.Sprintf(" and %d more", len(late)-1)
	}
	return fmt.Sprintf("waiting for pod %s%s on %s to be Ready, for %d minutes at most",
		late[0], more, node.Name, int(agentWait.Minutes()))
}
