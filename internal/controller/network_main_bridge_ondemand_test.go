package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

// The hash of a node's policy names what the policy was written for, and the
// rollout writes a node's policy again when the hash is another. These are
// two intents with the hash the code of k4all-operator v0.7.5 gives them
// (its types and its hash function, run on their own): were a field of the
// intent to change its name, its order or its zero value, the upgrade would
// write the policy of every node that has a bridge or a network, with nobody
// asking.
func TestNodeIntent_HashIsTheOneOfV075(t *testing.T) {
	for _, tc := range []struct {
		name   string
		intent nodeIntent
		raw    string
		hash   string
	}{
		{name: "a network's interface on a bridge k4all did not make (the main bridge of an install before v0.8.0)",
			intent: nodeIntent{Ports: []portIntent{{Name: "storage", Bridge: mainBridgeName, VLAN: 20, MTU: 1500,
				Address: "192.168.20.11/24", Adopted: true}}},
			raw:  `{"ports":[{"name":"storage","bridge":"ovs-bridge","vlan":20,"mtu":1500,"address":"192.168.20.11/24","adopted":true}]}`,
			hash: "ba27113560227a84"},
		{name: "a bridge on a bond, and a network's interface with DHCP",
			intent: nodeIntent{
				Bridges: []bridgeIntent{{Name: "brdata", Port: "bond-brdata", Members: []string{"ens19", "ens20"},
					BondMode: defaultBondMode, MTU: 9000}},
				Ports: []portIntent{{Name: "nfs", Bridge: "brdata", DHCP: true}}},
			raw: `{"bridges":[{"name":"brdata","port":"bond-brdata","members":["ens19","ens20"],"bondMode":"active-backup","mtu":9000}],` +
				`"ports":[{"name":"nfs","bridge":"brdata","dhcp":true}]}`,
			hash: "a804e5ef8934cff5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(tc.intent)
			if string(raw) != tc.raw {
				t.Errorf("the intent is written\n%s\nwant, as v0.7.5 wrote it,\n%s", raw, tc.raw)
			}
			if got := tc.intent.hash(); got != tc.hash {
				t.Errorf("hash = %s, want the one of v0.7.5, %s", got, tc.hash)
			}
		})
	}
}

// What asks for the take-over of the main bridge: the annotation, a change of
// the spec since k4all found the object, and a delete once nothing uses the
// bridge. Nothing else: not the object alone, not a network on it.
func TestTakeOverAsked(t *testing.T) {
	now := metav1.Now()
	bridge := func(generation int64, annotations map[string]string, deleting bool) *k4allv1alpha1.NetworkBridge {
		b := seedBridge()
		b.Generation, b.Annotations = generation, annotations
		if deleting {
			b.DeletionTimestamp = &now
		}
		return &b
	}
	found := func(generation string) map[string]string {
		return map[string]string{k4allv1alpha1.MainBridgeAsFoundAnnotation: generation}
	}
	asked := func(value string) map[string]string {
		return map[string]string{k4allv1alpha1.MainBridgeTakeOverAnnotation: value, k4allv1alpha1.MainBridgeAsFoundAnnotation: "1"}
	}
	reverted := func(b *k4allv1alpha1.NetworkBridge, state string, generation int64) *k4allv1alpha1.NetworkBridge {
		b.Status.Confirmation = &k4allv1alpha1.NetworkConfirmation{State: state, Generation: generation}
		return b
	}
	vms := testNetwork("vms", mainBridgeName, 100, nil)
	leaving := testNetwork("old", mainBridgeName, 101, nil)
	leaving.DeletionTimestamp = &now
	elsewhere := testNetwork("data", labBrlab, 102, nil)
	other := testBridge(labBrlab, nics("ens19"))
	other.Generation, other.Annotations = 5, asked(seededYes)
	for _, tc := range []struct {
		name   string
		bridge *k4allv1alpha1.NetworkBridge
		world  networkWorld
		want   bool
	}{
		{name: "no object", bridge: nil},
		{name: "the object, as k4all found it: nobody asked", bridge: bridge(1, found("1"), false)},
		{name: "the object, before k4all noted how it found it: nobody asked", bridge: bridge(4, nil, false)},
		{name: "a network on the bridge asks for nothing", bridge: bridge(1, found("1"), false),
			world: networkWorld{networks: []k4allv1alpha1.ClusterNetwork{vms}}},
		{name: "the annotation", bridge: bridge(1, asked(seededYes), false), want: true},
		{name: "the annotation with another value", bridge: bridge(1, asked("yes"), false)},
		{name: "the annotation says false", bridge: bridge(1, asked(seededNo), false)},
		{name: "the annotation on another bridge", bridge: &other},
		{name: "the spec changed since it was found", bridge: bridge(3, found("2"), false), want: true},
		{name: "the spec as it was found, edited before", bridge: bridge(3, found("3"), false)},
		{name: "a note nobody can read asks for nothing", bridge: bridge(3, found("two"), false)},
		{name: "a delete, and nothing uses the bridge", bridge: bridge(1, found("1"), true), want: true,
			world: networkWorld{networks: []k4allv1alpha1.ClusterNetwork{elsewhere}}},
		{name: "a delete, and only a network that leaves too is on the bridge", bridge: bridge(1, found("1"), true), want: true,
			world: networkWorld{networks: []k4allv1alpha1.ClusterNetwork{leaving}}},
		{name: "a delete that a network holds asks for nothing yet", bridge: bridge(1, found("1"), true),
			world: networkWorld{networks: []k4allv1alpha1.ClusterNetwork{vms}}},
		{name: "a delete that a deleted network holds, a pod on it, asks for nothing yet", bridge: bridge(1, found("1"), true),
			world: networkWorld{networks: []k4allv1alpha1.ClusterNetwork{leaving}, networkUse: map[string][]string{"old": {"default/p"}}}},
		{name: "a delete that a pod holds asks for nothing yet", bridge: bridge(1, found("1"), true),
			world: networkWorld{inUse: map[string]bridgeUse{mainBridgeName: {pods: []string{"default/p"}}}}},
		{name: "a delete that a hand-made attachment holds asks for nothing yet", bridge: bridge(1, found("1"), true),
			world: networkWorld{inUse: map[string]bridgeUse{mainBridgeName: {attachments: []string{"default/a"}}}}},
		{name: "a delete that a VirtualMachine holds asks for nothing yet", bridge: bridge(1, found("1"), true),
			world: networkWorld{inUse: map[string]bridgeUse{mainBridgeName: {machines: []string{"default/vm"}}}}},
		{name: "a held delete of a bridge whose spec changed asks for nothing: nothing changes on a node while it waits",
			bridge: bridge(3, found("1"), true),
			world:  networkWorld{inUse: map[string]bridgeUse{mainBridgeName: {pods: []string{"default/p"}}}}},
		{name: "a held delete, and the annotation: asked", bridge: bridge(1, asked(seededYes), true), want: true,
			world: networkWorld{inUse: map[string]bridgeUse{mainBridgeName: {pods: []string{"default/p"}}}}},
		{name: "a spec the operator put back, nobody having confirmed a change: that is the spec of before",
			bridge: reverted(bridge(3, found("1"), false), confirmationReverted, 2)},
		{name: "the same while it goes back to the nodes", bridge: reverted(bridge(3, found("1"), false), confirmationReverting, 2)},
		{name: "a change after a spec that was put back", bridge: reverted(bridge(4, found("1"), false), confirmationReverted, 2), want: true},
		{name: "a spec that was put back, and the annotation: asked", bridge: reverted(bridge(3, asked(seededYes), false), confirmationReverted, 2),
			want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.world.takeOverAsked(tc.bridge); got != tc.want {
				t.Errorf("asked = %t, want %t", got, tc.want)
			}
		})
	}
}

