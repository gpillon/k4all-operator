package controller

import (
	"encoding/json"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"

	"k8s.io/utils/ptr"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The pieces of the plan's tests: bridges, networks and a node's network.

// Names the tests' nodes use.
const (
	labBridge = "br0"
	labNIC    = "ens18"
	labZone   = "public"
	labNodeA  = "nt-a"
	labBond   = "bond-brlab"
	labBrlab  = "brlab"
)

func testBridge(name string, uplink *k4allv1alpha1.BridgeUplink) k4allv1alpha1.NetworkBridge {
	return k4allv1alpha1.NetworkBridge{ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: k4allv1alpha1.NetworkBridgeSpec{Uplink: uplink}}
}

func nics(names ...string) *k4allv1alpha1.BridgeUplink {
	return &k4allv1alpha1.BridgeUplink{Interfaces: names}
}

func testNetwork(name, bridge string, vlan int32, access *k4allv1alpha1.NetworkNodeAccess) k4allv1alpha1.ClusterNetwork {
	n := k4allv1alpha1.ClusterNetwork{ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: k4allv1alpha1.ClusterNetworkSpec{Bridge: bridge, NodeAccess: access}}
	if vlan > 0 {
		n.Spec.VLAN = &vlan
	}
	return n
}

// staticAccess gives nodes their addresses: node, address, node, address.
func staticAccess(pairs ...string) *k4allv1alpha1.NetworkNodeAccess {
	a := &k4allv1alpha1.NetworkNodeAccess{Mode: "Static"}
	for i := 0; i+1 < len(pairs); i += 2 {
		a.Addresses = append(a.Addresses, k4allv1alpha1.NetworkNodeAddress{Node: pairs[i], Address: pairs[i+1]})
	}
	return a
}

// plainNode is a node with the management NIC ens18 (static address, the
// default route, a configured route and DNS) and two free NICs.
func plainNode(extra ...interface{}) *networkState {
	ifaces := make([]interface{}, 0, 3+len(extra))
	ifaces = append(ifaces, ethernet("ens18", static4("192.0.2.10"), off), ethernet("ens19", off, off), ethernet("ens20", off, off))
	return &networkState{current: currentState(append(ifaces, extra...),
		[]interface{}{defaultRoute("ens18", "192.0.2.1")},
		[]interface{}{defaultRoute("ens18", "192.0.2.1")},
		map[string]interface{}{"server": []interface{}{"192.0.2.53"}})}
}

func planOne(t *testing.T, bridges []k4allv1alpha1.NetworkBridge, networks []k4allv1alpha1.ClusterNetwork,
	state *networkState, made ...string) *nodePlan {
	t.Helper()
	plan := planNetwork(bridges, networks, []planNode{{name: "n1", kind: "worker", state: state, made: made}})
	return plan.nodes["n1"]
}

// desiredIface is the interface name of type kind in a desiredState.
func desiredIface(t *testing.T, p *nodePlan, name, kind string) map[string]interface{} {
	t.Helper()
	list, _ := p.desired["interfaces"].([]interface{})
	for _, i := range list {
		iface := i.(map[string]interface{})
		if iface["name"] == name && iface["type"] == kind {
			return iface
		}
	}
	raw, _ := json.MarshalIndent(p.desired, "", " ")
	t.Fatalf("no %s %s in the desiredState:\n%s", kind, name, raw)
	return nil
}

// The shape nmstate was seen to apply on a real node: a bond of two NICs
// under an OVS bridge, and a network's internal port with its VLAN tag and
// its static address.
func TestPlan_BondBridgeAndTaggedPort(t *testing.T) {
	p := planOne(t,
		[]k4allv1alpha1.NetworkBridge{testBridge("brlab", nics("ens19", "ens20"))},
		[]k4allv1alpha1.ClusterNetwork{testNetwork("stor7", "brlab", 7, staticAccess("n1", "192.168.77.10/24"))},
		plainNode())

	bond := desiredIface(t, p, labBond, "bond")
	want := map[string]interface{}{"mode": "active-backup", "options": map[string]interface{}{"miimon": int64(100)},
		"port": []interface{}{"ens19", "ens20"}}
	if !reflect.DeepEqual(bond["link-aggregation"], want) {
		t.Errorf("bond = %v, want %v", bond["link-aggregation"], want)
	}
	br := desiredIface(t, p, "brlab", "ovs-bridge")
	wantBridge := map[string]interface{}{
		"options": map[string]interface{}{"stp": false},
		"port": []interface{}{
			map[string]interface{}{"name": labBond},
			map[string]interface{}{"name": "stor7", "vlan": map[string]interface{}{"mode": "access", "tag": int64(7)}},
		}}
	if !reflect.DeepEqual(br["bridge"], wantBridge) {
		t.Errorf("bridge = %v, want %v", br["bridge"], wantBridge)
	}
	port := desiredIface(t, p, "stor7", "ovs-interface")
	wantV4 := map[string]interface{}{"enabled": true, "dhcp": false,
		"address": []interface{}{map[string]interface{}{"ip": "192.168.77.10", "prefix-length": int64(24)}}}
	if !reflect.DeepEqual(port["ipv4"], wantV4) || !reflect.DeepEqual(port["ipv6"], off) {
		t.Errorf("port ip = %v / %v", port["ipv4"], port["ipv6"])
	}
	if _, has := p.desired["routes"]; has {
		t.Errorf("a network gives no route: %v", p.desired["routes"])
	}
	wantMade := []string{"bond/bond-brlab", "ovs-bridge/brlab", "ovs-interface/stor7"}
	if !reflect.DeepEqual(p.made, wantMade) {
		t.Errorf("made = %v, want %v", p.made, wantMade)
	}
	if on := p.bridges["brlab"]; on.phase != "" || on.bond != labBond || on.carries ||
		!reflect.DeepEqual(on.uplink, []string{"ens19", "ens20"}) {
		t.Errorf("bridge on node = %+v", on)
	}
}

// A DHCP network gives the node an address and nothing else: no default
// route, no DNS, no routes.
func TestPlan_DHCPPortTakesNoRouteAndNoDNS(t *testing.T) {
	p := planOne(t,
		[]k4allv1alpha1.NetworkBridge{testBridge("br1", nics("ens19"))},
		[]k4allv1alpha1.ClusterNetwork{testNetwork("lan", "br1", 0, &k4allv1alpha1.NetworkNodeAccess{Mode: "DHCP"})},
		plainNode())
	port := desiredIface(t, p, "lan", "ovs-interface")
	want := map[string]interface{}{"enabled": true, "dhcp": true, "auto-dns": false, "auto-gateway": false, "auto-routes": false}
	if !reflect.DeepEqual(port["ipv4"], want) {
		t.Errorf("ipv4 = %v, want %v", port["ipv4"], want)
	}
	br := desiredIface(t, p, "br1", "ovs-bridge")
	ports := br["bridge"].(map[string]interface{})["port"].([]interface{})
	if !reflect.DeepEqual(ports[1], map[string]interface{}{"name": "lan"}) {
		t.Errorf("an untagged port has no vlan: %v", ports[1])
	}
}

// defaultRoute: the bridge takes the default route's NIC, and its internal
// interface gets the NIC's MAC, addresses, routes and the node's DNS, as
// features.ovsBridge does.
func TestPlan_DefaultRouteMovesTheNodeAddressToTheBridge(t *testing.T) {
	p := planOne(t, []k4allv1alpha1.NetworkBridge{testBridge("br0", &k4allv1alpha1.BridgeUplink{DefaultRoute: true})}, nil, plainNode())
	nic := desiredIface(t, p, "ens18", "ethernet")
	if !reflect.DeepEqual(nic["ipv4"], off) {
		t.Errorf("the uplink keeps addresses: %v", nic["ipv4"])
	}
	internal := desiredIface(t, p, "br0", "ovs-interface")
	if internal["copy-mac-from"] != labNIC || !reflect.DeepEqual(internal["ipv4"], ipConfig(ethernet("ens18", static4("192.0.2.10"), off), "ipv4")) {
		t.Errorf("internal interface = %v", internal)
	}
	routes := p.desired["routes"].(map[string]interface{})["config"].([]interface{})
	if len(routes) != 1 || routes[0].(map[string]interface{})["next-hop-interface"] != labBridge {
		t.Errorf("routes = %v", routes)
	}
	if p.desired["dns-resolver"] == nil {
		t.Error("the node's DNS is not kept")
	}
	if on := p.bridges[labBridge]; !on.carries || !reflect.DeepEqual(on.uplink, []string{"ens18"}) {
		t.Errorf("bridge on node = %+v", on)
	}
}

// carryingNode is plainNode after br0 took ens18: the addresses are on the
// bridge's internal interface, the default route goes through it.
func carryingNode() *networkState {
	nic := ethernet("ens18", off, off)
	nic["controller"] = "br0"
	internal := ovsInternal("br0", "up", static4("192.0.2.10"))
	internal["mac-address"] = "52:54:00:00:00:01"
	ifaces := []interface{}{nic, ethernet("ens19", off, off), ovsBridgeIface("br0", "up", "ens18", "br0"), internal}
	return &networkState{current: currentState(ifaces,
		[]interface{}{defaultRoute("br0", "192.0.2.1")},
		[]interface{}{defaultRoute("br0", "192.0.2.1")},
		map[string]interface{}{"server": []interface{}{"192.0.2.53"}})}
}

// Once the bridge has the node's address, the plan is the same: the same
// hash (nothing is applied again), the same uplink, and a later NNCP keeps
// the addresses and the MAC where they are.
func TestPlan_StableOnceTheBridgeCarriesTheAddress(t *testing.T) {
	bridges := []k4allv1alpha1.NetworkBridge{testBridge("br0", &k4allv1alpha1.BridgeUplink{DefaultRoute: true})}
	before := planOne(t, bridges, nil, plainNode())
	after := planOne(t, bridges, nil, carryingNode(), before.made...)
	if before.hash != after.hash {
		t.Errorf("hash changed once applied: %s -> %s", before.hash, after.hash)
	}
	internal := desiredIface(t, after, "br0", "ovs-interface")
	if internal["mac-address"] != "52:54:00:00:00:01" || internal["copy-mac-from"] != nil {
		t.Errorf("internal interface = %v", internal)
	}
	if _, has := after.desired["routes"]; has {
		t.Errorf("routes are moved once: %v", after.desired["routes"])
	}
	if on := after.bridges[labBridge]; on.phase != "" || !on.carries {
		t.Errorf("bridge on node = %+v", on)
	}
}

// Deleting a bridge that carries the node's address gives the addressing
// back to its uplink, in the same apply that removes the bridge.
func TestPlan_DeletedCarryingBridgeGivesTheAddressBack(t *testing.T) {
	p := planOne(t, nil, nil, carryingNode(), "ovs-bridge/br0", "ovs-interface/br0")
	nic := desiredIface(t, p, "ens18", "ethernet")
	if !reflect.DeepEqual(nic["ipv4"], ipConfig(ovsInternal("br0", "up", static4("192.0.2.10")), "ipv4")) {
		t.Errorf("the uplink does not get the addresses back: %v", nic["ipv4"])
	}
	for _, kind := range []string{"ovs-bridge", "ovs-interface"} {
		if i := desiredIface(t, p, "br0", kind); i["state"] != nmstateAbsent {
			t.Errorf("%s br0 = %v", kind, i)
		}
	}
	routes := p.desired["routes"].(map[string]interface{})["config"].([]interface{})
	if len(routes) != 1 || routes[0].(map[string]interface{})["next-hop-interface"] != labNIC {
		t.Errorf("routes = %v", routes)
	}
	if !p.intent.empty() {
		t.Errorf("intent = %+v", p.intent)
	}
}

// What k4all made and no longer wants is removed, while the node has it;
// once it is gone the NNCP has nothing left to say.
func TestPlan_RemovesWhatItMade(t *testing.T) {
	bond := map[string]interface{}{"name": labBond, "type": "bond", "state": "up",
		"link-aggregation": map[string]interface{}{"port": []interface{}{"ens19", "ens20"}}}
	state := plainNode(bond, ovsBridgeIface("brlab", "up", labBond, "stor7"), ovsInternal("stor7", "up", static4("192.168.77.10")))
	made := []string{"bond/bond-brlab", "ovs-bridge/brlab", "ovs-interface/stor7"}

	p := planOne(t, nil, nil, state, made...)
	for _, key := range made {
		kind, name := splitIfaceKey(key)
		if i := desiredIface(t, p, name, kind); i["state"] != nmstateAbsent {
			t.Errorf("%s = %v", key, i)
		}
	}
	if !reflect.DeepEqual(p.made, made) {
		t.Errorf("made = %v: forgotten before it is gone", p.made)
	}

	gone := planOne(t, nil, nil, plainNode(), made...)
	if gone.desired != nil || len(gone.made) != 0 {
		t.Errorf("desired = %v, made = %v", gone.desired, gone.made)
	}

	// Only the network goes: the bridge keeps its uplink, without the port.
	kept := planOne(t, []k4allv1alpha1.NetworkBridge{testBridge("brlab", nics("ens19", "ens20"))}, nil, state, made...)
	if i := desiredIface(t, kept, "stor7", "ovs-interface"); i["state"] != nmstateAbsent {
		t.Errorf("stor7 = %v", i)
	}
	ports := desiredIface(t, kept, "brlab", "ovs-bridge")["bridge"].(map[string]interface{})["port"].([]interface{})
	if !reflect.DeepEqual(ports, []interface{}{map[string]interface{}{"name": labBond}}) {
		t.Errorf("ports = %v", ports)
	}
	if on := kept.bridges["brlab"]; on.phase != "" {
		t.Errorf("the bond's NICs, ports of k4all's own bond, are refused: %+v", on)
	}
}

// A bridge the node had before is adopted: nothing of it goes into the
// NNCP, but a network's port joins the ports it has.
func TestPlan_AdoptedBridge(t *testing.T) {
	uplink := ethernet("ens19", off, off)
	uplink["controller"] = "ovs-bridge"
	state := plainNode(ovsBridgeIface("ovs-bridge", "up", "ens19", "ovs-bridge"), ovsInternal("ovs-bridge", "up", off))
	state.current["interfaces"].([]interface{})[1] = uplink
	bridges := []k4allv1alpha1.NetworkBridge{testBridge("ovs-bridge", &k4allv1alpha1.BridgeUplink{DefaultRoute: true})}

	p := planOne(t, bridges, nil, state)
	if on := p.bridges["ovs-bridge"]; on.phase != k4allv1alpha1.NetworkPhaseAdopted || !reflect.DeepEqual(on.uplink, []string{"ens19"}) {
		t.Errorf("bridge on node = %+v", on)
	}
	if p.desired != nil {
		t.Errorf("an adopted bridge alone is in no NNCP: %v", p.desired)
	}

	p = planOne(t, bridges, []k4allv1alpha1.ClusterNetwork{
		testNetwork("mig", "ovs-bridge", 9, staticAccess("n1", "10.9.0.1/24"))}, state)
	br := desiredIface(t, p, "ovs-bridge", "ovs-bridge")
	want := []interface{}{
		map[string]interface{}{"name": "ens19"}, map[string]interface{}{"name": "ovs-bridge"},
		map[string]interface{}{"name": "mig", "vlan": map[string]interface{}{"mode": "access", "tag": int64(9)}}}
	if got := br["bridge"].(map[string]interface{})["port"]; !reflect.DeepEqual(got, want) {
		t.Errorf("ports = %v, want %v", got, want)
	}
	if !reflect.DeepEqual(p.made, []string{"ovs-interface/mig"}) {
		t.Errorf("made = %v: the adopted bridge is not k4all's to remove", p.made)
	}
}

// adoptedState is a node with the bridge ovs-bridge, which k4all did not make,
// whose uplink ens19 has an MTU; 0: nmstate reports none.
func adoptedState(mtu int64) *networkState {
	const bridge = "ovs-bridge"
	uplink := ethernet("ens19", off, off)
	uplink["controller"] = bridge
	if mtu > 0 {
		uplink["mtu"] = mtu
	}
	state := plainNode(ovsBridgeIface(bridge, "up", "ens19", bridge), ovsInternal(bridge, "up", off))
	state.current["interfaces"].([]interface{})[1] = uplink
	return state
}

// The spec.mtu of an adopted bridge is not applied to it: the networks on it
// that name none get it, and the status says so, and what to do when the uplink
// has less. What nmstate reports of the uplink changes only what is said: the
// node's NNCP is not written again for it (#178).
func TestPlan_AdoptedBridgeWithAnMTU(t *testing.T) {
	const main = "ovs-bridge"
	const only = "spec.mtu 9000 is only for the networks on it that name none, not for the bridge"
	b := testBridge(main, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})
	quiet := planOne(t, []k4allv1alpha1.NetworkBridge{b}, nil, adoptedState(1500)).bridges[main].message
	b.Spec.MTU = ptr.To(int32(9000))
	small := testNetwork("small", main, 10, staticAccess("n1", "10.10.0.1/24"))
	small.Spec.MTU = ptr.To(int32(1300))
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("mig", main, 9, staticAccess("n1", "10.9.0.1/24")), small}
	hashes := map[string]bool{}
	for name, c := range map[string]struct {
		state         *networkState
		note, warning string
	}{
		"as the uplink": {state: adoptedState(9000)},
		"more than the uplink has": {state: adoptedState(1450), warning: "spec.mtu 9000 is more than its uplink has (1450), and k4all does not " +
			"change this uplink: the networks on the bridge that name no MTU have 9000, and what they send in larger packets than 1450 is lost. " +
			"Set spec.mtu to 1450"},
		"less than the uplink has": {state: adoptedState(9216), note: only + ": its uplink has the MTU 9216"},
		"the uplink says no MTU":   {state: adoptedState(0), note: only},
		"the uplink is not there":  {state: plainNode(ovsBridgeIface(main, "up", main), ovsInternal(main, "up", off)), note: only},
	} {
		p := planOne(t, []k4allv1alpha1.NetworkBridge{b}, networks, c.state)
		want := quiet
		if note := c.note + c.warning; note != "" {
			want += ". " + note
		}
		if on := p.bridges[main]; on.phase != k4allv1alpha1.NetworkPhaseAdopted || on.message != want || on.warning != c.warning {
			t.Errorf("%s: %s, %q, warning %q; want %q", name, on.phase, on.message, on.warning, want)
		}
		if port := p.intent.port("mig"); port == nil || port.MTU != 9000 {
			t.Errorf("%s: a network with no MTU gets %+v, want 9000", name, port)
		}
		if port := p.intent.port("small"); port == nil || port.MTU != 1300 {
			t.Errorf("%s: a network with its own MTU gets %+v, want 1300", name, port)
		}
		hashes[p.hash] = true
	}
	if len(hashes) != 1 {
		t.Errorf("the NNCP follows the uplink's report: %d plans, want one", len(hashes))
	}
}

