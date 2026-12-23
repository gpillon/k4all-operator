package controller

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// testLab is a cluster for the NetworkTests: the envtest API server, where
// no kubelet runs the pods; the test plays them, through the logs the
// reconciler reads.
type testLab struct {
	t    *testing.T
	c    client.Client
	r    *NetworkTestReconciler
	now  time.Time
	logs map[string]string // by node
}

func newTestLab(t *testing.T, nodes ...string) *testLab {
	t.Helper()
	lab := &testLab{t: t, c: envtestClient(t), now: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC), logs: map[string]string{}}
	ctx := context.Background()
	lab.r = &NetworkTestReconciler{Client: lab.c, APIReader: lab.c, Now: func() time.Time { return lab.now },
		Runner: &NodeRunner{Client: lab.c, Namespace: "default", Logs: func(ctx context.Context, namespace, name string) (string, error) {
			pod := &corev1.Pod{}
			if err := lab.c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, pod); err != nil {
				return "", err
			}
			return lab.logs[pod.Spec.NodeName], nil
		}}}
	made := make([]client.Object, 0, len(nodes))
	for _, name := range nodes {
		node := labNode(name, false)
		if err := lab.c.Create(ctx, node); err != nil {
			t.Fatal(err)
		}
		made = append(made, node)
	}
	t.Cleanup(func() {
		tests := &k4allv1alpha1.NetworkTestList{}
		_ = lab.c.List(ctx, tests)
		for i := range tests.Items {
			_ = lab.c.Delete(ctx, &tests.Items[i])
		}
		_ = lab.c.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace("default"), client.HasLabels{networkTestLabel},
			client.GracePeriodSeconds(0))
		for _, obj := range made {
			_ = lab.c.Delete(ctx, obj)
		}
	})
	return lab
}

func (l *testLab) reconcile(name string) ctrl.Result {
	l.t.Helper()
	res, err := l.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: name}})
	if err != nil {
		l.t.Fatalf("Reconcile %s: %v", name, err)
	}
	return res
}

func (l *testLab) get(name string) *k4allv1alpha1.NetworkTest {
	l.t.Helper()
	test := &k4allv1alpha1.NetworkTest{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: name}, test); err != nil {
		l.t.Fatalf("NetworkTest %s: %v", name, err)
	}
	return test
}

func (l *testLab) pods(name string) []corev1.Pod {
	l.t.Helper()
	pods := &corev1.PodList{}
	if err := l.c.List(context.Background(), pods, client.InNamespace("default"), client.MatchingLabels{networkTestLabel: shortName(name)}); err != nil {
		l.t.Fatal(err)
	}
	var live []corev1.Pod
	for _, p := range pods.Items {
		if p.DeletionTimestamp.IsZero() {
			live = append(live, p)
		}
	}
	return live
}

// runs plays the kubelet: a test's pods are running.
func (l *testLab) runs(name string) {
	l.t.Helper()
	for _, pod := range l.pods(name) {
		pod.Status.Phase = corev1.PodRunning
		if err := l.c.Status().Update(context.Background(), &pod); err != nil {
			l.t.Fatal(err)
		}
	}
}

func bridgeProbe(name string, targets ...string) *k4allv1alpha1.NetworkTest {
	vlan := int32(7)
	return &k4allv1alpha1.NetworkTest{ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: k4allv1alpha1.NetworkTestSpec{Probe: &k4allv1alpha1.NetworkTestProbe{Bridge: "brlab", VLAN: &vlan}, Targets: targets}}
}

// A test from its creation to its result: a privileged pod per node on
// the host's network, the results from the pods' logs into the status, a
// summary in words, and the pods deleted.
func TestNetworkTest_RunsAndReports(t *testing.T) {
	lab := newTestLab(t, "nt-a", "nt-b")
	ctx := context.Background()
	if err := lab.c.Create(ctx, bridgeProbe("probe7", "192.168.7.1")); err != nil {
		t.Fatal(err)
	}
	if res := lab.reconcile("probe7"); res.RequeueAfter == 0 {
		t.Error("a running test is not looked at again")
	}
	test := lab.get("probe7")
	if test.Status.Phase != k4allv1alpha1.NetworkTestRunning || len(test.Status.Nodes) < 2 || test.Status.StartTime == nil {
		t.Fatalf("status after the start: %+v", test.Status)
	}
	checkTestPod(t, lab.pods("probe7"))

	// One node has reported: the test waits for the other.
	lab.runs("probe7")
	report := func(node, peer string, targetOK bool) string {
		return fmt.Sprintf(`+ noise`+"\n"+runnerResultMarker+`{"node":"%s","interface":"k4t1","address":"169.254.77.1/24","error":"","results":[`+
			`{"to":"%s","kind":"node","address":"169.254.77.2","reachable":true,"loss":0,"rtt":"0.4","mac":"52:54:00:00:00:02","macs":1,"mtu":""},`+
			`{"to":"192.168.7.1","kind":"target","address":"192.168.7.1","reachable":%v,"loss":100,"rtt":"","mac":"","macs":0,"mtu":""}]}`+"\n",
			node, peer, targetOK)
	}
	lab.logs["nt-a"] = report("nt-a", "nt-b", false)
	lab.reconcile("probe7")
	if got := lab.get("probe7"); got.Status.Phase != k4allv1alpha1.NetworkTestRunning {
		t.Fatalf("ended before every node reported: %+v", got.Status)
	}
	lab.logs["nt-b"] = report("nt-b", "nt-a", false)
	// Nodes other tests left in the API server take part and never report.
	for _, n := range lab.get("probe7").Status.Nodes {
		if n.Name != labNodeA && n.Name != "nt-b" {
			lab.logs[n.Name] = runnerResultMarker + fmt.Sprintf(`{"node":"%s","error":"the node has no OVS bridge brlab","results":[]}`, n.Name)
		}
	}
	lab.reconcile("probe7")
	checkProbe7Result(t, lab)
}

