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

// askedBridge is seedBridge with the take-over asked for by its annotation.
func askedBridge() k4allv1alpha1.NetworkBridge {
	b := seedBridge()
	b.Annotations = map[string]string{k4allv1alpha1.MainBridgeTakeOverAnnotation: seededYes}
	return b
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
	unconfirmedGoing := existing(confirmTimeout("2m"), "n1", "n2")
	unconfirmedGoing.DeletionTimestamp = &now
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
		// Its own undo may delete it: were the mark written now, the cluster
		// would end with no object and none made again.
		{name: "an object the admin made, not confirmed yet: wait",
			config: seedConfig(true, nil), installed: true, existing: existing(confirmTimeout("2m"), "n1", "n2"), creates: none},
		{name: "an object nobody confirmed, deleted by its undo: wait, and the next one is the seed's",
			config: seedConfig(true, nil), installed: true, existing: unconfirmedGoing, creates: none},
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

// withPort adds a port to the main bridge a node reports, and its interface
// when kind is not "".
func withPort(state *networkState, name, kind string) *networkState {
	ifaces := state.current["interfaces"].([]interface{})
	for _, i := range ifaces {
		iface := i.(map[string]interface{})
		if iface["name"] != mainBridgeName || iface["type"] != nmstateOVSBridge {
			continue
		}
		bridge := iface["bridge"].(map[string]interface{})
		bridge["port"] = append(bridge["port"].([]interface{}), map[string]interface{}{"name": name})
	}
	if kind != "" {
		ifaces = append(ifaces, map[string]interface{}{"name": name, "type": kind, "state": "up", "ipv4": map[string]interface{}{"enabled": false}})
	}
	state.current["interfaces"] = ifaces
	return state
}

// The take-over changes nothing on a node: the first policy k4all writes for
// the bridge says what the node has. Where the NetworkBridge's spec says
// something else (another MTU, another uplink), or the bridge has a port the
// policy would not name, the take-over of that node is refused before
// anything is written: the node says what differs and how to go on, keeps the
// bridge as it is, and the interfaces of the networks on it stay in its
// policy as they were (no write for them either).
func TestPlan_TheTakeOverChangesNothing(t *testing.T) {
	mtu := func(v int32) k4allv1alpha1.NetworkBridge {
		b := seedBridge()
		b.Spec.MTU = &v
		return b
	}
	reported := func() *networkState {
		return withMTUs(legacyNode(dhcp4), map[string]int64{"ens18": 1500, mainBridgeName: 1500})
	}
	storage := testNetwork("storage", mainBridgeName, 20, staticAccess("n1", "192.168.20.11/24"))
	// The interface of the network storage, as k4all v0.7.5 wrote it on a
	// bridge it did not make.
	applied := nodeIntent{Ports: []portIntent{{Name: "storage", Bridge: mainBridgeName, VLAN: 20, Address: "192.168.20.11/24", Adopted: true}}}
	withStorage := func(s *networkState) *networkState { return withPort(s, "storage", nmstateOVSInterface) }

	for _, tc := range []struct {
		name    string
		bridge  k4allv1alpha1.NetworkBridge
		state   *networkState
		network bool
		refused []string // what the node's message says; nil: taken over
	}{
		{name: "the spec says nothing of the MTU", bridge: seedBridge(), state: reported()},
		{name: "the spec's MTU is the node's", bridge: mtu(1500), state: reported()},
		{name: "the spec asks for another MTU", bridge: mtu(9000), state: reported(),
			refused: []string{"asks for the MTU 9000", "on the node has 1500", takeOverMTUCommand, "give that network spec.mtu: 9000 first",
				"a change on a running network", "wrote nothing here", "as a second step"}},
		{name: "the spec's MTU is the bridge's, and not the uplink's", bridge: mtu(9000),
			state:   withMTUs(legacyNode(dhcp4), map[string]int64{"ens18": 1500, mainBridgeName: 9000}),
			refused: []string{"asks for the MTU 9000", "ens18 on the node has 1500"}},
		{name: "the spec names another uplink", bridge: testBridge(mainBridgeName, nics("ens19")), state: reported(),
			refused: []string{"has the uplink ens18", takeOverUplinkCommand, "wrote nothing here", "as a second step"}},
		{name: "the spec names no uplink", bridge: testBridge(mainBridgeName, nil), state: reported(),
			refused: []string{"has the uplink ens18", takeOverUplinkCommand}},
		{name: "a port made by hand on the bridge", bridge: seedBridge(), state: withPort(reported(), "backup0", nmstateOVSInterface),
			refused: []string{"has the port backup0", "k4all did not make", "Remove the port"}},
		{name: "the port of a pod, which nmstate does not report as an interface", bridge: seedBridge(),
			state: withPort(reported(), "veth1a2b3c4d", "")},
		{name: "the port of a pod, reported as a veth", bridge: seedBridge(), state: withPort(reported(), "veth1a2b3c4d", "veth")},
		{name: "the interface of a network k4all made on the bridge is no port made by hand", bridge: seedBridge(),
			state: withStorage(reported()), network: true},
		{name: "refused, with the interface of a network on the bridge: it stays in the node's policy as it was", bridge: mtu(9000),
			state: withStorage(reported()), network: true, refused: []string{"asks for the MTU 9000"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := planNode{name: "n1", kind: "worker", state: tc.state, takeOver: true, labels: map[string]string{corev1.LabelHostname: "n1"}}
			var networks []k4allv1alpha1.ClusterNetwork
			if tc.network {
				networks = []k4allv1alpha1.ClusterNetwork{storage}
				node.applied, node.made = applied, []string{ifaceKey(nmstateOVSInterface, "storage")}
			}
			p := planNetwork([]k4allv1alpha1.NetworkBridge{tc.bridge}, networks, []planNode{node}).nodes["n1"]
			on := p.bridges[mainBridgeName]
			if tc.refused == nil {
				if on.phase != "" || !on.takenOver || p.intent.bridge(mainBridgeName) == nil {
					t.Fatalf("the bridge is not taken over: %+v", on)
				}
				if tc.network && (p.intent.port("storage") == nil || p.intent.port("storage").Adopted) {
					t.Errorf("the network's interface after the take-over: %+v", p.intent.Ports)
				}
				return
			}
			if on.phase != k4allv1alpha1.NetworkPhaseFailed || on.reason != k4allv1alpha1.NetworkReasonKeepsCurrent || on.takenOver {
				t.Fatalf("the bridge on the node: %+v", on)
			}
			for _, says := range tc.refused {
				if !strings.Contains(on.message, says) {
					t.Errorf("the node does not say %q: %q", says, on.message)
				}
			}
			if strings.Contains(on.message, "delete the bridge") {
				t.Errorf("the node says to delete the bridge, which first takes it over: %q", on.message)
			}
			if !on.carries || !on.kept || !reflect.DeepEqual(on.uplink, []string{"ens18"}) {
				t.Errorf("the bridge the node keeps: carries %t, kept %t, uplink %v", on.carries, on.kept, on.uplink)
			}
			if p.intent.bridge(mainBridgeName) != nil || slices.Contains(p.made, ifaceKey(nmstateOVSBridge, mainBridgeName)) || len(p.removing) != 0 {
				t.Errorf("the node changes: intent %+v, made %v, removing %v", p.intent, p.made, p.removing)
			}
			if !tc.network {
				if p.desired != nil {
					t.Errorf("a policy is written: %v", p.desired)
				}
				return
			}
			if p.hash != applied.hash() {
				t.Errorf("the node's policy is written again for a take-over that is refused: it names %+v, and named %+v", p.intent, applied)
			}
			if net := p.networks["storage"]; !net.port || net.phase == k4allv1alpha1.NetworkPhaseFailed {
				t.Errorf("the network on the node: %+v", net)
			}
		})
	}
}

// An MTU typed into the main bridge's object before v0.8.0 never reached the
// bridge, and did reach the node interfaces of the networks on it that set
// none. Such a cluster comes to the take-over with the spec at 9000, the
// bridge at 1500 and a network's interface at 9000. Nobody asking, the node's
// policy is the one of before. The way to a take-over that changes nothing:
// the network says 9000 itself (the same policy: no write), then spec.mtu
// goes from the bridge, and the take-over leaves the interface its MTU.
func TestPlan_TheTakeOverKeepsTheMTUANetworkHas(t *testing.T) {
	jumbo := int32(9000)
	state := withPort(withMTUs(legacyNode(dhcp4), map[string]int64{"ens18": 1500, mainBridgeName: 1500}), "storage", nmstateOVSInterface)
	applied := nodeIntent{Ports: []portIntent{{Name: "storage", Bridge: mainBridgeName, VLAN: 20, MTU: jumbo, Address: "192.168.20.11/24",
		Adopted: true}}}
	plan := func(bridgeMTU, networkMTU *int32, takeOver bool) *nodePlan {
		b := seedBridge()
		b.Spec.MTU = bridgeMTU
		n := testNetwork("storage", mainBridgeName, 20, staticAccess("n1", "192.168.20.11/24"))
		n.Spec.MTU = networkMTU
		node := planNode{name: "n1", kind: "worker", state: state, takeOver: takeOver, labels: map[string]string{corev1.LabelHostname: "n1"},
			applied: applied, made: []string{ifaceKey(nmstateOVSInterface, "storage")}}
		return planNetwork([]k4allv1alpha1.NetworkBridge{b}, []k4allv1alpha1.ClusterNetwork{n}, []planNode{node}).nodes["n1"]
	}

	if p := plan(&jumbo, nil, false); p.hash != applied.hash() {
		t.Errorf("nobody asked: the node's policy would be written again: %+v, was %+v", p.intent, applied)
	}
	if p := plan(&jumbo, &jumbo, false); p.hash != applied.hash() {
		t.Errorf("the network says the MTU its interface has: the node's policy would be written again: %+v, was %+v", p.intent, applied)
	}
	p := plan(nil, &jumbo, true)
	if on := p.bridges[mainBridgeName]; !on.takenOver {
		t.Fatalf("the bridge is not taken over: %+v", on)
	}
	if port := p.intent.port("storage"); port == nil || port.MTU != jumbo || port.Adopted {
		t.Errorf("the network's interface after the take-over: %+v", p.intent.Ports)
	}
	// Without that, the take-over takes the MTU out of the policy: the
	// refusal's message says so beforehand.
	if port := plan(nil, nil, true).intent.port("storage"); port == nil || port.MTU != 0 {
		t.Errorf("the network's interface when neither says an MTU: %+v", port)
	}
}

// A node that is taken over has a second OVS bridge, made by hand, which has
// a NetworkBridge too: the take-over claims the main bridge alone. The other
// stays the admin's (Adopted): k4all never writes it, and never removes it.
func TestPlan_TheTakeOverClaimsTheMainBridgeAlone(t *testing.T) {
	state := legacyNode(dhcp4)
	nic := state.iface("ens19", "ethernet")
	nic["controller"] = "brhand"
	state.current["interfaces"] = append(state.current["interfaces"].([]interface{}),
		ovsBridgeIface("brhand", "up", "ens19", "brhand"), ovsInternal("brhand", "up", static4("203.0.113.10")))
	bridges := []k4allv1alpha1.NetworkBridge{seedBridge(), testBridge("brhand", nics("ens19"))}

	p := planTakeOver(bridges, state, true)

	if on := p.bridges[mainBridgeName]; on.phase != "" || !on.takenOver {
		t.Fatalf("the main bridge: %+v", on)
	}
	if on := p.bridges["brhand"]; on.phase != k4allv1alpha1.NetworkPhaseAdopted || on.takenOver {
		t.Errorf("the bridge made by hand: %+v, want Adopted", on)
	}
	if want := []string{"ovs-bridge/ovs-bridge", "ovs-interface/ovs-bridge"}; !reflect.DeepEqual(p.made, want) {
		t.Errorf("made = %v, want %v: k4all would own the bridge made by hand, rewrite it and one day remove it", p.made, want)
	}
	if p.intent.bridge("brhand") != nil {
		t.Errorf("the node's policy names the bridge made by hand: %+v", p.intent)
	}
	for _, i := range p.desired["interfaces"].([]interface{}) {
		if name := str(i.(map[string]interface{}), "name"); name == "brhand" || name == "ens19" {
			t.Errorf("the node's policy writes %s", name)
		}
	}
}

// A node has the main bridge of an older k4all when it has that k4all's
// policy, nmstate did not fail to apply it, and the node has the bridge as
// far as nmstate reports the node. A node nmstate does not report counts:
// a delete of the NetworkBridge must not forget it and leave its bridge
// behind.
func TestHasLegacyBridge(t *testing.T) {
	applied, failed := legacyBridgePolicy("n1", "ens18", policyApplied...), legacyBridgePolicy("n1", "ens18", policyFailed...)
	for _, tc := range []struct {
		name   string
		policy *unstructured.Unstructured
		state  *networkState
		want   bool
	}{
		{name: "no policy", state: legacyNode(dhcp4)},
		{name: "the policy, and the bridge", policy: applied, state: legacyNode(dhcp4), want: true},
		{name: "the policy, and nmstate does not report the node", policy: applied, want: true},
		{name: "the policy, and no bridge on the node", policy: applied, state: plainNode()},
		{name: "a policy nmstate failed to apply, and the bridge", policy: failed, state: legacyNode(dhcp4)},
		{name: "a policy nmstate failed to apply, the node not reported", policy: failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &networkWorld{legacy: map[string]*unstructured.Unstructured{}, states: map[string]*networkState{}}
			if tc.policy != nil {
				w.legacy["n1"] = tc.policy
			}
			if tc.state != nil {
				w.states["n1"] = tc.state
			}
			if got := w.hasLegacyBridge("n1"); got != tc.want {
				t.Errorf("hasLegacyBridge = %t, want %t", got, tc.want)
			}
			b := askedBridge()
			w.bridges = []k4allv1alpha1.NetworkBridge{b}
			w.nodes = []corev1.Node{*labNode("n1", false)}
			if left := w.takeOverLeft(&w.bridges[0]); (len(left) == 1) != tc.want {
				t.Errorf("the nodes a delete first takes over: %v, want n1 %t", left, tc.want)
			}
		})
	}
}
