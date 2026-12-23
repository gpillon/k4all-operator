package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// firewallLab is a cluster for the FirewallRules: the envtest API server
// and, in place of the nodes, a firewall per node that answers the
// reconciler's pods the way the node's script would.
type firewallLab struct {
	t   *testing.T
	c   client.Client
	r   *FirewallReconciler
	now time.Time
	// firewalls are the nodes' k4all policies; a node that is not here
	// runs no firewalld. refuse makes a node's next change fail its check.
	firewalls map[string][]firewallEntry
	refuse    map[string]bool
	// answer makes a node's next changes end so, changing nothing;
	// unreadable nodes answer with no report.
	answer     map[string]string
	unreadable map[string]bool
	applies    []string
	// stuck are the nodes whose kubelet does not confirm the end of a pod:
	// their pods, once deleted, stay terminating.
	stuck map[string]bool
}

func newFirewallLab(t *testing.T, withFirewalld []string, without ...string) *firewallLab {
	t.Helper()
	lab := &firewallLab{t: t, c: envtestClient(t), now: time.Now().Truncate(time.Second),
		firewalls: map[string][]firewallEntry{}, refuse: map[string]bool{}, stuck: map[string]bool{},
		answer: map[string]string{}, unreadable: map[string]bool{}}
	ctx := context.Background()
	lab.r = &FirewallReconciler{Client: lab.c, APIReader: lab.c, Now: func() time.Time { return lab.now },
		Runner: &NodeRunner{Client: lab.c, Namespace: "default", Logs: lab.logs}}
	var made []client.Object
	for _, name := range append(append([]string{}, withFirewalld...), without...) {
		node := labNode(name, false)
		nc := &k4allv1alpha1.NodeConfig{ObjectMeta: metav1.ObjectMeta{Name: name}}
		for _, obj := range []client.Object{node, nc} {
			if err := lab.c.Create(ctx, obj); err != nil {
				t.Fatal(err)
			}
			made = append(made, obj)
		}
	}
	for _, name := range append(append([]string{}, withFirewalld...), without...) {
		setNodeReady(t, lab.c, name, true, lab.now)
	}
	for _, name := range withFirewalld {
		lab.firewalls[name] = nil
	}
	t.Cleanup(func() {
		rules := &k4allv1alpha1.FirewallRuleList{}
		_ = lab.c.List(ctx, rules)
		for i := range rules.Items {
			_ = lab.c.Delete(ctx, &rules.Items[i])
		}
		_ = lab.c.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace("default"), client.HasLabels{firewallLabel}, client.GracePeriodSeconds(0))
		for _, obj := range made {
			_ = lab.c.Delete(ctx, obj)
		}
	})
	return lab
}

