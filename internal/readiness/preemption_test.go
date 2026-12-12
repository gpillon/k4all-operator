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
	vm(s, "vm1", "w1", strategy("None"), notMigratable("HostDeviceNotLiveMigratable"))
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
	if f.Severity != k4allv1alpha1.FindingDisrupts || f.Object.Kind != kindVM || f.Object.Name != "vm1" {
		t.Errorf("finding %s/%s about %+v", f.Severity, f.Kind, f.Object)
	}
	for _, want := range []string{"may preempt VM apps/vm1 on w1", "pod apps/mgr-b has no other node"} {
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
	if len(got) != 1 || got[0].Object.Name != "vm1" || !strings.Contains(got[0].Message, "w1 has no room for it now") {
		t.Fatalf("preemptions %+v", got)
	}
}
