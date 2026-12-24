package readiness

import (
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The scheduler's preemption (#118): a pod the drain evicts, with a single
// node it can go to, preempts the lower-priority pods there when the pods
// that move with it fill that node first.

// The priorities of the tests: a critical pod's, an infrastructure pod's
// between it and the apps', and the apps' (0, no priority class).
const (
	critical int32 = 2000000000
	infra    int32 = 1000000
)

// vm1 is the VM on w1.
const vm1 = "vm1"

func withPriority(class string, value int32) podOpt {
	return func(p *corev1.Pod) {
		p.Spec.PriorityClassName = class
		p.Spec.Priority = ptr.To(value)
	}
}

// antiAffine gives the pod a required anti-affinity, per node, to the pods
// labelled app=app.
func antiAffine(app string) podOpt {
	return func(p *corev1.Pod) {
		p.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{TopologyKey: corev1.LabelHostname,
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": app}}}}}}
	}
}

// preemptionCluster is the case of #118: three nodes, boot (A), w1 (B) and
// w2 (C), drained. On w2 the standby of a pair of managers that keep to
// different nodes (the other one runs on boot), so w1 is its only node, and
// four infrastructure pods that fit on boot and on w1. On w1, with 4 GiB,
// the launcher of VM vm1 (priority 0) takes 3 GiB.
func preemptionCluster() *Snapshot {
	s := &Snapshot{Nodes: three()}
	s.Nodes[1].Status.Allocatable[corev1.ResourceMemory] = *resourceQ("4Gi")
	vm(s, vm1, "w1", strategy("None"), notMigratable("HostDeviceNotLiveMigratable"))
	requests(corev1.ResourceMemory, "3Gi")(&s.Pods[len(s.Pods)-1])
	for _, m := range []struct{ name, node string }{{"mgr-a", "boot"}, {"mgr-b", "w2"}} {
		s.Pods = append(s.Pods, pod(m.name, m.node, ownedBy("apps/v1", "ReplicaSet", m.name+"-6f7d8"), withLabels("app", "mgr"),
			antiAffine("mgr"), withPriority("system-cluster-critical", critical), requests(corev1.ResourceMemory, "512Mi")))
	}
	for i := range 4 {
		s.Pods = append(s.Pods, pod(fmt.Sprintf("infra-%d", i), "w2", ownedBy("apps/v1", "ReplicaSet", "infra-7c9b4"),
			withLabels("app", "infra"), withPriority("infra-critical", infra), requests(corev1.ResourceMemory, "256Mi")))
	}
	return s
}

// moves logs where the simulation sent each pod of node's drain.
func moves(t *testing.T, res *Result, node string) {
	t.Helper()
	for _, p := range res.st.pods {
		if p.home == node && p.moves() {
			t.Logf("%s (priority %d) -> %s", p.key, priority(p.pod), p.node)
		}
	}
}

// preemptions are the node's findings about a preemption: the Capacity
// findings about another object than the node.
func preemptions(n *NodeResult) []Finding {
	var out []Finding
	for _, f := range n.Findings {
		if f.Kind == KindCapacity && (f.Object.Kind != kindNode || f.Object.Name != n.Name) {
			out = append(out, f)
		}
	}
	return out
}

func TestDrainMayPreemptAVM(t *testing.T) {
	s := preemptionCluster()
	res := evaluate(t, s, Options{Order: []string{"w2"}})
	moves(t, res, "w2")
	w2 := res.Node("w2")
	for _, f := range w2.Findings {
		t.Logf("%s/%s %s: %s", f.Severity, f.Kind, refText(f.Object), f.Message)
	}
	got := preemptions(w2)
	if len(got) != 1 {
		t.Fatalf("%d preemption findings, want 1 that names the VM", len(got))
	}
	f := got[0]
	if f.Severity != k4allv1alpha1.FindingDisrupts || f.Object.Kind != kindVM || f.Object.Name != vm1 {
		t.Errorf("finding %s/%s about %+v", f.Severity, f.Kind, f.Object)
	}
	for _, want := range []string{"may preempt VM apps/vm1 on w1", "pod apps/mgr-b has no other node",
		// k4all#226: the VM is not back with the drained node.
		"the VM then stays down until room frees on w1, also after the drained node is back"} {
		if !strings.Contains(f.Message, want) {
			t.Errorf("message %q does not say %q", f.Message, want)
		}
	}
	if len(f.Pods) != 1 || f.Pods[0] != testNS+"/mgr-b" {
		t.Errorf("pods %v", f.Pods)
	}
}

// w1 has no room for the standby manager even before anything moves: it
// preempts at once.
func TestDrainMayPreemptAVMAtOnce(t *testing.T) {
	s := preemptionCluster()
	requests(corev1.ResourceMemory, "3840Mi")(&s.Pods[0])
	s.Pods = s.Pods[:3] // no infrastructure pods
	res := evaluate(t, s, Options{Order: []string{"w2"}})
	moves(t, res, "w2")
	got := preemptions(res.Node("w2"))
	if len(got) != 1 || got[0].Object.Name != vm1 || !strings.Contains(got[0].Message, "w1 has no room for it now") {
		t.Fatalf("preemptions %+v", got)
	}
}

// Pods that are not VMs are named together, on their node.
func TestDrainMayPreemptPods(t *testing.T) {
	s := preemptionCluster()
	s.Pods[0].Spec.NodeName = "boot" // the VM runs elsewhere
	s.VMIs[0].Object["status"].(map[string]any)["nodeName"] = "boot"
	deployment(s, "batch", "w1")
	requests(corev1.ResourceMemory, "3Gi")(&s.Pods[len(s.Pods)-1])
	res := evaluate(t, s, Options{Order: []string{"w2"}})
	got := preemptions(res.Node("w2"))
	if len(got) != 1 || got[0].Object.Kind != kindNode || got[0].Object.Name != "w1" ||
		!strings.Contains(got[0].Message, "may preempt pod apps/batch-5d9c8-0 on w1") {
		t.Fatalf("preemptions %+v", got)
	}
}

// When the critical pods that move with it come first, preempting the VM
// would not make the room it needs; when they come after it, it does.
func TestDrainMayPreemptBeforeOthersLand(t *testing.T) {
	s := preemptionCluster()
	s.Pods = s.Pods[:3] // no infrastructure pods
	requests(corev1.ResourceMemory, "256Mi")(&s.Pods[0])
	s.Pods = append(s.Pods,
		pod("db", "w1", ownedBy("apps/v1", "ReplicaSet", "db-5f6c7"), withPriority("system-cluster-critical", critical),
			requests(corev1.ResourceMemory, "3584Mi")),
		pod("agent", "w2", ownedBy("apps/v1", "ReplicaSet", "agent-8d9e0"), withPriority("system-cluster-critical", critical),
			requests(corev1.ResourceMemory, "256Mi")))
	res := evaluate(t, s, Options{Order: []string{"w2"}})
	got := preemptions(res.Node("w2"))
	if len(got) != 1 || got[0].Object.Name != vm1 || !strings.Contains(got[0].Message, "w1 has no room for it now") {
		t.Fatalf("preemptions %+v", got)
	}
}

// Of the VM's priority but newer, the pods that fill w1 go first, unless a
// budget covers them: while their drain goes on, it allows no disruption,
// and the scheduler spares them before the VM.
func TestDrainMayPreemptAVMBeforeBudgetedPods(t *testing.T) {
	s := preemptionCluster()
	for i := range s.Pods {
		if strings.HasPrefix(s.Pods[i].Name, "infra-") {
			withPriority("", 0)(&s.Pods[i])
		}
	}
	s.PDBs = append(s.PDBs, pdb("infra", "infra", 2, 4, 4, 2))
	res := evaluate(t, s, Options{Order: []string{"w2"}})
	got := preemptions(res.Node("w2"))
	if len(got) != 1 || got[0].Object.Name != vm1 {
		t.Fatalf("preemptions %+v", got)
	}
}

// The worst case is no case for a finding when nothing is lost in it.
func TestDrainPreemptsNothing(t *testing.T) {
	for name, mod := range map[string]func(*Snapshot){
		"it fits even when the others fill its node first": func(s *Snapshot) {
			s.Nodes[1].Status.Allocatable[corev1.ResourceMemory] = *resourceQ("6Gi")
		},
		"no pod of lower priority on its node": func(s *Snapshot) {
			withPriority("system-cluster-critical", critical)(&s.Pods[0])
		},
		"two nodes it can go to": func(s *Snapshot) {
			s.Pods = append(s.Pods[:1], s.Pods[2:]...) // no mgr-a on boot
		},
		"the others have the VM's priority: newer, they go first": func(s *Snapshot) {
			for i := range s.Pods {
				if strings.HasPrefix(s.Pods[i].Name, "infra-") {
					withPriority("", 0)(&s.Pods[i])
				}
			}
		},
		"a budget protects the VM: it is reprieved first": func(s *Snapshot) {
			b := pdb("kubevirt-disruption-budget-vm1", "", 0, 1, 1, 1)
			b.Spec.Selector.MatchLabels = map[string]string{"vm.kubevirt.io/name": vm1}
			s.PDBs = append(s.PDBs, b)
		},
		"it never preempts": func(s *Snapshot) {
			s.Pods[2].Spec.PreemptionPolicy = ptr.To(corev1.PreemptNever)
		},
		"preempting cannot make the room": func(s *Snapshot) {
			requests(corev1.ResourceMemory, "5Gi")(&s.Pods[2])
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := preemptionCluster()
			mod(s)
			res := evaluate(t, s, Options{Order: []string{"w2"}})
			if got := preemptions(res.Node("w2")); len(got) > 0 {
				moves(t, res, "w2")
				t.Errorf("preemptions %+v", got)
			}
		})
	}
}
