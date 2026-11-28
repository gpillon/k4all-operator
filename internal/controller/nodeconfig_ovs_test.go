package controller

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// reconcileNodeConfig runs one NodeConfig reconcile of a node, with the
// ClusterConfig asking for the OVS bridge or not. nmstate is read on the
// envtest API server, which has no nmstate CRDs: as a cluster where nmstate
// is not installed yet.
func reconcileNodeConfig(t *testing.T, ovsBridge bool) ctrl.Result {
	t.Helper()
	s := gateScheme(t)
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "ovs-node"}}
	cc := &k4allv1alpha1.ClusterConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "k4all-cluster-config"},
		Spec: k4allv1alpha1.ClusterConfigSpec{
			Networking: k4allv1alpha1.NetworkingConfig{CNI: k4allv1alpha1.CNIConfig{Type: "calico"}},
			Features:   k4allv1alpha1.FeaturesConfig{OVSBridge: k4allv1alpha1.OVSBridgeConfig{Enabled: ovsBridge}},
		},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(node, cc).
		WithStatusSubresource(&k4allv1alpha1.NodeConfig{}).Build()
	r := &NodeConfigReconciler{Client: c, Scheme: s, Log: logr.Discard(), APIReader: envtestClient(t)}

	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "ovs-node"}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	return res
}

// The bridge waits for nmstate (its CRDs, then the node's NodeNetworkState):
// the reconcile comes back for it, instead of waiting for the next change of
// the Node, up to five minutes without one.
func TestNodeConfig_ComesBackForTheOVSBridge(t *testing.T) {
	if res := reconcileNodeConfig(t, true); res.RequeueAfter == 0 {
		t.Errorf("ovsBridge enabled, nmstate missing: no requeue")
	}
	if res := reconcileNodeConfig(t, false); res.RequeueAfter != 0 {
		t.Errorf("ovsBridge disabled: requeue after %s", res.RequeueAfter)
	}
}

// A node's network as nmstate reports it (NodeNetworkState currentState),
// the pieces the OVS bridge reads: interfaces, routes and DNS.

func ethernet(name string, ipv4, ipv6 map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{"name": name, "type": "ethernet", "state": "up", "ipv4": ipv4, "ipv6": ipv6}
}

func ovsBridgeIface(name, state string, ports ...string) map[string]interface{} {
	list := make([]interface{}, 0, len(ports))
	for _, p := range ports {
		list = append(list, map[string]interface{}{"name": p})
	}
	return map[string]interface{}{"name": name, "type": "ovs-bridge", "state": state,
		"bridge": map[string]interface{}{"port": list}}
}

func ovsInternal(name, state string, ipv4 map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{"name": name, "type": "ovs-interface", "state": state, "ipv4": ipv4,
		"ipv6": map[string]interface{}{"enabled": false}}
}

// static4 is a static IPv4 address, ip/24.
func static4(ip string) map[string]interface{} {
	return map[string]interface{}{"enabled": true, "dhcp": false,
		"address": []interface{}{map[string]interface{}{"ip": ip, "prefix-length": int64(24)}}}
}

var (
	dhcp4 = map[string]interface{}{"enabled": true, "dhcp": true, "auto-dns": true,
		"address": []interface{}{map[string]interface{}{"ip": "198.51.100.7", "prefix-length": int64(24)}}}
	off = map[string]interface{}{"enabled": false}
)

// defaultRoute is the running default route through iface.
func defaultRoute(iface, gateway string) map[string]interface{} {
	return map[string]interface{}{"destination": "0.0.0.0/0", "next-hop-interface": iface, "next-hop-address": gateway}
}

func currentState(interfaces []interface{}, running, config []interface{}, dns map[string]interface{}) map[string]interface{} {
	state := map[string]interface{}{
		"interfaces": interfaces,
		"routes":     map[string]interface{}{"running": running, "config": config},
	}
	if dns != nil {
		state["dns-resolver"] = map[string]interface{}{"config": dns}
	}
	return state
}

// ovsNode is the node of the OVS bridge tests.
const ovsNode = "n1"

// nodeNetworkState is ovsNode's NodeNetworkState, with current.
func nodeNetworkState(current map[string]interface{}) *unstructured.Unstructured {
	nns := &unstructured.Unstructured{Object: map[string]interface{}{"status": map[string]interface{}{"currentState": current}}}
	nns.SetGroupVersionKind(nnsGVK)
	nns.SetName(ovsNode)
	return nns
}

