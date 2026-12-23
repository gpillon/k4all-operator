package controller

import (
	"reflect"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// inventoryState is a node as nmstate reports it: a management NIC under
// the bridge br0 with the node's address, a bond with a tagged network
// port under brlab, a VLAN interface, and what a CNI leaves around.
func inventoryState() *networkState {
	nic := map[string]interface{}{"name": "ens18", "type": "ethernet", "state": "up", "mac-address": "52:54:00:aa:bb:01",
		"mtu": int64(1500), "controller": "br0", "ethernet": map[string]interface{}{"speed": int64(10000)},
		"ipv4": off, "ipv6": off,
		"lldp": map[string]interface{}{"enabled": true, "neighbors": []interface{}{[]interface{}{
			map[string]interface{}{"type": int64(5), "system-name": "sw-rack1"},
			map[string]interface{}{"type": int64(2), "port-id": "Gi1/0/7", "port-id-type": int64(5)},
			map[string]interface{}{"type": int64(4), "port-description": "node-1 mgmt"},
			map[string]interface{}{"type": int64(127), "subtype": int64(3), "ieee-802-1-vlans": []interface{}{
				map[string]interface{}{"name": "storage", "vid": int64(7)}, map[string]interface{}{"name": "mgmt", "vid": float64(1)}}},
		}}}}
	internal := map[string]interface{}{"name": "br0", "type": "ovs-interface", "state": "up", "mac-address": "52:54:00:aa:bb:01",
		"ipv4": map[string]interface{}{"enabled": true, "dhcp": true, "address": []interface{}{
			map[string]interface{}{"ip": "192.0.2.10", "prefix-length": int64(24)}}},
		"ipv6": map[string]interface{}{"enabled": true, "address": []interface{}{
			map[string]interface{}{"ip": "fe80::1", "prefix-length": int64(64)},
			map[string]interface{}{"ip": "2001:db8::10", "prefix-length": int64(64)}}}}
	member := func(name string) map[string]interface{} {
		return map[string]interface{}{"name": name, "type": "ethernet", "state": "down", "controller": "bond-brlab", "mac-address": "52:54:00:aa:bb:02",
			"ethernet": map[string]interface{}{"speed": int64(-1)}}
	}
	bond := map[string]interface{}{"name": "bond-brlab", "type": "bond", "state": "up",
		"link-aggregation": map[string]interface{}{"mode": "802.3ad", "port": []interface{}{"ens19", "ens20"}}}
	brlab := map[string]interface{}{"name": "brlab", "type": "ovs-bridge", "state": "up", "bridge": map[string]interface{}{
		"port": []interface{}{map[string]interface{}{"name": "bond-brlab"},
			map[string]interface{}{"name": "stor7", "vlan": map[string]interface{}{"mode": "access", "tag": int64(7)}}}}}
	port := ovsInternal("stor7", "up", static4("192.168.77.10"))
	vlan := map[string]interface{}{"name": "ens21.30", "type": "vlan", "state": "up",
		"vlan": map[string]interface{}{"id": int64(30), "base-iface": "ens21"}}
	cni := []interface{}{
		map[string]interface{}{"name": "lo", "type": "loopback", "state": "up"},
		map[string]interface{}{"name": "cali1234", "type": "veth", "state": "up"},
		map[string]interface{}{"name": "cali5678", "type": "ethernet", "state": "up"},
		map[string]interface{}{"name": "cilium_host", "type": "ethernet", "state": "up"},
		map[string]interface{}{"name": "lxc9", "type": "ethernet", "state": "up"},
		map[string]interface{}{"name": "vxlan.calico", "type": "vxlan", "state": "up"},
		map[string]interface{}{"name": "nodelocaldns", "type": "dummy", "state": "up"},
		map[string]interface{}{"name": "k4tabcd", "type": "ovs-interface", "state": "up"},
	}
	ifaces := append([]interface{}{nic, ovsBridgeIface("br0", "up", "ens18", "br0"), internal,
		member("ens19"), member("ens20"), bond, brlab, port, vlan}, cni...)
	state := currentState(ifaces, []interface{}{defaultRoute("br0", "192.0.2.1")}, nil, nil)
	state["dns-resolver"] = map[string]interface{}{"running": map[string]interface{}{"server": []interface{}{"192.0.2.53"}}}
	return &networkState{current: state}
}

func TestNodeNetworkInventory(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.0.2.10"}}}}
	bridges := []k4allv1alpha1.NetworkBridge{testBridge("br0", nil), testBridge("brlab", nil)}
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", "brlab", 7, staticAccess("n1", "192.168.77.10/24"))}
	got := nodeNetworkInventory(inventoryState(), node, bridges, networks)

	if got.DefaultRouteInterface != labBridge || got.DefaultGateway != "192.0.2.1" || !reflect.DeepEqual(got.DNSServers, []string{"192.0.2.53"}) {
		t.Errorf("routes and DNS: %+v", got)
	}
	byKey := map[string]k4allv1alpha1.NodeInterface{}
	keys := make([]string, 0, len(got.Interfaces))
	for _, i := range got.Interfaces {
		byKey[ifaceKey(i.Type, i.Name)] = i
		keys = append(keys, ifaceKey(i.Type, i.Name))
	}
	// The CNI's interfaces and a test's are left out; a bridge and its
	// internal interface are two entries.
	wantKeys := []string{"bond/bond-brlab", "ovs-bridge/br0", "ovs-interface/br0", "ovs-bridge/brlab",
		"ethernet/ens18", "ethernet/ens19", "ethernet/ens20", "vlan/ens21.30", "ovs-interface/stor7"}
	if !reflect.DeepEqual(keys, wantKeys) {
		t.Errorf("interfaces = %v, want %v", keys, wantKeys)
	}

	seven, thirty := int32(7), int32(30)
	want := map[string]k4allv1alpha1.NodeInterface{
		"ethernet/ens18": {Name: "ens18", Type: "ethernet", State: "up", MAC: "52:54:00:AA:BB:01", MTU: 1500, SpeedMbps: 10000,
			Controller: "br0", Bridge: "br0", Neighbor: &k4allv1alpha1.InterfaceNeighbor{
				SystemName: "sw-rack1", PortID: "Gi1/0/7", PortDescription: "node-1 mgmt", VLANs: []int32{1, 7}}},
		"ovs-bridge/br0": {Name: "br0", Type: "ovs-bridge", State: "up", Ports: []string{"ens18", "br0"}, Bridge: "br0"},
		"ovs-interface/br0": {Name: "br0", Type: "ovs-interface", State: "up", MAC: "52:54:00:AA:BB:01", DHCP: true,
			Addresses: []string{"192.0.2.10/24", "2001:db8::10/64"}, Controller: "br0", Bridge: "br0", Management: true},
		"ethernet/ens19":  {Name: "ens19", Type: "ethernet", State: "down", MAC: "52:54:00:AA:BB:02", Controller: "bond-brlab", Bridge: "brlab"},
		"bond/bond-brlab": {Name: "bond-brlab", Type: "bond", State: "up", Ports: []string{"ens19", "ens20"}, BondMode: "802.3ad", Controller: "brlab", Bridge: "brlab"},
		"ovs-interface/stor7": {Name: "stor7", Type: "ovs-interface", State: "up", Addresses: []string{"192.168.77.10/24"},
			Controller: "brlab", VLAN: &seven, Network: "stor7"},
		"vlan/ens21.30": {Name: "ens21.30", Type: "vlan", State: "up", VLAN: &thirty, BaseInterface: "ens21"},
	}
	for key, w := range want {
		if g := byKey[key]; !reflect.DeepEqual(g, w) {
			t.Errorf("%s:\n got %+v\nwant %+v", key, g, w)
		}
	}
	if nodeNetworkInventory(nil, node, nil, nil) != nil {
		t.Error("an inventory without a NodeNetworkState")
	}
}

// The inventory's time moves when the node's network changed, not at every
// report of nmstate.
func TestKeepObservedAt(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}}
	first := nodeNetworkInventory(inventoryState(), node, nil, nil)
	then := metav1.NewTime(time.Unix(1000, 0))
	keepObservedAt(nil, first, then)
	again := nodeNetworkInventory(inventoryState(), node, nil, nil)
	keepObservedAt(first, again, metav1.NewTime(time.Unix(2000, 0)))
	if !again.ObservedAt.Equal(&then) {
		t.Errorf("observedAt moved without a change: %v", again.ObservedAt)
	}
	changed := nodeNetworkInventory(inventoryState(), node, []k4allv1alpha1.NetworkBridge{testBridge("br0", nil)}, nil)
	keepObservedAt(first, changed, metav1.NewTime(time.Unix(2000, 0)))
	if changed.ObservedAt.Unix() != 2000 {
		t.Errorf("observedAt did not move with a change: %v", changed.ObservedAt)
	}
	before := k4allv1alpha1.NodeConfigStatus{Network: first, NetworkInterface: k4allv1alpha1.NetworkInterfaceStatus{LastUpdateTime: then}}
	after := *before.DeepCopy()
	after.NetworkInterface.LastUpdateTime = metav1.NewTime(time.Unix(3000, 0))
	if nodeConfigStatusChanged(&before, &after) {
		t.Error("a status that differs in its timestamp only is written")
	}
}

