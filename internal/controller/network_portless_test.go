package controller

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/utils/ptr"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The main bridge of these tests: the node had it before k4all managed it, on
// the NIC ens18, and it has the node's address.
const portlessBridge = "ovs-bridge"

// adoptedNode is a node with that bridge.
func adoptedNode(address string) *networkState {
	uplink := ethernet("ens18", off, off)
	uplink["controller"] = portlessBridge
	internal := ovsInternal(portlessBridge, "up", static4(address))
	internal["controller"] = portlessBridge
	return &networkState{current: currentState(
		[]interface{}{uplink, ethernet("ens19", off, off), ethernet("ens20", off, off),
			ovsBridgeIface(portlessBridge, "up", "ens18", portlessBridge), internal},
		[]interface{}{defaultRoute(portlessBridge, "192.0.2.1")},
		[]interface{}{defaultRoute(portlessBridge, "192.0.2.1")},
		map[string]interface{}{"server": []interface{}{"192.0.2.53"}})}
}

// without is the node of state without the interfaces that drop picks.
func without(t *testing.T, state *networkState, drop func(iface map[string]interface{}) bool) *networkState {
	t.Helper()
	out := copyOfState(t, state)
	out.current["interfaces"] = slices.DeleteFunc(out.current["interfaces"].([]interface{}), func(i interface{}) bool {
		return drop(i.(map[string]interface{}))
	})
	return out
}

// portlessShapes are the reports that name no port of the main bridge: those
// seen in a lab for a bridge that had lost its last port, and those that differ
// from them by the list alone.
var portlessShapes = map[string]func(t *testing.T, has *networkState) *networkState{
	"no bridge section": func(t *testing.T, has *networkState) *networkState {
		return withIfaceChanged(t, has, portlessBridge, nmstateOVSBridge, func(iface map[string]interface{}) { delete(iface, "bridge") })
	},
	"no bridge section, and none of its interfaces": func(t *testing.T, has *networkState) *networkState {
		return asSeenInARound(t, has, portlessBridge)
	},
	"the list of ports null": func(t *testing.T, has *networkState) *networkState {
		return withIfaceChanged(t, has, portlessBridge, nmstateOVSBridge, func(iface map[string]interface{}) {
			iface["bridge"] = map[string]interface{}{"port": nil}
		})
	},
	"an empty list of ports": func(t *testing.T, has *networkState) *networkState {
		return withEmptyPortList(t, has, portlessBridge, false)
	},
	"the bridge not listed": func(t *testing.T, has *networkState) *networkState {
		return without(t, has, func(iface map[string]interface{}) bool {
			return str(iface, "name") == portlessBridge && str(iface, "type") == nmstateOVSBridge
		})
	},
}