// logs plays a node: it reads the pod's script the way the node would run
// it, and answers with the node's report.
func (l *firewallLab) logs(ctx context.Context, namespace, name string) (string, error) {
	pod := &corev1.Pod{}
	if err := l.c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, pod); err != nil {
		return "", err
	}
	node := pod.Spec.NodeName
	if l.unreadable[node] {
		return runnerResultMarker + "{\n", nil
	}
	policy, running := l.firewalls[node]
	if !running {
		return runnerResultMarker + fmt.Sprintf(`{"node":%q,"running":false}`, node) + "\n", nil
	}
	applied := ""
	if pod.Labels[firewallLabel] == firewallWrite && pod.Annotations["test/answered"] == "" {
		l.applies = append(l.applies, node)
		applied = firewallApplied
		switch {
		case l.answer[node] != "":
			applied = l.answer[node]
		case l.refuse[node]:
			applied = firewallCheckFailed
		default:
			// The script carries the change as firewall-cmd calls.
			script := pod.Spec.Containers[0].Env[0].Value
			body := script[strings.Index(script, "run_adds()"):strings.Index(script, "run_undo()")]
			for _, line := range strings.Split(body, "\n") {
				fields := strings.SplitN(strings.TrimSuffix(strings.TrimSpace(line), " || return 1"), " ", 5)
				if len(fields) != 5 || fields[0] != "fw" {
					continue
				}
				value := strings.Trim(fields[4], "'")
				entries := reportedEntries([]string{value}, nil)
				if strings.Contains(fields[3], "rich-rule") {
					entries = reportedEntries(nil, []string{value})
				}
				if strings.Contains(fields[3], "--add") {
					policy = firewallPolicy(append(policy, entries...))
				} else {
					policy, _ = firewallDiff(entries, policy)
				}
			}
			l.firewalls[node] = policy
		}
		if pod.Annotations == nil {
			pod.Annotations = map[string]string{}
		}
		pod.Annotations["test/answered"] = applied
		if err := l.c.Update(ctx, pod); err != nil {
			return "", err
		}
	} else if pod.Labels[firewallLabel] == firewallWrite {
		applied = pod.Annotations["test/answered"]
	}
	var ports, rules []string
	for _, e := range policy {
		if e.source == "" && e.raw == "" {
			ports = append(ports, fmt.Sprintf("%q", e.text()))
		} else {
			rules = append(rules, fmt.Sprintf("%q", e.richRule()))
		}
	}
	p, r := strings.Join(ports, ","), strings.Join(rules, ",")
	return runnerResultMarker + fmt.Sprintf(`{"node":%q,"running":true,"defaultZone":"public",`+
		`"zones":[{"name":"public","interfaces":["ens18"],"services":["ssh"],"ports":["6443/tcp"]}],`+
		`"policy":%v,"ports":[%s],"richRules":[%s],"permanent":%v,"permanentPorts":[%s],"permanentRichRules":[%s],"applied":%q,"checked":"api"}`,
		node, len(policy) > 0, p, r, len(policy) > 0, p, r, applied) + "\n", nil
}

// settle reconciles until no pod runs and nothing is left to start.
func (l *firewallLab) settle() {
	l.t.Helper()
	ctx := context.Background()
	for i := 0; i < 80; i++ {
		res, err := l.r.Reconcile(ctx, firewallRequest)
		if err != nil {
			l.t.Fatalf("Reconcile: %v", err)
		}
		pods := &corev1.PodList{}
		if err := l.c.List(ctx, pods, client.InNamespace("default"), client.HasLabels{firewallLabel}); err != nil {
			l.t.Fatal(err)
		}
		live, left := 0, 0
		for i := range pods.Items {
			pod := &pods.Items[i]
			if pod.DeletionTimestamp.IsZero() {
				live++
			}
			stuck := l.stuck[pod.Spec.NodeName] && !pod.DeletionTimestamp.IsZero()
			if !stuck {
				left++
			}
			// No kubelet: the test starts the pods, and a deleted one goes at
			// once, but on a stuck node.
			switch {
			case stuck:
			case !pod.DeletionTimestamp.IsZero():
				_ = l.c.Delete(ctx, pod, client.GracePeriodSeconds(0))
			case pod.Status.Phase != corev1.PodRunning:
				pod.Status.Phase = corev1.PodRunning
				if err := l.c.Status().Update(ctx, pod); err != nil {
					l.t.Fatal(err)
				}
			}
		}
		if live > 1 {
			l.t.Fatalf("%d firewall pods at a time", live)
		}
		if left == 0 && res.RequeueAfter > firewallPoll {
			return
		}
	}
	l.t.Fatal("the firewall does not settle")
}

func (l *firewallLab) rule(name string) *k4allv1alpha1.FirewallRule {
	l.t.Helper()
	rule := &k4allv1alpha1.FirewallRule{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: name}, rule); err != nil {
		l.t.Fatalf("FirewallRule %s: %v", name, err)
	}
	return rule
}

func (l *firewallLab) onNode(rule *k4allv1alpha1.FirewallRule, node string) k4allv1alpha1.FirewallNodeStatus {
	for _, n := range rule.Status.Nodes {
		if n.Name == node {
			return n
		}
	}
	l.t.Fatalf("the rule %s says nothing of the node %s", rule.Name, node)
	return k4allv1alpha1.FirewallNodeStatus{}
}

func (l *firewallLab) nodeFirewall(node string) *k4allv1alpha1.NodeFirewallStatus {
	l.t.Helper()
	nc := &k4allv1alpha1.NodeConfig{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: node}, nc); err != nil {
		l.t.Fatal(err)
	}
	return nc.Status.Firewall
}

