package controller

import (
	"reflect"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The uplink of a bridge changed by hand on a node, while the node's NNCP
// names the old one (k4all-operator#290). kubernetes-nmstate does not run an
// NNCP again that it has applied, also when its handler starts (since v0.87.1:
// "enactment already Available for current generation"). So the old name does
// nothing, and what counts is that k4all does not write the NNCP for it, and
// writes the uplink the node has when it writes the next one.

// uplinksByHand are uplinks that a person may put in the place of the NIC
// ens18, by name.
func uplinksByHand() map[string]map[string]interface{} {
	return map[string]map[string]interface{}{
		"ens20": ethernet("ens20", off, off),
		"bond0": {"name": "bond0", "type": nmstateBond, "state": nmstateUp, "ipv4": off, "ipv6": off,
			"link-aggregation": map[string]interface{}{"mode": defaultBondMode, "port": []interface{}{"ens18", "ens20"}}},
		"ens18.7": {"name": "ens18.7", "type": nmstateVLAN, "state": nmstateUp, "ipv4": off, "ipv6": off,
			"vlan": map[string]interface{}{"base-iface": "ens18", "id": int64(7)}},
	}
}

// changedByHand is the node of state once a person put uplink in the place of
// the port old of a bridge.
func changedByHand(t *testing.T, state *networkState, bridge, old string, uplink map[string]interface{}) *networkState {
	t.Helper()
	name := str(uplink, "name")
	out := withIfaceChanged(t, state, bridge, nmstateOVSBridge, func(iface map[string]interface{}) {
		for _, p := range iface["bridge"].(map[string]interface{})["port"].([]interface{}) {
			if port := p.(map[string]interface{}); port["name"] == old {
				port["name"] = name
			}
		}
	})
	out = without(t, out, func(iface map[string]interface{}) bool { return str(iface, "name") == name })
	out.current["interfaces"] = append(out.current["interfaces"].([]interface{}), uplink)
	out = withIfaceChanged(t, out, old, nmstateEthernet, func(iface map[string]interface{}) { delete(iface, "controller") })
	return withIfaceChanged(t, out, name, str(uplink, "type"), func(iface map[string]interface{}) { iface["controller"] = bridge })
}

// appliedNNCP is the node's NNCP of a plan, which nmstate has applied.
func appliedNNCP(p *nodePlan) *nodeNNCP {
	return &nodeNNCP{obj: &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{"desiredState": p.desired}}},
		state: nncpAvailable, hash: p.hash, made: p.made, applied: p.intent, written: &p.intent}
}

// writtenAgain tells whether the rollout writes the node's NNCP for a plan.
func writtenAgain(nncp *nodeNNCP, p *nodePlan, state *networkState) bool {
	d := decideRollout([]rolloutNode{{name: "n1", kind: nodeTypeWorker, ready: true, wantHash: p.hash, wanted: p.desired != nil,
		nncpHash: nncp.hash, nncpState: nncp.state, undoes: nncp.undoes(p, state) || nncp.followsUp(p)}}, "")
	return d.apply != ""
}

