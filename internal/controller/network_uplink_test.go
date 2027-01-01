package controller

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The uplink of a main bridge that k4all did not make and that a person changed
// by hand (k4all-operator#221).

func portNamed(name string) map[string]interface{} { return map[string]interface{}{"name": name} }

// ovsBondOf is a bond that Open vSwitch makes, as the port list of its bridge
// has it.
func ovsBondOf(name string, nics ...string) map[string]interface{} {
	list := make([]interface{}, 0, len(nics))
	for _, nic := range nics {
		list = append(list, portNamed(nic))
	}
	return map[string]interface{}{"name": name, "link-aggregation": map[string]interface{}{"mode": "balance-slb", "port": list}}
}

// mainBridgeOn is adoptedNode with other ports of its main bridge, next to the
// bridge's own, and ens18 out of it.
func mainBridgeOn(t *testing.T, state *networkState, ports ...interface{}) *networkState {
	t.Helper()
	state = withIfaceChanged(t, state, portlessBridge, nmstateOVSBridge, func(iface map[string]interface{}) {
		iface["bridge"] = map[string]interface{}{"port": append([]interface{}{portNamed(portlessBridge)}, ports...)}
	})
	return withIfaceChanged(t, state, labNIC, nmstateEthernet, func(iface map[string]interface{}) { delete(iface, "controller") })
}

func withInterface(t *testing.T, state *networkState, iface map[string]interface{}) *networkState {
	t.Helper()
	out := copyOfState(t, state)
	out.current["interfaces"] = append(out.current["interfaces"].([]interface{}), iface)
	return out
}

func adoptedMain() k4allv1alpha1.NetworkBridge {
	return testBridge(portlessBridge, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})
}

// The NICs that Open vSwitch bonds are the bridge's uplink: its status names
// them, and the next report without the bond is not written on.
func TestPlan_TheNICsOfAnOVSBondAreTheUplink(t *testing.T) {
	bridges := []k4allv1alpha1.NetworkBridge{adoptedMain()}
	bonded := mainBridgeOn(t, adoptedNode("192.0.2.10"), ovsBondOf("ovs-bond0", "ens19", "ens20"))
	p := planOne(t, bridges, nil, bonded)
	on := p.bridges[portlessBridge]
	if !reflect.DeepEqual(on.uplink, []string{"ens19", "ens20"}) || on.warning != "" || on.phase != k4allv1alpha1.NetworkPhaseAdopted {
		t.Fatalf("the bridge: %+v", on)
	}
	one := testNetwork("one", portlessBridge, 7, staticAccess("n1", "10.7.0.1/24"))
	lost := planOf(bridges, []k4allv1alpha1.ClusterNetwork{one}, planNode{name: "n1", kind: nodeTypeWorker,
		state: mainBridgeOn(t, adoptedNode("192.0.2.10")), uplinks: map[string][]string{portlessBridge: on.uplink}})
	if lost.portless != portlessBridge || lost.missedUplink != "ens19 and ens20" {
		t.Errorf("a report without the bond: portless %q, missed %q", lost.portless, lost.missedUplink)
	}
	// The MTU that a network on it gets back is the one of the NICs.
	jumbo := withIfaceChanged(t, bonded, "ens19", nmstateEthernet, func(i map[string]interface{}) { i["mtu"] = int64(9000) })
	jumbo = withIfaceChanged(t, jumbo, "ens20", nmstateEthernet, func(i map[string]interface{}) { i["mtu"] = int64(9000) })
	was := one
	was.Spec.MTU = ptr.To(int32(1400))
	applied := planOne(t, bridges, []k4allv1alpha1.ClusterNetwork{was}, jumbo)
	back := planOf(bridges, []k4allv1alpha1.ClusterNetwork{one}, planNode{name: "n1", kind: nodeTypeWorker, state: asReported(t, jumbo, applied),
		made: applied.made, applied: applied.intent})
	if mtu, _ := num(desiredIface(t, back, "one", nmstateOVSInterface), "mtu"); mtu != 9000 {
		t.Errorf("without its own MTU the network gets %d", mtu)
	}
}