// upgradedNodes are the nodes of upgradedLab: a worker and a control plane.
var upgradedNodes = []string{"mb-w1", "mb-c1"}

// upgradedLab is a cluster as k4all v0.7.5 leaves it to the upgrade. Each
// node has the main bridge and the policy the node settings made for it. An
// admin made the NetworkBridge ovs-bridge by hand, to put networks on the
// bridge, and changed its spec once (v0.7.5 left the bridge as it was
// whatever the spec said). On it: the network vms, for VMs and pods (a VLAN,
// an attachment, nothing on the nodes), with a pod and the pod of a VM on
// it; and the network storage, with an interface and a static address on the
// worker, which is in the worker's policy. The lab makes that state with the
// rollout itself while no policy of the older k4all is there to be seen: so
// v0.7.5 worked, which did not look for one. Then come those policies and the
// ClusterConfig: the new operator's first look at the cluster.
func upgradedLab(t *testing.T) *networkLab {
	t.Helper()
	lab := newNetworkLab(t, true, labNode("mb-w1", false), labNode("mb-c1", true))
	serveCRDs(t, "multus.yaml")
	lab.c = envtestClient(t)
	lab.r.Client, lab.r.APIReader = lab.c, lab.c
	for _, node := range upgradedNodes {
		lab.reports(node, legacyNode(dhcp4))
	}
	b := testBridge(mainBridgeName, nics("ens18"))
	lab.create(&b)
	vms := testNetwork("vms", mainBridgeName, 100, nil)
	vms.Spec.WorkloadAccess = &k4allv1alpha1.NetworkWorkloadAccess{Enabled: true}
	lab.create(&vms)
	storage := testNetwork("storage", mainBridgeName, 20, staticAccess("mb-w1", "192.168.20.11/24"))
	lab.create(&storage)
	lab.reconcile()
	edited := lab.bridge(mainBridgeName)
	edited.Spec.Uplink = &k4allv1alpha1.BridgeUplink{DefaultRoute: true}
	lab.update(edited)
	lab.reconcile()
	lab.applies("mb-w1", legacyNode(dhcp4))
	lab.reconcile()
	pod := attachedPod(metav1.NamespaceDefault, "mb-pod", "vms")
	lab.uses(&pod)
	launcher := attachedPod(metav1.NamespaceDefault, "virt-launcher-mb-vm-x7k2p", `[{"name":"vms","namespace":"default","interface":"pod37a8eec1ce1"}]`)
	lab.uses(&launcher)

	got := lab.bridge(mainBridgeName)
	if got.Generation != 2 || got.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Fatalf("the hand-made object under v0.7.5: generation %d, %+v", got.Generation, got.Status)
	}
	for _, node := range upgradedNodes {
		if entry := bridgeNode(got, node); entry.Phase != k4allv1alpha1.NetworkPhaseAdopted || entry.Reason != k4allv1alpha1.NetworkReasonAdopted {
			t.Fatalf("%s under v0.7.5: %+v", node, entry)
		}
	}
	if n := lab.network("vms"); n.Status.Phase != k4allv1alpha1.NetworkPhaseReady || len(n.Status.Attachments) != 1 {
		t.Fatalf("the network vms under v0.7.5: %+v", n.Status)
	}
	if n := lab.network("storage"); n.Status.Phase != k4allv1alpha1.NetworkPhaseReady ||
		networkNode(n, "mb-w1").Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Fatalf("the network storage under v0.7.5: %+v", n.Status)
	}
	var written nodeIntent
	_ = json.Unmarshal([]byte(lab.nncp("mb-w1").GetAnnotations()[networkIntentAnnotation]), &written)
	if len(written.Bridges) != 0 || len(written.Ports) != 1 || !written.Ports[0].Adopted || written.Ports[0].Bridge != mainBridgeName {
		t.Fatalf("the worker's policy under v0.7.5 names %+v, want the interface of storage on a bridge k4all did not make", written)
	}
	if lab.nncp("mb-c1") != nil {
		t.Fatal("the control plane has a policy under v0.7.5: nothing of a network is on it")
	}

	for _, node := range upgradedNodes {
		lab.legacy(node, policyApplied...)
	}
	lab.clusterConfig(true, nil)
	return lab
}

// written are the policies of the nodes and the attachments of the cluster,
// each with its UID and its resourceVersion: what was written, deleted or
// made again since shows as a difference.
func (l *networkLab) written() map[string]string {
	l.t.Helper()
	out := map[string]string{}
	for _, gvk := range []struct {
		kind string
		list *unstructured.UnstructuredList
	}{{"NNCP", &unstructured.UnstructuredList{}}, {"NAD", &unstructured.UnstructuredList{}}} {
		of := nncpGVK
		if gvk.kind == "NAD" {
			of = nadGVK
		}
		gvk.list.SetGroupVersionKind(of.GroupVersion().WithKind(of.Kind + "List"))
		if err := l.c.List(context.Background(), gvk.list); err != nil {
			l.t.Fatalf("list %s: %v", of.Kind, err)
		}
		for _, o := range gvk.list.Items {
			spec, _ := json.Marshal(o.Object["spec"])
			out[gvk.kind+" "+o.GetNamespace()+"/"+o.GetName()] = fmt.Sprintf("uid %s, generation %d, resourceVersion %s, spec %s",
				o.GetUID(), o.GetGeneration(), o.GetResourceVersion(), hashHex(spec, 8))
		}
	}
	return out
}

// sameAs fails the test when a policy or an attachment was written, deleted
// or made since before.
func (l *networkLab) sameAs(step string, before map[string]string) {
	l.t.Helper()
	now := l.written()
	if maps.Equal(before, now) {
		return
	}
	for name, was := range before {
		if is, there := now[name]; !there {
			l.t.Errorf("%s: %s was deleted", step, name)
		} else if is != was {
			l.t.Errorf("%s: %s was written: %s, before %s", step, name, is, was)
		}
	}
	for name := range now {
		if _, was := before[name]; !was {
			l.t.Errorf("%s: %s was made", step, name)
		}
	}
}

