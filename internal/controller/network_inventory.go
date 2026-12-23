package controller

import (
	"net"
	"slices"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// inventoryTypes are the interface types of NodeConfig.status.network.
var inventoryTypes = []string{nmstateEthernet, nmstateBond, nmstateVLAN, nmstateOVSBridge, nmstateOVSInterface, nmstateLinuxBridge}

// cniInterfacePrefixes name the interfaces of a kept type that belong to a
// CNI, to the container runtime or to a network test: never the admin's.
// Most of what a CNI makes is of a type the inventory drops anyway (veth,
// vxlan, dummy, tunnels).
var cniInterfacePrefixes = []string{
	"cali", "cilium", "lxc", "veth", "tunl", "vxlan", "flannel", "cni", "docker", "podman",
	"kube-ipvs", "nodelocaldns", "ovs-system", "genev", "tap", networkTestInterfacePrefix,
}

// inventoried tells whether an interface of the node's NodeNetworkState
// goes into the inventory.
func inventoried(i map[string]interface{}) bool {
	name := str(i, "name")
	if name == "" || !slices.Contains(inventoryTypes, str(i, "type")) || phantom(i) {
		return false
	}
	for _, prefix := range cniInterfacePrefixes {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	return true
}

// phantom tells whether nmstate reports an ethernet interface the node does
// not have: NetworkManager keeps one it saw for a moment (the veth of a pod
// before it moves into it: eth0, tmp19bf9), without a link, and nmstate
// lists it with a name and no MAC address. Every NIC has one, also when it
// is down. The state alone does not tell: a NIC that NetworkManager does not
// manage is "ignore" too.
func phantom(i map[string]interface{}) bool {
	return str(i, "type") == nmstateEthernet && str(i, "state") != nmstateUp && str(i, "mac-address") == ""
}

// nodeNetworkInventory is NodeConfig.status.network: the node's interfaces
// as nmstate reports them, with the NetworkBridge and the ClusterNetwork
// each one belongs to. observedAt is left to the caller. nil without a
// NodeNetworkState.
func nodeNetworkInventory(state *networkState, node *corev1.Node, bridges []k4allv1alpha1.NetworkBridge,
	networks []k4allv1alpha1.ClusterNetwork) *k4allv1alpha1.NodeNetworkStatus {
	if state == nil {
		return nil
	}
	out := &k4allv1alpha1.NodeNetworkStatus{
		DefaultRouteInterface: state.defaultRouteInterface(),
		DefaultGateway:        state.defaultGateway(),
		DNSServers:            state.dnsServers(),
	}
	nodeIPs := map[string]bool{}
	for _, a := range node.Status.Addresses {
		if a.Type == corev1.NodeInternalIP {
			if ip := net.ParseIP(a.Address); ip != nil {
				nodeIPs[ip.String()] = true
			}
		}
	}
	bridgeOf := inventoryBridges(state, bridges)
	networkOf := map[string]string{}
	for _, n := range networks {
		if n.Spec.NodeAccess != nil {
			networkOf[networkInterfaceName(n.Name)] = n.Name
		}
	}

	for _, i := range state.interfaces() {
		if !inventoried(i) {
			continue
		}
		name, kind := str(i, "name"), str(i, "type")
		entry := k4allv1alpha1.NodeInterface{
			Name: name, Type: kind, State: "down",
			MAC:       strings.ToUpper(str(i, "mac-address")),
			Addresses: addresses(i),
			DHCP:      leased(i),
			Ports:     ifacePorts(i),
			Bridge:    bridgeOf[ifaceKey(kind, name)],
			Neighbor:  lldpNeighbor(i),
		}
		if str(i, "state") == nmstateUp {
			entry.State = nmstateUp
		}
		if mtu, ok := num(i, "mtu"); ok {
			entry.MTU = int32(mtu)
		}
		if ethernet, _ := i["ethernet"].(map[string]interface{}); ethernet != nil {
			// nmstate says -1 or 0 for a link that is down.
			if speed, ok := num(ethernet, "speed"); ok && speed > 0 {
				entry.SpeedMbps = int32(speed)
			}
		}
		// An OVS bridge is the controller of its ports, also of the internal
		// interface with its own name; it is not its own.
		if kind != nmstateOVSBridge && kind != nmstateLinuxBridge {
			entry.Controller = inventoryController(state, name, kind)
		}
		switch kind {
		case nmstateBond:
			entry.BondMode, _, _ = unstructured.NestedString(i, "link-aggregation", "mode")
		case nmstateVLAN:
			vlan, _ := i["vlan"].(map[string]interface{})
			if id, ok := num(vlan, "id"); ok {
				id32 := int32(id)
				entry.VLAN = &id32
			}
			entry.BaseInterface = str(vlan, "base-iface")
		}
		if br := state.iface(entry.Controller, nmstateOVSBridge); br != nil && entry.Controller != "" {
			if tag, ok := portTag(br, name); ok {
				entry.VLAN = &tag
			}
			if kind == nmstateOVSInterface && networkOf[name] != "" {
				entry.Network = networkOf[name]
			}
		}
		entry.Management = name == out.DefaultRouteInterface && kind != nmstateOVSBridge
		for _, a := range entry.Addresses {
			ip, _, _ := strings.Cut(a, "/")
			if nodeIPs[ip] {
				entry.Management = true
			}
		}
		out.Interfaces = append(out.Interfaces, entry)
	}
	sort.SliceStable(out.Interfaces, func(a, b int) bool {
		x, y := out.Interfaces[a], out.Interfaces[b]
		if x.Name != y.Name {
			return x.Name < y.Name
		}
		return x.Type < y.Type
	})
	return out
}

// leased tells whether the addresses of an interface come from DHCP (or, on
// one with IPv6 only, from router advertisements). Not dynamic: that is
// whether anything could give it one, and NetworkManager leaves IPv6
// automatic on a NIC with a static IPv4 address.
func leased(i map[string]interface{}) bool {
	if v4, _ := i["ipv4"].(map[string]interface{}); v4 != nil {
		if enabled, _ := v4["enabled"].(bool); enabled {
			dhcp, _ := v4["dhcp"].(bool)
			return dhcp
		}
	}
	return len(addresses(i)) > 0 && dynamic(i)
}

// inventoryController is the bond or the bridge the interface name of type
// kind is a port of. An OVS internal interface named as its bridge is a
// port of that bridge.
func inventoryController(state *networkState, name, kind string) string {
	if kind == nmstateOVSInterface {
		if br := state.iface(name, nmstateOVSBridge); br != nil && slices.Contains(bridgePorts(br), name) {
			return name
		}
	}
	for _, i := range state.named(name) {
		if str(i, "type") == kind && str(i, "controller") != "" {
			return str(i, "controller")
		}
	}
	for _, i := range state.interfaces() {
		if str(i, "name") != name && slices.Contains(ifacePorts(i), name) {
			return str(i, "name")
		}
	}
	return ""
}

// inventoryBridges maps the interfaces that belong to a NetworkBridge (the
// bridge, its internal interface, its uplink, the NICs of its bond) to the
// bridge's name, by ifaceKey.
func inventoryBridges(state *networkState, bridges []k4allv1alpha1.NetworkBridge) map[string]string {
	out := map[string]string{}
	for _, b := range bridges {
		br := state.iface(b.Name, nmstateOVSBridge)
		if br == nil {
			continue
		}
		out[ifaceKey(nmstateOVSBridge, b.Name)] = b.Name
		for _, port := range bridgePorts(br) {
			for _, i := range state.named(port) {
				kind := str(i, "type")
				switch {
				case kind == nmstateOVSInterface && port == b.Name:
					out[ifaceKey(kind, port)] = b.Name
				case kind == nmstateOVSInterface || kind == nmstateOVSBridge:
					// A network's port, or another bridge of that name.
				default:
					out[ifaceKey(kind, port)] = b.Name
					for _, member := range ifacePorts(i) {
						for _, m := range state.named(member) {
							out[ifaceKey(str(m, "type"), member)] = b.Name
						}
					}
				}
			}
		}
	}
	return out
}

// lldpNeighbor is the switch port LLDP reports on an interface: nmstate
// gives each neighbor as a list of TLVs; the first neighbor is taken.
func lldpNeighbor(i map[string]interface{}) *k4allv1alpha1.InterfaceNeighbor {
	neighbors, _, _ := unstructured.NestedSlice(i, "lldp", "neighbors")
	for _, n := range neighbors {
		tlvs, _ := n.([]interface{})
		out := &k4allv1alpha1.InterfaceNeighbor{}
		for _, t := range tlvs {
			tlv, _ := t.(map[string]interface{})
			if v := str(tlv, "system-name"); v != "" {
				out.SystemName = v
			}
			if v := str(tlv, "port-id"); v != "" {
				out.PortID = v
			}
			if v := str(tlv, "port-description"); v != "" {
				out.PortDescription = v
			}
			vlans, _ := tlv["ieee-802-1-vlans"].([]interface{})
			for _, v := range vlans {
				vlan, _ := v.(map[string]interface{})
				if vid, ok := num(vlan, "vid"); ok && !slices.Contains(out.VLANs, int32(vid)) {
					out.VLANs = append(out.VLANs, int32(vid))
				}
			}
		}
		slices.Sort(out.VLANs)
		if out.SystemName != "" || out.PortID != "" || out.PortDescription != "" || len(out.VLANs) > 0 {
			return out
		}
	}
	return nil
}

// keepObservedAt gives the new inventory the time of the one the status
// has when nothing else differs, and now otherwise: the status is written
// when the node's network changed, not every time nmstate reports.
func keepObservedAt(previous, current *k4allv1alpha1.NodeNetworkStatus, now metav1.Time) {
	if current == nil {
		return
	}
	if previous != nil && previous.ObservedAt != nil {
		was := previous.DeepCopy()
		was.ObservedAt = nil
		if equality.Semantic.DeepEqual(was, current) {
			current.ObservedAt = previous.ObservedAt
			return
		}
	}
	current.ObservedAt = &now
}

// interfaceNameMax is the longest name a Linux interface takes.
const interfaceNameMax = 15

// networkInterfaceName is the name of the nodes' interface on a
// ClusterNetwork: the network's name when it fits a Linux interface, else
// its first characters and a short hash of the whole.
func networkInterfaceName(network string) string {
	return shortInterfaceName(network)
}

// shortInterfaceName is name when it fits a Linux interface (15
// characters), else its first 9, a dash and 5 characters of its hash.
func shortInterfaceName(name string) string {
	if len(name) <= interfaceNameMax {
		return name
	}
	return strings.TrimRight(name[:9], "-.") + "-" + hashHex([]byte(name), 5)
}
