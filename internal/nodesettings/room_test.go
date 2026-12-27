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
		"maxPods 20: node cp-0 has 36 pods, and kubelet stops those that do not fit: at least 46")
	expectUnfit(t, input(maxPodsSpec(45), nodes...), "at least 46")
	expectStarts(t, input(maxPodsSpec(46), nodes...), w0)
	expectUnfit(t, input(maxPodsSpec(20), nodes[0]), "node cp-0 has 36 pods")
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
	expectUnfit(t, in, "maxPods 110: node cp-0 has 105 pods, and kubelet stops those that do not fit: at least 115")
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
		"reservedSystemCPUs 0-1 leaves 6 CPUs to the pods of node cp-0, and they request 6.43: kubelet stops those that do not fit")
	expectStarts(t, input(reservedSpec("0"), full), "cp-0")
	expectStarts(t, input(reservedSpec("0-1"), full, loaded(w0, "worker", 10, 7000, 0)), w0)

	// The CPUs are reserved already: another setting takes nothing.
	full.Room.CPU = 6000
	expectStarts(t, input(reservedSpec("0-1"), full), "cp-0")
}

func TestDecide_HugepagesLeaveASingleNodesPodsTheirMemory(t *testing.T) {
	full := loaded("cp-0", "bootstrap", 36, 0, 25*gib) // of 32
	expectUnfit(t, input(hugepagesSpec(8), full),
		"the hugepages leave 24576Mi of memory to the pods of node cp-0, and they request 25600Mi: kubelet stops those that do not fit")
	expectStarts(t, input(hugepagesSpec(7), full), "cp-0")
	expectStarts(t, input(hugepagesSpec(8), full, loaded(w0, "worker", 10, 0, 30*gib)), w0)

	// 4 GiB are hugepages already, and a VM has them.
	full.Room.Memory, full.Room.Hugepages = 28*gib, map[string]int64{"1Gi": 4 * gib}
	full.Load.Hugepages = map[string]int64{"1Gi": 4 * gib}
	expectStarts(t, input(hugepagesSpec(7), full), "cp-0")
	expectUnfit(t, input(hugepagesSpec(8), full), "the hugepages leave 24576Mi")
	expectUnfit(t, input(hugepagesSpec(2), full),
		"hugepages 1Gi: 2: the pods of node cp-0 request 4, and kubelet stops those that do not fit")
}

// The pods change between two nodes: the rollout looks again before each.
func TestDecide_LooksAtThePodsAgainBeforeEachNode(t *testing.T) {
	spec := maxPodsSpec(50)
	done := loaded(w0, "worker", 20, 0, 0)
	done.Annotations[TargetAnnotation], done.Annotations[AppliedAnnotation] = FromSpec(spec).Hash(), FromSpec(spec).Hash()
	in := input(spec, done, loaded("cp-0", "bootstrap", 45, 0, 0))
	in.Record = rolled(spec)
	in.KubeletConfig, _, _, _ = MergeKubelet(kubeadmKubelet, FromSpec(spec).Kubelet, nil)
	expectUnfit(t, in, "node cp-0 has 45 pods")
}
