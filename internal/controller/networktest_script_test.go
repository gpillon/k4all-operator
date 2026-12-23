package controller

import (
	"bytes"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

func scriptOf(t *testing.T, p testNodeParams) string {
	t.Helper()
	script, err := networkTestScript(p)
	if err != nil {
		t.Fatalf("networkTestScript: %v", err)
	}
	return script
}

func ovsPart() testNodeParams {
	return testNodeParams{node: "n1", mode: testModeOVS, bridge: "brlab", vlan: 7, iface: "k4tab12cd34", mtu: 9000,
		address: netip.MustParsePrefix("169.254.77.1/24"),
		peers:   map[string]netip.Addr{"n3": netip.MustParseAddr("169.254.77.3"), "n2": netip.MustParseAddr("169.254.77.2")},
		targets: []netip.Addr{netip.MustParseAddr("192.168.7.1")}}
}

// The script is what the node's /bin/sh runs: it must parse, carry the
// test's values quoted, and always remove what it made.
func TestNetworkTestScript(t *testing.T) {
	script := scriptOf(t, ovsPart())
	for _, want := range []string{
		"NODE='n1'\n", "MODE='ovs'\n", "BRIDGE='brlab'\n", "VLAN='7'\n", "IF='k4tab12cd34'\n", "ADDR='169.254.77.1/24'\n",
		"IP='169.254.77.1'\n", "MTU='9000'\n", "PEERS='n2=169.254.77.2 n3=169.254.77.3'\n", "TARGETS='192.168.7.1'\n",
		"trap cleanup EXIT", "trap 'cleanup; exit 143' TERM INT HUP",
		`ovs-vsctl --if-exists del-port "$BRIDGE" "$IF"`, `"tag=$VLAN"`, "type=internal",
		`ping -M do -s "$((MTU - size))"`, "arping -b", "command -v \"$tool\"",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("the script lacks %q", want)
		}
	}
	vlan := scriptOf(t, testNodeParams{node: "n1", mode: testModeVLAN, parent: "ens19", vlan: 30, iface: "k4tab12cd34",
		address: netip.MustParsePrefix("169.254.77.1/24")})
	if !strings.Contains(vlan, "PARENT='ens19'\n") || !strings.Contains(vlan, `ip link add link "$PARENT" name "$IF" type vlan id "$VLAN"`) {
		t.Error("the VLAN interface of a probe on a NIC")
	}

	for _, shell := range []string{"sh", "dash", "bash"} {
		path, err := exec.LookPath(shell)
		if err != nil {
			continue
		}
		file := filepath.Join(t.TempDir(), "test.sh")
		if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(path, "-n", file).CombinedOutput(); err != nil {
			t.Errorf("%s does not parse the script: %v\n%s", shell, err, out)
		}
	}
}