// Rules from their creation to the nodes' firewall: a node's policy is
// all its rules, a node without firewalld is not enforced, a node outside
// the selector is skipped, and the last rule's end empties the policy.
func TestFirewall_RulesReachTheNodes(t *testing.T) {
	lab := newFirewallLab(t, []string{"fw-a", "fw-b"}, "fw-open")
	ctx := context.Background()
	firewallFirstRead(t, lab)
	firewallRulesForTwoNodes(t, lab)
	firewallRulesApplied(t, lab)

	// A settled cluster is left alone.
	applies := len(lab.applies)
	lab.settle()
	if len(lab.applies) != applies {
		t.Errorf("changes on a settled cluster: %v", lab.applies[applies:])
	}
	firewallUnresolvableRules(t, lab)

	// The rules go: the nodes' policies empty.
	for _, name := range []string{"ceph", "web", "bad", "badsel"} {
		if err := lab.c.Delete(ctx, lab.rule(name)); err != nil {
			t.Fatal(err)
		}
	}
	lab.settle()
	if len(lab.firewalls["fw-a"])+len(lab.firewalls["fw-b"]) != 0 || lab.nodeFirewall("fw-a").AppliedHash != "" || lab.nodeFirewall("fw-a").K4allPorts != nil {
		t.Errorf("policies after the rules: %v, %v; status %+v", lab.firewalls["fw-a"], lab.firewalls["fw-b"], lab.nodeFirewall("fw-a"))
	}
}

// firewallFirstRead: with no rule the nodes are read, and nothing changes.
func firewallFirstRead(t *testing.T, lab *firewallLab) {
	t.Helper()
	lab.settle()
	if fw := lab.nodeFirewall("fw-a"); fw == nil || !fw.Running || fw.DefaultZone != labZone || fw.AppliedHash != "" || fw.ObservedAt == nil ||
		len(fw.Zones) != 1 || fw.Zones[0].Ports[0] != "6443/tcp" {
		t.Fatalf("fw-a's firewall: %+v", fw)
	}
	if fw := lab.nodeFirewall("fw-open"); fw == nil || fw.Running {
		t.Fatalf("fw-open's firewall: %+v", fw)
	}
	if len(lab.applies) != 0 {
		t.Fatalf("changes without a rule: %v", lab.applies)
	}
}

// firewallRulesForTwoNodes makes a rule for every node, on a network, and
// one for the node fw-a, as the console writes it.
func firewallRulesForTwoNodes(t *testing.T, lab *firewallLab) {
	t.Helper()
	ctx := context.Background()
	network := testNetwork("fwstor", "brlab", 7, nil)
	network.Spec.CIDR = "192.168.7.0/24"
	if err := lab.c.Create(ctx, &network); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lab.c.Delete(ctx, &network) })
	ceph := fwRule("ceph", []k4allv1alpha1.FirewallPort{fwPort(6789, 6790, "TCP")})
	ceph.Spec.Network = "fwstor"
	web := fwRule("web", []k4allv1alpha1.FirewallPort{fwPort(8080, 0, "")})
	// The shape the console writes for chosen nodes.
	web.Spec.NodeSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
		{Key: corev1.LabelHostname, Operator: metav1.LabelSelectorOpIn, Values: []string{"fw-a"}}}}
	for _, rule := range []*k4allv1alpha1.FirewallRule{ceph, web} {
		if err := lab.c.Create(ctx, rule); err != nil {
			t.Fatal(err)
		}
	}
	a := &corev1.Node{}
	if err := lab.c.Get(ctx, types.NamespacedName{Name: "fw-a"}, a); err != nil {
		t.Fatal(err)
	}
	a.Labels = map[string]string{"kubernetes.io/hostname": "fw-a"}
	if err := lab.c.Update(ctx, a); err != nil {
		t.Fatal(err)
	}
	lab.settle()
}

