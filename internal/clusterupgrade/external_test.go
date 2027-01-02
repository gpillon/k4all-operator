package clusterupgrade

import (
	"slices"
	"strings"
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// externalNode is an external node as the operator has marked it: with the
// release of the others, which must count for nothing.
func externalNode(name, release string) Node {
	n := node(name, k4allv1alpha1.NodeTypeExternal, release)
	n.External, n.KubeletVersion = true, "v1.35.4"
	return n
}

const patchHop = "v2.6.1"

func TestExternal_NoHopIsAskedOfIt(t *testing.T) {
	// The k4all nodes one after the other, then the end; never ext-0, whose
	// release stays behind all the time.
	for done := 0; done <= 3; done++ {
		nodes := threeNodes(firstHop)
		names := []string{opNode, "cp-1", "w-0"}
		for i := range nodes {
			if at := slices.Index(names, nodes[i].Name); at < done {
				nodes[i].Annotations[k4allv1alpha1.NodeReleaseAnnotation] = patchHop
			}
		}
		in := Input{Spec: target(patchHop), Nodes: append(nodes, externalNode("ext-0", firstHop)), Graph: graph(t), Now: now}
		status, actions := Decide(in)
		if done == 3 {
			expectActions(t, actions)
			expectPhase(t, status, k4allv1alpha1.ClusterUpgradeSucceeded, "")
		} else {
			expectActions(t, actions, Action{Kind: Cordon, Node: names[done]})
		}
		last := status.Nodes[len(status.Nodes)-1]
		if last.Name != "ext-0" || last.Role != "external" || last.Release != "" || last.Phase != k4allv1alpha1.NodeUpgradeDone ||
			!strings.Contains(last.Message, "Kubernetes v1.35.4") {
			t.Errorf("status of ext-0 = %+v, want external, with no release and its Kubernetes", last)
		}
		if in.Nodes[3].Annotations[k4allv1alpha1.NodeReleaseAnnotation] != firstHop {
			t.Fatal("Decide changed the annotations it was given")
		}
	}
}

func TestExternal_AwayStillHoldsTheUpgrade(t *testing.T) {
	ext := externalNode("ext-0", firstHop)
	ext.Ready = false
	status, actions := Decide(Input{Spec: target(patchHop), Nodes: append(threeNodes(firstHop), ext), Graph: graph(t), Now: now})
	expectActions(t, actions)
	if n := nodeStatus(t, status, "ext-0"); n.Reason != k4allv1alpha1.NodeReasonNotReady || !strings.Contains(status.Message, "waiting for ext-0 to be Ready") {
		t.Errorf("%q, ext-0 %+v: want NodeNotReady", status.Message, n)
	}
}

func TestExternal_TheClusterStepDoesNotReadItsRelease(t *testing.T) {
	in := clusterStepInput(t)
	in.Nodes = append(in.Nodes, externalNode("ext-0", ""), labeled(externalNode("a-ext", "v2.9.9")))
	_, actions := Decide(in)
	if len(actions) != 1 || actions[0].Kind != SetTarget || strings.Contains(actions[0].Node, "ext") {
		t.Errorf("actions = %+v, want the request on the sync node", actions)
	}
	if name, _, wait := SyncNode([]Node{labeled(externalNode("a-ext", ""))}); name != "" || wait == "" {
		t.Errorf("sync node %q (%s): an external control plane has no k4all-upgrade", name, wait)
	}
}

func TestExternal_InTheMiddleOfAStepItIsLetGo(t *testing.T) {
	in := Input{Spec: target(patchHop), Nodes: threeNodes(firstHop), Graph: graph(t), Now: now}
	for i := range in.Nodes {
		if in.Nodes[i].Name == opNode {
			in.Nodes[i].External = true
			in.Nodes[i].Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] = k4allv1alpha1.NodeCordonedByOperator
		}
	}
	_, actions := Decide(in)
	if len(actions) == 0 || actions[0].Kind != Finish || actions[0].Node != opNode {
		t.Errorf("actions = %+v, want cp-0 let go first", actions)
	}
}

func TestExternal_EveryNodeIs(t *testing.T) {
	status, actions := Decide(Input{Spec: target(patchHop), Nodes: []Node{externalNode("ext-0", "")}, Graph: graph(t), Now: now})
	expectActions(t, actions)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeFailed, "no node of the cluster was installed with k4all: nothing can bring it to "+patchHop)
}

func TestExternal_ItsDrainIsNotChecked(t *testing.T) {
	p := PlanReadiness(Input{Spec: target(patchHop), Nodes: append(threeNodes(firstHop), externalNode("ext-0", firstHop)), Graph: graph(t), Now: now})
	if !slices.Equal(p.Done, []string{"ext-0"}) {
		t.Errorf("not checked: %v, want ext-0 alone", p.Done)
	}
}
