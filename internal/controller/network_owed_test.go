package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
)

// owedLab is a cluster of three control planes, the bootstrap node last in
// the rollout's order, as a lab's: the bridge bru on the NIC ens19 with a
// network that has an interface on the nodes (nu) and one that has none
// (wu), and, when standalone, the bridge brlab without an uplink, with a
// network that has an interface on the nodes (na). Every node has all of
// it, applied by nmstate and reported.
type owedLab struct {
	*networkLab
	nodes []string
	// has is what each node reports.
	has map[string]*networkState
	// generation is the generation of the last node's NNCP when its change
	// had failed (failsOnTheLast).
	generation int64
}

const (
	owedFirst, owedSecond, owedLast = "net-c1", "net-c2", "net-c3"
	owedBridge                      = "bru"
)

func newOwedLab(t *testing.T, standalone bool) *owedLab {
	t.Helper()
	return newOwedLabOf(t, true, standalone)
}

// newOwedLabOf is the lab with the bridge on a NIC and its two networks
// (uplinked), with the bridge without an uplink and its network
// (standalone), or with both.
func newOwedLabOf(t *testing.T, uplinked, standalone bool) *owedLab {
	t.Helper()
	last := labNode(owedLast, true)
	last.Labels["node-role.kubernetes.io/worker"] = ""
	lab := &owedLab{networkLab: newNetworkLab(t, true, labNode(owedFirst, true), labNode(owedSecond, true), last),
		nodes: []string{owedFirst, owedSecond, owedLast}, has: map[string]*networkState{}}
	for _, node := range lab.nodes {
		lab.has[node] = plainNode()
		lab.reports(node, lab.has[node])
	}
	if standalone {
		alone := testBridge(labBrlab, nil)
		lab.create(&alone)
		na := testNetwork("na", labBrlab, 7, staticAccess(owedFirst, "192.168.78.11/24", owedSecond, "192.168.78.12/24", owedLast, "192.168.78.13/24"))
		lab.create(&na)
	}
	if uplinked {
		b := testBridge(owedBridge, nics("ens19"))
		lab.create(&b)
		nu := testNetwork("nu", owedBridge, 7, staticAccess(owedFirst, "192.168.77.11/24", owedSecond, "192.168.77.12/24", owedLast, "192.168.77.13/24"))
		lab.create(&nu)
		wu := testNetwork("wu", owedBridge, 8, nil)
		lab.create(&wu)
	}
	for _, node := range lab.nodes {
		lab.reconcile()
		lab.applied(node)
	}
	lab.reconcile()
	lab.allReady("at rest")
	return lab
}

// writtenOn is the desiredState of a node's NNCP, as a plan.
func (l *owedLab) writtenOn(node string) *nodePlan {
	l.t.Helper()
	nncp := l.nncp(node)
	if nncp == nil {
		l.t.Fatalf("node %s has no NNCP", node)
	}
	desired, _, _ := unstructured.NestedMap(nncp.Object, "spec", "desiredState")
	return &nodePlan{desired: desired}
}

// applied plays nmstate on a node: it applies the node's NNCP as it is, and
// reports the node with it.
func (l *owedLab) applied(node string) {
	l.t.Helper()
	l.enacts(node, "Available", "")
	l.has[node] = asReported(l.t, l.has[node], l.writtenOn(node))
	l.reports(node, l.has[node])
}

// objects are the lab's bridges and networks, by name.
func (l *owedLab) objects() (bridges map[string]*k4allv1alpha1.NetworkBridge, networks map[string]*k4allv1alpha1.ClusterNetwork) {
	l.t.Helper()
	bl, nl := &k4allv1alpha1.NetworkBridgeList{}, &k4allv1alpha1.ClusterNetworkList{}
	if err := l.c.List(context.Background(), bl); err != nil {
		l.t.Fatal(err)
	}
	if err := l.c.List(context.Background(), nl); err != nil {
		l.t.Fatal(err)
	}
	bridges, networks = map[string]*k4allv1alpha1.NetworkBridge{}, map[string]*k4allv1alpha1.ClusterNetwork{}
	for i := range bl.Items {
		bridges[bl.Items[i].Name] = &bl.Items[i]
	}
	for i := range nl.Items {
		networks[nl.Items[i].Name] = &nl.Items[i]
	}
	return bridges, networks
}

// on is what every bridge and network says of a node: "phase/reason", by
// the object's name.
func (l *owedLab) on(node string) map[string]string {
	l.t.Helper()
	out := map[string]string{}
	bridges, networks := l.objects()
	for name, b := range bridges {
		s := bridgeNode(b, node)
		out[name] = s.Phase + "/" + s.Reason
	}
	for name, n := range networks {
		s := networkNode(n, node)
		out[name] = s.Phase + "/" + s.Reason
	}
	return out
}

// allReady fails the test unless every bridge and network is Ready, on
// every node, and an upgrade does not wait.
func (l *owedLab) allReady(step string) {
	l.t.Helper()
	bridges, networks := l.objects()
	for name, b := range bridges {
		if b.Status.Phase != k4allv1alpha1.NetworkPhaseReady || len(b.Status.Nodes) != len(l.nodes) {
			l.t.Fatalf("%s: the bridge %s: %s (%s)", step, name, b.Status.Phase, b.Status.Message)
		}
	}
	for name, n := range networks {
		if n.Status.Phase != k4allv1alpha1.NetworkPhaseReady || len(n.Status.Nodes) != len(l.nodes) {
			l.t.Fatalf("%s: the network %s: %s (%s)", step, name, n.Status.Phase, n.Status.Message)
		}
	}
	if why := l.upgradeWaits(); why != "" {
		l.t.Fatalf("%s: an upgrade waits: %s", step, why)
	}
}

// owes fails the test unless every bridge and network says phase and reason
// of the last node, no object is Ready, and an upgrade waits or not, as
// holds says. The network that has no interface on the nodes waits for its
// bridge there, and says what holds the nodes, or the bridge's failure,
// when that is why. Every bridge says that nothing of it changes there.
func (l *owedLab) owes(step, phase, reason string, holds bool) {
	l.t.Helper()
	l.owesOn(step, owedLast, phase, reason, holds)
}