// firewallRulesApplied checks the nodes' policies and the rules' statuses
// once the rules of firewallRulesForTwoNodes are applied.
func firewallRulesApplied(t *testing.T, lab *firewallLab) {
	t.Helper()
	if got := firewallTexts(lab.firewalls["fw-a"]); len(got) != 2 || got[0] != "6789-6790/tcp from 192.168.7.0/24" || got[1] != "8080/tcp" {
		t.Errorf("fw-a's policy: %v", got)
	}
	if got := firewallTexts(lab.firewalls["fw-b"]); len(got) != 1 || got[0] != "6789-6790/tcp from 192.168.7.0/24" {
		t.Errorf("fw-b's policy: %v", got)
	}
	got := lab.rule("ceph")
	if got.Status.Phase != k4allv1alpha1.FirewallPhaseReady || got.Status.ObservedGeneration != got.Generation ||
		!strings.Contains(got.Status.Message, "firewalld does not run on 1") {
		t.Errorf("ceph: %s %q", got.Status.Phase, got.Status.Message)
	}
	if n := lab.onNode(got, "fw-open"); n.Phase != k4allv1alpha1.FirewallPhaseNotEnforced || n.Message != notEnforced ||
		n.Reason != k4allv1alpha1.FirewallReasonNotEnforced {
		t.Errorf("ceph on a node without firewalld: %+v", n)
	}
	if n := lab.onNode(got, "fw-a"); n.Phase != k4allv1alpha1.FirewallPhaseReady {
		t.Errorf("ceph on fw-a: %+v", n)
	}
	got = lab.rule("web")
	if got.Status.Phase != k4allv1alpha1.FirewallPhaseReady || lab.onNode(got, "fw-b").Phase != k4allv1alpha1.FirewallPhaseSkipped ||
		lab.onNode(got, "fw-b").Reason != k4allv1alpha1.FirewallReasonOutsideSelector {
		t.Errorf("web: %+v", got.Status)
	}
	fw := lab.nodeFirewall("fw-a")
	if fw.AppliedHash != firewallHash(lab.firewalls["fw-a"]) || len(fw.K4allPorts) != 2 || fw.K4allPorts[1] != "8080/tcp" {
		t.Errorf("fw-a's status: %+v", fw)
	}
}

// firewallUnresolvableRules: a rule that cannot be resolved opens nothing,
// and says why.
func firewallUnresolvableRules(t *testing.T, lab *firewallLab) {
	t.Helper()
	ctx := context.Background()
	applies := len(lab.applies)
	bad := fwRule("bad", []k4allv1alpha1.FirewallPort{fwPort(9000, 0, "TCP")})
	bad.Spec.Network = "nope"
	if err := lab.c.Create(ctx, bad); err != nil {
		t.Fatal(err)
	}
	lab.settle()
	if got := lab.rule("bad"); got.Status.Phase != k4allv1alpha1.FirewallPhaseFailed || !strings.Contains(got.Status.Message, "the network nope does not exist") {
		t.Errorf("bad: %+v", got.Status)
	}
	if len(lab.applies) != applies {
		t.Errorf("an unresolved rule changed a node: %v", lab.applies[applies:])
	}

	// So does a rule whose nodeSelector is not valid (In without values,
	// which the CRD's schema lets through).
	badSelector := fwRule("badsel", []k4allv1alpha1.FirewallPort{fwPort(9001, 0, "TCP")})
	badSelector.Spec.NodeSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
		{Key: corev1.LabelHostname, Operator: metav1.LabelSelectorOpIn}}}
	if err := lab.c.Create(ctx, badSelector); err != nil {
		t.Fatal(err)
	}
	lab.settle()
	got := lab.rule("badsel")
	ready := meta.FindStatusCondition(got.Status.Conditions, "Ready")
	if got.Status.Phase != k4allv1alpha1.FirewallPhaseFailed || !strings.Contains(got.Status.Message, "the nodeSelector is not valid") ||
		ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != k4allv1alpha1.FirewallPhaseFailed {
		t.Errorf("badsel: %+v", got.Status)
	}
	if len(lab.applies) != applies {
		t.Errorf("a rule with an invalid nodeSelector changed a node: %v", lab.applies[applies:])
	}
}