// A second network on a bridge whose ports the node's report leaves out: the
// plan is marked, and asks what a true report asks, by its hash. (v0.8.1 gave
// an adopted bridge the list [one two], without its uplink.)
func TestPlan_AReportWithoutThePortsOfABridge(t *testing.T) {
	one, two := testNetwork("one", portlessBridge, 7, staticAccess("n1", "10.7.0.1/24")), testNetwork("two", portlessBridge, 8, staticAccess("n1", "10.8.0.1/24"))
	mtu := testBridge(portlessBridge, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})
	mtu.Spec.MTU = ptr.To(int32(1400))
	for name, c := range map[string]struct {
		base   *networkState
		bridge k4allv1alpha1.NetworkBridge
	}{
		"a bridge the node had":     {adoptedNode("192.0.2.10"), testBridge(portlessBridge, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})},
		"the main bridge of k4all":  {plainNode(), testBridge(portlessBridge, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})},
		"the same, with an MTU":     {plainNode(), mtu},
		"a bridge of k4all, a NIC":  {plainNode(), testBridge(portlessBridge, nics("ens19"))},
		"a bridge of k4all, a bond": {plainNode(), testBridge(portlessBridge, nics("ens19", "ens20"))},
	} {
		bridges := []k4allv1alpha1.NetworkBridge{c.bridge}
		first := planOne(t, bridges, []k4allv1alpha1.ClusterNetwork{one}, c.base)
		truth := asReported(t, c.base, first)
		if first.portless != "" {
			t.Fatalf("%s: on a true report: %q", name, first.portless)
		}
		node := func(state *networkState) planNode {
			return planNode{name: "n1", kind: nodeTypeWorker, state: state, made: first.made, applied: first.intent,
				internals: ovsInternals(first.desired)}
		}
		for shape, report := range portlessShapes {
			t.Run(name+", "+shape, func(t *testing.T) {
				for what, networks := range map[string][]k4allv1alpha1.ClusterNetwork{"no change": {one}, "a second network": {one, two}, "the network goes": nil} {
					want := planOf(bridges, networks, node(truth))
					got := planOf(bridges, networks, node(report(t, truth)))
					if want.portless != "" || got.portless != portlessBridge || got.hash != want.hash || got.vip != nil || got.takes || got.gives {
						t.Errorf("%s: %q, hash %s, want %s; %+v", what, got.portless, got.hash, want.hash, got.intent)
					}
					if !reflect.DeepEqual(got.made, want.made) || !reflect.DeepEqual(got.removing, want.removing) {
						t.Errorf("%s: made %v, want %v; removing %v, want %v", what, got.made, want.made, got.removing, want.removing)
					}
				}
			})
		}
	}
}