// A NIC in a bond of Open vSwitch is in use, whichever controller nmstate
// reports for it: no other bridge takes it, and the inventory says whose it is.
func TestPlan_ANICOfAnOVSBondIsInUse(t *testing.T) {
	bonded := mainBridgeOn(t, adoptedNode("192.0.2.10"), ovsBondOf("ovs-bond0", "ens19", "ens20"))
	for _, controller := range []string{"", portlessBridge, "ovs-bond0"} {
		state := withIfaceChanged(t, bonded, "ens19", nmstateEthernet, func(i map[string]interface{}) {
			if controller != "" {
				i["controller"] = controller
			}
		})
		// The main bridge is a NetworkBridge, or not.
		for _, bridges := range [][]k4allv1alpha1.NetworkBridge{{testBridge(labBrlab, nics("ens19"))}, {testBridge(labBrlab, nics("ens19")), adoptedMain()}} {
			p := planOne(t, bridges, nil, state)
			if on := p.bridges[labBrlab]; on.phase != k4allv1alpha1.NetworkPhaseFailed || !strings.Contains(on.message, "ens19 is a port of ") || p.desired != nil {
				t.Errorf("controller %q: %+v, %v", controller, on, p.desired)
			}
		}
		if _, why := state.uplink("ens19"); why == "" {
			t.Errorf("controller %q: ens19 is free for ovs-bridge", controller)
		}
		if of := inventoryBridges(state, []k4allv1alpha1.NetworkBridge{adoptedMain()}); of["ethernet/ens19"] != portlessBridge || of["ethernet/ens20"] != portlessBridge {
			t.Errorf("controller %q: the inventory has %v", controller, of)
		}
	}
}

// k4all before v0.8.2 left the bond out of the port list, and the hash does not
// tell it: such an NNCP is written again, once.
func TestNNCP_APortListWithoutTheOVSBondIsWrittenAgain(t *testing.T) {
	bridges := []k4allv1alpha1.NetworkBridge{adoptedMain()}
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("one", portlessBridge, 7, staticAccess("n1", "10.7.0.1/24"))}
	stored := func(p *nodePlan) *nodeNNCP {
		return &nodeNNCP{state: nncpAvailable, hash: p.hash, obj: &unstructured.Unstructured{Object: map[string]interface{}{
			"spec": map[string]interface{}{"desiredState": p.desired}}}}
	}
	plan := func(state *networkState) (*nodePlan, *networkState) {
		first := planOne(t, bridges, networks, state)
		has := asReported(t, state, first)
		return planOf(bridges, networks, planNode{name: "n1", kind: nodeTypeWorker, state: has, made: first.made, applied: first.intent}), has
	}
	bonded, has := plan(mainBridgeOn(t, adoptedNode("192.0.2.10"), ovsBondOf("ovs-bond0", "ens19", "ens20")))
	onNIC, hasNIC := plan(adoptedNode("192.0.2.10"))
	if bonded.hash != onNIC.hash {
		t.Fatal("the hash tells the port list")
	}
	if !stored(onNIC).undoes(bonded, has) {
		t.Error("the NNCP without the bond stays")
	}
	if stored(bonded).undoes(bonded, has) {
		t.Error("the NNCP with the bond is written again")
	}
	if stored(onNIC).undoes(onNIC, hasNIC) {
		t.Error("the NNCP of a bridge on a NIC is written again")
	}
}

// unknownUplinks are main bridges whose uplink k4all does not know.
func unknownUplinks(t *testing.T) map[string]*networkState {
	t.Helper()
	has := adoptedNode("192.0.2.10")
	kind := func(kind string) *networkState {
		return withInterface(t, mainBridgeOn(t, has, portNamed("up0")), map[string]interface{}{"name": "up0", "type": kind, "state": "up"})
	}
	noRoute := kind("veth")
	noRoute.current["routes"] = map[string]interface{}{}
	return map[string]*networkState{
		"a veth":                              kind("veth"),
		"a team":                              kind("team"),
		"a patch port, which is no interface": mainBridgeOn(t, has, portNamed("up0")),
		"no port but its own":                 mainBridgeOn(t, has),
		"no default route in the report":      noRoute,
		"a NIC that is down": withIfaceChanged(t, has, labNIC, nmstateEthernet, func(i map[string]interface{}) {
			i["state"] = nmstateDown
		}),
	}
}

