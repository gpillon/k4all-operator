package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// copyOfState is a node's state that shares nothing with state.
func copyOfState(t *testing.T, state *networkState) *networkState {
	t.Helper()
	raw, err := json.Marshal(state.current)
	if err != nil {
		t.Fatal(err)
	}
	out := &networkState{}
	if err := json.Unmarshal(raw, &out.current); err != nil {
		t.Fatal(err)
	}
	return out
}

// withoutPortList is the node of state as one was seen to report it from
// inside a failing apply: the bridge listed with no list of ports (null, or
// not there at all), and none of the internal ports NetworkManager has on
// it. Everything else is as in state.
func withoutPortList(t *testing.T, state *networkState, bridge string, null bool) *networkState {
	t.Helper()
	out := copyOfState(t, state)
	ports := bridgePorts(out.iface(bridge, nmstateOVSBridge))
	reported := out.current["interfaces"].([]interface{})
	list := make([]interface{}, 0, len(reported))
	for _, i := range reported {
		iface := i.(map[string]interface{})
		switch {
		case str(iface, "type") == nmstateOVSInterface && slices.Contains(ports, str(iface, "name")):
			continue
		case str(iface, "type") == nmstateOVSBridge && str(iface, "name") == bridge:
			br := iface["bridge"].(map[string]interface{})
			delete(br, "port")
			if null {
				br["port"] = nil
			}
		}
		list = append(list, iface)
	}
	out.current["interfaces"] = list
	return out
}

// withoutPort is the node of state where a bridge has lost a port: it is
// not in the bridge's list, and the node has no such interface.
func withoutPort(t *testing.T, state *networkState, bridge, port string) *networkState {
	t.Helper()
	out := copyOfState(t, state)
	reported := out.current["interfaces"].([]interface{})
	list := make([]interface{}, 0, len(reported))
	for _, i := range reported {
		iface := i.(map[string]interface{})
		switch {
		case str(iface, "type") == nmstateOVSInterface && str(iface, "name") == port:
			continue
		case str(iface, "type") == nmstateOVSBridge && str(iface, "name") == bridge:
			br := iface["bridge"].(map[string]interface{})
			ports, _ := br["port"].([]interface{})
			br["port"] = slices.DeleteFunc(ports, func(p interface{}) bool { return str(p.(map[string]interface{}), "name") == port })
			if br["port"] == nil {
				br["port"] = []interface{}{}
			}
		}
		list = append(list, iface)
	}
	out.current["interfaces"] = list
	return out
}

// withIface is the node of state with one more interface.
func withIface(t *testing.T, state *networkState, iface map[string]interface{}) *networkState {
	t.Helper()
	out := copyOfState(t, state)
	out.current["interfaces"] = append(out.current["interfaces"].([]interface{}), iface)
	return copyOfState(t, out)
}