// Two networks give a node the same address: it stays where it is on the node,
// else with the older network, and the other one fails there and names it. An
// interface that stays, because its network cannot have what it asks for, holds
// its address too.
func TestPlan_TwoNetworksWithOneAddress(t *testing.T) {
	bridges := []k4allv1alpha1.NetworkBridge{testBridge("brlab", nics("ens19"))}
	const x, y, z = "10.9.0.1/24", "10.9.0.2/24", "10.9.0.3/24"
	bad := "10.9.0.300/24" // no address: the network has no plan on the node
	for name, c := range map[string]struct {
		// had and asks are the addresses of the networks a, b and c, the
		// oldest first; "" for none.
		had, asks, want [3]string
		refused         string
	}{
		"two new ones":                              {asks: [3]string{x, "10.9.0.1/16"}, want: [3]string{x}, refused: "b"},
		"the younger one had another":               {had: [3]string{"", y}, asks: [3]string{x, x}, want: [3]string{x, y}, refused: "b"},
		"the older one asks for the younger one's":  {had: [3]string{y, x}, asks: [3]string{x, x}, want: [3]string{y, x}, refused: "a"},
		"the older one is new on the node":          {had: [3]string{"", x}, asks: [3]string{x, x}, want: [3]string{"", x}, refused: "a"},
		"both had it":                               {had: [3]string{x, x}, asks: [3]string{x, x}, want: [3]string{x, x}, refused: "b"},
		"the older one has no plan and keeps it":    {had: [3]string{x}, asks: [3]string{bad, x}, want: [3]string{x}, refused: "b"},
		"it moves to the younger one":               {had: [3]string{x, y}, asks: [3]string{y, x}, want: [3]string{y, x}},
		"it is free, and the older one takes it":    {had: [3]string{"", x}, asks: [3]string{x, y}, want: [3]string{x, y}},
		"the one before stays, for a third has its": {had: [3]string{x, y, z}, asks: [3]string{y, z, z}, want: [3]string{x, y, z}, refused: "ab"},
	} {
		t.Run(name, func(t *testing.T) {
			applied := nodeIntent{Bridges: []bridgeIntent{{Name: "brlab", Port: "ens19"}}}
			made := []string{ifaceKey(nmstateOVSBridge, "brlab")}
			var networks []k4allv1alpha1.ClusterNetwork
			for i, id := range []string{"a", "b", "c"} {
				if c.had[i] != "" {
					applied.Ports = append(applied.Ports, portIntent{Name: id, Bridge: "brlab", VLAN: int32(i + 1), Address: c.had[i]})
					made = append(made, ifaceKey(nmstateOVSInterface, id))
				}
				if c.asks[i] != "" {
					networks = append(networks, testNetwork(id, "brlab", int32(i+1), staticAccess("n1", c.asks[i])))
				}
			}
			n1 := planNetwork(bridges, networks, []planNode{{name: "n1", state: plainNode(), applied: applied, made: made}}).nodes["n1"]
			for i, id := range []string{"a", "b", "c"} {
				got := ""
				if port := n1.intent.port(id); port != nil {
					got = port.Address
				}
				if got != c.want[i] {
					t.Errorf("the address of %s: %q, want %q", id, got, c.want[i])
				}
				on := n1.networks[id]
				if refused := strings.Contains(on.message, "has the address"); refused != strings.Contains(c.refused, id) {
					t.Errorf("%s: %+v; want it refused: %v", id, on, !refused)
				} else if refused && (on.phase != k4allv1alpha1.NetworkPhaseFailed || !strings.HasSuffix(on.message, "on this node: give the node another one here"+
					map[bool]string{true: keepsSeparator + nodeKeepsNote}[c.had[i] != ""])) {
					t.Errorf("%s: %+v", id, on)
				}
			}
			if name == "both had it" && n1.hash != applied.hash() {
				t.Error("two networks that have one address already write the node again")
			}
		})
	}
}

// An adopted bridge whose uplink is a bond that Open vSwitch makes: a port with
// its NICs in it, and no interface of that name. Whatever changes of the
// networks, the port list has the bond as the node reports it: without it
// nmstate would take the uplink off the bridge. (v0.8.1 left it out.)
func TestPlan_AdoptedBridgeOnAnOVSBond(t *testing.T) {
	const main = "ovs-bridge"
	first, second := ethernet("ens19", off, off), ethernet("ens20", off, off)
	first["controller"], second["controller"] = main, main
	has := plainNode(ovsBridgeIface(main, "up", main), ovsInternal(main, "up", static4("192.0.2.10")))
	has.current["interfaces"].([]interface{})[1], has.current["interfaces"].([]interface{})[2] = first, second
	bond := func() map[string]interface{} {
		return map[string]interface{}{"name": "ovs-bond0", "vlan": map[string]interface{}{"mode": "trunk", "trunk-tags": []interface{}{}},
			"link-aggregation": map[string]interface{}{"mode": "balance-slb", "bond-updelay": int64(100),
				"port": []interface{}{map[string]interface{}{"name": "ens19"}, map[string]interface{}{"name": "ens20"}}}}
	}
	has = withIfaceChanged(t, has, main, nmstateOVSBridge, func(iface map[string]interface{}) {
		iface["bridge"] = map[string]interface{}{"port": []interface{}{bond(), map[string]interface{}{"name": main},
			map[string]interface{}{"name": "veth12ab"}}}
	})
	bridges := []k4allv1alpha1.NetworkBridge{testBridge(main, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})}
	mig, stor := testNetwork("mig", main, 9, staticAccess("n1", "10.9.0.1/24")), testNetwork("stor", main, 8, staticAccess("n1", "10.8.0.1/24"))
	moved := testNetwork("mig", main, 10, staticAccess("n1", "10.9.0.1/24"))

	node := planNode{name: "n1", kind: nodeTypeWorker, state: has}
	for _, step := range []struct {
		name     string
		networks []k4allv1alpha1.ClusterNetwork
		vlans    map[string]int64
		removed  []string
	}{
		{"a network is added", []k4allv1alpha1.ClusterNetwork{mig}, map[string]int64{"mig": 9}, nil},
		{"a second one", []k4allv1alpha1.ClusterNetwork{mig, stor}, map[string]int64{"mig": 9, "stor": 8}, nil},
		{"one is changed", []k4allv1alpha1.ClusterNetwork{moved, stor}, map[string]int64{"mig": 10, "stor": 8}, nil},
		{"and undone", []k4allv1alpha1.ClusterNetwork{mig, stor}, map[string]int64{"mig": 9, "stor": 8}, nil},
		{"one is removed", []k4allv1alpha1.ClusterNetwork{stor}, map[string]int64{"stor": 8}, []string{"ovs-interface/mig"}},
	} {
		p := planOf(bridges, step.networks, node)
		if p.portless != "" || p.bridges[main].phase != k4allv1alpha1.NetworkPhaseAdopted {
			t.Fatalf("%s: portless %q, the bridge %+v", step.name, p.portless, p.bridges[main])
		}
		want := []interface{}{bond(), map[string]interface{}{"name": main}}
		for _, name := range sortedKeys(step.vlans) {
			want = append(want, map[string]interface{}{"name": name, "vlan": map[string]interface{}{"mode": "access", "tag": step.vlans[name]}})
		}
		br := desiredIface(t, p, main, nmstateOVSBridge)
		got, _ := json.Marshal(br["bridge"].(map[string]interface{})["port"])
		if wanted, _ := json.Marshal(want); string(got) != string(wanted) {
			t.Errorf("%s: ports = %s, want %s", step.name, got, wanted)
		}
		if got := removedBy(p); !slices.Equal(got, step.removed) {
			t.Errorf("%s: removes %v, want %v", step.name, got, step.removed)
		}
		// Its next plan is of the node as nmstate applied this one.
		node.state, node.made, node.applied = asReported(t, node.state, p), p.made, p.intent
		if again := planOf(bridges, step.networks, node); again.hash != p.hash {
			t.Errorf("%s: applied, the hash is another", step.name)
		}
	}
	// The last network goes: its interface is removed, and no port list is
	// written.
	p := planOf(bridges, nil, node)
	if got := removedBy(p); !slices.Equal(got, []string{"ovs-interface/stor"}) || p.writes(main, nmstateOVSBridge) {
		t.Errorf("without a network: removes %v: %v", got, p.desired)
	}
}