// A main bridge whose uplink k4all does not know says so, and nothing is written
// on it: the port list would be without the uplink. What is on it already stays,
// with the hash it has, and the rest of the node goes on.
func TestPlan_AMainBridgeWhoseUplinkIsNotKnown(t *testing.T) {
	bridges := []k4allv1alpha1.NetworkBridge{adoptedMain()}
	one, two := testNetwork("one", portlessBridge, 7, staticAccess("n1", "10.7.0.1/24")), testNetwork("two", portlessBridge, 8, staticAccess("n1", "10.8.0.1/24"))
	for name, state := range unknownUplinks(t) {
		t.Run(name, func(t *testing.T) {
			p := planOne(t, bridges, []k4allv1alpha1.ClusterNetwork{one}, state)
			on := p.bridges[portlessBridge]
			if on.phase != k4allv1alpha1.NetworkPhaseAdopted || !on.carries || on.warning == "" || !strings.Contains(on.message, "k4all does not know the uplink of this bridge") {
				t.Errorf("the bridge: %+v", on)
			}
			if n := p.networks["one"]; n.phase != k4allv1alpha1.NetworkPhaseFailed || !strings.Contains(n.message, "does not know the uplink") || n.kept {
				t.Errorf("the network: %+v", n)
			}
			if p.desired != nil || p.portless != "" || p.untouched {
				t.Errorf("portless %q, writes %v", p.portless, p.desired)
			}

			// The two networks were on it before.
			both := planOne(t, bridges, []k4allv1alpha1.ClusterNetwork{one, two}, adoptedNode("192.0.2.10"))
			node := planNode{name: "n1", kind: nodeTypeWorker, made: both.made, applied: both.intent, state: withInterface(t, withInterface(t, state,
				ovsInternal("one", "up", static4("10.7.0.1"))), ovsInternal("two", "up", static4("10.8.0.1")))}
			same := planOf(bridges, []k4allv1alpha1.ClusterNetwork{one, two}, node)
			if same.hash != both.hash || same.desired != nil || !same.untouched || !reflect.DeepEqual(same.made, both.made) || same.networks["one"].phase != "" {
				t.Errorf("nothing changed: hash %s, want %s; made %v, writes %v, %+v", same.hash, both.hash, same.made, same.desired, same.networks["one"])
			}
			changed := two
			changed.Spec.VLAN = ptr.To(int32(9))
			kept := planOf(bridges, []k4allv1alpha1.ClusterNetwork{one, changed}, node)
			if n := kept.networks["two"]; n.phase != k4allv1alpha1.NetworkPhaseFailed || !n.kept || kept.hash != both.hash || kept.desired != nil {
				t.Errorf("one is changed: %+v, writes %v", n, kept.desired)
			}
			// One goes, and another bridge comes: only that is written.
			more := planOf(append(slices.Clone(bridges), testBridge(labBrlab, nics("ens20"))), []k4allv1alpha1.ClusterNetwork{one}, node)
			if more.writes(portlessBridge, nmstateOVSBridge) || more.writes("one", nmstateOVSInterface) || !more.writes(labBrlab, nmstateOVSBridge) ||
				!reflect.DeepEqual(removedBy(more), []string{"ovs-interface/two"}) || !slices.Contains(more.made, "ovs-interface/one") {
				t.Errorf("another change: made %v, writes %v", more.made, more.desired)
			}
		})
	}
	// A bridge that is not the main one may have no uplink.
	aside := testBridge(labBrlab, nil)
	stor := testNetwork("stor", labBrlab, 8, staticAccess("n1", "10.8.0.1/24"))
	p := planOne(t, []k4allv1alpha1.NetworkBridge{aside}, []k4allv1alpha1.ClusterNetwork{stor},
		plainNode(ovsBridgeIface(labBrlab, "up", labBrlab, "veth0"), ovsInternal(labBrlab, "up", static4("10.9.0.1"))))
	if on := p.bridges[labBrlab]; on.warning != "" || !p.writes(labBrlab, nmstateOVSBridge) || !p.writes("stor", nmstateOVSInterface) {
		t.Errorf("a bridge aside: %+v, writes %v", on, p.desired)
	}
}

