package controller

import (
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

const mainBridgeName = k4allv1alpha1.MainBridgeName

// seedBridge is the NetworkBridge the seed makes.
func seedBridge() k4allv1alpha1.NetworkBridge {
	return testBridge(mainBridgeName, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})
}

// legacyNode is a node as an install of k4all up to v2.7 leaves it:
// ovs-bridge on the NIC ens18, the node's address (ipv4) on the bridge's
// internal interface, the default route through it, and no marker.
func legacyNode(ipv4 map[string]interface{}) *networkState {
	return legacyNodeIn("up", ipv4)
}

// seededYes and seededNo are the two values of the seed's mark.
var seededYes, seededNo = strconv.FormatBool(true), strconv.FormatBool(false)

// legacyMAC is the MAC of the main bridge's internal interface on a
// legacyNode.
const legacyMAC = "52:54:00:00:00:01"

// legacyNodeIn is legacyNode with the bridge and its internal interface in
// state: up, or down.
func legacyNodeIn(state string, ipv4 map[string]interface{}) *networkState {
	nic := ethernet("ens18", off, off)
	nic["controller"] = mainBridgeName
	internal := ovsInternal(mainBridgeName, state, ipv4)
	internal["mac-address"] = legacyMAC
	ifaces := []interface{}{nic, ethernet("ens19", off, off), ovsBridgeIface(mainBridgeName, state, "ens18", mainBridgeName), internal}
	return &networkState{current: currentState(ifaces,
		[]interface{}{defaultRoute(mainBridgeName, "192.0.2.1")},
		[]interface{}{defaultRoute(mainBridgeName, "192.0.2.1")},
		map[string]interface{}{"server": []interface{}{"192.0.2.53"}})}
}

// planTakeOver plans one node, n1, which has the policy of an older k4all
// (takeOver) or not.
func planTakeOver(bridges []k4allv1alpha1.NetworkBridge, state *networkState, takeOver bool) *nodePlan {
	plan := planNetwork(bridges, nil, []planNode{{name: "n1", kind: "worker", state: state, takeOver: takeOver,
		labels: map[string]string{corev1.LabelHostname: "n1"}}})
	return plan.nodes["n1"]
}

