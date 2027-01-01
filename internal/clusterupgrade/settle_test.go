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
		"nor after nine minutes":                {done(9), true, "v2.6.0: waiting for k4all to look at the components after the hop of cp-0"},
		"it does not look for ten minutes":      {done(10), true, ""},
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
		"nmstate":  {State: k4allv1alpha1.ComponentStatePending, LastTransitionTime: state, Rollout: &k4allv1alpha1.ComponentRollout{Since: applied}},
	})
	want := []Component{{"kubevirt", rollingOut, state.Time}, {"nmstate", k4allv1alpha1.ComponentStatePending, state.Time}, {"traefik", installing, applied.Time}, {"velero", broken, state.Time}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// Between two daemons that Rook replaces Ceph is healthy, and a drain then
// takes a second mon away (k4all-operator#241): the next node waits while
// Rook gets on, until ten minutes after its last daemon, and never for more
// than an hour after the last node's hop, whatever Rook does.
func TestDecide_TheNextNodeWaitsForRook(t *testing.T) {
	nodes := []Node{node("cp-0", "bootstrap", "v2.6.0"), node("w-0", "worker", "v2.5.0"), node("w-1", "worker", "v2.5.0")}
	old := []string{"rook-ceph-mon-b", "rook-ceph-osd-0", "rook-ceph-osd-1"}
	const (
		end   = ": until 10 minutes after the last Ceph daemon it replaced, and for 60 minutes at most after the last node"
		three = "v2.6.0: waiting for Rook to replace rook-ceph-mon-b and 2 more" + end
		one   = "v2.6.0: waiting for Rook to replace rook-ceph-osd-1" + end
		work  = "v2.6.0: waiting for Rook to finish its work on Ceph" + end
	)
	begun := func(m float64) k4allv1alpha1.ClusterUpgradeStatus {
		started := metav1.NewTime(minutesAgo(m))
		return k4allv1alpha1.ClusterUpgradeStatus{Path: []k4allv1alpha1.Hop{
			{Release: "v2.6.0", Phase: k4allv1alpha1.HopInProgress, StartedAt: &started}}}
	}
	done := func(m float64) k4allv1alpha1.ClusterUpgradeStatus {
		status, completed := begun(m+30), metav1.NewTime(minutesAgo(m))
		status.Nodes = []k4allv1alpha1.NodeUpgradeStatus{{Name: "cp-0", Phase: k4allv1alpha1.NodeUpgradeDone, CompletedAt: &completed}}
		return status
	}
	for name, c := range map[string]struct {
		ceph     *CephRollout
		previous k4allv1alpha1.ClusterUpgradeStatus
		message  string // "" when the next node starts
	}{
		"no Ceph of Rook's":              {message: ""},
		"every daemon is replaced":       {ceph: &CephRollout{Changed: minutesAgo(1), Replaced: minutesAgo(1)}},
		"some daemons are not":           {ceph: &CephRollout{Old: old, Changed: minutesAgo(20), Replaced: minutesAgo(1)}, message: three},
		"one is not, nine minutes on":    {ceph: &CephRollout{Old: old[2:], Progressing: true, Changed: minutesAgo(30), Replaced: minutesAgo(9)}, message: one},
		"Rook is still at work":          {ceph: &CephRollout{Progressing: true, Changed: minutesAgo(30), Replaced: minutesAgo(1)}, message: work},
		"Rook has not begun yet":         {ceph: &CephRollout{Old: old, Changed: minutesAgo(1), Replaced: minutesAgo(6000)}, message: three},
		"a node has just finished":       {ceph: &CephRollout{Old: old[2:], Changed: minutesAgo(90), Replaced: minutesAgo(11)}, previous: done(1), message: one},
		"Rook does not get on":           {ceph: &CephRollout{Old: old, Progressing: true, Changed: minutesAgo(30), Replaced: minutesAgo(10)}},
		"nor after the last node's hop":  {ceph: &CephRollout{Old: old, Progressing: true, Changed: minutesAgo(90), Replaced: minutesAgo(80)}, previous: done(10)},
		"it makes pods without an end":   {ceph: &CephRollout{Progressing: true, Changed: minutesAgo(60), Replaced: minutesAgo(2)}, previous: begun(60)},
		"before the hour is over":        {ceph: &CephRollout{Progressing: true, Changed: minutesAgo(600), Replaced: minutesAgo(2)}, previous: begun(59), message: work},
		"two tools change it in turn":    {ceph: &CephRollout{Old: old, Changed: minutesAgo(1), Replaced: minutesAgo(2)}, previous: done(60)},
		"also after the last node's hop": {ceph: &CephRollout{Old: old, Progressing: true, Changed: minutesAgo(6000), Replaced: minutesAgo(2)}, previous: done(60)},
		"a pod dated in the future":      {ceph: &CephRollout{Old: old, Changed: minutesAgo(60), Replaced: minutesAgo(-2880)}, previous: done(60)},
	} {
		t.Run(name, func(t *testing.T) {
			status, actions := Decide(Input{Spec: target("v2.6.0"), Previous: c.previous, Nodes: nodes, Graph: graph(t), Now: now, Ceph: c.ceph})
			if c.message == "" {
				if len(actions) != 1 || actions[0].Kind != Cordon {
					t.Fatalf("%v, %q: want the next cordon", actions, status.Message)
				}
				return
			}
			expectActions(t, actions)
			expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, c.message)
		})
	}
}