// "DHCP" is said of addresses that DHCP gave, not of a static IPv4 address
// next to an automatic IPv6 that found nothing: what NetworkManager reports
// of a node installed with a static address.
func TestInventory_DHCP(t *testing.T) {
	ip := func(dhcp, autoconf bool, addresses ...string) map[string]interface{} {
		out := map[string]interface{}{"enabled": true, "dhcp": dhcp, "autoconf": autoconf}
		list := make([]interface{}, 0, len(addresses))
		for _, a := range addresses {
			list = append(list, map[string]interface{}{"ip": a, "prefix-length": int64(64)})
		}
		out["address"] = list
		return out
	}
	for name, tt := range map[string]struct {
		v4, v6 map[string]interface{}
		want   bool
	}{
		"static, IPv6 automatic without an address": {v4: ip(false, false, "192.0.2.10"), v6: ip(true, true, "fe80::1")},
		"static, IPv6 from the router":              {v4: ip(false, false, "192.0.2.10"), v6: ip(true, true, "2001:db8::1")},
		"DHCP":                                      {v4: ip(true, false, "192.0.2.10"), v6: ip(true, true), want: true},
		"DHCP that has not answered":                {v4: ip(true, false), v6: off, want: true},
		"IPv6 only, from the router":                {v4: off, v6: ip(true, true, "2001:db8::1"), want: true},
		"no address at all":                         {v4: off, v6: ip(true, true, "fe80::1")},
	} {
		got := nodeNetworkInventory(&networkState{current: currentState([]interface{}{ethernet("ens18", tt.v4, tt.v6)}, nil, nil, nil)},
			&corev1.Node{}, nil, nil)
		if len(got.Interfaces) != 1 || got.Interfaces[0].DHCP != tt.want {
			t.Errorf("%s: %+v, want DHCP %t", name, got.Interfaces, tt.want)
		}
	}
}

