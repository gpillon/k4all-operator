package controller

import (
	"fmt"
	"net"
	"slices"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// What the node network (NetworkBridge, ClusterNetwork, the inventory)
// reads in a node's NodeNetworkState, next to what the OVS bridge of
// features.ovsBridge reads (nodeconfig_ovs.go).

// The nmstate interface types of the inventory, next to the OVS ones.
const (
	nmstateEthernet    = "ethernet"
	nmstateBond        = "bond"
	nmstateVLAN        = "vlan"
	nmstateLinuxBridge = "linux-bridge"

	nmstateUp     = "up"
	nmstateDown   = "down"
	nmstateAbsent = "absent"
)

// iface is the interface name of type kind; nil when the node has none.
func (s *networkState) iface(name, kind string) map[string]interface{} {
	for _, i := range s.interfaces() {
		if str(i, "name") == name && str(i, "type") == kind {
			return i
		}
	}
	return nil
}

// named are the interfaces called name: an OVS bridge and its internal
// interface are two.
func (s *networkState) named(name string) []map[string]interface{} {
	var out []map[string]interface{}
	for _, i := range s.interfaces() {
		if str(i, "name") == name {
			out = append(out, i)
		}
	}
	return out
}

// leftover tells whether i is an OVS internal interface that nmstate reports
// and the node does not have (k4all-operator#215). When the first apply of a
// network fails, because another machine has its address for example, nmstate
// takes the interface away again, from Open vSwitch and from the kernel, and
// NetworkManager keeps a device of that name, disconnected and without a
// profile, until it restarts. nmstate lists it as down, and fails each NNCP
// that has it absent ("Absent/Down interface ... still found"): the network
// could not be deleted, and nothing else could change on the node.
//
// An interface that is there has a MAC address, a profile or a bridge that
// names it as its port. Only what would remove it, or refuse its name, asks:
// for the rest it is a trace of what was there a moment ago, in a report from
// the middle of an apply (portsByTrace, nodeRender.bridge).
func (s *networkState) leftover(i map[string]interface{}) bool {
	if str(i, "type") != nmstateOVSInterface || str(i, "state") != nmstateDown ||
		str(i, "mac-address") != "" || str(i, "profile-name") != "" || str(i, "controller") != "" {
		return false
	}
	return s.listedBy(str(i, "name")) == ""
}

// listedBy is the OVS bridge that names an interface as its port, also the
// one of the interface's own name; "" when none does.
func (s *networkState) listedBy(name string) string {
	for _, br := range s.interfaces() {
		if str(br, "type") == nmstateOVSBridge && slices.Contains(bridgePorts(br), name) {
			return str(br, "name")
		}
	}
	return ""
}

// present are the interfaces called name without a leftover.
func (s *networkState) present(name string) []map[string]interface{} {
	return slices.DeleteFunc(s.named(name), s.leftover)
}

// controllerOf is the bond or the bridge name is a port of, "" when of
// none: what nmstate reports as its controller, or the bond or bridge
// that lists it.
func (s *networkState) controllerOf(name string) string {
	for _, i := range s.named(name) {
		if c := str(i, "controller"); c != "" {
			return c
		}
	}
	for _, i := range s.interfaces() {
		if str(i, "name") == name {
			continue
		}
		if slices.Contains(ifacePorts(i), name) {
			return str(i, "name")
		}
	}
	return ""
}

// ifacePorts are the ports of a bond or of a bridge. The NICs that Open vSwitch
// bonds are ports of their bridge too.
func ifacePorts(i map[string]interface{}) []string {
	switch str(i, "type") {
	case nmstateBond:
		ports, _, _ := unstructured.NestedStringSlice(i, "link-aggregation", "port")
		return ports
	case nmstateOVSBridge:
		return append(bridgePorts(i), ovsBondNICs(i)...)
	case nmstateLinuxBridge:
		return bridgePorts(i)
	}
	return nil
}

// portTag is the access VLAN of the port name of an OVS bridge interface.
func portTag(br map[string]interface{}, name string) (int32, bool) {
	list, _, _ := unstructured.NestedSlice(br, "bridge", "port")
	for _, p := range list {
		port, _ := p.(map[string]interface{})
		if str(port, "name") != name {
			continue
		}
		vlan, _ := port["vlan"].(map[string]interface{})
		if tag, ok := num(vlan, "tag"); ok && str(vlan, "mode") != "trunk" {
			return int32(tag), true
		}
	}
	return 0, false
}

// num is the number at key of m: nmstate's state comes as JSON, where a
// number is an int64 or a float64.
func num(m map[string]interface{}, key string) (int64, bool) {
	switch v := m[key].(type) {
	case int64:
		return v, true
	case int:
		return int64(v), true
	case int32:
		return int64(v), true
	case float64:
		return int64(v), true
	}
	return 0, false
}

// addresses are an interface's addresses as address/prefix, IPv4 first;
// the IPv6 link-local ones are left out.
func addresses(i map[string]interface{}) []string {
	var out []string
	for _, family := range []string{"ipv4", "ipv6"} {
		ip, _ := i[family].(map[string]interface{})
		if enabled, _ := ip["enabled"].(bool); !enabled {
			continue
		}
		list, _, _ := unstructured.NestedSlice(ip, "address")
		for _, a := range list {
			addr, _ := a.(map[string]interface{})
			parsed := net.ParseIP(str(addr, "ip"))
			if parsed == nil || parsed.IsLinkLocalUnicast() {
				continue
			}
			prefix, _ := num(addr, "prefix-length")
			out = append(out, fmt.Sprintf("%s/%d", parsed, prefix))
		}
	}
	return out
}

// dynamic tells whether an interface takes its addresses from DHCP or
// from IPv6 router advertisements.
func dynamic(i map[string]interface{}) bool {
	for _, family := range []string{"ipv4", "ipv6"} {
		ip, _ := i[family].(map[string]interface{})
		if enabled, _ := ip["enabled"].(bool); !enabled {
			continue
		}
		for _, key := range []string{"dhcp", "autoconf"} {
			if on, _ := ip[key].(bool); on {
				return true
			}
		}
	}
	return false
}

// addressed tells whether an interface carries addressing: addresses, or
// DHCP that gives them.
func addressed(i map[string]interface{}) bool {
	return i != nil && (len(addresses(i)) > 0 || dynamic(i))
}

// defaultGateway is the next hop of the node's default route, IPv4 first.
func (s *networkState) defaultGateway() string {
	routes, _, _ := unstructured.NestedSlice(s.current, "routes", "running")
	for _, dest := range []string{"0.0.0.0/0", "::/0"} {
		for _, r := range routes {
			route, _ := r.(map[string]interface{})
			if str(route, "destination") == dest && str(route, "next-hop-interface") != "" {
				return str(route, "next-hop-address")
			}
		}
	}
	return ""
}

// dnsServers are the DNS servers the node uses.
func (s *networkState) dnsServers() []string {
	for _, source := range []string{"running", "config"} {
		servers, _, _ := unstructured.NestedStringSlice(s.current, "dns-resolver", source, "server")
		if len(servers) > 0 {
			return servers
		}
	}
	return nil
}

// ifaceKey names an interface k4all made on a node, in the NNCP's
// annotation: type/name, as an OVS bridge and its internal interface share
// a name.
func ifaceKey(kind, name string) string { return kind + "/" + name }

// splitIfaceKey is the type and the name of an ifaceKey.
func splitIfaceKey(key string) (kind, name string) {
	kind, name, _ = strings.Cut(key, "/")
	return kind, name
}

// ifaceNames are the names in ifaceKeys, each once, with ", " between several.
func ifaceNames(keys []string) string {
	var names []string
	for _, key := range keys {
		if _, name := splitIfaceKey(key); !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return strings.Join(names, ", ")
}

// sortedKeys are the keys of a set, sorted.
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