// asWritten is a plan's desiredState as the API server stores it.
func asWritten(t *testing.T, p *nodePlan) string {
	t.Helper()
	raw, err := json.Marshal(p.desired)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// A node was seen to report a bridge with no list of ports, and nothing of
// the bridge's networks, from inside a failing apply and for a while after,
// while the bridge had its ports. A change planned on such a report for a
// bridge without a port of its own name is the first of the two NNCPs, and
// that one keeps the ports the node reports: it would name the bridge's own
// port alone, and the network's port would leave the bridge in the NNCP
// that makes the port which holds it. So the ports are then those of the
// intent that nmstate applied last on the node (the NNCP's "applied"
// annotation), and the NNCP is the one a true report gives.
func TestPlan_ABridgeReportedWithoutAPortListKeepsItsLastPorts(t *testing.T) {
	const name = "br-lab"
	port, other := networkInterfaceName("stor7"), networkInterfaceName("stor9")
	bridgeKey, portKey := ifaceKey(nmstateOVSBridge, name), ifaceKey(nmstateOVSInterface, port)
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	stor7 := testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.10/24"))
	with := planOne(t, alone, []k4allv1alpha1.ClusterNetwork{stor7}, plainNode())
	// The node in truth, as an older k4all made it: the bridge, its only
	// port the network's.
	truth := withoutOwnPort(t, plainNode(), with, name)
	mtu := testBridge(name, nil)
	mtu.Spec.MTU = ptr.To(int32(1400))
	type spec struct {
		bridges  []k4allv1alpha1.NetworkBridge
		networks []k4allv1alpha1.ClusterNetwork
	}
	changes := map[string]spec{
		"nothing changes":       {alone, []k4allv1alpha1.ClusterNetwork{stor7}},
		"the bridge's MTU":      {[]k4allv1alpha1.NetworkBridge{mtu}, []k4allv1alpha1.ClusterNetwork{stor7}},
		"the network's VLAN":    {alone, []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 8, staticAccess("n1", "192.168.77.10/24"))}},
		"the network's address": {alone, []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.11/24"))}},
		"a second network":      {alone, []k4allv1alpha1.ClusterNetwork{stor7, testNetwork("stor9", name, 9, staticAccess("n1", "192.168.79.10/24"))}},
		"the network deleted":   {alone, nil},
	}
	node := func(state *networkState) planNode {
		return planNode{name: "n1", kind: nodeTypeWorker, state: state, made: []string{bridgeKey, portKey}, applied: with.intent}
	}
	for what, change := range changes {
		for shape, null := range map[string]bool{"the list of ports null": true, "no list of ports": false} {
			t.Run(what+", "+shape, func(t *testing.T) {
				report := withoutPortList(t, truth, name, null)
				if report.iface(name, nmstateOVSBridge) == nil || report.iface(port, nmstateOVSInterface) != nil ||
					len(bridgePorts(report.iface(name, nmstateOVSBridge))) != 0 {
					t.Fatalf("the report: %v", report.current["interfaces"])
				}
				p := planOf(change.bridges, change.networks, node(report))
				bridge := desiredIface(t, p, name, nmstateOVSBridge)
				if got := bridgePorts(bridge); !reflect.DeepEqual(p.anchoring, []string{name}) || !reflect.DeepEqual(got, []string{name, port}) {
					t.Fatalf("the first NNCP (%v): the bridge's ports: %v", p.anchoring, got)
				}
				// The port is named as it was applied, the tag of its VLAN
				// too, and nothing of it is written: nmstate leaves a port
				// that is there as it is, and gives no address to one it
				// has to make.
				list := bridge["bridge"].(map[string]interface{})["port"].([]interface{})
				if want := map[string]interface{}{"name": port, "vlan": map[string]interface{}{"mode": "access", "tag": int64(7)}}; !reflect.DeepEqual(list[1], want) {
					t.Errorf("the kept port: %v, want %v", list[1], want)
				}
				if !reflect.DeepEqual(desiredIface(t, p, name, nmstateOVSInterface), ownPortEntry(name)) || p.writes(port, nmstateOVSInterface) ||
					p.writes(other, nmstateOVSInterface) || len(removedBy(p)) != 0 || len(p.removing) != 0 {
					t.Errorf("written: %v; removing %v", p.desired["interfaces"], p.removing)
				}
				// It is held on the bridge, and counted as k4all's: the
				// NNCP that follows takes it away when the plan no longer
				// wants it.
				if !reflect.DeepEqual(p.held, map[string]string{portKey: name}) || !slices.Contains(p.made, portKey) {
					t.Errorf("held %v, made %v", p.held, p.made)
				}
				// The NNCP is the one a true report gives.
				want := planOf(change.bridges, change.networks, node(truth))
				if asWritten(t, p) != asWritten(t, want) || p.hash != want.hash || !reflect.DeepEqual(p.held, want.held) || !reflect.DeepEqual(p.made, want.made) {
					t.Errorf("not the NNCP of a true report:\n%s\n%s\nheld %v, %v; made %v, %v", asWritten(t, p), asWritten(t, want), p.held, want.held, p.made, want.made)
				}
			})
		}
	}
}

