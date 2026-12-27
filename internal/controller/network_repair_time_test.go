package controller

import (
	"reflect"
	"testing"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// A node that has the change, says Applying because something else of its
// network is written, and then has it again, is no further node: the time to
// repair the change counts from its first stop (#200).
func TestFurtherNode(t *testing.T) {
	on := func(names ...string) changeReach { return changeReach{has: len(names), on: names} }
	had := func(names ...string) *k4allv1alpha1.NetworkConfirmation {
		return &k4allv1alpha1.NetworkConfirmation{DoneNodes: names}
	}
	for name, c := range map[string]struct {
		c        *k4allv1alpha1.NetworkConfirmation
		now, was changeReach
		want     bool
	}{
		"the same node again":                   {c: had("a"), now: on("a")},
		"one more":                              {c: had("a"), now: on("a", "b"), was: on("a"), want: true},
		"another one, and the first is at work": {c: had("a"), now: on("b"), want: true},
		"none":                                  {c: had("a"), was: on("a")},
		"an older operator's: the last status had it":  {c: had(), now: on("a"), was: on("a")},
		"an older operator's: the last status did not": {c: had(), now: on("a", "b"), was: on("a"), want: true},
		"no confirmation": {now: on("a")},
	} {
		if got := furtherNode(c.c, c.now, c.was); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// The whole of it: the removal of another bridge in the time to repair a
// change does not put its undo off.
func TestNetwork_AnotherRemovalDoesNotPutTheUndoOff(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-w2", false))
	lab.reports("net-w1", plainNode())
	lab.reports("net-w2", plainNode())
	other := testBridge("brother", nics("ens20"))
	other.Spec.NodeSelector = hostnameIn("net-w1")
	lab.create(&other)
	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	lab.reconcile()

	// The change is on net-w1, and fails on net-w2.
	b := testBridge("brlab", nics("ens19"))
	b.Annotations = confirmTimeout("2m")
	lab.create(&b)
	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	lab.reconcile()
	lab.enacts("net-w2", "Failing", "it cannot")
	lab.reconcile()
	stopped := lab.now
	is := func(when string) *k4allv1alpha1.NetworkConfirmation {
		t.Helper()
		c := lab.bridge("brlab").Status.Confirmation
		if c == nil || c.StoppedAt == nil || !c.StoppedAt.Time.Equal(stopped) || !reflect.DeepEqual(c.DoneNodes, []string{"net-w1"}) {
			t.Fatalf("%s: %+v, want it stopped at %s with net-w1 done", when, c, stopped)
		}
		return c
	}
	is("the rollout stopped")

	// Ten minutes later the other bridge goes: net-w1 is written once more.
	lab.now = lab.now.Add(10 * time.Minute)
	before := lab.generations("net-w1")["net-w1"]
	if err := lab.c.Delete(t.Context(), lab.bridge("brother")); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	lab.reconcile()
	if lab.generations("net-w1")["net-w1"] == before {
		t.Fatal("the other bridge is not taken off net-w1: the test shows nothing")
	}
	if s := bridgeNode(lab.bridge("brlab"), "net-w1"); s.Phase != k4allv1alpha1.NetworkPhaseApplying {
		t.Fatalf("net-w1 says %+v while it is written: the test shows nothing", s)
	}
	is("net-w1 is written for the other bridge")
	lab.now = lab.now.Add(time.Minute)
	lab.enacts("net-w1", "Available", "")
	lab.reconcile()
	lab.reconcile()
	if c := is("net-w1 has it again"); c.Deadline == nil || !c.Deadline.Time.Equal(stopped.Add(networkRepairTimeout)) {
		t.Errorf("the undo is at %v, want 15 minutes after the first stop, %s", c.Deadline, stopped.Add(networkRepairTimeout))
	}
}
