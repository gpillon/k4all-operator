package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
)

// withoutOwnPort is a node as nmstate reports it after p, where the bridge
// has no port of its own name: as k4all before v0.8.0 made a bridge together
// with a network's node port, and as it left a bridge it took that port from.
func withoutOwnPort(t *testing.T, before *networkState, p *nodePlan, bridge string) *networkState {
	t.Helper()
	s := asReported(t, before, p)
	reported := s.current["interfaces"].([]interface{})
	list := make([]interface{}, 0, len(reported))
	for _, i := range reported {
		iface := i.(map[string]interface{})
		switch {
		case str(iface, "name") == bridge && str(iface, "type") == nmstateOVSInterface:
			continue
		case str(iface, "name") == bridge && str(iface, "type") == nmstateOVSBridge:
			br := iface["bridge"].(map[string]interface{})
			ports, _ := br["port"].([]interface{})
			br["port"] = slices.DeleteFunc(ports, func(port interface{}) bool { return str(port.(map[string]interface{}), "name") == bridge })
		}
		list = append(list, iface)
	}
	s.current["interfaces"] = list
	return s
}

// A bridge without an uplink whose only ports are networks' is dropped by
// NetworkManager, with the ports pods have on it, when the last of them
// goes: a lab saw it for a bridge made together with a network's node port,
// when that network was deleted and when its node access was taken away. So
// such a bridge is made with a port of its own name too, as nmstate gives
// one to a bridge that is made alone. The hash of the node's intent is as
// v0.7.5 computed it: no NNCP is written again for this.
func TestPlan_ABridgeMadeWithANodePortGetsAPortOfItsOwn(t *testing.T) {
	const name, aloneV075, withPortV075 = "br-lab", "da1a3a1fd6a1eecd", "997e656adbc72c94"
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor", name, 0, staticAccess("n1", "192.168.77.10/24"))}
	port := networkInterfaceName("stor")

	// Made alone it names that port too: nmstate would give it by itself,
	// and the first NNCP that named another port without it took it away.
	first := planOne(t, alone, nil, plainNode())
	if ifaces := first.desired["interfaces"].([]interface{}); len(ifaces) != 2 || first.hash != aloneV075 ||
		!reflect.DeepEqual(bridgePorts(desiredIface(t, first, name, nmstateOVSBridge)), []string{name}) ||
		!reflect.DeepEqual(desiredIface(t, first, name, nmstateOVSInterface), ownPortEntry(name)) || slices.Contains(ovsInternals(first.desired), name) ||
		!reflect.DeepEqual(first.made, []string{ifaceKey(nmstateOVSBridge, name), ifaceKey(nmstateOVSInterface, name)}) {
		t.Errorf("a bridge made alone: hash %s, made %v, written %v", first.hash, first.made, ifaces)
	}

	p := planOne(t, alone, networks, plainNode())
	if got := bridgePorts(desiredIface(t, p, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name, port}) || p.hash != withPortV075 {
		t.Errorf("the bridge's ports: %v, hash %s", got, p.hash)
	}
	own := desiredIface(t, p, name, nmstateOVSInterface)
	if want := map[string]interface{}{"name": name, "type": nmstateOVSInterface, "state": nmstateUp, "ipv4": ipOff(), "ipv6": ipOff()}; !reflect.DeepEqual(own, want) {
		t.Errorf("the bridge's own port: %v, want %v", own, want)
	}
	if !reflect.DeepEqual(p.made, []string{ifaceKey(nmstateOVSBridge, name), ifaceKey(nmstateOVSInterface, name), ifaceKey(nmstateOVSInterface, port)}) ||
		len(removedBy(p)) != 0 || len(p.held) != 0 {
		t.Errorf("made %v, removed %v, held %v", p.made, removedBy(p), p.held)
	}
	// A port without addresses is not the node's addresses on the bridge:
	// while nmstate applies it, the bridge does not carry them.
	if got := ovsInternals(p.desired); !reflect.DeepEqual(got, []string{port}) {
		t.Errorf("the interfaces written with addressing: %v", got)
	}
	inFlight := planNode{name: "n1", kind: nodeTypeWorker, state: plainNode(), made: p.made, asked: &p.intent, internals: ovsInternals(p.desired)}
	if on := planOf(alone, networks, inFlight).bridges[name]; on.phase != "" || on.carries {
		t.Errorf("the bridge while nmstate makes it: %+v", on)
	}

	// Once the node has it, the NNCP names it as a bridge made alone has it:
	// in the list, with no entry.
	has := asReported(t, plainNode(), p)
	settled := planOf(alone, networks, planNode{name: "n1", kind: nodeTypeWorker, state: has, made: p.made, applied: p.intent})
	if got := bridgePorts(desiredIface(t, settled, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name, port}) ||
		slices.Contains(ovsInternals(settled.desired), name) || settled.hash != p.hash || len(removedBy(settled)) != 0 {
		t.Errorf("once made: ports %v, hash %s, removed %v", got, settled.hash, removedBy(settled))
	}
	// A bridge with an uplink of its own has a port that stays: nothing new.
	uplink := planOne(t, []k4allv1alpha1.NetworkBridge{testBridge(name, nics("ens19"))}, networks, plainNode())
	if got := bridgePorts(desiredIface(t, uplink, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{"ens19", port}) {
		t.Errorf("a bridge with an uplink: ports %v", got)
	}
}

// The last port of a bridge that has no port of its own name goes in two
// NNCPs. The first gives the bridge its own port and takes nothing from it:
// the port that should go is kept as the node has it, its VLAN too. The
// second, once the node reports the bridge's own port, removes it. A bridge
// that goes whole takes neither step: it is removed with its ports.
func TestPlan_TheLastPortOfABridgeGoesInTwoNNCPs(t *testing.T) {
	const name, aloneV075 = "br-lab", "da1a3a1fd6a1eecd"
	bridgeKey := ifaceKey(nmstateOVSBridge, name)
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.10/24"))}
	port := networkInterfaceName("stor7")
	portKey := ifaceKey(nmstateOVSInterface, port)
	with := planOne(t, alone, networks, plainNode())
	// The node as an older k4all left it: the bridge, its only port the
	// network's.
	// The node as an older k4all left it: the bridge, its only port of
	// NetworkManager's the network's, and a pod's port next to it.
	has := withoutOwnPort(t, plainNode(), with, name)
	for _, i := range has.current["interfaces"].([]interface{}) {
		if iface := i.(map[string]interface{}); str(iface, "name") == name && str(iface, "type") == nmstateOVSBridge {
			br := iface["bridge"].(map[string]interface{})
			br["port"] = append(br["port"].([]interface{}), map[string]interface{}{"name": "veth3a7c"})
		}
	}
	if got := bridgePorts(has.iface(name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{port, "veth3a7c"}) || has.iface(name, nmstateOVSInterface) != nil {
		t.Fatalf("the node: ports %v", got)
	}
	node := func(state *networkState, p *nodePlan) planNode {
		return planNode{name: "n1", kind: nodeTypeWorker, state: state, made: []string{bridgeKey, portKey}, applied: p.intent}
	}

	t.Run("at rest", func(t *testing.T) {
		// The plan is the NNCP that gives the bridge its own port; its hash
		// is the NNCP's, so it is not written for that alone.
		p := planOf(alone, networks, node(has, with))
		if p.hash != with.hash || len(removedBy(p)) != 0 || !reflect.DeepEqual(p.held, map[string]string{portKey: name}) ||
			!reflect.DeepEqual(p.anchoring, []string{name}) {
			t.Errorf("hash %s, want %s; removed %v, held %v, anchoring %v", p.hash, with.hash, removedBy(p), p.held, p.anchoring)
		}
	})

	first := planOf(alone, nil, node(has, with))
	t.Run("the first NNCP", func(t *testing.T) {
		if first.hash != aloneV075 || first.hash == with.hash {
			t.Errorf("hash %s", first.hash)
		}
		if gone := removedBy(first); len(gone) != 0 || len(first.removing) != 0 {
			t.Errorf("removed: %v (%v)", gone, first.removing)
		}
		if got := bridgePorts(desiredIface(t, first, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name, port}) {
			t.Errorf("the bridge's ports: %v", got)
		}
		if desiredIface(t, first, name, nmstateOVSInterface)["state"] != nmstateUp {
			t.Errorf("the bridge's own port is not made: %v", first.desired["interfaces"])
		}
		// The port that stays is written as the node has it.
		was, _ := has.iface(name, nmstateOVSBridge)["bridge"].(map[string]interface{})["port"].([]interface{})
		is, _ := desiredIface(t, first, name, nmstateOVSBridge)["bridge"].(map[string]interface{})["port"].([]interface{})
		if len(was) != 2 || len(is) != 2 || !reflect.DeepEqual(was[0], is[1]) || is[1].(map[string]interface{})["vlan"] == nil {
			t.Errorf("the port that stays: %v, on the node %v", is, was)
		}
		if !reflect.DeepEqual(first.held, map[string]string{portKey: name}) || !slices.Contains(first.made, portKey) {
			t.Errorf("held %v, made %v", first.held, first.made)
		}
	})
	t.Run("until the node reports the bridge's own port", func(t *testing.T) {
		// nmstate applied the first NNCP, and the node's report is from
		// before: the same NNCP again.
		after := node(has, first)
		after.made = first.made
		again := planOf(alone, nil, after)
		if !reflect.DeepEqual(again.desired, first.desired) || len(again.removing) != 0 || !reflect.DeepEqual(again.held, first.held) {
			t.Errorf("planned before the report: %v, removing %v", again.desired, again.removing)
		}
	})
	t.Run("the second NNCP", func(t *testing.T) {
		after := node(asReported(t, has, first), first)
		after.made, after.anchored = first.made, []string{name}
		second := planOf(alone, nil, after)
		if second.hash != first.hash || !reflect.DeepEqual(removedBy(second), []string{portKey}) || len(second.held) != 0 {
			t.Errorf("hash %s, want %s; removed %v, held %v", second.hash, first.hash, removedBy(second), second.held)
		}
		if got := bridgePorts(desiredIface(t, second, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name}) ||
			slices.Contains(ovsInternals(second.desired), name) {
			t.Errorf("the bridge's ports: %v; %v", got, second.desired["interfaces"])
		}
	})
}

// The NNCP that gives a bridge its own port takes no port from it, also
// when the bridge would keep another: one rule. And a bridge that is deleted
// goes whole, with its ports, in one NNCP.
func TestPlan_TheLastPortOfABridge_OneRule(t *testing.T) {
	const name = "br-lab"
	bridgeKey := ifaceKey(nmstateOVSBridge, name)
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.10/24"))}
	port := networkInterfaceName("stor7")
	portKey := ifaceKey(nmstateOVSInterface, port)
	with := planOne(t, alone, networks, plainNode())
	has := withoutOwnPort(t, plainNode(), with, name)
	node := func(state *networkState, p *nodePlan) planNode {
		return planNode{name: "n1", kind: nodeTypeWorker, state: state, made: []string{bridgeKey, portKey}, applied: p.intent}
	}
	t.Run("a port of another network stays", func(t *testing.T) {
		// Every port is written as the node has it: the one that goes and
		// the one that stays.
		both := append(slices.Clone(networks), testNetwork("stor9", name, 9, staticAccess("n1", "192.168.79.10/24")))
		two := planOne(t, alone, both, plainNode())
		state := withoutOwnPort(t, plainNode(), two, name)
		n := planNode{name: "n1", kind: nodeTypeWorker, state: state, made: two.made, applied: two.intent}
		p := planOf(alone, both[1:], n)
		if len(removedBy(p)) != 0 || !reflect.DeepEqual(p.held, map[string]string{portKey: name, ifaceKey(nmstateOVSInterface, networkInterfaceName("stor9")): name}) ||
			p.writes(networkInterfaceName("stor9"), nmstateOVSInterface) {
			t.Errorf("removed %v, held %v: %v", removedBy(p), p.held, p.desired["interfaces"])
		}
		if got := bridgePorts(desiredIface(t, p, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name, port, networkInterfaceName("stor9")}) {
			t.Errorf("the bridge's ports: %v", got)
		}
	})
	t.Run("the bridge goes whole", func(t *testing.T) {
		p := planOf(nil, nil, node(has, with))
		if gone := removedBy(p); !reflect.DeepEqual(gone, []string{bridgeKey, portKey}) || len(p.held) != 0 {
			t.Errorf("removed %v, held %v", gone, p.held)
		}
	})
}

// lastPortLab is a lab whose node has the bridge brlab with the node port
// of the network stor7 as its only port, as k4all before v0.8.0 made it,
// and pods on the bridge through the network vms.
func lastPortLab(t *testing.T) (*networkLab, *networkState) {
	t.Helper()
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	lab.reports("net-w1", plainNode())
	b := testBridge(labBrlab, nil)
	lab.create(&b)
	stor, vms := testNetwork("stor7", labBrlab, 7, staticAccess("net-w1", "192.168.77.10/24")), testNetwork("vms", labBrlab, 20, nil)
	lab.create(&stor)
	lab.create(&vms)
	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	has := withoutOwnPort(t, plainNode(), lab.written(), labBrlab)
	lab.reports("net-w1", has)
	lab.reconcile()
	for _, n := range []string{"stor7", "vms"} {
		if got := lab.network(n); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
			t.Fatalf("%s: %s (%s)", n, got.Status.Phase, got.Status.Message)
		}
	}
	return lab, has
}

// upgradeWaits is why an upgrade waits for the networks ("" when it does
// not), read from the statuses as they are.
func (l *networkLab) upgradeWaits() string {
	l.t.Helper()
	bridges, networks := &k4allv1alpha1.NetworkBridgeList{}, &k4allv1alpha1.ClusterNetworkList{}
	if err := l.c.List(context.Background(), bridges); err != nil {
		l.t.Fatal(err)
	}
	if err := l.c.List(context.Background(), networks); err != nil {
		l.t.Fatal(err)
	}
	return clusterupgrade.NetworkBusy(networkObjects(bridges.Items, networks.Items))
}

// lastWrite is when the NNCP of the lab's node was last written.
func (l *networkLab) lastWrite() string {
	l.t.Helper()
	nncp := l.nncp("net-w1")
	if nncp == nil {
		l.t.Fatal("the node has no NNCP")
	}
	return nncp.GetAnnotations()[networkWrittenAtAnnotation]
}

// Through the reconciler: the network whose node port is the bridge's last
// port is deleted, or loses its node access. Two NNCPs, the second only once
// the node reports the bridge's own port; the network says what it waits
// for; nothing is written after, also when nmstate fails the second.
func TestNetwork_TheLastPortOfABridgeGoesInTwoNNCPs(t *testing.T) {
	port := networkInterfaceName("stor7")
	for name, goes := range map[string]func(*networkLab){
		"the network is deleted": func(lab *networkLab) {
			if err := lab.c.Delete(context.Background(), lab.network("stor7")); err != nil {
				t.Fatal(err)
			}
		},
		"its node access is taken away": func(lab *networkLab) {
			n := lab.network("stor7")
			n.Spec.NodeAccess = nil
			lab.update(n)
		},
	} {
		t.Run(name, func(t *testing.T) {
			lab, has := lastPortLab(t)
			before := lab.generations("net-w1")
			goes(lab)
			lab.now = lab.now.Add(time.Minute)
			requeue := lab.reconcile()
			lab.reconcile()
			first := lab.generations("net-w1")
			if first["net-w1"] != before["net-w1"]+1 || requeue <= 0 || requeue > nmstatePoll {
				t.Fatalf("the first NNCP: generation %d, then %d; looked at again in %s", before["net-w1"], first["net-w1"], requeue)
			}
			lab.keepsOwnPort("the first NNCP", labBrlab, port)
			if lab.written().desired == nil || desiredIface(t, lab.written(), labBrlab, nmstateOVSInterface)["state"] != nmstateUp {
				t.Fatalf("the first NNCP does not make the bridge's own port: %v", lab.written().desired)
			}
			waits := func(step string) {
				t.Helper()
				s := networkNode(lab.network("stor7"), "net-w1")
				if s.Phase != k4allv1alpha1.NetworkPhaseApplying || !strings.Contains(s.Message, "waits for the bridge "+labBrlab+" to get a port of its own on this node") {
					t.Errorf("%s: the network on the node: %+v", step, s)
				}
			}
			waits("nmstate applies the first NNCP")

			// nmstate is done; the node's report is from before.
			lab.enacts("net-w1", "Available", "")
			at := lab.lastWrite()
			for i := 0; i < 3; i++ {
				lab.now = lab.now.Add(time.Minute)
				if requeue := lab.reconcile(); requeue <= 0 || requeue > nmstatePoll {
					t.Errorf("while the port is kept: looked at again in %s", requeue)
				}
			}
			if lab.lastWrite() != at || lab.generations("net-w1")["net-w1"] != first["net-w1"] {
				t.Fatal("the NNCP was written again before the node reported the bridge's own port")
			}
			waits("before the node's report")

			lab.reports("net-w1", asReported(t, has, lab.written()))
			lab.now = lab.now.Add(time.Minute)
			lab.reconcile()
			second := lab.written()
			if got := lab.generations("net-w1"); got["net-w1"] != first["net-w1"]+1 || !reflect.DeepEqual(removedBy(second), []string{ifaceKey(nmstateOVSInterface, port)}) ||
				!reflect.DeepEqual(bridgePorts(desiredIface(t, second, labBrlab, nmstateOVSBridge)), []string{labBrlab}) {
				t.Fatalf("the second NNCP: generation %d, removes %v: %v", got["net-w1"], removedBy(second), second.desired)
			}
			// The wait is over: the interface is being removed. (The plan
			// keeps it again until nmstate has applied this NNCP.)
			lab.reconcile()
			if lab.generations("net-w1")["net-w1"] != first["net-w1"]+1 {
				t.Fatalf("while nmstate applies the second NNCP: written again: %v", lab.written().desired)
			}
			removed := func(step string) {
				t.Helper()
				if s := networkNode(lab.network("stor7"), "net-w1"); strings.Contains(s.Message, "waits for the bridge") {
					t.Errorf("%s: the network on the node still says that it waits: %+v", step, s)
				}
			}
			removed("nmstate applies the second NNCP")
			if s := networkNode(lab.network("stor7"), "net-w1"); s.Phase != k4allv1alpha1.NetworkPhaseApplying || !strings.Contains(s.Message, "being removed") {
				t.Errorf("nmstate applies the second NNCP: the network on the node: %+v", s)
			}

			// nmstate fails it: it is not written a third time.
			lab.enacts("net-w1", "Failing", "error reconciling: failed runnig probes after network changes: rolling back desired state configuration")
			at = lab.lastWrite()
			for i := 0; i < 3; i++ {
				lab.now = lab.now.Add(time.Minute)
				lab.reconcile()
			}
			if lab.lastWrite() != at || lab.generations("net-w1")["net-w1"] != first["net-w1"]+1 {
				t.Fatal("an NNCP that nmstate failed was written again")
			}
			if s := networkNode(lab.network("stor7"), "net-w1"); s.Phase == k4allv1alpha1.NetworkPhaseReady || !strings.Contains(s.Message, "rolling back") {
				t.Errorf("the network whose removal failed: %+v", s)
			}
			removed("nmstate failed the second NNCP")
		})
	}
}

// An NNCP that nmstate fails though it asks for what is applied has no new
// piece that would say so: every bridge and network of the node says it.
func TestNetwork_AFailingNNCPShowsOnWhatIsApplied(t *testing.T) {
	const failure = "error reconciling: failed runnig probes after network changes: rolling back desired state configuration"
	lab := ownPortLab(t)
	// A new piece that fails says so itself: what is applied stays as it
	// was, and says Ready.
	second := testBridge("brf1", nil)
	lab.create(&second)
	lab.reconcile()
	lab.enacts("net-w1", "Failing", failure)
	lab.reconcile()
	if was, is := lab.bridge(labBrlab), lab.bridge("brf1"); was.Status.Phase != k4allv1alpha1.NetworkPhaseReady ||
		is.Status.Phase == k4allv1alpha1.NetworkPhaseReady || !strings.Contains(bridgeNode(is, "net-w1").Message, "rolling back") {
		t.Fatalf("a new bridge whose NNCP fails: %s (%s); the one that is applied: %s (%s)", is.Status.Phase, is.Status.Message,
			was.Status.Phase, was.Status.Message)
	}
	if err := lab.c.Delete(context.Background(), lab.bridge("brf1")); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	lab.reconcile()
	// The spec is what the node has again, and the node's NNCP is the one
	// that failed: it is written again, in two NNCPs (the failed one
	// vouches for no own port), and the bridge that is applied says so
	// until nmstate has applied the second.
	if got := lab.bridge(labBrlab); got.Status.Phase != k4allv1alpha1.NetworkPhaseApplying || lab.upgradeWaits() == "" {
		t.Fatalf("back to one bridge, the node's NNCP written again: %s (%s); an upgrade waits: %q", got.Status.Phase, got.Status.Message, lab.upgradeWaits())
	}
	lab.enacts("net-w1", "Available", "")
	lab.reconcile()
	lab.whole("the second NNCP")
	if got := lab.bridge(labBrlab); got.Status.Phase != k4allv1alpha1.NetworkPhaseApplying || lab.upgradeWaits() == "" {
		t.Fatalf("while nmstate applies the second NNCP: %s (%s); an upgrade waits: %q", got.Status.Phase, got.Status.Message, lab.upgradeWaits())
	}
	lab.applies()
	if got := lab.bridge(labBrlab); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady || lab.upgradeWaits() != "" {
		t.Fatalf("back to one bridge: %s (%s)", got.Status.Phase, got.Status.Message)
	}
	// The NNCP of an older k4all, for the same spec, is written again.
	lab.olderNNCP()
	lab.enacts("net-w1", "Available", "")
	lab.reconcile()
	lab.keepsOwnPort("written again", labBrlab)
	lab.enacts("net-w1", "Failing", failure)
	lab.reconcile()
	got := lab.bridge(labBrlab)
	if s := bridgeNode(got, "net-w1"); s.Phase == k4allv1alpha1.NetworkPhaseReady || !strings.Contains(s.Message, "rolling back") ||
		got.Status.Phase == k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("the bridge whose node's NNCP fails: %s; %+v", got.Status.Phase, s)
	}
	// nmstate applies it, and the second of the two NNCPs after it.
	lab.enacts("net-w1", "Available", "")
	lab.reconcile()
	lab.whole("the second NNCP")
	lab.applies()
	if got := lab.bridge(labBrlab); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("once nmstate applied it: %s (%s)", got.Status.Phase, got.Status.Message)
	}
}