// The same through the reconciler: the main bridge of a node goes from its NIC
// to a veth by hand. Its NNCP stays, also with nothing to write, and holds
// neither an upgrade nor the other node.
func TestNetwork_TheUplinkOfTheMainBridgeBecomesAVeth(t *testing.T) {
	serveCRDs(t, "nmstate.yaml")
	l := newPortlessLab(t)
	l.second()
	for _, node := range []string{portlessFirst, portlessLast} {
		l.reconcile()
		l.nodeApplies(node, "one", "two")
	}
	before := l.generations(portlessFirst, portlessLast)
	// The NIC is gone from the node: it is not one to wait for.
	noNIC := without(t, l.has[portlessFirst], func(i map[string]interface{}) bool { return i["name"] == labNIC })
	onVeth := withIfaceChanged(t, noNIC, portlessBridge, nmstateOVSBridge, func(iface map[string]interface{}) {
		iface["bridge"] = map[string]interface{}{"port": []interface{}{portNamed(portlessBridge), portNamed("up0"), portNamed("one"), portNamed("two")}}
	})
	l.reports(portlessFirst, onVeth)
	l.reconcile()
	l.untouched("on a veth", before)
	b := l.bridge(portlessBridge)
	if on := bridgeNode(b, portlessFirst); on.Phase != k4allv1alpha1.NetworkPhaseAdopted || !strings.Contains(on.Message, "does not know the uplink") ||
		!strings.Contains(b.Status.Message, "node "+portlessFirst+": k4all does not know the uplink") {
		t.Errorf("the bridge says %q; on the node %+v", b.Status.Message, on)
	}

	three := testNetwork("three", portlessBridge, 9, staticAccess(portlessFirst, "10.9.0.1/24"))
	l.create(&three)
	l.reconcile()
	l.reconcile()
	if n := networkNode(l.network("three"), portlessFirst); n.Phase != k4allv1alpha1.NetworkPhaseFailed || !strings.Contains(n.Message, "does not know the uplink") {
		t.Errorf("a new network: %+v", n)
	}
	l.untouched("a new network", before)
	if why := l.upgradeWaits(); why != "" {
		t.Errorf("an upgrade waits: %q", why)
	}

	// A network that goes takes its interface away, and nothing else.
	if err := l.c.Delete(t.Context(), l.network("two")); err != nil {
		t.Fatal(err)
	}
	l.reconcile()
	p := l.asks(portlessFirst)
	if p.writes(portlessBridge, nmstateOVSBridge) || p.writes("one", nmstateOVSInterface) || !reflect.DeepEqual(removedBy(p), []string{"ovs-interface/two"}) {
		t.Fatalf("a network goes: %v", p.desired)
	}
	l.enacts(portlessFirst, "Available", "")
	l.reports(portlessFirst, withIfaceChanged(t, without(t, onVeth, func(i map[string]interface{}) bool { return i["name"] == "two" }),
		portlessBridge, nmstateOVSBridge, func(iface map[string]interface{}) {
			iface["bridge"] = map[string]interface{}{"port": []interface{}{portNamed(portlessBridge), portNamed("up0"), portNamed("one")}}
		}))
	l.reconcile()
	after := l.generations(portlessFirst)
	l.reconcile()
	if now := l.generations(portlessFirst); !reflect.DeepEqual(now, after) {
		t.Errorf("once it is gone the NNCP is written again: %v, was %v", now, after)
	}
	if n := networkNode(l.network("one"), portlessFirst); n.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("the network that stays: %+v", n)
	}
	l.nodeApplies(portlessLast, "one")
}