// A change that fails on a node is said on the rule and not tried again
// until the rule changes or the node is read again; what somebody changed
// on a node is put back at the next read.
func TestFirewall_FailureAndDrift(t *testing.T) {
	lab := newFirewallLab(t, []string{"fw-a"})
	ctx := context.Background()
	lab.refuse["fw-a"] = true
	if err := lab.c.Create(ctx, fwRule("web", []k4allv1alpha1.FirewallPort{fwPort(8080, 0, "TCP")})); err != nil {
		t.Fatal(err)
	}
	lab.settle()
	got := lab.rule("web")
	if got.Status.Phase != k4allv1alpha1.FirewallPhaseFailed || !strings.Contains(lab.onNode(got, "fw-a").Message, "no longer reached the API server") {
		t.Fatalf("a failed change: %+v", got.Status)
	}
	lab.settle()
	if len(lab.applies) != 1 {
		t.Errorf("a failed change was tried %d times", len(lab.applies))
	}

	// The rule changes: a new try.
	lab.refuse["fw-a"] = false
	got.Spec.Ports = []k4allv1alpha1.FirewallPort{fwPort(8081, 0, "TCP")}
	if err := lab.c.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	lab.settle()
	if got := lab.rule("web"); got.Status.Phase != k4allv1alpha1.FirewallPhaseReady || firewallTexts(lab.firewalls["fw-a"])[0] != "8081/tcp" {
		t.Errorf("after the rule changed: %+v, policy %v", got.Status, lab.firewalls["fw-a"])
	}

	// Somebody empties the policy on the node: the next read finds it,
	// and the rule is applied again.
	lab.firewalls["fw-a"] = []firewallEntry{{raw: `rule family="ipv4" service name="ssh" accept`}}
	lab.settle()
	if len(lab.applies) != 2 {
		t.Errorf("a change before the next read: %v", lab.applies)
	}
	lab.now = lab.now.Add(firewallReread + time.Minute)
	lab.settle()
	if got := firewallTexts(lab.firewalls["fw-a"]); len(got) != 1 || got[0] != "8081/tcp" {
		t.Errorf("the policy after the re-read: %v", got)
	}
	if fw := lab.nodeFirewall("fw-a"); !fw.ObservedAt.Time.Equal(lab.now) {
		t.Errorf("observedAt = %v, want %v", fw.ObservedAt, lab.now)
	}
	if err := lab.c.Get(ctx, types.NamespacedName{Name: "nope"}, &k4allv1alpha1.FirewallRule{}); !apierrors.IsNotFound(err) {
		t.Errorf("%v", err)
	}
}