// owesOn is owes of any node.
func (l *owedLab) owesOn(step, node, phase, reason string, holds bool) {
	l.t.Helper()
	for name, got := range l.on(node) {
		want := phase + "/" + reason
		if name == "wu" && phase != k4allv1alpha1.NetworkPhaseFailed && reason != k4allv1alpha1.NetworkReasonNodesBusy &&
			reason != k4allv1alpha1.NetworkReasonStoppedByFailure {
			want = k4allv1alpha1.NetworkPhasePending + "/" + k4allv1alpha1.NetworkReasonWaitsForBridge
		}
		if got != want {
			l.t.Errorf("%s: %s on %s says %s, want %s", step, name, node, got, want)
		}
	}
	bridges, networks := l.objects()
	for name, b := range bridges {
		if b.Status.Phase == k4allv1alpha1.NetworkPhaseReady {
			l.t.Errorf("%s: the bridge %s says Ready (%s)", step, name, b.Status.Message)
		}
		// (An NNCP that fails as nmstate last applied it says nmstate's
		// words alone: failsAsApplied.)
		if got := bridgeNode(b, node).Message; !strings.HasPrefix(got, owedNote) && reason != k4allv1alpha1.NetworkReasonApplyFailed {
			l.t.Errorf("%s: the bridge %s says of %s: %q", step, name, node, got)
		}
	}
	for name, n := range networks {
		if n.Status.Phase == k4allv1alpha1.NetworkPhaseReady {
			l.t.Errorf("%s: the network %s says Ready (%s)", step, name, n.Status.Message)
		}
	}
	if why := l.upgradeWaits(); holds != (why != "") {
		l.t.Errorf("%s: an upgrade waits: %q, want it to wait: %v", step, why, holds)
	}
}

// madeBy is what a node's NNCP remembers k4all made there.
func (l *owedLab) madeBy(node string) []string {
	l.t.Helper()
	var made []string
	_ = json.Unmarshal([]byte(l.nncp(node).GetAnnotations()[networkMadeAnnotation]), &made)
	return made
}

// mark is the annotation of a node's NNCP that says which bridges it only
// gives a port of their own name, "" when it is whole; inFlight: k4all
// wrote the NNCP and has not seen nmstate apply it.
func (l *owedLab) mark(node string) (anchoring string, inFlight bool) {
	l.t.Helper()
	annotations := l.nncp(node).GetAnnotations()
	_, inFlight = annotations[networkInFlightAnnotation]
	return annotations[networkAnchoringAnnotation], inFlight
}

// failsOnTheLast changes the MTU of the bridge bru, which nmstate applies
// on the first two nodes and fails on the last, and takes the change back:
// what a lab did on three nodes. It returns once the spec is back and the
// operator has looked once. older: the NNCP that failed is of an operator
// before the in-flight mark.
func (l *owedLab) failsOnTheLast(older bool) {
	l.t.Helper()
	const failure = `error reconciling NodeNetworkConfigurationPolicy on node net-c3 at desired state apply: "", failed to execute nmstatectl set`
	b := l.bridge(owedBridge)
	b.Spec.MTU = ptr.To(int32(9000))
	l.update(b)
	for _, node := range []string{owedFirst, owedSecond} {
		l.reconcile()
		l.applied(node)
	}
	l.reconcile()
	l.enacts(owedLast, "Failing", failure)
	l.reconcile()
	if got := l.on(owedLast); got[owedBridge] != k4allv1alpha1.NetworkPhaseFailed+"/"+k4allv1alpha1.NetworkReasonApplyFailed || l.upgradeWaits() != "" {
		l.t.Fatalf("after the failure: the last node %v; an upgrade waits: %q", got, l.upgradeWaits())
	}
	if older {
		nncp := l.nncp(owedLast)
		annotations := nncp.GetAnnotations()
		delete(annotations, networkInFlightAnnotation)
		nncp.SetAnnotations(annotations)
		if err := l.c.Update(context.Background(), nncp); err != nil {
			l.t.Fatal(err)
		}
		l.reconcile()
	}
	l.generation = l.generations(l.nodes...)[owedLast]

	b = l.bridge(owedBridge)
	b.Spec.MTU = nil
	l.update(b)
	l.now = l.now.Add(time.Second)
	l.reconcile()
}

// What a lab saw on three nodes: a change of a bridge fails on the last
// node only, and is taken back. The spec is then what nmstate last applied
// on that node, and its NNCP is still the failed one: it is written again,
// last. From the moment the spec is back until nmstate has applied what
// k4all writes there, no bridge and no network says Ready of that node,
// none is Ready, and an upgrade waits. Before, every one of them said
// Ready of the node at once, and all of them "ready on 3 of 3 nodes" while
// the node's NNCP was written, in two NNCPs when the node has a bridge
// without an uplink, and an upgrade began in that time.
func TestNetwork_ASpecTakenBackAfterAFailureIsNotReadyUntilTheNodeIsWritten(t *testing.T) {
	for name, c := range map[string]struct{ standalone, older bool }{
		"with a bridge without an uplink": {standalone: true},
		"without one":                     {},
		// The change failed under an older operator, and is taken back
		// under this one.
		"the NNCP that failed is of an older operator": {standalone: true, older: true},
	} {
		t.Run(name, func(t *testing.T) {
			standalone := c.standalone
			lab := newOwedLab(t, standalone)
			lab.failsOnTheLast(c.older)

			// The first node is written; the last waits for its turn.
			pending, applying := k4allv1alpha1.NetworkPhasePending, k4allv1alpha1.NetworkPhaseApplying
			lab.owes("once the spec is back", pending, k4allv1alpha1.NetworkReasonWaitsForTurn, true)
			if got := lab.generations(lab.nodes...)[owedLast]; got != lab.generation {
				t.Fatalf("the last node's NNCP was written before its turn (generation %d, then %d)", lab.generation, got)
			}
			if got := lab.on(owedFirst); got[owedBridge] != applying+"/"+k4allv1alpha1.NetworkReasonApplying ||
				got["wu"] != pending+"/"+k4allv1alpha1.NetworkReasonWaitsForBridge {
				t.Errorf("the first node: %v", got)
			}
			lab.applied(owedFirst)
			lab.reconcile()
			lab.owes("while the second node is written", pending, k4allv1alpha1.NetworkReasonWaitsForTurn, true)
			lab.applied(owedSecond)

			// The last node's turn: its NNCP is written, and nmstate works
			// on it. With a bridge without an uplink it is the first of
			// two: the stored NNCP was not applied, so it vouches for no
			// bridge's own port.
			lab.reconcile()
			anchoring, inFlight := lab.mark(owedLast)
			if got := lab.generations(lab.nodes...)[owedLast]; got != lab.generation+1 || !inFlight || standalone != (anchoring == `["`+labBrlab+`"]`) {
				t.Fatalf("the last node's NNCP: generation %d, then %d; anchoring %q, in flight %v", lab.generation, got, anchoring, inFlight)
			}
			lab.owes("as the last node's NNCP is written", applying, k4allv1alpha1.NetworkReasonApplying, true)
			for _, node := range []string{owedFirst, owedSecond} {
				for name, got := range lab.on(node) {
					if got != k4allv1alpha1.NetworkPhaseReady+"/" {
						t.Errorf("as the last node's NNCP is written: %s on %s says %s", name, node, got)
					}
				}
			}
			lab.enacts(owedLast, "Progressing", "")
			lab.reconcile()
			lab.owes("while nmstate applies it", applying, k4allv1alpha1.NetworkReasonApplying, true)

			if standalone {
				// nmstate applied the first of the two, and the node's
				// report is not looked at yet: the second is written.
				lab.applied(owedLast)
				lab.reconcile()
				anchoring, inFlight = lab.mark(owedLast)
				if got := lab.generations(lab.nodes...)[owedLast]; got != lab.generation+2 || anchoring != "" || !inFlight {
					t.Fatalf("the second NNCP: generation %d, then %d; anchoring %q, in flight %v", lab.generation, got, anchoring, inFlight)
				}
				lab.owes("as the second NNCP is written", applying, k4allv1alpha1.NetworkReasonApplying, true)
				lab.enacts(owedLast, "Progressing", "")
				lab.reconcile()
				lab.owes("while nmstate applies the second NNCP", applying, k4allv1alpha1.NetworkReasonApplying, true)
			}

			lab.applied(owedLast)
			lab.reconcile()
			lab.allReady("once nmstate applied the last node's NNCP")
			if _, inFlight = lab.mark(owedLast); inFlight {
				t.Error("the NNCP nmstate applied still says it is in flight")
			}
			before := lab.generations(lab.nodes...)
			lab.now = lab.now.Add(time.Hour)
			lab.reconcile()
			lab.untouched("an hour later", before)
			lab.allReady("an hour later")
		})
	}
}