// k4allNNCP is the NNCP k4all wrote for ovsNode, with the conditions
// nmstate reported (type, status, reason).
func k4allNNCP(conditions ...[3]string) *unstructured.Unstructured {
	nncp := buildOVSBridgeNNCP(nncpName(ovsNode), ovsNode, uplinkNIC{name: "ovs-share", kind: "ethernet",
		ipv4: map[string]interface{}{"enabled": true, "dhcp": true}, ipv6: off}, &networkState{})
	list := make([]interface{}, 0, len(conditions))
	for _, c := range conditions {
		list = append(list, map[string]interface{}{"type": c[0], "status": c[1], "reason": c[2]})
	}
	_ = unstructured.SetNestedSlice(nncp.Object, list, "status", "conditions")
	return nncp
}

// nmstateCluster is a fake cluster with nmstate's kinds, ovsNode, the
// ClusterConfig asking for the OVS bridge, and objs.
func nmstateCluster(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	s := gateScheme(t)
	for _, gvk := range []schema.GroupVersionKind{nncpGVK, nnsGVK} {
		s.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		s.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	cc := &k4allv1alpha1.ClusterConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "k4all-cluster-config"},
		Spec: k4allv1alpha1.ClusterConfigSpec{
			Features: k4allv1alpha1.FeaturesConfig{OVSBridge: k4allv1alpha1.OVSBridgeConfig{Enabled: true}},
		},
	}
	objs = append(objs, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: ovsNode}}, cc)
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&k4allv1alpha1.NodeConfig{}).Build()
}

// reconcileOVSNode runs one NodeConfig reconcile of ovsNode on c and
// returns its NodeConfig status and NNCP (nil: none).
func reconcileOVSNode(t *testing.T, c client.Client) (ctrl.Result, k4allv1alpha1.NetworkInterfaceStatus, *unstructured.Unstructured) {
	t.Helper()
	node := ovsNode
	r := &NodeConfigReconciler{Client: c, Scheme: c.Scheme(), Log: logr.Discard(), APIReader: c}
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: node}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	nc := &k4allv1alpha1.NodeConfig{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: node}, nc); err != nil {
		t.Fatal(err)
	}
	nncp := &unstructured.Unstructured{}
	nncp.SetGroupVersionKind(nncpGVK)
	err = c.Get(context.Background(), types.NamespacedName{Name: nncpName(node)}, nncp)
	if errors.IsNotFound(err) {
		return res, nc.Status.NetworkInterface, nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return res, nc.Status.NetworkInterface, nncp
}

// restoredNode is a node restored from 1.x (k4all#116): ovs-bridge with a
// static address from the restored NetworkManager profiles, and a second
// OVS bridge, ovs-share, whose internal interface holds the default route.
func restoredNode(bridgeState string) map[string]interface{} {
	return currentState([]interface{}{
		ethernet("eno1", off, off),
		ethernet("eno2", off, off),
		ovsBridgeIface("ovs-bridge", bridgeState, "eno1", "ovs-bridge"),
		ovsInternal("ovs-bridge", bridgeState, static4("192.0.2.10")),
		ovsBridgeIface("ovs-share", "up", "eno2", "ovs-share"),
		ovsInternal("ovs-share", "up", static4("203.0.113.10")),
	}, []interface{}{defaultRoute("ovs-share", "203.0.113.1")}, nil, nil)
}

// A node that has the bridge already, and a second OVS bridge whose internal
// interface holds the default route: the bridge is adopted, no NNCP is
// written, and the NodeConfig says so.
func TestNodeConfig_AdoptsTheBridgeTheNodeHas(t *testing.T) {
	c := nmstateCluster(t, nodeNetworkState(restoredNode("up")))

	res, st, nncp := reconcileOVSNode(t, c)

	if nncp != nil {
		t.Fatalf("NNCP %s created on a node that has the bridge: %v", nncp.GetName(), nncp.Object["spec"])
	}
	if st.State != "Ready" || st.Phase != ovsBridgeAdopted {
		t.Errorf("networkInterface %s/%s, want Ready/Adopted", st.State, st.Phase)
	}
	if !strings.Contains(st.Message, "eno1, ovs-bridge") {
		t.Errorf("message %q does not name the bridge and its ports", st.Message)
	}
	if res.RequeueAfter != 0 {
		t.Errorf("requeue after %s for an adopted bridge", res.RequeueAfter)
	}
}