// What the CRD cannot check is said in words a non-expert understands.
func TestPlan_Validation(t *testing.T) {
	old := metav1.NewTime(time.Unix(100, 0))
	young := metav1.NewTime(time.Unix(200, 0))
	aged := func(b k4allv1alpha1.NetworkBridge, at metav1.Time) k4allv1alpha1.NetworkBridge {
		b.CreationTimestamp = at
		return b
	}
	agedNet := func(n k4allv1alpha1.ClusterNetwork, at metav1.Time) k4allv1alpha1.ClusterNetwork {
		n.CreationTimestamp = at
		return n
	}
	bonded := ethernet("ens21", off, off)
	bonded["controller"] = "bond0"
	withSubnet := func(n k4allv1alpha1.ClusterNetwork, cidr, gateway string) k4allv1alpha1.ClusterNetwork {
		n.Spec.CIDR, n.Spec.Gateway = cidr, gateway
		return n
	}
	br1 := testBridge("br1", nics("ens19"))

	tests := []struct {
		name     string
		bridges  []k4allv1alpha1.NetworkBridge
		networks []k4allv1alpha1.ClusterNetwork
		state    *networkState
		// object is the bridge or the network whose message is checked.
		object string
		want   string
		phase  string
	}{
		{name: "interface not on the node", bridges: []k4allv1alpha1.NetworkBridge{testBridge("br1", nics("ens99"))},
			object: "br1", want: "the node has no interface named ens99", phase: "Failed"},
		{name: "interface already a port", bridges: []k4allv1alpha1.NetworkBridge{testBridge("br1", nics("ens21"))},
			state: plainNode(bonded), object: "br1", want: "ens21 is a port of bond0 already", phase: "Failed"},
		{name: "interface of a wrong type", bridges: []k4allv1alpha1.NetworkBridge{testBridge("br1", nics("virbr0"))},
			state:  plainNode(map[string]interface{}{"name": "virbr0", "type": "linux-bridge", "state": "up"}),
			object: "br1", want: "virbr0 is of type linux-bridge", phase: "Failed"},
		{name: "two bridges want the same NIC: the older has it",
			bridges: []k4allv1alpha1.NetworkBridge{aged(testBridge("brb", nics("ens19")), young), aged(testBridge("bra", nics("ens19")), old)},
			object:  "brb", want: "ens19 is the uplink of the bridge bra already", phase: "Failed"},
		{name: "the older of the two is fine",
			bridges: []k4allv1alpha1.NetworkBridge{aged(testBridge("brb", nics("ens19")), young), aged(testBridge("bra", nics("ens19")), old)},
			object:  "bra", phase: ""},
		{name: "no default route", bridges: []k4allv1alpha1.NetworkBridge{testBridge("br1", &k4allv1alpha1.BridgeUplink{DefaultRoute: true})},
			state:  &networkState{current: currentState([]interface{}{ethernet("ens18", off, off)}, nil, nil, nil)},
			object: "br1", want: "the node has no default route", phase: "Failed"},
		{name: "a name taken by another interface", bridges: []k4allv1alpha1.NetworkBridge{testBridge("ens20", nil)},
			object: "ens20", want: "the node has an interface named ens20 already (ethernet)", phase: "Failed"},
		{name: "two NICs of a bond with addresses",
			bridges: []k4allv1alpha1.NetworkBridge{testBridge("br1", nics("ens18", "ens22"))},
			state:   plainNode(ethernet("ens22", static4("192.0.2.99"), off)),
			object:  "br1", want: "only one interface of a bond can carry the node's addresses", phase: "Failed"},
		{name: "unknown bridge", networks: []k4allv1alpha1.ClusterNetwork{testNetwork("net", "nope", 7, nil)},
			object: "net", want: "the bridge nope does not exist", phase: "Failed"},
		{name: "address outside the subnet", bridges: []k4allv1alpha1.NetworkBridge{br1},
			networks: []k4allv1alpha1.ClusterNetwork{withSubnet(testNetwork("net", "br1", 7, staticAccess("n1", "192.168.8.11/24")), "192.168.7.0/24", "")},
			object:   "net", want: "the address 192.168.8.11/24 is outside the subnet 192.168.7.0/24", phase: "Failed"},
		{name: "an address that is none", bridges: []k4allv1alpha1.NetworkBridge{br1},
			networks: []k4allv1alpha1.ClusterNetwork{testNetwork("net", "br1", 7, staticAccess("n1", "192.168.7.11"))},
			object:   "net", want: "is not an address with its prefix length", phase: "Failed"},
		{name: "duplicate address", bridges: []k4allv1alpha1.NetworkBridge{br1},
			networks: []k4allv1alpha1.ClusterNetwork{testNetwork("net", "br1", 7, staticAccess("n1", "192.168.7.11/24", "n2", "192.168.7.11/24"))},
			object:   "net", want: "the nodes n1 and n2 have the same address 192.168.7.11", phase: "Failed"},
		{name: "node without an address", bridges: []k4allv1alpha1.NetworkBridge{br1},
			networks: []k4allv1alpha1.ClusterNetwork{testNetwork("net", "br1", 7, staticAccess("n2", "192.168.7.12/24"))},
			object:   "net", want: "no address for this node", phase: "Skipped"},
		{name: "gateway outside the subnet", bridges: []k4allv1alpha1.NetworkBridge{br1},
			networks: []k4allv1alpha1.ClusterNetwork{withSubnet(testNetwork("net", "br1", 7, nil), "192.168.7.0/24", "192.168.9.1")},
			object:   "net", want: "the gateway 192.168.9.1 is outside the subnet 192.168.7.0/24", phase: "Failed"},
		{name: "a subnet that is none", bridges: []k4allv1alpha1.NetworkBridge{br1},
			networks: []k4allv1alpha1.ClusterNetwork{withSubnet(testNetwork("net", "br1", 7, nil), "192.168.7.0", "")},
			object:   "net", want: "is not a subnet", phase: "Failed"},
		{name: "VLAN used twice with node access: the older has it", bridges: []k4allv1alpha1.NetworkBridge{br1},
			networks: []k4allv1alpha1.ClusterNetwork{
				agedNet(testNetwork("second", "br1", 7, staticAccess("n1", "192.168.7.11/24")), young),
				agedNet(testNetwork("first", "br1", 7, staticAccess("n1", "192.168.7.12/24")), old)},
			object: "second", want: "the network first gives the nodes an address on VLAN 7 of the bridge br1 already", phase: "Failed"},
		{name: "a network says the failure of its bridge there", bridges: []k4allv1alpha1.NetworkBridge{testBridge("br1", nics("ens99"))},
			networks: []k4allv1alpha1.ClusterNetwork{testNetwork("net", "br1", 7, staticAccess("n1", "192.168.7.11/24"))},
			object:   "net", want: "the bridge br1 on this node: the node has no interface named ens99", phase: "Failed"},
		{name: "a network named as a bridge", bridges: []k4allv1alpha1.NetworkBridge{br1},
			networks: []k4allv1alpha1.ClusterNetwork{testNetwork("br1", "br1", 7, staticAccess("n1", "192.168.7.11/24"))},
			object:   "br1/net", want: "would be named br1, as the bridge br1", phase: "Failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := tt.state
			if state == nil {
				state = plainNode()
			}
			p := planOne(t, tt.bridges, tt.networks, state)
			phase, message := "", ""
			if name, isNet := strings.CutSuffix(tt.object, "/net"); isNet {
				phase, message = p.networks[name].phase, p.networks[name].message
			} else if on, ok := p.networks[tt.object]; ok {
				phase, message = on.phase, on.message
			} else {
				phase, message = p.bridges[tt.object].phase, p.bridges[tt.object].message
			}
			if phase != tt.phase || !strings.Contains(message, tt.want) {
				t.Errorf("phase %q, message %q; want %q with %q", phase, message, tt.phase, tt.want)
			}
		})
	}
}

// A name too long for a Linux interface gets a shorter one, always the
// same, that still tells the network.
func TestNetworkInterfaceName(t *testing.T) {
	if got := networkInterfaceName("storage"); got != "storage" {
		t.Errorf("a short name changed: %q", got)
	}
	long := networkInterfaceName("storage-replication")
	if len(long) > 15 || !strings.HasPrefix(long, "storage-r") || long != networkInterfaceName("storage-replication") {
		t.Errorf("derived name %q", long)
	}
	if long == networkInterfaceName("storage-replicatiom") {
		t.Error("two long names share an interface name")
	}
}

// The bridge's MTU reaches its uplink and the networks' interfaces; a
// network's own MTU wins. A nodes entry replaces the uplink on that node,
// and a nodeSelector leaves the others out.
func TestPlan_MTUNodeOverrideAndSelector(t *testing.T) {
	mtu, own := int32(9000), int32(1500)
	b := testBridge("br1", nics("ens19"))
	b.Spec.MTU = &mtu
	b.Spec.Nodes = []k4allv1alpha1.BridgeNodeUplink{{Name: "n1", Uplink: *nics("ens20")}}
	jumbo := testNetwork("jumbo", "br1", 7, staticAccess("n1", "192.168.7.11/24"))
	small := testNetwork("small", "br1", 8, staticAccess("n1", "192.168.8.11/24"))
	small.Spec.MTU = &own
	p := planOne(t, []k4allv1alpha1.NetworkBridge{b}, []k4allv1alpha1.ClusterNetwork{jumbo, small}, plainNode())
	if desiredIface(t, p, "ens20", "ethernet")["mtu"] != int64(9000) {
		t.Error("the node's own uplink, with the bridge's MTU, is not in the NNCP")
	}
	if desiredIface(t, p, "jumbo", "ovs-interface")["mtu"] != int64(9000) || desiredIface(t, p, "small", "ovs-interface")["mtu"] != int64(1500) {
		t.Error("the networks' MTUs")
	}

	b.Spec.NodeSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"storage": "yes"}}
	p = planOne(t, []k4allv1alpha1.NetworkBridge{b}, []k4allv1alpha1.ClusterNetwork{jumbo}, plainNode())
	if p.bridges["br1"].phase != k4allv1alpha1.NetworkPhaseSkipped || p.networks["jumbo"].phase != k4allv1alpha1.NetworkPhaseSkipped || p.desired != nil {
		t.Errorf("a node outside the selector: %+v %+v", p.bridges["br1"], p.networks["jumbo"])
	}
}

// Without a NodeNetworkState a node has no plan: everything waits there.
func TestPlan_NodeWithoutNmstateWaits(t *testing.T) {
	p := planOne(t, []k4allv1alpha1.NetworkBridge{testBridge("br1", nics("ens19"))}, nil, nil)
	if p.waiting == "" || p.bridges["br1"].phase != k4allv1alpha1.NetworkPhasePending || p.desired != nil {
		t.Errorf("plan = %+v", p)
	}
}

// hostnameIn is the nodeSelector the console writes for chosen nodes.
func hostnameIn(hosts ...string) *metav1.LabelSelector {
	return &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
		{Key: "kubernetes.io/hostname", Operator: metav1.LabelSelectorOpIn, Values: hosts}}}
}

