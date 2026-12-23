package controller

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// A NetworkTest on a node is one shell script, run with the node's own
// tools (ip, ping, arping, ovs-vsctl: what a k4all node has): it gives the
// node a temporary interface, or uses the one the node has on the network,
// pings the other nodes and the targets, and prints one JSON document.

// How a node takes part in a test.
const (
	// testModeOVS: a temporary internal port on an OVS bridge.
	testModeOVS = "ovs"
	// testModeVLAN: a temporary VLAN interface on a NIC or a bond.
	testModeVLAN = "vlan"
	// testModeExisting: the interface the node has on the network.
	testModeExisting = "existing"
)

const (
	// networkTestWait is how long a node waits for the others to answer a
	// first ping, in seconds: their pods start at different times.
	networkTestWait = 60
	// networkTestHold is how long a node keeps its interface after its own
	// pings, in seconds, so that a slower node can still ping it. The
	// operator ends the pods earlier, once every node has its result.
	networkTestHold = 150
	// networkTestPings is the number of pings a result is made of.
	networkTestPings = 5
	// networkTestSubnet is the link-local subnet of the temporary
	// addresses: 169.254.77.<n>/24.
	networkTestSubnet = "169.254.77."
)

// testNodeParams is a node's part in a test.
type testNodeParams struct {
	node string
	mode string
	// bridge (ovs) or parent (vlan) is where the temporary interface goes.
	bridge, parent string
	// vlan is the VLAN; 0 for untagged.
	vlan int32
	// iface is the temporary interface's name, or the existing one's.
	iface string
	// address is the node's address on the tested network, with its prefix.
	address netip.Prefix
	// peers are the other nodes, by name; targets the other addresses.
	peers   map[string]netip.Addr
	targets []netip.Addr
	// mtu is the packet size to check; 0 for none.
	mtu int32
}

// interfaceNamePattern is what a Linux interface name may be made of, as
// far as a test takes it.
var interfaceNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,14}$`)

// networkTestInterface is the name of a test's temporary interfaces, the
// same on every node: k4t and a part of the test's UID.
func networkTestInterface(uid string) string {
	return networkTestInterfacePrefix + hashHex([]byte(uid), 8)
}

// networkTestScript is the script of a node's part in a test. Every value
// that reaches it was parsed first: names by their pattern, addresses and
// numbers by their type.
func networkTestScript(p testNodeParams) (string, error) {
	for _, name := range []string{p.iface, p.bridge, p.parent} {
		if name != "" && !interfaceNamePattern.MatchString(name) {
			return "", fmt.Errorf("%q is not an interface name", name)
		}
	}
	if !nodeNamePattern.MatchString(p.node) {
		return "", fmt.Errorf("%q is not a node name", p.node)
	}
	var peers []string
	for _, name := range sortedKeys(p.peers) {
		if !nodeNamePattern.MatchString(name) {
			return "", fmt.Errorf("%q is not a node name", name)
		}
		peers = append(peers, name+"="+p.peers[name].String())
	}
	targets := make([]string, 0, len(p.targets))
	for _, t := range p.targets {
		targets = append(targets, t.String())
	}
	vlan, mtu := "", ""
	if p.vlan > 0 {
		vlan = fmt.Sprint(p.vlan)
	}
	if p.mtu > 0 {
		mtu = fmt.Sprint(p.mtu)
	}
	vars := []string{
		"NODE=" + shQuote(p.node),
		"MODE=" + shQuote(p.mode),
		"BRIDGE=" + shQuote(p.bridge),
		"PARENT=" + shQuote(p.parent),
		"VLAN=" + shQuote(vlan),
		"IF=" + shQuote(p.iface),
		"ADDR=" + shQuote(p.address.String()),
		"IP=" + shQuote(p.address.Addr().String()),
		"MTU=" + shQuote(mtu),
		"PEERS=" + shQuote(strings.Join(peers, " ")),
		"TARGETS=" + shQuote(strings.Join(targets, " ")),
		fmt.Sprintf("WAIT=%d", networkTestWait),
		fmt.Sprintf("HOLD=%d", networkTestHold),
		fmt.Sprintf("COUNT=%d", networkTestPings),
		"PREFIX=" + shQuote(networkTestInterfacePrefix),
		"MARK=" + shQuote(strings.TrimSpace(runnerResultMarker)),
	}
	return strings.Join(vars, "\n") + "\n" + networkTestBody, nil
}

// networkTestBody is the script after its variables. POSIX sh: it runs
// under the node's /bin/sh.
const networkTestBody = `set -u
export LC_ALL=C
made=0