// The interface of the default route is the uplink only when it is a NIC, a
// bond or a VLAN that is no bridge's port: an OVS internal interface or an
// OVS port never is. No NNCP, and the NodeConfig says why.
func TestNodeConfig_NoUplinkThatIsOVS(t *testing.T) {
	for name, tc := range map[string]struct {
		interfaces []interface{}
		via        string
	}{
		"an OVS internal interface": {[]interface{}{
			ethernet("eno2", off, off),
			ovsBridgeIface("ovs-share", "up", "eno2", "ovs-share"),
			ovsInternal("ovs-share", "up", static4("203.0.113.10")),
		}, "ovs-share"},
		"a port of an OVS bridge": {[]interface{}{
			ethernet("eno2", static4("203.0.113.10"), off),
			ovsBridgeIface("ovs-share", "up", "eno2", "ovs-share"),
		}, "eno2"},
		"a port of a bond": {[]interface{}{
			map[string]interface{}{"name": "eno2", "type": "ethernet", "state": "up", "controller": "bond0",
				"ipv4": static4("203.0.113.10")},
		}, "eno2"},
		"a Linux bridge": {[]interface{}{
			map[string]interface{}{"name": "br0", "type": "linux-bridge", "state": "up", "ipv4": static4("203.0.113.10")},
		}, "br0"},
	} {
		t.Run(name, func(t *testing.T) {
			state := currentState(tc.interfaces, []interface{}{defaultRoute(tc.via, "203.0.113.1")}, nil, nil)
			c := nmstateCluster(t, nodeNetworkState(state))

			res, st, nncp := reconcileOVSNode(t, c)

			if nncp != nil {
				t.Fatalf("NNCP created on %s: %v", tc.via, nncp.Object["spec"])
			}
			if st.State != "Error" || st.Phase != "NoUplink" || !strings.Contains(st.Message, tc.via) {
				t.Errorf("networkInterface %s/%s %q, want Error/NoUplink naming %s", st.State, st.Phase, st.Message, tc.via)
			}
			if res.RequeueAfter == 0 {
				t.Error("no requeue: the node's network may change")
			}
		})
	}
}

// ovsBridgeInterface is the bridge's internal interface in nncp's desired state.
func ovsBridgeInterface(t *testing.T, nncp *unstructured.Unstructured) map[string]interface{} {
	t.Helper()
	interfaces, _, _ := unstructured.NestedSlice(nncp.Object, "spec", "desiredState", "interfaces")
	for _, i := range interfaces {
		iface := i.(map[string]interface{})
		if iface["name"] == ovsBridgeName && iface["type"] == nmstateOVSInterface {
			return iface
		}
	}
	t.Fatalf("no ovs-bridge internal interface in %v", interfaces)
	return nil
}

// A node with a static address keeps it: the bridge's internal interface
// gets the uplink's addresses (not its link-local one), the routes set on
// it and the node's DNS, never DHCP.
func TestNodeConfig_TheBridgeKeepsAStaticAddress(t *testing.T) {
	ipv6 := map[string]interface{}{"enabled": true, "dhcp": false, "autoconf": false, "address": []interface{}{
		map[string]interface{}{"ip": "2001:db8::10", "prefix-length": int64(64)},
		map[string]interface{}{"ip": "fe80::1", "prefix-length": int64(64)},
	}}
	route := map[string]interface{}{"destination": "0.0.0.0/0", "next-hop-address": "192.0.2.1",
		"next-hop-interface": "eno1", "metric": int64(100)}
	dns := map[string]interface{}{"server": []interface{}{"192.0.2.53"}, "search": []interface{}{"example.com"}}
	state := currentState([]interface{}{ethernet("eno1", static4("192.0.2.10"), ipv6)},
		[]interface{}{defaultRoute("eno1", "192.0.2.1")}, []interface{}{route}, dns)
	c := nmstateCluster(t, nodeNetworkState(state))

	_, st, nncp := reconcileOVSNode(t, c)

	if nncp == nil {
		t.Fatalf("no NNCP (networkInterface %s/%s %q)", st.State, st.Phase, st.Message)
	}
	br := ovsBridgeInterface(t, nncp)
	if want := static4("192.0.2.10"); !reflect.DeepEqual(br["ipv4"], want) {
		t.Errorf("ovs-bridge ipv4 = %v, want %v", br["ipv4"], want)
	}
	wantV6 := map[string]interface{}{"enabled": true, "dhcp": false, "autoconf": false, "address": []interface{}{
		map[string]interface{}{"ip": "2001:db8::10", "prefix-length": int64(64)},
	}}
	if !reflect.DeepEqual(br["ipv6"], wantV6) {
		t.Errorf("ovs-bridge ipv6 = %v, want %v", br["ipv6"], wantV6)
	}
	if br["copy-mac-from"] != "eno1" {
		t.Errorf("copy-mac-from = %v, want eno1", br["copy-mac-from"])
	}
	routes, _, _ := unstructured.NestedSlice(nncp.Object, "spec", "desiredState", "routes", "config")
	wantRoute := map[string]interface{}{"destination": "0.0.0.0/0", "next-hop-address": "192.0.2.1",
		"next-hop-interface": ovsBridgeName, "metric": int64(100)}
	if !reflect.DeepEqual(routes, []interface{}{wantRoute}) {
		t.Errorf("routes = %v, want %v", routes, []interface{}{wantRoute})
	}
	gotDNS, _, _ := unstructured.NestedMap(nncp.Object, "spec", "desiredState", "dns-resolver", "config")
	if !reflect.DeepEqual(gotDNS, dns) {
		t.Errorf("dns-resolver = %v, want %v", gotDNS, dns)
	}
	if st.Phase != "" {
		t.Errorf("phase %q for a node whose bridge k4all writes", st.Phase)
	}
}

