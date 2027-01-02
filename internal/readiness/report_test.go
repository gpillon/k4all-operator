package readiness

import (
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// ruleSet loads rule files for a test.
func ruleSet(t *testing.T, files ...string) *RuleSet {
	t.Helper()
	fsys := fstest.MapFS{}
	for i, f := range files {
		fsys[fmt.Sprintf("%02d.yaml", i)] = &fstest.MapFile{Data: []byte(header + f)}
	}
	rs, err := Load(fsys)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs.Problems) > 0 {
		t.Fatal(rs.Problems)
	}
	return rs
}

func TestInfoIsFoldedOverTheCap(t *testing.T) {
	rs := ruleSet(t, `rules:
  - {id: TestInfo, severity: Info, when: "true", message: "'pod ' + pod.metadata.name"}`)
	s := &Snapshot{Nodes: three()}
	nodes := make([]string, 0, 80)
	for range 80 {
		nodes = append(nodes, "boot")
	}
	deployment(s, "many", nodes...)
	res := Evaluate(s, rs, Options{Release: "v2.7.2"})
	n := res.Report.Nodes[0]
	if len(res.Nodes[0].Findings) < 80 {
		t.Fatalf("%d findings", len(res.Nodes[0].Findings))
	}
	var info *k4allv1alpha1.Finding
	for i := range n.Findings {
		if n.Findings[i].Kind == "TestInfo" {
			info = &n.Findings[i]
		}
	}
	if info == nil || info.Count != 80 || info.Object.Kind != kindNode || n.Truncated != 0 || len(n.Findings) > MaxFindings {
		t.Fatalf("report node %+v", n)
	}
	if n.Summary.Info < 80 {
		t.Errorf("summary %+v", n.Summary)
	}
}

func TestOverTheCapInfoThenDisruptsAreLeftOutBlocksStay(t *testing.T) {
	s := &Snapshot{Nodes: three()}
	for i := range 40 {
		s.Pods = append(s.Pods, pod(fmt.Sprintf("bare-%02d", i), "boot")) // Blocks: BarePod
	}
	for i := range 30 {
		names := deployment(s, fmt.Sprintf("pinned-%02d", i), "boot") // Disrupts: PinnedToNode
		for j := range s.Pods {
			if s.Pods[j].Name == names[0] {
				nodeSelector(corev1.LabelHostname, "boot")(&s.Pods[j])
			}
		}
	}
	res := evaluate(t, s, Options{})
	n := res.Report.Nodes[0]
	count := map[k4allv1alpha1.FindingSeverity]int{}
	for _, f := range n.Findings {
		count[f.Severity]++
	}
	if len(n.Findings) != MaxFindings || count[k4allv1alpha1.FindingBlocks] != 40 || count[k4allv1alpha1.FindingDisrupts] != 10 ||
		count[k4allv1alpha1.FindingInfo] != 0 {
		t.Fatalf("kept %v", count)
	}
	if n.Truncated != 20 {
		t.Errorf("truncated %d, want 20", n.Truncated)
	}
	if n.Summary.Blocks != 40 || n.Summary.Disrupts != 30 {
		t.Errorf("summary %+v counts what was left out too", n.Summary)
	}
	// More Blocks than the cap: all of them stay.
	for i := range 20 {
		s.Pods = append(s.Pods, pod(fmt.Sprintf("bare-more-%02d", i), "boot"))
	}
	n = evaluate(t, s, Options{}).Report.Nodes[0]
	if len(n.Findings) != 60 || n.Truncated != 30 {
		t.Errorf("with 60 Blocks: %d kept, %d truncated", len(n.Findings), n.Truncated)
	}
}

func TestMessagesAreCut(t *testing.T) {
	rs := ruleSet(t, `rules:
  - {id: TestLong, severity: Disrupts, when: "true", message: "'`+strings.Repeat("é", 1024)+`' + pod.metadata.name"}`)
	s := &Snapshot{Nodes: three()}
	deployment(s, "web", "boot")
	res := Evaluate(s, rs, Options{Release: "v2.7.2"})
	f := findingOf(res.Node("boot"), "TestLong")
	if f == nil {
		t.Fatalf("no finding; problems %v", res.Problems)
	}
	if n := utf8.RuneCountInString(f.Message); n != MaxMessage || !strings.HasSuffix(f.Message, "…") {
		t.Errorf("message of %d characters", n)
	}
}

func TestCostLimitStopsALoop(t *testing.T) {
	rs := ruleSet(t, `rules:
  - id: TestLoop
    severity: Blocks
    when: "namespacePods.all(a, namespacePods.all(b, a.node == b.node || a.node != b.node))"
    message: "'never'"
  - {id: TestCheap, severity: Info, when: "true", message: "'cheap'"}`)
	s := &Snapshot{Nodes: three()}
	deployment(s, "web", "boot")
	others := make([]string, 0, 1500)
	for range 1500 {
		others = append(others, "w1")
	}
	deployment(s, "crowd", others...)
	for i := range s.Nodes {
		s.Nodes[i].Status.Allocatable[corev1.ResourcePods] = *resourceQ("5000")
		s.Nodes[i].Status.Allocatable[corev1.ResourceCPU] = *resourceQ("1000")
		s.Nodes[i].Status.Allocatable[corev1.ResourceMemory] = *resourceQ("1Ti")
	}
	res := Evaluate(s, rs, Options{Release: "v2.7.2", Order: []string{"boot"}})
	if f := findingOf(res.Node("boot"), "TestLoop"); f != nil {
		t.Errorf("finding %+v", f)
	}
	if f := findingOf(res.Node("boot"), "TestCheap"); f == nil {
		t.Error("the next rule was not evaluated")
	}
	reason, msg, invalid := res.RulesInvalid()
	if !invalid || reason != k4allv1alpha1.ReasonRuleEvaluationError || !strings.Contains(msg, "TestLoop") ||
		!strings.Contains(msg, "cost limit") {
		t.Errorf("RulesInvalid %v %s %q", invalid, reason, msg)
	}
}