// The cordon of a single node is enough to stop Ceph (k4all-operator#266): the
// daemon that Rook has stopped finds no node until the reboot is over. So its
// next hop waits too, with the same end, and for nothing but Ceph.
func TestDecide_TheNextHopOfASingleNodeWaitsForRook(t *testing.T) {
	// The hop to v2.6.0 ended m minutes ago, the one to v2.6.1 is next.
	done := func(m float64) k4allv1alpha1.ClusterUpgradeStatus {
		started, completed := metav1.NewTime(minutesAgo(m+15)), metav1.NewTime(minutesAgo(m))
		return k4allv1alpha1.ClusterUpgradeStatus{
			Path: []k4allv1alpha1.Hop{{Release: "v2.6.1", Phase: k4allv1alpha1.HopInProgress, StartedAt: &completed}},
			Nodes: []k4allv1alpha1.NodeUpgradeStatus{{Name: "cp-0", Phase: k4allv1alpha1.NodeUpgradeDone,
				StartedAt: &started, CompletedAt: &completed}}}
	}
	old := []string{"rook-ceph-mon-a", "rook-ceph-osd-0"}
	const (
		end   = ": until 10 minutes after the last Ceph daemon it replaced, and for 60 minutes at most after the last hop"
		two   = "v2.6.1: waiting for Rook to replace rook-ceph-mon-a and 1 more" + end
		work  = "v2.6.1: waiting for Rook to finish its work on Ceph" + end
		hours = 6000
	)
	rolling := []Component{{Name: "traefik", State: installing, Since: minutesAgo(1)}}
	for name, c := range map[string]struct {
		ceph       *CephRollout
		components []Component
		previous   k4allv1alpha1.ClusterUpgradeStatus
		message    string // "" when the hop starts
	}{
		"no Ceph of Rook's":                {previous: done(0)},
		"nor with a component at work":     {previous: done(0), components: rolling},
		"every daemon is replaced":         {ceph: &CephRollout{Changed: minutesAgo(3), Replaced: minutesAgo(1)}, previous: done(0)},
		"Rook has not begun yet":           {ceph: &CephRollout{Old: old, Changed: minutesAgo(1), Replaced: minutesAgo(hours)}, previous: done(0), message: two},
		"Rook is still at work":            {ceph: &CephRollout{Progressing: true, Changed: minutesAgo(30), Replaced: minutesAgo(1)}, previous: done(20), message: work},
		"Rook does not get on":             {ceph: &CephRollout{Old: old, Progressing: true, Changed: minutesAgo(30), Replaced: minutesAgo(10)}, previous: done(20)},
		"Rook goes on without an end":      {ceph: &CephRollout{Old: old, Progressing: true, Changed: minutesAgo(1), Replaced: minutesAgo(1)}, previous: done(60)},
		"an old daemon before the upgrade": {ceph: &CephRollout{Old: old, Changed: minutesAgo(hours), Replaced: minutesAgo(hours)}},
	} {
		t.Run(name, func(t *testing.T) {
			status, actions := Decide(Input{Spec: target("v2.6.1"), Previous: c.previous, Nodes: []Node{node("cp-0", "bootstrap", "v2.6.0")},
				Graph: graph(t), Now: now, Ceph: c.ceph, Components: c.components})
			if c.message == "" {
				expectActions(t, actions, Action{Kind: Cordon, Node: "cp-0"}, Action{Kind: SetTarget, Node: "cp-0", Release: "v2.6.1"})
				return
			}
			expectActions(t, actions)
			expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, c.message)
		})
	}
}

// Ceph is read only when a node may be next.
func TestReadsCeph(t *testing.T) {
	two := []Node{node("cp-0", "bootstrap", "v2.6.0"), node("w-0", "worker", "v2.5.0")}
	busy := node("w-0", "worker", "v2.5.0")
	busy.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] = k4allv1alpha1.NodeCordonedByOperator
	for name, c := range map[string]struct {
		in   Input
		want bool
	}{
		"a node is next":  {Input{Spec: target("v2.6.0"), Nodes: two}, true},
		"no target":       {Input{Nodes: two}, false},
		"a single node":   {Input{Spec: target("v2.6.0"), Nodes: two[:1]}, true},
		"it is in a hop":  {Input{Spec: target("v2.6.0"), Nodes: []Node{busy}}, false},
		"a node in a hop": {Input{Spec: target("v2.6.0"), Nodes: []Node{two[0], busy}}, false},
	} {
		if got := ReadsCeph(c.in); got != c.want {
			t.Errorf("%s: %t", name, got)
		}
	}
}

// What the upgrade goes on with is named: also the Ceph daemons.
func TestNotInstalled_NamesTheOldCephDaemons(t *testing.T) {
	in := Input{Nodes: []Node{{}, {}}, Now: now, Ceph: &CephRollout{Old: []string{"rook-ceph-osd-1"}, Changed: minutesAgo(30), Replaced: minutesAgo(11)}}
	if got, want := NotInstalled(in, k4allv1alpha1.ClusterUpgradeStatus{}), "Ceph daemons that Rook has not replaced: rook-ceph-osd-1"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	in.Components = []Component{{Name: "velero", State: k4allv1alpha1.ComponentStateFailed}}
	if got, want := NotInstalled(in, k4allv1alpha1.ClusterUpgradeStatus{}), "components that are not Installed: velero (Failed); Ceph daemons that Rook has not replaced: rook-ceph-osd-1"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}