// The same node between its two NNCPs, when something else begins to change
// nodes in that moment (here a CNI switch; an upgrade that got past the
// guard is the same to the rollout): the second NNCP waits for it, as any
// write does, and the node says so on every bridge and network, Pending
// with the reason NodesBusy, not Ready. An upgrade does not wait for that
// (it would wait for ever, as the rollout waits for it). The second NNCP
// follows once the nodes are free.
func TestNetwork_TheSecondOfTwoNNCPsWaitsWhileNodesAreBusy(t *testing.T) {
	lab := newOwedLab(t, true)
	lab.failsOnTheLast(false)
	lab.applied(owedFirst)
	lab.reconcile()
	lab.applied(owedSecond)
	lab.reconcile()
	lab.applied(owedLast)
	lab.switches(owedFirst, `{"id":"0a1b2c3d","from":"calico","step":"Pending","bootID":""}`)
	lab.reconcile()
	if anchoring, _ := lab.mark(owedLast); anchoring == "" || lab.generations(lab.nodes...)[owedLast] != lab.generation+1 {
		t.Fatalf("the second NNCP was written while a CNI switch is in work (anchoring %q)", anchoring)
	}
	lab.owes("between the two NNCPs, with the nodes busy", k4allv1alpha1.NetworkPhasePending, k4allv1alpha1.NetworkReasonNodesBusy, false)
	if b := lab.bridge(labBrlab); !strings.Contains(bridgeNode(b, owedLast).Message, "a CNI switch is in work") {
		t.Errorf("the bridge on the node: %+v", bridgeNode(b, owedLast))
	}

	lab.switches(owedFirst, "")
	lab.reconcile()
	if anchoring, _ := lab.mark(owedLast); anchoring != "" || lab.generations(lab.nodes...)[owedLast] != lab.generation+2 {
		t.Fatalf("the second NNCP was not written once the nodes are free (anchoring %q)", anchoring)
	}
	lab.owes("as the second NNCP is written", k4allv1alpha1.NetworkPhaseApplying, k4allv1alpha1.NetworkReasonApplying, true)
	lab.applied(owedLast)
	lab.reconcile()
	lab.allReady("once nmstate applied the second NNCP")
}

// What nmstate does by itself is not owed by k4all: it runs a node's NNCP
// again when its handler starts, as after the reboot of an upgrade's hop,
// and that NNCP asks for what the node has. The bridges and the networks
// stay Ready of the node, also while the node is not ready, and an upgrade
// does not wait: it would wait for its own reboots.
func TestNetwork_AnNNCPThatNmstateRunsAgainByItselfChangesNoStatus(t *testing.T) {
	lab := newOwedLab(t, true)
	before := lab.generations(lab.nodes...)
	if _, inFlight := lab.mark(owedSecond); inFlight {
		t.Fatal("an NNCP nmstate applied says it is in flight")
	}
	for step, ready := range map[string]bool{"while the node is away": false, "while the node is back": true} {
		lab.setReady(owedSecond, ready)
		lab.enacts(owedSecond, "Progressing", "")
		lab.now = lab.now.Add(time.Minute)
		lab.reconcile()
		for name, got := range lab.on(owedSecond) {
			if got != k4allv1alpha1.NetworkPhaseReady+"/" {
				t.Errorf("%s: %s says %s of the node", step, name, got)
			}
		}
		lab.untouched(step, before)
	}
	lab.setReady(owedSecond, true)
	lab.applied(owedSecond)
	lab.reconcile()
	lab.allReady("once nmstate is done")
}

// The same after a removal that is over. The NNCP that took an interface
// away still remembers it, and nmstate runs that NNCP again by itself after
// a reboot: k4all wrote nothing, nothing is being removed, and the network
// that lost its interface on the nodes stays Ready.
func TestNetwork_AnNNCPThatNmstateRunsAgainAfterARemovalChangesNoStatus(t *testing.T) {
	lab := newOwedLab(t, false)
	n := lab.network("nu")
	n.Spec.NodeAccess = nil
	lab.update(n)
	lab.removes()
	lab.allReady("once the interface is gone")
	if !slices.Contains(lab.madeBy(owedSecond), ifaceKey(nmstateOVSInterface, networkInterfaceName("nu"))) {
		t.Fatalf("the NNCP that removed the interface no longer remembers it (%v): the test proves nothing", lab.madeBy(owedSecond))
	}
	before := lab.generations(lab.nodes...)
	lab.enacts(owedSecond, "Progressing", "")
	lab.now = lab.now.Add(time.Minute)
	lab.reconcile()
	for name, got := range lab.on(owedSecond) {
		if got != k4allv1alpha1.NetworkPhaseReady+"/" {
			t.Errorf("while nmstate runs the NNCP again: %s says %s of the node", name, got)
		}
	}
	if why := lab.upgradeWaits(); why != "" {
		t.Errorf("while nmstate runs the NNCP again: an upgrade waits: %s", why)
	}
	if got := lab.generations(lab.nodes...); !reflect.DeepEqual(got, before) {
		t.Errorf("an NNCP was written while nmstate runs one again: generations %v, then %v", before, got)
	}
}