clean() { printf '%s' "$1" | tr -d '"\\' | tr '\n\t' '  ' | cut -c 1-300; }

fail() {
	printf '%s {"node":"%s","interface":"%s","address":"%s","error":"%s","results":[]}\n' \
		"$MARK" "$NODE" "$IF" "$ADDR" "$(clean "$1")"
	exit 0
}

# Whatever happens, the node is left as it was.
cleanup() {
	if [ "$made" = 1 ]; then
		case "$MODE" in
		ovs) ovs-vsctl --if-exists del-port "$BRIDGE" "$IF" >/dev/null 2>&1 ;;
		vlan) ip link del "$IF" >/dev/null 2>&1 ;;
		esac
		made=0
	fi
}
trap cleanup EXIT
trap 'cleanup; exit 143' TERM INT HUP

tools="ip ping arping"
[ "$MODE" = ovs ] && tools="$tools ovs-vsctl"
for tool in $tools; do
	command -v "$tool" >/dev/null 2>&1 || fail "the node has no $tool command"
done

# What an earlier test left behind, had its pod been killed: one test runs
# at a time, so every interface with the tests' prefix is a leftover.
if command -v ovs-vsctl >/dev/null 2>&1; then
	for br in $(ovs-vsctl list-br 2>/dev/null); do
		for port in $(ovs-vsctl list-ports "$br" 2>/dev/null); do
			case "$port" in "$PREFIX"*) ovs-vsctl --if-exists del-port "$br" "$port" >/dev/null 2>&1 ;; esac
		done
	done
fi
for link in $(ip -o link show 2>/dev/null | sed -n 's/^[0-9]*: \([^:@]*\).*/\1/p'); do
	case "$link" in "$PREFIX"*) ip link del "$link" >/dev/null 2>&1 ;; esac
done

case "$MODE" in
ovs)
	ovs-vsctl br-exists "$BRIDGE" 2>/dev/null || fail "the node has no OVS bridge $BRIDGE"
	set -- --may-exist add-port "$BRIDGE" "$IF"
	[ -n "$VLAN" ] && set -- "$@" "tag=$VLAN"
	set -- "$@" -- set interface "$IF" type=internal
	[ -n "$MTU" ] && set -- "$@" "mtu_request=$MTU"
	out=$(ovs-vsctl "$@" 2>&1) || fail "cannot add a port to the bridge $BRIDGE: $out"
	made=1
	;;
vlan)
	ip link show "$PARENT" >/dev/null 2>&1 || fail "the node has no interface $PARENT"
	out=$(ip link add link "$PARENT" name "$IF" type vlan id "$VLAN" 2>&1) ||
		fail "cannot make a VLAN $VLAN interface on $PARENT: $out"
	made=1
	# A parent with a smaller MTU refuses: the MTU check then says so.
	[ -n "$MTU" ] && ip link set "$IF" mtu "$MTU" >/dev/null 2>&1
	;;
existing)
	ip link show "$IF" >/dev/null 2>&1 || fail "the node has no interface $IF"
	;;
esac