// An absent nodeSelector takes every node, as an empty one does; the
// library's own nil means no node, and is not what the API says.
func TestNodeSelectorOf(t *testing.T) {
	for name, selector := range map[string]*metav1.LabelSelector{"absent": nil, "empty": {}} {
		parsed, err := nodeSelectorOf(selector)
		if err != nil || !parsed.Matches(labels.Set{"kubernetes.io/hostname": "any"}) || !parsed.Matches(labels.Set{}) {
			t.Errorf("%s: %v, %v", name, parsed, err)
		}
	}
	for name, selector := range map[string]*metav1.LabelSelector{
		"unknown operator":   {MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "a", Operator: "Bogus", Values: []string{"x"}}}},
		"In without values":  hostnameIn(),
		"a key that is none": {MatchLabels: map[string]string{"not a key": "x"}},
	} {
		if _, err := nodeSelectorOf(selector); err == nil || !strings.HasPrefix(err.Error(), "the nodeSelector is not valid: ") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The nodeSelector picks the nodes of a bridge: chosen nodes by their
// hostname label, or nodes by label; the others are Skipped, and so are
// the networks on the bridge there. A selector that is not valid fails the
// bridge on every node, and the plan says why.
func TestPlan_NodeSelector(t *testing.T) {
	nodes := []planNode{
		{name: "n1", kind: "worker", state: plainNode(), labels: map[string]string{"kubernetes.io/hostname": "n1", "storage": "yes"}},
		{name: "n2", kind: "worker", state: plainNode(), labels: map[string]string{"kubernetes.io/hostname": "n2"}},
		{name: "n3", kind: "worker", state: plainNode(), labels: map[string]string{"kubernetes.io/hostname": "n3", "storage": "yes"}},
	}
	network := testNetwork("stor", "br1", 7, staticAccess("n1", "192.168.7.11/24", "n2", "192.168.7.12/24", "n3", "192.168.7.13/24"))
	tests := []struct {
		name     string
		selector *metav1.LabelSelector
		// on are the nodes that get the bridge; the others are Skipped.
		on []string
		// invalid: the bridge fails on every node with this message.
		invalid string
	}{
		{name: "absent", selector: nil, on: []string{"n1", "n2", "n3"}},
		{name: "empty", selector: &metav1.LabelSelector{}, on: []string{"n1", "n2", "n3"}},
		{name: "chosen nodes", selector: hostnameIn("n1", "n3"), on: []string{"n1", "n3"}},
		{name: "one chosen node", selector: hostnameIn("n2"), on: []string{"n2"}},
		{name: "by label", selector: &metav1.LabelSelector{MatchLabels: map[string]string{"storage": "yes"}}, on: []string{"n1", "n3"}},
		{name: "no node matches", selector: hostnameIn("gone"), on: nil},
		{name: "unknown operator", invalid: "is not a valid label selector operator",
			selector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: "kubernetes.io/hostname", Operator: "Bogus", Values: []string{"n1"}}}}},
		{name: "In without values", selector: hostnameIn(), invalid: "values set can't be empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := testBridge("br1", nics("ens19"))
			b.Spec.NodeSelector = tt.selector
			plan := planNetwork([]k4allv1alpha1.NetworkBridge{b}, []k4allv1alpha1.ClusterNetwork{network}, nodes)
			if why := plan.bridgeErrors["br1"]; (tt.invalid == "") != (why == "") || !strings.Contains(why, tt.invalid) ||
				(why != "" && !strings.HasPrefix(why, "the nodeSelector is not valid: ")) {
				t.Errorf("bridge error %q, want %q", why, tt.invalid)
			}
			for _, node := range nodes {
				p := plan.nodes[node.name]
				bridge, net := p.bridges["br1"], p.networks["stor"]
				switch {
				case tt.invalid != "":
					if bridge.phase != k4allv1alpha1.NetworkPhaseFailed || !strings.Contains(bridge.message, tt.invalid) ||
						net.phase != k4allv1alpha1.NetworkPhaseFailed || net.reason != bridge.reason || p.desired != nil {
						t.Errorf("%s: bridge %+v, network %+v, desired %v", node.name, bridge, net, p.desired)
					}
				case slices.Contains(tt.on, node.name):
					if bridge.phase != "" || !net.port || p.intent.bridge("br1") == nil || p.intent.port("stor") == nil {
						t.Errorf("%s is chosen: bridge %+v, network %+v, intent %+v", node.name, bridge, net, p.intent)
					}
				default:
					if bridge.phase != k4allv1alpha1.NetworkPhaseSkipped || net.phase != k4allv1alpha1.NetworkPhaseSkipped || p.desired != nil {
						t.Errorf("%s is not chosen: bridge %+v, network %+v, desired %v", node.name, bridge, net, p.desired)
					}
				}
			}
		})
	}
}

// A node that leaves the selection of a bridge it has: the bridge, its
// bond and the networks' interfaces on it are removed there, as for a
// deleted bridge, and the other nodes keep theirs untouched.
func TestPlan_NodeLeavesTheSelection(t *testing.T) {
	bond := map[string]interface{}{"name": labBond, "type": "bond", "state": "up",
		"link-aggregation": map[string]interface{}{"port": []interface{}{"ens19", "ens20"}}}
	has := func() *networkState {
		return plainNode(bond, ovsBridgeIface("brlab", "up", labBond, "stor7"), ovsInternal("stor7", "up", static4("192.168.77.10")))
	}
	made := []string{"bond/bond-brlab", "ovs-bridge/brlab", "ovs-interface/stor7"}
	nodes := []planNode{
		{name: "n1", kind: "worker", state: has(), made: made, labels: map[string]string{"kubernetes.io/hostname": "n1"}},
		{name: "n2", kind: "worker", state: has(), made: made, labels: map[string]string{"kubernetes.io/hostname": "n2"}},
	}
	b := testBridge("brlab", nics("ens19", "ens20"))
	network := testNetwork("stor7", "brlab", 7, &k4allv1alpha1.NetworkNodeAccess{Mode: "DHCP"})
	both := planNetwork([]k4allv1alpha1.NetworkBridge{b}, []k4allv1alpha1.ClusterNetwork{network}, nodes)

	// What nmstate applied there: a valid selector removes it all the same.
	for i := range nodes {
		nodes[i].applied = both.nodes[nodes[i].name].intent
	}
	b.Spec.NodeSelector = hostnameIn("n1")
	plan := planNetwork([]k4allv1alpha1.NetworkBridge{b}, []k4allv1alpha1.ClusterNetwork{network}, nodes)
	if kept := plan.nodes["n1"]; kept.hash != both.nodes["n1"].hash || kept.bridges["brlab"].phase != "" {
		t.Errorf("n1, still chosen, changed: hash %s -> %s, bridge %+v", both.nodes["n1"].hash, kept.hash, kept.bridges["brlab"])
	}
	left := plan.nodes["n2"]
	if left.bridges["brlab"].phase != k4allv1alpha1.NetworkPhaseSkipped || left.networks["stor7"].phase != k4allv1alpha1.NetworkPhaseSkipped {
		t.Errorf("n2: bridge %+v, network %+v", left.bridges["brlab"], left.networks["stor7"])
	}
	for _, key := range made {
		kind, name := splitIfaceKey(key)
		if i := desiredIface(t, left, name, kind); i["state"] != nmstateAbsent {
			t.Errorf("n2 keeps %s: %v", key, i)
		}
	}
	if !reflect.DeepEqual(left.removing, made) || !reflect.DeepEqual(left.made, made) || !left.intent.empty() {
		t.Errorf("n2: removing %v, made %v, intent %+v", left.removing, left.made, left.intent)
	}

	// Once the node has none of it, its NNCP has nothing left to say.
	nodes[1].state = plainNode()
	gone := planNetwork([]k4allv1alpha1.NetworkBridge{b}, []k4allv1alpha1.ClusterNetwork{network}, nodes).nodes["n2"]
	if gone.desired != nil || len(gone.made) != 0 || gone.bridges["brlab"].phase != k4allv1alpha1.NetworkPhaseSkipped {
		t.Errorf("n2 once clean: desired %v, made %v, bridge %+v", gone.desired, gone.made, gone.bridges["brlab"])
	}
}

// keptNote is what a node's message adds when a spec the operator cannot
// plan leaves the node as it is.
const keptNote = "the node keeps its current configuration"

// unchanged fails the test unless after leaves the node as before does: the
// same hash (the NNCP is not written again), the same desiredState, nothing
// removed.
func unchanged(t *testing.T, before, after *nodePlan) {
	t.Helper()
	if after.hash != before.hash || !reflect.DeepEqual(after.desired, before.desired) || len(after.removing) != 0 ||
		!reflect.DeepEqual(after.made, before.made) {
		raw, _ := json.MarshalIndent(after.desired, "", " ")
		t.Errorf("the node changes: hash %s -> %s, removing %v, made %v -> %v, desiredState:\n%s",
			before.hash, after.hash, after.removing, before.made, after.made, raw)
	}
}

// appliedNode is n1 once nmstate applied the plan of bridges and networks
// on plainNode: it reports state, and its NNCP remembers what it made and
// what was applied.
func appliedNode(t *testing.T, bridges []k4allv1alpha1.NetworkBridge, networks []k4allv1alpha1.ClusterNetwork,
	state *networkState) planNode {
	t.Helper()
	first := planOne(t, bridges, networks, plainNode())
	return planNode{name: "n1", kind: "worker", state: state, made: first.made, applied: first.intent,
		labels: map[string]string{"kubernetes.io/hostname": "n1"}}
}

func planOf(bridges []k4allv1alpha1.NetworkBridge, networks []k4allv1alpha1.ClusterNetwork, node planNode) *nodePlan {
	return planNetwork(bridges, networks, []planNode{node}).nodes[node.name]
}

// bondedBridgeNode is a node that has the bridge brlab k4all made on a
// bond, with the network stor7 on it, as nmstate applied them; healthy is
// the node's plan for the same spec.
func bondedBridgeNode(t *testing.T) (node planNode, healthy *nodePlan, good k4allv1alpha1.NetworkBridge, stor k4allv1alpha1.ClusterNetwork) {
	t.Helper()
	bond := map[string]interface{}{"name": labBond, "type": "bond", "state": "up",
		"link-aggregation": map[string]interface{}{"port": []interface{}{"ens19", "ens20"}}}
	has := plainNode(bond, ovsBridgeIface("brlab", "up", labBond, "stor7"), ovsInternal("stor7", "up", static4("192.168.77.10")))
	good = testBridge("brlab", nics("ens19", "ens20"))
	stor = testNetwork("stor7", "brlab", 7, staticAccess("n1", "192.168.77.10/24"))
	node = appliedNode(t, []k4allv1alpha1.NetworkBridge{good}, []k4allv1alpha1.ClusterNetwork{stor}, has)
	healthy = planOf([]k4allv1alpha1.NetworkBridge{good}, []k4allv1alpha1.ClusterNetwork{stor}, node)
	if healthy.desired == nil || len(healthy.removing) != 0 || healthy.bridges["brlab"].phase != "" || !healthy.networks["stor7"].port {
		t.Fatalf("the healthy plan: %+v", healthy)
	}
	return node, healthy, good, stor
}

// bridgeWith is the bridge of bondedBridgeNode, edited.
func bridgeWith(edit func(b *k4allv1alpha1.NetworkBridge)) []k4allv1alpha1.NetworkBridge {
	b := testBridge("brlab", nics("ens19", "ens20"))
	edit(&b)
	return []k4allv1alpha1.NetworkBridge{b}
}

// networkWith is the network of bondedBridgeNode, edited.
func networkWith(edit func(n *k4allv1alpha1.ClusterNetwork)) []k4allv1alpha1.ClusterNetwork {
	n := testNetwork("stor7", "brlab", 7, staticAccess("n1", "192.168.77.10/24"))
	edit(&n)
	return []k4allv1alpha1.ClusterNetwork{n}
}

// A spec the operator cannot plan changes nothing on a node that has the
// bridge: not the bridge, not the networks' interfaces on it. The status
// says why, and that the node keeps what it has. Only a deletion, or a
// valid nodeSelector that leaves the node out, removes them
// (TestPlan_RemovalsStillHappen).
func TestPlan_UnplannableChangeChangesNothing(t *testing.T) {
	node, healthy, _, stor := bondedBridgeNode(t)
	mtu := int32(9000)
	bridgeCases := []struct {
		name    string
		bridges []k4allv1alpha1.NetworkBridge
		want    string
	}{
		{name: "an uplink NIC the node does not have",
			bridges: bridgeWith(func(b *k4allv1alpha1.NetworkBridge) { b.Spec.Uplink = nics("ens19", "ens99") }),
			want:    "the node has no interface named ens99"},
		{name: "the typo comes with an MTU, which is not applied either",
			bridges: bridgeWith(func(b *k4allv1alpha1.NetworkBridge) { b.Spec.Uplink, b.Spec.MTU = nics("ens99"), &mtu }),
			want:    "the node has no interface named ens99"},
		{name: "the node's own uplink names a NIC it does not have",
			bridges: bridgeWith(func(b *k4allv1alpha1.NetworkBridge) {
				b.Spec.Nodes = []k4allv1alpha1.BridgeNodeUplink{{Name: "n1", Uplink: *nics("ens98")}}
			}),
			want: "the node has no interface named ens98"},
		{name: "a nodeSelector that is not valid",
			bridges: bridgeWith(func(b *k4allv1alpha1.NetworkBridge) {
				b.Spec.NodeSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
					{Key: "kubernetes.io/hostname", Operator: "Bogus", Values: []string{"n1"}}}}
			}),
			want: "the nodeSelector is not valid"},
		// The bridge k4all made on a bond, moved to the default route: the
		// bond is not where the default route goes.
		{name: "an uplink moved to the default route",
			bridges: bridgeWith(func(b *k4allv1alpha1.NetworkBridge) {
				b.Spec.Uplink = &k4allv1alpha1.BridgeUplink{DefaultRoute: true}
			}),
			want: "the bridge's uplink is the bond " + labBond + " k4all made: name the bond's interfaces in uplink.interfaces"},
	}
	for _, tt := range bridgeCases {
		t.Run(tt.name, func(t *testing.T) {
			p := planOf(tt.bridges, []k4allv1alpha1.ClusterNetwork{stor}, node)
			unchanged(t, healthy, p)
			on := p.bridges["brlab"]
			if on.phase != k4allv1alpha1.NetworkPhaseFailed || !strings.Contains(on.message, tt.want) || !strings.HasSuffix(on.message, "; "+keptNote) ||
				on.bond != labBond || !reflect.DeepEqual(on.uplink, []string{"ens19", "ens20"}) {
				t.Errorf("the bridge on the node: %+v", on)
			}
			if net := p.networks["stor7"]; net.phase != k4allv1alpha1.NetworkPhaseFailed || net.reason != on.reason ||
				net.message != "the bridge brlab on this node: "+on.message || strings.Count(net.message, keptNote) != 1 || !net.port {
				t.Errorf("the network on the node: %+v", net)
			}
		})
	}
}

