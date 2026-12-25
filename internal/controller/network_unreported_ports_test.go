package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// What a lab's node reported of a bridge whose apply nmstate failed in
// rounds, from its raw NodeNetworkState (nmstate 2.2.62 in the handler; the
// address is not the lab's, and the port's MAC and ethtool sections are
// left out). At rest the bridge lists the network's node port and two
// pods' ports. Inside a round its entry has no "bridge" section and no
// "ovs-db" at all, and the node reports no interface of the network: 411 of
// 548 reports in fifteen rounds were so, none had a null or an empty list,
// and none lacked the bridge.
const (
	seenBridgeAtRest = `{"bridge": {"options": {"datapath": "", "fail-mode": "", "mcast-snooping-enable": false, "rstp": false, "stp": {"enabled": false}},
		"port": [{"name": "stor7", "vlan": {"mode": "access", "tag": 7}},
			{"name": "veth80f296c8", "vlan": {"mode": "trunk", "tag": 0, "trunk-tags": []}},
			{"name": "veth938da39f", "vlan": {"mode": "trunk", "tag": 0, "trunk-tags": []}}]},
		"identifier": "name", "ipv4": {"auto-route-metric": -1, "dhcp": false, "enabled": false, "prefix-route-metric": -1},
		"ipv6": {"auto-route-metric": -1, "autoconf": false, "dhcp": false, "enabled": false}, "lldp": {"enabled": false},
		"name": "br-lab", "ovs-db": {"external_ids": {"k4all-made": "NetworkBridge"}, "other_config": {}},
		"profile-name": "br-lab-br", "state": "up", "type": "ovs-bridge", "wait-ip": "any"}`
	seenBridgeInARound = `{"identifier": "name", "ipv4": {"auto-route-metric": -1, "dhcp": false, "enabled": false, "prefix-route-metric": -1},
		"ipv6": {"auto-route-metric": -1, "autoconf": false, "dhcp": false, "enabled": false}, "lldp": {"enabled": false},
		"name": "br-lab", "profile-name": "br-lab-br", "state": "up", "type": "ovs-bridge", "wait-ip": "any"}`
	seenNodePort = `{"accept-all-mac-addresses": false, "controller": "br-lab", "identifier": "name",
		"ipv4": {"address": [{"ip": "192.168.77.10", "prefix-length": 24}], "auto-route-metric": -1, "dhcp": false, "enabled": true,
			"forwarding": true, "prefix-route-metric": -1},
		"ipv6": {"enabled": false}, "lldp": {"enabled": false}, "max-mtu": 65535, "min-mtu": 68, "mptcp": {"address-flags": []}, "mtu": 1500,
		"name": "stor7", "ovs-db": {"external_ids": {"k4all-made": "ClusterNetwork"}, "other_config": {}},
		"profile-name": "stor7-if", "state": "up", "type": "ovs-interface", "wait-ip": "any"}`
)

// seenIface is one of those entries, for a bridge of another name.
func seenIface(t *testing.T, raw, bridge string) map[string]interface{} {
	t.Helper()
	var iface map[string]interface{}
	if err := json.Unmarshal([]byte(strings.ReplaceAll(raw, "br-lab", bridge)), &iface); err != nil {
		t.Fatal(err)
	}
	return iface
}

// asSeenInARound is the node of state as the lab's node reported it from
// inside a failing round: the bridge's entry is the one seen then, with no
// "bridge" section, and none of the bridge's internal ports is reported.
func asSeenInARound(t *testing.T, state *networkState, bridge string) *networkState {
	t.Helper()
	out := withoutPortList(t, state, bridge, false)
	list := out.current["interfaces"].([]interface{})
	for i := range list {
		if iface := list[i].(map[string]interface{}); str(iface, "type") == nmstateOVSBridge && str(iface, "name") == bridge {
			list[i] = seenIface(t, seenBridgeInARound, bridge)
		}
	}
	if got := out.iface(bridge, nmstateOVSBridge); got == nil || got["bridge"] != nil || got["ovs-db"] != nil {
		t.Fatalf("the report: %v", list)
	}
	return out
}

// copyOfState is a node's state that shares nothing with state.
func copyOfState(t *testing.T, state *networkState) *networkState {
	t.Helper()
	raw, err := json.Marshal(state.current)
	if err != nil {
		t.Fatal(err)
	}
	out := &networkState{}
	if err := json.Unmarshal(raw, &out.current); err != nil {
		t.Fatal(err)
	}
	return out
}

// withoutPortList is the node of state as one was seen to report it from
// inside a failing apply: the bridge listed with no list of ports (null, or
// not there at all), and none of the internal ports NetworkManager has on
// it. Everything else is as in state.
func withoutPortList(t *testing.T, state *networkState, bridge string, null bool) *networkState {
	t.Helper()
	out := copyOfState(t, state)
	ports := bridgePorts(out.iface(bridge, nmstateOVSBridge))
	reported := out.current["interfaces"].([]interface{})
	list := make([]interface{}, 0, len(reported))
	for _, i := range reported {
		iface := i.(map[string]interface{})
		switch {
		case str(iface, "type") == nmstateOVSInterface && slices.Contains(ports, str(iface, "name")):
			continue
		case str(iface, "type") == nmstateOVSBridge && str(iface, "name") == bridge:
			br := iface["bridge"].(map[string]interface{})
			delete(br, "port")
			if null {
				br["port"] = nil
			}
		}
		list = append(list, iface)
	}
	out.current["interfaces"] = list
	return out
}

// withoutPort is the node of state where a bridge has lost a port: it is
// not in the bridge's list, and the node has no such interface.
func withoutPort(t *testing.T, state *networkState, bridge, port string) *networkState {
	t.Helper()
	out := copyOfState(t, state)
	reported := out.current["interfaces"].([]interface{})
	list := make([]interface{}, 0, len(reported))
	for _, i := range reported {
		iface := i.(map[string]interface{})
		switch {
		case str(iface, "type") == nmstateOVSInterface && str(iface, "name") == port:
			continue
		case str(iface, "type") == nmstateOVSBridge && str(iface, "name") == bridge:
			br := iface["bridge"].(map[string]interface{})
			ports, _ := br["port"].([]interface{})
			br["port"] = slices.DeleteFunc(ports, func(p interface{}) bool { return str(p.(map[string]interface{}), "name") == port })
			if br["port"] == nil {
				br["port"] = []interface{}{}
			}
		}
		list = append(list, iface)
	}
	out.current["interfaces"] = list
	return out
}

// withIface is the node of state with one more interface.
func withIface(t *testing.T, state *networkState, iface map[string]interface{}) *networkState {
	t.Helper()
	out := copyOfState(t, state)
	out.current["interfaces"] = append(out.current["interfaces"].([]interface{}), iface)
	return copyOfState(t, out)
}

// withEmptyPortList is the node of state where a bridge is listed with an
// empty list of ports. With gone, the node reports none of the bridge's
// internal ports either (the shape of withoutPortList, but for the list).
func withEmptyPortList(t *testing.T, state *networkState, bridge string, gone bool) *networkState {
	t.Helper()
	out := copyOfState(t, state)
	if gone {
		out = withoutPortList(t, state, bridge, true)
	}
	return withIfaceChanged(t, out, bridge, nmstateOVSBridge, func(iface map[string]interface{}) {
		iface["bridge"].(map[string]interface{})["port"] = []interface{}{}
	})
}

// withIfaceChanged is the node of state with one interface changed.
func withIfaceChanged(t *testing.T, state *networkState, name, kind string, change func(iface map[string]interface{})) *networkState {
	t.Helper()
	out := copyOfState(t, state)
	for _, i := range out.current["interfaces"].([]interface{}) {
		if iface := i.(map[string]interface{}); str(iface, "type") == kind && str(iface, "name") == name {
			change(iface)
		}
	}
	return out
}