// What the rule does not reach, and what it does before k4all wrote anything
// for the node.
func TestPlan_WhichBridgesAreNeverWithoutAPort(t *testing.T) {
	one, two := testNetwork("one", portlessBridge, 7, staticAccess("n1", "10.7.0.1/24")), testNetwork("two", portlessBridge, 8, staticAccess("n1", "10.8.0.1/24"))
	both := []k4allv1alpha1.ClusterNetwork{one, two}
	main := []k4allv1alpha1.NetworkBridge{testBridge(portlessBridge, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})}
	listed := func(t *testing.T, p *nodePlan) []string {
		t.Helper()
		return bridgePorts(desiredIface(t, p, portlessBridge, nmstateOVSBridge))
	}

	t.Run("a bridge the node had, before k4all wrote anything there", func(t *testing.T) {
		for shape, report := range portlessShapes {
			p := planOne(t, main, both[:1], report(t, adoptedNode("192.0.2.10")))
			on := p.bridges[portlessBridge]
			if shape == "the bridge not listed" {
				// Nothing says that its interface is of such a bridge: the
				// name is taken, as ever, and nothing is written.
				if p.portless != "" || on.reason != k4allv1alpha1.NetworkReasonNameTaken || p.desired != nil {
					t.Errorf("%s: %q; %+v; %v", shape, p.portless, on, p.desired)
				}
				continue
			}
			if p.portless != portlessBridge || on.phase != k4allv1alpha1.NetworkPhaseAdopted || p.hash != planOne(t, main, both[:1], adoptedNode("192.0.2.10")).hash {
				t.Errorf("%s: %q; %+v", shape, p.portless, on)
			}
		}
	})
	t.Run("a node that has just joined", func(t *testing.T) {
		if p := planOne(t, main, both, adoptedNode("192.0.2.10")); p.portless != "" || !reflect.DeepEqual(listed(t, p), []string{"ens18", portlessBridge, "one", "two"}) {
			t.Errorf("with the bridge: %q, %v", p.portless, listed(t, p))
		}
		if p := planOne(t, main, both, plainNode()); p.portless != "" || !reflect.DeepEqual(listed(t, p), []string{"ens18", portlessBridge, "one", "two"}) ||
			!slices.Contains(p.made, ifaceKey(nmstateOVSBridge, portlessBridge)) {
			t.Errorf("without it: %q, %v, made %v", p.portless, listed(t, p), p.made)
		}
	})
	t.Run("a bridge deleted by hand", func(t *testing.T) {
		// Open vSwitch takes its interfaces away with it, and the NIC is
		// free. The bridge is made as the spec has it, as on a node that
		// never had one: also a bridge k4all did not make.
		on := []k4allv1alpha1.NetworkBridge{testBridge(portlessBridge, nics("ens19"))}
		uplink := ethernet("ens19", off, off)
		uplink["controller"] = portlessBridge
		had := plainNode(ovsBridgeIface(portlessBridge, "up", "ens19", portlessBridge), ovsInternal(portlessBridge, "up", off))
		had.current["interfaces"].([]interface{})[1] = uplink
		for name, base := range map[string]*networkState{"k4all's": plainNode(), "the node's": had} {
			first := planOne(t, on, both[:1], base)
			node := planNode{name: "n1", kind: nodeTypeWorker, state: plainNode(), made: first.made, applied: first.intent}
			p := planOf(on, both, node)
			if p.portless != "" || !reflect.DeepEqual(listed(t, p), []string{"ens19", "one", "two"}) || len(removedBy(p)) != 0 {
				t.Errorf("%s: %q, %v, removes %v", name, p.portless, listed(t, p), removedBy(p))
			}
		}
	})
	t.Run("a bridge of k4all without an uplink", func(t *testing.T) {
		// Its last port went, and Open vSwitch's database has it no more:
		// the change goes on.
		alone := []k4allv1alpha1.NetworkBridge{testBridge(portlessBridge, nil)}
		first := planOne(t, alone, both[:1], plainNode())
		truth := asReported(t, plainNode(), first)
		for shape, report := range portlessShapes {
			for what, applied := range map[string]nodeIntent{"with its last port": first.intent, "with none": {Bridges: first.intent.Bridges}} {
				p := planOf(alone, both, planNode{name: "n1", kind: nodeTypeWorker, state: report(t, truth), made: first.made, applied: applied})
				if p.portless != "" || p.desired == nil {
					t.Errorf("%s, %s: %q, %v", shape, what, p.portless, p.desired)
				}
			}
		}
	})
	t.Run("the main bridge of k4all, which goes", func(t *testing.T) {
		// The addresses go back to an uplink the report does not name.
		first := planOne(t, main, both[:1], plainNode())
		truth := asReported(t, plainNode(), first)
		for shape, report := range portlessShapes {
			node := planNode{name: "n1", kind: nodeTypeWorker, state: report(t, truth), made: first.made, applied: first.intent, internals: ovsInternals(first.desired)}
			p := planOf(nil, nil, node)
			if listed := shape != "the bridge not listed"; (p.portless != "") != listed || len(p.stuck) != 0 {
				t.Errorf("%s: %q, stuck %v", shape, p.portless, p.stuck)
			}
		}
	})
	t.Run("a bridge outside the nodeSelector", func(t *testing.T) {
		out := main[0]
		out.Spec.NodeSelector = hostnameIn("n2")
		if p := planOne(t, []k4allv1alpha1.NetworkBridge{out}, both, asSeenInARound(t, adoptedNode("192.0.2.10"), portlessBridge)); p.portless != "" || p.desired != nil {
			t.Errorf("%q, %v", p.portless, p.desired)
		}
	})
}

// The NNCP of a node whose report leaves out the ports of a bridge stays, also
// when the plan has nothing to say on that report: it remembers what k4all made
// there. Such a node is Done when nmstate applied what the plan asks.
func TestDecideRollout_AnNNCPStaysOnAReportWithoutThePorts(t *testing.T) {
	for hash, want := range map[string]string{"h1": rolloutDone, "h0": rolloutPending} {
		n := rolloutNode{name: "a", kind: nodeTypeWorker, ready: true, wantHash: "h1", nncpHash: hash, nncpState: nncpAvailable, portless: portlessBridge}
		if d := decideRollout([]rolloutNode{n}, ""); len(d.remove) != 0 || d.apply != "" || d.nodes["a"].step != want {
			t.Errorf("an NNCP of %s: %+v", hash, d)
		}
		n.portless = ""
		if d := decideRollout([]rolloutNode{n}, ""); !reflect.DeepEqual(d.remove, []string{"a"}) {
			t.Errorf("an NNCP of %s, on a true report: %+v", hash, d)
		}
	}
}

