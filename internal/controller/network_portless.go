package controller

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// A node's report that names no port of a bridge that has ports. nmstate puts
// a bridge's list together from reads of Open vSwitch's database, and was seen
// to report a bridge with no list from inside a failing apply. It takes the
// list it is given whole: one written on such a report, for a bridge k4all did
// not make, has the networks' ports and not the uplink, and nmstate takes the
// uplink off the bridge, which may cut the node off. So nothing is written for
// the node on such a report (nodePlan.portless), and its step waits for one
// that names the ports (rollout.turn).
//
// Which bridges are never without a port:
//   - one k4all did not make: NetworkManager removes a bridge with its last
//     port, and Open vSwitch makes one with a port of its name. Also before
//     k4all wrote anything for the node;
//   - one that k4all made and nmstate applied with an uplink.
//
// A bridge k4all made without an uplink is none of them: its last port may go,
// and renderAnchoring answers for it. So it does for one that loses its uplink
// in the spec, and does not carry the node's addresses.
//
// A bridge the report does not list at all is one of them while the report has
// a trace of it: its internal interface, a port that names it, a network's
// interface that nmstate applied on it. Without any, it is not on the node:
// somebody deleted it, or the node never had it, and it is planned as one the
// node does not have.
//
// A list that names ports and not the uplink is as bad for a bridge k4all did
// not make. It was never seen. It is told by what the bridge's status said of
// the node, for the bridge of the node's default route alone (losesUplink): a
// main bridge that never had a NIC, as one on a veth or on a patch port, has
// none in its status. That one is not waited for: nothing is written on it, and
// the rest of the node goes on (unknownUplink).

// portlessBridges are the bridges of that kind in the node's report, of the
// ones the node is to have, and of the ones k4all made that go.
func (r *nodeRender) portlessBridges(bridges []k4allv1alpha1.NetworkBridge, selectors map[string]labels.Selector, node planNode) []string {
	out := map[string]bool{}
	wanted := map[string]bool{}
	for i := range bridges {
		b := &bridges[i]
		if selector := selectors[b.Name]; selector != nil && !selector.Matches(labels.Set(node.labels)) {
			continue
		}
		wanted[b.Name] = true
		uplink := uplinkOn(b, node.name)
		drops := uplink == nil || (!uplink.DefaultRoute && len(uplink.Interfaces) == 0)
		if drops && r.made[ifaceKey(nmstateOVSBridge, b.Name)] && !r.carriesAddresses(b.Name) {
			continue
		}
		out[b.Name] = r.isPortless(b.Name, true)
	}
	for _, b := range r.applied.Bridges {
		if !wanted[b.Name] && r.made[ifaceKey(nmstateOVSBridge, b.Name)] {
			out[b.Name] = r.isPortless(b.Name, false)
		}
	}
	return slices.DeleteFunc(sortedKeys(out), func(name string) bool { return !out[name] })
}

// carriesAddresses tells whether a bridge has the node's addresses, by the
// node's report or by the NNCP that gave them to it.
func (r *nodeRender) carriesAddresses(bridge string) bool {
	return addressed(r.state.iface(bridge, nmstateOVSInterface)) || slices.Contains(r.internals, bridge)
}

// isPortless tells whether the node's report names no port of a bridge that
// has some; wanted: the node is to have it.
func (r *nodeRender) isPortless(bridge string, wanted bool) bool {
	existing := r.state.iface(bridge, nmstateOVSBridge)
	if len(bridgePorts(existing)) > 0 {
		return wanted && !r.made[ifaceKey(nmstateOVSBridge, bridge)] && r.losesUplink(bridge, existing)
	}
	was, onIt := r.applied.bridge(bridge), slices.ContainsFunc(r.applied.Ports, func(p portIntent) bool { return p.Bridge == bridge && p.Adopted })
	uplinked := was != nil && was.Port != ""
	switch {
	case r.made[ifaceKey(nmstateOVSBridge, bridge)] && !uplinked:
		return false
	case existing != nil:
		return true
	}
	return wanted && (uplinked || onIt) && len(r.portsByTrace(bridge)) > 0
}

// losesUplink tells whether the report names ports of the bridge of the node's
// default route and no NIC, though the bridge's status names one that can still
// be its own (lastUplink). NICs that Open vSwitch bonds are in the list, in
// the port of the bond.
func (r *nodeRender) losesUplink(bridge string, existing map[string]interface{}) bool {
	return r.state.defaultRouteInterface() == bridge && len(r.state.uplinkPorts(existing)) == 0 && len(ovsBonds(existing)) == 0 &&
		len(r.lastUplink(bridge)) > 0
}

// unknownUplink tells whether k4all does not know the uplink of the node's main
// bridge, which it did not make: the port list it would write for it
// (adoptedPorts) has no NIC and no bond. The uplink may be a veth, a team or a
// patch port. Nothing in the report tells one from a pod's port, which stays out
// of the list. So nothing is written on the bridge: the list would be one without
// the uplink. The main bridge is the one of the default route, or one with
// addresses on a node that reports no default route. Any other bridge may well
// have no uplink.
func (r *nodeRender) unknownUplink(bridge string) bool {
	existing := r.state.iface(bridge, nmstateOVSBridge)
	if r.portless || existing == nil || r.made[ifaceKey(nmstateOVSBridge, bridge)] || r.state.listsUplink(existing) {
		return false
	}
	route := r.state.defaultRouteInterface()
	return route == bridge || (route == "" && addressed(r.state.iface(bridge, nmstateOVSInterface)))
}