// asWritten is a plan's desiredState as the API server stores it.
func asWritten(t *testing.T, p *nodePlan) string {
	t.Helper()
	raw, err := json.Marshal(p.desired)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// A node was seen to report a bridge with no list of ports, and nothing of
// the bridge's networks, from inside a failing apply and for a while after,
// while the bridge had its ports. An empty list is the same: nmstate builds
// a bridge's list from reads of Open vSwitch's database that are not one
// snapshot (v2.2.60, ovsdb/show.rs: the interfaces, then the bridges, then
// the ports; a port of the bridge's row that the later read no longer has
// is left out), and NetworkManager leaves no bridge with no port at rest. A change planned on such a report for a
// bridge without a port of its own name is the first of the two NNCPs, and
// that one keeps the ports the node reports: it would name the bridge's own
// port alone, and the network's port would leave the bridge in the NNCP
// that makes the port which holds it. So the ports are then those of the
// intent that nmstate applied last on the node (the NNCP's "applied"
// annotation), and the NNCP is the one a true report gives.
func TestPlan_ABridgeReportedWithoutAPortListKeepsItsLastPorts(t *testing.T) {
	const name = "br-lab"
	port, other := networkInterfaceName("stor7"), networkInterfaceName("stor9")
	bridgeKey, portKey := ifaceKey(nmstateOVSBridge, name), ifaceKey(nmstateOVSInterface, port)
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	stor7 := testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.10/24"))
	with := planOne(t, alone, []k4allv1alpha1.ClusterNetwork{stor7}, plainNode())
	// The node in truth, as an older k4all made it: the bridge, its only
	// port the network's.
	truth := withoutOwnPort(t, plainNode(), with, name)
	mtu := testBridge(name, nil)
	mtu.Spec.MTU = ptr.To(int32(1400))
	type spec struct {
		bridges  []k4allv1alpha1.NetworkBridge
		networks []k4allv1alpha1.ClusterNetwork
	}
	changes := map[string]spec{
		"nothing changes":       {alone, []k4allv1alpha1.ClusterNetwork{stor7}},
		"the bridge's MTU":      {[]k4allv1alpha1.NetworkBridge{mtu}, []k4allv1alpha1.ClusterNetwork{stor7}},
		"the network's VLAN":    {alone, []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 8, staticAccess("n1", "192.168.77.10/24"))}},
		"the network's address": {alone, []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.11/24"))}},
		"a second network":      {alone, []k4allv1alpha1.ClusterNetwork{stor7, testNetwork("stor9", name, 9, staticAccess("n1", "192.168.79.10/24"))}},
		"the network deleted":   {alone, nil},
	}
	node := func(state *networkState) planNode {
		return planNode{name: "n1", kind: nodeTypeWorker, state: state, made: []string{bridgeKey, portKey}, applied: with.intent}
	}
	shapes := map[string]func(t *testing.T) *networkState{
		"no bridge section, as a node reported it": func(t *testing.T) *networkState { return asSeenInARound(t, truth, name) },
		"the list of ports null":                   func(t *testing.T) *networkState { return withoutPortList(t, truth, name, true) },
		"no list of ports":                         func(t *testing.T) *networkState { return withoutPortList(t, truth, name, false) },
		"an empty list of ports":                   func(t *testing.T) *networkState { return withEmptyPortList(t, truth, name, true) },
		"an empty list, the network's interface still reported": func(t *testing.T) *networkState {
			return withEmptyPortList(t, truth, name, false)
		},
	}
	for what, change := range changes {
		for shape, reported := range shapes {
			t.Run(what+", "+shape, func(t *testing.T) {
				report := reported(t)
				if report.iface(name, nmstateOVSBridge) == nil || len(bridgePorts(report.iface(name, nmstateOVSBridge))) != 0 {
					t.Fatalf("the report: %v", report.current["interfaces"])
				}
				p := planOf(change.bridges, change.networks, node(report))
				bridge := desiredIface(t, p, name, nmstateOVSBridge)
				if got := bridgePorts(bridge); !reflect.DeepEqual(p.anchoring, []string{name}) || !reflect.DeepEqual(got, []string{name, port}) {
					t.Fatalf("the first NNCP (%v): the bridge's ports: %v", p.anchoring, got)
				}
				// The port is named as it was applied, the tag of its VLAN
				// too, and nothing of it is written: nmstate leaves a port
				// that is there as it is, and gives no address to one it
				// has to make.
				list := bridge["bridge"].(map[string]interface{})["port"].([]interface{})
				if want := map[string]interface{}{"name": port, "vlan": map[string]interface{}{"mode": "access", "tag": int64(7)}}; !reflect.DeepEqual(list[1], want) {
					t.Errorf("the kept port: %v, want %v", list[1], want)
				}
				if !reflect.DeepEqual(desiredIface(t, p, name, nmstateOVSInterface), ownPortEntry(name)) || p.writes(port, nmstateOVSInterface) ||
					p.writes(other, nmstateOVSInterface) || len(removedBy(p)) != 0 || len(p.removing) != 0 {
					t.Errorf("written: %v; removing %v", p.desired["interfaces"], p.removing)
				}
				// It is held on the bridge, and counted as k4all's: the
				// NNCP that follows takes it away when the plan no longer
				// wants it.
				if !reflect.DeepEqual(p.held, map[string]string{portKey: name}) || !slices.Contains(p.made, portKey) {
					t.Errorf("held %v, made %v", p.held, p.made)
				}
				// The NNCP is the one a true report gives.
				want := planOf(change.bridges, change.networks, node(truth))
				if asWritten(t, p) != asWritten(t, want) || p.hash != want.hash || !reflect.DeepEqual(p.held, want.held) || !reflect.DeepEqual(p.made, want.made) {
					t.Errorf("not the NNCP of a true report:\n%s\n%s\nheld %v, %v; made %v, %v", asWritten(t, p), asWritten(t, want), p.held, want.held, p.made, want.made)
				}
			})
		}
	}
}

// The reports of the lab's node themselves, as the operator reads them: at
// rest and inside a failing round. The lab's two changes on the second: an
// MTU on the bridge while the network's node access is off (its removal is
// what fails), and the node access put back. Before this rule the first
// NNCP named the bridge alone there, and the node lost the bridge with the
// pods' ports. It is the NNCP the report at rest gives: the own port and
// the network's port with its tag; the pods' ports are in no list, as ever.
func TestPlan_TheReportsALabsNodeGaveInsideAFailingRound(t *testing.T) {
	const name = "br-lab"
	port := networkInterfaceName("stor7")
	bridgeKey, portKey := ifaceKey(nmstateOVSBridge, name), ifaceKey(nmstateOVSInterface, port)
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	access := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.10/24"))}
	with := planOne(t, alone, access, plainNode())
	atRest := copyOfState(t, plainNode(seenIface(t, seenBridgeAtRest, name), seenIface(t, seenNodePort, name)))
	inARound := copyOfState(t, plainNode(seenIface(t, seenBridgeInARound, name)))
	if got := bridgePorts(atRest.iface(name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{port, "veth80f296c8", "veth938da39f"}) ||
		inARound.iface(name, nmstateOVSBridge) == nil || inARound.iface(port, nmstateOVSInterface) != nil {
		t.Fatalf("the reports: at rest %v; in a round %v", got, inARound.current["interfaces"])
	}
	mtu := testBridge(name, nil)
	mtu.Spec.MTU = ptr.To(int32(1400))
	node := func(state *networkState) planNode {
		return planNode{name: "n1", kind: nodeTypeWorker, state: state, made: []string{bridgeKey, portKey}, applied: with.intent}
	}
	for what, spec := range map[string]struct {
		bridges  []k4allv1alpha1.NetworkBridge
		networks []k4allv1alpha1.ClusterNetwork
	}{
		"an MTU, the node access off": {[]k4allv1alpha1.NetworkBridge{mtu}, []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, nil)}},
		"the node access put back":    {alone, access},
	} {
		t.Run(what, func(t *testing.T) {
			p := planOf(spec.bridges, spec.networks, node(inARound))
			bridge := desiredIface(t, p, name, nmstateOVSBridge)
			if got := bridgePorts(bridge); !reflect.DeepEqual(got, []string{name, port}) || !reflect.DeepEqual(p.anchoring, []string{name}) {
				t.Fatalf("the first NNCP (%v): the bridge's ports: %v", p.anchoring, got)
			}
			if !strings.Contains(entryOf(t, p, name, nmstateOVSBridge), `{"name":"stor7","vlan":{"mode":"access","tag":7}}`) ||
				!reflect.DeepEqual(desiredIface(t, p, name, nmstateOVSInterface), ownPortEntry(name)) || p.writes(port, nmstateOVSInterface) ||
				len(removedBy(p)) != 0 || !reflect.DeepEqual(p.held, map[string]string{portKey: name}) || !slices.Contains(p.made, portKey) {
				t.Errorf("written: %v; held %v, made %v", p.desired["interfaces"], p.held, p.made)
			}
			want := planOf(spec.bridges, spec.networks, node(atRest))
			if asWritten(t, p) != asWritten(t, want) || p.hash != want.hash || !reflect.DeepEqual(p.held, want.held) || !reflect.DeepEqual(p.made, want.made) {
				t.Errorf("not the NNCP of the report at rest:\n%s\n%s\nheld %v, %v; made %v, %v", asWritten(t, p), asWritten(t, want), p.held, want.held, p.made, want.made)
			}
		})
	}
}