// adopted checks that the NetworkBridge of the main interface says of each
// node that it has the bridge of an older k4all, which carries the node's
// address, and that k4all leaves it as it is; and that the object is Ready
// and says how to ask for the take-over.
func (l *networkLab) adopted(step string, nodes ...string) {
	l.t.Helper()
	b := l.bridge(mainBridgeName)
	for _, node := range nodes {
		entry := bridgeNode(b, node)
		if entry.Phase != k4allv1alpha1.NetworkPhaseAdopted || entry.Reason != k4allv1alpha1.NetworkReasonWaitsForTakeOver ||
			!entry.CarriesNodeAddress || !strings.Contains(entry.Message, takeOverCommand) {
			l.t.Errorf("%s: %s: %+v", step, node, entry)
		}
		if l.legacyPolicy(node) == nil {
			l.t.Errorf("%s: the policy of the older k4all on %s was deleted", step, node)
		}
	}
	c := meta.FindStatusCondition(b.Status.Conditions, k4allv1alpha1.NetworkConditionWaitsForTakeOver)
	if b.Status.Phase != k4allv1alpha1.NetworkPhaseReady || c == nil || c.Status != metav1.ConditionTrue ||
		!strings.Contains(c.Message, takeOverCommand) {
		l.t.Errorf("%s: the object is %s (%s), its condition %+v", step, b.Status.Phase, b.Status.Message, c)
	}
}

// ciliumInputs is what Cilium's values are made of, as the Cilium hook reads
// it from the cluster: the bridges among Cilium's devices.
func (l *networkLab) ciliumInputs() string {
	l.t.Helper()
	config := seedConfig(true, nil)
	inputs, err := hooks.NewCiliumHook(l.c, logr.Discard()).ClusterInputs(context.Background(), k4allv1alpha1.ComponentSpec{}, config.Spec)
	if err != nil {
		l.t.Fatalf("Cilium's inputs: %v", err)
	}
	return inputs
}

// The upgrade of a cluster that has networks, attachments and pods on the
// main bridge changes nothing: however often the operator looks, it writes
// no policy, deletes none, touches no attachment, and every network is Ready
// as it was. It notes that it decided on the NetworkBridge (the one the
// admin made), and how it found it: the spec an admin changed under v0.7.5
// asks for nothing now. Cilium's devices name the bridge, as before the
// seed. A network of the common kind (for VMs and pods, nothing on the
// nodes) that is made after the upgrade works the same way.
func TestMainBridge_AnUpgradeFromV075ChangesNothing(t *testing.T) {
	lab := upgradedLab(t)
	before := lab.written()

	for range 6 {
		lab.reconcile()
	}

	lab.sameAs("after the upgrade", before)
	lab.adopted("after the upgrade", upgradedNodes...)
	if mark := lab.seedMark(); mark != seededYes {
		t.Errorf("the seed's mark is %q, want true: the object is there, and confirmed", mark)
	}
	b := lab.bridge(mainBridgeName)
	if found := b.Annotations[k4allv1alpha1.MainBridgeAsFoundAnnotation]; found != "2" || b.Generation != 2 {
		t.Errorf("the object was found at generation %q, and is at %d: want 2, the admin's change under v0.7.5", found, b.Generation)
	}
	for _, name := range []string{"vms", "storage"} {
		n := lab.network(name)
		if n.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
			t.Errorf("the network %s is %s (%s), want Ready as before the upgrade", name, n.Status.Phase, n.Status.Message)
		}
		if c := meta.FindStatusCondition(n.Status.Conditions, k4allv1alpha1.NetworkConditionWaitsForTakeOver); c != nil {
			t.Errorf("the network %s says it waits for the take-over: %+v", name, c)
		}
	}
	if entry := networkNode(lab.network("storage"), "mb-w1"); entry.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("the interface of storage on the worker: %+v", entry)
	}
	if got := lab.ciliumInputs(); !strings.Contains(got, "bridge-devices="+mainBridgeName) {
		t.Errorf("Cilium's inputs are %q: its devices lose the bridge that carries every node's address", got)
	}

	// A new network for VMs and pods.
	guests := testNetwork("guests", mainBridgeName, 200, nil)
	guests.Spec.WorkloadAccess = &k4allv1alpha1.NetworkWorkloadAccess{Enabled: true}
	lab.create(&guests)
	for range 3 {
		lab.reconcile()
	}
	n := lab.network("guests")
	if n.Status.Phase != k4allv1alpha1.NetworkPhaseReady || len(n.Status.Attachments) != 1 {
		t.Fatalf("the new network is %s (%s), its attachments %v: want Ready, with its attachment", n.Status.Phase, n.Status.Message, n.Status.Attachments)
	}
	for _, node := range upgradedNodes {
		if entry := networkNode(n, node); entry.Phase != k4allv1alpha1.NetworkPhaseAdopted && entry.Phase != k4allv1alpha1.NetworkPhaseReady {
			t.Errorf("the new network on %s: %+v", node, entry)
		}
	}
	after := lab.written()
	nad := "NAD " + metav1.NamespaceDefault + "/guests"
	if _, made := after[nad]; !made {
		t.Errorf("the new network has no attachment: %v", slices.Sorted(maps.Keys(after)))
	}
	delete(after, nad)
	if !maps.Equal(before, after) {
		lab.sameAs("after a new network for VMs", before)
	}
	lab.adopted("after a new network for VMs", upgradedNodes...)
}

// policyPortsOf are the ports of the main bridge in a node's policy, as the bridge's
// port list names them; nil when the policy does not name the bridge.
func policyPortsOf(nncp *unstructured.Unstructured) []string {
	if nncp == nil {
		return nil
	}
	ifaces, _, _ := unstructured.NestedSlice(nncp.Object, "spec", "desiredState", "interfaces")
	for _, i := range ifaces {
		if iface := i.(map[string]interface{}); iface["name"] == mainBridgeName && iface["type"] == nmstateOVSBridge {
			return bridgePorts(iface)
		}
	}
	return nil
}