// portlessLab is a cluster of two nodes with a main bridge that k4all did not
// make, and the network one on it, on both nodes. has is what they report.
type portlessLab struct {
	*networkLab
	has map[string]*networkState
}

const portlessFirst, portlessLast = "net-w1", "net-cp1"

func newPortlessLab(t *testing.T) *portlessLab {
	t.Helper()
	l := &portlessLab{networkLab: newNetworkLab(t, false, labNode(portlessFirst, false), labNode(portlessLast, true)),
		has: map[string]*networkState{portlessFirst: adoptedNode("192.0.2.10"), portlessLast: adoptedNode("192.0.2.11")}}
	b := testBridge(portlessBridge, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})
	l.create(&b)
	one := testNetwork("one", portlessBridge, 7, staticAccess(portlessFirst, "10.7.0.1/24", portlessLast, "10.7.0.2/24"))
	l.create(&one)
	for _, node := range []string{portlessFirst, portlessLast} {
		l.reports(node, l.has[node])
	}
	for _, node := range []string{portlessFirst, portlessLast} {
		l.reconcile()
		l.nodeApplies(node, "one")
	}
	return l
}

// nodeApplies plays nmstate on a node: its NNCP is there, and leaves the bridge
// its uplink next to the networks' ports.
func (l *portlessLab) nodeApplies(node string, networks ...string) {
	l.t.Helper()
	p := l.asks(node)
	if got, want := bridgePorts(desiredIface(l.t, p, portlessBridge, nmstateOVSBridge)), append([]string{"ens18", portlessBridge}, networks...); !reflect.DeepEqual(got, want) {
		l.t.Fatalf("the NNCP of %s gives the bridge %v, want %v", node, got, want)
	}
	l.enacts(node, "Available", "")
	l.has[node] = asReported(l.t, l.has[node], p)
	l.reports(node, l.has[node])
	l.reconcile()
}

// asks is what the NNCP of a node asks for.
func (l *portlessLab) asks(node string) *nodePlan {
	l.t.Helper()
	nncp := l.nncp(node)
	if nncp == nil {
		l.t.Fatalf("%s has no NNCP", node)
	}
	desired := nncp.Object["spec"].(map[string]interface{})["desiredState"].(map[string]interface{})
	return &nodePlan{desired: desired}
}

// second is a network that both nodes get.
func (l *portlessLab) second() {
	l.t.Helper()
	two := testNetwork("two", portlessBridge, 8, staticAccess(portlessFirst, "10.8.0.1/24", portlessLast, "10.8.0.2/24"))
	l.create(&two)
}

// says fails the test unless the network says phase, and phase and reason of
// the node, naming the bridge, and an upgrade waits or not, as holds says.
// Looking again changes nothing.
func (l *portlessLab) says(step, network, node, phase, reason string, holds bool) {
	l.t.Helper()
	l.reconcile()
	n := l.network(network)
	s := networkNode(n, node)
	if n.Status.Phase != phase || s.Phase != phase || s.Reason != reason || !strings.Contains(s.Message, "ports of the bridge "+portlessBridge) ||
		!strings.Contains(n.Status.Message, "node "+node) {
		l.t.Errorf("%s: %s (%s); the node %+v", step, n.Status.Phase, n.Status.Message, s)
	}
	if why := l.upgradeWaits(); holds != (why != "") {
		l.t.Errorf("%s: an upgrade waits: %q, want it to wait: %v", step, why, holds)
	}
	if next := l.reconcile(); next > networkApplyingPoll {
		l.t.Errorf("%s: looked at again in %s", step, next)
	}
	if again := l.network(network); again.ResourceVersion != n.ResourceVersion {
		l.t.Errorf("%s: the status is written again: %+v", step, again.Status)
	}
}