// What the rule does not reach: a report whose list names a port is a
// report, nothing is kept where nmstate applied nothing, and a port that
// was applied on another bridge is not this bridge's. A port k4all no longer counts as its own is
// kept as one that it made: it applied it.
func TestPlan_ABridgeReportedWithoutAPortList_Edges(t *testing.T) {
	const name = "br-lab"
	port := networkInterfaceName("stor7")
	bridgeKey, portKey := ifaceKey(nmstateOVSBridge, name), ifaceKey(nmstateOVSInterface, port)
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.10/24"))}
	with := planOne(t, alone, networks, plainNode())
	truth := withoutOwnPort(t, plainNode(), with, name)
	mtu := testBridge(name, nil)
	mtu.Spec.MTU = ptr.To(int32(1400))
	changed := []k4allv1alpha1.NetworkBridge{mtu}
	hole := asSeenInARound(t, truth, name)
	alonePorts := func(t *testing.T, p *nodePlan) {
		t.Helper()
		if got := bridgePorts(desiredIface(t, p, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name}) || len(p.held) != 0 ||
			slices.Contains(p.made, portKey) || !reflect.DeepEqual(p.anchoring, []string{name}) {
			t.Errorf("the bridge's ports: %v; held %v, made %v, anchoring %v", got, p.held, p.made, p.anchoring)
		}
	}
	t.Run("a list that names a port is a report", func(t *testing.T) {
		// The bridge has a pod's port and no other: the network's port is
		// gone from it, the plan does not want it, and it is not named.
		pods := withIfaceChanged(t, withoutPort(t, truth, name, port), name, nmstateOVSBridge, func(iface map[string]interface{}) {
			iface["bridge"].(map[string]interface{})["port"] = []interface{}{map[string]interface{}{"name": "veth3a7c"}}
		})
		if got := bridgePorts(pods.iface(name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{"veth3a7c"}) {
			t.Fatalf("the report: %v", pods.current["interfaces"])
		}
		alonePorts(t, planOf(changed, nil, planNode{name: "n1", kind: nodeTypeWorker, state: pods, made: []string{bridgeKey, portKey}, applied: with.intent}))
	})
	t.Run("nothing was applied", func(t *testing.T) {
		alonePorts(t, planOf(changed, nil, planNode{name: "n1", kind: nodeTypeWorker, state: hole, made: []string{bridgeKey}}))
	})
	t.Run("a port applied on another bridge", func(t *testing.T) {
		elsewhere := nodeIntent{Bridges: slices.Clone(with.intent.Bridges), Ports: slices.Clone(with.intent.Ports)}
		elsewhere.Ports[0].Bridge = "br-x"
		alonePorts(t, planOf(changed, nil, planNode{name: "n1", kind: nodeTypeWorker, state: hole, made: []string{bridgeKey}, applied: elsewhere}))
	})
	t.Run("a bridge nmstate applied with its own port", func(t *testing.T) {
		// A bridge of this version: its NNCP names its own port, and the
		// node has it. On a true report a change there is one NNCP; on a
		// report without the list the plan cannot tell, and writes the
		// first of two, which takes nothing from the bridge either.
		healthy := asReported(t, plainNode(), with)
		node := planNode{name: "n1", kind: nodeTypeWorker, state: healthy, made: with.made, applied: with.intent, anchored: []string{name}}
		if p := planOf(changed, networks, node); len(p.anchoring) != 0 || desiredIface(t, p, port, nmstateOVSInterface)["mtu"] != int64(1400) {
			t.Fatalf("on a true report: anchoring %v: %v", p.anchoring, p.desired["interfaces"])
		}
		node.state = asSeenInARound(t, healthy, name)
		p := planOf(changed, networks, node)
		if got := bridgePorts(desiredIface(t, p, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name, port}) ||
			!reflect.DeepEqual(p.anchoring, []string{name}) || p.writes(port, nmstateOVSInterface) || len(removedBy(p)) != 0 ||
			!reflect.DeepEqual(p.held, map[string]string{portKey: name}) || !slices.Contains(p.made, portKey) {
			t.Errorf("the bridge's ports: %v; anchoring %v, removes %v, held %v, made %v", got, p.anchoring, removedBy(p), p.held, p.made)
		}
	})
	t.Run("a port k4all no longer counts as its own", func(t *testing.T) {
		p := planOf(changed, networks, planNode{name: "n1", kind: nodeTypeWorker, state: hole, made: []string{bridgeKey}, applied: with.intent})
		if got := bridgePorts(desiredIface(t, p, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name, port}) ||
			!slices.Contains(p.made, portKey) || !reflect.DeepEqual(p.held, map[string]string{portKey: name}) {
			t.Errorf("the bridge's ports: %v; made %v, held %v", got, p.made, p.held)
		}
	})
}

// The same for a bridge whose spec had an uplink when nmstate last applied
// it, and has none now: the uplink is kept in the bridge's list with the
// networks' ports, a NIC or a bond of the node's as the node's and a bond
// k4all made as its own, as on a true report. The node reports the uplink
// itself also when it reports no port of the bridge: as a port of nothing,
// or of that bridge.
func TestPlan_ABridgeReportedWithoutAPortListKeepsItsLastUplink(t *testing.T) {
	const name = "br-lab"
	port := networkInterfaceName("stor7")
	portKey := ifaceKey(nmstateOVSInterface, port)
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.10/24"))}
	own := map[string]interface{}{"name": "bond7", "type": "bond", "state": "up",
		"link-aggregation": map[string]interface{}{"port": []interface{}{"ens19", "ens20"}}}
	for what, c := range map[string]struct {
		uplink *k4allv1alpha1.BridgeUplink
		base   *networkState
		kind   string
		made   bool
	}{
		"a NIC":                {nics("ens19"), plainNode(), nmstateEthernet, false},
		"a bond k4all made":    {nics("ens19", "ens20"), plainNode(), nmstateBond, true},
		"a bond of the node's": {nics("bond7"), plainNode(own), nmstateBond, false},
	} {
		t.Run(what, func(t *testing.T) {
			with := planOne(t, []k4allv1alpha1.NetworkBridge{testBridge(name, c.uplink)}, networks, c.base)
			up := with.intent.bridge(name).Port
			upKey := ifaceKey(c.kind, up)
			truth := asReported(t, c.base, with)
			if got := bridgePorts(truth.iface(name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{up, port}) ||
				truth.uplinkKind(up) != c.kind || slices.Contains(with.made, upKey) != c.made {
				t.Fatalf("the node: ports %v, the uplink a %s, made %v", got, truth.uplinkKind(up), with.made)
			}
			node := func(state *networkState) planNode {
				return planNode{name: "n1", kind: nodeTypeWorker, state: state, made: with.made, applied: with.intent}
			}
			want := planOf(alone, networks, node(truth))
			ofTheBridge := func(iface map[string]interface{}) { iface["controller"] = name }
			for shape, report := range map[string]*networkState{
				"no bridge section, as a node reported it":     asSeenInARound(t, truth, name),
				"the list of ports null":                       withoutPortList(t, truth, name, true),
				"no list of ports":                             withoutPortList(t, truth, name, false),
				"an empty list of ports":                       withEmptyPortList(t, truth, name, true),
				"no list, the uplink reported as the bridge's": withIfaceChanged(t, withoutPortList(t, truth, name, false), up, c.kind, ofTheBridge),
			} {
				p := planOf(alone, networks, node(report))
				if got := bridgePorts(desiredIface(t, p, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name, up, port}) ||
					!reflect.DeepEqual(p.anchoring, []string{name}) || len(removedBy(p)) != 0 {
					t.Fatalf("%s: the first NNCP (%v): the bridge's ports: %v; removes %v", shape, p.anchoring, got, removedBy(p))
				}
				if !reflect.DeepEqual(p.held, map[string]string{portKey: name, upKey: name}) || p.writes(up, c.kind) {
					t.Errorf("%s: held %v: %v", shape, p.held, p.desired["interfaces"])
				}
				if slices.Contains(p.made, upKey) != c.made {
					t.Errorf("%s: made %v, was %v", shape, p.made, with.made)
				}
				if asWritten(t, p) != asWritten(t, want) || !reflect.DeepEqual(p.held, want.held) || !reflect.DeepEqual(p.made, want.made) {
					t.Errorf("%s: not the NNCP of a true report:\n%s\n%s\nheld %v, %v; made %v, %v", shape, asWritten(t, p), asWritten(t, want), p.held, want.held, p.made, want.made)
				}
			}
		})
	}
}

// Inside a failing round the node reports nothing of the bridge's marker
// either. The first NNCP then writes the marker as k4all recorded it: the
// bond k4all made (TestPlan_ABridgeReportedWithoutAPortListKeepsItsLastUplink)
// and the MTUs its NICs had, which the node's NNCP remembers.
func TestPlan_ABridgeReportedWithoutItsMarkerKeepsTheMTUsRecorded(t *testing.T) {
	const name = "brlab"
	port := networkInterfaceName("stor7")
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.10/24"))}
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	onNIC := planOne(t, []k4allv1alpha1.NetworkBridge{testBridge(name, nics("ens19"))}, networks, plainNode())
	truth := withIfaceChanged(t, asReported(t, plainNode(), onNIC), name, nmstateOVSBridge, func(iface map[string]interface{}) {
		iface["ovs-db"] = map[string]interface{}{"external_ids": map[string]interface{}{ovsMadeKey: ovsMadeBridge, ovsMTUKey: "ens19=1500"}}
	})
	made := onNIC.made
	node := func(state *networkState) planNode {
		return planNode{name: "n1", kind: nodeTypeWorker, state: state, made: made, applied: onNIC.intent, mtus: nicMTUs{name: {"ens19": 1500}}, mtusApplied: true}
	}
	want := planOf(alone, networks, node(truth))
	p := planOf(alone, networks, node(asSeenInARound(t, truth, name)))
	ids, _, _ := unstructured.NestedStringMap(desiredIface(t, p, name, nmstateOVSBridge), "ovs-db", "external_ids")
	if !reflect.DeepEqual(ids, map[string]string{ovsMadeKey: ovsMadeBridge, ovsMTUKey: "ens19=1500"}) || p.mtus[name]["ens19"] != 1500 ||
		!reflect.DeepEqual(bridgePorts(desiredIface(t, p, name, nmstateOVSBridge)), []string{name, "ens19", port}) || p.writes("ens19", nmstateEthernet) {
		t.Errorf("the marker %v, the record %v: %v", ids, p.mtus, p.desired["interfaces"])
	}
	if asWritten(t, p) != asWritten(t, want) {
		t.Errorf("not the NNCP of a true report:\n%s\n%s", asWritten(t, p), asWritten(t, want))
	}
}

// The uplink that nmstate applied is kept only while the node's report lets
// it be the bridge's still. A NIC the node reports with an address, or as a
// port of something else, left the bridge by another hand: naming it in the
// bridge's list would take it from that use, and with it the address (the
// node's own, when it is the NIC the default route goes through). One the
// node does not report at all is not named either: nmstate would make an
// internal port of that name. The networks' ports are kept all the same.
func TestPlan_AKeptUplinkTheNodeReportsInAnotherUseIsNotAttached(t *testing.T) {
	const name = "br-lab"
	port := networkInterfaceName("stor7")
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.10/24"))}
	with := planOne(t, []k4allv1alpha1.NetworkBridge{testBridge(name, nics("ens19"))}, networks, plainNode())
	hole := asSeenInARound(t, asReported(t, plainNode(), with), name)
	unreported := copyOfState(t, hole)
	unreported.current["interfaces"] = slices.DeleteFunc(unreported.current["interfaces"].([]interface{}), func(i interface{}) bool {
		return str(i.(map[string]interface{}), "name") == "ens19"
	})
	for what, state := range map[string]*networkState{
		"with an address and no controller": withIfaceChanged(t, hole, "ens19", nmstateEthernet, func(iface map[string]interface{}) {
			delete(iface, "controller")
			iface["ipv4"] = static4("192.0.2.77")
		}),
		"with DHCP and no address yet": withIfaceChanged(t, hole, "ens19", nmstateEthernet, func(iface map[string]interface{}) {
			iface["ipv4"] = map[string]interface{}{"enabled": true, "dhcp": true}
		}),
		"as a port of a bond":         withIfaceChanged(t, hole, "ens19", nmstateEthernet, func(iface map[string]interface{}) { iface["controller"] = "bond9" }),
		"as a port of another bridge": withIfaceChanged(t, hole, "ens19", nmstateEthernet, func(iface map[string]interface{}) { iface["controller"] = "br-x" }),
		"not at all":                  unreported,
	} {
		t.Run(what, func(t *testing.T) {
			p := planOf(alone, networks, planNode{name: "n1", kind: nodeTypeWorker, state: state, made: with.made, applied: with.intent})
			if got := bridgePorts(desiredIface(t, p, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name, port}) ||
				!reflect.DeepEqual(p.anchoring, []string{name}) {
				t.Errorf("the first NNCP (%v): the bridge's ports: %v, want the own port and %s", p.anchoring, got, port)
			}
			if _, held := p.held[ifaceKey(nmstateEthernet, "ens19")]; held || p.writes("ens19", nmstateEthernet) {
				t.Errorf("held %v: %v", p.held, p.desired["interfaces"])
			}
		})
	}
}

// A kept uplink is its bridge's for that NNCP, and for the next: another
// bridge that asks for it in the same change, alone or in a new bond, is
// refused on the node until nmstate has applied the NNCP in which the first
// bridge no longer has it. No NNCP names the NIC on two bridges. On a true
// report the node says whose port the NIC is; on a report without the
// bridge's ports it is the intent nmstate applied last that says so
// (nodeRender.taken).
func TestPlan_AKeptUplinkAnotherBridgeAsksForIsRefusedUntilItIsFree(t *testing.T) {
	const name, second = "br-lab", "br-two"
	port := networkInterfaceName("stor7")
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.10/24"))}
	with := planOne(t, []k4allv1alpha1.NetworkBridge{testBridge(name, nics("ens19"))}, networks, plainNode())
	truth := asReported(t, plainNode(), with)
	for what, uplink := range map[string]*k4allv1alpha1.BridgeUplink{"alone": nics("ens19"), "in a new bond": nics("ens19", "ens20")} {
		bridges := []k4allv1alpha1.NetworkBridge{testBridge(name, nil), testBridge(second, uplink)}
		const byTheReport, byWhatWasApplied = "ens19 is a port of " + name + " already", "ens19 is the uplink of the bridge " + name + " already"
		refused := func(t *testing.T, step string, p *nodePlan, why string) {
			t.Helper()
			if on := p.bridges[second]; on.phase != k4allv1alpha1.NetworkPhaseFailed || on.reason != k4allv1alpha1.NetworkReasonUnplannable || on.message != why ||
				p.writes(second, nmstateOVSBridge) {
				t.Errorf("%s: the bridge that asks for the uplink: %+v: %v", step, on, p.desired["interfaces"])
			}
		}
		for shape, report := range map[string]*networkState{
			"a true report": truth,
			"no bridge section, as a node reported it": asSeenInARound(t, truth, name),
			"no list of ports":                         withoutPortList(t, truth, name, false),
			"an empty list of ports":                   withEmptyPortList(t, truth, name, true),
		} {
			t.Run(what+", "+shape, func(t *testing.T) {
				why := byWhatWasApplied
				if report == truth {
					why = byTheReport
				}
				first := planOf(bridges, networks, planNode{name: "n1", kind: nodeTypeWorker, state: report, made: with.made, applied: with.intent})
				if got := bridgePorts(desiredIface(t, first, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name, "ens19", port}) ||
					!reflect.DeepEqual(first.anchoring, []string{name}) {
					t.Fatalf("the first NNCP (%v): the bridge's ports: %v", first.anchoring, got)
				}
				refused(t, "the first NNCP", first, why)

				// nmstate applied it and the node reports the bridge with
				// its own port: the NNCP that follows frees the NIC, and
				// the other bridge still waits for it.
				after := planNode{name: "n1", kind: nodeTypeWorker, state: asReported(t, truth, first), made: first.made, applied: with.intent, anchored: []string{name}}
				whole := planOf(bridges, networks, after)
				if got := bridgePorts(desiredIface(t, whole, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name, port}) || len(whole.anchoring) != 0 {
					t.Fatalf("the NNCP that follows (%v): the bridge's ports: %v", whole.anchoring, got)
				}
				refused(t, "the NNCP that follows", whole, byTheReport)

				// nmstate applied that one too: the NIC is free.
				free := planNode{name: "n1", kind: nodeTypeWorker, state: asReported(t, after.state, whole), made: whole.made, applied: whole.intent, anchored: []string{name}}
				then := planOf(bridges, networks, free)
				if on := then.bridges[second]; on.phase != "" || !then.writes(second, nmstateOVSBridge) || slices.Contains(bridgePorts(desiredIface(t, then, name, nmstateOVSBridge)), "ens19") {
					t.Errorf("once the NIC is free: %+v: %v", on, then.desired["interfaces"])
				}
			})
		}
	}
}

// restarts is the operator started anew: nothing the reconciler held is
// left.
func (l *networkLab) restarts() {
	l.r = &NetworkReconciler{Client: l.c, APIReader: l.c, Now: func() time.Time { return l.now }}
}

// madeByNNCP is what the NNCP of the lab's node says k4all made there.
func (l *networkLab) madeByNNCP() []string {
	l.t.Helper()
	var made []string
	if err := json.Unmarshal([]byte(l.nncp("net-w1").GetAnnotations()[networkMadeAnnotation]), &made); err != nil {
		l.t.Fatalf("what the NNCP says k4all made: %v", err)
	}
	return made
}

// stor7Gone tells whether the lab's ClusterNetwork stor7, whose node port
// these tests follow, is there no more.
func (l *networkLab) stor7Gone() bool {
	l.t.Helper()
	err := l.c.Get(context.Background(), types.NamespacedName{Name: "stor7"}, &k4allv1alpha1.ClusterNetwork{})
	if err != nil && !apierrors.IsNotFound(err) {
		l.t.Fatal(err)
	}
	return err != nil
}

// quiet fails the test when the NNCP of the lab's node is written in three
// more looks, a minute apart.
func (l *networkLab) quiet(step string) {
	l.t.Helper()
	generation, at := l.generations("net-w1")["net-w1"], l.lastWrite()
	for i := 0; i < 3; i++ {
		l.now = l.now.Add(time.Minute)
		l.reconcile()
	}
	if got := l.generations("net-w1")["net-w1"]; got != generation || l.lastWrite() != at {
		l.t.Fatalf("%s: the NNCP was written again: generation %d, then %d: %v", step, generation, got, l.written().desired)
	}
}

// Through the reconciler: the spec changes while the node reports the
// bridge with no port (no list, a null one, an empty one), and the bridge
// has the network's port all the same. The first NNCP names the bridge's own port and the network's
// port; the second, once the node reports the bridge as it is, is the
// change.
func TestNetwork_AChangePlannedOnAReportWithoutAPortList(t *testing.T) {
	port, second := networkInterfaceName("stor7"), networkInterfaceName("stor9")
	portKey := ifaceKey(nmstateOVSInterface, port)
	changes := map[string]struct {
		change      func(*networkLab)
		ports       []string
		entry, kind string
		want        string
	}{
		"the bridge's MTU": {func(lab *networkLab) {
			b := lab.bridge(labBrlab)
			b.Spec.MTU = ptr.To(int32(1400))
			lab.update(b)
		}, []string{labBrlab, port}, port, nmstateOVSInterface, `"mtu":1400`},
		"the network's VLAN": {func(lab *networkLab) {
			n := lab.network("stor7")
			n.Spec.VLAN = ptr.To(int32(8))
			lab.update(n)
		}, []string{labBrlab, port}, labBrlab, nmstateOVSBridge, `"tag":8`},
		"the network's address": {func(lab *networkLab) {
			n := lab.network("stor7")
			n.Spec.NodeAccess = staticAccess("net-w1", "192.168.77.11/24")
			lab.update(n)
		}, []string{labBrlab, port}, port, nmstateOVSInterface, `"192.168.77.11"`},
		"a second network": {func(lab *networkLab) {
			n := testNetwork("stor9", labBrlab, 9, staticAccess("net-w1", "192.168.79.10/24"))
			lab.create(&n)
		}, []string{labBrlab, port, second}, second, nmstateOVSInterface, `"192.168.79.10"`},
	}
	shapes := map[string]func(t *testing.T, has *networkState) *networkState{
		"no bridge section, as a node reported it": func(t *testing.T, has *networkState) *networkState { return asSeenInARound(t, has, labBrlab) },
		"the list of ports null":                   func(t *testing.T, has *networkState) *networkState { return withoutPortList(t, has, labBrlab, true) },
		"no list of ports":                         func(t *testing.T, has *networkState) *networkState { return withoutPortList(t, has, labBrlab, false) },
		"an empty list of ports":                   func(t *testing.T, has *networkState) *networkState { return withEmptyPortList(t, has, labBrlab, true) },
	}
	for what, c := range changes {
		for shape, reported := range shapes {
			t.Run(what+", "+shape, func(t *testing.T) {
				lab, has := lastPortLab(t)
				lab.reports("net-w1", reported(t, has))
				lab.quiet("on the report without a list of ports, with no change")
				before := lab.generations("net-w1")["net-w1"]

				c.change(lab)
				lab.now = lab.now.Add(time.Minute)
				lab.reconcile()
				lab.reconcile()
				first := lab.written()
				if got, mark := lab.generations("net-w1")["net-w1"], lab.nncp("net-w1").GetAnnotations()[networkAnchoringAnnotation]; got != before+1 || mark != `["`+labBrlab+`"]` {
					t.Fatalf("the first NNCP: generation %d, then %d; it says %q", before, got, mark)
				}
				lab.keepsOwnPort("the first NNCP", labBrlab, port)
				if !reflect.DeepEqual(desiredIface(t, first, labBrlab, nmstateOVSInterface), ownPortEntry(labBrlab)) || first.writes(port, nmstateOVSInterface) ||
					first.writes(second, nmstateOVSInterface) || !strings.Contains(entryOf(t, first, labBrlab, nmstateOVSBridge), `"tag":7`) ||
					!slices.Contains(lab.madeByNNCP(), portKey) {
					t.Fatalf("the first NNCP (made %v): %v", lab.madeByNNCP(), first.desired)
				}

				// nmstate applies it, and the node reports as before: the
				// second waits.
				lab.enacts("net-w1", "Available", "")
				lab.quiet("before the node reports the bridge's own port")
				lab.keepsOwnPort("before the node reports the bridge's own port", labBrlab, port)

				// The node reports the bridge as it is: it had the
				// network's port all along.
				lab.reports("net-w1", asReported(t, has, first))
				lab.reconcile()
				whole := lab.written()
				if got := lab.generations("net-w1")["net-w1"]; got != before+2 || len(removedBy(whole)) != 0 ||
					!reflect.DeepEqual(bridgePorts(desiredIface(t, whole, labBrlab, nmstateOVSBridge)), c.ports) ||
					!strings.Contains(entryOf(t, whole, c.entry, c.kind), c.want) {
					t.Fatalf("the second NNCP: generation %d, removes %v: %v", got, removedBy(whole), whole.desired)
				}
				lab.whole("the second NNCP")
				lab.reports("net-w1", asReported(t, asReported(t, has, first), whole))
				lab.applies()
				lab.quiet("once the change is applied")
				if b, n := lab.bridge(labBrlab), lab.network("stor7"); b.Status.Phase != k4allv1alpha1.NetworkPhaseReady || n.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
					t.Errorf("once the change is applied: the bridge %s (%s), the network %s (%s)", b.Status.Phase, b.Status.Message, n.Status.Phase, n.Status.Message)
				}
			})
		}
	}
}

// What the lab did to a node, in its order: the network's node access is
// taken off under an older k4all, whose NNCP takes the bridge's last port
// in one and fails in rounds; a report from inside a round stays; the new
// operator starts and writes nothing; then the bridge gets an MTU, or the
// node access is put back. The first NNCP names the bridge's own port and
// the network's port; the second follows the report of the bridge as it
// is, with the pods' ports, and is the change.
func TestNetwork_TheLabsChangeOnAReportFromInsideAFailingRound(t *testing.T) {
	const failure = "Verification failure: brlab.interface.ovs-db.external_ids.k4all-made desire NetworkBridge, current null"
	port := networkInterfaceName("stor7")
	portKey := ifaceKey(nmstateOVSInterface, port)
	for what, back := range map[string]bool{"an MTU on the bridge, the node access off": false, "the node access put back": true} {
		t.Run(what, func(t *testing.T) {
			lab, has := lastPortLab(t)
			access := lab.network("stor7").Spec.NodeAccess
			n := lab.network("stor7")
			n.Spec.NodeAccess = nil
			lab.update(n)
			lab.now = lab.now.Add(time.Minute)
			lab.reconcile()
			lab.reconcile()

			// The stored NNCP as the older k4all wrote it for that spec:
			// the bridge with no port, the network's interface removed.
			nncp := lab.nncp("net-w1")
			marker := map[string]interface{}{"external_ids": map[string]interface{}{ovsMadeKey: ovsMadeBridge}}
			older := []interface{}{
				map[string]interface{}{"name": labBrlab, "type": nmstateOVSBridge, "state": nmstateUp, "ovs-db": marker,
					"bridge": map[string]interface{}{"options": map[string]interface{}{"stp": false}, "port": nil}},
				map[string]interface{}{"name": port, "type": nmstateOVSInterface, "state": nmstateAbsent},
			}
			if err := unstructured.SetNestedSlice(nncp.Object, older, "spec", "desiredState", "interfaces"); err != nil {
				t.Fatal(err)
			}
			annotations := nncp.GetAnnotations()
			delete(annotations, networkAnchoringAnnotation)
			delete(annotations, networkInFlightAnnotation)
			annotations[networkMadeAnnotation] = `["` + ifaceKey(nmstateOVSBridge, labBrlab) + `","` + portKey + `"]`
			nncp.SetAnnotations(annotations)
			if err := lab.c.Update(context.Background(), nncp); err != nil {
				t.Fatal(err)
			}
			lab.enacts("net-w1", "Failing", failure)

			// The report from inside a round stays; the new operator
			// starts, and writes nothing.
			lab.reports("net-w1", asSeenInARound(t, has, labBrlab))
			lab.restarts()
			lab.quiet("on the report from inside a round, with no change")
			before := lab.generations("net-w1")["net-w1"]

			if back {
				n = lab.network("stor7")
				n.Spec.NodeAccess = access
				lab.update(n)
			} else {
				b := lab.bridge(labBrlab)
				b.Spec.MTU = ptr.To(int32(1400))
				lab.update(b)
			}
			lab.now = lab.now.Add(time.Minute)
			lab.reconcile()
			lab.reconcile()
			first := lab.written()
			if got, mark := lab.generations("net-w1")["net-w1"], lab.nncp("net-w1").GetAnnotations()[networkAnchoringAnnotation]; got != before+1 || mark != `["`+labBrlab+`"]` {
				t.Fatalf("the first NNCP: generation %d, then %d; it says %q", before, got, mark)
			}
			lab.keepsOwnPort("the first NNCP", labBrlab, port)
			if !reflect.DeepEqual(desiredIface(t, first, labBrlab, nmstateOVSInterface), ownPortEntry(labBrlab)) || first.writes(port, nmstateOVSInterface) ||
				!strings.Contains(entryOf(t, first, labBrlab, nmstateOVSBridge), `"tag":7`) || !slices.Contains(lab.madeByNNCP(), portKey) {
				t.Fatalf("the first NNCP (made %v): %v", lab.madeByNNCP(), first.desired)
			}
			// Two NNCPs are under way: neither the bridge nor the network
			// says Ready, and an upgrade waits, until nmstate applied the
			// second. (With the node access put back, the spec is what
			// nmstate last applied, and both said Ready from here on.)
			underWay := func(step string) {
				t.Helper()
				if b, n := lab.bridge(labBrlab), lab.network("stor7"); b.Status.Phase == k4allv1alpha1.NetworkPhaseReady ||
					n.Status.Phase == k4allv1alpha1.NetworkPhaseReady || lab.upgradeWaits() == "" {
					t.Errorf("%s: the bridge %s, the network %s; an upgrade waits: %q", step, b.Status.Phase, n.Status.Phase, lab.upgradeWaits())
				}
			}
			underWay("the first NNCP written")

			// nmstate applies it; the node reports the bridge as it is,
			// with the ports of two pods.
			lab.enacts("net-w1", "Available", "")
			after := withIfaceChanged(t, asReported(t, has, first), labBrlab, nmstateOVSBridge, func(iface map[string]interface{}) {
				br := iface["bridge"].(map[string]interface{})
				br["port"] = append(br["port"].([]interface{}), seenIface(t, seenBridgeAtRest, labBrlab)["bridge"].(map[string]interface{})["port"].([]interface{})[1:]...)
			})
			if got := bridgePorts(after.iface(labBrlab, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{labBrlab, port, "veth80f296c8", "veth938da39f"}) {
				t.Fatalf("the node: ports %v", got)
			}
			lab.reports("net-w1", after)
			lab.now = lab.now.Add(time.Minute)
			lab.reconcile()
			whole := lab.written()
			wantPorts, wantRemoved := []string{labBrlab}, []string{portKey}
			if back {
				wantPorts, wantRemoved = []string{labBrlab, port}, nil
			}
			if got := lab.generations("net-w1")["net-w1"]; got != before+2 || !reflect.DeepEqual(removedBy(whole), wantRemoved) ||
				!reflect.DeepEqual(bridgePorts(desiredIface(t, whole, labBrlab, nmstateOVSBridge)), wantPorts) || back && !whole.writes(port, nmstateOVSInterface) {
				t.Fatalf("the second NNCP: generation %d, removes %v: %v", got, removedBy(whole), whole.desired)
			}
			lab.whole("the second NNCP")
			underWay("the second NNCP written")
			lab.reports("net-w1", asReported(t, after, whole))
			lab.applies()
			lab.quiet("once the change is applied")
			if b := lab.bridge(labBrlab); b.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
				t.Errorf("once the change is applied: the bridge %s (%s)", b.Status.Phase, b.Status.Message)
			}
		})
	}
}

// The port that is kept so is really gone from the node, and its network is
// deleted. nmstate makes a port that an Open vSwitch bridge's list names and
// that the node has not: an internal port, with no addresses. It lives for
// the one NNCP: the second removes it. Should nmstate not make it, the
// second has nothing to remove. Either way two NNCPs, and no third; and
// nothing brings the port back later, as what nmstate applied last has no
// such port.
func TestNetwork_AKeptPortThatIsGoneLivesForOneNNCP(t *testing.T) {
	port := networkInterfaceName("stor7")
	portKey := ifaceKey(nmstateOVSInterface, port)
	for what, makes := range map[string]bool{"nmstate makes the port again": true, "nmstate does not make it": false} {
		t.Run(what, func(t *testing.T) {
			lab, has := lastPortLab(t)
			gone := withoutPort(t, has, labBrlab, port)
			lab.reports("net-w1", asSeenInARound(t, has, labBrlab))
			before := lab.generations("net-w1")["net-w1"]
			if err := lab.c.Delete(context.Background(), lab.network("stor7")); err != nil {
				t.Fatal(err)
			}
			lab.now = lab.now.Add(time.Minute)
			lab.reconcile()
			lab.reconcile()
			first := lab.written()
			if got := lab.generations("net-w1")["net-w1"]; got != before+1 || first.writes(port, nmstateOVSInterface) {
				t.Fatalf("the first NNCP: generation %d, then %d: %v", before, got, first.desired)
			}
			lab.keepsOwnPort("the first NNCP", labBrlab, port)

			// nmstate applies it on the node, which had no such port.
			after := asReported(t, gone, first)
			wantRemoved := []string{portKey}
			if makes {
				after = withIface(t, after, ovsInternal(port, "up", off))
			} else {
				after, wantRemoved = withoutPort(t, after, labBrlab, port), nil
			}
			lab.enacts("net-w1", "Available", "")
			lab.reports("net-w1", after)
			lab.now = lab.now.Add(time.Minute)
			lab.reconcile()
			second := lab.written()
			if got := lab.generations("net-w1")["net-w1"]; got != before+2 || !reflect.DeepEqual(removedBy(second), wantRemoved) ||
				!reflect.DeepEqual(bridgePorts(desiredIface(t, second, labBrlab, nmstateOVSBridge)), []string{labBrlab}) {
				t.Fatalf("the second NNCP: generation %d, removes %v: %v", got, removedBy(second), second.desired)
			}
			lab.whole("the second NNCP")

			settled := asReported(t, after, second)
			lab.reports("net-w1", settled)
			lab.applies()
			lab.quiet("once the port is gone")
			if b := lab.bridge(labBrlab); !lab.stor7Gone() || b.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
				t.Errorf("once the port is gone: the network is still there (%v), or the bridge: %s (%s)", !lab.stor7Gone(), b.Status.Phase, b.Status.Message)
			}

			// The node reports the bridge without a list of ports once
			// more: nothing is written, and the next change does not name
			// the port.
			lab.reports("net-w1", asSeenInARound(t, settled, labBrlab))
			lab.quiet("on a later report without a list of ports")
			b := lab.bridge(labBrlab)
			b.Spec.MTU = ptr.To(int32(1400))
			lab.update(b)
			lab.now = lab.now.Add(time.Minute)
			lab.reconcile()
			lab.reconcile()
			if got := lab.generations("net-w1")["net-w1"]; got != before+3 {
				t.Fatalf("the NNCP of a later change: generation %d, want %d", got, before+3)
			}
			lab.keepsOwnPort("the NNCP of a later change", labBrlab)
			if slices.Contains(lab.madeByNNCP(), portKey) {
				t.Errorf("the NNCP of a later change counts the port as k4all's: %v", lab.madeByNNCP())
			}
		})
	}
}