// On a node that was not taken over, a network with an interface on the node
// works as it did under v0.7.5: made, changed and removed at once, in the
// node's own policy, which names the bridge's ports as the node reports them
// and the network's (the bridge stays one k4all did not make). The policy of
// the older k4all stays next to it, and the bridge stays the older k4all's:
// nothing waits, and nothing asks for the take-over. Asked for later, the
// take-over still comes, on every node, each in one write.
func TestMainBridge_ANodeInterfaceOnABridgeNotTakenOverIsWrittenAsBefore(t *testing.T) {
	lab := upgradedLab(t)
	lab.reconcile()
	intentOf, asBefore := lab.intentOf, lab.notTakenOver

	// A new one, with an interface on both nodes: the worker's policy is
	// written again, the control plane gets its first one.
	backup := testNetwork("backup", mainBridgeName, 30, staticAccess("mb-w1", "192.168.30.11/24", "mb-c1", "192.168.30.12/24"))
	lab.create(&backup)
	for _, node := range upgradedNodes {
		lab.reconcile()
		if written := intentOf(node); written.port("backup") == nil {
			t.Fatalf("%s: the new network's interface is not written: %+v (%s)", node, written, lab.network("backup").Status.Message)
		}
		want := []string{"ens18", mainBridgeName, "backup"}
		if node == "mb-w1" {
			want = []string{"ens18", mainBridgeName, "storage", "backup"}
		}
		if got := policyPortsOf(lab.nncp(node)); !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
			t.Errorf("%s: its policy lists the bridge's ports %v, want what the node has and the new one, %v", node, got, want)
		}
		lab.applies(node, lab.applied(node))
	}
	lab.reconcile()
	asBefore("a new network with an interface on the nodes")

	// One the worker had under v0.7.5, changed.
	storage := lab.network("storage")
	storage.Spec.NodeAccess = staticAccess("mb-w1", "192.168.20.99/24")
	lab.update(storage)
	lab.reconcile()
	if port := intentOf("mb-w1").port("storage"); port == nil || port.Address != "192.168.20.99/24" {
		t.Fatalf("the changed address is not written: %+v", port)
	}
	lab.applies("mb-w1", lab.applied("mb-w1"))
	lab.reconcile()
	if n := lab.network("storage"); n.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("the changed network is %s (%s)", n.Status.Phase, n.Status.Message)
	}
	asBefore("a changed network")

	// The same one, deleted.
	if err := lab.c.Delete(context.Background(), lab.network("storage")); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	if written := intentOf("mb-w1"); written.port("storage") != nil ||
		!slices.Contains(absentIn(lab.nncp("mb-w1")), ifaceKey(nmstateOVSInterface, "storage")) {
		t.Fatalf("the deleted network's interface is not removed: %+v, absent %v", written, absentIn(lab.nncp("mb-w1")))
	}
	lab.applies("mb-w1", lab.applied("mb-w1"))
	for range 3 {
		lab.reconcile()
	}
	if err := lab.c.Get(context.Background(), types.NamespacedName{Name: "storage"}, &k4allv1alpha1.ClusterNetwork{}); !apierrors.IsNotFound(err) {
		t.Errorf("the deleted network is still there: %v", err)
	}
	asBefore("a deleted network")

	lab.takenOverWithItsNetwork()
}

// intentOf is what a node's policy was written for; empty without a policy.
func (l *networkLab) intentOf(node string) nodeIntent {
	l.t.Helper()
	var written nodeIntent
	if policy := l.nncp(node); policy != nil {
		_ = json.Unmarshal([]byte(policy.GetAnnotations()[networkIntentAnnotation]), &written)
	}
	return written
}

// notTakenOver checks that the nodes of upgradedLab have the main bridge as
// an older k4all left it (adopted), that no node's policy counts the bridge
// as k4all's, that the networks' interfaces in it are written as on a bridge
// k4all did not make, and that the networks vms and backup are Ready.
func (l *networkLab) notTakenOver(step string) {
	l.t.Helper()
	l.adopted(step, upgradedNodes...)
	for _, node := range upgradedNodes {
		written := l.intentOf(node)
		if written.bridge(mainBridgeName) != nil || marks(l.nncp(node)) {
			l.t.Errorf("%s: the policy of %s takes the bridge over: %+v", step, node, written)
		}
		for _, port := range written.Ports {
			if !port.Adopted {
				l.t.Errorf("%s: %s: the interface %s is written as on a bridge k4all made", step, node, port.Name)
			}
		}
	}
	for _, name := range []string{"vms", "backup"} {
		if n := l.network(name); n.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
			l.t.Errorf("%s: the network %s is %s (%s)", step, name, n.Status.Phase, n.Status.Message)
		}
	}
}

// takenOverWithItsNetwork asks for the take-over on upgradedLab, where the
// network backup has an interface on each node, and plays nmstate: both
// policies are on each node, and each node's one write makes the bridge
// k4all's with the network's interface on it.
func (l *networkLab) takenOverWithItsNetwork() {
	l.t.Helper()
	t, lab, intentOf := l.t, l, l.intentOf
	generations := lab.generations(upgradedNodes...)
	lab.asksTakeOver()
	for _, node := range upgradedNodes {
		lab.reconcile()
		policy := lab.nncp(node)
		if !marks(policy) || policy.GetGeneration() != generations[node]+1 {
			t.Fatalf("%s is not taken over in one write after the networks changed: generation %d, was %d; %+v", node,
				policy.GetGeneration(), generations[node], bridgeNode(lab.bridge(mainBridgeName), node))
		}
		if written := intentOf(node); written.bridge(mainBridgeName) == nil || written.port("backup") == nil || written.port("backup").Adopted {
			t.Errorf("%s: its policy after the take-over names %+v", node, written)
		}
		if lab.legacyPolicy(node) == nil {
			t.Errorf("%s: its old policy went before nmstate applied the new one", node)
		}
		lab.applies(node, lab.applied(node))
	}
	for range 3 {
		lab.reconcile()
	}
	for _, node := range upgradedNodes {
		if lab.legacyPolicy(node) != nil {
			t.Errorf("%s still has the policy of the older k4all after its take-over", node)
		}
		if entry := bridgeNode(lab.bridge(mainBridgeName), node); entry.Phase != k4allv1alpha1.NetworkPhaseReady || !entry.CarriesNodeAddress {
			t.Errorf("%s after its take-over: %+v", node, entry)
		}
	}
	if n := lab.network("backup"); n.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("the network after the take-over: %s (%s)", n.Status.Phase, n.Status.Message)
	}
	if got := lab.bridge(mainBridgeName); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady ||
		meta.FindStatusCondition(got.Status.Conditions, k4allv1alpha1.NetworkConditionWaitsForTakeOver) != nil {
		t.Errorf("the bridge after the take-over: %s (%s), %+v", got.Status.Phase, got.Status.Message, got.Status.Conditions)
	}
}

// A change of the NetworkBridge's spec asks for the take-over: the spec is
// what the admin wants on the nodes, and k4all can only make it so on a
// bridge it took over.
func TestMainBridge_AChangeOfTheSpecAsksForTheTakeOver(t *testing.T) {
	lab := upgradedLab(t)
	lab.reconcile()
	lab.reconcile()
	before := lab.written()
	lab.adopted("before the change", upgradedNodes...)

	b := lab.bridge(mainBridgeName)
	b.Spec.Uplink = nics("ens18")
	lab.update(b)
	lab.reconcile()

	if !marks(lab.nncp("mb-w1")) {
		lab.sameAs("after the change", before)
		t.Fatalf("the worker is not taken over after a change of the spec: %+v", bridgeNode(lab.bridge(mainBridgeName), "mb-w1"))
	}
	got := lab.bridge(mainBridgeName)
	if c := meta.FindStatusCondition(got.Status.Conditions, k4allv1alpha1.NetworkConditionWaitsForTakeOver); c != nil {
		t.Errorf("the object still says it waits to be asked: %+v", c)
	}
	if entry := bridgeNode(got, "mb-c1"); entry.Phase != k4allv1alpha1.NetworkPhaseAdopted || lab.nncp("mb-c1") != nil ||
		!strings.Contains(entry.Message, "when the node's turn comes") {
		t.Errorf("the control plane, which waits for its turn: %+v", entry)
	}
}

