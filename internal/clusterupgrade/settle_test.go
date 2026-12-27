package clusterupgrade

import (
	"reflect"
	"testing"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	installing = k4allv1alpha1.ComponentStateInstalling
	rollingOut = k4allv1alpha1.ComponentStateUpgrading
	broken     = k4allv1alpha1.ComponentStateFailed
)

func minutesAgo(m float64) time.Time { return now.Add(-time.Duration(m * float64(time.Minute))) }

// The next node waits for a component that rolls out, ten minutes after its
// apply at most, and never for one that is Failed: the upgrade may be what
// repairs it. The status names both (#205).
func TestDecide_TheNextNodeWaitsForAComponentThatRollsOut(t *testing.T) {
	for name, c := range map[string]struct {
		components []Component
		nodes      []Node // three nodes when nil
		waits      bool
		message    string
	}{
		"none": {nil, nil, false, ""},
		"one rolls out": {[]Component{{"traefik", rollingOut, minutesAgo(9)}}, nil, true,
			"v2.6.0: waiting for the rollout of traefik, for 10 minutes at most"},
		"two, and one is broken": {[]Component{{"cdi", installing, minutesAgo(1)}, {"kubevirt", rollingOut, minutesAgo(2)}, {"velero", broken, minutesAgo(1)}}, nil, true,
			"v2.6.0: waiting for the rollout of cdi, kubevirt, for 10 minutes at most; components that are not Installed: velero (Failed)"},
		"broken": {[]Component{{"traefik", broken, minutesAgo(1)}}, nil, false,
			"components that are not Installed: traefik (Failed)"},
		"it takes longer than ten minutes": {[]Component{{"kubevirt", rollingOut, minutesAgo(10)}}, nil, false,
			"components that are not Installed: kubevirt (Upgrading)"},
		"a single node": {[]Component{{"traefik", installing, minutesAgo(1)}}, []Node{node("cp-0", "bootstrap", "v2.5.0")}, false,
			"components that are not Installed: traefik (Installing)"},
	} {
		t.Run(name, func(t *testing.T) {
			nodes := c.nodes
			if nodes == nil {
				nodes = threeNodes("v2.5.0")
			}
			status, actions := Decide(Input{Spec: target("v2.7.0"), Nodes: nodes, Graph: graph(t), Now: now, Components: c.components})

			if cordons := len(actions) > 0 && actions[0].Kind == Cordon; cordons == c.waits {
				t.Errorf("actions %v, waits %t", actions, c.waits)
			}
			expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, c.message)
		})
	}
}

// After a node finished, the next one waits for the DaemonSet pods there,
// five minutes at most. A pod that was not Ready before that node's hop does
// not count (#184).
func TestDecide_TheNextNodeWaitsForTheDaemonSetPodsOfTheLastOne(t *testing.T) {
	const waiting = "v2.6.0: waiting for pod traefik/traefik-a on cp-0 to be Ready, for 5 minutes at most"
	pod := func(namespace, name string, since time.Time) AgentPod { return AgentPod{namespace, name, since} }
	for name, c := range map[string]struct {
		done    float64 // minutes since cp-0 finished
		agents  []AgentPod
		message string // "" when the next node starts
	}{
		"all are back":             {0, nil, ""},
		"one is not":               {1, []AgentPod{pod("traefik", "traefik-a", minutesAgo(4))}, waiting},
		"made after the hop began": {1, []AgentPod{pod("traefik", "traefik-a", minutesAgo(9))}, waiting},
		"broken before the hop":    {1, []AgentPod{pod("traefik", "traefik-a", minutesAgo(9.5))}, ""},
		"after five minutes":       {5, []AgentPod{pod("traefik", "traefik-a", minutesAgo(4))}, ""},
		"two, and one broken before": {1, []AgentPod{pod("traefik", "traefik-a", minutesAgo(2)), pod("logs", "agent-x", minutesAgo(300)),
			pod("topolvm-system", "node-b", minutesAgo(2))},
			"v2.6.0: waiting for pod topolvm-system/node-b and 1 more on cp-0 to be Ready, for 5 minutes at most"},
	} {
		t.Run(name, func(t *testing.T) {
			started, completed := metav1.NewTime(minutesAgo(9)), metav1.NewTime(minutesAgo(c.done))
			previous := k4allv1alpha1.ClusterUpgradeStatus{Nodes: []k4allv1alpha1.NodeUpgradeStatus{
				{Name: "cp-0", Phase: k4allv1alpha1.NodeUpgradeDone, StartedAt: &started, CompletedAt: &completed}}}
			nodes := []Node{node("cp-0", "bootstrap", "v2.6.0"), node("cp-1", "control", "v2.5.0"), node("w-0", "worker", "v2.5.0")}
			status, actions := Decide(Input{Spec: target("v2.6.0"), Previous: previous, Nodes: nodes, Graph: graph(t), Now: now, Agents: c.agents})
			if c.message == "" {
				expectActions(t, actions, Action{Kind: Cordon, Node: "cp-1"})
				return
			}
			expectActions(t, actions)
			expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, c.message)
		})
	}
}