// A network the operator cannot plan changes nothing on the node either.
func TestPlan_UnplannableNetworkChangesNothing(t *testing.T) {
	node, healthy, good, _ := bondedBridgeNode(t)
	networkCases := []struct {
		name     string
		networks []k4allv1alpha1.ClusterNetwork
		want     string
	}{
		{name: "the node's address is not one",
			networks: networkWith(func(n *k4allv1alpha1.ClusterNetwork) { n.Spec.NodeAccess = staticAccess("n1", "192.168.77.10") }),
			want:     "is not an address with its prefix length"},
		{name: "the node's address is outside the new subnet",
			networks: networkWith(func(n *k4allv1alpha1.ClusterNetwork) { n.Spec.CIDR = "192.168.78.0/24" }),
			want:     "is outside the subnet 192.168.78.0/24"},
		{name: "the subnet is not one",
			networks: networkWith(func(n *k4allv1alpha1.ClusterNetwork) { n.Spec.CIDR = "192.168.77.0" }),
			want:     "is not a subnet"},
	}
	for _, tt := range networkCases {
		t.Run(tt.name, func(t *testing.T) {
			p := planOf([]k4allv1alpha1.NetworkBridge{good}, tt.networks, node)
			unchanged(t, healthy, p)
			if net := p.networks["stor7"]; net.phase != k4allv1alpha1.NetworkPhaseFailed || !strings.Contains(net.message, tt.want) ||
				!strings.HasSuffix(net.message, "; "+keptNote) || !net.port {
				t.Errorf("the network on the node: %+v", net)
			}
		})
	}
}

// What a deletion, or a valid nodeSelector that leaves the node out,
// removes still goes.
func TestPlan_RemovalsStillHappen(t *testing.T) {
	node, _, good, stor := bondedBridgeNode(t)
	t.Run("a deleted network's interface goes, the failed bridge stays", func(t *testing.T) {
		p := planOf(bridgeWith(func(b *k4allv1alpha1.NetworkBridge) { b.Spec.Uplink = nics("ens99") }), nil, node)
		if !reflect.DeepEqual(p.removing, []string{"ovs-interface/stor7"}) {
			t.Errorf("removing %v, want the network's interface alone", p.removing)
		}
		br := desiredIface(t, p, "brlab", "ovs-bridge")
		if br["state"] != nmstateUp || !reflect.DeepEqual(br["bridge"].(map[string]interface{})["port"],
			[]interface{}{map[string]interface{}{"name": labBond}}) {
			t.Errorf("the bridge = %v", br)
		}
		if desiredIface(t, p, labBond, "bond")["state"] != nmstateUp {
			t.Error("the bond of the failed bridge is not kept")
		}
	})
	t.Run("a deleted bridge goes", func(t *testing.T) {
		p := planOf(nil, nil, node)
		if !reflect.DeepEqual(p.removing, node.made) || !p.intent.empty() {
			t.Errorf("removing %v, intent %+v", p.removing, p.intent)
		}
	})
	t.Run("a node out of a valid nodeSelector loses it", func(t *testing.T) {
		p := planOf(bridgeWith(func(b *k4allv1alpha1.NetworkBridge) { b.Spec.NodeSelector = hostnameIn("n2") }),
			[]k4allv1alpha1.ClusterNetwork{stor}, node)
		if !reflect.DeepEqual(p.removing, node.made) || !p.intent.empty() {
			t.Errorf("removing %v, intent %+v", p.removing, p.intent)
		}
	})
	t.Run("a node no longer in the network's addresses loses its interface", func(t *testing.T) {
		p := planOf([]k4allv1alpha1.NetworkBridge{good},
			networkWith(func(n *k4allv1alpha1.ClusterNetwork) { n.Spec.NodeAccess = staticAccess("n2", "192.168.77.12/24") }), node)
		if !reflect.DeepEqual(p.removing, []string{"ovs-interface/stor7"}) {
			t.Errorf("removing %v", p.removing)
		}
	})
	t.Run("a bridge never applied that fails renders nothing", func(t *testing.T) {
		p := planOne(t, bridgeWith(func(b *k4allv1alpha1.NetworkBridge) { b.Spec.Uplink = nics("ens99") }),
			[]k4allv1alpha1.ClusterNetwork{stor}, plainNode())
		if p.desired != nil || len(p.made) != 0 || strings.Contains(p.bridges["brlab"].message, keptNote) {
			t.Errorf("desired %v, made %v, bridge %+v", p.desired, p.made, p.bridges["brlab"])
		}
	})
}

// A bridge that carries the node's addresses and fails its plan keeps them,
// with its uplink, and still says it carries them: Cilium keeps it among
// its devices.
func TestPlan_UnplannableChangeOfACarryingBridge(t *testing.T) {
	good := testBridge(labBridge, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})
	node := appliedNode(t, []k4allv1alpha1.NetworkBridge{good}, nil, carryingNode())
	healthy := planOf([]k4allv1alpha1.NetworkBridge{good}, nil, node)
	for _, tt := range []struct {
		name string
		edit func(b *k4allv1alpha1.NetworkBridge)
		want string
	}{
		{name: "another uplink", edit: func(b *k4allv1alpha1.NetworkBridge) { b.Spec.Uplink = nics("ens19") },
			want: "the bridge carries the node's addresses, so its uplink (ens18) cannot change"},
		{name: "an uplink NIC the node does not have", edit: func(b *k4allv1alpha1.NetworkBridge) { b.Spec.Uplink = nics("ens99") },
			want: "the node has no interface named ens99"},
		{name: "a nodeSelector that is not valid", edit: func(b *k4allv1alpha1.NetworkBridge) { b.Spec.NodeSelector = hostnameIn() },
			want: "the nodeSelector is not valid"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := good
			b.Spec.Uplink = &k4allv1alpha1.BridgeUplink{DefaultRoute: true}
			tt.edit(&b)
			p := planOf([]k4allv1alpha1.NetworkBridge{b}, nil, node)
			unchanged(t, healthy, p)
			on := p.bridges[labBridge]
			if on.phase != k4allv1alpha1.NetworkPhaseFailed || !strings.Contains(on.message, tt.want) || !strings.HasSuffix(on.message, "; "+keptNote) ||
				!on.carries || !reflect.DeepEqual(on.uplink, []string{labNIC}) {
				t.Errorf("the bridge on the node: %+v", on)
			}
			internal := desiredIface(t, p, labBridge, "ovs-interface")
			if internal["state"] != nmstateUp || internal["ipv4"].(map[string]interface{})["enabled"] != true {
				t.Errorf("the node's addresses: %v", internal)
			}
			v := networkView{world: &networkWorld{nmstate: true, states: map[string]*networkState{"n1": node.state}},
				plan:     planNetwork([]k4allv1alpha1.NetworkBridge{b}, nil, []planNode{node}),
				decision: rolloutDecision{nodes: map[string]rolloutStep{"n1": {step: rolloutDone}}}}
			if entry, moving := v.bridgeOn(labBridge, "n1"); entry.Phase != k4allv1alpha1.NetworkPhaseFailed || !entry.CarriesNodeAddress || moving {
				t.Errorf("the status on the node: %+v, moving %v", entry, moving)
			}
		})
	}
}

// A bridge the node had before k4all, with a network's interface on it:
// a nodeSelector that is not valid leaves the interface where it is.
func TestPlan_UnplannableChangeOfAnAdoptedBridge(t *testing.T) {
	uplink := ethernet("ens19", off, off)
	uplink["controller"] = "brold"
	state := plainNode(ovsBridgeIface("brold", "up", "ens19", "brold", "mig"), ovsInternal("brold", "up", static4("192.0.2.20")),
		ovsInternal("mig", "up", static4("10.9.0.1")))
	state.current["interfaces"].([]interface{})[1] = uplink
	good := testBridge("brold", &k4allv1alpha1.BridgeUplink{DefaultRoute: true})
	mig := testNetwork("mig", "brold", 9, staticAccess("n1", "10.9.0.1/24"))
	first := planOne(t, []k4allv1alpha1.NetworkBridge{good}, []k4allv1alpha1.ClusterNetwork{mig}, state)
	node := planNode{name: "n1", kind: "worker", state: state, made: first.made, applied: first.intent}
	healthy := planOf([]k4allv1alpha1.NetworkBridge{good}, []k4allv1alpha1.ClusterNetwork{mig}, node)

	b := good
	b.Spec.NodeSelector = hostnameIn()
	p := planOf([]k4allv1alpha1.NetworkBridge{b}, []k4allv1alpha1.ClusterNetwork{mig}, node)
	unchanged(t, healthy, p)
	if on := p.bridges["brold"]; on.phase != k4allv1alpha1.NetworkPhaseFailed || !on.carries || !strings.HasSuffix(on.message, "; "+keptNote) {
		t.Errorf("the bridge on the node: %+v", on)
	}
}

// The NICs a node's bridge has stay its own while its plan fails, even
// before nmstate reports them as its ports: an older bridge that wants one
// fails, and does not take it.
func TestPlan_KeptBridgeKeepsItsNICs(t *testing.T) {
	old := metav1.NewTime(time.Unix(100, 0))
	young := metav1.NewTime(time.Unix(200, 0))
	mine := testBridge("brx", nics("ens19"))
	mine.CreationTimestamp = young
	node := appliedNode(t, []k4allv1alpha1.NetworkBridge{mine}, nil, plainNode())
	healthy := planOf([]k4allv1alpha1.NetworkBridge{mine}, nil, node)

	broken := mine
	broken.Spec.Uplink = nics("ens99")
	other := testBridge("bra", nics("ens19"))
	other.CreationTimestamp = old
	p := planOf([]k4allv1alpha1.NetworkBridge{broken, other}, nil, node)
	unchanged(t, healthy, p)
	if on := p.bridges["bra"]; on.phase != k4allv1alpha1.NetworkPhaseFailed || !strings.Contains(on.message, "ens19 is the uplink of the bridge brx already") {
		t.Errorf("the older bridge: %+v", on)
	}

	// A bridge's own NICs are no conflict for it: the bridge of the default
	// route, applied, while nmstate still reports the node as before.
	carrying := []k4allv1alpha1.NetworkBridge{testBridge(labBridge, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})}
	lag := planOf(carrying, nil, appliedNode(t, carrying, nil, plainNode()))
	if on := lag.bridges[labBridge]; on.phase != "" || lag.hash != planOne(t, carrying, nil, plainNode()).hash {
		t.Errorf("the bridge of the default route, applied: %+v", on)
	}
}

// An existing bridge moved to uplink.defaultRoute keeps its uplink only when
// the default route goes through the bridge already; else the change cannot
// be planned, and the node keeps the bridge as it is.
func TestPlan_ExistingBridgeMovedToTheDefaultRoute(t *testing.T) {
	defaultRoute := testBridge(labBridge, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})

	t.Run("a bridge on a NIC the default route does not go through", func(t *testing.T) {
		good := testBridge(labBridge, nics("ens19"))
		nic := ethernet("ens19", off, off)
		nic["controller"] = labBridge
		has := plainNode(ovsBridgeIface(labBridge, "up", "ens19"))
		has.current["interfaces"].([]interface{})[1] = nic
		node := appliedNode(t, []k4allv1alpha1.NetworkBridge{good}, nil, has)
		healthy := planOf([]k4allv1alpha1.NetworkBridge{good}, nil, node)
		p := planOf([]k4allv1alpha1.NetworkBridge{defaultRoute}, nil, node)
		unchanged(t, healthy, p)
		on := p.bridges[labBridge]
		if on.phase != k4allv1alpha1.NetworkPhaseFailed || on.carries || !reflect.DeepEqual(on.uplink, []string{"ens19"}) ||
			!strings.Contains(on.message, "the bridge has an uplink already (ens19), and the default route does not go through it: "+
				"delete the bridge and make it again with uplink.defaultRoute") ||
			!strings.HasSuffix(on.message, "; "+keptNote) {
			t.Errorf("the bridge on the node: %+v", on)
		}
	})
	t.Run("a bridge the default route goes through already", func(t *testing.T) {
		node := appliedNode(t, []k4allv1alpha1.NetworkBridge{testBridge(labBridge, nics("ens18"))}, nil, carryingNode())
		p := planOf([]k4allv1alpha1.NetworkBridge{defaultRoute}, nil, node)
		if on := p.bridges[labBridge]; on.phase != "" || !on.carries || !reflect.DeepEqual(on.uplink, []string{"ens18"}) {
			t.Errorf("the bridge on the node: %+v", on)
		}
		if p.intent.Bridges[0].Port != "ens18" || len(p.removing) != 0 {
			t.Errorf("intent %+v, removing %v", p.intent, p.removing)
		}
	})
	t.Run("a bridge nmstate reports before the move of the addresses", func(t *testing.T) {
		// The bridge has the NIC as its port; the NIC still has the
		// addresses and the default route.
		first := planOne(t, []k4allv1alpha1.NetworkBridge{defaultRoute}, nil, plainNode())
		midway := plainNode(ovsBridgeIface(labBridge, "up", "ens18"))
		node := planNode{name: "n1", kind: "worker", state: midway, made: first.made}
		p := planOf([]k4allv1alpha1.NetworkBridge{defaultRoute}, nil, node)
		if on := p.bridges[labBridge]; on.phase != "" || !on.carries || p.hash != first.hash {
			t.Errorf("the bridge on the node: %+v, hash %s -> %s", on, first.hash, p.hash)
		}
	})
	t.Run("a bridge with no uplink takes the default route's NIC", func(t *testing.T) {
		has := plainNode(ovsBridgeIface(labBridge, "up"))
		node := appliedNode(t, []k4allv1alpha1.NetworkBridge{testBridge(labBridge, nil)}, nil, has)
		p := planOf([]k4allv1alpha1.NetworkBridge{defaultRoute}, nil, node)
		if on := p.bridges[labBridge]; on.phase != "" || !on.carries || !reflect.DeepEqual(on.uplink, []string{"ens18"}) {
			t.Errorf("the bridge on the node: %+v", on)
		}
	})
}