// The network is deleted between the two NNCPs, while its port is kept. A
// node between its two NNCPs is not written for a new spec until its report
// comes, or the time an apply has is over: then the first NNCP is written
// once more for the new spec, the port still only named. The second removes
// the port. No NNCP on the way writes the port's interface, so none gives
// it an address; at the end the network is gone, and the node has no
// interface of it.
func TestNetwork_ANetworkDeletedWhileItsPortIsOnlyKept(t *testing.T) {
	port := networkInterfaceName("stor7")
	portKey := ifaceKey(nmstateOVSInterface, port)
	for what, late := range map[string]bool{"the node's report comes in time": false, "it comes after the time an apply has": true} {
		t.Run(what, func(t *testing.T) {
			lab, has := lastPortLab(t)
			lab.reports("net-w1", asSeenInARound(t, has, labBrlab))
			before := lab.generations("net-w1")["net-w1"]
			b := lab.bridge(labBrlab)
			b.Spec.MTU = ptr.To(int32(1400))
			lab.update(b)
			lab.now = lab.now.Add(time.Minute)
			lab.reconcile()
			lab.reconcile()
			if got := lab.generations("net-w1")["net-w1"]; got != before+1 {
				t.Fatalf("the first NNCP: generation %d, then %d", before, got)
			}
			lab.keepsOwnPort("the first NNCP", labBrlab, port)
			first, written := lab.written(), before+1

			// The network is deleted while nmstate applies that NNCP, and
			// nothing is written; nor once nmstate is done, while the node
			// reports as before.
			if err := lab.c.Delete(context.Background(), lab.network("stor7")); err != nil {
				t.Fatal(err)
			}
			lab.quiet("while nmstate applies the first NNCP")
			lab.enacts("net-w1", "Available", "")
			lab.quiet("before the node reports the bridge's own port")
			if late {
				// The first NNCP of the new spec: the same but for what it
				// says of itself, so nmstate has nothing to apply.
				at, hash := lab.lastWrite(), lab.nncp("net-w1").GetAnnotations()[networkHashAnnotation]
				lab.now = lab.now.Add(networkApplyTimeout)
				lab.reconcile()
				lab.reconcile()
				again, says := lab.written(), lab.nncp("net-w1").GetAnnotations()
				if got := lab.generations("net-w1")["net-w1"]; got != written || lab.lastWrite() == at || says[networkHashAnnotation] == hash ||
					says[networkAnchoringAnnotation] != `["`+labBrlab+`"]` || asWritten(t, again) != asWritten(t, first) || !slices.Contains(lab.madeByNNCP(), portKey) {
					t.Fatalf("the first NNCP of the new spec: generation %d, it says %v: %v", got, says, again.desired)
				}
				lab.quiet("before the node reports the bridge's own port, with the new spec")
			}
			lab.keepsOwnPort("before the node's report", labBrlab, port)

			// The node reports the bridge as it is: it had the port all
			// along, with the network's address.
			after := asReported(t, has, lab.written())
			if after.iface(port, nmstateOVSInterface) == nil || !strings.Contains(asWritten(t, &nodePlan{desired: after.current}), "192.168.77.10") {
				t.Fatalf("the node: %v", after.current["interfaces"])
			}
			lab.reports("net-w1", after)
			lab.now = lab.now.Add(time.Minute)
			lab.reconcile()
			second := lab.written()
			if got := lab.generations("net-w1")["net-w1"]; got != written+1 || !reflect.DeepEqual(removedBy(second), []string{portKey}) ||
				!reflect.DeepEqual(bridgePorts(desiredIface(t, second, labBrlab, nmstateOVSBridge)), []string{labBrlab}) {
				t.Fatalf("the second NNCP: generation %d, removes %v: %v", got, removedBy(second), second.desired)
			}
			lab.whole("the second NNCP")

			settled := asReported(t, after, second)
			if settled.iface(port, nmstateOVSInterface) != nil {
				t.Fatalf("the node still has the port: %v", settled.current["interfaces"])
			}
			lab.reports("net-w1", settled)
			lab.applies()
			lab.quiet("once the port is gone")
			if b := lab.bridge(labBrlab); !lab.stor7Gone() || b.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
				t.Errorf("at the end: the network is still there (%v), or the bridge: %s (%s)", !lab.stor7Gone(), b.Status.Phase, b.Status.Message)
			}
		})
	}
}

