package readiness

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// kind-3-nodes.yaml is a local kind cluster (Kubernetes 1.32): a bootstrap
// (the only control plane) and two workers; KubeVirt v1.10 with emulation and
// ten VMs, evictionStrategy None, four with a disk on the bootstrap's local
// storage, three that need a device only their node has; a single-instance
// CloudNativePG 1.30 cluster on the bootstrap's local storage; media apps on
// local volumes; a console pinned to the bootstrap; batch pods that take most
// of a node's CPU; about 50 pods.
const goldenFixture = "testdata/kind-3-nodes.yaml"

func loadFixture(t *testing.T, path string) *Snapshot {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	s, err := LoadSnapshot(f)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestGoldenFixture(t *testing.T) {
	s := loadFixture(t, goldenFixture)
	self := ""
	for _, p := range s.Pods {
		if p.Namespace == "k4all-system" && strings.HasPrefix(p.Name, "k4all-operator-") {
			self = p.Namespace + "/" + p.Name
		}
	}
	if self == "" {
		t.Fatal("no operator pod in the fixture")
	}
	res := evaluate(t, s, Options{Self: self})
	if len(res.Problems) > 0 {
		t.Errorf("rule problems: %v", res.Problems)
	}
	// The Blocks and Disrupts kinds per node, in upgrade order.
	want := []struct {
		node  string
		kinds map[string]int
	}{
		{"node-a", map[string]int{
			// The single-instance CNPG primary; KubeVirt's infra pods need a
			// control plane, and the bootstrap is the only one: their
			// budgets let one go, and its replacement waits for the node.
			"Blocks/CNPGSingleInstance": 1, "Blocks/PDBExhausted": 3,
			"Disrupts/VMShutdown": 7, "Disrupts/NodeBoundVolume": 3, "Disrupts/PinnedToNode": 5, "Disrupts/Capacity": 1,
		}},
		{"node-b", map[string]int{"Disrupts/VMShutdown": 3, "Disrupts/Capacity": 1}},
		// Three VMs pushed there by the earlier drains shut down a second time.
		{"node-c", map[string]int{"Disrupts/VMShutdown": 3, "Disrupts/NoRoomElsewhere": 1}},
	}
	if len(res.Nodes) != len(want) {
		t.Fatalf("%d nodes", len(res.Nodes))
	}
	for i, w := range want {
		n := res.Nodes[i]
		if n.Name != w.node {
			t.Errorf("node %d is %s, want %s", i, n.Name, w.node)
			continue
		}
		got := map[string]int{}
		for k, c := range kinds(&n) {
			if !strings.HasPrefix(k, "Info/") {
				got[k] = c
			}
		}
		if !sameCounts(got, w.kinds) {
			t.Errorf("%s: %v, want %v", n.Name, got, w.kinds)
		}
	}
	second := 0
	for _, f := range res.Node("node-c").Findings {
		if f.Kind == KindVMShutdown && strings.Contains(f.Message, "second time in this hop") {
			second++
		}
	}
	if second != 3 {
		t.Errorf("%d second shutdowns on node-c", second)
	}
	if sum := res.Report.Summary; sum.Blocks != 4 || sum.VMShutdowns != 10 || sum.VMsDownUntilNodeBack != 7 {
		t.Errorf("summary %+v", sum)
	}
	if !strings.HasPrefix(res.Report.Message, "4 things will stop the upgrade; 10 VMs will shut down, 7 of them until their node is back") {
		t.Errorf("headline %q", res.Report.Message)
	}
	if f := findingOf(res.Node("node-a"), "CNPGSingleInstance"); !strings.Contains(f.Message, "its volume is bound to this node") {
		t.Errorf("CNPG %q", f.Message)
	}
}

func sameCounts(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// TestFixturesAreSanitized checks every fixture for what must not be in a
// public repository: addresses outside the documentation ranges, real UIDs,
// MAC addresses other than the placeholder.
func TestFixturesAreSanitized(t *testing.T) {
	ipv4 := regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	uid := regexp.MustCompile(`\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	mac := regexp.MustCompile(`\b(?:[0-9a-fA-F]{2}:){5}[0-9a-fA-F]{2}\b`)
	b, err := os.ReadFile(goldenFixture)
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	for _, ip := range ipv4.FindAllString(text, -1) {
		if !strings.HasPrefix(ip, "192.0.2.") {
			t.Errorf("address %s", ip)
		}
	}
	for _, u := range uid.FindAllString(text, -1) {
		if !strings.HasPrefix(u, "00000000-0000-4000-8000-") {
			t.Errorf("UID %s", u)
		}
	}
	for _, m := range mac.FindAllString(text, -1) {
		if m != "02:00:00:00:00:00" {
			t.Errorf("MAC %s", m)
		}
	}
	for _, s := range []string{"readiness-fixture", "token:", "password", "BEGIN "} {
		if strings.Contains(text, s) {
			t.Errorf("the fixture holds %q", s)
		}
	}
}