// A piece that is new says the node's step, and what does not change on the
// node stays Ready there: a bridge and its networks do not say Applying
// because another bridge's change, or a network's, is rolled out. An
// upgrade waits through the object that changes.
func TestNetwork_WhatDoesNotChangeOnANodeStaysReadyWhileAnotherPieceIsNew(t *testing.T) {
	ready := k4allv1alpha1.NetworkPhaseReady + "/"
	for name, c := range map[string]struct {
		change func(lab *owedLab)
		// changed is the object whose piece is new on the nodes; same, one
		// on the same bridge that does not change.
		changed, same string
	}{
		"a bridge's MTU": {changed: owedBridge, same: labBrlab, change: func(lab *owedLab) {
			b := lab.bridge(owedBridge)
			b.Spec.MTU = ptr.To(int32(9000))
			lab.update(b)
		}},
		// Only a network interface is new: its bridge stays Ready too.
		"a network's VLAN": {changed: "nu", same: owedBridge, change: func(lab *owedLab) {
			n := lab.network("nu")
			n.Spec.VLAN = ptr.To(int32(9))
			lab.update(n)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			lab := newOwedLab(t, true)
			c.change(lab)
			lab.reconcile()
			got := lab.on(owedFirst)
			if got[c.changed] != k4allv1alpha1.NetworkPhaseApplying+"/"+k4allv1alpha1.NetworkReasonApplying ||
				got[labBrlab] != ready || got["na"] != ready || got[c.same] != ready || lab.upgradeWaits() == "" {
				t.Errorf("the first node: %v; an upgrade waits: %q", got, lab.upgradeWaits())
			}
			if _, inFlight := lab.mark(owedFirst); !inFlight {
				t.Error("the NNCP k4all wrote does not say it is in flight")
			}
			if got := lab.on(owedLast); got[labBrlab] != ready || got[c.same] != ready ||
				got[c.changed] != k4allv1alpha1.NetworkPhasePending+"/"+k4allv1alpha1.NetworkReasonWaitsForTurn {
				t.Errorf("the last node: %v", got)
			}
		})
	}
}

// An NNCP of an operator before the in-flight mark has none, and is read
// as before: one that nmstate applied is at rest, and k4all writes nothing
// on it, not even the mark.
func TestNetwork_AnNNCPOfAnOlderOperatorHasNoInFlightMark(t *testing.T) {
	lab := newOwedLab(t, false)
	for _, node := range lab.nodes {
		nncp := lab.nncp(node)
		annotations := nncp.GetAnnotations()
		delete(annotations, networkInFlightAnnotation)
		nncp.SetAnnotations(annotations)
		if err := lab.c.Update(context.Background(), nncp); err != nil {
			t.Fatal(err)
		}
	}
	versions := map[string]string{}
	for _, node := range lab.nodes {
		versions[node] = lab.nncp(node).GetResourceVersion()
	}
	lab.r = &NetworkReconciler{Client: lab.c, APIReader: lab.c, Now: func() time.Time { return lab.now }}
	lab.now = lab.now.Add(time.Hour)
	lab.reconcile()
	lab.allReady("with NNCPs of an older operator")
	for _, node := range lab.nodes {
		if got := lab.nncp(node).GetResourceVersion(); got != versions[node] {
			t.Errorf("the NNCP of %s was written (resourceVersion %s, then %s)", node, versions[node], got)
		}
	}
}

// A node that is away when a change comes has its NNCP parked; the change
// is taken back while it is away. The spec is what the node has, and its
// NNCP is still to be written: every bridge and network says so of the
// node, an upgrade waits for the node as for any that the rollout passed
// by, and once it is back its NNCP is written and applied.
func TestNetwork_AParkedNNCPIsNotReadyUntilItIsWritten(t *testing.T) {
	lab := newOwedLab(t, false)
	lab.setReady(owedLast, false)
	b := lab.bridge(owedBridge)
	b.Spec.MTU = ptr.To(int32(9000))
	lab.update(b)
	for _, node := range []string{owedFirst, owedSecond} {
		lab.reconcile()
		lab.applied(node)
	}
	lab.reconcile()
	if selector, _, _ := unstructured.NestedStringMap(lab.nncp(owedLast).Object, "spec", "nodeSelector"); selector[networkParkedKey] == "" {
		t.Fatalf("the NNCP of the node that is away is not parked: %v", selector)
	}
	b = lab.bridge(owedBridge)
	b.Spec.MTU = nil
	lab.update(b)
	for _, node := range []string{owedFirst, owedSecond} {
		lab.reconcile()
		lab.applied(node)
	}
	lab.reconcile()
	lab.owes("while the node is away", k4allv1alpha1.NetworkPhasePending, k4allv1alpha1.NetworkReasonNotReady, true)

	lab.setReady(owedLast, true)
	lab.reconcile()
	if selector, _, _ := unstructured.NestedStringMap(lab.nncp(owedLast).Object, "spec", "nodeSelector"); selector[networkParkedKey] != "" {
		t.Fatalf("the NNCP of the node that is back is still parked: %v", selector)
	}
	lab.owes("as the node's NNCP is written", k4allv1alpha1.NetworkPhaseApplying, k4allv1alpha1.NetworkReasonApplying, true)
	lab.applied(owedLast)
	lab.reconcile()
	lab.allReady("once nmstate applied it")
}

// An NNCP that is to be written again as it is (it removes a port the plan
// keeps: one of k4all before v0.8.0) and cannot be written now, because
// something else changes nodes: the bridge says so, Pending with the reason
// NodesBusy, and not Ready; an upgrade does not wait for that. Once the
// nodes are free it is written, in two NNCPs, and the bridge is Ready when
// nmstate applied the second.
func TestNetwork_AnNNCPToBeWrittenAgainIsNotReadyWhileItWaits(t *testing.T) {
	lab := ownPortLab(t)
	lab.olderNNCP()
	lab.enacts("net-w1", "Available", "")
	lab.switches("net-w1", `{"id":"0a1b2c3d","from":"calico","step":"Pending","bootID":""}`)
	before := lab.generations("net-w1")["net-w1"]
	lab.reconcile()
	if got := lab.generations("net-w1")["net-w1"]; got != before {
		t.Fatalf("the NNCP was written while a CNI switch is in work (generation %d, then %d)", before, got)
	}
	got := lab.bridge(labBrlab)
	if s := bridgeNode(got, "net-w1"); s.Phase != k4allv1alpha1.NetworkPhasePending || s.Reason != k4allv1alpha1.NetworkReasonNodesBusy ||
		got.Status.Phase != k4allv1alpha1.NetworkPhasePending || lab.upgradeWaits() != "" {
		t.Fatalf("while a CNI switch is in work: the bridge %s, %+v; an upgrade waits: %q", got.Status.Phase, s, lab.upgradeWaits())
	}
	lab.switches("net-w1", "")
	lab.reconcile()
	if got := lab.bridge(labBrlab); got.Status.Phase != k4allv1alpha1.NetworkPhaseApplying || lab.upgradeWaits() == "" {
		t.Fatalf("as it is written: %s (%s); an upgrade waits: %q", got.Status.Phase, got.Status.Message, lab.upgradeWaits())
	}
	lab.applies()
	lab.applies()
	if got := lab.bridge(labBrlab); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady || lab.upgradeWaits() != "" {
		t.Fatalf("once nmstate applied it: %s (%s)", got.Status.Phase, got.Status.Message)
	}
}