// Nothing but names, addresses and numbers reaches the shell.
func TestNetworkTestScript_RefusesWhatIsNoName(t *testing.T) {
	for name, change := range map[string]func(*testNodeParams){
		"a bridge with a command":   func(p *testNodeParams) { p.bridge = "br0;reboot" },
		"an interface with a quote": func(p *testNodeParams) { p.iface = "k4t'x" },
		"a node with a space":       func(p *testNodeParams) { p.node = "n1 n2" },
		"a peer with a substitution": func(p *testNodeParams) {
			p.peers = map[string]netip.Addr{"$(id)": netip.MustParseAddr("169.254.77.2")}
		},
	} {
		p := ovsPart()
		change(&p)
		if _, err := networkTestScript(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if got := shQuote("it's"); got != `'it'\''s'` {
		t.Errorf("shQuote = %s", got)
	}
}

func TestParseTestReport(t *testing.T) {
	raw := `{"node":"n1","interface":"k4tab12cd34","address":"169.254.77.1/24","error":"","results":[` +
		`{"to":"n2","kind":"node","address":"169.254.77.2","reachable":true,"loss":0,"rtt":"0.412","mac":"52:54:00:AA:BB:02","macs":1,"mtu":"true"},` +
		`{"to":"n3","kind":"node","address":"169.254.77.3","reachable":false,"loss":100,"rtt":"","mac":"","macs":0,"mtu":""},` +
		`{"to":"192.168.7.1","kind":"target","address":"192.168.7.1","reachable":false,"loss":100,"rtt":"","mac":"52:54:00:AA:BB:FE","macs":1,"mtu":""},` +
		`{"to":"192.168.7.2","kind":"target","address":"192.168.7.2","reachable":true,"loss":20,"rtt":"1.5","mac":"52:54:00:AA:BB:01","macs":2,"mtu":"false"}]}`
	report, results, err := parseTestReport(raw, 9000)
	if err != nil || report.Node != "n1" || len(results) != 4 {
		t.Fatalf("report %+v, %d results, %v", report, len(results), err)
	}
	ok := results[0]
	if !ok.Reachable || *ok.LossPercent != 0 || ok.RTT != "0.412 ms" || ok.MAC != "52:54:00:AA:BB:02" || ok.MTUOK == nil || !*ok.MTUOK ||
		ok.From != "n1" || ok.To != "n2" || ok.Kind != "node" || ok.Message != "" {
		t.Errorf("a good probe: %+v", ok)
	}
	if results[1].Reachable || results[1].Message != "no answer" || results[1].MTUOK != nil {
		t.Errorf("a silent node: %+v", results[1])
	}
	if !strings.Contains(results[2].Message, "answers ARP but no ping") {
		t.Errorf("a target that drops pings: %+v", results[2])
	}
	for _, want := range []string{"20% of the pings were lost", "2 devices answer ARP for 192.168.7.2", "packets of 9000 bytes do not pass whole"} {
		if !strings.Contains(results[3].Message, want) {
			t.Errorf("message %q lacks %q", results[3].Message, want)
		}
	}
	if _, _, err := parseTestReport(`{"node":`, 0); err == nil {
		t.Error("a cut report is read")
	}
	if got, ok := runnerResult("+ ip link\nnoise\n" + runnerResultMarker + `{"node":"n1"}` + "\nTerminated\n"); !ok || got != `{"node":"n1"}` {
		t.Errorf("the result in a pod's log: %q, %v", got, ok)
	}
	if _, ok := runnerResult("only noise\n"); ok {
		t.Error("a result in a log without one")
	}
}

func result(from, to, kind string, reachable bool, message string) k4allv1alpha1.NetworkTestResult {
	return k4allv1alpha1.NetworkTestResult{From: from, To: to, Kind: kind, Reachable: reachable, Message: message}
}

func TestSummarizeNetworkTest(t *testing.T) {
	three := []k4allv1alpha1.NetworkTestNode{{Name: "n1"}, {Name: "n2"}, {Name: "n3"}}
	mesh := func(broken ...string) []k4allv1alpha1.NetworkTestResult {
		var out []k4allv1alpha1.NetworkTestResult
		for _, from := range []string{"n1", "n2", "n3"} {
			for _, to := range []string{"n1", "n2", "n3"} {
				if from == to {
					continue
				}
				bad := false
				for _, b := range broken {
					bad = bad || b == from+">"+to
				}
				message := ""
				if bad {
					message = "no answer"
				}
				out = append(out, result(from, to, "node", !bad, message))
			}
		}
		return out
	}
	tests := []struct {
		name    string
		nodes   []k4allv1alpha1.NetworkTestNode
		results []k4allv1alpha1.NetworkTestResult
		phase   string
		want    string
	}{
		{name: "all good", nodes: three, results: mesh(), phase: "Succeeded",
			want: "3 of 3 nodes reach each other on VLAN 7 of the bridge brlab"},
		{name: "the nodes are fine, a target is silent", nodes: three,
			results: append(mesh(), result("n1", "192.168.7.1", "target", false, "no answer"), result("n2", "192.168.7.1", "target", false, "no answer")),
			phase:   "Failed", want: "3 of 3 nodes reach each other on VLAN 7 of the bridge brlab; 192.168.7.1 does not answer"},
		{name: "a target that answers", nodes: three, results: append(mesh(), result("n1", "192.168.7.1", "target", true, "")),
			phase: "Succeeded", want: "3 of 3 nodes reach each other on VLAN 7 of the bridge brlab; 192.168.7.1 answers"},
		{name: "one node is cut off", nodes: three, results: mesh("n1>n3", "n2>n3", "n3>n1", "n3>n2"), phase: "Failed",
			want: "0 of 3 nodes reach each other on VLAN 7 of the bridge brlab; n1 does not reach n3; n2 does not reach n3; n3 does not reach n1; and 1 more"},
		{name: "a packet size that does not pass", nodes: three,
			results: append(mesh(), result("n1", "n2", "node", true, "packets of 9000 bytes do not pass whole")), phase: "Failed",
			want: "n1 to n2: packets of 9000 bytes do not pass whole"},
		{name: "a node that could not take part",
			nodes:   append([]k4allv1alpha1.NetworkTestNode{{Name: "n4", Message: "it has no OVS bridge brlab"}}, three...),
			results: mesh(), phase: "Failed", want: "n4 did not take part: it has no OVS bridge brlab"},
		{name: "one node and a target", nodes: three[:1], results: []k4allv1alpha1.NetworkTestResult{result("n1", "192.168.7.1", "target", true, "")},
			phase: "Succeeded", want: "one node on VLAN 7 of the bridge brlab; 192.168.7.1 answers"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			phase, message := summarizeNetworkTest("VLAN 7 of the bridge brlab", tt.nodes, tt.results)
			if phase != tt.phase || !strings.Contains(message, tt.want) {
				t.Errorf("%s: %q; want %s with %q", phase, message, tt.phase, tt.want)
			}
		})
	}
}

func TestPlanNetworkTest(t *testing.T) {
	vlan := int32(7)
	nodes, inventories := testPlanNodes()

	// A VLAN on a bridge: temporary ports with link-local addresses, on
	// the nodes that have the bridge.
	plan, err := planNetworkTest(testProbe(k4allv1alpha1.NetworkTestProbe{Bridge: "brlab", VLAN: &vlan}), nil, nodes, inventories)
	if err != nil || len(plan.parts) != 2 || plan.what != "VLAN 7 of the bridge brlab" {
		t.Fatalf("plan %+v, %v", plan, err)
	}
	first := plan.parts[0]
	if first.node != "n1" || first.mode != testModeOVS || first.address.String() != "169.254.77.1/24" ||
		first.peers["n2"].String() != "169.254.77.2" || !strings.HasPrefix(first.iface, "k4t") || len(first.iface) > 15 {
		t.Errorf("first part = %+v", first)
	}
	if len(plan.nodes) != 3 || plan.nodes[2].Message != "it has no OVS bridge brlab" || plan.nodes[0].Address != "169.254.77.1/24" {
		t.Errorf("nodes = %+v", plan.nodes)
	}

	// A VLAN on a NIC, with the addresses of the probe.
	plan, err = planNetworkTest(testProbe(k4allv1alpha1.NetworkTestProbe{Interface: "ens19", VLAN: &vlan,
		Addresses: []k4allv1alpha1.NetworkNodeAddress{{Node: "n1", Address: "192.168.7.201/24"}, {Node: "n2", Address: "192.168.7.202/24"}}}),
		nil, nodes, inventories)
	if err != nil || len(plan.parts) != 2 || plan.parts[0].mode != testModeVLAN || plan.parts[0].parent != "ens19" ||
		plan.parts[1].address.String() != "192.168.7.202/24" || plan.what != "VLAN 7 on ens19" {
		t.Errorf("plan %+v, %v", plan, err)
	}
}

// testProbe is a test of a probe on nodes (every node when none).
func testProbe(p k4allv1alpha1.NetworkTestProbe, nodes ...string) *k4allv1alpha1.NetworkTest {
	return &k4allv1alpha1.NetworkTest{ObjectMeta: metav1.ObjectMeta{Name: "t", UID: "uid-1"},
		Spec: k4allv1alpha1.NetworkTestSpec{Probe: &p, Nodes: nodes}}
}

// testPlanNodes are three nodes: n1 and n2 have the bridge brlab and the
// network stor7, n3 has neither.
func testPlanNodes() ([]string, map[string]*k4allv1alpha1.NodeNetworkStatus) {
	withBridge := &k4allv1alpha1.NodeNetworkStatus{Interfaces: []k4allv1alpha1.NodeInterface{{Name: "brlab", Type: "ovs-bridge"},
		{Name: "stor7", Type: "ovs-interface", Addresses: []string{"192.168.7.50/24"}}}}
	bare := &k4allv1alpha1.NodeNetworkStatus{}
	return []string{"n2", "n1", "n3"}, map[string]*k4allv1alpha1.NodeNetworkStatus{"n1": withBridge, "n2": withBridge, "n3": bare}
}

// A test of a network: on the nodes' own interfaces when the network gives
// them addresses, else on temporary ports of its bridge.
func TestPlanNetworkTest_OfANetwork(t *testing.T) {
	nodes, inventories := testPlanNodes()
	// A network with node addresses: the nodes' own interfaces, with the
	// address the node reports.
	network := testNetwork("stor7", "brlab", 7, staticAccess("n1", "192.168.7.11/24", "n2", "192.168.7.12/24"))
	onNetwork := &k4allv1alpha1.NetworkTest{ObjectMeta: metav1.ObjectMeta{Name: "t", UID: "uid-1"},
		Spec: k4allv1alpha1.NetworkTestSpec{Network: "stor7"}}
	plan, err := planNetworkTest(onNetwork, &network, nodes, inventories)
	if err != nil || len(plan.parts) != 2 || plan.parts[0].mode != testModeExisting || plan.parts[0].iface != "stor7" ||
		plan.parts[0].address.String() != "192.168.7.50/24" || plan.what != "the network stor7" {
		t.Errorf("plan %+v, %v", plan, err)
	}

	// A network without node addresses: temporary ports on its bridge.
	network.Spec.NodeAccess = nil
	plan, err = planNetworkTest(onNetwork, &network, nodes, inventories)
	if err != nil || plan.parts[0].mode != testModeOVS || plan.parts[0].bridge != "brlab" || plan.parts[0].vlan != 7 {
		t.Errorf("plan %+v, %v", plan, err)
	}
}

// What cannot run says why; a single node with a target is a test.
func TestPlanNetworkTest_WhatCannotRun(t *testing.T) {
	nodes, inventories := testPlanNodes()
	onNetwork := &k4allv1alpha1.NetworkTest{ObjectMeta: metav1.ObjectMeta{Name: "t", UID: "uid-1"},
		Spec: k4allv1alpha1.NetworkTestSpec{Network: "stor7"}}
	// What cannot run says why.
	for name, tt := range map[string]struct {
		test    *k4allv1alpha1.NetworkTest
		network *k4allv1alpha1.ClusterNetwork
		want    string
	}{
		"one node, no target":         {test: testProbe(k4allv1alpha1.NetworkTestProbe{Bridge: "brlab"}, "n1"), want: "nothing to ping: only the node n1"},
		"no node":                     {test: testProbe(k4allv1alpha1.NetworkTestProbe{Bridge: "brlab"}, "n3"), want: "no node can take part: n3: it has no OVS bridge brlab"},
		"an unknown network":          {test: onNetwork, want: "the network stor7 does not exist"},
		"an interface without a VLAN": {test: testProbe(k4allv1alpha1.NetworkTestProbe{Interface: "ens19"}), want: "needs a vlan"},
		"a bridge that is no name":    {test: testProbe(k4allv1alpha1.NetworkTestProbe{Bridge: "br;id"}), want: "is not an interface name"},
	} {
		if _, err := planNetworkTest(tt.test, tt.network, nodes, inventories); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v, want %q", name, err, tt.want)
		}
	}
	// A single node with a target is a test.
	single := testProbe(k4allv1alpha1.NetworkTestProbe{Bridge: "brlab"}, "n1")
	single.Spec.Targets = []string{"192.168.7.1"}
	if plan, err := planNetworkTest(single, nil, nodes, inventories); err != nil || len(plan.parts[0].targets) != 1 || len(plan.parts[0].peers) != 0 {
		t.Errorf("a single node with a target: %+v, %v", plan, err)
	}
}

