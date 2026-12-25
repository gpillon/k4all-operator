package controller

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// versions are the resourceVersions of the lab's bridges and networks.
func (l *owedLab) versions() string {
	l.t.Helper()
	bridges, networks := l.objects()
	out := make([]string, 0, len(bridges)+len(networks))
	for _, name := range sortedKeys(bridges) {
		out = append(out, name+"="+bridges[name].ResourceVersion)
	}
	for _, name := range sortedKeys(networks) {
		out = append(out, name+"="+networks[name].ResourceVersion)
	}
	return strings.Join(out, " ")
}

// unwritten fails the test when an NNCP was written since before.
func (l *owedLab) unwritten(step string, before map[string]int64) {
	l.t.Helper()
	if got := l.generations(l.nodes...); !reflect.DeepEqual(got, before) {
		l.t.Errorf("%s: an NNCP was written: generations %v, then %v", step, before, got)
	}
}

// A removal fails on one node, while a node later in the order still has what
// goes. While nmstate tries it again it goes on, and an upgrade waits. Once
// nmstate gave up it has stopped: every node that waits behind the failure
// says the failure, and no upgrade waits, a day later as at once. Before, the
// later node said Applying for as long as the failure stood. When the node is
// repaired the removal goes on by itself.
func TestNetwork_ARemovalThatFailedHoldsNoUpgrade(t *testing.T) {
	gone := func(lab *owedLab, obj client.Object) {
		lab.t.Helper()
		if err := lab.c.Delete(context.Background(), obj); err != nil {
			lab.t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		standalone bool
		change     func(lab *owedLab)
		// object is what says the removal; reason is of a node it goes from.
		object, reason string
	}{
		"a network is deleted": {object: "nu", reason: k4allv1alpha1.NetworkReasonRemoving,
			change: func(lab *owedLab) { gone(lab, lab.network("nu")) }},
		"a bridge is deleted with its network": {standalone: true, object: labBrlab, reason: k4allv1alpha1.NetworkReasonRemoving,
			change: func(lab *owedLab) {
				gone(lab, lab.network("na"))
				gone(lab, lab.bridge(labBrlab))
			}},
		"a network loses its node access": {object: "nu", reason: k4allv1alpha1.NetworkReasonRemoving,
			change: func(lab *owedLab) {
				n := lab.network("nu")
				n.Spec.NodeAccess = nil
				lab.update(n)
			}},
		"the nodes leave the bridge's nodeSelector": {object: owedBridge, reason: k4allv1alpha1.NetworkReasonOutsideSelector,
			change: func(lab *owedLab) {
				b := lab.bridge(owedBridge)
				b.Spec.NodeSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"example.com/none": "yes"}}
				lab.update(b)
			}},
	} {
		t.Run(name, func(t *testing.T) {
			lab := newOwedLab(t, c.standalone)
			c.change(lab)
			lab.reconcile()
			lab.applied(owedFirst)
			lab.reconcile()
			lab.retries(owedSecond, 1)
			for _, step := range []string{"while nmstate tries it again", "and again"} {
				lab.reconcile()
				if got := lab.on(owedSecond)[c.object]; got != k4allv1alpha1.NetworkPhaseApplying+"/"+c.reason || lab.upgradeWaits() == "" {
					t.Errorf("%s: %s says %s of the node; an upgrade waits: %q", step, c.object, got, lab.upgradeWaits())
				}
				lab.tries(owedSecond, 1)
			}

			lab.givesUp(owedSecond)
			before, versions := lab.generations(lab.nodes...), ""
			for _, step := range []string{"nmstate gave up", "an hour later", "a day later"} {
				lab.reconcile()
				for _, node := range []string{owedSecond, owedLast} {
					if got := lab.on(node)[c.object]; got != k4allv1alpha1.NetworkPhaseFailed+"/"+c.reason {
						t.Errorf("%s: %s says %s of %s", step, c.object, got, node)
					}
				}
				if why := lab.upgradeWaits(); why != "" {
					t.Errorf("%s: an upgrade waits: %s", step, why)
				}
				if versions == "" {
					versions = lab.versions()
				} else if got := lab.versions(); got != versions {
					t.Errorf("%s: a status is written again though nothing changed: %s, then %s", step, versions, got)
				}
				lab.now = lab.now.Add(23 * time.Hour)
			}
			lab.unwritten("while the failure stands", before)

			// The node is repaired: nmstate applies its NNCP.
			lab.applied(owedSecond)
			lab.reconcile()
			if lab.upgradeWaits() == "" || lab.generations(owedLast)[owedLast] == before[owedLast] {
				t.Errorf("the removal does not go on (%v)", lab.on(owedLast))
			}
			lab.applied(owedLast)
			lab.reconcile()
			lab.reconcile()
			if why := lab.upgradeWaits(); why != "" {
				t.Errorf("once it is over: an upgrade waits: %s", why)
			}
		})
	}
}