// What the rule does not reach: a report that lists the bridge with an
// empty list of ports is a report (the bridge has none), nothing is kept
// where nmstate applied nothing, and a port that was applied on another
// bridge is not this bridge's. A port k4all no longer counts as its own is
// kept as one that it made: it applied it.
func TestPlan_ABridgeReportedWithoutAPortList_Edges(t *testing.T) {
	const name = "br-lab"
	port := networkInterfaceName("stor7")
	bridgeKey, portKey := ifaceKey(nmstateOVSBridge, name), ifaceKey(nmstateOVSInterface, port)
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.10/24"))}
	with := planOne(t, alone, networks, plainNode())
	truth := withoutOwnPort(t, plainNode(), with, name)
	mtu := testBridge(name, nil)
	mtu.Spec.MTU = ptr.To(int32(1400))
	changed := []k4allv1alpha1.NetworkBridge{mtu}
	hole := withoutPortList(t, truth, name, true)
	alonePorts := func(t *testing.T, p *nodePlan) {
		t.Helper()
		if got := bridgePorts(desiredIface(t, p, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name}) || len(p.held) != 0 ||
			slices.Contains(p.made, portKey) || !reflect.DeepEqual(p.anchoring, []string{name}) {
			t.Errorf("the bridge's ports: %v; held %v, made %v, anchoring %v", got, p.held, p.made, p.anchoring)
		}
	}
	t.Run("an empty list of ports is a report", func(t *testing.T) {
		empty := withoutPort(t, truth, name, port)
		list, found := empty.iface(name, nmstateOVSBridge)["bridge"].(map[string]interface{})["port"].([]interface{})
		if !found || list == nil || len(list) != 0 {
			t.Fatalf("the report: %v", empty.current["interfaces"])
		}
		// The network is gone from the spec: the plan does not want the
		// port, and it is not named.
		alonePorts(t, planOf(changed, nil, planNode{name: "n1", kind: nodeTypeWorker, state: empty, made: []string{bridgeKey, portKey}, applied: with.intent}))
	})
	t.Run("nothing was applied", func(t *testing.T) {
		alonePorts(t, planOf(changed, nil, planNode{name: "n1", kind: nodeTypeWorker, state: hole, made: []string{bridgeKey}}))
	})
	t.Run("a port applied on another bridge", func(t *testing.T) {
		elsewhere := nodeIntent{Bridges: slices.Clone(with.intent.Bridges), Ports: slices.Clone(with.intent.Ports)}
		elsewhere.Ports[0].Bridge = "br-x"
		alonePorts(t, planOf(changed, nil, planNode{name: "n1", kind: nodeTypeWorker, state: hole, made: []string{bridgeKey}, applied: elsewhere}))
	})
	t.Run("a bridge nmstate applied with its own port", func(t *testing.T) {
		// A bridge of this version: its NNCP names its own port, and the
		// node has it. On a true report a change there is one NNCP; on a
		// report without the list the plan cannot tell, and writes the
		// first of two, which takes nothing from the bridge either.
		healthy := asReported(t, plainNode(), with)
		node := planNode{name: "n1", kind: nodeTypeWorker, state: healthy, made: with.made, applied: with.intent, anchored: []string{name}}
		if p := planOf(changed, networks, node); len(p.anchoring) != 0 || desiredIface(t, p, port, nmstateOVSInterface)["mtu"] != int64(1400) {
			t.Fatalf("on a true report: anchoring %v: %v", p.anchoring, p.desired["interfaces"])
		}
		node.state = withoutPortList(t, healthy, name, false)
		p := planOf(changed, networks, node)
		if got := bridgePorts(desiredIface(t, p, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name, port}) ||
			!reflect.DeepEqual(p.anchoring, []string{name}) || p.writes(port, nmstateOVSInterface) || len(removedBy(p)) != 0 ||
			!reflect.DeepEqual(p.held, map[string]string{portKey: name}) || !slices.Contains(p.made, portKey) {
			t.Errorf("the bridge's ports: %v; anchoring %v, removes %v, held %v, made %v", got, p.anchoring, removedBy(p), p.held, p.made)
		}
	})
	t.Run("a port k4all no longer counts as its own", func(t *testing.T) {
		p := planOf(changed, networks, planNode{name: "n1", kind: nodeTypeWorker, state: hole, made: []string{bridgeKey}, applied: with.intent})
		if got := bridgePorts(desiredIface(t, p, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name, port}) ||
			!slices.Contains(p.made, portKey) || !reflect.DeepEqual(p.held, map[string]string{portKey: name}) {
			t.Errorf("the bridge's ports: %v; made %v, held %v", got, p.made, p.held)
		}
	})
}