// The take-over, in the plan of a node: the bridge an older k4all made is
// the NetworkBridge's from this plan on, and the node's policy says so (its
// made list, the marker on the bridge and on its interface). Nothing else
// changes on the node: the same uplink, the address where it is, the same
// MAC, no address move. Without the policy of the older k4all the bridge is
// one made by hand, and stays Adopted.
func TestPlan_TakesOverTheMainBridge(t *testing.T) {
	bridges := []k4allv1alpha1.NetworkBridge{seedBridge()}
	for name, ipv4 := range map[string]map[string]interface{}{"a static address": static4("192.0.2.10"), "DHCP": dhcp4} {
		t.Run(name, func(t *testing.T) {
			p := planTakeOver(bridges, legacyNode(ipv4), true)

			on := p.bridges[mainBridgeName]
			if on.phase != "" || !on.takenOver || !on.carries || !reflect.DeepEqual(on.uplink, []string{"ens18"}) {
				t.Fatalf("the bridge on the node: %+v", on)
			}
			if want := []string{"ovs-bridge/ovs-bridge", "ovs-interface/ovs-bridge"}; !reflect.DeepEqual(p.made, want) {
				t.Errorf("made = %v, want %v", p.made, want)
			}
			if p.takes || p.gives || p.vipLater != nil || len(p.removing) != 0 {
				t.Errorf("the node's addresses move: takes %t, gives %t, removing %v", p.takes, p.gives, p.removing)
			}
			br := desiredIface(t, p, mainBridgeName, nmstateOVSBridge)
			if got := ovsMark(br, ovsMadeKey); got != ovsMadeBridge {
				t.Errorf("the bridge's marker is %q: %v", got, br)
			}
			ports := br["bridge"].(map[string]interface{})["port"]
			if want := []interface{}{map[string]interface{}{"name": "ens18"}, map[string]interface{}{"name": mainBridgeName}}; !reflect.DeepEqual(ports, want) {
				t.Errorf("ports = %v, want %v", ports, want)
			}
			internal := desiredIface(t, p, mainBridgeName, nmstateOVSInterface)
			if !reflect.DeepEqual(internal["ipv4"], ipConfig(map[string]interface{}{"ipv4": ipv4}, "ipv4")) {
				t.Errorf("the bridge's address: %v, the node has %v", internal["ipv4"], ipv4)
			}
			if internal["mac-address"] != legacyMAC || internal["copy-mac-from"] != nil {
				t.Errorf("the bridge's MAC: %v, copy-mac-from %v", internal["mac-address"], internal["copy-mac-from"])
			}
			if nic := desiredIface(t, p, "ens18", "ethernet"); toJSON(nic["ipv4"]) != `{"enabled":false}` {
				t.Errorf("the uplink: %v", nic)
			}

			// Once nmstate applied it, the plan is the same: nothing is
			// applied again, and the bridge is no longer one to take over.
			after := planOne(t, bridges, nil, asReported(t, legacyNode(ipv4), p), p.made...)
			if after.hash != p.hash || after.bridges[mainBridgeName].takenOver {
				t.Errorf("after the take-over: hash %s, was %s; takenOver %t", after.hash, p.hash, after.bridges[mainBridgeName].takenOver)
			}
		})
	}

	t.Run("a bridge that has the marker already is taken over the same way", func(t *testing.T) {
		marked := asReported(t, legacyNode(dhcp4), planTakeOver(bridges, legacyNode(dhcp4), true))
		p := planTakeOver(bridges, marked, true)
		if on := p.bridges[mainBridgeName]; on.phase != "" || !on.takenOver {
			t.Errorf("the bridge on the node: %+v", on)
		}
	})
}

// What the plan of a node does not take over: a bridge without the policy of
// the older k4all (it is one made by hand, and stays Adopted), a bridge of
// another name, one whose spec cannot be planned, one on a node outside the
// selection. Nothing changes on the node.
func TestPlan_WhatIsNotTakenOver(t *testing.T) {
	bridges := []k4allv1alpha1.NetworkBridge{seedBridge()}
	t.Run("without the policy of the older k4all it is a bridge made by hand", func(t *testing.T) {
		p := planTakeOver(bridges, legacyNode(dhcp4), false)
		if on := p.bridges[mainBridgeName]; on.phase != k4allv1alpha1.NetworkPhaseAdopted || on.takenOver || !on.carries {
			t.Errorf("the bridge on the node: %+v", on)
		}
		if p.desired != nil || len(p.made) != 0 {
			t.Errorf("the node changes: made %v", p.made)
		}
	})
	t.Run("only the bridge of that name", func(t *testing.T) {
		state := legacyNode(dhcp4)
		other := testBridge("br-other", nics("ens19"))
		p := planTakeOver([]k4allv1alpha1.NetworkBridge{other}, state, true)
		if p.intent.bridge(mainBridgeName) != nil || slices.Contains(p.made, "ovs-bridge/ovs-bridge") {
			t.Errorf("a NetworkBridge of another name took the main bridge over: made %v", p.made)
		}
	})
	t.Run("a spec that cannot be planned leaves everything", func(t *testing.T) {
		bad := testBridge(mainBridgeName, nics("ens99"))
		p := planTakeOver([]k4allv1alpha1.NetworkBridge{bad}, legacyNode(dhcp4), true)
		on := p.bridges[mainBridgeName]
		if on.phase != k4allv1alpha1.NetworkPhaseFailed || on.reason != k4allv1alpha1.NetworkReasonKeepsCurrent || on.takenOver {
			t.Errorf("the bridge on the node: %+v", on)
		}
		if p.desired != nil || len(p.made) != 0 || len(p.removing) != 0 {
			t.Errorf("the node changes: made %v, removing %v", p.made, p.removing)
		}
	})
	t.Run("a node outside the selection keeps its bridge", func(t *testing.T) {
		elsewhere := seedBridge()
		elsewhere.Spec.NodeSelector = &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelHostname: "n2"}}
		p := planTakeOver([]k4allv1alpha1.NetworkBridge{elsewhere}, legacyNode(dhcp4), true)
		if on := p.bridges[mainBridgeName]; on.phase != k4allv1alpha1.NetworkPhaseSkipped || on.takenOver {
			t.Errorf("the bridge on the node: %+v", on)
		}
		if p.desired != nil || len(p.made) != 0 || len(p.removing) != 0 {
			t.Errorf("the node changes: made %v, removing %v", p.made, p.removing)
		}
	})
}