// When nmstate fails the NNCP that gives the bridge its own port, nothing
// was removed and nothing is: the network says nmstate's failure, not what
// it waited for, and the NNCP is not written again.
func TestNetwork_TheFirstOfTheTwoNNCPsFails(t *testing.T) {
	lab, _ := lastPortLab(t)
	if err := lab.c.Delete(context.Background(), lab.network("stor7")); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	lab.reconcile()
	lab.enacts("net-w1", "Failing", "error reconciling: failed runnig probes after network changes: rolling back desired state configuration")
	at := lab.lastWrite()
	for i := 0; i < 3; i++ {
		lab.now = lab.now.Add(time.Minute)
		lab.reconcile()
	}
	if lab.lastWrite() != at || len(removedBy(lab.written())) != 0 {
		t.Fatalf("written again, or something is removed: %v", lab.written().desired)
	}
	if s := networkNode(lab.network("stor7"), "net-w1"); s.Phase == k4allv1alpha1.NetworkPhaseApplying || !strings.Contains(s.Message, "rolling back") ||
		strings.Contains(s.Message, "waits for the bridge") {
		t.Errorf("the network on the node: %+v", s)
	}
}

// The hash of a node's intent says when its NNCP is written again. It is
// what v0.7.5 wrote on the labs' nodes for the same specs, whatever the node
// reports of the bridge's own port: an upgrade writes no NNCP for it.
func TestPlan_TheHashIsAsV075WroteIt(t *testing.T) {
	alone := []k4allv1alpha1.NetworkBridge{testBridge("br-lab", nil)}
	two := []k4allv1alpha1.NetworkBridge{testBridge("br-f1", nil), testBridge("br-lab", nil)}
	stor := []k4allv1alpha1.ClusterNetwork{testNetwork("stor", "br-lab", 0, staticAccess("n1", "192.168.77.10/24"))}
	stor7 := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", "br-lab", 7, staticAccess("n1", "172.31.7.11/24"))}
	for name, tc := range map[string]struct {
		bridges  []k4allv1alpha1.NetworkBridge
		networks []k4allv1alpha1.ClusterNetwork
		hash     string
	}{
		"a bridge without an uplink": {alone, nil, "da1a3a1fd6a1eecd"},
		"two of them":                {two, nil, "577d6719417dba99"},
		"with a network's node port": {alone, stor, "997e656adbc72c94"},
		"with a node port on a VLAN": {alone, stor7, "ac8c44c55ed6d189"},
	} {
		first := planOne(t, tc.bridges, tc.networks, plainNode())
		applied := func(state *networkState) planNode {
			return planNode{name: "n1", kind: nodeTypeWorker, state: state, made: first.made, applied: first.intent}
		}
		for state, node := range map[string]planNode{
			"a new node":                    {name: "n1", kind: nodeTypeWorker, state: plainNode()},
			"the bridge has its own port":   applied(asReported(t, plainNode(), first)),
			"the bridge has no port of its": applied(withoutOwnPort(t, plainNode(), first, "br-lab")),
		} {
			if got := planOf(tc.bridges, tc.networks, node).hash; got != tc.hash {
				t.Errorf("%s, %s: hash %s, want %s", name, state, got, tc.hash)
			}
		}
	}
}