// A delete of the main bridge asks for the take-over only once nothing uses
// the bridge: while networks, pods on their attachments, a hand-made
// attachment or a VM hold the delete (InUse), no node changes. The rules of
// use see what is on a bridge of an older k4all as on any other. When the
// last user is gone, the delete takes every node over, then removes the
// bridge.
func TestMainBridge_ADeleteInUseAsksForNothing(t *testing.T) {
	lab := upgradedLab(t)
	lab.reconcile()
	hand := handNAD(metav1.NamespaceDefault, "by-hand", `{"cniVersion":"0.4.0","type":"ovs","bridge":"ovs-bridge","vlan":300}`)
	lab.uses(&hand)
	handPod := attachedPod(metav1.NamespaceDefault, "mb-hand", "by-hand")
	lab.uses(&handPod)
	before := lab.written()

	if err := lab.c.Delete(context.Background(), lab.bridge(mainBridgeName)); err != nil {
		t.Fatal(err)
	}
	held := func(step string, names ...string) {
		t.Helper()
		for range 3 {
			lab.reconcile()
		}
		b := lab.bridge(mainBridgeName)
		c := meta.FindStatusCondition(b.Status.Conditions, bridgeInUseCondition)
		if c == nil || c.Status != metav1.ConditionTrue {
			t.Fatalf("%s: the deleted bridge is not held: %s (%s)", step, b.Status.Phase, b.Status.Message)
		}
		for _, name := range names {
			if !strings.Contains(c.Message, name) {
				t.Errorf("%s: the InUse condition does not name %s: %q", step, name, c.Message)
			}
		}
		for _, node := range upgradedNodes {
			entry := bridgeNode(b, node)
			if entry.Phase != k4allv1alpha1.NetworkPhaseAdopted || !entry.CarriesNodeAddress || lab.legacyPolicy(node) == nil {
				t.Errorf("%s: %s changed under a delete that waits: %+v", step, node, entry)
			}
		}
		if lab.nncp("mb-c1") != nil || marks(lab.nncp("mb-w1")) {
			t.Fatalf("%s: a node was taken over by a delete that waits for what uses the bridge", step)
		}
	}
	held("networks, an attachment and pods on the bridge", "vms", "storage", "default/by-hand", "default/mb-hand")
	lab.sameAs("a delete in use", before)

	// The networks are deleted too. The one with an interface on the worker
	// goes, as on any bridge k4all did not make; the one for VMs waits for
	// its pods, and holds the bridge.
	for _, name := range []string{"vms", "storage"} {
		if err := lab.c.Delete(context.Background(), lab.network(name)); err != nil {
			t.Fatal(err)
		}
	}
	lab.reconcile()
	if !slices.Contains(absentIn(lab.nncp("mb-w1")), ifaceKey(nmstateOVSInterface, "storage")) {
		t.Fatalf("the interface of the deleted network is not removed from the worker: %v", absentIn(lab.nncp("mb-w1")))
	}
	lab.applies("mb-w1", lab.applied("mb-w1"))
	held("the networks are deleted, pods are on one", "vms", "default/by-hand", "default/mb-hand")
	if c := meta.FindStatusCondition(lab.network("vms").Status.Conditions, networkInUseCondition); c == nil || !strings.Contains(c.Message, "mb-pod") {
		t.Errorf("the deleted network with pods on it: %+v", c)
	}
	if err := lab.c.Get(context.Background(), types.NamespacedName{Name: "storage"}, &k4allv1alpha1.ClusterNetwork{}); !apierrors.IsNotFound(err) {
		t.Errorf("the deleted network with an interface on the worker is still there: %v", err)
	}

	// The pods and the hand-made attachment go: the delete asks.
	pods := &corev1.PodList{}
	if err := lab.c.List(context.Background(), pods); err != nil {
		t.Fatal(err)
	}
	for i := range pods.Items {
		lab.letsGo(&pods.Items[i])
	}
	lab.letsGo(&hand)
	lab.reconcile()
	lab.reconcile()
	if !marks(lab.nncp("mb-w1")) {
		t.Fatalf("the delete does not take the worker over once nothing uses the bridge: %q", lab.bridge(mainBridgeName).Status.Message)
	}
	if lab.nncp("mb-c1") != nil {
		t.Error("the control plane is started with the worker")
	}
	state := map[string]*networkState{}
	state["mb-w1"] = lab.applies("mb-w1", lab.applied("mb-w1"))
	lab.reconcile()
	if !marks(lab.nncp("mb-c1")) {
		t.Fatalf("the control plane is not taken over before the removal: %q", lab.bridge(mainBridgeName).Status.Message)
	}
	state["mb-c1"] = lab.applies("mb-c1", lab.applied("mb-c1"))
	for _, node := range upgradedNodes {
		lab.reconcile()
		if lab.legacyPolicy(node) != nil {
			t.Fatalf("%s: its old policy is still there when the removal starts", node)
		}
		if !slices.Contains(absentIn(lab.nncp(node)), ifaceKey(nmstateOVSBridge, mainBridgeName)) {
			t.Fatalf("%s: its policy does not remove the bridge: %v", node, absentIn(lab.nncp(node)))
		}
		lab.applies(node, state[node])
	}
	for range 3 {
		lab.reconcile()
	}
	if err := lab.c.Get(context.Background(), types.NamespacedName{Name: mainBridgeName}, &k4allv1alpha1.NetworkBridge{}); !apierrors.IsNotFound(err) {
		t.Errorf("the object is still there once no node has the bridge: %v", err)
	}
}