// A bridge that is to take the node's addresses from a NIC waits for the
// CNI to know it (Cilium's devices): it says that it carries them, so that
// Cilium names it, keeps its NICs from other bridges, and the node keeps
// what it has meanwhile. A bridge that carries them already, or that takes
// a NIC without addresses, does not wait.
func TestPlan_BridgeTakingTheAddressesWaitsForTheCNI(t *testing.T) {
	const why = "waits for Cilium"
	wait := func(string) string { return why }
	node := func(state *networkState, made []string, applied nodeIntent) planNode {
		return planNode{name: "n1", kind: "worker", state: state, made: made, applied: applied, addressWait: wait}
	}
	defaultRoute := testBridge(labBridge, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})

	t.Run("a new bridge", func(t *testing.T) {
		other := testBridge("brother", nics("ens18"))
		other.CreationTimestamp = metav1.NewTime(time.Now().Add(time.Hour))
		stor := testNetwork("stor7", labBridge, 7, staticAccess("n1", "192.168.77.10/24"))
		p := planOf([]k4allv1alpha1.NetworkBridge{defaultRoute, other}, []k4allv1alpha1.ClusterNetwork{stor},
			node(plainNode(), nil, nodeIntent{}))
		on := p.bridges[labBridge]
		if on.phase != k4allv1alpha1.NetworkPhasePending || on.message != why || !on.carries || !reflect.DeepEqual(on.uplink, []string{"ens18"}) {
			t.Errorf("the bridge on the node: %+v", on)
		}
		if p.desired != nil || !p.intent.empty() {
			t.Errorf("the node changes: intent %+v", p.intent)
		}
		if on := p.bridges["brother"]; on.phase != k4allv1alpha1.NetworkPhaseFailed || !strings.Contains(on.message, "ens18 is the uplink of the bridge "+labBridge) {
			t.Errorf("the other bridge took the NIC: %+v", on)
		}
		if net := p.networks["stor7"]; net.phase != k4allv1alpha1.NetworkPhasePending || net.port ||
			net.message != "waits for the bridge "+labBridge+" on this node: "+why {
			t.Errorf("the network: %+v", net)
		}
	})
	t.Run("a bridge that carries the addresses already", func(t *testing.T) {
		first := planOne(t, []k4allv1alpha1.NetworkBridge{defaultRoute}, nil, plainNode())
		p := planOf([]k4allv1alpha1.NetworkBridge{defaultRoute}, nil, node(carryingNode(), first.made, first.intent))
		if on := p.bridges[labBridge]; on.phase != "" || !on.carries {
			t.Errorf("the bridge on the node: %+v", on)
		}
	})
	t.Run("a bridge on a NIC without addresses", func(t *testing.T) {
		p := planOf([]k4allv1alpha1.NetworkBridge{testBridge(labBridge, nics("ens19"))}, nil, node(plainNode(), nil, nodeIntent{}))
		if on := p.bridges[labBridge]; on.phase != "" || on.carries || p.intent.bridge(labBridge) == nil {
			t.Errorf("the bridge on the node: %+v", on)
		}
	})
	t.Run("a bridge the node has, moved to the NIC with the addresses", func(t *testing.T) {
		good := testBridge(labBridge, nil)
		stor := testNetwork("stor7", labBridge, 7, staticAccess("n1", "192.168.77.10/24"))
		has := plainNode(ovsBridgeIface(labBridge, "up", "stor7"), ovsInternal("stor7", "up", static4("192.168.77.10")))
		applied := appliedNode(t, []k4allv1alpha1.NetworkBridge{good}, []k4allv1alpha1.ClusterNetwork{stor}, has)
		applied.addressWait = wait
		healthy := planOf([]k4allv1alpha1.NetworkBridge{good}, []k4allv1alpha1.ClusterNetwork{stor}, applied)
		p := planOf([]k4allv1alpha1.NetworkBridge{defaultRoute}, []k4allv1alpha1.ClusterNetwork{stor}, applied)
		unchanged(t, healthy, p)
		if on := p.bridges[labBridge]; on.phase != k4allv1alpha1.NetworkPhasePending || on.message != why || !on.carries || !on.kept {
			t.Errorf("the bridge on the node: %+v", on)
		}
		if net := p.networks["stor7"]; net.phase != k4allv1alpha1.NetworkPhasePending || !net.port {
			t.Errorf("the network: %+v", net)
		}
	})
}

// bareBridge is p as k4all before v0.8.1 wrote the first NNCP of a bridge
// without an uplink: no port in the bridge's list, the port of its own name
// neither written nor remembered. nmstate gives the bridge that port.
func bareBridge(t *testing.T, p *nodePlan, bridge string) *nodePlan {
	t.Helper()
	out := *p
	out.desired = runtime.DeepCopyJSON(p.desired)
	written := out.desired["interfaces"].([]interface{})
	ifaces := make([]interface{}, 0, len(written))
	for _, i := range written {
		iface := i.(map[string]interface{})
		switch {
		case str(iface, "name") == bridge && str(iface, "type") == nmstateOVSInterface:
			continue
		case str(iface, "name") == bridge && str(iface, "type") == nmstateOVSBridge:
			br := iface["bridge"].(map[string]interface{})
			ports, _ := br["port"].([]interface{})
			br["port"] = slices.DeleteFunc(ports, func(port interface{}) bool { return str(port.(map[string]interface{}), "name") == bridge })
		}
		ifaces = append(ifaces, iface)
	}
	out.desired["interfaces"] = ifaces
	out.made = slices.DeleteFunc(slices.Clone(p.made), func(key string) bool { return key == ifaceKey(nmstateOVSInterface, bridge) })
	if len(bridgePorts(desiredIface(t, &out, bridge, nmstateOVSBridge))) != 0 {
		t.Fatalf("the bridge %s has ports: %v", bridge, out.desired)
	}
	return &out
}

// standaloneNode is before once nmstate applied p, where the bridges named
// have no port: nmstate gives such a bridge an internal interface of its own
// name, also when the NNCP does not name it.
func standaloneNode(t *testing.T, before *networkState, p *nodePlan, bridges ...string) *networkState {
	t.Helper()
	s := asReported(t, before, p)
	list := s.current["interfaces"].([]interface{})
	for _, name := range bridges {
		if s.iface(name, nmstateOVSBridge) == nil {
			t.Fatalf("the node as reported has no bridge %s: %v", name, list)
		}
		if slices.Contains(bridgePorts(s.iface(name, nmstateOVSBridge)), name) && s.iface(name, nmstateOVSInterface) != nil {
			// The NNCP named it.
			continue
		}
		for _, i := range list {
			if iface := i.(map[string]interface{}); str(iface, "name") == name && str(iface, "type") == nmstateOVSBridge {
				br := iface["bridge"].(map[string]interface{})
				ports, _ := br["port"].([]interface{})
				br["port"] = append([]interface{}{map[string]interface{}{"name": name}}, ports...)
			}
		}
		list = append(list, ovsInternal(name, "up", off))
	}
	s.current["interfaces"] = list
	if got := s.iface(bridges[0], nmstateOVSBridge); !slices.Contains(bridgePorts(got), bridges[0]) {
		t.Fatalf("the node as reported: %v", got)
	}
	return s
}

// removingInternal is p as k4all before v0.8.0 wrote it for a node whose
// bridge has a port of its own name: the port list without it, the interface
// removed, and remembered as made.
func removingInternal(t *testing.T, p *nodePlan, bridge string) *nodePlan {
	t.Helper()
	old := *p
	raw, err := json.Marshal(p.desired)
	if err != nil {
		t.Fatal(err)
	}
	old.desired = map[string]interface{}{}
	if err := json.Unmarshal(raw, &old.desired); err != nil {
		t.Fatal(err)
	}
	ifaces, _ := old.desired["interfaces"].([]interface{})
	for _, i := range ifaces {
		iface := i.(map[string]interface{})
		if str(iface, "name") != bridge || str(iface, "type") != nmstateOVSBridge {
			continue
		}
		br := iface["bridge"].(map[string]interface{})
		ports, _ := br["port"].([]interface{})
		br["port"] = slices.DeleteFunc(ports, func(port interface{}) bool { return str(port.(map[string]interface{}), "name") == bridge })
	}
	old.desired["interfaces"] = append(ifaces, map[string]interface{}{"name": bridge, "type": nmstateOVSInterface, "state": nmstateAbsent})
	if key := ifaceKey(nmstateOVSInterface, bridge); !slices.Contains(old.made, key) {
		old.made = append(slices.Clone(old.made), key)
		sort.Strings(old.made)
	}
	return &old
}

// removedBy are the interfaces a plan removes from the node.
func removedBy(p *nodePlan) []string {
	var out []string
	ifaces, _ := p.desired["interfaces"].([]interface{})
	for _, i := range ifaces {
		if iface := i.(map[string]interface{}); str(iface, "state") == nmstateAbsent {
			out = append(out, ifaceKey(str(iface, "type"), str(iface, "name")))
		}
	}
	return out
}

// entryOf is an entry of a plan's desiredState, byte for byte.
func entryOf(t *testing.T, p *nodePlan, name, kind string) string {
	t.Helper()
	raw, err := json.Marshal(desiredIface(t, p, name, kind))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// nmstate gives a bridge that is made with no port an internal interface of
// its own name, and that port holds the bridge: when it goes, the bridge goes
// and is made again, without the ports that pods have on it. k4all before
// v0.8.0 removed it at the first later change of the node (a second bridge,
// a network's node port): it counted the interface as its own and wrote
// "absent" for it, as no NNCP named it. Now the bridge keeps the port it
// has: the port list names it, nothing removes it, and it goes with the
// bridge. The hash, which says when a node's NNCP is written again, is as
// v0.7.5 computed it.
func TestPlan_ABridgeKeepsThePortOfItsOwnName(t *testing.T) {
	const name, hashOfV075 = "br-lab", "da1a3a1fd6a1eecd"
	bridgeKey, own := ifaceKey(nmstateOVSBridge, name), ifaceKey(nmstateOVSInterface, name)
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.10/24"))}
	port := networkInterfaceName("stor7")
	// The bridge as k4all before v0.8.1 made it.
	first := bareBridge(t, planOne(t, alone, nil, plainNode()), name)
	if first.hash != hashOfV075 {
		t.Fatalf("the first NNCP of the bridge: hash %s", first.hash)
	}
	has := standaloneNode(t, plainNode(), first, name)
	// applied: the node's NNCP does not name the bridge's own port (the
	// bridge's first, or one of k4all before v0.8.0); anchored: nmstate
	// applied one that names it.
	applied := func(state *networkState, p *nodePlan) planNode {
		return planNode{name: "n1", kind: nodeTypeWorker, state: state, made: p.made, applied: p.intent}
	}
	anchored := func(state *networkState, p *nodePlan) planNode {
		n := applied(state, p)
		n.anchored = []string{name}
		return n
	}
	kept := func(t *testing.T, p *nodePlan, ports ...string) {
		t.Helper()
		if got := bridgePorts(desiredIface(t, p, name, nmstateOVSBridge)); !reflect.DeepEqual(got, ports) {
			t.Errorf("the bridge's ports: %v, want %v", got, ports)
		}
		if gone := removedBy(p); len(gone) != 0 || len(p.removing) != 0 {
			t.Errorf("removed from the node: %v (%v)", gone, p.removing)
		}
		if slices.Contains(ovsInternals(p.desired), name) {
			t.Errorf("the NNCP writes the bridge's own interface: %v", p.desired["interfaces"])
		}
	}

	t.Run("nothing changes", func(t *testing.T) {
		for _, node := range []planNode{applied(has, first), anchored(has, first)} {
			p := planOf(alone, nil, node)
			kept(t, p, name)
			if p.hash != hashOfV075 || !reflect.DeepEqual(p.made, []string{bridgeKey, own}) {
				t.Errorf("hash %s, made %v", p.hash, p.made)
			}
		}
	})
	t.Run("a network's node port", func(t *testing.T) {
		kept(t, planOf(alone, networks, anchored(has, first)), name, port)
		// Before nmstate applied an NNCP that names the bridge's own port,
		// the NNCP names it and nothing else: the node port follows.
		p := planOf(alone, networks, applied(has, first))
		kept(t, p, name)
		if !reflect.DeepEqual(p.anchoring, []string{name}) || p.writes(port, nmstateOVSInterface) || slices.Contains(p.made, ifaceKey(nmstateOVSInterface, port)) {
			t.Errorf("anchoring %v, made %v: %v", p.anchoring, p.made, p.desired["interfaces"])
		}
	})
	t.Run("an MTU", func(t *testing.T) {
		// The MTU of a bridge is that of its uplink and of the interface
		// that has the node's addresses: this bridge has neither, and its
		// own port is not written.
		withMTU := testBridge(name, nil)
		withMTU.Spec.MTU = ptr.To(int32(1400))
		p := planOf([]k4allv1alpha1.NetworkBridge{withMTU}, nil, applied(has, first))
		kept(t, p, name)
		if ifaces := p.desired["interfaces"].([]interface{}); p.hash == hashOfV075 || len(ifaces) != 1 {
			t.Errorf("hash %s, written: %v", p.hash, ifaces)
		}
	})
	t.Run("a second bridge, while the first has a network", func(t *testing.T) {
		withNetwork := planOf(alone, networks, anchored(has, first))
		node := anchored(asReported(t, has, withNetwork), withNetwork)
		before := planOf(alone, networks, node)
		second := planOf(append(slices.Clone(alone), testBridge("br-f1", nil)), networks, node)
		kept(t, second, name, port)
		if before.hash != withNetwork.hash || second.hash == before.hash {
			t.Fatalf("hashes: %s, then %s, with the second bridge %s", withNetwork.hash, before.hash, second.hash)
		}
		for _, entry := range [][2]string{{name, nmstateOVSBridge}, {port, nmstateOVSInterface}} {
			if was, is := entryOf(t, before, entry[0], entry[1]), entryOf(t, second, entry[0], entry[1]); was != is {
				t.Errorf("%s %s is written differently with the second bridge:\n%s\n%s", entry[1], entry[0], was, is)
			}
		}
	})
	t.Run("an interface of that name on another bridge", func(t *testing.T) {
		// Not this bridge's port: the bridge does not take it.
		other := asReported(t, plainNode(), first)
		other.current["interfaces"] = append(other.current["interfaces"].([]interface{}),
			ovsBridgeIface("br-hand", "up", name), ovsInternal(name, "up", off))
		p := planOf(alone, nil, applied(other, first))
		if ports := bridgePorts(desiredIface(t, p, name, nmstateOVSBridge)); len(ports) != 0 {
			t.Errorf("the bridge's ports: %v", ports)
		}
	})
	t.Run("the bridge is deleted", func(t *testing.T) {
		// Its first NNCP does not remember the port: the bridge is removed,
		// as before, and its port goes with it.
		if gone := removedBy(planOf(nil, nil, applied(has, first))); !reflect.DeepEqual(gone, []string{bridgeKey}) {
			t.Errorf("removed from the node, after the first NNCP: %v", gone)
		}
		// A later NNCP remembers it, and both are removed, as the bridge
		// and the interface of one that has the node's addresses are.
		later := planOf(alone, networks, anchored(has, first))
		if gone := removedBy(planOf(nil, networks[:0], applied(asReported(t, has, later), later))); !reflect.DeepEqual(gone,
			[]string{bridgeKey, own, ifaceKey(nmstateOVSInterface, port)}) {
			t.Errorf("removed from the node, after a later NNCP: %v", gone)
		}
	})
	t.Run("a bridge an older k4all took the port from", func(t *testing.T) {
		old := removingInternal(t, planOf(alone, networks, anchored(has, first)), name)
		hit := asReported(t, has, old)
		if hit.iface(name, nmstateOVSInterface) != nil || !reflect.DeepEqual(bridgePorts(hit.iface(name, nmstateOVSBridge)), []string{port}) {
			t.Fatalf("the node after that NNCP: %v", hit.current["interfaces"])
		}
		// Its next NNCP gives it a port of its own name again, and takes
		// nothing; no NNCP is written for that alone (the same hash).
		p := planOf(alone, networks, applied(hit, old))
		kept(t, p, name, port)
		if p.hash != old.hash || desiredIface(t, p, name, nmstateOVSInterface)["state"] != nmstateUp || p.writes(port, nmstateOVSInterface) {
			t.Errorf("hash %s, want %s; written %v", p.hash, old.hash, p.desired["interfaces"])
		}
	})
}

// A bridge that takes the node's addresses is written as it was before a
// bridge kept the port of its own name: at the move, and once it has them.
func TestPlan_ABridgeWithTheNodesAddressesIsWrittenAsBefore(t *testing.T) {
	bridges := []k4allv1alpha1.NetworkBridge{testBridge(labBridge, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})}
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", labBridge, 7, staticAccess("n1", "192.168.77.10/24"))}
	sum := func(p *nodePlan) string {
		raw, err := json.Marshal(p.desired)
		if err != nil {
			t.Fatal(err)
		}
		return hashHex(raw, 16)
	}
	move := planOne(t, bridges, networks, plainNode())
	settled := planOf(bridges, networks, appliedNode(t, bridges, networks, carryingNode()))
	if got := []string{sum(move), sum(settled)}; !reflect.DeepEqual(got, []string{"25defa335057f23b", "d36ae7fe23c60aeb"}) {
		t.Errorf("the desiredState of the move, and of the bridge once it has the addresses: %v", got)
	}
}

