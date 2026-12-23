package controller

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/readiness"
)

// The operator runs pods of its own on the nodes: a drain that starts
// meanwhile must not take one for a pod of the admin that nothing recreates
// (k4all#99), in any of the checks: the operator's before a cordon, the
// readiness report, and k4all-upgrade's on the node, which asks for an
// ownerReference with controller: true, as kubectl drain does.
func TestRunnerPodDoesNotHoldADrain(t *testing.T) {
	node := labNode("node-1", false)
	node.UID = "uid-1"
	other := labNode("node-2", false)
	for _, n := range []*corev1.Node{node, other} {
		n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
		n.Status.Allocatable = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("4"),
			corev1.ResourceMemory: resource.MustParse("8Gi"), corev1.ResourcePods: resource.MustParse("110")}
	}
	r := &NodeRunner{Namespace: "k4all-operator-system"}
	pod := r.pod("k4all-firewall-node-1", node, "true", map[string]string{firewallLabel: firewallRead}, 60)
	pod.Status.Phase = corev1.PodRunning

	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.APIVersion != "v1" || owner.Kind != "Node" || owner.Name != "node-1" || owner.UID != "uid-1" {
		t.Errorf("the pod's controller: %+v, want its node", owner)
	}
	if !drainMoves(*pod, types.NamespacedName{}) || declaresNoController(*pod) {
		t.Error("the check before a cordon refuses the node for the operator's own pod")
	}

	rules, err := readiness.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	findings := func(pods ...corev1.Pod) map[string][]readiness.Finding {
		res := readiness.Evaluate(&readiness.Snapshot{Nodes: []corev1.Node{*node, *other}, Pods: pods}, rules,
			readiness.Options{Release: "v2.7.7", Now: time.Now()})
		out := map[string][]readiness.Finding{"": res.Cluster}
		for _, n := range res.Nodes {
			out[n.Name] = n.Findings
		}
		return out
	}
	without := findings()
	for _, phase := range []corev1.PodPhase{corev1.PodPending, corev1.PodRunning} {
		pod.Status.Phase = phase
		if got := findings(*pod); !equality.Semantic.DeepEqual(got, without) {
			t.Errorf("the readiness report with a %s pod: %+v, without it %+v", phase, got, without)
		}
	}
	bare := *pod.DeepCopy()
	bare.OwnerReferences = nil
	if got := findings(bare); equality.Semantic.DeepEqual(got, without) {
		t.Error("the readiness report does not see a pod without a controller: this test shows nothing")
	}
}

// pods are the firewall pods there are now, by node.
func (l *firewallLab) pods() map[string]*corev1.Pod {
	l.t.Helper()
	list := &corev1.PodList{}
	if err := l.c.List(context.Background(), list, client.InNamespace("default"), client.HasLabels{firewallLabel}); err != nil {
		l.t.Fatal(err)
	}
	out := map[string]*corev1.Pod{}
	for i := range list.Items {
		out[list.Items[i].Spec.NodeName] = &list.Items[i]
	}
	return out
}

func (l *firewallLab) reconcile() time.Duration {
	l.t.Helper()
	res, err := l.r.Reconcile(context.Background(), firewallRequest)
	if err != nil {
		l.t.Fatal(err)
	}
	return res.RequeueAfter
}

// updateNode changes a node of the lab.
func (l *firewallLab) updateNode(name string, change func(*corev1.Node)) {
	l.t.Helper()
	ctx := context.Background()
	node := &corev1.Node{}
	if err := l.c.Get(ctx, types.NamespacedName{Name: name}, node); err != nil {
		l.t.Fatal(err)
	}
	change(node)
	if err := l.c.Update(ctx, node); err != nil {
		l.t.Fatal(err)
	}
}

// A node that is cordoned, or in an upgrade hop, gets no firewall pod: its
// drain would meet the pod, and its reboot could end a change halfway. It is
// passed by, like one that is not ready: the nodes after it get theirs, and
// it gets its own once it is back.
func TestFirewall_ANodeCordonedOrInItsHopIsPassedBy(t *testing.T) {
	for name, hold := range map[string][2]func(*corev1.Node){
		"cordoned": {func(n *corev1.Node) { n.Spec.Unschedulable = true }, func(n *corev1.Node) { n.Spec.Unschedulable = false }},
		"in a hop of k4all-upgrade": {
			func(n *corev1.Node) { n.Annotations = map[string]string{UpgradeInProgressAnnotation: "v2.7.7"} },
			func(n *corev1.Node) { n.Annotations = nil }},
		"cordoned by the ClusterUpgrade": {
			func(n *corev1.Node) {
				n.Annotations = map[string]string{k4allv1alpha1.NodeUpgradeCordonedAnnotation: "v2.7.7"}
			},
			func(n *corev1.Node) { n.Annotations = nil }},
	} {
		t.Run(name, func(t *testing.T) {
			lab := newFirewallLab(t, []string{"fw-a", "fw-b"})
			lab.updateNode("fw-a", hold[0])
			if err := lab.c.Create(context.Background(), fwRule("web", []k4allv1alpha1.FirewallPort{fwPort(8080, 0, "TCP")})); err != nil {
				t.Fatal(err)
			}
			lab.settle()
			if lab.nodeFirewall("fw-a") != nil || len(lab.firewalls["fw-a"]) != 0 {
				t.Errorf("the held node was read or changed: %v", lab.firewalls["fw-a"])
			}
			if len(lab.firewalls["fw-b"]) != 1 {
				t.Errorf("the node after it: %v", lab.firewalls["fw-b"])
			}
			rule := lab.rule("web")
			if n := lab.onNode(rule, "fw-a"); n.Phase != k4allv1alpha1.FirewallPhasePending ||
				n.Reason != k4allv1alpha1.FirewallReasonNotReady || n.Message != firewallNodeHeld {
				t.Errorf("the rule on the held node: %+v", n)
			}
			if n := lab.onNode(rule, "fw-b"); n.Phase != k4allv1alpha1.FirewallPhaseReady {
				t.Errorf("the rule on the node after it: %+v", n)
			}
			if again := lab.reconcile(); again > nmstatePoll {
				t.Errorf("looked at again in %s", again)
			}

			lab.updateNode("fw-a", hold[1])
			lab.settle()
			if len(lab.firewalls["fw-a"]) != 1 || lab.rule("web").Status.Phase != k4allv1alpha1.FirewallPhaseReady {
				t.Errorf("the node back: %v, %+v", lab.firewalls["fw-a"], lab.rule("web").Status)
			}
		})
	}
}