// The uplink of a bridge and the last network interface on it are taken
// away in one change. k4all up to v0.8.0 wrote one NNCP for it, with the
// bridge's list of ports null: nmstate said Available and left the NIC in
// the bridge, and the bridge said Ready. A bridge without an uplink is
// written with its own port named, so its list is never null: the first
// NNCP gives the bridge that port and keeps the NIC and the interface, the
// second names the own port alone, which takes the NIC out of the bridge,
// and removes the interface. Nothing says Ready, and an upgrade waits,
// until nmstate applied the second.
func TestNetwork_TheUplinkAndTheLastPortAreTakenAwayTogether(t *testing.T) {
	port := networkInterfaceName("stor7")
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	has := plainNode()
	lab.reports("net-w1", has)
	b := testBridge(labBrlab, nics("ens19"))
	lab.create(&b)
	stor := testNetwork("stor7", labBrlab, 7, staticAccess("net-w1", "192.168.77.10/24"))
	lab.create(&stor)
	lab.reconcile()
	has = asReported(t, has, lab.written())
	lab.reports("net-w1", has)
	lab.applies()
	if got := lab.bridge(labBrlab); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady ||
		!reflect.DeepEqual(bridgePorts(has.iface(labBrlab, nmstateOVSBridge)), []string{"ens19", port}) {
		t.Fatalf("the bridge on its NIC: %s (%s); the node %v", got.Status.Phase, got.Status.Message, bridgePorts(has.iface(labBrlab, nmstateOVSBridge)))
	}
	before := lab.generations("net-w1")["net-w1"]

	bridge := lab.bridge(labBrlab)
	bridge.Spec.Uplink = nil
	lab.update(bridge)
	network := lab.network("stor7")
	network.Spec.NodeAccess = nil
	lab.update(network)
	lab.reconcile()
	lab.reconcile()
	first := lab.written()
	if got, mark := lab.generations("net-w1")["net-w1"], lab.nncp("net-w1").GetAnnotations()[networkAnchoringAnnotation]; got != before+1 || mark != `["`+labBrlab+`"]` {
		t.Fatalf("the first NNCP: generation %d, then %d; it says %q", before, got, mark)
	}
	lab.keepsOwnPort("the first NNCP", labBrlab, "ens19", port)
	notReady := func(step string) {
		t.Helper()
		if b, n := lab.bridge(labBrlab), lab.network("stor7"); b.Status.Phase == k4allv1alpha1.NetworkPhaseReady ||
			n.Status.Phase == k4allv1alpha1.NetworkPhaseReady || lab.upgradeWaits() == "" {
			t.Errorf("%s: the bridge %s, the network %s; an upgrade waits: %q", step, b.Status.Phase, n.Status.Phase, lab.upgradeWaits())
		}
	}
	notReady("the first NNCP written")

	lab.enacts("net-w1", "Available", "")
	has = asReported(t, has, first)
	lab.reports("net-w1", has)
	lab.reconcile()
	whole := lab.written()
	lab.whole("the second NNCP")
	raw, _ := json.Marshal(desiredIface(t, whole, labBrlab, nmstateOVSBridge))
	if got := lab.generations("net-w1")["net-w1"]; got != before+2 || !strings.Contains(string(raw), `"port":[{"name":"`+labBrlab+`"}]`) ||
		!reflect.DeepEqual(removedBy(whole), []string{ifaceKey(nmstateOVSInterface, port)}) {
		t.Fatalf("the second NNCP: generation %d, removes %v: %s; %v", got, removedBy(whole), raw, whole.desired["interfaces"])
	}
	notReady("the second NNCP written")

	has = asReported(t, has, whole)
	lab.reports("net-w1", has)
	lab.applies()
	if b, n := lab.bridge(labBrlab), lab.network("stor7"); b.Status.Phase != k4allv1alpha1.NetworkPhaseReady || len(bridgeNode(b, "net-w1").Uplink) != 0 ||
		n.Status.Phase != k4allv1alpha1.NetworkPhaseReady || lab.upgradeWaits() != "" ||
		!reflect.DeepEqual(bridgePorts(has.iface(labBrlab, nmstateOVSBridge)), []string{labBrlab}) || has.iface(port, nmstateOVSInterface) != nil {
		t.Errorf("at the end: the bridge %s (%+v), the network %s; the node's bridge has %v", b.Status.Phase, bridgeNode(b, "net-w1"), n.Status.Phase,
			bridgePorts(has.iface(labBrlab, nmstateOVSBridge)))
	}
	lab.quiet("at the end")
}