// While nmstate applies a node's NNCP, and a moment longer, a bridge may
// carry the node's addresses though the node shows them nowhere. That is
// said only of a bridge the NNCP gives the addresses: not of one without an
// uplink, which has an internal interface too (nmstate's), and not of one
// whose internal interface an NNCP of k4all before v0.8.0 removed. Cilium's
// devices are the bridges that carry an address: any other bridge entered
// them for the time of its apply, and its leaving restarted the agents.
func TestPlan_OnlyABridgeGivenTheNodesAddressesCarriesThemInFlight(t *testing.T) {
	alone := []k4allv1alpha1.NetworkBridge{testBridge(labBridge, nil)}
	first := bareBridge(t, planOne(t, alone, nil, plainNode()), labBridge)
	has := standaloneNode(t, plainNode(), first, labBridge)
	inFlight := func(state *networkState, written *nodePlan) planNode {
		return planNode{name: "n1", kind: nodeTypeWorker, state: state, made: written.made, asked: &written.intent,
			internals: ovsInternals(written.desired)}
	}

	t.Run("a new bridge without an uplink", func(t *testing.T) {
		for name, state := range map[string]*networkState{"before nmstate made it": plainNode(), "once nmstate made it": has} {
			p := planOf(alone, nil, inFlight(state, first))
			if on := p.bridges[labBridge]; on.phase != "" || on.carries || p.hash != first.hash {
				t.Errorf("%s: %+v, hash %s, want %s", name, on, p.hash, first.hash)
			}
		}
	})
	t.Run("a bridge on a NIC without the node's addresses", func(t *testing.T) {
		bridges := []k4allv1alpha1.NetworkBridge{testBridge(labBridge, nics("ens19"))}
		written := planOne(t, bridges, nil, plainNode())
		p := planOf(bridges, nil, inFlight(asReported(t, plainNode(), written), written))
		if on := p.bridges[labBridge]; on.phase != "" || on.carries || p.hash != written.hash {
			t.Errorf("the bridge on the node: %+v, hash %s, want %s", on, p.hash, written.hash)
		}
	})
	t.Run("a bridge whose internal interface an older k4all removed", func(t *testing.T) {
		networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", labBridge, 7, staticAccess("n1", "192.168.77.10/24"))}
		written := removingInternal(t, planOne(t, alone, networks, has, first.made...), labBridge)
		hit := asReported(t, has, written)
		if hit.iface(labBridge, nmstateOVSInterface) != nil || hit.iface(labBridge, nmstateOVSBridge) == nil {
			t.Fatalf("the node after that NNCP: %v", hit.current["interfaces"])
		}
		p := planOf(alone, networks, inFlight(hit, written))
		if on := p.bridges[labBridge]; on.phase != "" || on.carries || p.hash != written.hash {
			t.Errorf("the bridge on the node: %+v, hash %s, want %s", on, p.hash, written.hash)
		}
	})
	t.Run("a bridge that takes the node's addresses", func(t *testing.T) {
		bridges := []k4allv1alpha1.NetworkBridge{testBridge(labBridge, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})}
		written := planOne(t, bridges, nil, plainNode())
		// The NIC gave the addresses, the bridge has none yet.
		nowhere := carryingNode()
		for _, i := range nowhere.current["interfaces"].([]interface{}) {
			if iface := i.(map[string]interface{}); str(iface, "type") == nmstateOVSInterface {
				iface["ipv4"], iface["ipv6"] = off, off
			}
		}
		node := inFlight(nowhere, written)
		if on := planOf(bridges, nil, node).bridges[labBridge]; on.phase != "" || !on.carries {
			t.Errorf("while nmstate moves them: %+v", on)
		}
		// Not by what the node remembers as made: by what the NNCP writes.
		node.internals = nil
		if on := planOf(bridges, nil, node).bridges[labBridge]; on.carries {
			t.Errorf("with an NNCP that does not write the bridge's interface: %+v", on)
		}
		node = inFlight(nowhere, written)
		node.asked = nil
		if on := planOf(bridges, nil, node).bridges[labBridge]; on.carries {
			t.Errorf("with no apply under way: %+v", on)
		}
	})
}

// asReported is the node nmstate reports once it applied a plan: what the
// desiredState has, over what the node had.
func asReported(t *testing.T, before *networkState, p *nodePlan) *networkState {
	t.Helper()
	desired, _ := p.desired["interfaces"].([]interface{})
	list, _ := before.current["interfaces"].([]interface{})
	same := func(a, b interface{}) bool {
		x, y := a.(map[string]interface{}), b.(map[string]interface{})
		return str(x, "name") == str(y, "name") && str(x, "type") == str(y, "type")
	}
	var out []interface{}
	for _, d := range desired {
		iface := map[string]interface{}{}
		for _, old := range list {
			if same(d, old) {
				for k, v := range old.(map[string]interface{}) {
					iface[k] = v
				}
			}
		}
		for k, v := range d.(map[string]interface{}) {
			iface[k] = v
		}
		if iface["state"] != nmstateAbsent {
			out = append(out, iface)
		}
	}
	for _, old := range list {
		if !slices.ContainsFunc(desired, func(d interface{}) bool { return same(d, old) }) {
			out = append(out, old)
		}
	}
	current := map[string]interface{}{}
	for k, v := range before.current {
		current[k] = v
	}
	current["interfaces"] = out
	raw, err := json.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}
	reported := &networkState{}
	if err := json.Unmarshal(raw, &reported.current); err != nil {
		t.Fatal(err)
	}
	return reported
}

// A node whose Node object was deleted registers again while its host runs:
// its NNCP is gone, and the markers on the node say what k4all made there.
func TestPlan_RejoiningNodeIsKnownByItsMarkers(t *testing.T) {
	bridges := []k4allv1alpha1.NetworkBridge{testBridge(labBrlab, nics("ens19", "ens20"))}
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", labBrlab, 7, staticAccess("n1", "192.168.77.10/24"))}
	first := planOne(t, bridges, networks, plainNode())
	has := asReported(t, plainNode(), first)

	t.Run("it is what it was", func(t *testing.T) {
		p := planOne(t, bridges, networks, has)
		if on := p.bridges[labBrlab]; on.phase != "" || on.bond != labBond {
			t.Errorf("the bridge: %+v", on)
		}
		if on := p.networks["stor7"]; on.phase != "" || !on.port {
			t.Errorf("the network: %+v", on)
		}
		if !reflect.DeepEqual(p.made, first.made) || p.hash != first.hash || len(p.removing) != 0 {
			t.Errorf("made %v, want %v; removing %v", p.made, first.made, p.removing)
		}
	})
	t.Run("a spec that cannot be planned removes nothing", func(t *testing.T) {
		bad := []k4allv1alpha1.NetworkBridge{testBridge(labBrlab, nics("ens99"))}
		p := planOne(t, bad, networks, has)
		if on := p.bridges[labBrlab]; on.phase != k4allv1alpha1.NetworkPhaseFailed || on.reason != k4allv1alpha1.NetworkReasonKeepsCurrent {
			t.Errorf("the bridge: %+v", on)
		}
		if p.desired != nil || len(p.removing) != 0 {
			t.Errorf("the node changes: removing %v", p.removing)
		}
	})
	t.Run("a node out of the nodeSelector loses it", func(t *testing.T) {
		out := testBridge(labBrlab, nics("ens19", "ens20"))
		out.Spec.NodeSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"storage": "yes"}}
		p := planOne(t, []k4allv1alpha1.NetworkBridge{out}, networks, has)
		if !reflect.DeepEqual(p.removing, first.made) {
			t.Errorf("removing %v, want %v", p.removing, first.made)
		}
	})
	t.Run("what no object names stays", func(t *testing.T) {
		if p := planOne(t, nil, nil, has); p.desired != nil || len(p.removing) != 0 {
			t.Errorf("the node changes: removing %v", p.removing)
		}
	})
	t.Run("a bridge that has the node's address keeps it", func(t *testing.T) {
		carrying := asReported(t, plainNode(), planOne(t, []k4allv1alpha1.NetworkBridge{mainBridge()}, nil, plainNode()))
		carrying.current["routes"] = map[string]interface{}{"running": []interface{}{defaultRoute(labBridge, "192.0.2.1")}}
		p := planOne(t, []k4allv1alpha1.NetworkBridge{mainBridge()}, nil, carrying)
		if on := p.bridges[labBridge]; on.phase != "" || !on.carries || !reflect.DeepEqual(on.uplink, []string{labNIC}) {
			t.Errorf("the bridge: %+v", on)
		}
		if v4 := desiredIface(t, p, labBridge, nmstateOVSInterface)["ipv4"]; !strings.Contains(toJSON(v4), "192.0.2.10") {
			t.Errorf("the bridge's address: %v", v4)
		}
	})
}

