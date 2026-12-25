package controller

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// ownPortLab is a lab whose node has the bridge brlab, made with no uplink:
// nmstate applied its NNCP, and reports the bridge with the port of its own
// name that it gave it.
func ownPortLab(t *testing.T) *networkLab {
	t.Helper()
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	lab.reports("net-w1", plainNode())
	b := testBridge(labBrlab, nil)
	lab.create(&b)
	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	first := planOne(t, []k4allv1alpha1.NetworkBridge{b}, nil, plainNode())
	lab.reports("net-w1", standaloneNode(t, plainNode(), first, labBrlab))
	lab.reconcile()
	if got := lab.bridge(labBrlab); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Fatalf("the bridge: %s (%s)", got.Status.Phase, got.Status.Message)
	}
	return lab
}

// written is the desiredState of the NNCP of the lab's node, as a plan.
func (l *networkLab) written() *nodePlan {
	l.t.Helper()
	nncp := l.nncp("net-w1")
	if nncp == nil {
		l.t.Fatal("the node has no NNCP")
	}
	desired, _, _ := unstructured.NestedMap(nncp.Object, "spec", "desiredState")
	return &nodePlan{desired: desired}
}

// keepsOwnPort fails the test unless the NNCP of the lab's node names the
// port of the bridge's own name among the bridge's ports, and removes
// nothing.
func (l *networkLab) keepsOwnPort(step string, ports ...string) {
	l.t.Helper()
	p := l.written()
	if got := bridgePorts(desiredIface(l.t, p, labBrlab, nmstateOVSBridge)); !reflect.DeepEqual(got, ports) {
		l.t.Errorf("%s: the bridge's ports: %v, want %v", step, got, ports)
	}
	if gone := removedBy(p); len(gone) != 0 {
		l.t.Errorf("%s: the NNCP removes %v", step, gone)
	}
}

// applies plays nmstate, which applies the NNCP of the lab's node, and the
// operator's next look.
func (l *networkLab) applies() {
	l.t.Helper()
	l.enacts("net-w1", "Available", "")
	l.reconcile()
}

// whole fails the test unless the NNCP of the lab's node is whole: it is
// not one that only gives a bridge its own port.
func (l *networkLab) whole(step string) {
	l.t.Helper()
	if mark, marked := l.nncp("net-w1").GetAnnotations()[networkAnchoringAnnotation]; marked {
		l.t.Fatalf("%s: the NNCP only gives a bridge its own port (%s)", step, mark)
	}
}

// A second bridge on a node does not touch the first: the node's NNCP is
// written again for it, and still names the first bridge's own port. Until
// then the NNCP is not written again, whatever the time.
func TestNetwork_ASecondBridgeLeavesTheFirstAsItIs(t *testing.T) {
	lab := ownPortLab(t)
	before := lab.generations("net-w1")
	lab.now = lab.now.Add(time.Hour)
	lab.reconcile()
	lab.untouched("with nothing changed", before)

	second := testBridge("brf1", nil)
	lab.create(&second)
	lab.reconcile()
	if after := lab.generations("net-w1"); after["net-w1"] == before["net-w1"] {
		t.Fatal("the node's NNCP was not written for the second bridge")
	}
	lab.keepsOwnPort("with a second bridge", labBrlab)
}

// olderNNCP makes the NNCP of the lab's node what k4all before v0.8.0 wrote
// for the same spec: the bridge without the port of its own name, that interface
// removed. Its hash is the same.
func (l *networkLab) olderNNCP() {
	l.t.Helper()
	nncp := l.nncp("net-w1")
	old := removingInternal(l.t, l.written(), labBrlab)
	if err := unstructured.SetNestedMap(nncp.Object, old.desired, "spec", "desiredState"); err != nil {
		l.t.Fatal(err)
	}
	annotations := nncp.GetAnnotations()
	delete(annotations, networkAnchoringAnnotation)
	nncp.SetAnnotations(annotations)
	if err := l.c.Update(context.Background(), nncp); err != nil {
		l.t.Fatal(err)
	}
}