// The node's report alone does not let a port go from a bridge without an
// uplink: nmstate writes the report on its own clock, so it may name an own
// port that is gone (a lab read one from before an apply that removed two).
// The port goes when nmstate has also applied an NNCP that names the
// bridge's own port (planNode.anchored); until then it is kept, in an NNCP
// that names both. The hash is the same either way.
func TestPlan_APortGoesOnlyAfterNmstateAppliedTheBridgesOwnPort(t *testing.T) {
	const name, aloneV075 = "br-lab", "da1a3a1fd6a1eecd"
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.10/24"))}
	port := networkInterfaceName("stor7")
	portKey := ifaceKey(nmstateOVSInterface, port)
	with := planOne(t, alone, networks, plainNode())
	reports, hit := asReported(t, plainNode(), with), withoutOwnPort(t, plainNode(), with, name)
	node := func(state *networkState, anchored ...string) planNode {
		return planNode{name: "n1", kind: nodeTypeWorker, state: state, made: with.made, applied: with.intent, anchored: anchored}
	}
	for what, tc := range map[string]struct {
		node planNode
		goes bool
	}{
		"the report names the own port, nmstate applied no NNCP that names it": {node(reports), false},
		"nmstate applied one that names another bridge's":                      {node(reports, "br-f1"), false},
		"nmstate applied one, the report names no own port":                    {node(hit, name), false},
		"the report names it and nmstate applied it":                           {node(reports, name), true},
	} {
		p := planOf(alone, nil, tc.node)
		ports := bridgePorts(desiredIface(t, p, name, nmstateOVSBridge))
		if p.hash != aloneV075 {
			t.Errorf("%s: hash %s", what, p.hash)
		}
		if tc.goes {
			if !reflect.DeepEqual(removedBy(p), []string{portKey}) || len(p.held) != 0 || !reflect.DeepEqual(ports, []string{name}) {
				t.Errorf("%s: removed %v, held %v, the bridge's ports %v", what, removedBy(p), p.held, ports)
			}
			continue
		}
		if len(removedBy(p)) != 0 || len(p.removing) != 0 || !reflect.DeepEqual(p.held, map[string]string{portKey: name}) ||
			!reflect.DeepEqual(ports, []string{name, port}) || !slices.Contains(p.made, portKey) {
			t.Errorf("%s: removed %v, held %v, the bridge's ports %v, made %v", what, removedBy(p), p.held, ports, p.made)
		}
		// The port that stays is written as the node has it, with its VLAN;
		// the bridge's own port is written only where the node reports none.
		list, _ := desiredIface(t, p, name, nmstateOVSBridge)["bridge"].(map[string]interface{})["port"].([]interface{})
		if kept, _ := list[1].(map[string]interface{}); kept["vlan"] == nil {
			t.Errorf("%s: the port that stays: %v", what, kept)
		}
		if reported := tc.node.state.iface(name, nmstateOVSInterface) != nil; p.writes(name, nmstateOVSInterface) == reported {
			t.Errorf("%s: the node reports the own port: %v; the NNCP writes it: %v", what, reported, !reported)
		}
	}

	// A bridge with an uplink is held by its uplink: a port goes from it in
	// one NNCP, whatever nmstate applied.
	const onNIC = "brlab"
	uplinked := []k4allv1alpha1.NetworkBridge{testBridge(onNIC, nics("ens19"))}
	state := plainNode(ovsBridgeIface(onNIC, "up", "ens19", onNIC, port), ovsInternal(onNIC, "up", off), ovsInternal(port, "up", static4("192.168.77.10")))
	made := []string{ifaceKey(nmstateOVSBridge, onNIC), ifaceKey(nmstateOVSInterface, onNIC), portKey}
	p := planOf(uplinked, nil, planNode{name: "n1", kind: nodeTypeWorker, state: state, made: made})
	if got := bridgePorts(desiredIface(t, p, onNIC, nmstateOVSBridge)); !reflect.DeepEqual(removedBy(p), []string{portKey}) || len(p.held) != 0 ||
		!reflect.DeepEqual(got, []string{"ens19", onNIC}) {
		t.Errorf("a bridge with an uplink: removed %v, held %v, ports %v", removedBy(p), p.held, got)
	}
}

// nmstate reports a node on its own clock, also in the middle of an apply.
// The first of the two NNCPs is rolled back after the node's report showed
// the bridge's own port: the report is wrong for a while, and the second
// NNCP would take the bridge's last port. It is not written: the NNCP that
// names the own port is not applied. When nmstate applies it after all, the
// second follows.
func TestNetwork_ARolledBackFirstNNCPIsNotFollowedByTheSecond(t *testing.T) {
	const rolledBack = "error reconciling: failed runnig probes after network changes: rolling back desired state configuration"
	port := networkInterfaceName("stor7")
	lab, has := lastPortLab(t)
	if err := lab.c.Delete(context.Background(), lab.network("stor7")); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	lab.reconcile()
	lab.keepsOwnPort("the first NNCP", labBrlab, port)
	first := lab.generations("net-w1")

	// The report from the middle of the apply, then the rollback.
	lab.reports("net-w1", asReported(t, has, lab.written()))
	lab.reconcile()
	lab.enacts("net-w1", "Failing", rolledBack)
	for i := 0; i < 3; i++ {
		lab.now = lab.now.Add(time.Minute)
		lab.reconcile()
	}
	if got := lab.generations("net-w1"); got["net-w1"] != first["net-w1"] {
		t.Fatalf("an NNCP was written over the one nmstate rolled back: generation %d, then %d: %v", first["net-w1"], got["net-w1"],
			lab.written().desired)
	}
	lab.keepsOwnPort("after the rollback", labBrlab, port)
	if s := networkNode(lab.network("stor7"), "net-w1"); s.Phase == k4allv1alpha1.NetworkPhaseReady || !strings.Contains(s.Message, "rolling back") {
		t.Errorf("the network on the node: %+v", s)
	}

	// nmstate applies it after all (its handler started again).
	lab.enacts("net-w1", "Available", "")
	lab.now = lab.now.Add(time.Minute)
	lab.reconcile()
	second := lab.written()
	if got := lab.generations("net-w1"); got["net-w1"] != first["net-w1"]+1 || !reflect.DeepEqual(removedBy(second), []string{ifaceKey(nmstateOVSInterface, port)}) ||
		!reflect.DeepEqual(bridgePorts(desiredIface(t, second, labBrlab, nmstateOVSBridge)), []string{labBrlab}) {
		t.Fatalf("the second NNCP: generation %d, removes %v: %v", got["net-w1"], removedBy(second), second.desired)
	}
}