// A rule that can no longer be resolved closes nothing: each node keeps
// what it has of it, also after the operator restarts. Only its deletion,
// or a valid nodeSelector that leaves a node out, closes its ports.
func TestFirewall_UnresolvableRuleKeepsItsOpenings(t *testing.T) {
	lab := newFirewallLab(t, []string{"fw-a", "fw-b"})
	ctx := context.Background()
	if err := lab.c.Create(ctx, fwRule("web", []k4allv1alpha1.FirewallPort{fwPort(8080, 0, "TCP")}, "10.1.0.0/16")); err != nil {
		t.Fatal(err)
	}
	lab.settle()
	opened := firewallTexts(lab.firewalls["fw-a"])
	if len(opened) != 1 || opened[0] != "8080/tcp from 10.1.0.0/16" {
		t.Fatalf("fw-a's policy: %v", opened)
	}
	applies := len(lab.applies)
	kept := func(step string) {
		t.Helper()
		for _, node := range []string{"fw-a", "fw-b"} {
			if got := firewallTexts(lab.firewalls[node]); len(got) != 1 || got[0] != opened[0] {
				t.Errorf("%s: %s's policy: %v", step, node, got)
			}
		}
		if len(lab.applies) != applies {
			t.Errorf("%s: the nodes changed: %v", step, lab.applies[applies:])
		}
		got := lab.rule("web")
		if got.Status.Phase != k4allv1alpha1.FirewallPhaseFailed || !strings.HasSuffix(got.Status.Message, "; the nodes keep their current openings") {
			t.Errorf("%s: %s %q", step, got.Status.Phase, got.Status.Message)
		}
	}
	edit := func(change func(*k4allv1alpha1.FirewallRule)) {
		t.Helper()
		rule := lab.rule("web")
		change(rule)
		if err := lab.c.Update(ctx, rule); err != nil {
			t.Fatal(err)
		}
	}

	noNetwork := func(r *k4allv1alpha1.FirewallRule) { r.Spec.Sources, r.Spec.Network = nil, "nope" }
	edit(noNetwork)
	lab.settle()
	kept("a network that does not exist")

	// Sources edited in the same change: what the rule says now is not what
	// the opening was made with, which stays.
	edit(func(r *k4allv1alpha1.FirewallRule) {
		r.Spec.Sources, r.Spec.Network = []string{"10.2.0.0/16", "not-a-subnet"}, ""
	})
	lab.settle()
	kept("another source, and one that is not valid")
	edit(noNetwork)

	// The operator restarts: it reads the nodes again before it changes one.
	lab.r = &FirewallReconciler{Client: lab.c, APIReader: lab.c, Now: lab.r.Now, Runner: lab.r.Runner}
	lab.settle()
	kept("after a restart")

	edit(func(r *k4allv1alpha1.FirewallRule) {
		r.Spec.Network = ""
		r.Spec.NodeSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
			{Key: corev1.LabelHostname, Operator: metav1.LabelSelectorOpIn}}}
	})
	lab.settle()
	kept("a nodeSelector that is not valid")

	if err := lab.c.Delete(ctx, lab.rule("web")); err != nil {
		t.Fatal(err)
	}
	lab.settle()
	if len(lab.firewalls["fw-a"])+len(lab.firewalls["fw-b"]) != 0 {
		t.Errorf("the deleted rule's openings stay: %v, %v", lab.firewalls["fw-a"], lab.firewalls["fw-b"])
	}
}

// A node whose kubelet does not answer holds nobody: its pod, deleted, stays
// terminating; the other nodes go on, and after a while the pod is let go.
// A node that is not ready is left until it is back.
func TestFirewall_ANodeThatDoesNotAnswerHoldsNobody(t *testing.T) {
	lab := newFirewallLab(t, []string{"fw-a", "fw-b"})
	ctx := context.Background()
	lab.settle()
	lab.stuck["fw-a"] = true
	if err := lab.c.Create(ctx, fwRule("web", []k4allv1alpha1.FirewallPort{fwPort(8080, 0, "TCP")})); err != nil {
		t.Fatal(err)
	}
	lab.settle()
	if got := firewallTexts(lab.firewalls["fw-b"]); len(got) != 1 {
		t.Fatalf("fw-b waits behind fw-a's pod: %v (%+v)", got, lab.rule("web").Status)
	}
	pods := &corev1.PodList{}
	if err := lab.c.List(ctx, pods, client.InNamespace("default"), client.HasLabels{firewallLabel}); err != nil {
		t.Fatal(err)
	}
	if len(pods.Items) != 1 || pods.Items[0].Spec.NodeName != "fw-a" || pods.Items[0].DeletionTimestamp.IsZero() {
		t.Fatalf("pods: %+v", pods.Items)
	}

	// The pod is let go after a while; the node, back, gets the rule.
	lab.now = lab.now.Add(firewallPodGone + time.Minute)
	lab.stuck["fw-a"] = false
	lab.settle()
	if got := firewallTexts(lab.firewalls["fw-a"]); len(got) != 1 {
		t.Errorf("fw-a after its pod was let go: %v (%+v)", got, lab.rule("web").Status)
	}

	// A node that is not ready is left alone, and says so.
	setNodeReady(t, lab.c, "fw-b", false, lab.now)
	rule := lab.rule("web")
	rule.Spec.Ports = append(rule.Spec.Ports, fwPort(8081, 0, "TCP"))
	if err := lab.c.Update(ctx, rule); err != nil {
		t.Fatal(err)
	}
	lab.settle()
	if got := firewallTexts(lab.firewalls["fw-a"]); len(got) != 2 {
		t.Errorf("fw-a: %v", got)
	}
	if got := firewallTexts(lab.firewalls["fw-b"]); len(got) != 1 {
		t.Errorf("a node that is not ready changed: %v", got)
	}
	if n := lab.onNode(lab.rule("web"), "fw-b"); n.Phase != k4allv1alpha1.FirewallPhasePending || n.Message != firewallNodeNotReady {
		t.Errorf("fw-b: %+v", n)
	}
	setNodeReady(t, lab.c, "fw-b", true, lab.now)
	lab.settle()
	if got := firewallTexts(lab.firewalls["fw-b"]); len(got) != 2 {
		t.Errorf("fw-b back: %v", got)
	}
}