// An NNCP of k4all before v0.8.0 that removes the own port of a bridge the
// node keeps is wrong though its hash is right: nmstate failed it, or
// applies it again later. It is written again, without the removal. On a
// node where that removal was applied the port is gone, the NNCP takes
// nothing more, and it stays as it is.
func TestNetwork_AnNNCPThatRemovesAKeptPortIsWrittenAgain(t *testing.T) {
	const failure = "Verification failure: brlab.interface.ovs-db.external_ids.k4all-made desire NetworkBridge, current null"
	for name, enactment := range map[string]string{"nmstate failed it": "Failing", "nmstate says it is applied": "Available"} {
		t.Run(name, func(t *testing.T) {
			lab := ownPortLab(t)
			second := testBridge("brf1", nil)
			lab.create(&second)
			lab.reconcile()
			lab.olderNNCP()
			lab.enacts("net-w1", enactment, failure)
			before := lab.generations("net-w1")
			if gone := removedBy(lab.written()); len(gone) != 1 {
				t.Fatalf("the older NNCP removes %v", gone)
			}

			// The node has the port: nmstate rolled back, or has not removed it.
			lab.reconcile()
			if after := lab.generations("net-w1"); after["net-w1"] == before["net-w1"] {
				t.Fatal("the NNCP that removes the bridge's own port was not written again")
			}
			lab.keepsOwnPort("written again", labBrlab)
			// It names the bridge's own port for the first time: the NNCP
			// that is whole follows, once nmstate applied this one.
			written := lab.generations("net-w1")
			lab.applies()
			if got := lab.generations("net-w1"); got["net-w1"] != written["net-w1"]+1 {
				t.Fatalf("the NNCP that follows: generation %d, then %d", written["net-w1"], got["net-w1"])
			}
			lab.whole("the NNCP that follows")
			lab.keepsOwnPort("the NNCP that follows", labBrlab)
			lab.applies()
			for _, bridge := range []string{labBrlab, "brf1"} {
				if got := lab.bridge(bridge); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
					t.Errorf("%s: %s (%s)", bridge, got.Status.Phase, got.Status.Message)
				}
			}
		})
	}

	t.Run("the port is gone from the node", func(t *testing.T) {
		lab := ownPortLab(t)
		network := testNetwork("stor7", labBrlab, 7, staticAccess("net-w1", "192.168.77.10/24"))
		lab.create(&network)
		lab.reconcile()
		lab.applies()
		lab.whole("with the network")
		has := lab.written()
		if ports := bridgePorts(desiredIface(t, has, labBrlab, nmstateOVSBridge)); len(ports) != 2 {
			t.Fatalf("the NNCP with the network's node port: %v", ports)
		}
		lab.olderNNCP()
		lab.enacts("net-w1", "Available", "")
		first := planOne(t, []k4allv1alpha1.NetworkBridge{testBridge(labBrlab, nil)}, nil, plainNode())
		lab.reports("net-w1", asReported(t, standaloneNode(t, plainNode(), first, labBrlab), lab.written()))
		before := lab.generations("net-w1")
		for _, later := range []time.Duration{0, time.Minute, time.Hour} {
			lab.now = lab.now.Add(later)
			lab.reconcile()
		}
		if after := lab.generations("net-w1"); after["net-w1"] != before["net-w1"] {
			t.Errorf("the NNCP was written again on a node that has nothing left to lose: generation %d, then %d", before["net-w1"], after["net-w1"])
		}
		if got := lab.bridge(labBrlab); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady || bridgeNode(got, "net-w1").CarriesNodeAddress {
			t.Errorf("the bridge: %s (%s), %+v", got.Status.Phase, got.Status.Message, bridgeNode(got, "net-w1"))
		}
	})
}

// An NNCP that removes what the plan removes too is right: while the node
// still reports a bridge that is deleted, its NNCP is not written again.
func TestNetwork_AnNNCPThatRemovesWhatGoesIsNotWrittenAgain(t *testing.T) {
	lab := ownPortLab(t)
	if err := lab.c.Delete(context.Background(), lab.bridge(labBrlab)); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	lab.reconcile()
	if gone := removedBy(lab.written()); !slices.Contains(gone, ifaceKey(nmstateOVSBridge, labBrlab)) {
		t.Fatalf("the NNCP of the delete removes %v", gone)
	}
	lab.enacts("net-w1", "Available", "")
	// The same spec written again keeps its generation: the time says it.
	before := lab.nncp("net-w1").GetAnnotations()[networkWrittenAtAnnotation]
	for _, later := range []time.Duration{time.Minute, time.Minute, networkApplyTimeout} {
		lab.now = lab.now.Add(later)
		lab.reconcile()
		if nncp := lab.nncp("net-w1"); nncp == nil || nncp.GetAnnotations()[networkWrittenAtAnnotation] != before {
			t.Fatalf("%s later the NNCP was written again, or is gone, while the node has the bridge: %v", later, nncp)
		}
	}
}

// While a node's NNCP counts as asked, its statuses say what the NNCP asks
// for: the reconcile looks again when that ends, as nothing else would bring
// it there, and not after.
func TestNetwork_LooksAgainWhenAnApplyNoLongerCounts(t *testing.T) {
	lab := ownPortLab(t)
	lab.now = lab.now.Add(time.Minute)
	if requeue := lab.reconcile(); requeue != networkApplyTimeout-time.Minute+time.Second {
		t.Errorf("a minute after the NNCP was written: looked at again in %s", requeue)
	}
	lab.now = lab.now.Add(networkApplyTimeout)
	if requeue := lab.reconcile(); requeue != 0 {
		t.Errorf("once the apply no longer counts: looked at again in %s", requeue)
	}
}

// A bridge that takes the node's addresses carries them through its apply:
// while the node shows them on neither the NIC nor the bridge, the status
// says so, as the NNCP being applied writes the bridge's own interface.
func TestNetwork_ABridgeThatTakesTheAddressesCarriesThemThroughItsApply(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	lab.reports("net-w1", plainNode())
	b := testBridge(labBridge, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})
	lab.create(&b)
	carries := func(step string) {
		t.Helper()
		lab.reconcile()
		if s := bridgeNode(lab.bridge(labBridge), "net-w1"); !s.CarriesNodeAddress {
			t.Errorf("%s: the status does not say the bridge carries the node's address: %+v", step, s)
		}
	}
	carries("the move is planned")
	if !slices.Contains(ovsInternals(lab.written().desired), labBridge) {
		t.Fatalf("the NNCP does not write the bridge's own interface: %v", lab.written().desired)
	}
	// The NIC gave the addresses, the bridge has none yet.
	nowhere := carryingNode()
	for _, i := range nowhere.current["interfaces"].([]interface{}) {
		if iface := i.(map[string]interface{}); str(iface, "type") == nmstateOVSInterface {
			iface["ipv4"], iface["ipv6"] = off, off
		}
	}
	lab.reports("net-w1", nowhere)
	carries("nmstate moves the addresses")
	lab.enacts("net-w1", "Available", "")
	carries("nmstate says it is done, the node's report is from before")
	lab.reports("net-w1", carryingNode())
	lab.now = lab.now.Add(networkApplyTimeout + time.Minute)
	carries("the bridge has the addresses")
}