// What NetworkManager remembers of a pod's veth is no NIC of the node: not
// in the inventory, and no uplink. A NIC that is down, or that
// NetworkManager does not manage, is one.
func TestInventory_PhantomNICs(t *testing.T) {
	nic := func(name, state, mac string) map[string]interface{} {
		out := map[string]interface{}{"name": name, "type": nmstateEthernet, "state": state}
		if mac != "" {
			out["mac-address"] = mac
		}
		return out
	}
	state := &networkState{current: currentState([]interface{}{nic("eth0", "ignore", ""), nic("tmp19bf9", "down", ""),
		nic("ens19", "down", "52:54:00:AA:BB:02"), nic("ens20", "ignore", "52:54:00:AA:BB:03")}, nil, nil, nil)}
	got := make([]string, 0, 4)
	for _, i := range nodeNetworkInventory(state, &corev1.Node{}, nil, nil).Interfaces {
		got = append(got, i.Name)
	}
	if !reflect.DeepEqual(got, []string{"ens19", "ens20"}) {
		t.Errorf("the node's NICs: %v", got)
	}
	p := planOne(t, []k4allv1alpha1.NetworkBridge{testBridge(labBrlab, nics("eth0"))}, nil, state)
	if on := p.bridges[labBrlab]; on.message != "the node has no interface named eth0" {
		t.Errorf("a bridge on it: %+v", on)
	}
}