// Through the reconciler, in every shape: a second network on the main bridge
// of a node whose report leaves out the bridge's ports. No NNCP is written
// until a report names them, the network says why, and an upgrade does not wait
// for it for ever.
func TestNetwork_NothingIsWrittenOnAReportWithoutThePortsOfTheMainBridge(t *testing.T) {
	serveCRDs(t, "nmstate.yaml")
	const pending, failed = k4allv1alpha1.NetworkPhasePending, k4allv1alpha1.NetworkPhaseFailed
	for shape, report := range portlessShapes {
		t.Run(shape, func(t *testing.T) {
			l := newPortlessLab(t)
			before := l.generations(portlessFirst, portlessLast)
			l.reports(portlessFirst, report(t, l.has[portlessFirst]))
			l.reconcile()
			// Nothing changed: the node has what it should.
			if b, n := l.bridge(portlessBridge), l.network("one"); b.Status.Phase != k4allv1alpha1.NetworkPhaseReady ||
				!bridgeNode(b, portlessFirst).CarriesNodeAddress || n.Status.Phase != b.Status.Phase || l.upgradeWaits() != "" {
				t.Errorf("with no change: %s, %+v; %s", b.Status.Phase, bridgeNode(b, portlessFirst), n.Status.Phase)
			}

			// No node has the new network yet: nothing to wait for.
			l.second()
			l.says("a second network", "two", portlessFirst, pending, k4allv1alpha1.NetworkReasonWaitsForBridge, false)
			l.untouched("a second network", before)
			if s := networkNode(l.network("two"), portlessLast); s.Phase != pending || s.Reason != k4allv1alpha1.NetworkReasonWaitsForTurn {
				t.Errorf("the node after it: %+v", s)
			}

			// A true report: it goes in, and the uplink stays (nodeApplies).
			l.reports(portlessFirst, l.has[portlessFirst])
			l.reconcile()
			l.nodeApplies(portlessFirst, "one", "two")
			l.nodeApplies(portlessLast, "one", "two")
			if n := l.network("two"); n.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
				t.Errorf("at the end: %s (%s)", n.Status.Phase, n.Status.Message)
			}
		})
	}

	t.Run("when another node has the change", func(t *testing.T) {
		l := newPortlessLab(t)
		l.reports(portlessLast, asSeenInARound(t, l.has[portlessLast], portlessBridge))
		l.second()
		l.reconcile()
		l.nodeApplies(portlessFirst, "one", "two")
		before := l.generations(portlessFirst, portlessLast)
		l.says("in the middle of the rollout", "two", portlessLast, pending, k4allv1alpha1.NetworkReasonWaitsForBridge, true)
		l.now = l.now.Add(networkReportTimeout)
		l.says("ten minutes later", "two", portlessLast, pending, k4allv1alpha1.NetworkReasonWaitsForBridge, true)
		l.now = l.now.Add(time.Minute)
		l.reconcile()
		l.says("and one more", "two", portlessLast, failed, k4allv1alpha1.NetworkReasonTimeout, false)
		l.untouched("all this time", before)

		l.reports(portlessLast, l.has[portlessLast])
		l.reconcile()
		if n := l.network("two"); n.Status.Phase != k4allv1alpha1.NetworkPhaseApplying {
			t.Errorf("on a true report: %s (%s)", n.Status.Phase, n.Status.Message)
		}
		l.nodeApplies(portlessLast, "one", "two")
		if n := l.network("two"); n.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
			t.Errorf("at the end: %s (%s)", n.Status.Phase, n.Status.Message)
		}
	})

	t.Run("while an upgrade changes a node", func(t *testing.T) {
		// The change waits for the upgrade, whatever the report says.
		l := newPortlessLab(t)
		l.switches(portlessLast, `{"id":"0a1b2c3d"}`)
		l.reports(portlessFirst, asSeenInARound(t, l.has[portlessFirst], portlessBridge))
		l.second()
		l.reconcile()
		if s := networkNode(l.network("two"), portlessFirst); s.Phase != pending || s.Reason != k4allv1alpha1.NetworkReasonNodesBusy {
			t.Errorf("the node: %+v", s)
		}
	})
}

