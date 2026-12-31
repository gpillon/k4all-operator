package clusterupgrade

import (
	"encoding/json"
	"strings"
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/upgradegraph"
)

// An upgrade of Kubernetes starts on any control plane (k4all#557).

// kubernetesGraph has a hop that leaves a release before v2.9.0, and one that
// leaves v2.9.0; both bring a new Kubernetes.
func kubernetesGraph(t *testing.T) *upgradegraph.Graph {
	t.Helper()
	rel := func(version, kind, minFrom, kubernetes string) map[string]any {
		return map[string]any{"version": version, "kind": kind, "minFrom": minFrom, "kubernetes": kubernetes,
			"crio": "1.36", "fedora": 45, "syncManifest": true}
	}
	doc, err := json.Marshal(map[string]any{"releases": []any{
		rel("v2.8.0", "minor", "v2.7.8", "1.36.8"), rel("v2.8.9", "patch", "v2.8.0", "1.36.9"),
		rel("v2.9.0", "minor", "v2.8.9", "1.37.0"), rel("v2.9.1", "patch", "v2.9.0", "1.37.1"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	g, err := upgradegraph.Parse(doc)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestDecide_OrderOfTheControlPlanes(t *testing.T) {
	for name, tc := range map[string]struct {
		releases string // of a1, b1 (the bootstrap node), c1, w1
		self     string
		want     string
	}{
		"any control plane, by name":              {releases: "v2.9.0 v2.9.0 v2.9.0 v2.9.0", want: "a1 b1 c1 w1"},
		"the operator's node last among them":     {releases: "v2.9.0 v2.9.0 v2.9.0 v2.9.0", self: "a1", want: "b1 c1 a1 w1"},
		"on the bootstrap node too":               {releases: "v2.9.0 v2.9.0 v2.9.0 v2.9.0", self: "b1", want: "a1 c1 b1 w1"},
		"a worker's release does not matter":      {releases: "v2.9.0 v2.9.0 v2.9.0 v2.8.9", want: "a1 b1 c1 w1"},
		"a release candidate has the new tool":    {releases: "v2.9.0-rc.1 v2.9.0-rc.1 v2.9.0-rc.1 v2.8.9", want: "a1 b1 c1 w1"},
		"the hop into v2.9.0":                     {releases: "v2.8.9 v2.8.9 v2.8.9 v2.8.9", want: "b1 a1 c1 w1"},
		"the hop into v2.9.0, operator on it":     {releases: "v2.8.9 v2.8.9 v2.8.9 v2.8.9", self: "b1", want: "b1 a1 c1 w1"},
		"in the middle of the hop into v2.9.0":    {releases: "v2.8.9 v2.9.0 v2.9.0 v2.8.9", want: "b1 a1 c1 w1"},
		"a control plane that reports no release": {releases: "- v2.9.0 v2.9.0 v2.9.0", want: "b1 a1 c1 w1"},
	} {
		t.Run(name, func(t *testing.T) {
			r := strings.Fields(tc.releases)
			nodes := []Node{node("w1", "worker", r[3]), node("c1", "control", r[2]), node("b1", "bootstrap", r[1]), node("a1", "control", r[0])}
			if r[0] == "-" {
				delete(nodes[3].Annotations, k4allv1alpha1.NodeReleaseAnnotation)
			}
			got := make([]string, 0, len(nodes))
			for _, n := range sortedNodes(nodes, tc.self) {
				got = append(got, n.Name)
			}
			if strings.Join(got, " ") != tc.want {
				t.Errorf("order = %v, want %s", got, tc.want)
			}
		})
	}
}

// The first node of a hop that changes Kubernetes, with the bootstrap node, and
// after its Node was deleted.
func TestDecide_AKubernetesUpgradeStartsWithoutTheBootstrapNode(t *testing.T) {
	for name, tc := range map[string]struct {
		nodes []Node
		to    string
		first string
	}{
		"no bootstrap node":           {nodes: []Node{node("c2", "control", "v2.9.0"), node("c1", "control", "v2.9.0")}, to: "v2.9.1", first: "c1"},
		"a control plane before it":   {nodes: []Node{node("b1", "bootstrap", "v2.9.0"), node("a1", "control", "v2.9.0")}, to: "v2.9.1", first: "a1"},
		"into v2.9.0, it goes first":  {nodes: []Node{node("b1", "bootstrap", "v2.8.9"), node("a1", "control", "v2.8.9")}, to: "v2.9.0", first: "b1"},
		"the one that is behind only": {nodes: []Node{node("b1", "bootstrap", "v2.9.0"), node("a1", "control", "v2.9.1")}, to: "v2.9.1", first: "b1"},
	} {
		t.Run(name, func(t *testing.T) {
			_, actions := Decide(Input{Spec: target(tc.to), Nodes: tc.nodes, Graph: kubernetesGraph(t), Now: now})
			expectActions(t, actions, Action{Kind: AskDownload, Node: tc.first, Release: tc.to})
		})
	}
}

// A control plane that a person upgrades has the turn: no other node is drained
// until it is over, also when its hop stopped in the middle, where it has no
// pause gate.
func TestDecide_WaitsForTheTurnOfAControlPlane(t *testing.T) {
	c1 := node("c1", "control", "v2.9.0")
	c1.Annotations[k4allv1alpha1.NodeUpgradeTurnAnnotation] = "v2.9.1"
	in := Input{Spec: target("v2.9.1"), Nodes: []Node{c1, node("c2", "control", "v2.9.0"), node("w1", "worker", "v2.9.0")},
		Graph: kubernetesGraph(t), Now: now}
	status, actions := Decide(in)
	expectActions(t, actions)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, "v2.9.1: waiting for the hop of c1 to v2.9.1")

	c1.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation] = hostHold
	c1.Annotations[k4allv1alpha1.NodeUpgradeMessageAnnotation] = "upgrade apply failed (rc 1)"
	status, actions = Decide(in)
	expectActions(t, actions)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing,
		"v2.9.1: waiting for the hop of c1 to v2.9.1, which is on HOLD: upgrade apply failed (rc 1)")

	// given up there: k4all-upgrade took the turn away
	delete(c1.Annotations, k4allv1alpha1.NodeUpgradeTurnAnnotation)
	delete(c1.Annotations, k4allv1alpha1.NodeUpgradePhaseAnnotation)
	_, actions = Decide(in)
	expectActions(t, actions, Action{Kind: AskDownload, Node: "c1", Release: "v2.9.1"})
}

// The node of the operator's own hop has the turn all along: it is in flight,
// and nothing waits for it.
func TestDecide_TheTurnOfTheNodeInFlightHoldsNothing(t *testing.T) {
	c1 := node("c1", "control", "v2.9.0")
	for key, value := range map[string]string{
		k4allv1alpha1.NodeUpgradeCordonedAnnotation: k4allv1alpha1.NodeCordonedByOperator,
		k4allv1alpha1.NodeUpgradeTargetAnnotation:   "v2.9.1",
		k4allv1alpha1.NodeUpgradeTurnAnnotation:     "v2.9.1",
		k4allv1alpha1.NodeUpgradePhaseAnnotation:    hostSync,
	} {
		c1.Annotations[key] = value
	}
	_, actions := Decide(Input{Spec: target("v2.9.1"), Nodes: []Node{c1, node("c2", "control", "v2.9.0")}, Graph: kubernetesGraph(t), Now: now})
	expectActions(t, actions, Action{Kind: Uncordon, Node: "c1"})
}