// An older k4all took the bridge's own port away a moment ago, and the
// node's report still names it. The network whose node port is now the
// bridge's last port is deleted: the NNCP written for that names the own
// port and keeps the node port, because the NNCP before it did not name the
// own port. The node port goes with the next, once nmstate applied this one.
func TestNetwork_AReportThatStillNamesAnOwnPortThatIsGone(t *testing.T) {
	port := networkInterfaceName("stor7")
	lab := ownPortLab(t)
	network := testNetwork("stor7", labBrlab, 7, staticAccess("net-w1", "192.168.77.10/24"))
	lab.create(&network)
	lab.reconcile()
	lab.applies()
	lab.whole("with the network")
	bare := planOne(t, []k4allv1alpha1.NetworkBridge{testBridge(labBrlab, nil)}, nil, plainNode())
	stale := asReported(t, standaloneNode(t, plainNode(), bare, labBrlab), lab.written())
	lab.olderNNCP()
	lab.enacts("net-w1", "Available", "")
	lab.reports("net-w1", stale)
	if !slices.Contains(bridgePorts(stale.iface(labBrlab, nmstateOVSBridge)), labBrlab) || slices.Contains(bridgePorts(desiredIface(t, lab.written(), labBrlab, nmstateOVSBridge)), labBrlab) {
		t.Fatalf("the lab: the report %v, the older NNCP %v", stale.current, lab.written().desired)
	}

	before := lab.generations("net-w1")
	if err := lab.c.Delete(context.Background(), lab.network("stor7")); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	lab.reconcile()
	if got := lab.generations("net-w1"); got["net-w1"] == before["net-w1"] {
		t.Fatal("no NNCP was written for the network that goes")
	}
	lab.keepsOwnPort("the NNCP written on the stale report", labBrlab, port)
	if s := networkNode(lab.network("stor7"), "net-w1"); s.Phase != k4allv1alpha1.NetworkPhaseApplying ||
		!strings.Contains(s.Message, "waits for the bridge "+labBrlab+" to get a port of its own on this node, applied by nmstate") {
		t.Errorf("the network on the node: %+v", s)
	}

	first := lab.generations("net-w1")
	lab.enacts("net-w1", "Available", "")
	lab.now = lab.now.Add(time.Minute)
	lab.reconcile()
	second := lab.written()
	if got := lab.generations("net-w1"); got["net-w1"] != first["net-w1"]+1 || !reflect.DeepEqual(removedBy(second), []string{ifaceKey(nmstateOVSInterface, port)}) ||
		!reflect.DeepEqual(bridgePorts(desiredIface(t, second, labBrlab, nmstateOVSBridge)), []string{labBrlab}) {
		t.Fatalf("the second NNCP: generation %d, removes %v: %v", got["net-w1"], removedBy(second), second.desired)
	}
}

// A report from the moment nmstate makes a bridge may have the interface of
// the bridge's name before the bridge's list names it. The NNCP written on
// it names the port all the same: a list that leaves it out takes it away.
// It is the NNCP that gives the bridge its own port: the network's port
// follows.
func TestPlan_AnOwnPortTheBridgesListDoesNotNameYet(t *testing.T) {
	const name = "br-lab"
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.10/24"))}
	port := networkInterfaceName("stor7")
	bare := bareBridge(t, planOne(t, alone, nil, plainNode()), name)
	for what, controller := range map[string]string{"with no controller": "", "with the bridge as its controller": name} {
		internal := ovsInternal(name, "up", off)
		if controller != "" {
			internal["controller"] = controller
		}
		state := asReported(t, plainNode(), bare)
		state.current["interfaces"] = append(state.current["interfaces"].([]interface{}), internal)
		anchored := []string(nil)
		if controller != "" {
			// Also when nmstate applied an NNCP that names the port.
			anchored = []string{name}
		}
		if len(bridgePorts(state.iface(name, nmstateOVSBridge))) != 0 || state.iface(name, nmstateOVSInterface) == nil {
			t.Fatalf("%s: the node: %v", what, state.current["interfaces"])
		}
		p := planOf(alone, networks, planNode{name: "n1", kind: nodeTypeWorker, state: state, made: bare.made, applied: bare.intent, anchored: anchored})
		if got := bridgePorts(desiredIface(t, p, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name}) || len(removedBy(p)) != 0 ||
			desiredIface(t, p, name, nmstateOVSInterface)["state"] != nmstateUp || !reflect.DeepEqual(p.anchoring, []string{name}) || p.writes(port, nmstateOVSInterface) {
			t.Errorf("%s: the bridge's ports: %v, removed %v, anchoring %v", what, got, removedBy(p), p.anchoring)
		}
	}
}

// A network with no interface on the nodes is on a node when its bridge is.
// Where the bridge failed, the network says that failure: said as Pending,
// "waits for the bridge", it would hold an upgrade for as long as the bridge
// fails, though nothing is on its way.
func TestNetwork_ANetworkOnABridgeThatFailedOnANodeSaysTheFailure(t *testing.T) {
	const failure = "error reconciling: failed runnig probes after network changes: rolling back desired state configuration"
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-w2", false))
	b := testBridge(labBrlab, nil)
	bare := planOne(t, []k4allv1alpha1.NetworkBridge{b}, nil, plainNode())
	lab.reports("net-w1", plainNode())
	lab.reports("net-w2", plainNode())
	lab.create(&b)
	vms := testNetwork("vms", labBrlab, 20, nil)
	lab.create(&vms)
	for _, node := range []string{"net-w1", "net-w2"} {
		lab.reconcile()
		lab.enacts(node, "Available", "")
		lab.reports(node, standaloneNode(t, plainNode(), bare, labBrlab))
	}
	lab.reconcile()
	if got := lab.network("vms"); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady || len(got.Status.Nodes) != 2 {
		t.Fatalf("the network: %s (%s)", got.Status.Phase, got.Status.Message)
	}
	busy := func() string {
		t.Helper()
		bridges, networks := &k4allv1alpha1.NetworkBridgeList{}, &k4allv1alpha1.ClusterNetworkList{}
		if err := lab.c.List(context.Background(), bridges); err != nil {
			t.Fatal(err)
		}
		if err := lab.c.List(context.Background(), networks); err != nil {
			t.Fatal(err)
		}
		return clusterupgrade.NetworkBusy(networkObjects(bridges.Items, networks.Items))
	}
	if why := busy(); why != "" {
		t.Fatalf("at rest an upgrade waits: %s", why)
	}

	// The NNCP of net-w1 is written again, for what is applied there, and
	// nmstate fails it.
	lab.olderNNCP()
	lab.enacts("net-w1", "Available", "")
	lab.reconcile()
	lab.enacts("net-w1", "Failing", failure)
	lab.reconcile()
	on := bridgeNode(lab.bridge(labBrlab), "net-w1")
	if on.Phase != k4allv1alpha1.NetworkPhaseRolledBack {
		t.Fatalf("the bridge on the node: %+v", on)
	}
	got := lab.network("vms")
	if s := networkNode(got, "net-w1"); s.Phase != on.Phase || s.Reason != on.Reason || s.Message != "the bridge "+labBrlab+" on this node: "+on.Message ||
		!strings.Contains(s.Message, "rolling back") {
		t.Errorf("the network on the node: %+v", s)
	}
	if s := networkNode(got, "net-w2"); s.Phase != k4allv1alpha1.NetworkPhaseReady || got.Status.Phase != k4allv1alpha1.NetworkPhaseRolledBack {
		t.Errorf("the network: %s; on the other node: %+v", got.Status.Phase, s)
	}
	if why := busy(); why != "" {
		t.Errorf("an upgrade waits for a failure: %s", why)
	}
}

// The same where the bridge cannot be planned on a node (its uplink names a
// NIC that node does not have) and is made on the others: the network says
// the bridge's failure there, and an upgrade does not wait for it. It does
// wait while another node is being applied: the bridge says Applying for
// that time, and the failure after it.
func TestNetwork_ANetworkOnABridgeThatCannotBeMadeOnANodeSaysTheFailure(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-w2", false))
	lab.reports("net-w1", plainNode())
	lab.reports("net-w2", plainNode(ethernet("ens91", off, off)))
	b := testBridge(labBrlab, nics("ens91"))
	lab.create(&b)
	vms := testNetwork("vms", labBrlab, 20, nil)
	lab.create(&vms)
	lab.reconcile()
	if b, n := lab.bridge(labBrlab), lab.network("vms"); bridgeNode(b, "net-w1").Phase != k4allv1alpha1.NetworkPhaseFailed ||
		bridgeNode(b, "net-w2").Phase != k4allv1alpha1.NetworkPhaseApplying || b.Status.Phase != k4allv1alpha1.NetworkPhaseApplying ||
		!strings.Contains(lab.upgradeWaits(), "phase Applying") {
		t.Fatalf("while the other node is being applied: the bridge %s (%+v), the network %s; an upgrade: %q", b.Status.Phase, b.Status.Nodes,
			n.Status.Phase, lab.upgradeWaits())
	}
	lab.enacts("net-w2", "Available", "")
	lab.reconcile()
	bridge := lab.bridge(labBrlab)
	if bridge.Status.Phase != k4allv1alpha1.NetworkPhaseFailed || !strings.Contains(bridge.Status.Message, "the node has no interface named ens91") {
		t.Errorf("the bridge once no node is being applied: %s (%s)", bridge.Status.Phase, bridge.Status.Message)
	}
	failed, made := bridgeNode(bridge, "net-w1"), bridgeNode(bridge, "net-w2")
	if failed.Phase != k4allv1alpha1.NetworkPhaseFailed || failed.Message != "the node has no interface named ens91" || made.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Fatalf("the bridge: %+v; %+v", failed, made)
	}
	got := lab.network("vms")
	if s := networkNode(got, "net-w1"); s.Phase != k4allv1alpha1.NetworkPhaseFailed || s.Reason != failed.Reason ||
		s.Message != "the bridge "+labBrlab+" on this node: "+failed.Message {
		t.Errorf("the network where the bridge failed: %+v", s)
	}
	if s := networkNode(got, "net-w2"); s.Phase != k4allv1alpha1.NetworkPhaseReady || got.Status.Phase != k4allv1alpha1.NetworkPhaseFailed {
		t.Errorf("the network: %s (%s); where the bridge is: %+v", got.Status.Phase, got.Status.Message, s)
	}
	if why := lab.upgradeWaits(); why != "" {
		t.Errorf("an upgrade waits for a failure: %s", why)
	}
}