// What v0.8.0 left of the same change: its one NNCP, with the list of ports
// null, is applied and stored, and the node's bridge still has the NIC.
// Nothing is written for it by itself (an install changes no node's
// network), and the bridge says Ready until then, as under v0.8.0. The
// next change of the bridge frees the NIC: the first NNCP names the own
// port and the NIC, as the node has it; the second the own port alone.
func TestNetwork_ANICThatV080LeftInABridgeGoesWithTheNextChange(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	has := plainNode()
	lab.reports("net-w1", has)
	b := testBridge(labBrlab, nics("ens19"))
	lab.create(&b)
	lab.reconcile()
	has = asReported(t, has, lab.written())
	lab.reports("net-w1", has)
	lab.applies()
	bridge := lab.bridge(labBrlab)
	bridge.Spec.Uplink = nil
	lab.update(bridge)
	lab.reconcile()
	lab.reconcile()

	// The stored NNCP as v0.8.0 wrote it for that spec, applied; the node
	// as nmstate left it.
	nncp := lab.nncp("net-w1")
	marker := map[string]interface{}{"external_ids": map[string]interface{}{ovsMadeKey: ovsMadeBridge}}
	older := []interface{}{map[string]interface{}{"name": labBrlab, "type": nmstateOVSBridge, "state": nmstateUp, "ovs-db": marker,
		"bridge": map[string]interface{}{"options": map[string]interface{}{"stp": false}, "port": nil}}}
	if err := unstructured.SetNestedSlice(nncp.Object, older, "spec", "desiredState", "interfaces"); err != nil {
		t.Fatal(err)
	}
	annotations := nncp.GetAnnotations()
	delete(annotations, networkAnchoringAnnotation)
	delete(annotations, networkInFlightAnnotation)
	nncp.SetAnnotations(annotations)
	if err := lab.c.Update(context.Background(), nncp); err != nil {
		t.Fatal(err)
	}
	lab.enacts("net-w1", "Available", "")
	lab.restarts()
	lab.quiet("with v0.8.0's NNCP applied")
	if got := lab.bridge(labBrlab); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady ||
		!reflect.DeepEqual(bridgePorts(has.iface(labBrlab, nmstateOVSBridge)), []string{"ens19"}) {
		t.Fatalf("with v0.8.0's NNCP applied: %s (%s); the node's bridge has %v", got.Status.Phase, got.Status.Message,
			bridgePorts(has.iface(labBrlab, nmstateOVSBridge)))
	}

	bridge = lab.bridge(labBrlab)
	bridge.Spec.MTU = ptr.To(int32(1400))
	lab.update(bridge)
	lab.reconcile()
	lab.keepsOwnPort("the first NNCP", labBrlab, "ens19")
	if mark := lab.nncp("net-w1").GetAnnotations()[networkAnchoringAnnotation]; mark != `["`+labBrlab+`"]` {
		t.Fatalf("the first NNCP says %q", mark)
	}
	lab.enacts("net-w1", "Available", "")
	has = asReported(t, has, lab.written())
	lab.reports("net-w1", has)
	lab.reconcile()
	lab.whole("the second NNCP")
	lab.keepsOwnPort("the second NNCP", labBrlab)
	has = asReported(t, has, lab.written())
	lab.reports("net-w1", has)
	lab.applies()
	if got := lab.bridge(labBrlab); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady ||
		!reflect.DeepEqual(bridgePorts(has.iface(labBrlab, nmstateOVSBridge)), []string{labBrlab}) {
		t.Errorf("at the end: %s (%s); the node's bridge has %v", got.Status.Phase, got.Status.Message, bridgePorts(has.iface(labBrlab, nmstateOVSBridge)))
	}
}

// A node that is owed its NNCP, and whose NNCP then fails: nmstate does not
// answer for it, or fails it. Every bridge and network says the failure of
// the node, with its reason, and not Ready; and a failure that stays holds
// no upgrade, an hour later as at once. When nmstate applies it at last,
// all of it is Ready.
func TestNetwork_AnOwedNodeWhoseNNCPFailsSaysTheFailure(t *testing.T) {
	const failure = `error reconciling NodeNetworkConfigurationPolicy on node net-c3 at desired state apply: "", failed to execute nmstatectl set`
	lab := newOwedLab(t, false)
	lab.failsOnTheLast(false)
	lab.applied(owedFirst)
	lab.reconcile()
	lab.applied(owedSecond)
	lab.reconcile()
	lab.enacts(owedLast, "Progressing", "")
	lab.now = lab.now.Add(networkApplyTimeout - time.Minute)
	lab.reconcile()
	lab.owes("while nmstate works on the node", k4allv1alpha1.NetworkPhaseApplying, k4allv1alpha1.NetworkReasonApplying, true)

	before := lab.generations(lab.nodes...)
	lab.now = lab.now.Add(2 * time.Minute)
	lab.reconcile()
	lab.owes("nmstate has not answered in time", k4allv1alpha1.NetworkPhaseFailed, k4allv1alpha1.NetworkReasonTimeout, false)
	lab.enacts(owedLast, "Failing", failure)
	for _, step := range []string{"nmstate failed the NNCP", "an hour later"} {
		lab.reconcile()
		lab.owes(step, k4allv1alpha1.NetworkPhaseFailed, k4allv1alpha1.NetworkReasonApplyFailed, false)
		if b := lab.bridge(owedBridge); !strings.Contains(bridgeNode(b, owedLast).Message, "nmstatectl set") {
			t.Errorf("%s: the bridge says of the node: %q", step, bridgeNode(b, owedLast).Message)
		}
		lab.now = lab.now.Add(time.Hour)
	}
	lab.untouched("while the failure stands", before)
	if _, inFlight := lab.mark(owedLast); !inFlight {
		t.Error("the NNCP that failed no longer says it is in flight")
	}

	lab.applied(owedLast)
	lab.reconcile()
	lab.allReady("once nmstate applied it")
}

// Two faults. A change is applied on the first node and fails on the
// second; it is taken back, and the write that takes it back fails on the
// first node, for good. The second node is owed its NNCP (the failed one,
// of the spec that was taken back) and waits behind the first for as long
// as that failure stands. A bridge and a network that nobody changed have
// no failed node of their own: they say the failure of the second node,
// with the node the rollout stopped at, and are Failed, not Pending. A
// failure that stays holds no upgrade. Once the first node is repaired the
// second is written, and all of it is Ready.
func TestNetwork_AnOwedNodeBehindAnotherNodesFailureHoldsNoUpgrade(t *testing.T) {
	const failure = `error reconciling NodeNetworkConfigurationPolicy at desired state apply: "", failed to execute nmstatectl set`
	failed, stopped := k4allv1alpha1.NetworkPhaseFailed, k4allv1alpha1.NetworkReasonStoppedByFailure
	lab := newOwedLab(t, true)
	b := lab.bridge(owedBridge)
	b.Spec.MTU = ptr.To(int32(9000))
	lab.update(b)
	lab.reconcile()
	lab.applied(owedFirst)
	lab.reconcile()
	lab.enacts(owedSecond, "Failing", failure)
	lab.reconcile()
	b = lab.bridge(owedBridge)
	b.Spec.MTU = nil
	lab.update(b)
	lab.now = lab.now.Add(time.Second)
	lab.reconcile()

	// The first node is written again; the second waits for its turn.
	lab.owesOn("while the first node is written", owedSecond, k4allv1alpha1.NetworkPhasePending, k4allv1alpha1.NetworkReasonWaitsForTurn, true)
	before := lab.generations(lab.nodes...)
	lab.enacts(owedFirst, "Failing", failure)
	for _, step := range []string{"the first node failed", "an hour later", "a day later"} {
		lab.reconcile()
		got := lab.on(owedSecond)
		for _, name := range []string{labBrlab, "na", owedBridge, "nu", "wu"} {
			if got[name] != failed+"/"+stopped {
				t.Errorf("%s: %s says %s of the second node", step, name, got[name])
			}
		}
		for name, say := range lab.on(owedLast) {
			if say != k4allv1alpha1.NetworkPhaseReady+"/" {
				t.Errorf("%s: %s says %s of the last node", step, name, say)
			}
		}
		alone := lab.bridge(labBrlab)
		if note := bridgeNode(alone, owedSecond).Message; alone.Status.Phase != failed || lab.network("na").Status.Phase != failed ||
			!strings.HasPrefix(note, owedNote) || !strings.Contains(note, "the rollout stopped at node "+owedFirst) {
			t.Errorf("%s: the bridge nobody changed: %s, and of the second node: %q", step, alone.Status.Phase, note)
		}
		if got := lab.on(owedFirst)[owedBridge]; got != failed+"/"+k4allv1alpha1.NetworkReasonApplyFailed {
			t.Errorf("%s: the changed bridge says %s of the first node", step, got)
		}
		if why := lab.upgradeWaits(); why != "" {
			t.Errorf("%s: an upgrade waits: %s", step, why)
		}
		lab.now = lab.now.Add(23 * time.Hour)
	}
	lab.untouched("while the failure stands", before)

	lab.applied(owedFirst)
	lab.reconcile()
	lab.owesOn("the first node repaired, the second written", owedSecond, k4allv1alpha1.NetworkPhaseApplying, k4allv1alpha1.NetworkReasonApplying, true)
	lab.applied(owedSecond)
	lab.reconcile()
	lab.applied(owedSecond)
	lab.reconcile()
	lab.allReady("once the second node is applied")
}