// The removal of a network's port fails and nmstate rolls it back: the node
// has the port, with its address. Whatever the node then reports of the
// bridge's ports, the ClusterNetwork that is being deleted is not let go
// while what nmstate applied last has its port: a report without the port
// is no proof that it is gone. Nothing is written either, as after any
// apply that failed.
func TestNetwork_AFailedRemovalIsNotLetGoOnAReportWithoutThePorts(t *testing.T) {
	const failure = "error reconciling: failed runnig probes after network changes: rolling back desired state configuration"
	listOf := func(list interface{}) func(iface map[string]interface{}) {
		return func(iface map[string]interface{}) { iface["bridge"].(map[string]interface{})["port"] = list }
	}
	shapes := map[string]func(t *testing.T, s *networkState) *networkState{
		"no bridge section, as a node reported it": func(t *testing.T, s *networkState) *networkState { return asSeenInARound(t, s, labBrlab) },
		"the list null, nothing of its ports":      func(t *testing.T, s *networkState) *networkState { return withoutPortList(t, s, labBrlab, true) },
		"no list, nothing of its ports":            func(t *testing.T, s *networkState) *networkState { return withoutPortList(t, s, labBrlab, false) },
		"an empty list, nothing of its ports":      func(t *testing.T, s *networkState) *networkState { return withEmptyPortList(t, s, labBrlab, true) },
		"the list null, the interfaces reported": func(t *testing.T, s *networkState) *networkState {
			return withIfaceChanged(t, s, labBrlab, nmstateOVSBridge, listOf(nil))
		},
		"an empty list, the interfaces reported": func(t *testing.T, s *networkState) *networkState { return withEmptyPortList(t, s, labBrlab, false) },
	}
	port := networkInterfaceName("stor7")
	for what, shape := range shapes {
		t.Run(what, func(t *testing.T) {
			lab, has := lastPortLab(t)
			if err := lab.c.Delete(context.Background(), lab.network("stor7")); err != nil {
				t.Fatal(err)
			}
			lab.now = lab.now.Add(time.Minute)
			lab.reconcile()
			lab.reconcile()
			lab.keepsOwnPort("the first NNCP", labBrlab, port)
			lab.enacts("net-w1", "Available", "")
			after := asReported(t, has, lab.written())
			lab.reports("net-w1", after)
			lab.now = lab.now.Add(time.Minute)
			lab.reconcile()
			lab.reconcile()
			lab.whole("the second NNCP")
			if gone := removedBy(lab.written()); !reflect.DeepEqual(gone, []string{ifaceKey(nmstateOVSInterface, port)}) {
				t.Fatalf("the second NNCP removes %v", gone)
			}

			// nmstate fails it and rolls back; the node's report loses the
			// bridge's ports.
			lab.enacts("net-w1", "Failing", failure)
			lab.reports("net-w1", shape(t, after))
			for i := 0; i < 3; i++ {
				lab.restarts()
				lab.quiet("on the report without the ports")
			}
			if lab.stor7Gone() {
				t.Fatal("the ClusterNetwork was let go on a report without the bridge's ports, while the node has the port")
			}
			if s := networkNode(lab.network("stor7"), "net-w1"); s.Phase == k4allv1alpha1.NetworkPhaseReady || !strings.Contains(s.Message, "rolling back") {
				t.Errorf("the network whose removal failed: %+v", s)
			}

			// The true report is back: as after any removal that failed.
			lab.reports("net-w1", after)
			lab.quiet("on the true report")
			if lab.stor7Gone() {
				t.Error("the ClusterNetwork was let go while the node has the port")
			}
		})
	}
}