// A removal is asked for while something else changes a node: it waits for
// that, and says so in the way an upgrade can read (Pending, NodesBusy), as a
// change does. Before it said Applying: the hop of a node that k4all drained
// already waited for the removal, and the removal for the hop.
func TestNetwork_ARemovalThatWaitsForBusyNodesSaysSo(t *testing.T) {
	for name, change := range map[string]func(lab *owedLab){
		"a network is deleted": func(lab *owedLab) {
			if err := lab.c.Delete(context.Background(), lab.network("nu")); err != nil {
				t.Fatal(err)
			}
		},
		"a network loses its node access": func(lab *owedLab) {
			n := lab.network("nu")
			n.Spec.NodeAccess = nil
			lab.update(n)
		},
	} {
		t.Run(name, func(t *testing.T) {
			lab := newOwedLab(t, false)
			before := lab.generations(lab.nodes...)
			change(lab)
			lab.switches(owedSecond, `{"id":"0a1b2c3d"}`)
			lab.reconcile()
			lab.untouched("while a node is busy", before)
			for _, node := range lab.nodes {
				if got := lab.on(node)["nu"]; got != k4allv1alpha1.NetworkPhasePending+"/"+k4allv1alpha1.NetworkReasonNodesBusy {
					t.Errorf("the network says %s of %s", got, node)
				}
			}
			if s := networkNode(lab.network("nu"), owedFirst); !strings.Contains(s.Message, "being removed: waits: a CNI switch is in work") {
				t.Errorf("the network on %s: %q", owedFirst, s.Message)
			}
			if why := lab.upgradeWaits(); why != "" {
				t.Errorf("an upgrade waits for a removal that waits for busy nodes: %s", why)
			}
			lab.switches(owedSecond, "")
			lab.removes()
			lab.allReady("once it is over")
		})
	}
}