// A node that joins a cluster whose nodes were not taken over has no bridge
// and no policy of an older k4all: it gets its bridge from the NetworkBridge,
// as on a fresh install (the node settings make none any more). The nodes
// that have theirs from the older k4all stay as they are.
func TestMainBridge_ANodeJoinsAClusterThatWasNotTakenOver(t *testing.T) {
	lab := upgradedLab(t)
	lab.reconcile()
	lab.reconcile()
	before := lab.written()

	joins := labNode("mb-w9", false)
	lab.create(joins)
	t.Cleanup(func() { _ = lab.c.Delete(context.Background(), joins) })
	lab.setReady("mb-w9", true)
	lab.reports("mb-w9", plainNode())
	lab.reconcile()
	lab.reconcile()

	if !marks(lab.nncp("mb-w9")) {
		t.Fatalf("the node that joined gets no bridge: %+v", bridgeNode(lab.bridge(mainBridgeName), "mb-w9"))
	}
	after := lab.written()
	delete(after, "NNCP /"+networkNNCPName("mb-w9"))
	if !maps.Equal(before, after) {
		t.Errorf("a node that joined changed the others: %v, before %v", after, before)
	}
	lab.applies("mb-w9", plainNode())
	lab.reconcile()
	b := lab.bridge(mainBridgeName)
	if entry := bridgeNode(b, "mb-w9"); entry.Phase != k4allv1alpha1.NetworkPhaseReady || !entry.CarriesNodeAddress {
		t.Errorf("the node that joined: %+v", entry)
	}
	for _, node := range upgradedNodes {
		if entry := bridgeNode(b, node); entry.Phase != k4allv1alpha1.NetworkPhaseAdopted || lab.legacyPolicy(node) == nil {
			t.Errorf("%s after a node joined: %+v", node, entry)
		}
	}
	if c := meta.FindStatusCondition(b.Status.Conditions, k4allv1alpha1.NetworkConditionWaitsForTakeOver); c == nil ||
		!strings.Contains(c.Message, "2 of 3 nodes") {
		t.Errorf("the object's condition: %+v", c)
	}
}

// Whether a bridge carries a node's address is what the node has: Cilium's
// devices follow it, and an agent whose devices lost the bridge under the
// node's address does not start again. A node whose take-over fails, a node
// nmstate does not report, and a node outside the object's nodeSelector that
// still has the bridge of the older k4all all carry it. The failure says how
// to go on, and not to delete the bridge.
func TestMainBridge_TheBridgeCarriesWhatTheNodeHas(t *testing.T) {
	nodes := []string{"mb-w1", "mb-w2", "mb-w3"}
	lab := newNetworkLab(t, true, labNode("mb-w1", false), labNode("mb-w2", false), labNode("mb-w3", false))
	lab.clusterConfig(true, map[string]string{k4allv1alpha1.MainBridgeSeededAnnotation: seededYes})
	for _, node := range nodes {
		lab.legacy(node, policyApplied...)
	}
	lab.reports("mb-w1", legacyNode(dhcp4))
	lab.reports("mb-w3", legacyNode(dhcp4))
	b := askedBridge()
	b.Spec.Uplink = nics("ens19") // not the uplink the bridge has
	b.Spec.NodeSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
		Key: corev1.LabelHostname, Operator: metav1.LabelSelectorOpIn, Values: []string{"mb-w1", "mb-w2"}}}}
	lab.create(&b)

	lab.reconcile()
	lab.reconcile()

	got := lab.bridge(mainBridgeName)
	for node, want := range map[string]string{"mb-w1": k4allv1alpha1.NetworkPhaseFailed, "mb-w2": k4allv1alpha1.NetworkPhasePending,
		"mb-w3": k4allv1alpha1.NetworkPhaseSkipped} {
		entry := bridgeNode(got, node)
		if entry.Phase != want {
			t.Errorf("%s is %s (%s), want %s", node, entry.Phase, entry.Message, want)
		}
		if !entry.CarriesNodeAddress {
			t.Errorf("%s (%s) is said not to carry the node's address: Cilium's devices would lose the bridge", node, entry.Phase)
		}
		if lab.nncp(node) != nil || lab.legacyPolicy(node) == nil {
			t.Errorf("%s changed", node)
		}
	}
	failed := bridgeNode(got, "mb-w1").Message
	for _, says := range []string{"has the uplink ens18", "uplink.defaultRoute", "wrote nothing here", "as a second step", nodeKeepsNote} {
		if !strings.Contains(failed, says) {
			t.Errorf("the failed take-over does not say %q: %q", says, failed)
		}
	}
	if strings.Contains(failed, "delete the bridge") {
		t.Errorf("the failed take-over tells to delete the bridge, which first takes it over: %q", failed)
	}
	if inputs := lab.ciliumInputs(); !strings.Contains(inputs, "bridge-devices="+mainBridgeName) {
		t.Errorf("Cilium's inputs are %q: its devices lose the bridge", inputs)
	}
}

// The seed decides nothing on an object nobody confirmed. Its undo deletes
// the object: the cluster is then as before, with no NetworkBridge of the
// main interface and nothing decided, and the seed makes its own. Had it
// noted its decision on the unconfirmed one, the cluster would stay without
// the object, and Cilium's devices without the bridge.
func TestMainBridge_TheSeedWaitsForAnUnconfirmedObject(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("mb-w1", false))
	lab.clusterConfig(true, nil)
	lab.reports("mb-w1", legacyNode(dhcp4))
	lab.legacy("mb-w1", policyApplied...)
	b := seedBridge()
	b.Spec.Uplink = nics("ens19")
	b.Annotations = confirmTimeout("2m")
	lab.create(&b)

	lab.reconcile()
	lab.reconcile()
	if mark := lab.seedMark(); mark != "" {
		t.Fatalf("the mark is %q on an object nobody confirmed", mark)
	}
	if inputs := lab.ciliumInputs(); strings.Contains(inputs, "main-bridge-seeded") {
		t.Errorf("Cilium's inputs are %q before anything is decided", inputs)
	}

	lab.now = lab.now.Add(time.Hour)
	for range 3 {
		lab.reconcile()
	}
	lab.reconcile()
	lab.reconcile()

	got := lab.bridge(mainBridgeName)
	if _, asks := got.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation]; asks || got.Spec.Uplink == nil || !got.Spec.Uplink.DefaultRoute {
		t.Fatalf("the object after the undo is not the seed's: %v %+v", got.Annotations, got.Spec)
	}
	if mark := lab.seedMark(); mark != seededYes {
		t.Errorf("the mark is %q once the seed's object says its nodes, want true", mark)
	}
	lab.asLeft("after the undo and the seed", "mb-w1")
	if inputs := lab.ciliumInputs(); !strings.Contains(inputs, "bridge-devices="+mainBridgeName) {
		t.Errorf("Cilium's inputs are %q: its devices lose the bridge", inputs)
	}
}