// The same for a bridge whose spec had an uplink when nmstate last applied
// it, and has none now: the uplink is kept in the bridge's list with the
// networks' ports, a NIC as the node's and a bond as one k4all made, as on
// a true report.
func TestPlan_ABridgeReportedWithoutAPortListKeepsItsLastUplink(t *testing.T) {
	const name = "br-lab"
	port := networkInterfaceName("stor7")
	portKey := ifaceKey(nmstateOVSInterface, port)
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	networks := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", name, 7, staticAccess("n1", "192.168.77.10/24"))}
	for what, uplink := range map[string]*k4allv1alpha1.BridgeUplink{"a NIC": nics("ens19"), "a bond k4all made": nics("ens19", "ens20")} {
		t.Run(what, func(t *testing.T) {
			with := planOne(t, []k4allv1alpha1.NetworkBridge{testBridge(name, uplink)}, networks, plainNode())
			up := with.intent.bridge(name).Port
			truth := asReported(t, plainNode(), with)
			if got := bridgePorts(truth.iface(name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{up, port}) {
				t.Fatalf("the node: ports %v", got)
			}
			node := func(state *networkState) planNode {
				return planNode{name: "n1", kind: nodeTypeWorker, state: state, made: with.made, applied: with.intent}
			}
			for _, null := range []bool{true, false} {
				p := planOf(alone, networks, node(withoutPortList(t, truth, name, null)))
				if got := bridgePorts(desiredIface(t, p, name, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{name, up, port}) ||
					!reflect.DeepEqual(p.anchoring, []string{name}) || len(removedBy(p)) != 0 {
					t.Fatalf("the first NNCP (%v): the bridge's ports: %v; removes %v", p.anchoring, got, removedBy(p))
				}
				upKey := ifaceKey(truth.uplinkKind(up), up)
				if !reflect.DeepEqual(p.held, map[string]string{portKey: name, upKey: name}) || p.writes(up, truth.uplinkKind(up)) {
					t.Errorf("held %v: %v", p.held, p.desired["interfaces"])
				}
				if bond := ifaceKey(nmstateBond, up); slices.Contains(with.made, bond) != slices.Contains(p.made, bond) {
					t.Errorf("made %v, was %v", p.made, with.made)
				}
				want := planOf(alone, networks, node(truth))
				if asWritten(t, p) != asWritten(t, want) || !reflect.DeepEqual(p.held, want.held) || !reflect.DeepEqual(p.made, want.made) {
					t.Errorf("not the NNCP of a true report:\n%s\n%s\nheld %v, %v; made %v, %v", asWritten(t, p), asWritten(t, want), p.held, want.held, p.made, want.made)
				}
			}
		})
	}
}

// restarts is the operator started anew: nothing the reconciler held is
// left.
func (l *networkLab) restarts() {
	l.r = &NetworkReconciler{Client: l.c, APIReader: l.c, Now: func() time.Time { return l.now }}
}

// madeByNNCP is what the NNCP of the lab's node says k4all made there.
func (l *networkLab) madeByNNCP() []string {
	l.t.Helper()
	var made []string
	if err := json.Unmarshal([]byte(l.nncp("net-w1").GetAnnotations()[networkMadeAnnotation]), &made); err != nil {
		l.t.Fatalf("what the NNCP says k4all made: %v", err)
	}
	return made
}

// stor7Gone tells whether the lab's ClusterNetwork stor7, whose node port
// these tests follow, is there no more.
func (l *networkLab) stor7Gone() bool {
	l.t.Helper()
	err := l.c.Get(context.Background(), types.NamespacedName{Name: "stor7"}, &k4allv1alpha1.ClusterNetwork{})
	if err != nil && !apierrors.IsNotFound(err) {
		l.t.Fatal(err)
	}
	return err != nil
}

// quiet fails the test when the NNCP of the lab's node is written in three
// more looks, a minute apart.
func (l *networkLab) quiet(step string) {
	l.t.Helper()
	generation, at := l.generations("net-w1")["net-w1"], l.lastWrite()
	for i := 0; i < 3; i++ {
		l.now = l.now.Add(time.Minute)
		l.reconcile()
	}
	if got := l.generations("net-w1")["net-w1"]; got != generation || l.lastWrite() != at {
		l.t.Fatalf("%s: the NNCP was written again: generation %d, then %d: %v", step, generation, got, l.written().desired)
	}
}

// Through the reconciler: the spec changes while the node reports the
// bridge with no list of ports, and the bridge has the network's port all
// the same. The first NNCP names the bridge's own port and the network's
// port; the second, once the node reports the bridge as it is, is the
// change.
func TestNetwork_AChangePlannedOnAReportWithoutAPortList(t *testing.T) {
	port, second := networkInterfaceName("stor7"), networkInterfaceName("stor9")
	portKey := ifaceKey(nmstateOVSInterface, port)
	changes := map[string]struct {
		change      func(*networkLab)
		ports       []string
		entry, kind string
		want        string
	}{
		"the bridge's MTU": {func(lab *networkLab) {
			b := lab.bridge(labBrlab)
			b.Spec.MTU = ptr.To(int32(1400))
			lab.update(b)
		}, []string{labBrlab, port}, port, nmstateOVSInterface, `"mtu":1400`},
		"the network's VLAN": {func(lab *networkLab) {
			n := lab.network("stor7")
			n.Spec.VLAN = ptr.To(int32(8))
			lab.update(n)
		}, []string{labBrlab, port}, labBrlab, nmstateOVSBridge, `"tag":8`},
		"the network's address": {func(lab *networkLab) {
			n := lab.network("stor7")
			n.Spec.NodeAccess = staticAccess("net-w1", "192.168.77.11/24")
			lab.update(n)
		}, []string{labBrlab, port}, port, nmstateOVSInterface, `"192.168.77.11"`},
		"a second network": {func(lab *networkLab) {
			n := testNetwork("stor9", labBrlab, 9, staticAccess("net-w1", "192.168.79.10/24"))
			lab.create(&n)
		}, []string{labBrlab, port, second}, second, nmstateOVSInterface, `"192.168.79.10"`},
	}
	for what, c := range changes {
		for shape, null := range map[string]bool{"the list of ports null": true, "no list of ports": false} {
			t.Run(what+", "+shape, func(t *testing.T) {
				lab, has := lastPortLab(t)
				lab.reports("net-w1", withoutPortList(t, has, labBrlab, null))
				lab.quiet("on the report without a list of ports, with no change")
				before := lab.generations("net-w1")["net-w1"]

				c.change(lab)
				lab.now = lab.now.Add(time.Minute)
				lab.reconcile()
				lab.reconcile()
				first := lab.written()
				if got, mark := lab.generations("net-w1")["net-w1"], lab.nncp("net-w1").GetAnnotations()[networkAnchoringAnnotation]; got != before+1 || mark != `["`+labBrlab+`"]` {
					t.Fatalf("the first NNCP: generation %d, then %d; it says %q", before, got, mark)
				}
				lab.keepsOwnPort("the first NNCP", labBrlab, port)
				if !reflect.DeepEqual(desiredIface(t, first, labBrlab, nmstateOVSInterface), ownPortEntry(labBrlab)) || first.writes(port, nmstateOVSInterface) ||
					first.writes(second, nmstateOVSInterface) || !strings.Contains(entryOf(t, first, labBrlab, nmstateOVSBridge), `"tag":7`) ||
					!slices.Contains(lab.madeByNNCP(), portKey) {
					t.Fatalf("the first NNCP (made %v): %v", lab.madeByNNCP(), first.desired)
				}

				// nmstate applies it, and the node reports as before: the
				// second waits.
				lab.enacts("net-w1", "Available", "")
				lab.quiet("before the node reports the bridge's own port")
				lab.keepsOwnPort("before the node reports the bridge's own port", labBrlab, port)

				// The node reports the bridge as it is: it had the
				// network's port all along.
				lab.reports("net-w1", asReported(t, has, first))
				lab.reconcile()
				whole := lab.written()
				if got := lab.generations("net-w1")["net-w1"]; got != before+2 || len(removedBy(whole)) != 0 ||
					!reflect.DeepEqual(bridgePorts(desiredIface(t, whole, labBrlab, nmstateOVSBridge)), c.ports) ||
					!strings.Contains(entryOf(t, whole, c.entry, c.kind), c.want) {
					t.Fatalf("the second NNCP: generation %d, removes %v: %v", got, removedBy(whole), whole.desired)
				}
				lab.whole("the second NNCP")
				lab.reports("net-w1", asReported(t, asReported(t, has, first), whole))
				lab.applies()
				lab.quiet("once the change is applied")
				if b, n := lab.bridge(labBrlab), lab.network("stor7"); b.Status.Phase != k4allv1alpha1.NetworkPhaseReady || n.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
					t.Errorf("once the change is applied: the bridge %s (%s), the network %s (%s)", b.Status.Phase, b.Status.Message, n.Status.Phase, n.Status.Message)
				}
			})
		}
	}
}

// The port that is kept so is really gone from the node, and its network is
// deleted. nmstate makes a port that an Open vSwitch bridge's list names and
// that the node has not: an internal port, with no addresses. It lives for
// the one NNCP: the second removes it. Should nmstate not make it, the
// second has nothing to remove. Either way two NNCPs, and no third; and
// nothing brings the port back later, as what nmstate applied last has no
// such port.
func TestNetwork_AKeptPortThatIsGoneLivesForOneNNCP(t *testing.T) {
	port := networkInterfaceName("stor7")
	portKey := ifaceKey(nmstateOVSInterface, port)
	for what, makes := range map[string]bool{"nmstate makes the port again": true, "nmstate does not make it": false} {
		t.Run(what, func(t *testing.T) {
			lab, has := lastPortLab(t)
			gone := withoutPort(t, has, labBrlab, port)
			lab.reports("net-w1", withoutPortList(t, has, labBrlab, true))
			before := lab.generations("net-w1")["net-w1"]
			if err := lab.c.Delete(context.Background(), lab.network("stor7")); err != nil {
				t.Fatal(err)
			}
			lab.now = lab.now.Add(time.Minute)
			lab.reconcile()
			lab.reconcile()
			first := lab.written()
			if got := lab.generations("net-w1")["net-w1"]; got != before+1 || first.writes(port, nmstateOVSInterface) {
				t.Fatalf("the first NNCP: generation %d, then %d: %v", before, got, first.desired)
			}
			lab.keepsOwnPort("the first NNCP", labBrlab, port)

			// nmstate applies it on the node, which had no such port.
			after := asReported(t, gone, first)
			wantRemoved := []string{portKey}
			if makes {
				after = withIface(t, after, ovsInternal(port, "up", off))
			} else {
				after, wantRemoved = withoutPort(t, after, labBrlab, port), nil
			}
			lab.enacts("net-w1", "Available", "")
			lab.reports("net-w1", after)
			lab.now = lab.now.Add(time.Minute)
			lab.reconcile()
			second := lab.written()
			if got := lab.generations("net-w1")["net-w1"]; got != before+2 || !reflect.DeepEqual(removedBy(second), wantRemoved) ||
				!reflect.DeepEqual(bridgePorts(desiredIface(t, second, labBrlab, nmstateOVSBridge)), []string{labBrlab}) {
				t.Fatalf("the second NNCP: generation %d, removes %v: %v", got, removedBy(second), second.desired)
			}
			lab.whole("the second NNCP")

			settled := asReported(t, after, second)
			lab.reports("net-w1", settled)
			lab.applies()
			lab.quiet("once the port is gone")
			if b := lab.bridge(labBrlab); !lab.stor7Gone() || b.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
				t.Errorf("once the port is gone: the network is still there (%v), or the bridge: %s (%s)", !lab.stor7Gone(), b.Status.Phase, b.Status.Message)
			}

			// The node reports the bridge without a list of ports once
			// more: nothing is written, and the next change does not name
			// the port.
			lab.reports("net-w1", withoutPortList(t, settled, labBrlab, false))
			lab.quiet("on a later report without a list of ports")
			b := lab.bridge(labBrlab)
			b.Spec.MTU = ptr.To(int32(1400))
			lab.update(b)
			lab.now = lab.now.Add(time.Minute)
			lab.reconcile()
			lab.reconcile()
			if got := lab.generations("net-w1")["net-w1"]; got != before+3 {
				t.Fatalf("the NNCP of a later change: generation %d, want %d", got, before+3)
			}
			lab.keepsOwnPort("the NNCP of a later change", labBrlab)
			if slices.Contains(lab.madeByNNCP(), portKey) {
				t.Errorf("the NNCP of a later change counts the port as k4all's: %v", lab.madeByNNCP())
			}
		})
	}
}