// The report loses the ports while nmstate still tries a change of the node
// again: the change is in progress, whatever the report says, the node after it
// is not written, and an upgrade waits. A corrected spec is not written between
// two tries on such a report, nor once nmstate gave up.
func TestNetwork_AReportWithoutThePortsWhileNmstateTriesAgain(t *testing.T) {
	l := newPortlessLabRetrying(t)
	before := l.generations(portlessFirst, portlessLast)
	inWork := func(step string) {
		t.Helper()
		l.reconcile()
		n := l.network("two")
		if s := networkNode(n, portlessFirst); n.Status.Phase != k4allv1alpha1.NetworkPhaseApplying || s.Phase != n.Status.Phase ||
			s.Reason != k4allv1alpha1.NetworkReasonApplying || l.upgradeWaits() == "" {
			t.Errorf("%s: %s; the node %+v; an upgrade waits: %q", step, n.Status.Phase, s, l.upgradeWaits())
		}
		l.untouched(step, before)
	}
	l.retries(portlessFirst, 1)
	inWork("between two tries")
	n := l.network("two")
	n.Spec.VLAN = ptr.To(int32(9))
	l.update(n)
	inWork("the spec is corrected between two tries")
	l.tries(portlessFirst, 1)
	inWork("in the next try")

	l.givesUp(portlessFirst)
	l.says("once nmstate gave up", "two", portlessFirst, k4allv1alpha1.NetworkPhasePending, k4allv1alpha1.NetworkReasonWaitsForBridge, false)
	l.untouched("once nmstate gave up", before)
	l.reports(portlessFirst, l.has[portlessFirst])
	l.reconcile()
	l.nodeApplies(portlessFirst, "one", "two")
}

func newPortlessLabRetrying(t *testing.T) *portlessLab {
	t.Helper()
	serveCRDs(t, "nmstate.yaml")
	l := newPortlessLab(t)
	l.second()
	l.reconcile()
	l.reports(portlessFirst, asSeenInARound(t, l.has[portlessFirst], portlessBridge))
	return l
}

// A network is deleted while the node's report leaves out the bridge's ports,
// and the network's interface with them: it is still on the node, so the
// network stays, and goes once a report has them and nmstate removed it. The
// node's NNCP stays meanwhile: it remembers the interface. The wait does not
// hold an upgrade for ever.
func TestNetwork_ANetworkDeletedOnAReportWithoutThePorts(t *testing.T) {
	serveCRDs(t, "nmstate.yaml")
	for shape, report := range portlessShapes {
		t.Run(shape, func(t *testing.T) {
			l := newPortlessLab(t)
			before := l.generations(portlessFirst)
			l.reports(portlessFirst, report(t, l.has[portlessFirst]))
			l.reconcile()
			if err := l.c.Delete(context.Background(), l.network("one")); err != nil {
				t.Fatal(err)
			}
			l.reconcile()
			l.says("deleted", "one", portlessFirst, k4allv1alpha1.NetworkPhaseApplying, k4allv1alpha1.NetworkReasonRemoving, true)
			l.now = l.now.Add(networkReportTimeout + time.Minute)
			l.reconcile()
			l.says("eleven minutes later", "one", portlessFirst, k4allv1alpha1.NetworkPhaseFailed, k4allv1alpha1.NetworkReasonRemoving, false)
			l.untouched("on such a report", before)

			l.reports(portlessFirst, l.has[portlessFirst])
			l.reconcile()
			if gone := removedBy(l.asks(portlessFirst)); !reflect.DeepEqual(gone, []string{ifaceKey(nmstateOVSInterface, "one")}) {
				t.Errorf("on a true report the NNCP removes %v", gone)
			}
		})
	}
}