// Right after a node's hop two looks are still to come: the release
// controller's at the components, and, when the operator stopped before it
// wrote that the node is done, its own at the node's pods.
func TestDecide_TheNextNodeWaitsForTheLooksAfterAHop(t *testing.T) {
	nodes := []Node{node("cp-0", "bootstrap", "v2.6.0"), node("cp-1", "control", "v2.5.0"), node("w-0", "worker", "v2.5.0")}
	done := func(m float64) k4allv1alpha1.ClusterUpgradeStatus {
		started, completed := metav1.NewTime(minutesAgo(m+5)), metav1.NewTime(minutesAgo(m))
		return k4allv1alpha1.ClusterUpgradeStatus{Nodes: []k4allv1alpha1.NodeUpgradeStatus{
			{Name: "cp-0", Phase: k4allv1alpha1.NodeUpgradeDone, StartedAt: &started, CompletedAt: &completed}}}
	}
	notWritten := done(0)
	notWritten.Nodes[0].Phase, notWritten.Nodes[0].CompletedAt = k4allv1alpha1.NodeUpgradeUpgrading, nil
	for name, c := range map[string]struct {
		previous k4allv1alpha1.ClusterUpgradeStatus
		paused   bool
		message  string // "" when the next node starts
	}{
		"the release controller has not looked": {done(1), true, "v2.6.0: waiting for k4all to look at the components after the hop of cp-0"},
		"it does not look for five minutes":     {done(5), true, ""},
		"it has looked":                         {done(1), false, ""},
		"no node finished yet":                  {k4allv1alpha1.ClusterUpgradeStatus{}, true, ""},
		"the end of the hop was not written":    {notWritten, false, "v2.6.0: waiting for a look at the DaemonSet pods on cp-0"},
	} {
		t.Run(name, func(t *testing.T) {
			status, actions := Decide(Input{Spec: target("v2.6.0"), Previous: c.previous, Nodes: nodes, Graph: graph(t), Now: now, ManifestPaused: c.paused})
			if c.message == "" {
				expectActions(t, actions, Action{Kind: Cordon, Node: "cp-1"})
				return
			}
			expectActions(t, actions)
			expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, c.message)
		})
	}
}

// Components reads the time of the apply, and leaves out what does not roll
// out: an Installed component, one that is being removed or that waits.
func TestComponents(t *testing.T) {
	applied, state := metav1.NewTime(minutesAgo(3)), metav1.NewTime(minutesAgo(8))
	got := Components(map[string]k4allv1alpha1.ComponentStatus{
		"traefik":  {State: installing, LastTransitionTime: state, Rollout: &k4allv1alpha1.ComponentRollout{Since: applied}},
		"kubevirt": {State: rollingOut, LastTransitionTime: state},
		"velero":   {State: broken, LastTransitionTime: state},
		"cilium":   {State: k4allv1alpha1.ComponentStateInstalled, LastTransitionTime: state},
		"calico":   {State: k4allv1alpha1.ComponentStateSkipped, LastTransitionTime: state},
		"rook":     {State: k4allv1alpha1.ComponentStateUninstalling, LastTransitionTime: state},
	})
	want := []Component{{"kubevirt", rollingOut, state.Time}, {"traefik", installing, applied.Time}, {"velero", broken, state.Time}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// Between two daemons that Rook replaces Ceph is healthy, and a drain then
// takes a second mon away (k4all-operator#241): the next node waits while
// Rook gets on, and ten minutes after its last daemon.
func TestDecide_TheNextNodeWaitsForRook(t *testing.T) {
	nodes := []Node{node("cp-0", "bootstrap", "v2.6.0"), node("w-0", "worker", "v2.5.0"), node("w-1", "worker", "v2.5.0")}
	old := []string{"rook-ceph-mon-b", "rook-ceph-osd-0", "rook-ceph-osd-1"}
	for name, c := range map[string]struct {
		ceph    *CephRollout
		nodes   []Node
		message string // "" when the next node starts
	}{
		"no Ceph of Rook's":            {nil, nodes, ""},
		"every daemon is replaced":     {&CephRollout{Since: minutesAgo(1)}, nodes, ""},
		"some daemons are not":         {&CephRollout{Old: old, Since: minutesAgo(1)}, nodes, "v2.6.0: waiting for Rook to replace rook-ceph-mon-b and 2 more, until 10 minutes after the last Ceph daemon it replaced"},
		"one is not, nine minutes on":  {&CephRollout{Old: old[2:], Progressing: true, Since: minutesAgo(9)}, nodes, "v2.6.0: waiting for Rook to replace rook-ceph-osd-1, until 10 minutes after the last Ceph daemon it replaced"},
		"Rook is still at work":        {&CephRollout{Progressing: true, Since: minutesAgo(1)}, nodes, "v2.6.0: waiting for Rook to finish its work on Ceph, until 10 minutes after the last Ceph daemon it replaced"},
		"Rook does not get on":         {&CephRollout{Old: old, Progressing: true, Since: minutesAgo(10)}, nodes, ""},
		"a single node is not drained": {&CephRollout{Old: old, Since: minutesAgo(1)}, []Node{node("cp-0", "bootstrap", "v2.5.0")}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			status, actions := Decide(Input{Spec: target("v2.6.0"), Nodes: c.nodes, Graph: graph(t), Now: now, Ceph: c.ceph})
			if c.message == "" {
				if len(actions) == 0 {
					t.Fatalf("no action: %q", status.Message)
				}
				return
			}
			expectActions(t, actions)
			expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, c.message)
		})
	}
}

// What the upgrade goes on with is named: also the Ceph daemons.
func TestNotInstalled_NamesTheOldCephDaemons(t *testing.T) {
	in := Input{Nodes: []Node{{}, {}}, Now: now, Ceph: &CephRollout{Old: []string{"rook-ceph-osd-1"}, Since: minutesAgo(11)}}
	if got, want := NotInstalled(in), "Ceph daemons that Rook has not replaced: rook-ceph-osd-1"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	in.Components = []Component{{Name: "velero", State: k4allv1alpha1.ComponentStateFailed}}
	if got, want := NotInstalled(in), "components that are not Installed: velero (Failed); Ceph daemons that Rook has not replaced: rook-ceph-osd-1"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}
