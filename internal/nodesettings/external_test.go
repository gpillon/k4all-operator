package nodesettings

import (
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/external"
)

// An external node that carries the release of the others, as the operator
// marks it: no settings go there, and the rollout ends without it.
func TestExternal_GetsNoSettings(t *testing.T) {
	ext := node("ext-0", k4allv1alpha1.NodeTypeExternal)
	ext.External, ext.CPUs = true, 1
	spec := maxPodsSpec(200)
	cp := node("cp-0", "bootstrap")
	cp.Annotations[AppliedAnnotation] = FromSpec(spec).Hash()
	in := input(spec, cp, ext)
	in.Record = rolled(spec)
	r := Decide(in)
	expectRollout(t, r, k4allv1alpha1.NodeRolloutIdle, "RolledOut")
	for _, n := range r.Status.PerNode {
		if n.Name == "ext-0" && (n.Phase != PhaseSkipped || n.Message != external.LeftAlone) {
			t.Errorf("ext-0 = %+v, want Skipped with the reason", n)
		}
	}
	if msg := Validate(FromSpec(&k4allv1alpha1.NodesConfig{Kubelet: &k4allv1alpha1.KubeletSettings{ReservedSystemCPUs: "0-1"}}),
		in.Nodes, PodNetwork{}); msg != "" {
		t.Errorf("the CPUs of an external node count: %s", msg)
	}
}

// One that was rolled back before it was made external holds nobody.
func TestExternal_ARolledBackOneHoldsNobody(t *testing.T) {
	spec := hugepagesSpec(4)
	ext := rolledBackNode(node("ext-0", "worker"), spec)
	ext.External = true
	in := input(spec, node("cp-0", "bootstrap"), ext)
	in.Record = rolled(spec)
	r := Decide(in)
	if perNode(r)["ext-0"] != PhaseSkipped {
		t.Errorf("ext-0 is %s, want Skipped", perNode(r)["ext-0"])
	}
	if r.Condition.Reason == ReasonNodeRolledBack || len(r.Actions) == 0 {
		t.Errorf("cp-0 does not get its settings: %s: %s", r.Condition.Reason, r.Condition.Message)
	}
	in.Retry = true
	for _, a := range Decide(in).Actions {
		if a.Node == "ext-0" {
			t.Errorf("a retry asks %s of ext-0", a.Kind)
		}
	}
}

// A step that started there before the node was known as external ends.
func TestExternal_AStepThereIsLetGo(t *testing.T) {
	spec := maxPodsSpec(200)
	ext := inStep(node("ext-0", "worker"), spec, CordonByK4all, now)
	ext.External = true
	r := Decide(input(spec, node("cp-0", "bootstrap"), ext))
	expectKinds(t, r.Actions, "LetGo ext-0")
	if perNode(r)["ext-0"] != PhaseSkipped {
		t.Errorf("ext-0 is %s, want Skipped", perNode(r)["ext-0"])
	}
}

// It is another node for a drain: the only k4all node is drained before its
// settings, and has to have room for what stays there, not for all its pods.
func TestExternal_IsTheOtherNodeOfADrain(t *testing.T) {
	ext := node("ext-0", k4allv1alpha1.NodeTypeExternal)
	ext.External = true
	cp := loaded("cp-0", "bootstrap", 30, 3000, 0)
	cp.CPUs, cp.Room.CPU = 4, 4000
	cp.Stays, cp.Keeps = Load{Pods: 12, CPU: 1200}, true
	expectUnfit(t, input(reservedSpec("0-2"), cp, ext),
		"reservedSystemCPUs 0-2 leaves 1 CPUs to the pods that a drain leaves on node cp-0, and they request 1200m.")
	r := Decide(input(reservedSpec("0-1"), cp, ext))
	if perNode(r)["cp-0"] != PhaseDraining {
		t.Errorf("cp-0 is %s, want it drained: %s", perNode(r)["cp-0"], r.Condition.Message)
	}
}