// With no FirewallRule and nothing of k4all's left on the nodes, no pod runs
// on them every half hour: each is read once when the operator starts, and
// once more, by the change that closes its ports, after the last rule went.
func TestFirewall_NoRereadWithoutRules(t *testing.T) {
	ctx := context.Background()
	lab := newFirewallLab(t, []string{"fw-a", "fw-b"})
	reads := func() int {
		t.Helper()
		lab.now = lab.now.Add(firewallReread + time.Minute)
		before := map[string]time.Time{}
		for _, n := range []string{"fw-a", "fw-b"} {
			if fw := lab.nodeFirewall(n); fw != nil {
				before[n] = fw.ObservedAt.Time
			}
		}
		lab.settle()
		n := 0
		for _, name := range []string{"fw-a", "fw-b"} {
			if !lab.nodeFirewall(name).ObservedAt.Time.Equal(before[name]) {
				n++
			}
		}
		return n
	}
	if n := reads(); n != 2 {
		t.Fatalf("%d nodes read at the start, want 2", n)
	}
	for range 2 {
		if n := reads(); n != 0 {
			t.Fatalf("%d nodes read again without a rule", n)
		}
	}

	if err := lab.c.Create(ctx, fwRule("web", []k4allv1alpha1.FirewallPort{fwPort(8080, 0, "TCP")})); err != nil {
		t.Fatal(err)
	}
	lab.settle()
	if len(lab.firewalls["fw-a"]) != 1 {
		t.Fatalf("a rule after quiet hours: %v", lab.firewalls["fw-a"])
	}
	if n := reads(); n != 2 {
		t.Errorf("%d nodes read again with a rule, want 2", n)
	}

	// The last rule goes: its opening closes, the nodes are read once more,
	// and then they are left alone.
	if err := lab.c.Delete(ctx, lab.rule("web")); err != nil {
		t.Fatal(err)
	}
	lab.settle()
	if len(lab.firewalls["fw-a"]) != 0 {
		t.Fatalf("after the last rule: %v", lab.firewalls["fw-a"])
	}
	if n := reads(); n != 0 {
		t.Errorf("%d nodes read again after the last rule went", n)
	}

	// A rule deleted while the operator was away: its opening is found.
	lab.firewalls["fw-a"] = []firewallEntry{{ports: "9000", protocol: "tcp"}}
	lab.r = &FirewallReconciler{Client: lab.c, APIReader: lab.c, Now: lab.r.Now, Runner: lab.r.Runner}
	lab.settle()
	if len(lab.firewalls["fw-a"]) != 0 {
		t.Errorf("an opening no rule asks for, after a restart: %v", lab.firewalls["fw-a"])
	}
}

// A drain that ends the pod of a change takes its answer away: the node is
// read again at once, not at the next half-hour read, and the change is made
// if it was not.
func TestFirewall_AnInterruptedChangeIsLookedAtAgain(t *testing.T) {
	ctx := context.Background()
	lab := newFirewallLab(t, []string{"fw-a"})
	lab.settle()
	if err := lab.c.Create(ctx, fwRule("web", []k4allv1alpha1.FirewallPort{fwPort(8080, 0, "TCP")})); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	pod := lab.pods()["fw-a"]
	if pod == nil || pod.Labels[firewallLabel] != firewallWrite {
		t.Fatalf("no pod changes fw-a: %+v", pod)
	}
	if grace := *pod.Spec.TerminationGracePeriodSeconds; grace != firewallChangeGrace {
		t.Errorf("a change has %d s to end, want %d", grace, firewallChangeGrace)
	}
	if err := lab.c.Delete(ctx, pod, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	lab.settle()
	if len(lab.firewalls["fw-a"]) != 1 || lab.rule("web").Status.Phase != k4allv1alpha1.FirewallPhaseReady {
		t.Errorf("after the interrupted change: %v, %+v", lab.firewalls["fw-a"], lab.rule("web").Status)
	}
}

// The end of its pod does not stop a change halfway.
func TestFirewallScript_AChangeGoesOnAfterTERM(t *testing.T) {
	node := newFwNode(t)
	node.flag("term-on-add")
	report, _ := node.run(&firewallApply{wanted: []firewallEntry{{ports: "8080", protocol: "tcp"}, {ports: "8081", protocol: "tcp"}}})
	if report.Applied != firewallApplied || len(report.runtime()) != 2 || len(report.permanent()) != 2 {
		t.Errorf("a change whose pod was ended: %+v", report)
	}
}