// What the removed code refused, the NetworkBridge of the seed refuses too,
// and writes nothing: the interface of the default route is the uplink only
// when it is a NIC, a bond or a VLAN that is no bridge's port. The node says
// why (before, the NodeConfig said NoUplink).
func TestPlan_MainBridgeTakesNoUplinkThatIsOVS(t *testing.T) {
	for name, tc := range map[string]struct {
		interfaces []interface{}
		via, says  string
	}{
		"an OVS internal interface": {[]interface{}{
			ethernet("eno2", off, off),
			ovsBridgeIface("ovs-share", "up", "eno2", "ovs-share"),
			ovsInternal("ovs-share", "up", static4("203.0.113.10")),
		}, "ovs-share", "is an OVS bridge"},
		"a port of an OVS bridge": {[]interface{}{
			ethernet("eno2", static4("203.0.113.10"), off),
			ovsBridgeIface("ovs-share", "up", "eno2", "ovs-share"),
		}, "eno2", "is a port of the OVS bridge ovs-share"},
		"a port of a bond": {[]interface{}{
			map[string]interface{}{"name": "eno2", "type": "ethernet", "state": "up", "controller": "bond0",
				"ipv4": static4("203.0.113.10")},
		}, "eno2", "is a port of bond0"},
		"a Linux bridge": {[]interface{}{
			map[string]interface{}{"name": "br0", "type": "linux-bridge", "state": "up", "ipv4": static4("203.0.113.10")},
		}, "br0", `is of type "linux-bridge"`},
	} {
		t.Run(name, func(t *testing.T) {
			state := &networkState{current: currentState(tc.interfaces, []interface{}{defaultRoute(tc.via, "203.0.113.1")}, nil, nil)}
			p := planOne(t, []k4allv1alpha1.NetworkBridge{seedBridge()}, nil, state)
			on := p.bridges[mainBridgeName]
			if on.phase != k4allv1alpha1.NetworkPhaseFailed || !strings.Contains(on.message, tc.via) || !strings.Contains(on.message, tc.says) {
				t.Errorf("the bridge on the node: %+v, want Failed naming %s, which %s", on, tc.via, tc.says)
			}
			if p.desired != nil || len(p.made) != 0 {
				t.Errorf("a policy is written: %v", p.desired)
			}
		})
	}
}

// A node restored with its bridge (k4all#116): ovs-bridge with a static
// address, and a second OVS bridge whose internal interface holds the default
// route. No policy of k4all made that bridge: it is Adopted, and nothing is
// written (before, the NodeConfig said Adopted).
func TestPlan_MainBridgeOfARestoredNodeIsAdopted(t *testing.T) {
	state := &networkState{current: currentState([]interface{}{
		ethernet("eno1", off, off),
		ethernet("eno2", off, off),
		ovsBridgeIface("ovs-bridge", "up", "eno1", "ovs-bridge"),
		ovsInternal("ovs-bridge", "up", static4("192.0.2.10")),
		ovsBridgeIface("ovs-share", "up", "eno2", "ovs-share"),
		ovsInternal("ovs-share", "up", static4("203.0.113.10")),
	}, []interface{}{defaultRoute("ovs-share", "203.0.113.1")}, nil, nil)}

	p := planOne(t, []k4allv1alpha1.NetworkBridge{seedBridge()}, nil, state)

	if on := p.bridges[mainBridgeName]; on.phase != k4allv1alpha1.NetworkPhaseAdopted || !reflect.DeepEqual(on.uplink, []string{"eno1"}) {
		t.Errorf("the bridge on the node: %+v", on)
	}
	if p.desired != nil {
		t.Errorf("a policy is written: %v", p.desired)
	}
}