// A change that did not start (the API server did not answer before it, or
// the running firewall had unsaved changes) is tried again soon, not after
// the half-hour read.
func TestFirewall_AChangeThatDidNotStartIsTriedAgainSoon(t *testing.T) {
	lab := newFirewallLab(t, []string{"fw-a"})
	lab.answer["fw-a"] = firewallUnsaved
	if err := lab.c.Create(context.Background(), fwRule("web", []k4allv1alpha1.FirewallPort{fwPort(8080, 0, "TCP")})); err != nil {
		t.Fatal(err)
	}
	lab.settle()
	if n := lab.onNode(lab.rule("web"), "fw-a"); n.Phase != k4allv1alpha1.FirewallPhaseFailed || !strings.Contains(n.Message, "--runtime-to-permanent") ||
		n.Reason != k4allv1alpha1.FirewallReasonUnsaved {
		t.Fatalf("an unsaved firewall: %+v", n)
	}
	tries := len(lab.applies)
	lab.settle()
	if len(lab.applies) != tries {
		t.Errorf("tried again at once: %v", lab.applies)
	}
	delete(lab.answer, "fw-a")
	lab.now = lab.now.Add(firewallRetries[0] + time.Second)
	lab.settle()
	if got := firewallTexts(lab.firewalls["fw-a"]); len(got) != 1 || lab.rule("web").Status.Phase != k4allv1alpha1.FirewallPhaseReady {
		t.Errorf("after the retry: %v, %+v", got, lab.rule("web").Status)
	}
}

// A change that never starts is tried less and less often, then no more,
// and says so; an edited rule, or the node coming back, starts again.
func TestFirewall_AChangeThatNeverStartsIsGivenUp(t *testing.T) {
	lab := newFirewallLab(t, []string{"fw-a"})
	ctx := context.Background()
	lab.answer["fw-a"] = firewallUnchecked
	if err := lab.c.Create(ctx, fwRule("web", []k4allv1alpha1.FirewallPort{fwPort(8080, 0, "TCP")})); err != nil {
		t.Fatal(err)
	}
	lab.settle()
	giveUp := func(step string) {
		t.Helper()
		from := len(lab.applies)
		for i, wait := range firewallRetries {
			if n := lab.onNode(lab.rule("web"), "fw-a"); n.Reason != k4allv1alpha1.FirewallReasonUnchecked ||
				!strings.HasSuffix(n.Message, fmt.Sprintf("; tried again in %d minutes", int(wait.Minutes()))) {
				t.Errorf("%s, try %d: %+v", step, i+1, n)
			}
			lab.now = lab.now.Add(wait - time.Minute)
			lab.settle()
			if len(lab.applies) != from+i {
				t.Fatalf("%s: tried again before %s", step, wait)
			}
			lab.now = lab.now.Add(2 * time.Minute)
			lab.settle()
			if len(lab.applies) != from+i+1 {
				t.Fatalf("%s: %d tries after %s, want %d", step, len(lab.applies)-from, wait, i+1)
			}
		}
		// The firewall is read as ever, and nothing is tried.
		for range 3 {
			lab.now = lab.now.Add(firewallReread + time.Minute)
			lab.settle()
		}
		if len(lab.applies) != from+len(firewallRetries) {
			t.Errorf("%s: tried after it gave up", step)
		}
		if n := lab.onNode(lab.rule("web"), "fw-a"); n.Phase != k4allv1alpha1.FirewallPhaseFailed || n.Reason != k4allv1alpha1.FirewallReasonUnchecked ||
			!strings.HasSuffix(n.Message, "; tried 6 times: k4all does not try again until a FirewallRule changes or the node comes back") {
			t.Errorf("%s: given up: %+v", step, n)
		}
		if fw := lab.nodeFirewall("fw-a"); !fw.ObservedAt.Time.Equal(lab.now) {
			t.Errorf("%s: a node given up is not read: %v", step, fw.ObservedAt)
		}
	}
	giveUp("a new rule")

	// An edit that asks the same of the node.
	rule := lab.rule("web")
	rule.Spec.NodeSelector = &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelHostname: "fw-a"}}
	if err := lab.c.Update(ctx, rule); err != nil {
		t.Fatal(err)
	}
	tries := len(lab.applies)
	lab.settle()
	if len(lab.applies) != tries+1 {
		t.Fatalf("an edited rule: %d tries", len(lab.applies)-tries)
	}
	giveUp("an edited rule")

	setNodeReady(t, lab.c, "fw-a", false, lab.now)
	lab.settle()
	delete(lab.answer, "fw-a")
	setNodeReady(t, lab.c, "fw-a", true, lab.now)
	lab.settle()
	if got := lab.rule("web"); got.Status.Phase != k4allv1alpha1.FirewallPhaseReady {
		t.Errorf("the node back: %+v", got.Status)
	}
}

