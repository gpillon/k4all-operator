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
// pods of the DaemonSets on the node that finished last (waitForAgents), and
// the components that roll out (waitForComponents). What is broken holds
// nothing: the upgrade may be what repairs it.

// componentWait is how long after the apply of a component the next node
// waits for its rollout: the time after which most components are Failed.
// KubeVirt and CDI may take longer.
const componentWait = 10 * time.Minute

// agentWait is how long after a node finished the next one waits for its
// DaemonSet pods.
const agentWait = 5 * time.Minute

// Component is a component of the cluster's ReleaseManifest that is not
// Installed: one that rolls out (Installing, Upgrading), or that is Failed.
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
		case k4allv1alpha1.ComponentStateInstalling, k4allv1alpha1.ComponentStateUpgrading, k4allv1alpha1.ComponentStateFailed:
			since := c.LastTransitionTime.Time
			if c.Rollout != nil {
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
// that is replacing one. A single node is not drained, and waits for none.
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
// waits for. "" when there are none.
func NotInstalled(in Input) string {
	var names []string
	for _, c := range in.Components {
		if !c.rollsOut(in.Now) || len(in.Nodes) <= 1 {
			names = append(names, fmt.Sprintf("%s (%s)", c.Name, c.State))
		}
	}
	if len(names) == 0 {
		return ""
	}
	return "components that are not Installed: " + strings.Join(names, ", ")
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
	if n := lastDone(status, now); n != nil {
		return n.Name
	}
	return ""
}

func lastDone(status k4allv1alpha1.ClusterUpgradeStatus, now time.Time) *k4allv1alpha1.NodeUpgradeStatus {
	var last *k4allv1alpha1.NodeUpgradeStatus
	for i := range status.Nodes {
		n := &status.Nodes[i]
		if n.CompletedAt != nil && now.Sub(n.CompletedAt.Time) < agentWait &&
			(last == nil || n.CompletedAt.After(last.CompletedAt.Time)) {
			last = n
		}
	}
	return last
}

// waitForAgents names the DaemonSet pod that the next node waits for, on the
// node that finished last (k4all-operator#184): the Ingress and the storage
// of a node come back some time after it is Ready. A pod that was not Ready
// before that node's hop does not count.
func waitForAgents(in Input) string {
	node := lastDone(in.Previous, in.Now)
	if node == nil || len(in.Nodes) <= 1 {
		return ""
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
