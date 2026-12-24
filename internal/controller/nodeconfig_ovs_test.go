package controller

import (
	"context"
	"reflect"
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

// legacyBridgePolicy is the policy k4all up to v0.7 wrote for a node's main
// bridge (ovs-bridge-<node>), on the uplink nic with DHCP: a copy of what
// that code rendered, kept here now that the code is gone, with the
// conditions nmstate reported (type, status, reason).
func legacyBridgePolicy(node, nic string, conditions ...[3]string) *unstructured.Unstructured {
	nncp := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "nmstate.io/v1",
		"kind":       "NodeNetworkConfigurationPolicy",
		"metadata": map[string]interface{}{
			"name":   nncpName(node),
			"labels": map[string]interface{}{managedByLabel: managedByK4all},
		},
		"spec": map[string]interface{}{
			"nodeSelector": map[string]interface{}{"kubernetes.io/hostname": node},
			"desiredState": map[string]interface{}{"interfaces": []interface{}{
				map[string]interface{}{"name": nic, "type": "ethernet", "state": "up",
					"ipv4": map[string]interface{}{"enabled": false}, "ipv6": map[string]interface{}{"enabled": false}},
				map[string]interface{}{"name": "ovs-bridge", "type": nmstateOVSInterface, "state": "up", "copy-mac-from": nic,
					"ipv4": map[string]interface{}{"enabled": true, "dhcp": true}, "ipv6": map[string]interface{}{"enabled": false}},
				map[string]interface{}{"name": "ovs-bridge", "type": nmstateOVSBridge, "state": "up",
					"bridge": map[string]interface{}{
						"options": map[string]interface{}{"stp": false},
						"port":    []interface{}{map[string]interface{}{"name": nic}, map[string]interface{}{"name": "ovs-bridge"}},
					}},
			}},
		},
	}}
	list := make([]interface{}, 0, len(conditions))
	for _, c := range conditions {
		list = append(list, map[string]interface{}{"type": c[0], "status": c[1], "reason": c[2]})
	}
	_ = unstructured.SetNestedSlice(nncp.Object, list, "status", "conditions")
	return nncp
}

// k4allNNCP is the policy of the older k4all for ovsNode, with the
// conditions nmstate reported (type, status, reason).
func k4allNNCP(conditions ...[3]string) *unstructured.Unstructured {
	return legacyBridgePolicy(ovsNode, "ovs-share", conditions...)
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

// The NodeConfig reconcile makes no bridge any more: the bridge of the main
// interface is the NetworkBridge ovs-bridge, which the network reconciler
// seeds and rolls out one node at a time (network_main_bridge.go). Before, it
// wrote the node's policy here, on every node at once. It writes none for a
// node whose default route is on a NIC the bridge could take, does not come
// back for one, and says nothing of a bridge in the NodeConfig's status.
func TestNodeConfig_MakesNoPolicyForTheMainBridge(t *testing.T) {
	state := currentState([]interface{}{ethernet("eno1", dhcp4, off)},
		[]interface{}{defaultRoute("eno1", "198.51.100.1")}, nil, nil)
	c := nmstateCluster(t, nodeNetworkState(state))

	res, st, nncp := reconcileOVSNode(t, c)

	if nncp != nil {
		t.Fatalf("the NodeConfig reconcile wrote the policy %s: %v", nncp.GetName(), nncp.Object["spec"])
	}
	if st.State != networkInterfaceReady || st.Phase != "" {
		t.Errorf("networkInterface %s/%s (%s), want Ready with no phase", st.State, st.Phase, st.Message)
	}
	if res.RequeueAfter != 0 {
		t.Errorf("the reconcile comes back after %s for a bridge it does not make", res.RequeueAfter)
	}
}

// A policy of the older k4all is not this reconcile's to change or delete
// while the node is there: the network reconciler takes the node's bridge
// over first, and deletes the policy then. Applied or failed, it stays.
func TestNodeConfig_LeavesThePolicyOfAnOlderK4all(t *testing.T) {
	for name, conditions := range map[string][][3]string{
		"applied": {{"Available", "True", "SuccessfullyConfigured"}, {"Degraded", "False", "SuccessfullyConfigured"}},
		"failed":  {{"Degraded", "True", "FailedToConfigure"}, {"Available", "False", "FailedToConfigure"}},
	} {
		t.Run(name, func(t *testing.T) {
			was := k4allNNCP(conditions...)
			state := currentState([]interface{}{
				ethernet("ovs-share", off, off),
				ovsBridgeIface("ovs-bridge", "up", "ovs-share", "ovs-bridge"),
				ovsInternal("ovs-bridge", "up", dhcp4),
			}, []interface{}{defaultRoute("ovs-bridge", "198.51.100.1")}, nil, nil)
			c := nmstateCluster(t, was, nodeNetworkState(state))

			_, st, nncp := reconcileOVSNode(t, c)

			if nncp == nil {
				t.Fatal("the NodeConfig reconcile deleted the policy")
			}
			if !reflect.DeepEqual(nncp.Object["spec"], was.Object["spec"]) {
				t.Errorf("the policy changed: %v", nncp.Object["spec"])
			}
			if st.Phase != "" {
				t.Errorf("networkInterface phase %q, want none", st.Phase)
			}
		})
	}
}