// On the main bridge, which k4all did not make, nothing is written for the new
// uplink, and every later NNCP leaves it in the bridge.
func TestPlan_TheUplinkOfAnAdoptedBridgeChangedByHand(t *testing.T) {
	bridges := []k4allv1alpha1.NetworkBridge{testBridge(portlessBridge, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})}
	one, two := testNetwork("one", portlessBridge, 7, staticAccess("n1", "10.7.0.1/24")), testNetwork("two", portlessBridge, 8, staticAccess("n1", "10.8.0.1/24"))
	moved := testNetwork("one", portlessBridge, 9, staticAccess("n1", "10.7.0.1/24"))
	before := planNode{name: "n1", kind: nodeTypeWorker, state: adoptedNode("192.0.2.10"), settled: true}
	first := planOf(bridges, []k4allv1alpha1.ClusterNetwork{one}, before)
	if got := bridgePorts(desiredIface(t, first, portlessBridge, nmstateOVSBridge)); !slices.Contains(got, "ens18") {
		t.Fatalf("the first NNCP gives the bridge %v", got)
	}
	nncp, applied := appliedNNCP(first), next(t, before, first)

	for name, uplink := range uplinksByHand() {
		t.Run(name, func(t *testing.T) {
			node := applied
			node.state = changedByHand(t, applied.state, portlessBridge, "ens18", uplink)

			p := planOf(bridges, []k4allv1alpha1.ClusterNetwork{one}, node)
			if on := p.bridges[portlessBridge]; !reflect.DeepEqual(on.uplink, []string{name}) || p.portless != "" {
				t.Errorf("the bridge on the node: %+v, portless %q", on, p.portless)
			}
			if writtenAgain(nncp, p, node.state) {
				t.Error("the NNCP is written for the new uplink: nmstate applies it, for nothing")
			}

			for step, networks := range map[string][]k4allv1alpha1.ClusterNetwork{"a second network": {one, two}, "a changed one": {moved}} {
				p := planOf(bridges, networks, node)
				want := []string{name, portlessBridge}
				for _, n := range networks {
					want = append(want, n.Name)
				}
				if got := bridgePorts(desiredIface(t, p, portlessBridge, nmstateOVSBridge)); !reflect.DeepEqual(got, want) {
					t.Errorf("%s: the next NNCP gives the bridge %v, want %v", step, got, want)
				}
				if !writtenAgain(nncp, p, node.state) {
					t.Errorf("%s: no NNCP is written", step)
				}
			}
		})
	}
}

// A bridge that k4all made takes the uplink its spec asks for. The one of the
// default route is what the node has: its NNCP is written with the new uplink.
// One named in the spec stays the spec's, until a person edits it there.
func TestPlan_TheUplinkOfAMadeBridgeChangedByHand(t *testing.T) {
	made := func(uplink *k4allv1alpha1.BridgeUplink) ([]k4allv1alpha1.NetworkBridge, *nodePlan, planNode) {
		bridges := []k4allv1alpha1.NetworkBridge{testBridge(labBridge, uplink)}
		before := planNode{name: "n1", kind: nodeTypeWorker, state: plainNode(), settled: true}
		first := planOf(bridges, nil, before)
		return bridges, first, next(t, before, first)
	}
	check := func(step string, bridges []k4allv1alpha1.NetworkBridge, first *nodePlan, node planNode, uplink string, again bool) *nodePlan {
		t.Helper()
		p := planOf(bridges, nil, node)
		if got := bridgePorts(desiredIface(t, p, labBridge, nmstateOVSBridge)); got[0] != uplink {
			t.Errorf("%s: the NNCP gives the bridge %v, want the uplink %s", step, got, uplink)
		}
		if got := writtenAgain(appliedNNCP(first), p, node.state); got != again {
			t.Errorf("%s: the NNCP is written: %v, want %v", step, got, again)
		}
		return p
	}

	bridges, first, node := made(&k4allv1alpha1.BridgeUplink{DefaultRoute: true})
	node.state = carryingNode()
	check("the default route's", bridges, first, node, "ens18", false)
	for name, uplink := range uplinksByHand() {
		node.state = changedByHand(t, carryingNode(), labBridge, "ens18", uplink)
		p := check("the default route's, changed by hand", bridges, first, node, name, true)
		if on := p.bridges[labBridge]; on.phase != "" || !on.carries {
			t.Errorf("on %s the bridge is %+v", name, on)
		}
	}

	bridges, first, node = made(nics("ens19"))
	node.state = changedByHand(t, node.state, labBridge, "ens19", ethernet("ens20", off, off))
	check("a named one, changed by hand", bridges, first, node, "ens19", false)
	bridges[0].Spec.Uplink = nics("ens20")
	check("a named one, edited in the spec too", bridges, first, node, "ens20", true)
}