// checkTestPod checks the pod of a test on the node nt-a: what the runner
// gives every pod, and the test's script.
func checkTestPod(t *testing.T, pods []corev1.Pod) {
	t.Helper()
	if len(pods) < 2 {
		t.Fatalf("%d pods", len(pods))
	}
	var pod corev1.Pod
	for _, p := range pods {
		if p.Spec.NodeName == labNodeA {
			pod = p
		}
	}
	c := pod.Spec.Containers[0]
	if !pod.Spec.HostNetwork || !pod.Spec.HostPID || c.SecurityContext.Privileged == nil || !*c.SecurityContext.Privileged ||
		pod.Spec.RestartPolicy != corev1.RestartPolicyNever || pod.Spec.Tolerations[0].Operator != corev1.TolerationOpExists ||
		c.Image != DefaultNodeRunnerImage || !strings.Contains(c.Command[2], "nsenter -t 1 -m -u -n -i") ||
		!strings.Contains(c.Env[0].Value, "BRIDGE='brlab'") || len(pod.OwnerReferences) != 1 {
		t.Errorf("the test pod: %+v", pod.Spec)
	}
	// It goes with its test, and does not hold a drain (k4all#99).
	if owner := metav1.GetControllerOf(&pod); owner == nil || owner.Kind != "NetworkTest" || declaresNoController(pod) {
		t.Errorf("the test pod's owners: %+v", pod.OwnerReferences)
	}
}

// checkProbe7Result checks the test probe7 once every node reported: the
// target did not answer.
func checkProbe7Result(t *testing.T, lab *testLab) {
	t.Helper()
	test := lab.get("probe7")
	if test.Status.Phase != k4allv1alpha1.NetworkTestFailed || test.Status.CompletionTime == nil ||
		!strings.Contains(test.Status.Message, "nodes reach each other on VLAN 7 of the bridge brlab") ||
		!strings.Contains(test.Status.Message, "192.168.7.1 does not answer") {
		t.Errorf("the result: %s %q", test.Status.Phase, test.Status.Message)
	}
	if len(test.Status.Results) != 4 || test.Status.Results[0].From != labNodeA || test.Status.Results[0].RTT != "0.4 ms" {
		t.Errorf("results = %+v", test.Status.Results)
	}
	if left := lab.pods("probe7"); len(left) != 0 {
		t.Errorf("%d pods stay after the test", len(left))
	}
}

