package controller

import (
	"fmt"
	"net"
	"slices"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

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
// interface share a name: two entries.
func (s *networkState) interfaces() []map[string]interface{} {
	list, _, _ := unstructured.NestedSlice(s.current, "interfaces")
	out := make([]map[string]interface{}, 0, len(list))
	for _, i := range list {
		if iface, ok := i.(map[string]interface{}); ok {
			out = append(out, iface)
		}
	}
	return out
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