// A bridge without an uplink whose own port is gone is held by a network's
// node port: a lab saw the bridge dropped, with the pods' ports, when an MTU
// made NetworkManager take that port down and up, in the very NNCP that also
// made the own port. So whatever changes, the first NNCP gives the bridge
// its own port and writes every port it has as the node reports it: no MTU,
// no VLAN, no address, no new port, no removal, and a port it keeps is
// written on no other bridge. The change is the next NNCP's.
func TestPlan_ABridgeGetsItsOwnPortBeforeAnythingElse(t *testing.T) {
	const name = "br-lab"
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	access := staticAccess("n1", "192.168.77.10/24")
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, access)}
	port, other := networkInterfaceName("stor7"), networkInterfaceName("stor9")
	portKey := ifaceKey(nmstateOVSInterface, port)
	with := planOne(t, alone, networks, plainNode())
	hit := withoutOwnPort(t, plainNode(), with, name)
	node := planNode{name: "n1", kind: nodeTypeWorker, state: hit, made: []string{ifaceKey(nmstateOVSBridge, name), portKey}, applied: with.intent}
	rest := planOf(alone, networks, node)
	wantBridge := entryOf(t, rest, name, nmstateOVSBridge)
	if got := bridgePorts(desiredIface(t, rest, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name, port}) {
		t.Fatalf("the bridge's ports at rest: %v", got)
	}

	withMTU := testBridge(name, nil)
	withMTU.Spec.MTU = ptr.To(int32(1400))
	second := testBridge("br-f1", nil)
	changes := map[string]struct {
		bridges  []k4allv1alpha1.NetworkBridge
		networks []k4allv1alpha1.ClusterNetwork
	}{
		"an MTU of the bridge":        {[]k4allv1alpha1.NetworkBridge{withMTU}, networks},
		"the network's VLAN":          {alone, []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 8, access)}},
		"the node's address":          {alone, []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, staticAccess("n1", "192.168.78.10/24"))}},
		"a second network":            {alone, append(slices.Clone(networks), testNetwork("stor9", name, 9, staticAccess("n1", "192.168.79.10/24")))},
		"the network goes":            {alone, nil},
		"the network on another one":  {[]k4allv1alpha1.NetworkBridge{alone[0], second}, []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", "br-f1", 7, access)}},
		"its node access is taken":    {alone, []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, nil)}},
		"a second bridge on the node": {[]k4allv1alpha1.NetworkBridge{alone[0], second}, networks},
	}
	for what, change := range changes {
		p := planOf(change.bridges, change.networks, node)
		if p.hash == rest.hash || !reflect.DeepEqual(p.anchoring, []string{name}) {
			t.Errorf("%s: hash %s (at rest %s), anchoring %v", what, p.hash, rest.hash, p.anchoring)
		}
		if got := entryOf(t, p, name, nmstateOVSBridge); got != wantBridge {
			t.Errorf("%s: the bridge is written\n%s\nwant, as the node has it with its own port:\n%s", what, got, wantBridge)
		}
		if own := desiredIface(t, p, name, nmstateOVSInterface); !reflect.DeepEqual(own, ownPortEntry(name)) {
			t.Errorf("%s: the bridge's own port: %v", what, own)
		}
		if p.writes(port, nmstateOVSInterface) || p.writes(other, nmstateOVSInterface) || len(removedBy(p)) != 0 || len(p.removing) != 0 {
			t.Errorf("%s: a node port is written, or something goes (%v): %v", what, removedBy(p), p.desired["interfaces"])
		}
		if !reflect.DeepEqual(p.held, map[string]string{portKey: name}) || !slices.Contains(p.made, portKey) ||
			slices.Contains(p.made, ifaceKey(nmstateOVSInterface, other)) {
			t.Errorf("%s: held %v, made %v", what, p.held, p.made)
		}
		if p.writes("br-f1", nmstateOVSBridge) && slices.Contains(bridgePorts(desiredIface(t, p, "br-f1", nmstateOVSBridge)), port) {
			t.Errorf("%s: the port is in two bridges: %v", what, p.desired["interfaces"])
		}

		// nmstate applied it and the node reports the bridge's own port:
		// the change, in one NNCP with the same hash.
		// (A bridge that the first NNCP made has its own port from it.)
		after := planNode{name: "n1", kind: nodeTypeWorker, state: asReported(t, hit, p), made: p.made, applied: with.intent, anchored: []string{name, "br-f1"}}
		whole := planOf(change.bridges, change.networks, after)
		if whole.hash != p.hash || len(whole.anchoring) != 0 || len(whole.held) != 0 {
			t.Errorf("%s: the NNCP that follows: hash %s, want %s; anchoring %v, held %v", what, whole.hash, p.hash, whole.anchoring, whole.held)
		}
		theChangeFollows(t, what, whole, name, port, other)
	}
}

// theChangeFollows fails the test unless whole, the NNCP after the one that
// gave the bridge its own port, makes the change what names.
func theChangeFollows(t *testing.T, what string, whole *nodePlan, name, port, other string) {
	t.Helper()
	portKey := ifaceKey(nmstateOVSInterface, port)
	here := bridgePorts(desiredIface(t, whole, name, nmstateOVSBridge))
	if here[0] != name || whole.writes(name, nmstateOVSInterface) {
		t.Errorf("%s: the NNCP that follows: the bridge's ports %v: %v", what, here, whole.desired["interfaces"])
	}
	switch what {
	case "an MTU of the bridge":
		if mtu := desiredIface(t, whole, port, nmstateOVSInterface)["mtu"]; mtu != int64(1400) {
			t.Errorf("%s: the node port's MTU in the NNCP that follows: %v", what, mtu)
		}
	case "the network goes", "its node access is taken":
		if !reflect.DeepEqual(removedBy(whole), []string{portKey}) || len(here) != 1 {
			t.Errorf("%s: the NNCP that follows removes %v, the bridge's ports %v", what, removedBy(whole), here)
		}
	case "the network on another one":
		if there := bridgePorts(desiredIface(t, whole, "br-f1", nmstateOVSBridge)); len(here) != 1 || !slices.Contains(there, port) || len(removedBy(whole)) != 0 {
			t.Errorf("%s: the NNCP that follows: ports %v and %v, removes %v", what, here, there, removedBy(whole))
		}
	case "a second network":
		if !reflect.DeepEqual(here, []string{name, port, other}) {
			t.Errorf("%s: the NNCP that follows: the bridge's ports %v", what, here)
		}
	case "the network's VLAN":
		list, _ := desiredIface(t, whole, name, nmstateOVSBridge)["bridge"].(map[string]interface{})["port"].([]interface{})
		if tag, _, _ := unstructured.NestedInt64(list[1].(map[string]interface{}), "vlan", "tag"); tag != 8 {
			t.Errorf("%s: the NNCP that follows: the port's VLAN %d", what, tag)
		}
	}
}

// The uplink a bridge had is the port of NetworkManager's that holds it.
// When the spec takes the uplink away, the first NNCP gives the bridge its
// own port and keeps the uplink in the list, as the node has it; the uplink
// leaves with the next. A bond k4all made for it stays with it meanwhile.
func TestPlan_ABridgeThatLosesItsUplinkGetsItsOwnPortFirst(t *testing.T) {
	const name = "brlab"
	port := networkInterfaceName("stor7")
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.10/24"))}
	standalone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}

	state := plainNode(ovsBridgeIface(name, "up", "ens19", port), ovsInternal(port, "up", static4("192.168.77.10")))
	made := []string{ifaceKey(nmstateOVSBridge, name), ifaceKey(nmstateOVSInterface, port)}
	onNIC := planOf([]k4allv1alpha1.NetworkBridge{testBridge(name, nics("ens19"))}, networks, planNode{name: "n1", kind: nodeTypeWorker, state: state, made: made})
	if got := bridgePorts(desiredIface(t, onNIC, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{"ens19", port}) || len(onNIC.anchoring) != 0 {
		t.Fatalf("the bridge on its uplink: ports %v, anchoring %v", got, onNIC.anchoring)
	}
	node := planNode{name: "n1", kind: nodeTypeWorker, state: state, made: onNIC.made, applied: onNIC.intent}
	first := planOf(standalone, networks, node)
	if got := bridgePorts(desiredIface(t, first, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name, "ens19", port}) ||
		!reflect.DeepEqual(first.anchoring, []string{name}) || first.writes("ens19", "ethernet") || first.writes(port, nmstateOVSInterface) ||
		len(removedBy(first)) != 0 || !reflect.DeepEqual(desiredIface(t, first, name, nmstateOVSInterface), ownPortEntry(name)) {
		t.Errorf("the first NNCP: ports %v, anchoring %v, removes %v: %v", got, first.anchoring, removedBy(first), first.desired["interfaces"])
	}
	after := planNode{name: "n1", kind: nodeTypeWorker, state: asReported(t, state, first), made: first.made, applied: onNIC.intent, anchored: []string{name}}
	whole := planOf(standalone, networks, after)
	if got := bridgePorts(desiredIface(t, whole, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name, port}) || len(whole.anchoring) != 0 ||
		whole.hash != first.hash || len(removedBy(whole)) != 0 {
		t.Errorf("the NNCP that follows: ports %v, anchoring %v, removes %v", got, whole.anchoring, removedBy(whole))
	}

	// With an MTU of k4all's on the uplink: the NIC is not given back with
	// the first NNCP, and what the bridge remembers of it stays, on the
	// node and in the NNCP.
	marked := ovsBridgeIface(name, "up", "ens19", port)
	marked["ovs-db"] = map[string]interface{}{"external_ids": map[string]interface{}{ovsMadeKey: ovsMadeBridge, ovsMTUKey: "ens19=1500"}}
	jumbo := planNode{name: "n1", kind: nodeTypeWorker, state: plainNode(marked, ovsInternal(port, "up", static4("192.168.77.10"))),
		made: made, applied: onNIC.intent, mtus: nicMTUs{name: {"ens19": 1500}}, mtusApplied: true}
	kept := planOf(standalone, networks, jumbo)
	ids, _, _ := unstructured.NestedStringMap(desiredIface(t, kept, name, nmstateOVSBridge), "ovs-db", "external_ids")
	if !reflect.DeepEqual(kept.anchoring, []string{name}) || kept.writes("ens19", "ethernet") || kept.mtus[name]["ens19"] != 1500 ||
		!reflect.DeepEqual(ids, map[string]string{ovsMadeKey: ovsMadeBridge, ovsMTUKey: "ens19=1500"}) {
		t.Errorf("with an MTU on the uplink: anchoring %v, the record %v, the marker %v: %v", kept.anchoring, kept.mtus, ids, kept.desired["interfaces"])
	}
	jumbo.state, jumbo.anchored = asReported(t, jumbo.state, kept), []string{name}
	if given := planOf(standalone, networks, jumbo); desiredIface(t, given, "ens19", "ethernet")["mtu"] != int64(1500) {
		t.Errorf("the NNCP that follows does not give the NIC back with its MTU: %v", given.desired["interfaces"])
	}

	// On a bond k4all made: the bond stays in the list, and is not removed.
	bonded, _, _, stor := bondedBridgeNode(t)
	p := planOf(standalone, []k4allv1alpha1.ClusterNetwork{stor}, bonded)
	if got := bridgePorts(desiredIface(t, p, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name, labBond, port}) ||
		!reflect.DeepEqual(p.anchoring, []string{name}) || len(removedBy(p)) != 0 || p.writes(labBond, nmstateBond) || p.writes("ens19", "ethernet") ||
		!slices.Contains(p.made, ifaceKey(nmstateBond, labBond)) {
		t.Errorf("on a bond: ports %v, anchoring %v, removes %v, made %v: %v", got, p.anchoring, removedBy(p), p.made, p.desired["interfaces"])
	}
}