// removes plays nmstate through a removal, node after node, until k4all
// writes nothing more, with the node's report ahead of nmstate each time:
// the node is reported as its NNCP asks while nmstate still works on the
// NNCP (the report has a clock of its own). At each NNCP, as it is written
// and while the report is ahead, an upgrade waits and no bridge or network
// says Ready of that node. It returns how many NNCPs were written.
func (l *owedLab) removes() int {
	l.t.Helper()
	written := 0
	check := func(step, node string) {
		l.t.Helper()
		if why := l.upgradeWaits(); why == "" {
			l.t.Errorf("%s of %s: its NNCP is in flight, nmstate has not applied it, and no upgrade waits", step, node)
		}
		for name, got := range l.on(node) {
			if strings.HasPrefix(got, k4allv1alpha1.NetworkPhaseReady+"/") {
				l.t.Errorf("%s of %s: %s says Ready of the node", step, node, name)
			}
		}
	}
	for range 4 * len(l.nodes) {
		l.reconcile()
		node := ""
		for _, n := range l.nodes {
			if nncp := l.nncp(n); nncp != nil && nncp.GetAnnotations()[networkInFlightAnnotation] != "" {
				node = n
			}
		}
		if node == "" {
			return written
		}
		written++
		check("as the NNCP is written", node)
		l.enacts(node, "Progressing", "")
		l.has[node] = asReported(l.t, l.has[node], l.writtenOn(node))
		l.reports(node, l.has[node])
		l.reconcile()
		check("with the report ahead of nmstate", node)
		if l.nncp(node) == nil {
			l.t.Fatalf("the NNCP of %s is gone while nmstate works on it", node)
		}
		l.enacts(node, "Available", "")
	}
	l.t.Fatal("the removal does not end")
	return written
}