// One test runs at a time; a test whose pods never answer ends with what
// it knows; a test that cannot run says why; old tests are deleted.
func TestNetworkTest_QueueTimeoutAndPrune(t *testing.T) {
	lab := newTestLab(t, "nt-a", "nt-b")
	ctx := context.Background()
	for _, name := range []string{"first", "second"} {
		if err := lab.c.Create(ctx, bridgeProbe(name)); err != nil {
			t.Fatal(err)
		}
	}
	lab.reconcile("first")
	lab.reconcile("second")
	if got := lab.get("second"); got.Status.Phase != k4allv1alpha1.NetworkTestPending || !strings.Contains(got.Status.Message, "waits for the test first") {
		t.Errorf("a second test: %+v", got.Status)
	}
	if len(lab.pods("second")) != 0 {
		t.Error("a second test started next to the first")
	}

	// The first one's pods never start: past its time, it ends.
	lab.now = lab.now.Add(networkTestTimeout + time.Second)
	lab.reconcile("first")
	first := lab.get("first")
	if first.Status.Phase != k4allv1alpha1.NetworkTestError || !strings.Contains(first.Status.Message, "the pod has not started") {
		t.Errorf("a test whose pods never ran: %s %q", first.Status.Phase, first.Status.Message)
	}
	lab.reconcile("second")
	if got := lab.get("second"); got.Status.Phase != k4allv1alpha1.NetworkTestRunning {
		t.Errorf("the second test after the first: %+v", got.Status)
	}

	// A test of a network that does not exist.
	missing := &k4allv1alpha1.NetworkTest{ObjectMeta: metav1.ObjectMeta{Name: "missing"}, Spec: k4allv1alpha1.NetworkTestSpec{Network: "nope"}}
	if err := lab.c.Create(ctx, missing); err != nil {
		t.Fatal(err)
	}
	// It waits for the second, which is then ended.
	second := lab.get("second")
	second.Status.Phase = k4allv1alpha1.NetworkTestSucceeded
	if err := lab.c.Status().Update(ctx, second); err != nil {
		t.Fatal(err)
	}
	lab.reconcile("second")
	lab.reconcile("missing")
	if got := lab.get("missing"); got.Status.Phase != k4allv1alpha1.NetworkTestError || got.Status.Message != "the network nope does not exist" {
		t.Errorf("a test of an unknown network: %+v", got.Status)
	}

	// Old tests go: the last ones stay.
	for i := 0; i < networkTestsKept+2; i++ {
		old := bridgeProbe(fmt.Sprintf("old-%02d", i))
		if err := lab.c.Create(ctx, old); err != nil {
			t.Fatal(err)
		}
		done := metav1.NewTime(lab.now.Add(-time.Duration(i+1) * time.Hour))
		old.Status = k4allv1alpha1.NetworkTestStatus{Phase: k4allv1alpha1.NetworkTestSucceeded, CompletionTime: &done}
		if err := lab.c.Status().Update(ctx, old); err != nil {
			t.Fatal(err)
		}
	}
	lab.reconcile("missing")
	all := &k4allv1alpha1.NetworkTestList{}
	if err := lab.c.List(ctx, all); err != nil {
		t.Fatal(err)
	}
	if len(all.Items) != networkTestsKept {
		t.Errorf("%d tests kept, want %d", len(all.Items), networkTestsKept)
	}
	if err := lab.c.Get(ctx, types.NamespacedName{Name: fmt.Sprintf("old-%02d", networkTestsKept+1)}, &k4allv1alpha1.NetworkTest{}); !apierrors.IsNotFound(err) {
		t.Errorf("the oldest test stays: %v", err)
	}
}

// A node name and a test name longer than a label value (63 characters)
// still make a test: the labels hold them shortened, the node comes from
// the pod's nodeName.
func TestNetworkTest_LongNames(t *testing.T) {
	node := "nt-" + strings.Repeat("long", 15) + ".k4all-lab.example.internal"
	name := "probe-" + strings.Repeat("long", 16) + ".of.the.lab"
	lab := newTestLab(t)
	// Its hostname label, a label value, cannot hold such a name: the node
	// has none (a hostname override).
	long := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node}}
	if err := lab.c.Create(context.Background(), long); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lab.c.Delete(context.Background(), long) })
	test := bridgeProbe(name, "192.168.7.1")
	test.Spec.Nodes = []string{node}
	if err := lab.c.Create(context.Background(), test); err != nil {
		t.Fatal(err)
	}
	lab.reconcile(name)
	pods := lab.pods(name)
	if len(pods) != 1 {
		t.Fatalf("%d pods: %+v", len(pods), lab.get(name).Status)
	}
	for key, value := range pods[0].Labels {
		if len(value) > 63 {
			t.Errorf("label %s=%s is longer than 63", key, value)
		}
	}
	lab.runs(name)
	lab.logs[node] = runnerResultMarker + fmt.Sprintf(`{"node":"%s","interface":"k4t1","address":"169.254.77.1/24","error":"","results":[`+
		`{"to":"192.168.7.1","kind":"target","address":"192.168.7.1","reachable":true,"loss":0,"rtt":"0.4","mac":"","macs":0,"mtu":""}]}`, node)
	lab.reconcile(name)
	if got := lab.get(name); got.Status.Phase != k4allv1alpha1.NetworkTestSucceeded {
		t.Errorf("the test: %s %q", got.Status.Phase, got.Status.Message)
	}
	if left := lab.pods(name); len(left) != 0 {
		t.Errorf("%d pods stay after the test", len(left))
	}
}

// shortName keeps a name whole when it fits, else cuts it to a valid name
// of at most limit characters: no dot or dash before the hash.
func TestShortName(t *testing.T) {
	if got := shortName("k4all-firewall-n1"); got != "k4all-firewall-n1" {
		t.Errorf("a short name: %s", got)
	}
	for _, name := range []string{
		"k4all-firewall-" + strings.Repeat("a", 39) + ".lab.example.internal",
		"k4all-firewall-" + strings.Repeat("a", 38) + "-.lab.example.internal",
		strings.Repeat("node.", 20),
	} {
		got := shortName(name)
		if len(got) > 63 || strings.Contains(got, ".-") || strings.Contains(got, "--") ||
			!regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`).MatchString(got) {
			t.Errorf("shortName(%s) = %s", name, got)
		}
		if again := shortName(name); again != got {
			t.Errorf("not stable: %s, %s", got, again)
		}
	}
}