// Through the reconciler, what a lab saw drop a bridge with its pods: an MTU
// on a bridge whose own port is gone. Two NNCPs. The first gives the bridge
// its own port and nothing else, and says so on itself; while the node has
// not reported that port the bridge says what it waits for, and after the
// time an apply has it says that it failed, which holds nothing; the second
// NNCP, with the MTU, follows the node's report whenever it comes.
func TestNetwork_AChangeOnABridgeWithoutItsOwnPortGoesInTwoNNCPs(t *testing.T) {
	port := networkInterfaceName("stor7")
	lab, has := lastPortLab(t)
	before := lab.generations("net-w1")
	b := lab.bridge(labBrlab)
	b.Spec.MTU = ptr.To(int32(1400))
	lab.update(b)
	lab.now = lab.now.Add(time.Minute)
	lab.reconcile()
	lab.reconcile()
	first := lab.generations("net-w1")
	if mark := lab.nncp("net-w1").GetAnnotations()[networkAnchoringAnnotation]; first["net-w1"] != before["net-w1"]+1 || mark != `["`+labBrlab+`"]` {
		t.Fatalf("the first NNCP: generation %d, then %d; it says %q", before["net-w1"], first["net-w1"], mark)
	}
	lab.keepsOwnPort("the first NNCP", labBrlab, port)
	if w := lab.written(); !reflect.DeepEqual(desiredIface(t, w, labBrlab, nmstateOVSInterface), ownPortEntry(labBrlab)) || w.writes(port, nmstateOVSInterface) {
		t.Fatalf("the first NNCP: %v", w.desired)
	}
	on := func() k4allv1alpha1.BridgeNodeStatus { return bridgeNode(lab.bridge(labBrlab), "net-w1") }
	if s := on(); s.Phase != k4allv1alpha1.NetworkPhaseApplying {
		t.Errorf("while nmstate applies the first NNCP: %+v", s)
	}

	// nmstate is done; the node's report is from before.
	lab.enacts("net-w1", "Available", "")
	at := lab.lastWrite()
	for i := 0; i < 3; i++ {
		lab.now = lab.now.Add(time.Minute)
		if requeue := lab.reconcile(); requeue <= 0 || requeue > nmstatePoll {
			t.Errorf("between the two NNCPs: looked at again in %s", requeue)
		}
	}
	if s := on(); lab.lastWrite() != at || s.Phase != k4allv1alpha1.NetworkPhaseApplying ||
		!strings.Contains(s.Message, "nmstate gave the bridge "+labBrlab+" a port of its own name; the rest follows once the node's NodeNetworkState reports that port") {
		t.Fatalf("before the node's report: written again (%v), or the bridge says: %+v", lab.lastWrite() != at, s)
	}
	if lab.upgradeWaits() == "" {
		t.Error("an upgrade does not wait for a node between its two NNCPs")
	}
	if applied := (nodeIntent{}); json.Unmarshal([]byte(lab.nncp("net-w1").GetAnnotations()[networkAppliedAnnotation]), &applied) != nil ||
		applied.hash() == lab.nncp("net-w1").GetAnnotations()[networkHashAnnotation] {
		t.Errorf("the NNCP that only gives the own port is recorded as the change applied: %+v", applied)
	}

	// The report does not come in the time an apply has.
	lab.now = lab.now.Add(networkApplyTimeout)
	if requeue := lab.reconcile(); requeue <= 0 || requeue > nmstatePoll {
		t.Errorf("after the time an apply has: looked at again in %s", requeue)
	}
	if s, whole := on(), lab.bridge(labBrlab); lab.lastWrite() != at || s.Phase != k4allv1alpha1.NetworkPhaseFailed || s.Reason != k4allv1alpha1.NetworkReasonTimeout ||
		!strings.Contains(s.Message, "has not reported that port in") || whole.Status.Phase != k4allv1alpha1.NetworkPhaseFailed {
		t.Fatalf("after the time an apply has: %s; %+v", whole.Status.Phase, s)
	}
	if why := lab.upgradeWaits(); why != "" {
		t.Errorf("an upgrade waits for a report that does not come: %s", why)
	}

	// It comes after all: the second NNCP, with the MTU.
	lab.reports("net-w1", asReported(t, has, lab.written()))
	lab.reconcile()
	second := lab.written()
	if got := lab.generations("net-w1"); got["net-w1"] != first["net-w1"]+1 || desiredIface(t, second, port, nmstateOVSInterface)["mtu"] != int64(1400) ||
		!reflect.DeepEqual(bridgePorts(desiredIface(t, second, labBrlab, nmstateOVSBridge)), []string{labBrlab, port}) || len(removedBy(second)) != 0 {
		t.Fatalf("the second NNCP: generation %d: %v", got["net-w1"], second.desired)
	}
	lab.whole("the second NNCP")
	lab.applies()
	if got := lab.bridge(labBrlab); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("once nmstate applied the second: %s (%s)", got.Status.Phase, got.Status.Message)
	}
}

// The NNCP written on a report that named an own port only names that port.
// The port was gone: nmstate fails the NNCP, and the node's report is
// renewed. The NNCP is written again, now with the port's interface, once:
// when nmstate fails that too, it stays.
func TestNetwork_AnOwnPortThatIsOnlyNamedAndIsNotThere(t *testing.T) {
	const failure = "error reconciling: failed runnig probes after network changes: rolling back desired state configuration"
	port := networkInterfaceName("stor7")
	lab := ownPortLab(t)
	network := testNetwork("stor7", labBrlab, 7, staticAccess("net-w1", "192.168.77.10/24"))
	lab.create(&network)
	lab.reconcile()
	lab.applies()
	lab.whole("with the network")
	whole := lab.written()
	bare := planOne(t, []k4allv1alpha1.NetworkBridge{testBridge(labBrlab, nil)}, nil, plainNode())
	lab.olderNNCP()
	lab.enacts("net-w1", "Available", "")
	lab.reports("net-w1", asReported(t, standaloneNode(t, plainNode(), bare, labBrlab), whole))
	if err := lab.c.Delete(context.Background(), lab.network("stor7")); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	lab.reconcile()
	lab.keepsOwnPort("the NNCP written on the stale report", labBrlab, port)
	if lab.written().writes(labBrlab, nmstateOVSInterface) {
		t.Fatalf("the NNCP writes the own port the node reported: %v", lab.written().desired)
	}

	lab.enacts("net-w1", "Failing", failure)
	lab.reports("net-w1", withoutOwnPort(t, plainNode(), whole, labBrlab))
	before := lab.generations("net-w1")
	lab.reconcile()
	if got := lab.generations("net-w1"); got["net-w1"] != before["net-w1"]+1 ||
		!reflect.DeepEqual(desiredIface(t, lab.written(), labBrlab, nmstateOVSInterface), ownPortEntry(labBrlab)) {
		t.Fatalf("written again with the port's interface: generation %d, then %d: %v", before["net-w1"], got["net-w1"], lab.written().desired)
	}
	lab.keepsOwnPort("written again", labBrlab, port)
	lab.enacts("net-w1", "Failing", failure)
	at := lab.lastWrite()
	for i := 0; i < 3; i++ {
		lab.now = lab.now.Add(time.Minute)
		lab.reconcile()
	}
	if lab.lastWrite() != at {
		t.Error("an NNCP that nmstate failed was written again")
	}
}

// An NNCP that removes a port the plan keeps for now is written again when
// it is one of k4all before v0.8.0 (it does not name the bridge's own port:
// applied again it takes the bridge's last port), and not when it is the
// removal the plan comes to, which nmstate failed.
func TestNetwork_ARemovalThatDoesNotNameTheOwnPortIsWrittenAgain(t *testing.T) {
	const name = "br-lab"
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.10/24"))}
	port := networkInterfaceName("stor7")
	portKey := ifaceKey(nmstateOVSInterface, port)
	with := planOne(t, alone, networks, plainNode())
	hit := withoutOwnPort(t, plainNode(), with, name)
	p := planOf(alone, nil, planNode{name: "n1", kind: nodeTypeWorker, state: hit, made: []string{ifaceKey(nmstateOVSBridge, name), portKey}, applied: with.intent})
	if p.held[portKey] != name {
		t.Fatalf("the plan does not keep the port: %v", p.held)
	}
	stored := func(ports ...interface{}) *nodeNNCP {
		obj := &unstructured.Unstructured{Object: map[string]interface{}{}}
		_ = unstructured.SetNestedSlice(obj.Object, []interface{}{
			map[string]interface{}{"name": name, "type": nmstateOVSBridge, "state": nmstateUp, "bridge": map[string]interface{}{"port": ports}},
			map[string]interface{}{"name": port, "type": nmstateOVSInterface, "state": nmstateAbsent},
		}, "spec", "desiredState", "interfaces")
		return &nodeNNCP{obj: obj, state: nncpFailing, hash: p.hash}
	}
	if !stored().undoes(p, hit) {
		t.Error("the removal of an older k4all, which does not name the bridge's own port, is not written again")
	}
	if stored(map[string]interface{}{"name": name}).undoes(p, hit) {
		t.Error("the removal the plan comes to, which names the bridge's own port, is written again")
	}
}