// A list that names ports of the main bridge and not its NIC, which the
// bridge's status names: as a list without ports. (v0.8.1 gave the bridge the
// ports of the list, and nmstate would take the NIC off it.) Not for a main
// bridge that has no NIC, or that lost it to another use.
func TestPlan_AReportWithoutTheUplinkOfTheMainBridge(t *testing.T) {
	bridges := []k4allv1alpha1.NetworkBridge{testBridge(portlessBridge, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})}
	one, two := testNetwork("one", portlessBridge, 7, staticAccess("n1", "10.7.0.1/24")), testNetwork("two", portlessBridge, 8, staticAccess("n1", "10.8.0.1/24"))
	first := planOne(t, bridges, []k4allv1alpha1.ClusterNetwork{one}, adoptedNode("192.0.2.10"))
	truth := asReported(t, adoptedNode("192.0.2.10"), first)
	lists := func(ports ...interface{}) *networkState {
		return withIfaceChanged(t, truth, portlessBridge, nmstateOVSBridge, func(iface map[string]interface{}) {
			iface["bridge"] = map[string]interface{}{"port": ports}
		})
	}
	port := func(name string) map[string]interface{} { return map[string]interface{}{"name": name} }
	nic := func(change func(iface map[string]interface{})) *networkState {
		return withIfaceChanged(t, lists(port(portlessBridge), port("one")), "ens18", nmstateEthernet, change)
	}
	elsewhere := lists(port(portlessBridge), port("one"))
	elsewhere.current["routes"].(map[string]interface{})["running"] = []interface{}{defaultRoute("ens20", "192.0.2.1")}
	had := map[string][]string{portlessBridge: {"ens18"}}
	for name, c := range map[string]struct {
		state   *networkState
		uplinks map[string][]string
		waits   bool
		// unknown: no other uplink is seen, and nothing is written either.
		unknown bool
	}{
		"a true report":            {truth, had, false, false},
		"the NIC is left out":      {lists(port(portlessBridge), port("one")), had, true, false},
		"and is a port of nothing": {nic(func(i map[string]interface{}) { delete(i, "controller") }), had, true, false},
		"the bridge had no NIC":    {lists(port("veth0"), port(portlessBridge), port("one")), nil, false, true},
		"it has another NIC now":   {lists(port("ens20"), port(portlessBridge), port("one")), had, false, false},
		"Open vSwitch bonds the NICs": {lists(map[string]interface{}{"name": "bond0", "link-aggregation": map[string]interface{}{
			"mode": "balance-slb", "port": []interface{}{port("ens18"), port("ens20")}}}, port(portlessBridge), port("one")), had, false, false},
		"the NIC is on another bridge":     {nic(func(i map[string]interface{}) { i["controller"] = labBrlab }), had, false, true},
		"the default route goes elsewhere": {elsewhere, had, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			p := planOf(bridges, []k4allv1alpha1.ClusterNetwork{one, two}, planNode{name: "n1", kind: nodeTypeWorker, state: c.state,
				made: first.made, applied: first.intent, uplinks: c.uplinks})
			if (p.portless != "") != c.waits || (p.desired == nil) != c.unknown || (p.missedUplink == "ens18") != c.waits {
				t.Errorf("%q, without %q: %v", p.portless, p.missedUplink, p.desired)
			}
			// The status keeps the NIC: the next look finds it there.
			if on := p.bridges[portlessBridge]; c.waits && (!reflect.DeepEqual(on.uplink, []string{"ens18"}) || !on.carries) {
				t.Errorf("the bridge: %+v", on)
			}
		})
	}
}