// The network is deleted between the two NNCPs, while its port is kept. A
// node between its two NNCPs is not written for a new spec until its report
// comes, or the time an apply has is over: then the first NNCP is written
// once more for the new spec, the port still only named. The second removes
// the port. No NNCP on the way writes the port's interface, so none gives
// it an address; at the end the network is gone, and the node has no
// interface of it.
func TestNetwork_ANetworkDeletedWhileItsPortIsOnlyKept(t *testing.T) {
	port := networkInterfaceName("stor7")
	portKey := ifaceKey(nmstateOVSInterface, port)
	for what, late := range map[string]bool{"the node's report comes in time": false, "it comes after the time an apply has": true} {
		t.Run(what, func(t *testing.T) {
			lab, has := lastPortLab(t)
			lab.reports("net-w1", withoutPortList(t, has, labBrlab, false))
			before := lab.generations("net-w1")["net-w1"]
			b := lab.bridge(labBrlab)
			b.Spec.MTU = ptr.To(int32(1400))
			lab.update(b)
			lab.now = lab.now.Add(time.Minute)
			lab.reconcile()
			lab.reconcile()
			if got := lab.generations("net-w1")["net-w1"]; got != before+1 {
				t.Fatalf("the first NNCP: generation %d, then %d", before, got)
			}
			lab.keepsOwnPort("the first NNCP", labBrlab, port)
			first, written := lab.written(), before+1

			// The network is deleted while nmstate applies that NNCP, and
			// nothing is written; nor once nmstate is done, while the node
			// reports as before.
			if err := lab.c.Delete(context.Background(), lab.network("stor7")); err != nil {
				t.Fatal(err)
			}
			lab.quiet("while nmstate applies the first NNCP")
			lab.enacts("net-w1", "Available", "")
			lab.quiet("before the node reports the bridge's own port")
			if late {
				// The first NNCP of the new spec: the same but for what it
				// says of itself, so nmstate has nothing to apply.
				at, hash := lab.lastWrite(), lab.nncp("net-w1").GetAnnotations()[networkHashAnnotation]
				lab.now = lab.now.Add(networkApplyTimeout)
				lab.reconcile()
				lab.reconcile()
				again, says := lab.written(), lab.nncp("net-w1").GetAnnotations()
				if got := lab.generations("net-w1")["net-w1"]; got != written || lab.lastWrite() == at || says[networkHashAnnotation] == hash ||
					says[networkAnchoringAnnotation] != `["`+labBrlab+`"]` || asWritten(t, again) != asWritten(t, first) || !slices.Contains(lab.madeByNNCP(), portKey) {
					t.Fatalf("the first NNCP of the new spec: generation %d, it says %v: %v", got, says, again.desired)
				}
				lab.quiet("before the node reports the bridge's own port, with the new spec")
			}
			lab.keepsOwnPort("before the node's report", labBrlab, port)

			// The node reports the bridge as it is: it had the port all
			// along, with the network's address.
			after := asReported(t, has, lab.written())
			if after.iface(port, nmstateOVSInterface) == nil || !strings.Contains(asWritten(t, &nodePlan{desired: after.current}), "192.168.77.10") {
				t.Fatalf("the node: %v", after.current["interfaces"])
			}
			lab.reports("net-w1", after)
			lab.now = lab.now.Add(time.Minute)
			lab.reconcile()
			second := lab.written()
			if got := lab.generations("net-w1")["net-w1"]; got != written+1 || !reflect.DeepEqual(removedBy(second), []string{portKey}) ||
				!reflect.DeepEqual(bridgePorts(desiredIface(t, second, labBrlab, nmstateOVSBridge)), []string{labBrlab}) {
				t.Fatalf("the second NNCP: generation %d, removes %v: %v", got, removedBy(second), second.desired)
			}
			lab.whole("the second NNCP")

			settled := asReported(t, after, second)
			if settled.iface(port, nmstateOVSInterface) != nil {
				t.Fatalf("the node still has the port: %v", settled.current["interfaces"])
			}
			lab.reports("net-w1", settled)
			lab.applies()
			lab.quiet("once the port is gone")
			if b := lab.bridge(labBrlab); !lab.stor7Gone() || b.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
				t.Errorf("at the end: the network is still there (%v), or the bridge: %s (%s)", !lab.stor7Gone(), b.Status.Phase, b.Status.Message)
			}
		})
	}
}