// A probe's address must not take one that is in use: a node's own, or a
// node's gateway. A free address in the node's own subnet is fine (the lab
// case: the untagged LAN through a new bridge, toward its gateway): the
// script adds it without a prefix route, and the node's routes stay.
func TestPlanNetworkTest_ProbeAddresses(t *testing.T) {
	lan := &k4allv1alpha1.NodeNetworkStatus{
		Interfaces: []k4allv1alpha1.NodeInterface{{Name: "ovs-bridge", Type: "ovs-bridge"},
			{Name: "ovs-bridge", Type: "ovs-interface", Addresses: []string{"192.168.6.200/24"}},
			{Name: "brnew", Type: "ovs-bridge"}},
		DefaultRouteInterface: "ovs-bridge", DefaultGateway: "192.168.6.1"}
	other := &k4allv1alpha1.NodeNetworkStatus{
		Interfaces: []k4allv1alpha1.NodeInterface{{Name: "brnew", Type: "ovs-bridge"},
			{Name: "ens18", Type: "ethernet", Addresses: []string{"192.168.6.201/24"}}},
		DefaultGateway: "192.168.6.254"}
	inventories := map[string]*k4allv1alpha1.NodeNetworkStatus{"n1": lan, "n2": other}
	probe := func(addresses ...string) *k4allv1alpha1.NetworkTest {
		p := k4allv1alpha1.NetworkTestProbe{Bridge: "brnew"}
		for i := 0; i+1 < len(addresses); i += 2 {
			p.Addresses = append(p.Addresses, k4allv1alpha1.NetworkNodeAddress{Node: addresses[i], Address: addresses[i+1]})
		}
		return &k4allv1alpha1.NetworkTest{ObjectMeta: metav1.ObjectMeta{Name: "t", UID: "uid-1"},
			Spec: k4allv1alpha1.NetworkTestSpec{Probe: &p, Nodes: []string{"n1"}, Targets: []string{"192.168.6.1"}}}
	}

	plan, err := planNetworkTest(probe("n1", "192.168.6.204/24"), nil, []string{"n1", "n2"}, inventories)
	if err != nil || len(plan.parts) != 1 || plan.parts[0].address.String() != "192.168.6.204/24" {
		t.Fatalf("the lab's probe of its own LAN: %+v, %v", plan, err)
	}
	for name, tt := range map[string]struct {
		test *k4allv1alpha1.NetworkTest
		want string
	}{
		"the node's own address": {test: probe("n1", "192.168.6.200/24"),
			want: "the probe address 192.168.6.200 of node n1 is the address of node n1's interface ovs-bridge"},
		"another node's address": {test: probe("n1", "192.168.6.201/24"),
			want: "the probe address 192.168.6.201 of node n1 is the address of node n2's interface ens18"},
		"the gateway": {test: probe("n1", "192.168.6.1/24"),
			want: "the probe address 192.168.6.1 of node n1 is the default gateway of node n1"},
		"another node's gateway": {test: probe("n1", "192.168.6.254/24"),
			want: "the probe address 192.168.6.254 of node n1 is the default gateway of node n2"},
	} {
		if _, err := planNetworkTest(tt.test, nil, []string{"n1", "n2"}, inventories); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v, want %q", name, err, tt.want)
		}
	}
	two := probe("n1", "192.168.6.204/24", "n2", "192.168.6.204/24")
	two.Spec.Nodes = nil
	if _, err := planNetworkTest(two, nil, []string{"n1", "n2"}, inventories); err == nil ||
		!strings.Contains(err.Error(), "the probe gives 192.168.6.204 to both node n1 and node n2") {
		t.Errorf("one address for two nodes: %v", err)
	}
}