if [ "$made" = 1 ]; then
	out=$(ip link set "$IF" up 2>&1) || fail "cannot bring $IF up: $out"
	# Somebody on the network has the address already?
	case "$IP" in
	*:*) ;;
	*)
		taken=$(arping -D -c 2 -w 3 -I "$IF" "$IP" 2>/dev/null | sed -n 's/.*\[\([0-9A-Fa-f:]*\)\].*/\1/p' | head -n 1)
		[ -n "$taken" ] && fail "the address $IP is in use on this network already, by $taken"
		;;
	esac
	# No prefix route: a test address in the node's own subnet must not take
	# the node's route to it. The pings are bound to the interface, and find
	# the address on its link; loose reverse-path filtering lets the answers
	# in. The node's own answers to the other nodes' pings are bound to
	# nothing: a route to each of these addresses alone, which are the
	# test's too, sends them back through the interface, and goes with it.
	out=$(ip addr add "$ADDR" dev "$IF" noprefixroute 2>&1) || fail "cannot give $IF the address $ADDR: $out"
	case "$IP" in *:*) ;; *) echo 2 >"/proc/sys/net/ipv4/conf/$IF/rp_filter" 2>/dev/null ;; esac
	for peer in $PEERS; do
		peer="${peer#*=}"
		case "$peer" in *:*) family=-6 host="$peer/128" ;; *) family=-4 host="$peer/32" ;; esac
		[ -z "$(ip "$family" route show exact "$host" 2>/dev/null)" ] ||
			fail "the node has a route to $peer already: the test would take it over"
		out=$(ip "$family" route add "$host" dev "$IF" 2>&1) || fail "cannot route $peer through $IF: $out"
	done
fi

# The other nodes start at different times: wait for each to answer once.
start=$(date +%s)
pending="$PEERS"
while [ -n "$pending" ]; do
	next=""
	for peer in $pending; do
		ping -c 1 -W 1 -I "$IF" "${peer#*=}" >/dev/null 2>&1 || next="$next $peer"
	done
	pending="${next# }"
	[ -z "$pending" ] && break
	[ $(($(date +%s) - start)) -ge "$WAIT" ] && break
	sleep 2
done

results=""
ping_one() {
	kind="$1" name="$2" ip="$3"
	reach=false rtt="" mac="" macs=0 mtu=""
	out=$(ping -c "$COUNT" -i 0.2 -W 1 -I "$IF" "$ip" 2>&1)
	loss=$(printf '%s\n' "$out" | sed -n 's/.* \([0-9][0-9.]*\)% packet loss.*/\1/p' | head -n 1)
	loss="${loss%%.*}"
	case "$loss" in '' | *[!0-9]*) loss=100 ;; esac
	[ "$loss" -lt 100 ] && reach=true
	rtt=$(printf '%s\n' "$out" | sed -n 's|^rtt [^=]*= [0-9.]*/\([0-9.]*\)/.*|\1|p' | head -n 1)
	case "$ip" in
	*:*) size=48 ;;
	*)
		size=28
		# Every device that answers ARP for the address: two is a conflict;
		# one that answers ARP and no ping is there, and drops pings.
		list=$(arping -b -c 3 -w 4 -I "$IF" "$ip" 2>/dev/null | sed -n 's/.*\[\([0-9A-Fa-f:]*\)\].*/\1/p' | tr 'a-f' 'A-F' | sort -u)
		mac=$(printf '%s\n' "$list" | head -n 1)
		macs=$(printf '%s\n' "$list" | grep -c .)
		;;
	esac
	if [ -n "$MTU" ] && [ "$reach" = true ]; then
		# A packet of the whole MTU that must not be split.
		if ping -M do -s "$((MTU - size))" -c 2 -W 1 -I "$IF" "$ip" >/dev/null 2>&1; then mtu=true; else mtu=false; fi
	fi
	results="$results${results:+,}{\"to\":\"$name\",\"kind\":\"$kind\",\"address\":\"$ip\",\"reachable\":$reach,\"loss\":$loss,\"rtt\":\"$(clean "$rtt")\",\"mac\":\"$(clean "$mac")\",\"macs\":$macs,\"mtu\":\"$mtu\"}"
}
for peer in $PEERS; do ping_one node "${peer%%=*}" "${peer#*=}"; done
for target in $TARGETS; do ping_one target "$target" "$target"; done