func seedConfig(field bool, annotations map[string]string) *k4allv1alpha1.ClusterConfig {
	return &k4allv1alpha1.ClusterConfig{ObjectMeta: metav1.ObjectMeta{Name: "k4all-cluster-config", Annotations: annotations},
		Spec: k4allv1alpha1.ClusterConfigSpec{Features: k4allv1alpha1.FeaturesConfig{OVSBridge: k4allv1alpha1.OVSBridgeConfig{Enabled: field}}}}
}

// The seed's decision, case by case. It decides once: a mark, "true" or
// "false", ends it. A cluster installed with the bridge gets the object, born
// confirmed, for every node when the field is on; with the field off, for
// the nodes that have the bridge only. The mark waits for the object's status
// to say every node.
func TestDecideSeed(t *testing.T) {
	nodes := []corev1.Node{*labNode("n1", true), *labNode("n2", false)}
	existing := func(annotations map[string]string, reported ...string) *k4allv1alpha1.NetworkBridge {
		b := seedBridge()
		b.Annotations = annotations
		for _, n := range reported {
			b.Status.Nodes = append(b.Status.Nodes, k4allv1alpha1.BridgeNodeStatus{Name: n, Phase: k4allv1alpha1.NetworkPhaseAdopted})
		}
		return &b
	}
	deleting := existing(nil)
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	const everyNode, none = "*", "-"
	for _, tc := range []struct {
		name      string
		config    *k4allv1alpha1.ClusterConfig
		installed bool
		existing  *k4allv1alpha1.NetworkBridge
		have      []string
		mark      string
		creates   string // everyNode, none, or the hostnames it selects
	}{
		{name: "no ClusterConfig yet: nothing", installed: true, creates: none},
		{name: "decided already, with the bridge: never again",
			config:    seedConfig(true, map[string]string{k4allv1alpha1.MainBridgeSeededAnnotation: seededYes}),
			installed: true, creates: none},
		{name: "decided already, without: never again, though the field is on now",
			config:    seedConfig(true, map[string]string{k4allv1alpha1.MainBridgeSeededAnnotation: seededNo}),
			installed: true, creates: none},
		{name: "installed without the bridge: none", config: seedConfig(false, nil), mark: seededNo, creates: none},
		{name: "installed with it, the field on: the object, for every node",
			config: seedConfig(true, nil), installed: true, have: []string{"n1"}, creates: everyNode},
		{name: "installed with it, the field on, a fresh install: the object, for every node",
			config: seedConfig(true, nil), installed: true, creates: everyNode},
		{name: "installed with it, the field off: the nodes that have it, and no other",
			config: seedConfig(false, nil), installed: true, have: []string{"n1"}, creates: "n1"},
		{name: "installed with it, the field off, no node has it: none",
			config: seedConfig(false, nil), installed: true, mark: seededNo, creates: none},
		{name: "the object is there, its status says no node yet: wait",
			config: seedConfig(true, nil), installed: true, existing: existing(nil), creates: none},
		{name: "the object is there, its status misses a node: wait",
			config: seedConfig(true, nil), installed: true, existing: existing(nil, "n1"), creates: none},
		{name: "the object is there, its status says every node: decided",
			config: seedConfig(true, nil), installed: true, existing: existing(nil, "n2", "n1"), mark: seededYes, creates: none},
		{name: "an object the admin made, not confirmed yet, is kept as it is",
			config: seedConfig(true, nil), installed: true, existing: existing(confirmTimeout("2m"), "n1", "n2"), mark: seededYes, creates: none},
		{name: "an object that is being deleted is not made again",
			config: seedConfig(true, nil), installed: true, existing: deleting, mark: seededYes, creates: none},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := decideSeed(tc.config, tc.installed, tc.existing, nodes, tc.have)
			if d.mark != tc.mark {
				t.Errorf("mark = %q, want %q", d.mark, tc.mark)
			}
			if (d.create != nil) != (tc.creates != none) {
				t.Fatalf("creates %v, want %q", d.create, tc.creates)
			}
			if d.create == nil {
				return
			}
			b := d.create
			if b.Name != mainBridgeName || b.Spec.Uplink == nil || !b.Spec.Uplink.DefaultRoute || len(b.Spec.Uplink.Interfaces) != 0 {
				t.Errorf("the object: %s %+v", b.Name, b.Spec)
			}
			if _, asks := b.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation]; asks || !bridgeConfirmed(b) {
				t.Errorf("the object asks for a confirmation: nobody gives it, and it would be deleted, with the bridge: %v", b.Annotations)
			}
			if d.mark != "" {
				t.Errorf("the mark %q is written with the object: Cilium's devices would lose the bridge until its status says the nodes", d.mark)
			}
			if tc.creates == everyNode {
				if b.Spec.NodeSelector != nil {
					t.Errorf("nodeSelector = %v, want none", b.Spec.NodeSelector)
				}
				return
			}
			selector, err := nodeSelectorOf(b.Spec.NodeSelector)
			if err != nil {
				t.Fatal(err)
			}
			var selected []string
			for _, n := range nodes {
				if selector.Matches(labels.Set(n.Labels)) {
					selected = append(selected, n.Name)
				}
			}
			if strings.Join(selected, ",") != tc.creates {
				t.Errorf("selects %v, want %s", selected, tc.creates)
			}
			if joins := labNode("n9", false); selector.Matches(labels.Set(joins.Labels)) {
				t.Error("a node that joins while the field is off gets the bridge")
			}
		})
	}
}