// Another bridge, on another NIC, is rolled out on a cluster whose nodes were
// not taken over as v0.7.5 did it: the nodes' policies get that bridge, and
// say of the main bridge what they said (the interface of the network
// storage on the worker, nothing on the control plane). The policy of the
// older k4all stays on each node, and the main bridge stays the node's own:
// were that policy deleted with nobody taking the bridge over, no policy and
// no take-over would know the bridge any more.
func TestMainBridge_AnotherBridgeLeavesTheMainOneAsItIs(t *testing.T) {
	lab := upgradedLab(t)
	lab.reconcile()
	other := testBridge(labBrlab, nics("ens19"))
	lab.create(&other)

	for _, node := range upgradedNodes {
		lab.reconcile()
		policy := lab.nncp(node)
		if policy == nil {
			t.Fatalf("%s got no policy for the other bridge", node)
		}
		var written nodeIntent
		_ = json.Unmarshal([]byte(policy.GetAnnotations()[networkIntentAnnotation]), &written)
		if written.bridge(labBrlab) == nil || written.bridge(mainBridgeName) != nil || marks(policy) {
			t.Errorf("%s: its policy names %+v: want the other bridge, and not the main one", node, written)
		}
		if port := written.port("storage"); (port != nil) != (node == "mb-w1") || (port != nil && !port.Adopted) {
			t.Errorf("%s: the interface of storage in its policy: %+v", node, port)
		}
		if lab.legacyPolicy(node) == nil {
			t.Fatalf("%s: the policy of the older k4all was deleted for a bridge on another NIC", node)
		}
		lab.applies(node, lab.applied(node))
	}
	lab.reconcile()
	if got := lab.bridge(labBrlab); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("the other bridge is %s (%s)", got.Status.Phase, got.Status.Message)
	}
	lab.adopted("after another bridge", upgradedNodes...)
	if n := lab.network("storage"); n.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("the network storage is %s (%s)", n.Status.Phase, n.Status.Message)
	}
}

// The NetworkBridge an admin made under v0.7.5 asks for an MTU the nodes do
// not have (v0.7.5 ignored it on a bridge it did not make). Asked for, the
// take-over is refused on such a node before anything is written: the node
// says what differs, keeps its bridge and its old policy, and holds nobody. A
// node whose bridge has that MTU is taken over, and a node that joins gets
// its bridge. Once the spec says what the node has, its take-over goes on by
// itself.
func TestMainBridge_ATakeOverThatWouldChangeTheNodeIsRefused(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("mb-w1", false), labNode("mb-w2", false))
	lab.reports("mb-w1", withMTUs(legacyNode(dhcp4), map[string]int64{"ens18": 1500, mainBridgeName: 1500}))
	lab.reports("mb-w2", withMTUs(legacyNode(dhcp4), map[string]int64{"ens18": 9000, mainBridgeName: 9000}))
	for _, node := range []string{"mb-w1", "mb-w2"} {
		lab.legacy(node, policyApplied...)
	}
	b := askedBridge()
	jumbo := int32(9000)
	b.Spec.MTU = &jumbo
	lab.create(&b)

	lab.reconcile()

	refused := func(step string) {
		t.Helper()
		entry := bridgeNode(lab.bridge(mainBridgeName), "mb-w1")
		if entry.Phase != k4allv1alpha1.NetworkPhaseFailed || entry.Reason != k4allv1alpha1.NetworkReasonKeepsCurrent || !entry.CarriesNodeAddress {
			t.Errorf("%s: mb-w1: %+v", step, entry)
		}
		for _, says := range []string{"asks for the MTU 9000", "has 1500", "wrote nothing here", "as a second step"} {
			if !strings.Contains(entry.Message, says) {
				t.Errorf("%s: mb-w1 does not say %q: %q", step, says, entry.Message)
			}
		}
		if lab.nncp("mb-w1") != nil || lab.legacyPolicy("mb-w1") == nil {
			t.Fatalf("%s: mb-w1 changed: a policy of the rollout %t, its old policy %t", step, lab.nncp("mb-w1") != nil, lab.legacyPolicy("mb-w1") != nil)
		}
	}
	refused("asked for")
	if !marks(lab.nncp("mb-w2")) {
		t.Fatalf("the node whose bridge has the MTU of the spec is held by the node that was refused: %+v",
			bridgeNode(lab.bridge(mainBridgeName), "mb-w2"))
	}
	lab.applies("mb-w2", lab.applied("mb-w2"))

	joins := labNode("mb-w9", false)
	lab.create(joins)
	t.Cleanup(func() { _ = lab.c.Delete(context.Background(), joins) })
	lab.setReady("mb-w9", true)
	lab.reports("mb-w9", plainNode())
	lab.reconcile()
	lab.reconcile()
	if !marks(lab.nncp("mb-w9")) {
		t.Fatalf("the node that joined is held by the node that was refused: %+v", bridgeNode(lab.bridge(mainBridgeName), "mb-w9"))
	}
	lab.applies("mb-w9", plainNode())
	lab.reconcile()
	refused("after the others")
	if lab.legacyPolicy("mb-w2") != nil {
		t.Error("mb-w2 still has its old policy after its take-over")
	}

	// The admin takes the MTU out of the spec: that node is taken over now.
	// (The nodes that have 9000 keep it: what k4all does with a bridge whose
	// spec names no MTU is no part of the take-over.)
	got := lab.bridge(mainBridgeName)
	got.Spec.MTU = nil
	lab.update(got)
	lab.reconcile()
	lab.reconcile()
	if !marks(lab.nncp("mb-w1")) {
		t.Fatalf("mb-w1 is not taken over once the spec says what it has: %+v", bridgeNode(lab.bridge(mainBridgeName), "mb-w1"))
	}
}