// An uplink on DHCP: the bridge asks DHCP too, with the uplink's MAC, and
// carries no lease as a static address.
func TestNodeConfig_TheBridgeKeepsDHCP(t *testing.T) {
	state := currentState([]interface{}{ethernet("eno1", dhcp4, off)},
		[]interface{}{defaultRoute("eno1", "198.51.100.1")}, nil, nil)
	c := nmstateCluster(t, nodeNetworkState(state))

	_, _, nncp := reconcileOVSNode(t, c)

	if nncp == nil {
		t.Fatal("no NNCP")
	}
	br := ovsBridgeInterface(t, nncp)
	if want := map[string]interface{}{"enabled": true, "dhcp": true, "auto-dns": true}; !reflect.DeepEqual(br["ipv4"], want) {
		t.Errorf("ovs-bridge ipv4 = %v, want %v", br["ipv4"], want)
	}
	if want := map[string]interface{}{"enabled": false}; !reflect.DeepEqual(br["ipv6"], want) {
		t.Errorf("ovs-bridge ipv6 = %v, want %v", br["ipv6"], want)
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(nncp.Object, "spec", "desiredState", "routes"); found {
		t.Error("routes in the policy of a DHCP uplink")
	}
}

// k4all's NNCP of a restored node never applies (its uplink is ovs-share,
// an OVS internal interface): Degraded, FailedToConfigure for ever. While
// the bridge is up, it is deleted, which leaves the node's network as it is
// (nmstate), and the bridge is adopted. Any other NNCP stays.
func TestNodeConfig_DeletesTheFailedNNCPWhileTheBridgeIsUp(t *testing.T) {
	degraded := [][3]string{{"Degraded", "True", "FailedToConfigure"}, {"Available", "False", "FailedToConfigure"}}
	available := [][3]string{{"Available", "True", "SuccessfullyConfigured"}, {"Degraded", "False", "SuccessfullyConfigured"}}
	notOurs := k4allNNCP(degraded...)
	notOurs.SetLabels(map[string]string{"app.kubernetes.io/managed-by": "someone"})
	for name, tc := range map[string]struct {
		nncp    *unstructured.Unstructured
		bridge  string
		deleted bool
	}{
		"failed, bridge up":   {k4allNNCP(degraded...), "up", true},
		"failed, bridge down": {k4allNNCP(degraded...), "down", false},
		"applied":             {k4allNNCP(available...), "up", false},
		"not k4all's":         {notOurs, "up", false},
	} {
		t.Run(name, func(t *testing.T) {
			c := nmstateCluster(t, tc.nncp, nodeNetworkState(restoredNode(tc.bridge)))

			_, st, nncp := reconcileOVSNode(t, c)

			if deleted := nncp == nil; deleted != tc.deleted {
				t.Fatalf("NNCP deleted: %v, want %v", deleted, tc.deleted)
			}
			if tc.deleted && st.Phase != ovsBridgeAdopted {
				t.Errorf("phase %q after the failed NNCP went, want Adopted", st.Phase)
			}
			if !tc.deleted && !reflect.DeepEqual(nncp.Object["spec"], tc.nncp.Object["spec"]) {
				t.Errorf("NNCP changed: %v", nncp.Object["spec"])
			}
		})
	}
	// Deleted, not made again: the next reconcile adopts the bridge.
	c := nmstateCluster(t, k4allNNCP(degraded...), nodeNetworkState(restoredNode("up")))
	reconcileOVSNode(t, c)
	if _, st, nncp := reconcileOVSNode(t, c); nncp != nil || st.Phase != ovsBridgeAdopted {
		t.Errorf("second reconcile: NNCP %v, phase %q; want none, Adopted", nncp != nil, st.Phase)
	}
}