// What the rule leaves alone, and what it costs.
func TestPlan_ABridgeGetsItsOwnPortFirst_Edges(t *testing.T) {
	const name = "br-lab"
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	bridgeKey := ifaceKey(nmstateOVSBridge, name)

	// A bridge whose own port has addresses of the node is held by it, and
	// is written as before: with that port and its addresses, in one NNCP.
	addressed := plainNode(ovsBridgeIface(name, "up", name), ovsInternal(name, "up", static4("192.168.50.5")))
	p := planOf(alone, nil, planNode{name: "n1", kind: nodeTypeWorker, state: addressed, made: []string{bridgeKey}})
	if own := desiredIface(t, p, name, nmstateOVSInterface); len(p.anchoring) != 0 || !slices.Contains(ovsInternals(p.desired), name) {
		t.Errorf("a bridge with addresses on its own port: anchoring %v, the port %v", p.anchoring, own)
	}

	// A port k4all does not remember (the NNCP that said what k4all made
	// is gone; the bridge has its mark), and the port of an admin's: the
	// node reports both as interfaces, so both stay in the list.
	marked := ovsBridgeIface(name, "up", networkInterfaceName("stor7"), "mine0", "veth1a2b3c")
	marked["ovs-db"] = map[string]interface{}{"external_ids": map[string]interface{}{ovsMadeKey: ovsMadeBridge}}
	forgotten := plainNode(marked, ovsInternal(networkInterfaceName("stor7"), "up", static4("192.168.77.10")), ovsInternal("mine0", "up", static4("192.168.60.5")))
	p = planOf(alone, nil, planNode{name: "n1", kind: nodeTypeWorker, state: forgotten})
	if got := bridgePorts(desiredIface(t, p, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name, networkInterfaceName("stor7"), "mine0"}) ||
		!reflect.DeepEqual(p.anchoring, []string{name}) || len(removedBy(p)) != 0 || p.writes("mine0", nmstateOVSInterface) {
		t.Errorf("ports k4all does not remember: the list %v, anchoring %v, removes %v", got, p.anchoring, removedBy(p))
	}

	// A network that comes from another bridge: its node port leaves that
	// bridge, which has its own port, with the first NNCP, and is made on
	// this one with the second.
	const from = "br-f1"
	both := []k4allv1alpha1.NetworkBridge{alone[0], testBridge(from, nil)}
	stor7 := testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.10/24"))
	stor9 := func(bridge string) k4allv1alpha1.ClusterNetwork {
		return testNetwork("stor9", bridge, 9, staticAccess("n1", "192.168.79.10/24"))
	}
	port7, port9 := networkInterfaceName("stor7"), networkInterfaceName("stor9")
	with := planOne(t, both, []k4allv1alpha1.ClusterNetwork{stor7, stor9(from)}, plainNode())
	hit := withoutOwnPort(t, plainNode(), with, name)
	made := slices.DeleteFunc(slices.Clone(with.made), func(key string) bool { return key == ifaceKey(nmstateOVSInterface, name) })
	node := planNode{name: "n1", kind: nodeTypeWorker, state: hit, made: made, applied: with.intent, anchored: []string{from}}
	moved := []k4allv1alpha1.ClusterNetwork{stor7, stor9(name)}
	first := planOf(both, moved, node)
	if here, there := bridgePorts(desiredIface(t, first, name, nmstateOVSBridge)), bridgePorts(desiredIface(t, first, from, nmstateOVSBridge)); !reflect.DeepEqual(first.anchoring, []string{name}) || !reflect.DeepEqual(here, []string{name, port7}) || !reflect.DeepEqual(there, []string{from}) ||
		!reflect.DeepEqual(removedBy(first), []string{ifaceKey(nmstateOVSInterface, port9)}) {
		t.Errorf("a network that comes from another bridge, the first NNCP: anchoring %v, ports %v and %v, removes %v", first.anchoring, here, there, removedBy(first))
	}
	node.state, node.made, node.anchored = asReported(t, hit, first), first.made, []string{name, from}
	second := planOf(both, moved, node)
	if here := bridgePorts(desiredIface(t, second, name, nmstateOVSBridge)); len(second.anchoring) != 0 || !reflect.DeepEqual(here, []string{name, port7, port9}) ||
		!second.writes(port9, nmstateOVSInterface) || len(removedBy(second)) != 0 || second.hash != first.hash {
		t.Errorf("a network that comes from another bridge, the second NNCP: anchoring %v, ports %v, removes %v", second.anchoring, here, removedBy(second))
	}
}

// The first of the two NNCPs is stored, and the node's report does not list
// the bridge at all: it is from a moment when the bridge was away, or older
// than the bridge. The plan reads "the node has no such bridge" and writes
// it whole, own port made and last port removed in one NNCP: that is not
// written. Not when nmstate failed the first NNCP, and not when it applied
// it: the node then waits for a report that lists the bridge.
func TestNetwork_AReportWithoutTheBridgeIsNotFollowedByTheSecond(t *testing.T) {
	const rolledBack = "error reconciling: failed runnig probes after network changes: rolling back desired state configuration"
	port := networkInterfaceName("stor7")
	// The last three are a bridge the node lists with no port, and nothing
	// of the network: what a node was seen to report in the rounds of a
	// failing removal, while Open vSwitch had no bridge at all. The plan reads a bridge without its own port there, and
	// is the first of the two NNCPs again.
	listed := func(ports bool) *networkState {
		bridge := ovsBridgeIface(labBrlab, "up")
		bridge["ovs-db"] = map[string]interface{}{"external_ids": map[string]interface{}{ovsMadeKey: ovsMadeBridge}}
		if ports {
			bridge["bridge"] = map[string]interface{}{"options": map[string]interface{}{"stp": false}, "port": nil}
		} else {
			bridge["bridge"] = map[string]interface{}{"options": map[string]interface{}{"stp": false}}
		}
		return plainNode(bridge)
	}
	reports := map[string]func() *networkState{
		"nothing of the bridge":                  func() *networkState { return plainNode() },
		"the network's interface alone":          func() *networkState { return plainNode(ovsInternal(port, "up", static4("192.168.77.10"))) },
		"the bridge listed, its port list null":  func() *networkState { return listed(true) },
		"the bridge listed, without a port list": func() *networkState { return listed(false) },
		// And what the node reported in truth, from its raw
		// NodeNetworkState: no "bridge" section at all, and no marker.
		"the bridge listed, with no bridge section": func() *networkState { return plainNode(seenIface(t, seenBridgeInARound, labBrlab)) },
	}
	for what, report := range reports {
		for _, enacted := range []string{"Failing", "Available"} {
			t.Run(what+", the first NNCP "+enacted, func(t *testing.T) {
				lab, has := lastPortLab(t)
				if err := lab.c.Delete(context.Background(), lab.network("stor7")); err != nil {
					t.Fatal(err)
				}
				lab.reconcile()
				lab.reconcile()
				lab.keepsOwnPort("the first NNCP", labBrlab, port)
				first, at := lab.generations("net-w1"), lab.lastWrite()

				lab.reports("net-w1", report())
				message := ""
				if enacted == "Failing" {
					message = rolledBack
				}
				lab.enacts("net-w1", enacted, message)
				for i := 0; i < 3; i++ {
					lab.now = lab.now.Add(time.Minute)
					lab.reconcile()
				}
				if got := lab.generations("net-w1"); got["net-w1"] != first["net-w1"] || lab.lastWrite() != at {
					t.Fatalf("an NNCP was written on a report without the bridge: generation %d, then %d: removes %v: %v", first["net-w1"],
						got["net-w1"], removedBy(lab.written()), lab.written().desired)
				}
				lab.keepsOwnPort("on a report without the bridge", labBrlab, port)
				// What the network says where the node still has its interface
				// (with nothing of it in the report, the network is gone).
				says := func() k4allv1alpha1.NetworkNodeStatus {
					if what != "the network's interface alone" {
						return k4allv1alpha1.NetworkNodeStatus{}
					}
					return networkNode(lab.network("stor7"), "net-w1")
				}
				s := says()
				switch enacted {
				case "Failing":
					if s.Name != "" && (s.Phase == k4allv1alpha1.NetworkPhaseReady || !strings.Contains(s.Message, "rolling back")) {
						t.Errorf("the network on the node: %+v", s)
					}
				default:
					// The node waits, for the time an apply has.
					if s.Name != "" && (s.Phase != k4allv1alpha1.NetworkPhaseApplying || !strings.Contains(s.Message, "the rest follows once the node's NodeNetworkState reports that port") ||
						lab.upgradeWaits() == "") {
						t.Errorf("the network on the node: %+v; an upgrade: %q", s, lab.upgradeWaits())
					}
					lab.now = lab.now.Add(networkApplyTimeout)
					lab.reconcile()
					if s := says(); lab.lastWrite() != at || (s.Name != "" && (s.Phase != k4allv1alpha1.NetworkPhaseFailed ||
						!strings.Contains(s.Message, "has not reported that port in"))) {
						t.Errorf("after the time an apply has: written again (%v); the network on the node: %+v", lab.lastWrite() != at, s)
					}
					if why := lab.upgradeWaits(); why != "" {
						t.Errorf("after the time an apply has, an upgrade still waits: %s", why)
					}
					// The report that lists the bridge with its own port:
					// the second NNCP.
					lab.reports("net-w1", asReported(t, has, lab.written()))
					lab.reconcile()
					second := lab.written()
					if got := lab.generations("net-w1"); got["net-w1"] != first["net-w1"]+1 || !reflect.DeepEqual(removedBy(second), []string{ifaceKey(nmstateOVSInterface, port)}) {
						t.Errorf("the second NNCP: generation %d, removes %v", got["net-w1"], removedBy(second))
					}
					lab.whole("the second NNCP")
				}
			})
		}
	}
}

