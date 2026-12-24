package controller

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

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

	// Made alone: as before, nmstate gives it the port.
	first := planOne(t, alone, nil, plainNode())
	if ifaces := first.desired["interfaces"].([]interface{}); len(ifaces) != 1 || first.hash != aloneV075 ||
		len(bridgePorts(desiredIface(t, first, name, nmstateOVSBridge))) != 0 {
		t.Errorf("a bridge made alone: hash %s, written %v", first.hash, ifaces)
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
		p := planOf(alone, networks, node(has, with))
		if p.hash != with.hash || len(removedBy(p)) != 0 || len(p.held) != 0 {
			t.Errorf("hash %s, want %s; removed %v, held %v", p.hash, with.hash, removedBy(p), p.held)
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
	t.Run("a port of another network stays, and nothing waits", func(t *testing.T) {
		// The bridge keeps a port either way: one NNCP.
		both := append(slices.Clone(networks), testNetwork("stor9", name, 9, staticAccess("n1", "192.168.79.10/24")))
		two := planOne(t, alone, both, plainNode())
		state := withoutOwnPort(t, plainNode(), two, name)
		n := planNode{name: "n1", kind: nodeTypeWorker, state: state, made: two.made, applied: two.intent}
		p := planOf(alone, both[1:], n)
		if len(removedBy(p)) != 0 || !reflect.DeepEqual(p.held, map[string]string{portKey: name}) {
			t.Errorf("removed %v, held %v", removedBy(p), p.held)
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
	lab.enacts("net-w1", "Available", "")
	lab.reconcile()
	if got := lab.bridge(labBrlab); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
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
	lab.enacts("net-w1", "Available", "")
	lab.reconcile()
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
		// The port that stays is written as the node has it, with its VLAN.
		list, _ := desiredIface(t, p, name, nmstateOVSBridge)["bridge"].(map[string]interface{})["port"].([]interface{})
		if kept, _ := list[1].(map[string]interface{}); kept["vlan"] == nil {
			t.Errorf("%s: the port that stays: %v", what, kept)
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
func TestPlan_AnOwnPortTheBridgesListDoesNotNameYet(t *testing.T) {
	const name = "br-lab"
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.10/24"))}
	port := networkInterfaceName("stor7")
	bare := planOne(t, alone, nil, plainNode())
	for what, controller := range map[string]string{"with no controller": "", "with the bridge as its controller": name} {
		internal := ovsInternal(name, "up", off)
		if controller != "" {
			internal["controller"] = controller
		}
		state := asReported(t, plainNode(), bare)
		state.current["interfaces"] = append(state.current["interfaces"].([]interface{}), internal)
		if len(bridgePorts(state.iface(name, nmstateOVSBridge))) != 0 || state.iface(name, nmstateOVSInterface) == nil {
			t.Fatalf("%s: the node: %v", what, state.current["interfaces"])
		}
		p := planOf(alone, networks, planNode{name: "n1", kind: nodeTypeWorker, state: state, made: bare.made, applied: bare.intent})
		if got := bridgePorts(desiredIface(t, p, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name, port}) || len(removedBy(p)) != 0 ||
			desiredIface(t, p, name, nmstateOVSInterface)["state"] != nmstateUp {
			t.Errorf("%s: the bridge's ports: %v, removed %v", what, got, removedBy(p))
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
// the bridge's failure there, and an upgrade does not wait for it.
func TestNetwork_ANetworkOnABridgeThatCannotBeMadeOnANodeSaysTheFailure(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-w2", false))
	lab.reports("net-w1", plainNode())
	lab.reports("net-w2", plainNode(ethernet("ens91", off, off)))
	b := testBridge(labBrlab, nics("ens91"))
	lab.create(&b)
	vms := testNetwork("vms", labBrlab, 20, nil)
	lab.create(&vms)
	lab.reconcile()
	lab.enacts("net-w2", "Available", "")
	lab.reconcile()
	bridge := lab.bridge(labBrlab)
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
	bridges, networks := &k4allv1alpha1.NetworkBridgeList{}, &k4allv1alpha1.ClusterNetworkList{}
	if err := lab.c.List(context.Background(), bridges); err != nil {
		t.Fatal(err)
	}
	if err := lab.c.List(context.Background(), networks); err != nil {
		t.Fatal(err)
	}
	if why := clusterupgrade.NetworkBusy(networkObjects(bridges.Items, networks.Items)); why != "" {
		t.Errorf("an upgrade waits for a failure: %s", why)
	}
}