func toJSON(v interface{}) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// A node that left the cluster and joins again with what k4all made, but
// no NNCP (it went with the node) and no markers (an older operator made
// it): nothing of it changes. Its bridge is
// Adopted, left as it is; its network interface on it is one k4all does
// not know (it fails, and stays as it is).
func TestPlan_RejoiningNodeKeepsWhatItHas(t *testing.T) {
	good := testBridge(labBrlab, nics("ens19"))
	stor := testNetwork("stor7", labBrlab, 7, staticAccess("n1", "192.168.77.10/24"))
	nic := ethernet("ens19", off, off)
	nic["controller"] = labBrlab
	has := plainNode(ovsBridgeIface(labBrlab, "up", "ens19", "stor7"), ovsInternal("stor7", "up", static4("192.168.77.10")))
	has.current["interfaces"].([]interface{})[1] = nic
	p := planOf([]k4allv1alpha1.NetworkBridge{good}, []k4allv1alpha1.ClusterNetwork{stor},
		planNode{name: "n1", kind: "worker", state: has, labels: map[string]string{"kubernetes.io/hostname": "n1"}})
	if on := p.bridges[labBrlab]; on.phase != k4allv1alpha1.NetworkPhaseAdopted || !reflect.DeepEqual(on.uplink, []string{"ens19"}) {
		t.Errorf("the bridge: %+v", on)
	}
	if net := p.networks["stor7"]; net.phase != k4allv1alpha1.NetworkPhaseFailed || !strings.Contains(net.message, "has an interface named stor7 already") {
		t.Errorf("the network: %+v", net)
	}
	if len(p.removing) != 0 || !p.intent.empty() || p.desired != nil {
		t.Errorf("the node changes: removing %v, intent %+v", p.removing, p.intent)
	}
}

// portsOf are the uplink and the NICs of each controller in a desiredState,
// as nmstate reads them: a NIC in two port lists is refused by nmstate.
func portsOf(p *nodePlan) map[string]string {
	out := map[string]string{}
	list, _ := p.desired["interfaces"].([]interface{})
	for _, i := range list {
		iface := i.(map[string]interface{})
		if iface["state"] == nmstateAbsent {
			continue
		}
		for _, port := range ifacePorts(iface) {
			out[port] += str(iface, "name") + ";"
		}
	}
	return out
}

// next is the node once nmstate applied p on it.
func next(t *testing.T, node planNode, p *nodePlan) planNode {
	t.Helper()
	node.state, node.made, node.applied = asReported(t, node.state, p), p.made, p.intent
	return node
}

// The uplink of a bridge goes from one NIC to a bond of it and another, to
// another bond, and back: its NICs are its own wherever they are, each in
// one port list, and the NIC left behind in none.
func TestPlan_UplinkFromANICToABondAndBack(t *testing.T) {
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", labBrlab, 7, staticAccess("n1", "192.168.77.10/24"))}
	plan := func(node planNode, uplink *k4allv1alpha1.BridgeUplink) *nodePlan {
		t.Helper()
		p := planOf([]k4allv1alpha1.NetworkBridge{testBridge(labBrlab, uplink)}, networks, node)
		if on := p.bridges[labBrlab]; on.phase != "" {
			t.Fatalf("the bridge: %+v", on)
		}
		if !p.networks["stor7"].port {
			t.Fatal("the network left the bridge")
		}
		return p
	}
	check := func(p *nodePlan, ports map[string]string, removing []string) {
		t.Helper()
		if got := portsOf(p); !reflect.DeepEqual(got, ports) {
			t.Errorf("ports %v, want %v", got, ports)
		}
		if !slices.Equal(p.removing, removing) {
			t.Errorf("removing %v, want %v", p.removing, removing)
		}
	}
	node := planNode{name: "n1", kind: nodeTypeWorker, state: plainNode()}
	node = next(t, node, plan(node, nics("ens19")))

	bonded := plan(node, nics("ens19", "ens20"))
	check(bonded, map[string]string{"ens19": labBond + ";", "ens20": labBond + ";", labBond: "brlab;", "stor7": "brlab;"}, nil)
	if nic := desiredIface(t, bonded, "ens19", nmstateEthernet); nic["controller"] != nil {
		t.Errorf("a NIC in a port list names no controller of its own: %v", nic)
	}
	node = next(t, node, bonded)

	renamed := plan(node, &k4allv1alpha1.BridgeUplink{Interfaces: []string{"ens19", "ens20"}, Bond: &k4allv1alpha1.BridgeBond{Name: "bond1"}})
	check(renamed, map[string]string{"ens19": "bond1;", "ens20": "bond1;", "bond1": "brlab;", "stor7": "brlab;"}, []string{"bond/" + labBond})
	node = next(t, node, renamed)

	single := plan(node, nics("ens20"))
	check(single, map[string]string{"ens20": "brlab;", "stor7": "brlab;"}, []string{"bond/bond1"})
	freed := desiredIface(t, single, "ens19", nmstateEthernet)
	if freed["state"] != nmstateUp || freed["controller"] != "" || !reflect.DeepEqual(freed["ipv4"], ipOff()) {
		t.Errorf("the NIC left behind: %v", freed)
	}
	node = next(t, node, single)
	check(plan(node, nics("ens20")), map[string]string{"ens20": "brlab;", "stor7": "brlab;"}, nil)

	// The bridge that has the node's address keeps its uplink.
	b := mainBridge()
	carrying := planNode{name: "n1", kind: nodeTypeWorker, state: plainNode()}
	first := planOf([]k4allv1alpha1.NetworkBridge{b}, nil, carrying)
	carrying = next(t, carrying, first)
	b.Spec.Uplink = nics(labNIC, "ens20")
	if on := planOf([]k4allv1alpha1.NetworkBridge{b}, nil, carrying).bridges[labBridge]; on.phase != k4allv1alpha1.NetworkPhaseFailed ||
		!strings.Contains(on.message, "carries the node's addresses, so its uplink") {
		t.Errorf("a bridge that carries the address: %+v", on)
	}
}

// jumbo is a bridge with an MTU of 9000, or without one.
func jumbo(uplink *k4allv1alpha1.BridgeUplink, on bool) []k4allv1alpha1.NetworkBridge {
	b := testBridge(labBrlab, uplink)
	if on {
		mtu := int32(9000)
		b.Spec.MTU = &mtu
	}
	return []k4allv1alpha1.NetworkBridge{b}
}

// withMTUs gives the node's NICs their MTU, as nmstate reports it.
func withMTUs(s *networkState, mtus map[string]int64) *networkState {
	for _, i := range s.current["interfaces"].([]interface{}) {
		iface := i.(map[string]interface{})
		if mtu := mtus[str(iface, "name")]; mtu > 0 {
			iface["mtu"] = mtu
		}
	}
	return s
}

// mtusOf are the MTUs the node has once a plan is applied, or the
// desiredState names.
func mtusOf(s *networkState, names ...string) map[string]int64 {
	out := map[string]int64{}
	for _, name := range names {
		for _, i := range s.named(name) {
			if mtu, ok := num(i, "mtu"); ok {
				out[name] = mtu
			}
		}
	}
	return out
}

// A NIC gets back the MTU it had, when the bridge drops its MTU (or the
// change is undone) and when it goes, however the operator knows of it: from
// the NNCP, or from the node alone when the NNCP went with the Node.
func TestPlan_NICsGetTheirMTUBack(t *testing.T) {
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", labBrlab, 7, staticAccess("n1", "192.168.77.10/24"))}
	fresh := func() planNode {
		return planNode{name: "n1", kind: nodeTypeWorker, state: withMTUs(plainNode(), map[string]int64{"ens18": 1500, "ens19": 1500, "ens20": 1400})}
	}
	apply := func(node planNode, bridges []k4allv1alpha1.NetworkBridge, networks []k4allv1alpha1.ClusterNetwork) planNode {
		t.Helper()
		p := planOf(bridges, networks, node)
		node = next(t, node, p)
		node.mtus, node.mtusApplied = p.mtus, true
		return node
	}
	want := func(node planNode, mtus map[string]int64) {
		t.Helper()
		if got := mtusOf(node.state, sortedKeys(mtus)...); !reflect.DeepEqual(got, mtus) {
			t.Errorf("MTUs %v, want %v", got, mtus)
		}
	}
	bond := nics("ens19", "ens20")
	big := map[string]int64{"ens19": 9000, "ens20": 9000, labBond: 9000, "stor7": 9000}
	own := map[string]int64{"ens19": 1500, "ens20": 1400}
	for name, forget := range map[string]func(planNode) planNode{
		"as the NNCP says": func(n planNode) planNode { return n },
		"as the node says": func(n planNode) planNode {
			return planNode{name: n.name, kind: n.kind, state: n.state}
		},
	} {
		t.Run(name, func(t *testing.T) {
			made := apply(fresh(), jumbo(bond, true), networks)
			want(made, big)
			// Planned again, the record is what it was.
			made = apply(made, jumbo(bond, true), networks)

			dropped := apply(forget(made), jumbo(bond, false), networks)
			want(dropped, map[string]int64{"ens19": 1500, "ens20": 1400, labBond: 1400, "stor7": 1400})
			if p := planOf(jumbo(bond, false), networks, dropped); len(p.mtus) != 0 || desiredIface(t, p, "ens19", nmstateEthernet)["mtu"] != nil {
				t.Errorf("k4all still sets the MTU: %v", toJSON(p.desired))
			}
			// It can be set again, from what the NIC has.
			want(apply(apply(dropped, jumbo(bond, true), networks), jumbo(bond, false), networks), own)

			single := apply(forget(made), jumbo(nics("ens19"), true), networks)
			want(single, map[string]int64{"ens19": 9000, "ens20": 1400, "stor7": 9000})

			// Out of the nodeSelector, as deleted.
			gone := jumbo(bond, true)
			gone[0].Spec.NodeSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"storage": "yes"}}
			want(apply(forget(made), gone, nil), own)
		})
	}

	t.Run("a bridge that carries the node's address", func(t *testing.T) {
		b := mainBridge()
		mtu := int32(9000)
		b.Spec.MTU = &mtu
		node := apply(fresh(), []k4allv1alpha1.NetworkBridge{b}, nil)
		want(node, map[string]int64{labNIC: 9000, labBridge: 9000})
		want(apply(node, nil, nil), map[string]int64{labNIC: 1500})
		b.Spec.MTU = nil
		want(apply(node, []k4allv1alpha1.NetworkBridge{b}, nil), map[string]int64{labNIC: 1500, labBridge: 1500})
	})
	t.Run("a NIC whose MTU nobody recorded is left alone", func(t *testing.T) {
		node := apply(fresh(), jumbo(nics("ens19"), true), nil)
		node.mtus = nil
		p := planOf(jumbo(nics("ens19"), true), nil, node)
		if len(p.mtus) != 0 {
			t.Errorf("k4all's own MTU is recorded as the NIC's: %v", p.mtus)
		}
		if p := planOf(jumbo(nics("ens19"), false), nil, node); desiredIface(t, p, "ens19", nmstateEthernet)["mtu"] != nil {
			t.Errorf("an MTU is made up: %v", toJSON(p.desired))
		}
	})
}

// While nmstate applies a bridge, the node's state may be read half done: the
// bridge has the node's addresses, and its uplink is not among its ports yet.
// Nobody changed the uplink, so the plan stays as it is; an edit that does
// change it is still refused, and so is such a state that no apply explains.
func TestPlan_HalfAppliedBridgeIsNotRefused(t *testing.T) {
	bridges := []k4allv1alpha1.NetworkBridge{mainBridge()}
	first := planOne(t, bridges, nil, plainNode())
	halfDone := func() *networkState {
		s := carryingNode()
		for _, i := range s.current["interfaces"].([]interface{}) {
			iface := i.(map[string]interface{})
			switch {
			case str(iface, "name") == labNIC:
				delete(iface, "controller")
			case str(iface, "type") == nmstateOVSBridge:
				iface["bridge"].(map[string]interface{})["port"] = []interface{}{map[string]interface{}{"name": labBridge}}
			}
		}
		return s
	}
	oldRoute := halfDone()
	oldRoute.current["routes"] = plainNode().current["routes"]
	noBridge := halfDone()
	noBridge.current["interfaces"] = slices.DeleteFunc(noBridge.current["interfaces"].([]interface{}), func(i interface{}) bool {
		return str(i.(map[string]interface{}), "type") == nmstateOVSBridge
	})
	noAddress := halfDone()
	for _, i := range noAddress.current["interfaces"].([]interface{}) {
		if iface := i.(map[string]interface{}); str(iface, "type") == nmstateOVSInterface {
			iface["ipv4"], iface["ipv6"] = off, off
		}
	}
	for name, state := range map[string]*networkState{"the route on the bridge": halfDone(), "the route still on the NIC": oldRoute,
		"the bridge not listed yet": noBridge, "the addresses nowhere": noAddress} {
		node := planNode{name: "n1", kind: nodeTypeWorker, state: state, made: first.made, asked: &first.intent, internals: ovsInternals(first.desired)}
		p := planOf(bridges, nil, node)
		if on := p.bridges[labBridge]; on.phase != "" || !on.carries || p.hash != first.hash {
			t.Errorf("%s: %+v, hash %s, want %s", name, on, p.hash, first.hash)
		}
	}

	node := planNode{name: "n1", kind: nodeTypeWorker, state: halfDone(), made: first.made, asked: &first.intent, internals: ovsInternals(first.desired)}
	other := planOf([]k4allv1alpha1.NetworkBridge{testBridge(labBridge, nics("ens19"))}, nil, node)
	if on := other.bridges[labBridge]; on.phase != k4allv1alpha1.NetworkPhaseFailed || !strings.Contains(on.message, "its uplink (ens18) cannot change") {
		t.Errorf("another uplink meanwhile: %+v", on)
	}
	node.asked = nil
	if on := planOf(bridges, nil, node).bridges[labBridge]; on.phase != k4allv1alpha1.NetworkPhaseFailed {
		t.Errorf("with no apply that explains it: %+v", on)
	}
}
