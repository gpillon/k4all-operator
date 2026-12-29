package controller

import (
	"fmt"
	"net"
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// ovsBridgeName is the OVS bridge, and its internal interface, that
// features.ovsBridge gives every node.
const ovsBridgeName = "ovs-bridge"

// The nmstate interface types the OVS bridge involves.
const (
	nmstateOVSBridge    = "ovs-bridge"
	nmstateOVSInterface = "ovs-interface"
)

// uplinkTypes are the interface types the bridge takes as its uplink.
var uplinkTypes = []string{"ethernet", "bond", "vlan"}

// networkState is a node's NodeNetworkState currentState, as nmstate
// reports it.
type networkState struct {
	current map[string]interface{}
}

// interfaces are the node's interfaces. An OVS bridge and its internal
// interface share a name: two entries. A leftover is none.
func (s *networkState) interfaces() []map[string]interface{} {
	list, _, _ := unstructured.NestedSlice(s.current, "interfaces")
	out := make([]map[string]interface{}, 0, len(list))
	for _, i := range list {
		if iface, ok := i.(map[string]interface{}); ok {
			out = append(out, iface)
		}
	}
	return slices.DeleteFunc(out, func(i map[string]interface{}) bool { return leftover(i, out) })
}

// leftover tells whether nmstate reports an OVS internal interface the node
// does not have (k4all-operator#215). When the first apply of a network
// fails, because another machine has its address for example, nmstate takes
// the interface away again, from Open vSwitch and from the kernel, and
// NetworkManager keeps a device of that name, disconnected and without a
// profile, until it restarts. nmstate lists it as down, and fails each NNCP
// that has it absent ("Absent/Down interface ... still found"): the network
// could not be deleted, and nothing else could change on the node.
//
// An interface that is there has a MAC address, a profile or a bridge that
// names it as its port. all are the interfaces of the report.
func leftover(i map[string]interface{}, all []map[string]interface{}) bool {
	if str(i, "type") != nmstateOVSInterface || str(i, "state") != nmstateDown ||
		str(i, "mac-address") != "" || str(i, "profile-name") != "" || str(i, "controller") != "" {
		return false
	}
	for _, br := range all {
		if str(br, "type") == nmstateOVSBridge && slices.Contains(bridgePorts(br), str(i, "name")) {
			return false
		}
	}
	return true
}

// ovsBridgePart is the interface ovs-bridge of type kind (the bridge, or
// its internal interface); nil when there is none.
func (s *networkState) ovsBridgePart(kind string) map[string]interface{} {
	for _, iface := range s.interfaces() {
		if str(iface, "name") == ovsBridgeName && str(iface, "type") == kind {
			return iface
		}
	}
	return nil
}

// bridge tells whether the node has the OVS bridge ovs-bridge with its
// internal interface ovs-bridge, and names the bridge's ports.
func (s *networkState) bridge() ([]string, bool) {
	br := s.ovsBridgePart(nmstateOVSBridge)
	if br == nil || s.ovsBridgePart(nmstateOVSInterface) == nil {
		return nil, false
	}
	return bridgePorts(br), true
}

// bridgeUp tells whether the node has the OVS bridge, it and its internal
// interface up.
func (s *networkState) bridgeUp() bool {
	br := s.ovsBridgePart(nmstateOVSBridge)
	internal := s.ovsBridgePart(nmstateOVSInterface)
	return br != nil && internal != nil && str(br, "state") == "up" && str(internal, "state") == "up"
}

// bridgePorts are the names of the ports of an ovs-bridge interface.
func bridgePorts(br map[string]interface{}) []string {
	list, _, _ := unstructured.NestedSlice(br, "bridge", "port")
	var ports []string
	for _, p := range list {
		if port, ok := p.(map[string]interface{}); ok && str(port, "name") != "" {
			ports = append(ports, str(port, "name"))
		}
	}
	return ports
}

// defaultRouteInterface is the next-hop interface of the node's first IPv4
// default route, else of its first IPv6 one; "" when it has none.
func (s *networkState) defaultRouteInterface() string {
	routes, _, _ := unstructured.NestedSlice(s.current, "routes", "running")
	for _, dest := range []string{"0.0.0.0/0", "::/0"} {
		for _, r := range routes {
			route, _ := r.(map[string]interface{})
			if str(route, "destination") == dest && str(route, "next-hop-interface") != "" {
				return str(route, "next-hop-interface")
			}
		}
	}
	return ""
}

// uplinkNIC is the interface the bridge takes as its uplink, with what the
// policy carries over from it.
type uplinkNIC struct {
	name string
	// kind is its nmstate type: ethernet, bond or vlan.
	kind string
	// ipv4 and ipv6 are its nmstate ip sections, as the bridge gets them.
	ipv4, ipv6 map[string]interface{}
}

// uplink is the interface name as the bridge's uplink; why it cannot be one
// otherwise: it must be an ethernet, bond or vlan interface, and no
// bridge's port (an OVS internal interface, a port of another OVS bridge,
// on a node restored from 1.x, or with a second bridge, k4all#116).
func (s *networkState) uplink(name string) (uplinkNIC, string) {
	var nic map[string]interface{}
	for _, iface := range s.interfaces() {
		if str(iface, "name") != name {
			continue
		}
		switch kind := str(iface, "type"); {
		case kind == nmstateOVSInterface:
			return uplinkNIC{}, "is an OVS internal interface"
		case kind == nmstateOVSBridge:
			return uplinkNIC{}, "is an OVS bridge"
		case !slices.Contains(uplinkTypes, kind):
			return uplinkNIC{}, fmt.Sprintf("is of type %q", kind)
		}
		nic = iface
	}
	if nic == nil {
		return uplinkNIC{}, "is not in the node's NodeNetworkState"
	}
	if controller := str(nic, "controller"); controller != "" {
		return uplinkNIC{}, fmt.Sprintf("is a port of %s", controller)
	}
	for _, iface := range s.interfaces() {
		if str(iface, "type") == nmstateOVSBridge && slices.Contains(bridgePorts(iface), name) {
			return uplinkNIC{}, fmt.Sprintf("is a port of the OVS bridge %s", str(iface, "name"))
		}
	}
	return uplinkNIC{name: name, kind: str(nic, "type"), ipv4: ipConfig(nic, "ipv4"), ipv6: ipConfig(nic, "ipv6")}, ""
}

// ipConfig is the ip section (ipv4 or ipv6) the bridge's internal interface
// gets from the uplink's: DHCP (and autoconf) as the uplink has them, or
// else its static addresses (IPv6 link-local ones left out, the kernel
// makes them); disabled when the uplink has it disabled.
func ipConfig(nic map[string]interface{}, family string) map[string]interface{} {
	ip, _ := nic[family].(map[string]interface{})
	if enabled, _ := ip["enabled"].(bool); !enabled {
		return map[string]interface{}{"enabled": false}
	}
	out := map[string]interface{}{"enabled": true}
	dynamic := false
	for _, key := range []string{"dhcp", "autoconf"} {
		if family == "ipv4" && key == "autoconf" {
			continue
		}
		on, _ := ip[key].(bool)
		out[key] = on
		dynamic = dynamic || on
	}
	if dynamic {
		// The addresses nmstate reports then are the leases: DHCP gives
		// them to the bridge, with the MAC it copies.
		for _, key := range []string{"auto-dns", "auto-gateway", "auto-routes"} {
			if v, ok := ip[key].(bool); ok {
				out[key] = v
			}
		}
		return out
	}
	list, _, _ := unstructured.NestedSlice(ip, "address")
	addresses := make([]interface{}, 0, len(list))
	for _, a := range list {
		addr, _ := a.(map[string]interface{})
		if parsed := net.ParseIP(str(addr, "ip")); parsed == nil || parsed.IsLinkLocalUnicast() {
			continue
		}
		addresses = append(addresses, map[string]interface{}{"ip": addr["ip"], "prefix-length": addr["prefix-length"]})
	}
	out["address"] = addresses
	return out
}

// mainBridgeMetric is the metric of ovs-bridge's routes: better than
// NetworkManager's 100 for an Ethernet NIC, so a NIC that the node gets later
// does not take its default route (k4all#384). The k4all image sets the same
// one for a bridge with DHCP (40-k4all-main-bridge.conf).
const mainBridgeMetric = 90

// defaultMetrics are NetworkManager's own metrics for the routes of an
// uplink, by its nmstate type (nm_device_get_route_metric_default). A second
// NIC of a type gets one more than the first, and so on.
var defaultMetrics = map[string]int64{"ethernet": 100, "bond": 300, "vlan": 400}

// uplinkRoutes are the routes configured on the uplink (not those DHCP or
// the kernel adds), moved to the internal interface of ovs-bridge. nmstate
// reports NetworkManager's own metric like one that a person set. Written on
// the bridge it would stay for ever, and the bridge would be no better than
// the next Ethernet NIC (k4all-operator#228): such a route gets
// mainBridgeMetric, and any other metric moves as it is. So does a route that
// another interface beats today: k4all makes none win that does not.
func (s *networkState) uplinkRoutes(nic uplinkNIC) []interface{} {
	routes := s.movedRoutes(nic.name, ovsBridgeName)
	own, known := defaultMetrics[nic.kind]
	for _, r := range routes {
		route, _ := r.(map[string]interface{})
		metric, ok := num(route, "metric")
		if !known || !ok || s.beaten(nic.name, str(route, "destination"), metric) {
			continue
		}
		// Two routes of the NIC keep their order, and stay under 100.
		if more := metric - own; more >= 0 && mainBridgeMetric+more < defaultMetrics["ethernet"] {
			route["metric"] = mainBridgeMetric + more
		}
	}
	return routes
}

// beaten tells whether an interface other than name has a route to
// destination with a better metric.
func (s *networkState) beaten(name, destination string, metric int64) bool {
	routes, _, _ := unstructured.NestedSlice(s.current, "routes", "running")
	return slices.ContainsFunc(routes, func(r interface{}) bool {
		route, _ := r.(map[string]interface{})
		other, ok := num(route, "metric")
		return ok && other < metric && str(route, "destination") == destination && str(route, "next-hop-interface") != name
	})
}

// movedRoutes are the routes configured on the interface from (not those
// DHCP or the kernel adds), with to as their interface: what follows the
// addresses when they move between an uplink and a bridge.
func (s *networkState) movedRoutes(from, to string) []interface{} {
	routes, _, _ := unstructured.NestedSlice(s.current, "routes", "config")
	var out []interface{}
	for _, r := range routes {
		route, _ := r.(map[string]interface{})
		if str(route, "next-hop-interface") != from {
			continue
		}
		moved := make(map[string]interface{}, len(route))
		for k, v := range route {
			moved[k] = v
		}
		moved["next-hop-interface"] = to
		out = append(out, moved)
	}
	return out
}

// dnsConfig is the node's configured DNS (servers, search), nil when none
// is configured (DNS from DHCP): the bridge keeps it when the uplink loses
// its addresses.
func (s *networkState) dnsConfig() map[string]interface{} {
	config, _, _ := unstructured.NestedMap(s.current, "dns-resolver", "config")
	out := map[string]interface{}{}
	for _, key := range []string{"server", "search"} {
		if list, ok := config[key].([]interface{}); ok && len(list) > 0 {
			out[key] = list
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// str is the string at key of m; "" when it is none.
func str(m map[string]interface{}, key string) string {
	s, _ := m[key].(string)
	return s
}

// buildOVSBridgeNNCP is the node's NNCP: the uplink as the bridge's port,
// its addresses off, and the bridge's internal interface with the uplink's
// MAC and addressing (static addresses, the routes configured on it and the
// node's DNS, or DHCP), so the node keeps its address.
func buildOVSBridgeNNCP(name, nodeName string, nic uplinkNIC, state *networkState) *unstructured.Unstructured {
	desired := map[string]interface{}{
		"interfaces": []interface{}{
			map[string]interface{}{
				"name":  nic.name,
				"type":  nic.kind,
				"state": "up",
				"ipv4":  map[string]interface{}{"enabled": false},
				"ipv6":  map[string]interface{}{"enabled": false},
			},
			map[string]interface{}{
				"name":          ovsBridgeName,
				"type":          nmstateOVSInterface,
				"state":         "up",
				"copy-mac-from": nic.name,
				"ipv4":          nic.ipv4,
				"ipv6":          nic.ipv6,
			},
			map[string]interface{}{
				"name":  ovsBridgeName,
				"type":  nmstateOVSBridge,
				"state": "up",
				"bridge": map[string]interface{}{
					"options": map[string]interface{}{
						"stp": false,
					},
					"port": []interface{}{
						map[string]interface{}{"name": nic.name},
						map[string]interface{}{"name": ovsBridgeName},
					},
				},
			},
		},
	}
	if routes := state.uplinkRoutes(nic); len(routes) > 0 {
		desired["routes"] = map[string]interface{}{"config": routes}
	}
	if dns := state.dnsConfig(); dns != nil {
		desired["dns-resolver"] = map[string]interface{}{"config": dns}
	}
	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "nmstate.io/v1",
			"kind":       "NodeNetworkConfigurationPolicy",
			"metadata": map[string]interface{}{
				"name": name,
				"labels": map[string]interface{}{
					managedByLabel: managedByK4all,
				},
			},
			"spec": map[string]interface{}{
				"nodeSelector": map[string]interface{}{
					"kubernetes.io/hostname": nodeName,
				},
				"desiredState": desired,
			},
		},
	}
}