// A bridge that takes the first node's address waits for Cilium there, which
// may take an admin, and a network is deleted: the nodes after it wait behind
// it. That removal has stopped until Cilium is there, and holds no upgrade,
// nor do the bridge and the network that do not change: nothing of them is
// new on those nodes, and they are there as their specs say. Once Cilium
// knows the bridge, everything says Applying before a node is written.
func TestNetwork_ARemovalBehindANodeThatWaitsForCiliumHoldsNoUpgrade(t *testing.T) {
	ready, pending, applying := k4allv1alpha1.NetworkPhaseReady, k4allv1alpha1.NetworkPhasePending, k4allv1alpha1.NetworkPhaseApplying
	lab := newOwedLab(t, false)
	lab.managedCilium("", nil)
	for _, node := range lab.nodes {
		lab.agent(node, "cilium-"+node, lab.now)
	}
	const takes = "brtake"
	b := testBridge(takes, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})
	b.Spec.NodeSelector = hostnameIn(owedFirst)
	lab.create(&b)
	lab.reconcile()
	if s := bridgeNode(lab.bridge(takes), owedFirst); s.Phase != pending || s.Reason != k4allv1alpha1.NetworkReasonWaitsForCilium || lab.upgradeWaits() != "" {
		t.Fatalf("the bridge that takes the address: %+v; an upgrade waits: %q", s, lab.upgradeWaits())
	}

	if err := lab.c.Delete(context.Background(), lab.network("nu")); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	if got := lab.on(owedFirst)["nu"]; got != applying+"/"+k4allv1alpha1.NetworkReasonRemoving || lab.upgradeWaits() == "" {
		t.Errorf("while the first node loses the network: %s; an upgrade waits: %q", got, lab.upgradeWaits())
	}
	lab.applied(owedFirst)
	before, versions := lab.generations(lab.nodes...), ""
	for _, step := range []string{"behind the node that waits for Cilium", "an hour later", "a day later"} {
		lab.reconcile()
		for _, node := range []string{owedSecond, owedLast} {
			got := lab.on(node)
			if got["nu"] != pending+"/"+k4allv1alpha1.NetworkReasonRemoving || got[owedBridge] != ready+"/" || got["wu"] != ready+"/" {
				t.Errorf("%s: of %s: %v", step, node, got)
			}
			if s := bridgeNode(lab.bridge(owedBridge), node); !strings.HasPrefix(s.Message, owedNote) || !strings.Contains(s.Message, "which waits for Cilium") {
				t.Errorf("%s: the bridge says of %s: %q", step, node, s.Message)
			}
		}
		if s := networkNode(lab.network("nu"), owedSecond); !strings.Contains(s.Message, "being removed: waits for node "+owedFirst+", which waits for Cilium") {
			t.Errorf("%s: the network that goes: %q", step, s.Message)
		}
		if why := lab.upgradeWaits(); why != "" {
			t.Errorf("%s: an upgrade waits: %s", step, why)
		}
		if versions == "" {
			versions = lab.versions()
		} else if got := lab.versions(); got != versions {
			t.Errorf("%s: a status is written again though nothing changed: %s, then %s", step, versions, got)
		}
		lab.now = lab.now.Add(23 * time.Hour)
	}
	lab.unwritten("behind Cilium", before)

	// The bridge that waited is taken back: the removal goes on.
	if err := lab.c.Delete(context.Background(), lab.bridge(takes)); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	if got := lab.on(owedSecond); got["nu"] != applying+"/"+k4allv1alpha1.NetworkReasonRemoving || got[owedBridge] != applying+"/"+k4allv1alpha1.NetworkReasonApplying ||
		lab.upgradeWaits() == "" {
		t.Errorf("the removal goes on: %v; an upgrade waits: %q", got, lab.upgradeWaits())
	}
	lab.applied(owedSecond)
	lab.reconcile()
	lab.applied(owedLast)
	lab.reconcile()
	lab.reconcile()
	lab.allReady("once it is over")
	if lab.has[owedLast].iface(networkInterfaceName("nu"), nmstateOVSInterface) != nil {
		t.Error("the last node still has the interface")
	}
}

// A removal and an upgrade are asked for together, and neither waits for the
// other for ever: also when nmstate gives the removal up on a node, and when
// it is asked for while k4all-upgrade is about to start the hop of a node
// that the upgrade drained.
func TestNetwork_AnUpgradeAndARemovalTakeTurns(t *testing.T) {
	serveCRDs(t, "nmstate.yaml")
	start := func(t *testing.T) *bothLab {
		l := newBothLab(t)
		nu := testNetwork("nu", owedBridge, 7, staticAccess(owedFirst, "192.168.77.11/24", owedSecond, "192.168.77.12/24", owedLast, "192.168.77.13/24"))
		l.create(&nu)
		l.runs("the network is made", func() bool { return !l.networkMoves() })
		return l
	}
	remove := func(l *bothLab) {
		if err := l.c.Delete(context.Background(), l.network("nu")); err != nil {
			l.t.Fatal(err)
		}
	}
	both := func(l *bothLab) func() bool { return func() bool { return l.upgraded() && !l.networkMoves() } }
	is := func(l *bothLab) string {
		_, networks := l.objects()
		if networks["nu"] == nil {
			return "gone"
		}
		return networks["nu"].Status.Phase
	}
	t.Run("nmstate gives it up on a node", func(t *testing.T) {
		l := start(t)
		l.fails[owedFirst] = 5
		remove(l)
		l.b.targetNextRelease()
		l.runs("both are done", both(l))
		if got := is(l); got != k4allv1alpha1.NetworkPhaseFailed {
			t.Errorf("the network ends %s", got)
		}
	})
	t.Run("a node is in its hop", func(t *testing.T) {
		l := start(t)
		l.b.targetNextRelease()
		inHop := func() bool {
			for _, node := range l.nodes {
				if l.b.node(node).Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation] != "" {
					return true
				}
			}
			return false
		}
		l.runs("a node is asked for its hop", inHop)
		remove(l)
		l.runs("both are done", both(l))
		if got := is(l); got != "gone" {
			t.Errorf("the network ends %s", got)
		}
	})
}