func TestNodeBudgetStopsTheRestOfANode(t *testing.T) {
	rs := ruleSet(t, `rules:
  - {id: TestScan, severity: Info, when: "namespacePods.exists(p, p.metadata.name == 'none')", message: "'x'"}`)
	s := &Snapshot{Nodes: three()}
	nodes := make([]string, 0, 50)
	for range 50 {
		nodes = append(nodes, "boot")
	}
	deployment(s, "web", nodes...)
	res := Evaluate(s, rs, Options{Release: "v2.7.2", NodeBudget: 500})
	_, msg, invalid := res.RulesInvalid()
	if !invalid || !strings.Contains(msg, "cost budget") {
		t.Errorf("RulesInvalid %v %q", invalid, msg)
	}
}

func TestEvaluationErrorGivesNoFinding(t *testing.T) {
	rs := ruleSet(t, `rules:
  - {id: TestMissing, severity: Blocks, when: "pod.spec.noSuchField == 'x'", message: "'x'"}`)
	s := &Snapshot{Nodes: three()}
	deployment(s, "web", "boot")
	res := Evaluate(s, rs, Options{Release: "v2.7.2"})
	if findingOf(res.Node("boot"), "TestMissing") != nil {
		t.Error("finding")
	}
	if len(res.Problems) != 1 || res.Problems[0].ID != "TestMissing" || res.Problems[0].Reason != k4allv1alpha1.ReasonRuleEvaluationError {
		t.Errorf("problems %v", res.Problems)
	}
}

func TestHeadline(t *testing.T) {
	s := &Snapshot{Nodes: kvNodes()}
	s.Pods = append(s.Pods, pod("bare", "boot"))
	vm(s, "a", "boot", strategy("None"))
	vm(s, "b", "boot", strategy("None"), func(vmi map[string]any) {}) // starts again on w1
	boundClaim(s, "disk-b", "topolvm", "topolvm.io", corev1.LabelHostname, "boot")
	for i := range s.Pods {
		if s.Pods[i].Name == "virt-launcher-b-abcde" {
			claim("disk-b")(&s.Pods[i])
		}
	}
	for name, tc := range map[string]struct {
		hops int32
		want string
	}{
		"one hop":  {1, "1 thing will stop the upgrade; 2 VMs will shut down, 1 of them until their node is back"},
		"two hops": {2, "1 thing will stop the upgrade; 2 VMs will shut down per hop, 1 of them until their node is back"},
	} {
		t.Run(name, func(t *testing.T) {
			res := evaluate(t, s, Options{Hops: tc.hops, Order: []string{"boot"}})
			if res.Report.Message != tc.want {
				t.Errorf("%q", res.Report.Message)
			}
			if res.Report.Hops != tc.hops || res.Report.Release != "v2.7.2" {
				t.Errorf("report %+v", res.Report)
			}
		})
	}
	// A VM that is lost stops the upgrade: it is not one of those that disrupt.
	s = &Snapshot{Nodes: kvNodes()}
	vm(s, "lost", "boot", alone, strategy("None"))
	s.VMs = nil
	boundClaim(s, "data", "topolvm", "topolvm.io", corev1.LabelHostname, "boot")
	s.Pods = append(s.Pods, pod("db", "boot", ownedBy("apps/v1", "StatefulSet", "db"), claim("data")))
	const want = "1 thing will stop the upgrade; 1 VM will shut down; 1 other finding disrupts workloads"
	if got := evaluate(t, s, Options{Order: []string{"boot"}}).Report.Message; got != want {
		t.Errorf("%q", got)
	}
	if got := evaluate(t, &Snapshot{Nodes: three()}, Options{}).Report.Message; got != "nothing will stop the upgrade" {
		t.Errorf("%q", got)
	}
}

func TestSingleNode(t *testing.T) {
	s := &Snapshot{Nodes: []corev1.Node{node("only", "bootstrap", schedulable)}}
	cnpgSingleInstance(s, "only")
	vm(s, "web", "only", strategy("LiveMigrate"))
	vm(s, "slow", "only")
	for i := range s.Pods {
		if s.Pods[i].Name == "virt-launcher-slow-abcde" {
			graceSeconds(660)(&s.Pods[i])
		}
	}
	res := evaluate(t, s, Options{})
	n := res.Node("only")
	got := kinds(n)
	for k := range got {
		if strings.HasPrefix(k, "Blocks/") {
			t.Errorf("a single node has a blocker: %v", got)
		}
	}
	if got["Disrupts/"+KindSingleNodeShortStop] != 2 || got["Disrupts/"+KindVMShutdown] != 2 {
		t.Errorf("findings %v", got)
	}
	if n.Findings[0].Object.Kind != kindVM {
		t.Errorf("VMs first: %v", n.Findings)
	}
	// Nothing asks more than the limit: one Info.
	s = &Snapshot{Nodes: []corev1.Node{node("only", "bootstrap")}}
	deployment(s, "web", "only")
	n = evaluate(t, s, Options{}).Node("only")
	if f := findingOf(n, KindSingleNodeShortStop); f == nil || f.Severity != k4allv1alpha1.FindingInfo || len(n.Findings) != 1 {
		t.Errorf("findings %v", n.Findings)
	}
}