// The script gives its interface the address without a prefix route: a
// probe in the node's own subnet leaves the node's routes as they are, and
// every ping is bound to the interface. The only routes are to the test's
// own addresses on the other nodes.
func TestNetworkTestScript_AddsNoPrefixRoute(t *testing.T) {
	script := scriptOf(t, ovsPart())
	if !strings.Contains(script, `ip addr add "$ADDR" dev "$IF" noprefixroute`) {
		t.Error("the address comes with a prefix route")
	}
	for _, line := range strings.Split(script, "\n") {
		if strings.Contains(line, "ping -") && !strings.Contains(line, `-I "$IF"`) {
			t.Errorf("a ping that is not bound to the interface: %s", strings.TrimSpace(line))
		}
		if strings.Contains(line, "route add") && !strings.Contains(line, `route add "$host" dev "$IF"`) {
			t.Errorf("a route to more than a test's address: %s", strings.TrimSpace(line))
		}
	}
}

// Two nodes on one wire, whose default routes go elsewhere, reach each other
// in a probe's test, and have the routes they had once their pods end. With
// real network namespaces: it needs root.
func TestNetworkTestScript_OnTwoNodes(t *testing.T) {
	for _, tool := range []string{"ip", "ping", "arping"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s here", tool)
		}
	}
	names := []string{fmt.Sprintf("k4anta%d", os.Getpid()), fmt.Sprintf("k4antb%d", os.Getpid())}
	ip := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("ip", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("ip %s: %v: %s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	for _, ns := range names {
		if out, err := exec.Command("ip", "netns", "add", ns).CombinedOutput(); err != nil {
			t.Skipf("no network namespaces here: %v: %s", err, out)
		}
		t.Cleanup(func() { _ = exec.Command("ip", "netns", "del", ns).Run() })
	}
	ip("-n", names[0], "link", "add", "wire", "type", "veth", "peer", "name", "wire", "netns", names[1])
	addresses := []string{"169.254.77.1", "169.254.77.2"}
	before := make([]string, len(names))
	for i, ns := range names {
		ip("-n", ns, "link", "set", "wire", "up")
		// The node's own network, with the probed subnet on it.
		ip("-n", ns, "link", "add", "main", "type", "dummy")
		ip("-n", ns, "link", "set", "main", "up")
		ip("-n", ns, "addr", "add", fmt.Sprintf("169.254.77.1%d/24", i), "dev", "main")
		ip("-n", ns, "route", "add", "default", "via", "169.254.77.254")
		before[i] = ip("-n", ns, "-4", "route", "show", "table", "all")
	}
	outs := make([]bytes.Buffer, len(names))
	cmds := make([]*exec.Cmd, len(names))
	for i, ns := range names {
		p := testNodeParams{node: ns, mode: testModeVLAN, parent: "wire", vlan: 7, iface: "k4tab12cd34",
			address: netip.MustParsePrefix(addresses[i] + "/24"), peers: map[string]netip.Addr{names[1-i]: netip.MustParseAddr(addresses[1-i])}}
		cmds[i] = exec.Command("ip", "netns", "exec", ns, "sh", "-c",
			strings.Replace(scriptOf(t, p), fmt.Sprintf("WAIT=%d\n", networkTestWait), "WAIT=5\n", 1))
		cmds[i].Stdout = &outs[i]
		// Not its children's: the script leaves a sleep behind.
		cmds[i].WaitDelay = time.Second
		cmds[i].SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmds[i].Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = syscall.Kill(-cmds[i].Process.Pid, syscall.SIGKILL) })
	}
	time.Sleep(20 * time.Second)
	for i, cmd := range cmds {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		_ = cmd.Wait()
		raw, ok := runnerResult(outs[i].String())
		if !ok {
			t.Fatalf("%s has no result: %q", names[i], outs[i].String())
		}
		report, results, err := parseTestReport(raw, 0)
		if err != nil || report.Error != "" || len(results) != 1 || !results[0].Reachable {
			t.Errorf("%s: %+v, %+v, %v", names[i], report, results, err)
		}
		if after := ip("-n", names[i], "-4", "route", "show", "table", "all"); after != before[i] {
			t.Errorf("the routes of %s: %s; before: %s", names[i], after, before[i])
		}
	}
}