// The same through the reconciler, look after look.
func TestNetwork_NothingIsWrittenOnAReportWithoutTheUplinkOfTheMainBridge(t *testing.T) {
	serveCRDs(t, "nmstate.yaml")
	l := newPortlessLab(t)
	before := l.generations(portlessFirst, portlessLast)
	l.reports(portlessFirst, withIfaceChanged(t, l.has[portlessFirst], portlessBridge, nmstateOVSBridge, func(iface map[string]interface{}) {
		iface["bridge"] = map[string]interface{}{"port": []interface{}{map[string]interface{}{"name": portlessBridge}, map[string]interface{}{"name": "one"}}}
	}))
	l.reconcile()
	l.second()
	l.says("a second network", "two", portlessFirst, k4allv1alpha1.NetworkPhasePending, k4allv1alpha1.NetworkReasonWaitsForBridge, false)
	message := func() string { return networkNode(l.network("two"), portlessFirst).Message }
	if says := message(); !strings.Contains(says, "does not name ens18 among the ports") {
		t.Errorf("the message does not name the NIC that is missed: %q", says)
	}
	l.now = l.now.Add(networkReportTimeout + time.Minute)
	l.reconcile()
	l.says("eleven minutes later", "two", portlessFirst, k4allv1alpha1.NetworkPhaseFailed, k4allv1alpha1.NetworkReasonTimeout, false)
	for _, part := range []string{"have not named ens18 among the ports", "If ens18 is still the uplink, put it back", "If the bridge has another uplink now"} {
		if says := message(); !strings.Contains(says, part) {
			t.Errorf("the message does not say %q: %q", part, says)
		}
	}
	l.untouched("on such a report", before)
	l.reports(portlessFirst, l.has[portlessFirst])
	l.reconcile()
	l.nodeApplies(portlessFirst, "one", "two")
}

// A bridge that k4all made really lost its ports on a node: a change of it
// fails, and says the way out. The bridge is deleted on the node, and the
// change makes it again, whole.
func TestNetwork_ABridgeThatLostItsPortsIsMadeAgain(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	lab.reports("net-w1", plainNode())
	b := testBridge(labBrlab, nics("ens19"))
	lab.create(&b)
	stor := testNetwork("stor7", labBrlab, 7, staticAccess("net-w1", "192.168.77.10/24"))
	lab.create(&stor)
	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	lab.reports("net-w1", plainNode(ovsBridgeIface(labBrlab, "up")))
	lab.reconcile()
	before := lab.generations("net-w1")

	changed := lab.bridge(labBrlab)
	changed.Spec.MTU = ptr.To(int32(1400))
	lab.update(changed)
	lab.now = lab.now.Add(networkReportTimeout + time.Minute)
	lab.reconcile()
	if s := bridgeNode(lab.bridge(labBrlab), "net-w1"); s.Phase != k4allv1alpha1.NetworkPhaseFailed || s.Reason != k4allv1alpha1.NetworkReasonTimeout ||
		!strings.Contains(s.Message, "can be deleted on the node instead, and this change makes it again") {
		t.Errorf("the bridge lost its ports: %+v", s)
	}
	lab.untouched("the bridge lost its ports", before)

	lab.reports("net-w1", plainNode())
	lab.reconcile()
	p := lab.written()
	if got := bridgePorts(desiredIface(t, p, labBrlab, nmstateOVSBridge)); !reflect.DeepEqual(got, []string{"ens19", networkInterfaceName("stor7")}) ||
		!p.writes("ens19", nmstateEthernet) || !p.writes(networkInterfaceName("stor7"), nmstateOVSInterface) || len(removedBy(p)) != 0 {
		t.Fatalf("once it is deleted: %v", p.desired)
	}
	lab.reports("net-w1", asReported(t, plainNode(), p))
	lab.applies()
	if got := lab.bridge(labBrlab); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("at the end: %s (%s)", got.Status.Phase, got.Status.Message)
	}
}
