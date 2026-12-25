package controller

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The marker of what k4all makes on a node, on the node itself: OVS
// external_ids of the bridge and of the internal interfaces, which nmstate
// writes and reports (ovs-db.external_ids of an interface). The node's NNCP
// remembers more, but it goes with the Node object: a node that is deleted
// and registers again while its host runs still has its bridges, and the
// marker says that they are k4all's.
//
// The marker counts only for what a NetworkBridge or a ClusterNetwork of
// the cluster still names, and never to remove something because its plan
// failed: a host may come from another cluster, or into a restored one
// whose objects are not back yet, and nobody asked to take its network
// away. A Linux bond has no external_ids: its bridge names it.
const (
	ovsMadeKey     = "k4all-made"
	ovsMadeBridge  = "NetworkBridge"
	ovsMadeNetwork = "ClusterNetwork"
	ovsBondKey     = "k4all-bond"
)

// ovsMarker is the ovs-db section of an interface k4all makes.
func ovsMarker(made string) map[string]interface{} {
	return map[string]interface{}{"external_ids": map[string]interface{}{ovsMadeKey: made}}
}

// bridgeMarker is the ovs-db section of a bridge: with its bond, and the
// MTUs its NICs had (network_mtu.go). What the bridge on the node (nil when
// there is none) says and is over is overwritten.
func bridgeMarker(existing map[string]interface{}, bond string, mtus map[string]int32) map[string]interface{} {
	ids := map[string]interface{}{ovsMadeKey: ovsMadeBridge}
	for key, value := range map[string]string{ovsBondKey: bond, ovsMTUKey: mtuMark(mtus)} {
		if value == "" && ovsMark(existing, key) != "" {
			value = ovsNoMark
		}
		if value != "" {
			ids[key] = value
		}
	}
	return map[string]interface{}{"external_ids": ids}
}

// keptMarker is the ovs-db section of a bridge that is written as the node
// has it: what its marker says of its bond and of its NICs' MTUs stays.
func keptMarker(existing map[string]interface{}) map[string]interface{} {
	ids := map[string]interface{}{ovsMadeKey: ovsMadeBridge}
	for _, key := range []string{ovsBondKey, ovsMTUKey} {
		if value := ovsMark(existing, key); value != "" {
			ids[key] = value
		}
	}
	return map[string]interface{}{"external_ids": ids}
}

func ovsMark(iface map[string]interface{}, key string) string {
	value, _, _ := unstructured.NestedString(iface, "ovs-db", "external_ids", key)
	return value
}

// markOwner is the NetworkBridge or the ClusterNetwork a marked interface
// is of.
type markOwner struct{ bridge, network string }

// claimMarked adds to made what the node's markers say k4all made, of the
// bridges and the networks there are, and remembers it as marked.
func (r *nodeRender) claimMarked(bridges []k4allv1alpha1.NetworkBridge, networks []k4allv1alpha1.ClusterNetwork) {
	r.marked = map[string]markOwner{}
	claim := func(kind, name string, owner markOwner) {
		if key := ifaceKey(kind, name); !r.made[key] {
			r.made[key], r.marked[key] = true, owner
		}
	}
	for _, b := range bridges {
		br := r.state.iface(b.Name, nmstateOVSBridge)
		if ovsMark(br, ovsMadeKey) != ovsMadeBridge {
			continue
		}
		owner := markOwner{bridge: b.Name}
		claim(nmstateOVSBridge, b.Name, owner)
		if r.state.iface(b.Name, nmstateOVSInterface) != nil {
			claim(nmstateOVSInterface, b.Name, owner)
		}
		// The bond only while it is the bridge's uplink.
		for _, port := range r.state.uplinkPorts(br) {
			if port == ovsMark(br, ovsBondKey) && r.state.iface(port, nmstateBond) != nil {
				claim(nmstateBond, port, owner)
			}
		}
	}
	for _, n := range networks {
		name := networkInterfaceName(n.Name)
		if ovsMark(r.state.iface(name, nmstateOVSInterface), ovsMadeKey) == ovsMadeNetwork {
			claim(nmstateOVSInterface, name, markOwner{network: n.Name})
		}
	}
}

// releaseUnplanned gives up what only the marker claims and the plan does
// not have: without an NNCP nothing tells how the node had it (keep), and
// what is in made and not wanted is removed. What the node should not have,
// outside the nodeSelector or without an address, is removed as ever.
func (r *nodeRender) releaseUnplanned(p *nodePlan) {
	for key, owner := range r.marked {
		_, name := splitIfaceKey(key)
		planned := false
		if owner.network != "" {
			planned = p.intent.port(name) != nil || p.networks[owner.network].phase == k4allv1alpha1.NetworkPhaseSkipped
		} else {
			planned = p.intent.bridge(owner.bridge) != nil || p.bridges[owner.bridge].phase == k4allv1alpha1.NetworkPhaseSkipped
		}
		if !planned {
			delete(r.made, key)
		}
	}
}