// What the first NNCP keeps is read from the node's NNCP (the intent that
// nmstate applied last, which the NNCP carries in an annotation), and the
// NNCP that only gives a bridge its own port does not count as applied: an
// operator that starts anew at any point of the way writes the same.
func TestNetwork_TheKeptPortsOutliveTheOperator(t *testing.T) {
	port := networkInterfaceName("stor7")
	lab, has := lastPortLab(t)
	lab.reports("net-w1", withoutPortList(t, has, labBrlab, true))
	before := lab.generations("net-w1")["net-w1"]
	applied := func() nodeIntent {
		t.Helper()
		var intent nodeIntent
		if err := json.Unmarshal([]byte(lab.nncp("net-w1").GetAnnotations()[networkAppliedAnnotation]), &intent); err != nil {
			t.Fatalf("what the NNCP says nmstate applied: %v", err)
		}
		return intent
	}
	if was := applied(); was.port(port) == nil {
		t.Fatalf("what nmstate applied last: %+v", was)
	}
	b := lab.bridge(labBrlab)
	b.Spec.MTU = ptr.To(int32(1400))
	lab.update(b)
	lab.now = lab.now.Add(time.Minute)
	lab.restarts()
	lab.reconcile()
	lab.restarts()
	lab.reconcile()
	if got := lab.generations("net-w1")["net-w1"]; got != before+1 {
		t.Fatalf("the first NNCP: generation %d, then %d", before, got)
	}
	lab.keepsOwnPort("the first NNCP", labBrlab, port)

	// Between the two: nmstate applied the first, the node reports as
	// before, and the operator starts anew, more than once. The NNCP is as
	// it was, and what nmstate applied last is still the intent before.
	lab.enacts("net-w1", "Available", "")
	for i := 0; i < 3; i++ {
		lab.restarts()
		lab.quiet("between the two NNCPs, after a restart")
	}
	lab.keepsOwnPort("between the two NNCPs, after a restart", labBrlab, port)
	if was := applied(); was.port(port) == nil || was.hash() == lab.nncp("net-w1").GetAnnotations()[networkHashAnnotation] {
		t.Fatalf("between the two NNCPs: what nmstate applied last: %+v", was)
	}

	lab.reports("net-w1", asReported(t, has, lab.written()))
	lab.restarts()
	lab.reconcile()
	whole := lab.written()
	if got := lab.generations("net-w1")["net-w1"]; got != before+2 || len(removedBy(whole)) != 0 ||
		!reflect.DeepEqual(bridgePorts(desiredIface(t, whole, labBrlab, nmstateOVSBridge)), []string{labBrlab, port}) ||
		desiredIface(t, whole, port, nmstateOVSInterface)["mtu"] != int64(1400) {
		t.Fatalf("the second NNCP: generation %d, removes %v: %v", got, removedBy(whole), whole.desired)
	}
	lab.whole("the second NNCP")
	lab.restarts()
	lab.applies()
	if b := lab.bridge(labBrlab); b.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("once the change is applied: %s (%s)", b.Status.Phase, b.Status.Message)
	}
}