// A change that went well, and left the node with another policy: a change
// of a pod that was let go ran over it. It is tried again soon.
func TestFirewallNode_AppliedAndNotThere(t *testing.T) {
	want := firewallHash([]firewallEntry{{ports: "80", protocol: "tcp"}})
	there := firewallReport{Applied: firewallApplied, Ports: []string{"80/tcp"}, PermanentPorts: []string{"80/tcp"}}
	for name, tt := range map[string]struct {
		tried  triedPolicy
		report firewallReport
		again  bool
	}{
		"there":                          {tried: triedFor(want), report: there},
		"not there":                      {tried: triedFor(want), report: firewallReport{Applied: firewallApplied, Ports: []string{"81/tcp"}}, again: true},
		"of an operator before this one": {report: firewallReport{Applied: firewallApplied, Ports: []string{"81/tcp"}}},
	} {
		state := &nodeFirewall{tried: tt.tried}
		state.applied(tt.report)
		if again := state.reread() == firewallRetries[0]; again != tt.again || (state.failureReason == k4allv1alpha1.FirewallReasonBusy) != tt.again {
			t.Errorf("%s: %+v", name, state)
		}
	}
}

// A node whose firewall could not be read while it went down is read at
// once when it is back, not after the half-hour read.
func TestFirewall_ANodeBackIsReadAtOnce(t *testing.T) {
	lab := newFirewallLab(t, []string{"fw-a"})
	lab.unreadable["fw-a"] = true
	if err := lab.c.Create(context.Background(), fwRule("web", []k4allv1alpha1.FirewallPort{fwPort(8080, 0, "TCP")})); err != nil {
		t.Fatal(err)
	}
	lab.settle()
	if n := lab.onNode(lab.rule("web"), "fw-a"); n.Phase != k4allv1alpha1.FirewallPhaseFailed {
		t.Fatalf("an unread node: %+v", n)
	}
	setNodeReady(t, lab.c, "fw-a", false, lab.now)
	lab.settle()
	delete(lab.unreadable, "fw-a")
	setNodeReady(t, lab.c, "fw-a", true, lab.now)
	lab.settle()
	if got := firewallTexts(lab.firewalls["fw-a"]); len(got) != 1 {
		t.Errorf("the node back: %v, %+v", got, lab.rule("web").Status)
	}
}

// The nodes' firewalls change in the node network's order.
func TestFirewallOrder(t *testing.T) {
	boot, control, worker := labNode("a-boot", true), labNode("b-control", true), labNode("c-worker", false)
	boot.Annotations = map[string]string{k4allv1alpha1.NodeTypeAnnotation: nodeTypeBootstrap}
	got := make([]string, 0, 3)
	for _, n := range firewallOrder([]corev1.Node{*boot, *control, *worker}) {
		got = append(got, n.Name)
	}
	if strings.Join(got, " ") != "c-worker b-control a-boot" {
		t.Errorf("order: %v", got)
	}
}
