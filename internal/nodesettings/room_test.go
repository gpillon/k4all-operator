package nodesettings

import (
	"strings"
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// loaded is a node with room for 250 pods that runs pods of them, which
// request cpu millicores and memory bytes.
func loaded(name, role string, pods, cpu, memory int64) Node {
	n := node(name, role)
	n.Room = Room{Pods: 250, CPU: n.CPUs * 1000, Memory: n.Memory}
	n.Load = Load{Pods: pods, CPU: cpu, Memory: memory}
	return n
}

func expectUnfit(t *testing.T, in Input, want string) {
	t.Helper()
	r := Decide(in)
	expectKinds(t, r.Actions)
	expectRollout(t, r, k4allv1alpha1.NodeRolloutBlocked, "Invalid")
	if !strings.Contains(r.Condition.Message, want) {
		t.Errorf("message = %q\nwant %q", r.Condition.Message, want)
	}
}

func expectStarts(t *testing.T, in Input, node string) {
	t.Helper()
	r := Decide(in)
	if len(r.Actions) == 0 || r.Actions[len(r.Actions)-1].Node != node {
		t.Errorf("actions = %v (%s), want a step of %s", kinds(r.Actions), r.Condition.Message, node)
	}
}

// k4all-operator#245: 36 pods, maxPods 20. kubelet stopped 16 of them, the
// operator too, so nothing could set maxPods back.
func TestDecide_MaxPodsStaysAboveThePodsOfTheFullestNode(t *testing.T) {
	nodes := []Node{loaded("cp-0", "bootstrap", 36, 0, 0), loaded("w-1", "worker", 12, 0, 0), loaded(w0, "worker", 9, 0, 0)}
	expectUnfit(t, input(maxPodsSpec(20), nodes...),
		"maxPods 20: the pods of node cp-0 are 36. kubelet stops those above the limit, and an update starts new pods beside the old ones: "+
			"set at least 46, or run fewer pods there")
	expectUnfit(t, input(maxPodsSpec(45), nodes...), "set at least 46")
	expectStarts(t, input(maxPodsSpec(46), nodes...), w0)
	expectUnfit(t, input(maxPodsSpec(20), nodes[0]), "the pods of node cp-0 are 36")
}

// A maxPods that takes nothing from a full node is not refused, and neither
// is a node that has the settings: its pods may fill it.
func TestDecide_MaxPodsIsCheckedOnlyWhereItGoesDown(t *testing.T) {
	full := loaded("cp-0", "bootstrap", 109, 0, 0)
	full.Room.Pods = 110
	expectStarts(t, input(maxPodsSpec(110), full), "cp-0")
	expectStarts(t, input(maxPodsSpec(250), full), "cp-0")

	spec := maxPodsSpec(50)
	done := loaded(w0, "worker", 50, 0, 0)
	done.Room.Pods = 50
	done.Annotations[TargetAnnotation], done.Annotations[AppliedAnnotation] = FromSpec(spec).Hash(), FromSpec(spec).Hash()
	in := input(spec, done, loaded("cp-0", "bootstrap", 30, 0, 0))
	in.Record = rolled(spec)
	in.KubeletConfig, _, _, _ = MergeKubelet(kubeadmKubelet, FromSpec(spec).Kubelet, nil)
	expectStarts(t, in, "cp-0")
}

// A cleared maxPods gives back the value from before, or kubelet's 110.
func TestDecide_AClearedMaxPodsIsCheckedToo(t *testing.T) {
	spec := maxPodsSpec(250)
	n := loaded("cp-0", "bootstrap", 105, 0, 0)
	n.Annotations[TargetAnnotation], n.Annotations[AppliedAnnotation] = FromSpec(spec).Hash(), FromSpec(spec).Hash()
	kubeadm := strings.Replace(kubeadmKubelet, "maxPods: 250\n", "", 1)
	if kubeadm == kubeadmKubelet {
		t.Fatal("the test's KubeletConfiguration has no maxPods: 250")
	}
	in := input(nil, n)
	s := FromSpec(spec)
	doc, prior, _, err := MergeKubelet(kubeadm, s.Kubelet, nil)
	if err != nil {
		t.Fatal(err)
	}
	in.KubeletConfig, in.Record = doc, &Record{Hash: s.Hash(), Settings: s, Prior: prior}
	expectUnfit(t, in, "maxPods 110 (the value without spec.nodes.kubelet.maxPods): the pods of node cp-0 are 105.")
	in.Nodes[0].Load.Pods = 100
	expectStarts(t, in, "cp-0")
}

func reservedSpec(cpus string) *k4allv1alpha1.NodesConfig {
	return &k4allv1alpha1.NodesConfig{Kubelet: &k4allv1alpha1.KubeletSettings{CPUManagerPolicy: "static", ReservedSystemCPUs: cpus}}
}

// A single node is not drained, so what its pods request must fit the CPUs
// that are left. With more nodes the pods leave first.
func TestDecide_ReservedCPUsLeaveASingleNodesPodsTheirRequests(t *testing.T) {
	full := loaded("cp-0", "bootstrap", 36, 6430, 0) // of 8000
	expectUnfit(t, input(reservedSpec("0-1"), full),
		"reservedSystemCPUs 0-1 leaves 6 CPUs to the pods of node cp-0, and they request 6430m. "+
			"kubelet stops those that do not fit: reserve at most 1, or run fewer pods there")
	expectStarts(t, input(reservedSpec("0"), full), "cp-0")
	full.Load.CPU = 6000 // they just fit
	expectStarts(t, input(reservedSpec("0-1"), full), "cp-0")
	full.Load.CPU = 6430
	expectStarts(t, input(reservedSpec("0-1"), full, loaded(w0, "worker", 10, 7000, 0)), w0)

	// The CPUs are reserved already: another setting takes nothing.
	full.Room.CPU = 6000
	expectStarts(t, input(reservedSpec("0-1"), full), "cp-0")
}

func TestDecide_HugepagesLeaveASingleNodesPodsTheirMemory(t *testing.T) {
	full := loaded("cp-0", "bootstrap", 36, 0, 25*gib) // of 32
	expectUnfit(t, input(hugepagesSpec(8), full),
		"the hugepages leave 24576Mi of memory to the pods of node cp-0, and they request 25600Mi. "+
			"kubelet stops those that do not fit: set at most 7168Mi of hugepages, or run fewer pods there")
	expectStarts(t, input(hugepagesSpec(7), full), "cp-0")
	expectStarts(t, input(hugepagesSpec(8), full, loaded(w0, "worker", 10, 0, 30*gib)), w0)

	// 4 GiB are k4all's hugepages already, and a VM has them.
	had := hugepagesSpec(4)
	full.Annotations[TargetAnnotation], full.Annotations[AppliedAnnotation] = FromSpec(had).Hash(), FromSpec(had).Hash()
	full.Room.Memory, full.Room.Hugepages = 28*gib, map[string]int64{"1Gi": 4 * gib}
	full.Load.Hugepages = map[string]int64{"1Gi": 4 * gib}
	then := func(spec *k4allv1alpha1.NodesConfig) Input {
		in := input(spec, full)
		in.Record = rolled(had)
		return in
	}
	expectStarts(t, then(hugepagesSpec(7)), "cp-0")
	expectUnfit(t, then(hugepagesSpec(8)), "the hugepages leave 24576Mi")
	expectUnfit(t, then(hugepagesSpec(2)), "hugepages 1Gi: the pods of node cp-0 request 4, more than 2. "+
		"kubelet stops those that do not fit: set at least 4, or run fewer pods there")
	expectUnfit(t, then(nil), "hugepages 1Gi: the pods of node cp-0 request 4, more than 0.")
}

// The pods change between two nodes: the rollout looks again before each.
func TestDecide_LooksAtThePodsAgainBeforeEachNode(t *testing.T) {
	spec := maxPodsSpec(50)
	done := loaded(w0, "worker", 20, 0, 0)
	done.Annotations[TargetAnnotation], done.Annotations[AppliedAnnotation] = FromSpec(spec).Hash(), FromSpec(spec).Hash()
	in := input(spec, done, loaded("cp-0", "bootstrap", 45, 0, 0))
	in.Record = rolled(spec)
	in.KubeletConfig, _, _, _ = MergeKubelet(kubeadmKubelet, FromSpec(spec).Kubelet, nil)
	expectUnfit(t, in, "the pods of node cp-0 are 45")
}

// The pods of a node that is drained go to the next ones. They leave there
// too before the kubelet of that node starts, so the rollout goes on.
func TestDecide_PodsThatADrainMovesDoNotStopTheRolloutHalfway(t *testing.T) {
	spec := reservedSpec("0")
	spec.Kubelet.MaxPods = ptr(int32(60))
	done := loaded(w0, "worker", 5, 0, 0)
	done.Annotations[TargetAnnotation], done.Annotations[AppliedAnnotation] = FromSpec(spec).Hash(), FromSpec(spec).Hash()
	crowded := loaded("w-1", "worker", 75, 0, 0)
	crowded.Stays = Load{Pods: 5, CPU: 500}
	in := input(spec, loaded("cp-0", "bootstrap", 20, 0, 0), done, crowded)
	in.Record = rolled(spec)
	in.KubeletConfig, _, _, _ = MergeKubelet(kubeadmKubelet, FromSpec(spec).Kubelet, nil)
	expectStarts(t, in, "w-1")
}

// Static and DaemonSet pods stay through a drain, so they must fit.
func TestDecide_PodsThatADrainLeavesMustFit(t *testing.T) {
	cp := loaded("cp-0", "bootstrap", 30, 3000, 0)
	cp.CPUs, cp.Room.CPU = 4, 4000
	cp.Stays = Load{Pods: 12, CPU: 1200}
	expectUnfit(t, input(reservedSpec("0-2"), cp, loaded(w0, "worker", 10, 0, 0)),
		"reservedSystemCPUs 0-2 leaves 1 CPUs to the static and DaemonSet pods of node cp-0, and they request 1200m. "+
			"kubelet stops those that do not fit: reserve at most 2, or run fewer pods there")
	expectStarts(t, input(reservedSpec("0-1"), cp, loaded(w0, "worker", 10, 0, 0)), w0)
}

// Hugepages set by hand are not k4all's: they stay, whatever it sets.
func TestDecide_HugepagesSetByHandAreLeftOutOfTheCheck(t *testing.T) {
	n := loaded("cp-0", "bootstrap", 36, 0, 27*gib)
	n.Room.Memory, n.Room.Hugepages = 28*gib, map[string]int64{"2Mi": 4 * gib}
	n.Load.Hugepages = map[string]int64{"2Mi": 2 * gib}
	expectStarts(t, input(maxPodsSpec(240), n), "cp-0")
	expectUnfit(t, input(hugepagesSpec(4), n), "the hugepages leave 24576Mi of memory to the pods of node cp-0")
	expectStarts(t, input(hugepagesSpec(1), n), "cp-0")
}

// The kernel reserved 6 of the 8 hugepages asked for. A rollout that leaves
// them alone does not count the 2 that are missing.
func TestDecide_HugepagesThatDoNotChangeAreLeftOutOfTheCheck(t *testing.T) {
	had := hugepagesSpec(8)
	n := loaded("cp-0", "bootstrap", 36, 0, 25*gib)
	n.Annotations[TargetAnnotation], n.Annotations[AppliedAnnotation] = FromSpec(had).Hash(), FromSpec(had).Hash()
	n.Room.Memory, n.Room.Hugepages = 26*gib, map[string]int64{"1Gi": 6 * gib}
	spec := hugepagesSpec(8)
	spec.Kubelet = maxPodsSpec(240).Kubelet
	in := input(spec, n)
	in.Record = rolled(had)
	expectStarts(t, in, "cp-0")
}

// A pause and an upgrade say so before the pods, which come and go.
func TestDecide_APauseIsNamedBeforeTheRoom(t *testing.T) {
	in := input(maxPodsSpec(20), loaded("cp-0", "bootstrap", 36, 0, 0))
	in.UpgradeBusy = "node cp-0 is in its upgrade hop"
	expectRollout(t, Decide(in), k4allv1alpha1.NodeRolloutBlocked, ReasonUpgradeInProgress)
	in.UpgradeBusy = ""
	in.Spec.Rollout = &k4allv1alpha1.NodeRollout{Paused: true}
	expectRollout(t, Decide(in), k4allv1alpha1.NodeRolloutPaused, "Paused")
}

// The settings change while a node drains, to some that its pods do not
// fit: the node goes on with the old ones.
func TestDecide_SettingsWithoutRoomDoNotReplaceTheOnesOfAStep(t *testing.T) {
	was := reservedSpec("0")
	n := inStep(loaded("cp-0", "bootstrap", 36, 6430, 0), was, CordonByK4all, now)
	in := input(reservedSpec("0-1"), n)
	in.Record = rolled(was)
	in.KubeletConfig, _, _, _ = MergeKubelet(kubeadmKubelet, FromSpec(was).Kubelet, nil)
	for _, a := range Decide(in).Actions {
		if a.Kind == UpdateStep || a.Kind == WriteConfig || a.Kind == SetTarget && a.Hash != FromSpec(was).Hash() {
			t.Errorf("action %s %s, want the step to keep its settings", a.Kind, a.Hash)
		}
	}
	in.Nodes[0].Load.CPU = 5000
	if got := kinds(Decide(in).Actions); len(got) < 2 || got[0] != "WriteConfig " || got[1] != "UpdateStep cp-0" {
		t.Errorf("actions = %v, want the new settings once the pods fit", got)
	}
}