printf '%s {"node":"%s","interface":"%s","address":"%s","error":"","results":[%s]}\n' \
	"$MARK" "$NODE" "$IF" "$ADDR" "$results"

# A node that started later may still be pinging this one: the interface
# stays until the operator ends the pod, or for a while.
if [ -n "$PEERS" ]; then
	sleep "$HOLD" &
	wait $!
fi
exit 0
`

// testNodeReport is the JSON a node's script prints.
type testNodeReport struct {
	Node      string `json:"node"`
	Interface string `json:"interface"`
	Address   string `json:"address"`
	Error     string `json:"error"`
	Results   []struct {
		To        string `json:"to"`
		Kind      string `json:"kind"`
		Address   string `json:"address"`
		Reachable bool   `json:"reachable"`
		Loss      int32  `json:"loss"`
		RTT       string `json:"rtt"`
		MAC       string `json:"mac"`
		MACs      int    `json:"macs"`
		MTU       string `json:"mtu"`
	} `json:"results"`
}

// parseTestReport reads a node's report into the test's results, with a
// sentence for each ping that did not go well. mtu is the packet size
// the test checked, 0 for none.
// resultKindNode is the kind of a result between two nodes.
const resultKindNode = "node"

func parseTestReport(raw string, mtu int32) (testNodeReport, []k4allv1alpha1.NetworkTestResult, error) {
	var report testNodeReport
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		return report, nil, fmt.Errorf("the node's result is not readable: %w", err)
	}
	results := make([]k4allv1alpha1.NetworkTestResult, 0, len(report.Results))
	for _, r := range report.Results {
		loss := r.Loss
		out := k4allv1alpha1.NetworkTestResult{From: report.Node, To: r.To, Kind: r.Kind, Address: r.Address,
			Reachable: r.Reachable, LossPercent: &loss, MAC: r.MAC}
		if out.Kind != "target" {
			out.Kind = resultKindNode
		}
		if r.RTT != "" {
			out.RTT = r.RTT + " ms"
		}
		var notes []string
		switch {
		case !r.Reachable && r.MAC != "":
			notes = append(notes, "it answers ARP but no ping: it is on the network, and drops pings (a firewall?)")
		case !r.Reachable:
			notes = append(notes, "no answer")
		case loss > 0:
			notes = append(notes, fmt.Sprintf("%d%% of the pings were lost", loss))
		}
		if r.MACs > 1 {
			notes = append(notes, fmt.Sprintf("%d devices answer ARP for %s: an address conflict", r.MACs, r.Address))
		}
		switch r.MTU {
		case "true", "false":
			ok, _ := strconv.ParseBool(r.MTU)
			out.MTUOK = &ok
			if !ok {
				notes = append(notes, fmt.Sprintf("packets of %d bytes do not pass whole", mtu))
			}
		}
		out.Message = strings.Join(notes, "; ")
		results = append(results, out)
	}
	return report, results, nil
}

// testProblem tells whether a ping's result is one: no answer, lost
// pings, an address conflict or a packet size that does not pass.
func testProblem(r k4allv1alpha1.NetworkTestResult) bool { return r.Message != "" }

// summarizeNetworkTest is a finished test's phase and its message, for a
// reader who does not look at the results: "3 of 3 nodes reach each other
// on VLAN 7 of the bridge brlab; 192.168.7.1 does not answer". what names
// the tested network; nodes are all the test's nodes, results every ping.
func summarizeNetworkTest(what string, nodes []k4allv1alpha1.NetworkTestNode, results []k4allv1alpha1.NetworkTestResult) (phase, message string) {
	took := map[string]bool{}
	var out []string
	for _, n := range nodes {
		if n.Message == "" {
			took[n.Name] = true
		}
	}
	bad := map[string]bool{}
	var pairs, targets, other []string
	reported := map[string]bool{}
	seenTarget := map[string]bool{}
	answers := map[string]bool{}
	for _, r := range results {
		reported[r.From] = true
		if r.Kind == "target" {
			if !seenTarget[r.To] {
				seenTarget[r.To] = true
				answers[r.To] = true
			}
			answers[r.To] = answers[r.To] && r.Reachable
		}
		if !testProblem(r) {
			continue
		}
		switch {
		case r.Kind == resultKindNode && !r.Reachable:
			bad[r.From], bad[r.To] = true, true
			pairs = append(pairs, fmt.Sprintf("%s does not reach %s", r.From, r.To))
		case r.Kind == resultKindNode:
			other = append(other, fmt.Sprintf("%s to %s: %s", r.From, r.To, r.Message))
		case r.Reachable:
			other = append(other, fmt.Sprintf("%s to %s: %s", r.From, r.To, r.Message))
		}
	}
	for _, t := range sortedKeys(seenTarget) {
		if answers[t] {
			targets = append(targets, t+" answers")
		} else {
			targets = append(targets, t+" does not answer")
		}
	}
	failed := len(pairs) > 0 || len(other) > 0
	for _, ok := range answers {
		failed = failed || !ok
	}
	good := 0
	for name := range took {
		if !reported[name] {
			bad[name] = true
		}
		if !bad[name] {
			good++
		}
	}
	if len(took) > 1 {
		out = append(out, fmt.Sprintf("%d of %d nodes reach each other on %s", good, len(took), what))
	} else {
		out = append(out, fmt.Sprintf("one node on %s", what))
	}
	out = append(out, cut(pairs, 3)...)
	out = append(out, targets...)
	out = append(out, cut(other, 3)...)
	for _, n := range nodes {
		switch {
		case n.Message != "":
			failed = true
			out = append(out, fmt.Sprintf("%s did not take part: %s", n.Name, n.Message))
		case !reported[n.Name]:
			failed = true
		}
	}
	if failed {
		return k4allv1alpha1.NetworkTestFailed, strings.Join(out, "; ")
	}
	return k4allv1alpha1.NetworkTestSucceeded, strings.Join(out, "; ")
}

// cut keeps the first n of a list, and says how many more there are.
func cut(list []string, n int) []string {
	if len(list) <= n {
		return list
	}
	return append(append([]string(nil), list[:n]...), fmt.Sprintf("and %d more", len(list)-n))
}

// testPlan is who takes part in a test, and how.
type testPlan struct {
	// what names the tested network in the summary.
	what string
	// nodes are the test's status.nodes: those that take part, and those
	// that cannot, with why.
	nodes []k4allv1alpha1.NetworkTestNode
	// parts are the scripts' parameters of those that take part.
	parts []testNodeParams
}

// planNetworkTest decides who takes part in a test and how. network is the
// tested ClusterNetwork (nil with a probe, or when it does not exist),
// nodes the cluster's node names, inventories each node's status.network
// (nil when unknown). An error: the test cannot run at all.
func planNetworkTest(test *k4allv1alpha1.NetworkTest, network *k4allv1alpha1.ClusterNetwork, nodes []string,
	inventories map[string]*k4allv1alpha1.NodeNetworkStatus) (testPlan, error) {
	plan := testPlan{}
	tested, err := testedNetwork(test, network)
	if err != nil {
		return plan, err
	}
	plan.what = tested.what
	wanted := slices.Clone(nodes)
	if len(test.Spec.Nodes) > 0 {
		wanted = slices.Clone(test.Spec.Nodes)
	}
	sort.Strings(wanted)
	for _, node := range wanted {
		if !slices.Contains(nodes, node) {
			plan.nodes = append(plan.nodes, k4allv1alpha1.NetworkTestNode{Name: node, Message: "the cluster has no such node"})
			continue
		}
		part, why := tested.part(node, inventories[node])
		if why != "" {
			plan.nodes = append(plan.nodes, k4allv1alpha1.NetworkTestNode{Name: node, Message: why})
			continue
		}
		plan.parts = append(plan.parts, part)
	}
	if !tested.fixed {
		if len(plan.parts) > 250 {
			return plan, fmt.Errorf("%d nodes are more than the test's temporary addresses: name some in spec.nodes", len(plan.parts))
		}
		for i := range plan.parts {
			plan.parts[i].address = netip.MustParsePrefix(fmt.Sprintf("%s%d/24", networkTestSubnet, i+1))
		}
	}
	for i := range plan.parts {
		part := &plan.parts[i]
		part.peers = map[string]netip.Addr{}
		for _, other := range plan.parts {
			if other.node != part.node {
				part.peers[other.node] = other.address.Addr()
			}
		}
		plan.nodes = append(plan.nodes, k4allv1alpha1.NetworkTestNode{Name: part.node, Interface: part.iface, Address: part.address.String()})
	}
	sort.Slice(plan.nodes, func(a, b int) bool { return plan.nodes[a].Name < plan.nodes[b].Name })
	if test.Spec.Probe != nil && tested.fixed {
		if err := probeAddressesInUse(plan.parts, inventories); err != nil {
			return plan, err
		}
	}
	switch {
	case len(plan.parts) == 0:
		why := "no node can take part"
		if len(plan.nodes) > 0 {
			why += ": " + plan.nodes[0].Name + ": " + plan.nodes[0].Message
		}
		return plan, fmt.Errorf("%s", why)
	case len(plan.parts) == 1 && len(tested.base.targets) == 0:
		return plan, fmt.Errorf("nothing to ping: only the node %s takes part, and the test has no targets", plan.parts[0].node)
	}
	return plan, nil
}

// tested is what a test tests, the same on every node.
type tested struct {
	// base are the scripts' parameters but the node's own.
	base testNodeParams
	// what names the tested network in the summary.
	what string
	// given are the addresses the spec gives the nodes; fixed is false when
	// the test picks link-local ones.
	given map[string]string
	fixed bool
}

// vlanText names a VLAN in a test's summary.
func vlanText(vlan int32) string {
	if vlan > 0 {
		return fmt.Sprintf("VLAN %d", vlan)
	}
	return "the untagged network"
}

// testedNetwork is what a test tests: a probe, or the network (nil when it
// does not exist).
func testedNetwork(test *k4allv1alpha1.NetworkTest, network *k4allv1alpha1.ClusterNetwork) (tested, error) {
	t := tested{base: testNodeParams{iface: networkTestInterface(string(test.UID))}, given: map[string]string{}}
	if test.Spec.MTU != nil {
		t.base.mtu = *test.Spec.MTU
	}
	for _, target := range test.Spec.Targets {
		addr, err := netip.ParseAddr(target)
		if err != nil {
			return t, fmt.Errorf("the target %q is not an address", target)
		}
		t.base.targets = append(t.base.targets, addr)
	}
	switch probe := test.Spec.Probe; {
	case probe != nil:
		if probe.VLAN != nil {
			t.base.vlan = *probe.VLAN
		}
		for _, a := range probe.Addresses {
			t.given[a.Node], t.fixed = a.Address, true
		}
		if probe.Bridge != "" {
			t.base.mode, t.base.bridge = testModeOVS, probe.Bridge
			t.what = fmt.Sprintf("%s of the bridge %s", vlanText(t.base.vlan), probe.Bridge)
		} else {
			if t.base.vlan == 0 {
				return t, fmt.Errorf("a probe on an interface needs a vlan: untagged tests go through a bridge")
			}
			t.base.mode, t.base.parent = testModeVLAN, probe.Interface
			t.what = fmt.Sprintf("VLAN %d on %s", t.base.vlan, probe.Interface)
		}
	case network == nil:
		return t, fmt.Errorf("the network %s does not exist", test.Spec.Network)
	case network.Spec.NodeAccess != nil:
		t.base.mode, t.base.iface, t.fixed = testModeExisting, networkInterfaceName(network.Name), true
		t.what = "the network " + network.Name
		for _, a := range network.Spec.NodeAccess.Addresses {
			t.given[a.Node] = a.Address
		}
	default:
		t.base.mode, t.base.bridge = testModeOVS, network.Spec.Bridge
		if network.Spec.VLAN != nil {
			t.base.vlan = *network.Spec.VLAN
		}
		t.what = fmt.Sprintf("the network %s (%s of the bridge %s)", network.Name, vlanText(t.base.vlan), t.base.bridge)
	}
	for _, name := range []string{t.base.bridge, t.base.parent, t.base.iface} {
		if name != "" && !interfaceNamePattern.MatchString(name) {
			return t, fmt.Errorf("%q is not an interface name", name)
		}
	}
	return t, nil
}

// part is a node's part in the test, from its inventory (nil when
// unknown); why says why the node cannot take part.
func (t tested) part(node string, inventory *k4allv1alpha1.NodeNetworkStatus) (part testNodeParams, why string) {
	part = t.base
	part.node = node
	var address string
	switch {
	case t.base.mode == testModeExisting:
		// The node's own interface on the network, with the address it has
		// (DHCP) or should have (static).
		address = t.given[node]
		if found := inventoryInterface(inventory, t.base.iface, nmstateOVSInterface); found != nil && len(found.Addresses) > 0 {
			address = found.Addresses[0]
		} else if inventory != nil && found == nil {
			return part, fmt.Sprintf("it has no interface %s on the network", t.base.iface)
		}
		if address == "" {
			return part, "it has no address on the network"
		}
	case t.base.mode == testModeOVS && inventory != nil && inventoryInterface(inventory, t.base.bridge, nmstateOVSBridge) == nil:
		return part, fmt.Sprintf("it has no OVS bridge %s", t.base.bridge)
	case t.fixed:
		if address = t.given[node]; address == "" {
			return part, "the probe gives it no address (probe.addresses)"
		}
	}
	if address != "" {
		prefix, err := netip.ParsePrefix(address)
		if err != nil {
			return part, fmt.Sprintf("%q is not an address with its prefix length, like 192.168.7.11/24", address)
		}
		part.address = prefix
	}
	return part, ""
}

// probeAddressesInUse refuses a probe that gives a node an address in use:
// a node's own, a node's default gateway, or the one it gives another node.
// The test would take it over while it runs. A free address in a node's
// own subnet is fine: the script adds it without a prefix route.
func probeAddressesInUse(parts []testNodeParams, inventories map[string]*k4allv1alpha1.NodeNetworkStatus) error {
	names := make([]string, 0, len(inventories))
	for name := range inventories {
		names = append(names, name)
	}
	sort.Strings(names)
	given := map[netip.Addr]string{}
	for _, part := range parts {
		addr := part.address.Addr()
		if other, taken := given[addr]; taken {
			return fmt.Errorf("the probe gives %s to both node %s and node %s: give each node its own address", addr, other, part.node)
		}
		given[addr] = part.node
		for _, name := range names {
			inventory := inventories[name]
			if inventory == nil {
				continue
			}
			if gw, err := netip.ParseAddr(inventory.DefaultGateway); err == nil && gw == addr {
				return fmt.Errorf("the probe address %s of node %s is the default gateway of node %s: "+
					"give the probe an address nobody has", addr, part.node, name)
			}
			for _, i := range inventory.Interfaces {
				for _, a := range i.Addresses {
					if p, err := netip.ParsePrefix(a); err == nil && p.Addr() == addr {
						return fmt.Errorf("the probe address %s of node %s is the address of node %s's interface %s: "+
							"give the probe an address nobody has", addr, part.node, name, i.Name)
					}
				}
			}
		}
	}
	return nil
}

// inventoryInterface is the interface name of type kind in a node's
// inventory; nil when it has none.
func inventoryInterface(inventory *k4allv1alpha1.NodeNetworkStatus, name, kind string) *k4allv1alpha1.NodeInterface {
	if inventory == nil {
		return nil
	}
	for i := range inventory.Interfaces {
		if inventory.Interfaces[i].Name == name && inventory.Interfaces[i].Type == kind {
			return &inventory.Interfaces[i]
		}
	}
	return nil
}