// The policies of the older k4all: ovs-bridge-<node>, labelled as k4all's.
// The network rollout's own policy, and a policy somebody else labelled, are
// none.
func TestLegacyPolicyNode(t *testing.T) {
	policy := func(name string, with map[string]string) *unstructured.Unstructured {
		p := &unstructured.Unstructured{}
		p.SetName(name)
		p.SetLabels(with)
		return p
	}
	ours := map[string]string{managedByLabel: managedByK4all}
	for _, tc := range []struct {
		policy *unstructured.Unstructured
		want   string
	}{
		{policy("ovs-bridge-n1", ours), "n1"},
		{policy("ovs-bridge-kube-control-q53oz.example.org", ours), "kube-control-q53oz.example.org"},
		{policy("ovs-bridge-n1", nil), ""},
		{policy("ovs-bridge-n1", map[string]string{managedByLabel: "someone"}), ""},
		{policy("k4all-network-n1", map[string]string{managedByLabel: managedByK4all, k4allv1alpha1.NetworkManagedByLabel: labelTrue}), ""},
		{policy("ovs-bridge-n1", map[string]string{managedByLabel: managedByK4all, k4allv1alpha1.NetworkManagedByLabel: labelTrue}), ""},
		{policy("something-else", ours), ""},
		{policy("ovs-bridge-", ours), ""},
	} {
		if got := legacyPolicyNode(tc.policy); got != tc.want {
			t.Errorf("legacyPolicyNode(%s, %v) = %q, want %q", tc.policy.GetName(), tc.policy.GetLabels(), got, tc.want)
		}
	}
}