// lastUplink are the NICs that the status of a bridge named last on the node,
// and that the node's report lets be the bridge's still.
func (r *nodeRender) lastUplink(bridge string) []string {
	return slices.DeleteFunc(slices.Clone(r.uplinks[bridge]), func(nic string) bool { return !r.stillOf(bridge, nic) })
}

// missedUplink are the NICs k4all looks for when the one portless bridge is the
// main one, and the report names other ports of it (losesUplink); "" else.
func (r *nodeRender) missedUplink(portless []string) string {
	if len(portless) != 1 || len(bridgePorts(r.state.iface(portless[0], nmstateOVSBridge))) == 0 {
		return ""
	}
	return strings.Join(r.lastUplink(portless[0]), " and ")
}

// portsByTrace are the ports of a bridge that the node's report has a trace
// of, whatever it says of the bridge itself.
func (r *nodeRender) portsByTrace(bridge string) []string {
	var out []string
	for _, i := range r.state.interfaces() {
		name, of := str(i, "name"), str(i, "controller")
		port := r.applied.port(name)
		if of == bridge || (of == "" && str(i, "type") == nmstateOVSInterface && (name == bridge || (port != nil && port.Bridge == bridge))) {
			out = append(out, name)
		}
	}
	return out
}

// withPorts is the node's state with the ports of its portless bridges, as far
// as they are known: by their traces, and by what nmstate applied last. The
// plan is made on it, so that it says what the spec asks of the node, with the
// hash it has on a true report. Nothing of it is written.
func (r *nodeRender) withPorts(portless []string) *networkState {
	list := r.state.interfaces()
	add := func(name, kind string, more map[string]interface{}) {
		if r.state.iface(name, kind) == nil {
			i := map[string]interface{}{"name": name, "type": kind, "state": nmstateUp}
			maps.Copy(i, more)
			list = append(list, i)
		}
	}
	for _, bridge := range portless {
		ports := r.portsByTrace(bridge)
		if was := r.applied.bridge(bridge); was != nil && was.Port != "" {
			ports = append(ports, was.Port)
		} else {
			ports = append(ports, r.lastUplink(bridge)...)
		}
		if slices.Contains(r.internals, bridge) {
			ports = append(ports, bridge)
			add(bridge, nmstateOVSInterface, map[string]interface{}{"ipv4": map[string]interface{}{"enabled": true, "dhcp": true}})
		}
		for _, port := range r.applied.Ports {
			if port.Bridge == bridge {
				ports = append(ports, port.Name)
				add(port.Name, nmstateOVSInterface, nil)
			}
		}
		slices.Sort(ports)
		entries := make([]interface{}, 0, len(ports))
		for _, name := range slices.Compact(ports) {
			entries = append(entries, map[string]interface{}{"name": name})
		}
		add(bridge, nmstateOVSBridge, nil)
		for n, i := range list {
			if str(i, "name") == bridge && str(i, "type") == nmstateOVSBridge {
				list[n]["bridge"] = map[string]interface{}{"port": entries}
			}
		}
	}
	interfaces := make([]interface{}, 0, len(list))
	for _, i := range list {
		interfaces = append(interfaces, i)
	}
	current := maps.Clone(r.state.current)
	_ = unstructured.SetNestedSlice(current, interfaces, "interfaces")
	return &networkState{current: current}
}

// portlessWords are portless bridges in words: their names, with ", " between
// several.
func portlessWords(names string) string {
	if strings.Contains(names, ", ") {
		return "the bridges " + names
	}
	return "the bridge " + names
}

// portlessMessage is what a node says while it waits for a report that names
// their ports, and portlessOverdueMessage once none came in networkReportTimeout.
// uplink are the NICs that are missed (nodePlan.missedUplink).
func portlessMessage(names, uplink string) string {
	if uplink != "" {
		return fmt.Sprintf("the last report of this node's network does not name %s among the ports of %s, whose last known uplink it is: "+
			"k4all writes nothing on it, which could cut the node off, and waits for the next report", uplink, portlessWords(names))
	}
	return fmt.Sprintf("the last report of this node's network leaves out ports of %s: k4all writes nothing on it, which could take "+
		"the uplink away, and waits for the next report", portlessWords(names))
}

// (Without the NIC in the bridge's status the bridge is one whose uplink k4all
// does not know (unknownUplink): nothing is written on it either. So the message
// does not say how to make k4all forget the NIC.)
func portlessOverdueMessage(names, uplink string) string {
	if uplink != "" {
		return fmt.Sprintf("for %s the reports of this node's network have not named %s among the ports of %s, whose last known uplink it is: "+
			"k4all writes nothing on them, which could cut the node off. If %s is still the uplink, put it back into the bridge, or look at "+
			"nmstate's handler on the node if it is there. If the bridge has another uplink now, that must be an ethernet interface, a bond or "+
			"a VLAN: k4all knows no other kind", networkReportTimeout, uplink, portlessWords(names), uplink)
	}
	return fmt.Sprintf("for %s the reports of this node's network have left out ports of %s: k4all writes nothing on them, which could take "+
		"the uplink away, and goes on once a report names the ports. Look at Open vSwitch and at nmstate's handler on the node. When the ports are "+
		"really gone, put them back there; a bridge that does not carry the node's address can be deleted on the node instead, and this change makes it again",
		networkReportTimeout, portlessWords(names))
}