// What nmstate failed is not what it applied last. A bridge of this
// version, with its own port and a network's port: the network is deleted,
// nmstate fails the removal and rolls it back, and the next change is
// planned on a report without the bridge's ports. The first NNCP keeps the
// network's port, which the node has, though the NNCP stored before it
// removed it.
func TestNetwork_WhatNmstateFailedIsNotWhatItAppliedLast(t *testing.T) {
	port := networkInterfaceName("stor7")
	lab := ownPortLab(t)
	alone := testBridge(labBrlab, nil)
	base := standaloneNode(t, plainNode(), planOne(t, []k4allv1alpha1.NetworkBridge{alone}, nil, plainNode()), labBrlab)
	network := testNetwork("stor7", labBrlab, 7, staticAccess("net-w1", "192.168.77.10/24"))
	lab.create(&network)
	lab.reconcile()
	lab.whole("with the network")
	truth := asReported(t, base, lab.written())
	lab.reports("net-w1", truth)
	lab.applies()
	applied := func() nodeIntent {
		t.Helper()
		var intent nodeIntent
		if err := json.Unmarshal([]byte(lab.nncp("net-w1").GetAnnotations()[networkAppliedAnnotation]), &intent); err != nil {
			t.Fatalf("what the NNCP says nmstate applied: %v", err)
		}
		return intent
	}
	if got := bridgePorts(truth.iface(labBrlab, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{labBrlab, port}) || applied().port(port) == nil {
		t.Fatalf("the node: ports %v; applied %+v", got, applied())
	}

	// The removal: one NNCP, as the bridge has its own port. nmstate fails
	// it.
	if err := lab.c.Delete(context.Background(), lab.network("stor7")); err != nil {
		t.Fatal(err)
	}
	lab.now = lab.now.Add(time.Minute)
	lab.reconcile()
	lab.reconcile()
	lab.whole("the removal")
	if gone := removedBy(lab.written()); !reflect.DeepEqual(gone, []string{ifaceKey(nmstateOVSInterface, port)}) {
		t.Fatalf("the removal removes %v", gone)
	}
	lab.reconcile()
	lab.enacts("net-w1", "Failing", "error reconciling: failed runnig probes after network changes: rolling back desired state configuration")
	lab.quiet("after the failed removal")
	if was := applied(); was.port(port) == nil {
		t.Fatalf("a removal that nmstate failed is recorded as applied: %+v", was)
	}

	// A change planned on a report without the bridge's ports.
	lab.reports("net-w1", asSeenInARound(t, truth, labBrlab))
	before := lab.generations("net-w1")["net-w1"]
	b := lab.bridge(labBrlab)
	b.Spec.MTU = ptr.To(int32(1400))
	lab.update(b)
	lab.now = lab.now.Add(time.Minute)
	lab.reconcile()
	lab.reconcile()
	if got, mark := lab.generations("net-w1")["net-w1"], lab.nncp("net-w1").GetAnnotations()[networkAnchoringAnnotation]; got != before+1 || mark != `["`+labBrlab+`"]` {
		t.Fatalf("the first NNCP: generation %d, then %d; it says %q", before, got, mark)
	}
	lab.keepsOwnPort("the first NNCP", labBrlab, port)
}

// What the first NNCP keeps is read from the node's NNCP (the intent that
// nmstate applied last, which the NNCP carries in an annotation), and the
// NNCP that only gives a bridge its own port does not count as applied: an
// operator that starts anew at any point of the way writes the same.
func TestNetwork_TheKeptPortsOutliveTheOperator(t *testing.T) {
	port := networkInterfaceName("stor7")
	lab, has := lastPortLab(t)
	lab.reports("net-w1", asSeenInARound(t, has, labBrlab))
	before := lab.generations("net-w1")["net-w1"]
	applied := func() nodeIntent {
		t.Helper()
		var intent nodeIntent
		if err := json.Unmarshal([]byte(lab.nncp("net-w1").GetAnnotations()[networkAppliedAnnotation]), &intent); err != nil {
			t.Fatalf("what the NNCP says nmstate applied: %v", err)
		}
		return intent
	}
	if was := applied(); was.port(port) == nil {
		t.Fatalf("what nmstate applied last: %+v", was)
	}
	b := lab.bridge(labBrlab)
	b.Spec.MTU = ptr.To(int32(1400))
	lab.update(b)
	lab.now = lab.now.Add(time.Minute)
	lab.restarts()
	lab.reconcile()
	lab.restarts()
	lab.reconcile()
	if got := lab.generations("net-w1")["net-w1"]; got != before+1 {
		t.Fatalf("the first NNCP: generation %d, then %d", before, got)
	}
	lab.keepsOwnPort("the first NNCP", labBrlab, port)

	// Between the two: nmstate applied the first, the node reports as
	// before, and the operator starts anew, more than once. The NNCP is as
	// it was, and what nmstate applied last is still the intent before.
	lab.enacts("net-w1", "Available", "")
	for i := 0; i < 3; i++ {
		lab.restarts()
		lab.quiet("between the two NNCPs, after a restart")
	}
	lab.keepsOwnPort("between the two NNCPs, after a restart", labBrlab, port)
	if was := applied(); was.port(port) == nil || was.hash() == lab.nncp("net-w1").GetAnnotations()[networkHashAnnotation] {
		t.Fatalf("between the two NNCPs: what nmstate applied last: %+v", was)
	}

	lab.reports("net-w1", asReported(t, has, lab.written()))
	lab.restarts()
	lab.reconcile()
	whole := lab.written()
	if got := lab.generations("net-w1")["net-w1"]; got != before+2 || len(removedBy(whole)) != 0 ||
		!reflect.DeepEqual(bridgePorts(desiredIface(t, whole, labBrlab, nmstateOVSBridge)), []string{labBrlab, port}) ||
		desiredIface(t, whole, port, nmstateOVSInterface)["mtu"] != int64(1400) {
		t.Fatalf("the second NNCP: generation %d, removes %v: %v", got, removedBy(whole), whole.desired)
	}
	lab.whole("the second NNCP")
	lab.restarts()
	lab.applies()
	if b := lab.bridge(labBrlab); b.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("once the change is applied: %s (%s)", b.Status.Phase, b.Status.Message)
	}
}