// What the NNCP after the first of the two waits for: nmstate applied the
// first, and the node reports the bridge with its own port. A bridge that
// is deleted meanwhile is not waited for.
func TestNetwork_WhatTheSecondNNCPWaitsFor(t *testing.T) {
	const name = "br-lab"
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	bridgeKey := ifaceKey(nmstateOVSBridge, name)
	hit := plainNode(ovsBridgeIface(name, "up"))
	node := planNode{name: "n1", kind: nodeTypeWorker, state: hit, made: []string{bridgeKey}}
	first := planOf(alone, nil, node)
	if !reflect.DeepEqual(first.anchoring, []string{name}) {
		t.Fatalf("the lab: anchoring %v", first.anchoring)
	}
	obj := &unstructured.Unstructured{Object: map[string]interface{}{}}
	_ = unstructured.SetNestedMap(obj.Object, first.desired, "spec", "desiredState")
	stored := &nodeNNCP{obj: obj, state: nncpAvailable, hash: first.hash, anchoring: first.anchoring}
	if got := stored.waitsForOwnPort(first); got != name || stored.followsUp(first) {
		t.Errorf("before the node's report: waits for %q, the next NNCP is due: %v", got, stored.followsUp(first))
	}
	node.made = first.made
	for what, state := range map[string]*networkState{"before the node's report": hit, "with the node's report": asReported(t, hit, first)} {
		node.state = state
		gone := planOf(nil, nil, node)
		if got := stored.waitsForOwnPort(gone); got != "" || len(stored.unsettled(gone)) != 0 || !slices.Contains(removedBy(gone), bridgeKey) {
			t.Errorf("the bridge goes, %s: waits for %q, unsettled %v, removes %v", what, got, stored.unsettled(gone), removedBy(gone))
		}
	}
	// The report does not list the bridge: nothing of it is decided.
	node.state = plainNode()
	away := planOf(alone, nil, node)
	if got := stored.waitsForOwnPort(away); got != name || stored.followsUp(away) || len(away.anchoring) != 0 {
		t.Errorf("a report without the bridge: waits for %q, the next NNCP is due: %v, anchoring %v", got, stored.followsUp(away), away.anchoring)
	}
	// The report lists the bridge with a port list that is null (seen on a
	// node while Open vSwitch had no bridge): the plan is the first NNCP
	// again, and nothing is due.
	listed := ovsBridgeIface(name, "up")
	listed["bridge"] = map[string]interface{}{"port": nil}
	node.state = plainNode(listed)
	again := planOf(alone, nil, node)
	if got := stored.waitsForOwnPort(again); !reflect.DeepEqual(again.anchoring, []string{name}) || got != name || stored.followsUp(again) ||
		!reflect.DeepEqual(bridgePorts(desiredIface(t, again, name, nmstateOVSBridge)), []string{name}) {
		t.Errorf("a report that lists the bridge without ports: anchoring %v, waits for %q, the next NNCP is due: %v", again.anchoring, got,
			stored.followsUp(again))
	}
	// The node reports the bridge with its own port: the next NNCP is due
	// when nmstate applied this one, and not when it failed it, whatever
	// the plan was told.
	node.state = hit
	node.state, node.anchored = asReported(t, hit, first), []string{name}
	whole := planOf(alone, nil, node)
	if len(whole.anchoring) != 0 || !stored.followsUp(whole) || stored.waitsForOwnPort(whole) != "" {
		t.Errorf("the node reports the own port: anchoring %v, the next NNCP is due: %v, waits for %q", whole.anchoring, stored.followsUp(whole),
			stored.waitsForOwnPort(whole))
	}
	stored.state = nncpFailing
	if stored.followsUp(whole) || !reflect.DeepEqual(stored.unsettled(whole), []string{name}) {
		t.Errorf("nmstate failed the first NNCP: the next is due: %v, unsettled %v", stored.followsUp(whole), stored.unsettled(whole))
	}
}

// The phase of a bridge or of a network: Applying while a node is being
// applied, then the worst of its nodes.
func TestNetworkPhaseOf(t *testing.T) {
	const (
		ready, pending, applying = k4allv1alpha1.NetworkPhaseReady, k4allv1alpha1.NetworkPhasePending, k4allv1alpha1.NetworkPhaseApplying
		failed, rolledBack       = k4allv1alpha1.NetworkPhaseFailed, k4allv1alpha1.NetworkPhaseRolledBack
	)
	for _, tc := range []struct {
		nodes []string
		want  string
	}{
		{nil, ready},
		{[]string{ready, k4allv1alpha1.NetworkPhaseSkipped, k4allv1alpha1.NetworkPhaseAdopted}, ready},
		{[]string{ready, pending}, pending},
		{[]string{pending, applying, ready}, applying},
		{[]string{failed, applying}, applying},
		{[]string{rolledBack, applying, pending}, applying},
		{[]string{failed, pending, ready}, failed},
		{[]string{rolledBack, pending}, rolledBack},
		{[]string{rolledBack, failed}, failed},
	} {
		if got := networkPhaseOf(tc.nodes); got != tc.want {
			t.Errorf("nodes %v: %s, want %s", tc.nodes, got, tc.want)
		}
	}
}

// What another bridge changes in the same step is in the same NNCP: a
// second bridge is made by the NNCP that gives the first its own port, and
// the first is written in it as for any other change.
func TestPlan_ASecondBridgeIsMadeWithTheFirstOfTheTwoNNCPs(t *testing.T) {
	const name, second = "br-lab", "br-f1"
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.10/24"))}
	port := networkInterfaceName("stor7")
	with := planOne(t, alone, networks, plainNode())
	hit := withoutOwnPort(t, plainNode(), with, name)
	node := planNode{name: "n1", kind: nodeTypeWorker, state: hit, made: []string{ifaceKey(nmstateOVSBridge, name), ifaceKey(nmstateOVSInterface, port)},
		applied: with.intent}
	p := planOf([]k4allv1alpha1.NetworkBridge{alone[0], testBridge(second, nil)}, networks, node)
	if got := bridgePorts(desiredIface(t, p, second, nmstateOVSBridge)); !reflect.DeepEqual(p.anchoring, []string{name}) || !reflect.DeepEqual(got, []string{second}) ||
		!reflect.DeepEqual(desiredIface(t, p, second, nmstateOVSInterface), ownPortEntry(second)) ||
		!reflect.DeepEqual(bridgePorts(desiredIface(t, p, name, nmstateOVSBridge)), []string{name, port}) || p.writes(port, nmstateOVSInterface) {
		t.Errorf("anchoring %v; the second bridge's ports %v: %v", p.anchoring, got, p.desired["interfaces"])
	}
}

// The words of a node between its two NNCPs name the bridges it waits for,
// one or several: they are on every bridge and network that changes there.
func TestOwnPortWords(t *testing.T) {
	one, two := ownPortWaitMessage("br-lab"), ownPortWaitMessage("br-l2, br-lab")
	if !strings.Contains(one, "nmstate gave the bridge br-lab a port of its own name; the rest follows once the node's NodeNetworkState reports that port") ||
		!strings.Contains(two, "nmstate gave the bridges br-l2, br-lab a port of their own name each; the rest follows once the node's NodeNetworkState reports those ports") {
		t.Errorf("the wait: %q; %q", one, two)
	}
	one, two = ownPortOverdueMessage("br-lab"), ownPortOverdueMessage("br-l2, br-lab")
	if !strings.Contains(one, "gives the bridge br-lab a port of its own name, and the node's NodeNetworkState has not reported that port in 10m0s") ||
		!strings.Contains(two, "gives the bridges br-l2, br-lab a port of their own name each, and the node's NodeNetworkState has not reported those ports in") {
		t.Errorf("after the time an apply has: %q; %q", one, two)
	}
}

// What a lab saw with this version installed over the failed removal of an
// older k4all (the bridge's last port removed in one NNCP, which nmstate
// fails in rounds). While the node reports the bridge without ports, as it
// does inside a round, nothing is written. When it reports the bridge with
// the network's port again, the first of the two NNCPs is written, and the
// removal follows it.
func TestNetwork_TheFailedRemovalOfAnOlderK4all(t *testing.T) {
	const failure = "Verification failure: brlab.interface.ovs-db.external_ids.k4all-made desire NetworkBridge, current null"
	port := networkInterfaceName("stor7")
	portKey := ifaceKey(nmstateOVSInterface, port)
	lab, has := lastPortLab(t)
	if err := lab.c.Delete(context.Background(), lab.network("stor7")); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	lab.reconcile()

	// The stored NNCP as the older k4all wrote it for the same spec: the
	// bridge with no port, the network's interface removed.
	nncp := lab.nncp("net-w1")
	marker := map[string]interface{}{"external_ids": map[string]interface{}{ovsMadeKey: ovsMadeBridge}}
	older := []interface{}{
		map[string]interface{}{"name": labBrlab, "type": nmstateOVSBridge, "state": nmstateUp, "ovs-db": marker,
			"bridge": map[string]interface{}{"options": map[string]interface{}{"stp": false}, "port": nil}},
		map[string]interface{}{"name": port, "type": nmstateOVSInterface, "state": nmstateAbsent},
	}
	if err := unstructured.SetNestedSlice(nncp.Object, older, "spec", "desiredState", "interfaces"); err != nil {
		t.Fatal(err)
	}
	annotations := nncp.GetAnnotations()
	delete(annotations, networkAnchoringAnnotation)
	annotations[networkMadeAnnotation] = `["` + ifaceKey(nmstateOVSBridge, labBrlab) + `","` + portKey + `"]`
	nncp.SetAnnotations(annotations)
	if err := lab.c.Update(context.Background(), nncp); err != nil {
		t.Fatal(err)
	}
	lab.enacts("net-w1", "Failing", failure)

	// Inside a round: the bridge listed without ports, nothing of the
	// network.
	inside := ovsBridgeIface(labBrlab, "up")
	inside["ovs-db"], inside["bridge"] = marker, map[string]interface{}{"options": map[string]interface{}{"stp": false}, "port": nil}
	lab.reports("net-w1", plainNode(inside))
	before := lab.generations("net-w1")
	for i := 0; i < 3; i++ {
		lab.now = lab.now.Add(time.Minute)
		lab.reconcile()
	}
	if got := lab.generations("net-w1"); got["net-w1"] != before["net-w1"] {
		t.Fatalf("an NNCP was written on a report from inside a round: generation %d, then %d: %v", before["net-w1"], got["net-w1"], lab.written().desired)
	}

	// nmstate rolled back: the bridge has the network's port again.
	lab.reports("net-w1", has)
	lab.reconcile()
	first := lab.written()
	if got := lab.generations("net-w1"); got["net-w1"] != before["net-w1"]+1 || lab.nncp("net-w1").GetAnnotations()[networkAnchoringAnnotation] != `["`+labBrlab+`"]` ||
		len(removedBy(first)) != 0 || !reflect.DeepEqual(desiredIface(t, first, labBrlab, nmstateOVSInterface), ownPortEntry(labBrlab)) {
		t.Fatalf("the first NNCP: generation %d, removes %v: %v", got["net-w1"], removedBy(first), first.desired)
	}
	lab.keepsOwnPort("the first NNCP", labBrlab, port)

	lab.enacts("net-w1", "Available", "")
	lab.reports("net-w1", asReported(t, has, first))
	lab.reconcile()
	second := lab.written()
	if got := lab.generations("net-w1"); got["net-w1"] != before["net-w1"]+2 || !reflect.DeepEqual(removedBy(second), []string{portKey}) ||
		!reflect.DeepEqual(bridgePorts(desiredIface(t, second, labBrlab, nmstateOVSBridge)), []string{labBrlab}) {
		t.Fatalf("the second NNCP: generation %d, removes %v: %v", got["net-w1"], removedBy(second), second.desired)
	}
	lab.whole("the second NNCP")
}