// nmstate fails to apply the take-over on a node, and puts the node back. The
// node says so, and how to try again; its old policy stays. The next node to
// take over is not started. A node that joins is: it has nothing of an older
// k4all, and gets its bridge. Deleting the failed node's policy makes k4all
// write it again.
func TestMainBridge_AFailedTakeOverHoldsNoNodeThatJoins(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("mb-w1", false), labNode("mb-w2", false))
	for _, node := range []string{"mb-w1", "mb-w2"} {
		lab.reports(node, legacyNode(dhcp4))
		lab.legacy(node, policyApplied...)
	}
	b := askedBridge()
	lab.create(&b)
	lab.reconcile()
	lab.enacts("mb-w1", "Failing", "error reconciling NodeNetworkConfigurationPolicy: rolled back")
	lab.reconcile()

	failed := func(step string) {
		t.Helper()
		got := lab.bridge(mainBridgeName)
		entry := bridgeNode(got, "mb-w1")
		if entry.Phase != k4allv1alpha1.NetworkPhaseFailed || entry.Reason != k4allv1alpha1.NetworkReasonApplyFailed || !entry.CarriesNodeAddress {
			t.Errorf("%s: mb-w1: %+v", step, entry)
		}
		for _, says := range []string{"rolled back", "nmstate put the node back", "delete the policy " + networkNNCPName("mb-w1"),
			"move the VIP to another node first"} {
			if !strings.Contains(entry.Message, says) {
				t.Errorf("%s: mb-w1 does not say %q: %q", step, says, entry.Message)
			}
		}
		next := bridgeNode(got, "mb-w2")
		if next.Phase != k4allv1alpha1.NetworkPhaseAdopted || !strings.Contains(next.Message, "the take-over stopped at node mb-w1") ||
			lab.nncp("mb-w2") != nil || lab.legacyPolicy("mb-w2") == nil || lab.legacyPolicy("mb-w1") == nil {
			t.Errorf("%s: mb-w2, the next to take over: %+v, a policy %t", step, next, lab.nncp("mb-w2") != nil)
		}
	}
	failed("the take-over failed")

	joins := labNode("mb-w9", false)
	lab.create(joins)
	t.Cleanup(func() { _ = lab.c.Delete(context.Background(), joins) })
	lab.setReady("mb-w9", true)
	lab.reports("mb-w9", plainNode())
	lab.reconcile()
	lab.reconcile()
	if !marks(lab.nncp("mb-w9")) {
		t.Fatalf("the node that joined is held by the failed take-over: %+v", bridgeNode(lab.bridge(mainBridgeName), "mb-w9"))
	}
	lab.applies("mb-w9", plainNode())
	lab.reconcile()
	if entry := bridgeNode(lab.bridge(mainBridgeName), "mb-w9"); entry.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("the node that joined: %+v", entry)
	}
	failed("after the node that joined")

	// The retry the message names.
	if err := lab.c.Delete(context.Background(), lab.nncp("mb-w1")); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	if !marks(lab.nncp("mb-w1")) {
		t.Fatalf("the failed node's policy is not written again once it is deleted: %+v", bridgeNode(lab.bridge(mainBridgeName), "mb-w1"))
	}
	lab.applies("mb-w1", lab.applied("mb-w1"))
	lab.reconcile()
	if !marks(lab.nncp("mb-w2")) || lab.legacyPolicy("mb-w1") != nil {
		t.Errorf("after the retry: mb-w2 taken over %t, the old policy of mb-w1 there %t", marks(lab.nncp("mb-w2")), lab.legacyPolicy("mb-w1") != nil)
	}
}

// The take-over that was asked for and is no longer (the annotation taken
// off): the node whose policy is written is finished, and loses its old
// policy only once nmstate applied the new one and the node is ready; the
// nodes that were not started wait again, as they are.
func TestMainBridge_ATakeOverNoLongerAskedForEndsItsNode(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("mb-w1", false), labNode("mb-w2", false))
	lab.clusterConfig(true, nil)
	for _, node := range []string{"mb-w1", "mb-w2"} {
		lab.reports(node, legacyNode(dhcp4))
		lab.legacy(node, policyApplied...)
	}
	lab.reconcile()
	lab.reconcile()
	lab.asksTakeOver()
	lab.reconcile()
	if !marks(lab.nncp("mb-w1")) {
		t.Fatal("the take-over did not start")
	}

	b := lab.bridge(mainBridgeName)
	delete(b.Annotations, k4allv1alpha1.MainBridgeTakeOverAnnotation)
	lab.update(b)
	lab.reconcile()
	if entry := bridgeNode(lab.bridge(mainBridgeName), "mb-w1"); entry.Phase != k4allv1alpha1.NetworkPhaseApplying ||
		lab.legacyPolicy("mb-w1") == nil || lab.nncp("mb-w1").GetGeneration() != 1 {
		t.Errorf("the node at work: %+v, its old policy there %t, its policy written %d times", entry,
			lab.legacyPolicy("mb-w1") != nil, lab.nncp("mb-w1").GetGeneration())
	}

	// nmstate applied it, and the node is not ready: the old policy stays.
	lab.applies("mb-w1", legacyNode(dhcp4))
	lab.setReady("mb-w1", false)
	lab.reconcile()
	if lab.legacyPolicy("mb-w1") == nil {
		t.Fatal("the old policy of a node that is not ready was deleted")
	}
	lab.setReady("mb-w1", true)
	lab.reconcile()
	lab.reconcile()
	if lab.legacyPolicy("mb-w1") != nil {
		t.Error("the old policy of the node that was taken over stays")
	}
	got := lab.bridge(mainBridgeName)
	if entry := bridgeNode(got, "mb-w1"); entry.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("the node that was taken over: %+v", entry)
	}
	if entry := bridgeNode(got, "mb-w2"); entry.Phase != k4allv1alpha1.NetworkPhaseAdopted || !strings.Contains(entry.Message, takeOverCommand) ||
		lab.nncp("mb-w2") != nil || lab.legacyPolicy("mb-w2") == nil {
		t.Errorf("the node that was not started: %+v, a policy %t", entry, lab.nncp("mb-w2") != nil)
	}
	if c := meta.FindStatusCondition(got.Status.Conditions, k4allv1alpha1.NetworkConditionWaitsForTakeOver); c == nil ||
		!strings.Contains(c.Message, "1 of 2 nodes") {
		t.Errorf("the object's condition: %+v", c)
	}
}

// The old policy of a node goes before any write that comes after the one
// that named its bridge as k4all's. Here that write failed on the node, so
// the old policy is still there, and the NetworkBridge then stops selecting
// the node: k4all takes off the node what its policy counted as its own, and
// no policy of an older k4all may be left saying that the bridge is to be
// there.
func TestMainBridge_TheOldPolicyGoesBeforeAWriteAfterTheTakeOver(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("mb-w1", false), labNode("mb-w2", false))
	lab.clusterConfig(true, nil)
	for _, node := range []string{"mb-w1", "mb-w2"} {
		lab.reports(node, legacyNode(dhcp4))
		lab.legacy(node, policyApplied...)
	}
	lab.reconcile()
	lab.reconcile()
	lab.asksTakeOver()
	lab.reconcile()
	if !marks(lab.nncp("mb-w1")) {
		t.Fatal("the take-over did not start")
	}
	lab.enacts("mb-w1", "Failing", "error reconciling NodeNetworkConfigurationPolicy: rolled back")
	lab.reconcile()
	if lab.legacyPolicy("mb-w1") == nil || lab.nncp("mb-w1").GetGeneration() != 1 {
		t.Fatalf("a failed take-over: the old policy there %t, the node's policy written %d times", lab.legacyPolicy("mb-w1") != nil,
			lab.nncp("mb-w1").GetGeneration())
	}

	b := lab.bridge(mainBridgeName)
	b.Spec.NodeSelector = &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelHostname: "mb-w2"}}
	lab.update(b)
	lab.reconcile()
	policy := lab.nncp("mb-w1")
	if policy.GetGeneration() != 2 || !slices.Contains(absentIn(policy), ifaceKey(nmstateOVSBridge, mainBridgeName)) {
		t.Fatalf("the bridge is not taken off the node the NetworkBridge no longer selects: generation %d, absent %v",
			policy.GetGeneration(), absentIn(policy))
	}
	if lab.legacyPolicy("mb-w1") != nil {
		t.Error("the node's policy takes the bridge off the node while the policy of the older k4all still says it is to be there")
	}
	if lab.legacyPolicy("mb-w2") == nil {
		t.Error("the old policy of the other node, which nothing was written on, is gone")
	}
}