// A removal is over when nmstate has applied the last node's NNCP, not when
// the node is reported without what goes. The NNCP of a removal takes
// things away and adds nothing, so no piece of the node is new: the bridges
// and the networks that stay say the node's step, and the object that goes
// stays, saying that it is being removed, until nmstate is done, also when
// the node's report is ahead of nmstate. An upgrade waits all that time.
// Before, the object was let go and everything said Ready as soon as the
// report came, with the NNCP still being applied; and for an object whose
// finalizer was taken off by hand nothing ever said that three nodes were
// written.
func TestNetwork_ARemovalIsNotOverUntilNmstateAppliedTheLastNode(t *testing.T) {
	gone := func(lab *owedLab, obj client.Object) {
		lab.t.Helper()
		if err := lab.c.Delete(context.Background(), obj); err != nil {
			lab.t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		uplinked, standalone bool
		change               func(lab *owedLab)
		// nncps is how many NNCPs the removal takes; left, the objects
		// that stay; goes, what leaves the nodes.
		nncps      int
		left, goes []string
	}{
		"a network with an interface on the nodes is deleted": {uplinked: true, nncps: 3, left: []string{owedBridge, "wu"},
			goes:   []string{ifaceKey(nmstateOVSInterface, networkInterfaceName("nu"))},
			change: func(lab *owedLab) { gone(lab, lab.network("nu")) }},
		"a bridge without an uplink is deleted with its network": {uplinked: true, standalone: true, nncps: 3, left: []string{owedBridge, "nu", "wu"},
			goes: []string{ifaceKey(nmstateOVSBridge, labBrlab), ifaceKey(nmstateOVSInterface, networkInterfaceName("na"))},
			change: func(lab *owedLab) {
				gone(lab, lab.network("na"))
				gone(lab, lab.bridge(labBrlab))
			}},
		"the node access of a network is taken away": {uplinked: true, nncps: 3, left: []string{owedBridge, "nu", "wu"},
			goes: []string{ifaceKey(nmstateOVSInterface, networkInterfaceName("nu"))},
			change: func(lab *owedLab) {
				n := lab.network("nu")
				n.Spec.NodeAccess = nil
				lab.update(n)
			}},
		// No object stays to say it: the ones that go do, until nmstate
		// applied the last node.
		"the last bridge and its network are deleted": {standalone: true, nncps: 3,
			goes: []string{ifaceKey(nmstateOVSBridge, labBrlab), ifaceKey(nmstateOVSInterface, networkInterfaceName("na"))},
			change: func(lab *owedLab) {
				gone(lab, lab.network("na"))
				gone(lab, lab.bridge(labBrlab))
			}},
		// Nothing says that it goes: what stays says that the nodes are
		// written.
		"a network whose finalizer was taken off by hand": {uplinked: true, nncps: 3, left: []string{owedBridge, "wu"},
			goes: []string{ifaceKey(nmstateOVSInterface, networkInterfaceName("nu"))},
			change: func(lab *owedLab) {
				n := lab.network("nu")
				n.Finalizers = nil
				lab.update(n)
				gone(lab, n)
			}},
	} {
		t.Run(name, func(t *testing.T) {
			lab := newOwedLabOf(t, c.uplinked, c.standalone)
			c.change(lab)
			if got := lab.removes(); got != c.nncps {
				t.Errorf("the removal took %d NNCPs, want %d", got, c.nncps)
			}
			lab.allReady("once nmstate applied the last node's NNCP")
			bridges, networks := lab.objects()
			var left []string
			for name := range bridges {
				left = append(left, name)
			}
			for name := range networks {
				left = append(left, name)
			}
			slices.Sort(left)
			if !slices.Equal(left, c.left) {
				t.Errorf("the objects that stay: %v, want %v", left, c.left)
			}
			for _, node := range lab.nodes {
				for _, key := range c.goes {
					if kind, name := splitIfaceKey(key); lab.has[node].iface(name, kind) != nil {
						t.Errorf("node %s still has %s", node, key)
					}
				}
			}
		})
	}
}

// The apply that takes an object away ends badly on the last node, with the
// node's report ahead: the report does not list what goes. That is no proof, so
// the object stays (k4all-operator#280), but not for a failure that may stand
// for ever: until a report from after nmstate's end can be there, or for as long
// as an apply may take when the node is lost. While nmstate does not answer on a
// node that is there, it stays. What stays says the failure of the node, and a
// failure holds no upgrade.
func TestNetwork_ARemovalThatEndsBadlyWithTheReportAhead(t *testing.T) {
	const failure = `error reconciling NodeNetworkConfigurationPolicy on node net-c3 at desired state apply: "", failed to execute nmstatectl set`
	later := func(d time.Duration) func(lab *owedLab) { return func(lab *owedLab) { lab.now = lab.now.Add(d) } }
	for name, c := range map[string]struct{ ends, over func(lab *owedLab) }{
		"nmstate fails the NNCP": {over: later(networkReportTime + time.Second), ends: func(lab *owedLab) {
			lab.enacts(owedLast, "Failing", failure)
			lab.endsAt(owedLast, lab.now)
		}},
		"nmstate does not answer in time": {over: func(lab *owedLab) { lab.applied(owedLast) }, ends: later(networkApplyTimeout + time.Minute)},
		"the node is lost":                {over: later(networkApplyTimeout + time.Minute), ends: func(lab *owedLab) { lab.setReady(owedLast, false) }},
	} {
		for kind, uplinked := range map[string]bool{"something stays": true, "nothing stays": false} {
			t.Run(name+", "+kind, func(t *testing.T) {
				lab := newOwedLabOf(t, uplinked, true)
				for _, obj := range []client.Object{lab.network("na"), lab.bridge(labBrlab)} {
					if err := lab.c.Delete(context.Background(), obj); err != nil {
						t.Fatal(err)
					}
				}
				for _, node := range []string{owedFirst, owedSecond} {
					lab.reconcile()
					lab.applied(node)
				}
				lab.reconcile()
				lab.enacts(owedLast, "Progressing", "")
				lab.has[owedLast] = asReported(t, lab.has[owedLast], lab.writtenOn(owedLast))
				lab.reports(owedLast, lab.has[owedLast])
				lab.reconcile()
				bridges, networks := lab.objects()
				if bridges[labBrlab] == nil || networks["na"] == nil || lab.upgradeWaits() == "" {
					t.Fatalf("while nmstate works on the last node: the bridge %v, the network %v; an upgrade waits: %q",
						bridges[labBrlab] != nil, networks["na"] != nil, lab.upgradeWaits())
				}

				c.ends(lab)
				lab.reconcile()
				lab.reconcile()
				bridges, networks = lab.objects()
				if bridges[labBrlab] == nil || networks["na"] == nil {
					t.Errorf("the objects that go are forgotten: the bridge %v, the network %v", bridges[labBrlab] != nil, networks["na"] != nil)
				}
				if why := lab.upgradeWaits(); why != "" {
					t.Errorf("an upgrade waits: %s", why)
				}
				if uplinked {
					if got := lab.on(owedLast)[owedBridge]; !strings.HasPrefix(got, k4allv1alpha1.NetworkPhaseFailed+"/") {
						t.Errorf("the bridge that stays says %s of the last node", got)
					}
				}
				c.over(lab)
				lab.reconcile()
				lab.reconcile()
				bridges, networks = lab.objects()
				if bridges[labBrlab] != nil || networks["na"] != nil {
					t.Errorf("the objects that go are still there: the bridge %v, the network %v", bridges[labBrlab] != nil, networks["na"] != nil)
				}
			})
		}
	}
}

// k4all-operator#211: a rollout stops at the node where one bridge failed, and
// a second bridge does not get to its last node, nor the network on it. That
// lasts until a person repairs the first bridge: an upgrade waits, and the
// node settings do not, whether or not the second bridge has a network.
func TestNetworkBusyForSettings_ANetworkBehindAnothersFailure(t *testing.T) {
	const second, on, two = "br2", "n2", "two"
	l := newOwedLab(t, false)
	for _, name := range []string{owedFirst, owedLast} {
		node := &corev1.Node{}
		if err := l.c.Get(t.Context(), client.ObjectKey{Name: name}, node); err != nil {
			t.Fatal(err)
		}
		node.Labels[two] = two
		if err := l.c.Update(t.Context(), node); err != nil {
			t.Fatal(err)
		}
	}
	b := testBridge(second, nics("ens20"))
	b.Spec.NodeSelector = &metav1.LabelSelector{MatchLabels: map[string]string{two: two}}
	l.create(&b)
	n := testNetwork(on, second, 9, nil)
	l.create(&n)
	first := l.bridge(owedBridge)
	first.Spec.MTU = ptr.To(int32(9000))
	if err := l.c.Update(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	l.reconcile()
	l.applied(owedFirst)
	l.reconcile()
	l.enacts(owedSecond, "Failing", "the NIC takes no such MTU")
	for range 3 {
		l.reconcile()
	}
	if got := networkNode(l.network(on), owedLast); got.Reason != k4allv1alpha1.NetworkReasonStoppedByFailure || !strings.Contains(got.Message, owedSecond) {
		t.Fatalf("%s on %s: %s/%s (%s), want it stopped by the failure on %s", on, owedLast, got.Phase, got.Reason, got.Message, owedSecond)
	}
	byName, nets := l.objects()
	bridges, networks := make([]k4allv1alpha1.NetworkBridge, 0, len(byName)), make([]k4allv1alpha1.ClusterNetwork, 0, len(nets))
	for _, b := range byName {
		bridges = append(bridges, *b)
	}
	for _, n := range nets {
		networks = append(networks, *n)
	}
	if why := clusterupgrade.NetworkBusyForSettings(networkObjects(bridges, networks)); why != "" {
		t.Errorf("the node settings wait for as long as the failure stands: %s", why)
	}
	if why := l.upgradeWaits(); !strings.Contains(why, second) {
		t.Errorf("an upgrade waits for %q, want %s", why, second)
	}
}
