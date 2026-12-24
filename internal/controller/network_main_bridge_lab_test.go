package controller

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

var (
	policyApplied = [][3]string{{"Available", "True", "SuccessfullyConfigured"}, {"Degraded", "False", "SuccessfullyConfigured"}}
	policyFailed  = [][3]string{{"Degraded", "True", "FailedToConfigure"}, {"Available", "False", "FailedToConfigure"}}
)

// clusterConfig gives the lab its ClusterConfig: features.ovsBridge as field,
// and annotations (the note of the install, the seed's mark).
func (l *networkLab) clusterConfig(field bool, annotations map[string]string) {
	l.t.Helper()
	cc := seedConfig(field, annotations)
	cc.Name = "a-main-bridge"
	cc.Spec.Networking.CNI.Type = calicoCNI
	l.create(cc)
	l.t.Cleanup(func() { _ = l.c.Delete(context.Background(), cc) })
}

// asksTakeOver asks for the take-over of the main bridge, as an admin does:
// the annotation on the NetworkBridge.
func (l *networkLab) asksTakeOver() {
	l.t.Helper()
	b := l.bridge(mainBridgeName)
	if b.Annotations == nil {
		b.Annotations = map[string]string{}
	}
	b.Annotations[k4allv1alpha1.MainBridgeTakeOverAnnotation] = seededYes
	l.update(b)
}

// asLeft checks that the nodes are as an older k4all left them: each has
// its old policy, none has a policy of the rollout, and the NetworkBridge
// says so of each (Adopted, WaitsForTakeOver, the bridge carries the node's
// address), is Ready, and says how to ask for the take-over.
func (l *networkLab) asLeft(step string, nodes ...string) {
	l.t.Helper()
	b := l.bridge(mainBridgeName)
	for _, node := range nodes {
		entry := bridgeNode(b, node)
		if l.nncp(node) != nil || l.legacyPolicy(node) == nil {
			l.t.Errorf("%s: %s: a policy of the rollout %t, its old policy %t", step, node, l.nncp(node) != nil, l.legacyPolicy(node) != nil)
		}
		if entry.Phase != k4allv1alpha1.NetworkPhaseAdopted || entry.Reason != k4allv1alpha1.NetworkReasonWaitsForTakeOver ||
			!entry.CarriesNodeAddress || !strings.Contains(entry.Message, takeOverCommand) {
			l.t.Errorf("%s: %s: %+v", step, node, entry)
		}
	}
	c := meta.FindStatusCondition(b.Status.Conditions, k4allv1alpha1.NetworkConditionWaitsForTakeOver)
	if b.Status.Phase != k4allv1alpha1.NetworkPhaseReady || c == nil || c.Status != metav1.ConditionTrue ||
		c.Reason != k4allv1alpha1.NetworkTakeOverOnDemandReason || !strings.Contains(c.Message, takeOverCommand) ||
		b.Status.Message != c.Message {
		l.t.Errorf("%s: the object is %s (%s), its condition %+v", step, b.Status.Phase, b.Status.Message, c)
	}
}

// seedMark is the seed's mark on the lab's ClusterConfig; "" for none.
func (l *networkLab) seedMark() string {
	l.t.Helper()
	cc := &k4allv1alpha1.ClusterConfig{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: "a-main-bridge"}, cc); err != nil {
		l.t.Fatal(err)
	}
	return cc.Annotations[k4allv1alpha1.MainBridgeSeededAnnotation]
}

// A main bridge the admin removed stays removed. The cluster still says it
// was installed with the bridge (the note of the install, the field on), and
// neither that nor a node that joins makes the object or the bridge again:
// the seed decided once.
func TestMainBridge_ARemovedBridgeIsNotMadeAgain(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("mb-w1", false))
	lab.clusterConfig(true, map[string]string{k4allv1alpha1.OVSBridgeInstalledAnnotation: seededYes})
	lab.reports("mb-w1", plainNode())
	lab.reconcile()
	lab.reconcile()
	if !marks(lab.nncp("mb-w1")) || lab.seedMark() != seededYes {
		t.Fatalf("the install: the policy makes the bridge %t, the mark %q", marks(lab.nncp("mb-w1")), lab.seedMark())
	}
	with := lab.applies("mb-w1", plainNode())
	lab.reconcile()

	if err := lab.c.Delete(context.Background(), lab.bridge(mainBridgeName)); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	if absent := absentIn(lab.nncp("mb-w1")); !slices.Contains(absent, ifaceKey(nmstateOVSBridge, mainBridgeName)) {
		t.Fatalf("the node's policy does not remove the bridge: %v", absent)
	}
	lab.applies("mb-w1", with)
	lab.reconcile()

	joins := labNode("mb-w2", false)
	lab.create(joins)
	t.Cleanup(func() { _ = lab.c.Delete(context.Background(), joins) })
	lab.setReady("mb-w2", true)
	lab.reports("mb-w2", plainNode())
	for range 4 {
		lab.reconcile()
		if err := lab.c.Get(context.Background(), types.NamespacedName{Name: mainBridgeName}, &k4allv1alpha1.NetworkBridge{}); !apierrors.IsNotFound(err) {
			t.Fatalf("the removed bridge is there again, or still: %v", err)
		}
		for _, node := range []string{"mb-w1", "mb-w2"} {
			if marks(lab.nncp(node)) || lab.legacyPolicy(node) != nil {
				t.Fatalf("a policy makes the removed bridge again on %s", node)
			}
		}
	}
	if mark := lab.seedMark(); mark != seededYes {
		t.Errorf("the mark is %q after the removal, want true: it says what was decided once", mark)
	}
}

// legacy gives a node the policy an older k4all wrote for its main bridge,
// as nmstate reported it (conditions).
func (l *networkLab) legacy(node string, conditions ...[3]string) *unstructured.Unstructured {
	l.t.Helper()
	ctx := context.Background()
	policy := legacyBridgePolicy(node, "ens18", conditions...)
	status, _, _ := unstructured.NestedMap(policy.Object, "status")
	if err := l.c.Create(ctx, policy); err != nil {
		l.t.Fatalf("the policy of %s: %v", node, err)
	}
	_ = unstructured.SetNestedMap(policy.Object, status, "status")
	if err := l.c.Status().Update(ctx, policy); err != nil {
		l.t.Fatalf("the status of the policy of %s: %v", node, err)
	}
	return policy
}

// legacyPolicy is the policy of the older k4all on a node; nil when it is
// gone.
func (l *networkLab) legacyPolicy(node string) *unstructured.Unstructured {
	l.t.Helper()
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(nncpGVK)
	err := l.c.Get(context.Background(), types.NamespacedName{Name: nncpName(node)}, obj)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		l.t.Fatal(err)
	}
	return obj
}

// applies plays nmstate on a node: it applies the node's policy as it is now
// over what the node had (before), reports the node, and returns what it
// reports.
func (l *networkLab) applies(node string, before *networkState) *networkState {
	l.t.Helper()
	nncp := l.nncp(node)
	if nncp == nil {
		l.t.Fatalf("node %s has no policy to apply", node)
	}
	desired, _, _ := unstructured.NestedMap(nncp.Object, "spec", "desiredState")
	after := asReported(l.t, before, &nodePlan{desired: desired})
	l.enacts(node, "Available", "")
	l.reports(node, after)
	return after
}

// marks tells whether a node's policy makes the main bridge k4all's: it
// counts it among what it made, and puts the marker on it.
func marks(nncp *unstructured.Unstructured) bool {
	if nncp == nil {
		return false
	}
	var made []string
	_ = json.Unmarshal([]byte(nncp.GetAnnotations()[networkMadeAnnotation]), &made)
	ifaces, _, _ := unstructured.NestedSlice(nncp.Object, "spec", "desiredState", "interfaces")
	for _, i := range ifaces {
		iface := i.(map[string]interface{})
		if iface["name"] == mainBridgeName && iface["type"] == nmstateOVSBridge {
			return iface["state"] == "up" && ovsMark(iface, ovsMadeKey) == ovsMadeBridge &&
				slices.Contains(made, ifaceKey(nmstateOVSBridge, mainBridgeName))
		}
	}
	return false
}

// takeOverIs checks where the take-over is: the nodes in taken are taken over
// (Ready, the old policy gone, the rollout's policy marks the bridge), the
// node applying is at work (the old policy still there), and the others wait
// for their turn, Adopted, with their old policy and none of the rollout.
// Every node carries its address on the bridge all along.
func (l *networkLab) takeOverIs(step string, nodes []string, taken map[string]bool, applying string) {
	l.t.Helper()
	t, lab := l.t, l
	b := lab.bridge(mainBridgeName)
	for _, node := range nodes {
		entry := bridgeNode(b, node)
		if !entry.CarriesNodeAddress {
			t.Errorf("%s: %s does not carry the node's address: Cilium's devices would lose the bridge: %+v", step, node, entry)
		}
		switch {
		case taken[node]:
			if entry.Phase != k4allv1alpha1.NetworkPhaseReady || lab.legacyPolicy(node) != nil || !marks(lab.nncp(node)) {
				t.Errorf("%s: %s is taken over: %+v, old policy there %t", step, node, entry, lab.legacyPolicy(node) != nil)
			}
		case node == applying:
			if entry.Phase != k4allv1alpha1.NetworkPhaseApplying || lab.legacyPolicy(node) == nil || !marks(lab.nncp(node)) {
				t.Errorf("%s: %s is being taken over: %+v, old policy there %t", step, node, entry, lab.legacyPolicy(node) != nil)
			}
		default:
			if entry.Phase != k4allv1alpha1.NetworkPhaseAdopted || entry.Reason != k4allv1alpha1.NetworkReasonWaitsForTakeOver ||
				lab.legacyPolicy(node) == nil || lab.nncp(node) != nil {
				t.Errorf("%s: %s waits for its turn: %+v, old policy there %t, new policy there %t", step, node, entry,
					lab.legacyPolicy(node) != nil, lab.nncp(node) != nil)
			}
		}
	}
	want := k4allv1alpha1.NetworkPhaseReady
	if applying != "" {
		want = k4allv1alpha1.NetworkPhaseApplying
	}
	if b.Status.Phase != want {
		t.Errorf("%s: the object is %s (%s), want %s", step, b.Status.Phase, b.Status.Message, want)
	}
}

// A cluster that comes from an older k4all, with features.ovsBridge on: every
// node has the bridge and the policy of that k4all. The operator makes the
// NetworkBridge once, born confirmed, and notes that it decided only when
// the object's status says every node. It changes no node by itself: an
// upgrade writes the policy of nobody's main interface. Once the take-over
// is asked for, it takes the nodes over one at a time, the worker before the
// control planes: one write of a policy per node, which marks the bridge; the
// node's old policy stays until nmstate applied the new one and the node is
// ready, and is deleted then. A node that waits for its turn is Adopted
// (WaitsForTakeOver): nothing waits for it.
func TestMainBridge_SeedAndTakeOverOneNodeAtATime(t *testing.T) {
	nodes := []string{"mb-w1", "mb-c1", "mb-c2"}
	lab := newNetworkLab(t, true, labNode("mb-w1", false), labNode("mb-c1", true), labNode("mb-c2", true))
	lab.clusterConfig(true, nil)
	for _, node := range nodes {
		lab.reports(node, legacyNode(dhcp4))
		lab.legacy(node, policyApplied...)
	}

	requeue := lab.reconcile()

	b := lab.bridge(mainBridgeName)
	if b.Spec.Uplink == nil || !b.Spec.Uplink.DefaultRoute || b.Spec.NodeSelector != nil {
		t.Fatalf("the object: %+v", b.Spec)
	}
	if _, asks := b.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation]; asks {
		t.Fatalf("the object asks for a confirmation: %v", b.Annotations)
	}
	if b.Status.Confirmation != nil {
		t.Errorf("the object waits for a confirmation: %+v", b.Status.Confirmation)
	}
	if mark := lab.seedMark(); mark != "" {
		t.Errorf("the mark %q is written before the object's status said the nodes", mark)
	}
	if requeue <= 0 || requeue > mainBridgeSeedPoll {
		t.Errorf("the seed is looked at again in %s", requeue)
	}

	taken := map[string]bool{}
	check := func(step, applying string) {
		t.Helper()
		lab.takeOverIs(step, nodes, taken, applying)
	}
	lab.asLeft("the first reconcile", nodes...)

	lab.reconcile()
	if mark := lab.seedMark(); mark != seededYes {
		t.Fatalf("the mark is %q once the status says every node, want true", mark)
	}
	// Nobody asked: however often it looks, it writes and deletes nothing.
	for range 3 {
		lab.reconcile()
	}
	lab.asLeft("nobody asked for the take-over", nodes...)
	if found := lab.bridge(mainBridgeName).Annotations[k4allv1alpha1.MainBridgeAsFoundAnnotation]; found != "1" {
		t.Errorf("the generation the object was found at: %q, want 1", found)
	}

	lab.asksTakeOver()
	lab.reconcile()
	if c := meta.FindStatusCondition(lab.bridge(mainBridgeName).Status.Conditions, k4allv1alpha1.NetworkConditionWaitsForTakeOver); c != nil {
		t.Errorf("the object still says it waits to be asked: %+v", c)
	}
	check("asked for", "mb-w1")
	lab.reconcile()
	check("nmstate has not applied the first node yet", "mb-w1")

	for i, node := range nodes {
		lab.applies(node, legacyNode(dhcp4))
		taken[node] = true
		lab.reconcile()
		next := ""
		if i+1 < len(nodes) {
			next = nodes[i+1]
		}
		check("after "+node, next)
	}
	for _, node := range nodes {
		if gen := lab.nncp(node).GetGeneration(); gen != 1 {
			t.Errorf("%s: its policy was written %d times, want once: each write is an apply of nmstate on the node", node, gen)
		}
	}

	// Decided once: the admin removes the bridge, and nothing makes it again.
	if err := lab.c.Delete(context.Background(), lab.bridge(mainBridgeName)); err != nil {
		t.Fatal(err)
	}
	for _, node := range nodes {
		lab.reconcile()
		if absent := absentIn(lab.nncp(node)); !slices.Contains(absent, ifaceKey(nmstateOVSBridge, mainBridgeName)) {
			t.Fatalf("%s: its policy does not remove the bridge: %v", node, absent)
		}
		lab.applies(node, lab.applied(node))
	}
	lab.reconcile()
	lab.reconcile()
	lab.reconcile()
	if err := lab.c.Get(context.Background(), types.NamespacedName{Name: mainBridgeName}, &k4allv1alpha1.NetworkBridge{}); !apierrors.IsNotFound(err) {
		t.Errorf("the removed bridge is there again, or still: %v", err)
	}
	if mark := lab.seedMark(); mark != seededYes {
		t.Errorf("the mark is %q after the removal, want true: it says what was decided once", mark)
	}
}

// applied is what a node reported last.
func (l *networkLab) applied(node string) *networkState {
	l.t.Helper()
	nns := &unstructured.Unstructured{}
	nns.SetGroupVersionKind(nnsGVK)
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: node}, nns); err != nil {
		l.t.Fatal(err)
	}
	current, _, _ := unstructured.NestedMap(nns.Object, "status", "currentState")
	return &networkState{current: current}
}

// A fresh install with features.ovsBridge: no node has a bridge, and no
// policy of an older k4all exists. The same seed makes the NetworkBridge, and
// the rollout gives each node its bridge, one node at a time (before, the
// NodeConfig reconcile wrote every node's policy at once). A node that joins
// later gets it too.
func TestMainBridge_FreshInstall(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("mb-w1", false), labNode("mb-w2", false))
	lab.clusterConfig(true, nil)
	lab.reports("mb-w1", plainNode())
	lab.reports("mb-w2", plainNode())

	lab.reconcile()
	lab.reconcile()

	if mark := lab.seedMark(); mark != seededYes {
		t.Fatalf("the mark is %q, want true", mark)
	}
	if lab.nncp("mb-w1") == nil || lab.nncp("mb-w2") != nil {
		t.Fatalf("one node at a time: mb-w1 has a policy %t, mb-w2 %t", lab.nncp("mb-w1") != nil, lab.nncp("mb-w2") != nil)
	}
	if !marks(lab.nncp("mb-w1")) {
		t.Errorf("the policy of mb-w1 does not make the bridge: %v", lab.nncp("mb-w1").Object["spec"])
	}
	lab.applies("mb-w1", plainNode())
	lab.reconcile()
	lab.applies("mb-w2", plainNode())
	lab.reconcile()
	if b := lab.bridge(mainBridgeName); b.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Fatalf("the object: %s, %+v", b.Status.Phase, b.Status.Nodes)
	}

	joins := labNode("mb-w3", false)
	lab.create(joins)
	t.Cleanup(func() { _ = lab.c.Delete(context.Background(), joins) })
	lab.setReady("mb-w3", true)
	lab.reports("mb-w3", plainNode())
	lab.reconcile()
	if !marks(lab.nncp("mb-w3")) {
		t.Error("a node that joins gets no bridge")
	}
}

// A cluster installed with the bridge whose field was turned off since (an
// older k4all removed nothing then): the nodes that have the bridge are taken
// over, and no other node gets one, now or when it joins.
func TestMainBridge_FieldOffSeedsTheNodesThatHaveIt(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("mb-w1", false), labNode("mb-w2", false))
	lab.clusterConfig(false, map[string]string{k4allv1alpha1.OVSBridgeInstalledAnnotation: seededYes})
	lab.reports("mb-w1", legacyNode(dhcp4))
	lab.legacy("mb-w1", policyApplied...)
	lab.reports("mb-w2", plainNode())

	lab.reconcile()
	lab.reconcile()

	b := lab.bridge(mainBridgeName)
	if b.Spec.NodeSelector == nil || len(b.Spec.NodeSelector.MatchExpressions) != 1 ||
		!slices.Equal(b.Spec.NodeSelector.MatchExpressions[0].Values, []string{"mb-w1"}) {
		t.Fatalf("the object selects %+v, want the node that has the bridge", b.Spec.NodeSelector)
	}
	if mark := lab.seedMark(); mark != seededYes {
		t.Errorf("the mark is %q, want true", mark)
	}
	lab.asLeft("nobody asked for the take-over", "mb-w1")
	lab.asksTakeOver()
	lab.reconcile()
	b = lab.bridge(mainBridgeName)
	if !marks(lab.nncp("mb-w1")) {
		t.Error("the node that has the bridge is not taken over once that is asked for")
	}
	if entry := bridgeNode(b, "mb-w2"); lab.nncp("mb-w2") != nil || entry.Phase != k4allv1alpha1.NetworkPhaseSkipped {
		t.Errorf("the node without the bridge: %+v, a policy %t", entry, lab.nncp("mb-w2") != nil)
	}

	joins := labNode("mb-w3", false)
	lab.create(joins)
	t.Cleanup(func() { _ = lab.c.Delete(context.Background(), joins) })
	lab.setReady("mb-w3", true)
	lab.reports("mb-w3", plainNode())
	lab.applies("mb-w1", legacyNode(dhcp4))
	lab.reconcile()
	lab.reconcile()
	if lab.nncp("mb-w3") != nil {
		t.Error("a node that joins while the field is off gets the bridge")
	}
}

// What the seed does not make: no object on a cluster installed without the
// bridge (the note says so, or the field with no policy of an older k4all),
// and no second decision once one is noted.
func TestMainBridge_SeedsNothing(t *testing.T) {
	for _, tc := range []struct {
		name        string
		field       bool
		annotations map[string]string
		mark        string
	}{
		{"installed without it", false, nil, seededNo},
		{"the note says without, the field was turned on since", true, map[string]string{k4allv1alpha1.OVSBridgeInstalledAnnotation: seededNo}, seededNo},
		{"decided already, with it: the admin removed the bridge", true, map[string]string{k4allv1alpha1.MainBridgeSeededAnnotation: seededYes}, seededYes},
		{"decided already, without", true, map[string]string{k4allv1alpha1.MainBridgeSeededAnnotation: seededNo}, seededNo},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lab := newNetworkLab(t, true, labNode("mb-w1", false))
			lab.clusterConfig(tc.field, tc.annotations)
			lab.reports("mb-w1", plainNode())

			lab.reconcile()
			lab.reconcile()

			if err := lab.c.Get(context.Background(), types.NamespacedName{Name: mainBridgeName}, &k4allv1alpha1.NetworkBridge{}); !apierrors.IsNotFound(err) {
				t.Errorf("the object was made: %v", err)
			}
			if mark := lab.seedMark(); mark != tc.mark {
				t.Errorf("the mark is %q, want %q", mark, tc.mark)
			}
			if lab.nncp("mb-w1") != nil {
				t.Error("the node got a policy")
			}
		})
	}
}

// The take-over is a step of the rollout: it starts on no node while a node
// is busy (a CNI switch here). The nodes stay Adopted, and the object Ready:
// a bridge that waits to be taken over works, and holds nothing.
func TestMainBridge_TakeOverWaitsWhileANodeIsBusy(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("mb-w1", false), labNode("mb-w2", false))
	for _, node := range []string{"mb-w1", "mb-w2"} {
		lab.reports(node, legacyNode(dhcp4))
		lab.legacy(node, policyApplied...)
	}
	b := askedBridge()
	lab.create(&b)
	lab.switches("mb-w2", `{"id":"0a1b2c3d","from":"calico","step":"Pending","bootID":""}`)

	lab.reconcile()

	got := lab.bridge(mainBridgeName)
	if got.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("the object is %s (%s), want Ready", got.Status.Phase, got.Status.Message)
	}
	for _, node := range []string{"mb-w1", "mb-w2"} {
		entry := bridgeNode(got, node)
		if lab.nncp(node) != nil || lab.legacyPolicy(node) == nil {
			t.Fatalf("%s was taken over during a CNI switch", node)
		}
		if entry.Phase != k4allv1alpha1.NetworkPhaseAdopted || entry.Reason != k4allv1alpha1.NetworkReasonWaitsForTakeOver ||
			!strings.Contains(entry.Message, "a CNI switch is in work (node mb-w2)") {
			t.Errorf("%s: %+v", node, entry)
		}
	}

	lab.switches("mb-w2", "")
	lab.reconcile()
	if !marks(lab.nncp("mb-w1")) || lab.nncp("mb-w2") != nil {
		t.Errorf("after the switch: mb-w1 taken over %t, mb-w2 has a policy %t", marks(lab.nncp("mb-w1")), lab.nncp("mb-w2") != nil)
	}
}

// A take-over that nmstate fails leaves everything as it was: the node's
// bridge (nmstate's own rollback), its old policy, and the nodes after it,
// which are not started. A later change of the node first deletes the old
// policy: two policies never say different things of one bridge.
func TestMainBridge_AFailedTakeOverLeavesEverything(t *testing.T) {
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
	lab.reconcile()

	got := lab.bridge(mainBridgeName)
	if entry := bridgeNode(got, "mb-w1"); entry.Phase != k4allv1alpha1.NetworkPhaseFailed || !strings.Contains(entry.Message, "rolled back") {
		t.Errorf("mb-w1: %+v", entry)
	}
	if lab.legacyPolicy("mb-w1") == nil {
		t.Error("the old policy of the node whose take-over failed was deleted")
	}
	if entry := bridgeNode(got, "mb-w2"); lab.nncp("mb-w2") != nil || lab.legacyPolicy("mb-w2") == nil ||
		entry.Phase != k4allv1alpha1.NetworkPhaseAdopted {
		t.Errorf("mb-w2 was started after a failure: %+v, a policy %t", entry, lab.nncp("mb-w2") != nil)
	}

	// The admin changes the bridge: the node's policy is written again, and
	// the old one goes first.
	mtu := int32(1400)
	got.Spec.MTU = &mtu
	lab.update(got)
	lab.reconcile()
	if gen := lab.nncp("mb-w1").GetGeneration(); gen != 2 {
		t.Fatalf("the policy of mb-w1 was not written again (generation %d)", gen)
	}
	if lab.legacyPolicy("mb-w1") != nil {
		t.Error("the node's network was changed again while the policy of the older k4all still named its bridge")
	}
}

// On an install with static addresses, the policy of the older k4all copied
// the NIC's addresses to the bridge while kube-vip had the API VIP there: the
// VIP is among the bridge's static addresses on that node, for ever, whoever
// holds it. The take-over does not carry it on: its policy names the node's
// own address alone, so nmstate takes the VIP off the bridge and kube-vip
// alone says where it is. Nothing else moves: no check of kube-vip runs, as
// for any take-over.
func TestMainBridge_TakeOverLeavesTheAPIVIPToKubeVIP(t *testing.T) {
	lab := newVIPLab(t, haOf(haKubeVIP, "auto"), labNode("mbv-c1", true), labNode("mbv-c2", true))
	pinned := static4("192.0.2.10")
	pinned["address"] = append(pinned["address"].([]interface{}), map[string]interface{}{"ip": labVIP, "prefix-length": int64(32)})
	states := map[string]*networkState{"mbv-c1": legacyNode(pinned), "mbv-c2": legacyNode(static4("192.0.2.11"))}
	for node, state := range states {
		lab.reports(node, state)
		lab.legacy(node, policyApplied...)
	}
	b := askedBridge()
	lab.create(&b)
	lab.reconcile()

	nncp := lab.nncp("mbv-c1")
	if !marks(nncp) || lab.nncp("mbv-c2") != nil {
		t.Fatalf("the take-over starts on the first control plane: its policy %t, the second's %t", marks(nncp), lab.nncp("mbv-c2") != nil)
	}
	if lab.pod("mbv-c1") != nil || lab.pod("mbv-c2") != nil {
		t.Error("a take-over moves no address: nothing is to be checked of kube-vip")
	}
	desired, _, _ := unstructured.NestedMap(nncp.Object, "spec", "desiredState")
	internal := desiredIface(t, &nodePlan{desired: desired}, mainBridgeName, nmstateOVSInterface)
	if got := addresses(internal); !slices.Equal(got, []string{"192.0.2.10/24"}) {
		t.Errorf("the addresses of the bridge in the take-over's policy: %v, want the node's own alone", got)
	}
	if routes, found, _ := unstructured.NestedSlice(desired, "routes", "config"); found {
		t.Errorf("a take-over writes no route: %v", routes)
	}

	lab.applies("mbv-c1", states["mbv-c1"])
	lab.reconcile()
	if lab.legacyPolicy("mbv-c1") != nil {
		t.Error("the old policy, which names the VIP, is still there after the take-over")
	}
	if entry := bridgeNode(lab.bridge(mainBridgeName), "mbv-c1"); entry.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("mbv-c1 after its take-over: %+v", entry)
	}
	lab.reconcile()
	if !marks(lab.nncp("mbv-c2")) {
		t.Error("the second control plane is not taken over after the first")
	}
}

// The policies of an older k4all that say nothing of the node's bridge are
// deleted, and no take-over happens there:
//   - nmstate failed to apply it, and the node has the bridge, up (a node
//     restored with its bridge, k4all#116): the bridge is one made by hand,
//     Adopted. The removed code deleted that policy too; while the bridge is
//     down it stays, as before;
//   - nmstate applied it, and the node has no such bridge any more.
//
// A policy somebody else labelled is not k4all's: it stays, and its bridge
// is Adopted.
func TestMainBridge_PoliciesThatSayNothingOfTheBridge(t *testing.T) {
	down := legacyNodeIn("down", dhcp4)
	for _, tc := range []struct {
		name       string
		conditions [][3]string
		state      *networkState
		labels     map[string]string
		deleted    bool
		phase      string
		reason     string
		policy     bool
	}{
		{name: "failed, the bridge is up", conditions: policyFailed, state: legacyNode(dhcp4), deleted: true,
			phase: k4allv1alpha1.NetworkPhaseAdopted, reason: k4allv1alpha1.NetworkReasonAdopted},
		{name: "failed, the bridge is down", conditions: policyFailed, state: down,
			phase: k4allv1alpha1.NetworkPhaseAdopted, reason: k4allv1alpha1.NetworkReasonAdopted},
		{name: "applied, the bridge is gone: the node gets it as any node", conditions: policyApplied, state: plainNode(), deleted: true,
			phase: k4allv1alpha1.NetworkPhaseApplying, policy: true},
		{name: "not k4all's", conditions: policyApplied, state: legacyNode(dhcp4), labels: map[string]string{managedByLabel: "someone"},
			phase: k4allv1alpha1.NetworkPhaseAdopted, reason: k4allv1alpha1.NetworkReasonAdopted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lab := newNetworkLab(t, true, labNode("mb-w1", false))
			lab.reports("mb-w1", tc.state)
			policy := lab.legacy("mb-w1", tc.conditions...)
			if tc.labels != nil {
				policy.SetLabels(tc.labels)
				lab.update(policy)
			}
			b := seedBridge()
			lab.create(&b)

			lab.reconcile()
			lab.reconcile()

			if deleted := lab.legacyPolicy("mb-w1") == nil; deleted != tc.deleted {
				t.Errorf("the old policy deleted: %t, want %t", deleted, tc.deleted)
			}
			entry := bridgeNode(lab.bridge(mainBridgeName), "mb-w1")
			if entry.Phase != tc.phase || (tc.reason != "" && entry.Reason != tc.reason) {
				t.Errorf("the node: %+v, want %s %s", entry, tc.phase, tc.reason)
			}
			if has := lab.nncp("mb-w1") != nil; has != tc.policy {
				t.Errorf("the node has a policy of the rollout: %t, want %t", has, tc.policy)
			}
		})
	}
}

// A NetworkBridge the admin made under that name and has not confirmed yet
// takes nothing over: its undo would then remove the bridge from the nodes
// (seen in the lab). The nodes say that they wait for the confirmation. Not
// confirmed in time, the object is deleted and the nodes keep their bridge
// and their old policy. Confirmed, the take-over starts.
func TestMainBridge_AnUnconfirmedObjectTakesNothingOver(t *testing.T) {
	setup := func(t *testing.T) *networkLab {
		lab := newNetworkLab(t, true, labNode("mb-w1", false))
		lab.reports("mb-w1", legacyNode(dhcp4))
		lab.legacy("mb-w1", policyApplied...)
		b := askedBridge()
		maps.Copy(b.Annotations, confirmTimeout("2m"))
		lab.create(&b)
		lab.reconcile()
		lab.reconcile()
		entry := bridgeNode(lab.bridge(mainBridgeName), "mb-w1")
		if lab.nncp("mb-w1") != nil || entry.Phase != k4allv1alpha1.NetworkPhaseAdopted ||
			entry.Reason != k4allv1alpha1.NetworkReasonWaitsForTakeOver || !strings.Contains(entry.Message, "once its spec is confirmed") {
			t.Fatalf("before the confirmation: %+v, a policy %t", entry, lab.nncp("mb-w1") != nil)
		}
		return lab
	}
	t.Run("not confirmed: deleted, and the node keeps what it has", func(t *testing.T) {
		lab := setup(t)
		lab.now = lab.now.Add(time.Hour)
		lab.reconcile()
		lab.reconcile()
		lab.reconcile()
		if err := lab.c.Get(context.Background(), types.NamespacedName{Name: mainBridgeName}, &k4allv1alpha1.NetworkBridge{}); !apierrors.IsNotFound(err) {
			t.Fatalf("the unconfirmed object is still there: %v", err)
		}
		if lab.nncp("mb-w1") != nil || lab.legacyPolicy("mb-w1") == nil {
			t.Errorf("the node changed: a policy of the rollout %t, its old policy %t", lab.nncp("mb-w1") != nil, lab.legacyPolicy("mb-w1") != nil)
		}
	})
	t.Run("confirmed: taken over", func(t *testing.T) {
		lab := setup(t)
		b := lab.bridge(mainBridgeName)
		b.Annotations[k4allv1alpha1.NetworkConfirmedGenerationAnnotation] = "1"
		lab.update(b)
		lab.reconcile()
		if !marks(lab.nncp("mb-w1")) {
			t.Error("the confirmed object does not take the node over")
		}
	})
}

// The admin deletes the NetworkBridge while nodes still have it from the
// older k4all: the take-over is finished first, node by node, and only then
// is the bridge removed. No node loses its bridge while the policy of the
// older k4all, which nmstate reports as applied, still names it.
func TestMainBridge_DeleteFirstFinishesTheTakeOver(t *testing.T) {
	nodes := []string{"mb-w1", "mb-w2"}
	lab := newNetworkLab(t, true, labNode("mb-w1", false), labNode("mb-w2", false))
	for _, node := range nodes {
		lab.reports(node, legacyNode(dhcp4))
		lab.legacy(node, policyApplied...)
	}
	b := seedBridge()
	lab.create(&b)
	// A busy node holds the rollout, so that no node is taken over yet.
	lab.switches("mb-w2", `{"id":"0a1b2c3d","from":"calico","step":"Pending","bootID":""}`)
	lab.reconcile()
	if err := lab.c.Delete(context.Background(), lab.bridge(mainBridgeName)); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	got := lab.bridge(mainBridgeName)
	if !strings.Contains(got.Status.Message, "first takes it over") || !strings.Contains(got.Status.Message, "2 left") {
		t.Errorf("the object being deleted says: %q", got.Status.Message)
	}
	if lab.nncp("mb-w1") != nil || lab.nncp("mb-w2") != nil {
		t.Fatal("a node changed while another was busy")
	}
	lab.switches("mb-w2", "")

	// Whenever a policy of the rollout removes the bridge from a node, no
	// policy of the older k4all is left on any node the object selects.
	invariant := func(step string) {
		t.Helper()
		for _, node := range nodes {
			nncp := lab.nncp(node)
			if nncp == nil || !slices.Contains(absentIn(nncp), ifaceKey(nmstateOVSBridge, mainBridgeName)) {
				continue
			}
			for _, other := range nodes {
				if lab.legacyPolicy(other) != nil {
					t.Fatalf("%s: the bridge is removed from %s while %s still has the policy of the older k4all", step, node, other)
				}
			}
		}
	}
	state := map[string]*networkState{}
	for _, node := range nodes {
		lab.reconcile()
		invariant("the take-over of " + node)
		if !marks(lab.nncp(node)) {
			t.Fatalf("%s is not taken over before the removal: %v", node, lab.nncp(node))
		}
		state[node] = lab.applies(node, legacyNode(dhcp4))
	}
	for _, node := range nodes {
		lab.reconcile()
		invariant("the removal from " + node)
		if lab.legacyPolicy(node) != nil {
			t.Fatalf("%s: its old policy is still there when the removal starts", node)
		}
		if !slices.Contains(absentIn(lab.nncp(node)), ifaceKey(nmstateOVSBridge, mainBridgeName)) {
			t.Fatalf("%s: its policy does not remove the bridge: %v", node, absentIn(lab.nncp(node)))
		}
		lab.applies(node, state[node])
	}
	lab.reconcile()
	lab.reconcile()
	lab.reconcile()
	if err := lab.c.Get(context.Background(), types.NamespacedName{Name: mainBridgeName}, &k4allv1alpha1.NetworkBridge{}); !apierrors.IsNotFound(err) {
		t.Errorf("the object is still there once no node has the bridge: %v", err)
	}
}

// A node that has no bridge, and a policy of the older k4all that nmstate
// never applied: the rollout makes the node's bridge, and deletes that policy
// before it writes its own.
func TestMainBridge_TheOldPolicyGoesBeforeTheRolloutWrites(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("mb-w1", false))
	lab.reports("mb-w1", plainNode())
	lab.legacy("mb-w1")
	b := seedBridge()
	lab.create(&b)

	lab.reconcile()

	if lab.nncp("mb-w1") == nil {
		t.Fatal("the node got no policy")
	}
	if lab.legacyPolicy("mb-w1") != nil {
		t.Error("the rollout wrote the node's policy while the policy of the older k4all was still there")
	}
}

// The network reconciler takes part in the lock of the controllers that
// change nodes one at a time: once the operator evicted its own pod, it
// starts nothing.
func TestMainBridge_NothingStartsOnceTheOperatorLeaves(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("mb-w1", false))
	lab.clusterConfig(true, nil)
	lab.reports("mb-w1", legacyNode(dhcp4))
	lab.legacy("mb-w1", policyApplied...)
	lab.r.Lock = &NodeLock{}
	unlock := lab.r.Lock.lock()
	lab.r.Lock.leave()
	unlock()

	lab.reconcile()

	if err := lab.c.Get(context.Background(), types.NamespacedName{Name: mainBridgeName}, &k4allv1alpha1.NetworkBridge{}); !apierrors.IsNotFound(err) {
		t.Errorf("the seed ran: %v", err)
	}
	if lab.nncp("mb-w1") != nil {
		t.Error("a node was started")
	}

	// With the lock free and nobody leaving, it works, and the lock is free
	// again after the reconcile.
	lab.r.Lock = &NodeLock{}
	lab.reconcile()
	lab.asksTakeOver()
	lab.reconcile()
	if !marks(lab.nncp("mb-w1")) {
		t.Error("the node is not taken over")
	}
	if !lab.r.Lock.mu.TryLock() {
		t.Error("the reconcile kept the lock")
	}
}

// On Cilium, a take-over moves no address: it waits for no agent, restarts
// none, and Cilium's devices keep the bridge all along (the object's status
// says that every node carries its address, from the first reconcile).
func TestMainBridge_TakeOverOnCiliumRestartsNoAgent(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("mb-w1", false), labNode("mb-w2", false))
	read := lab.now.Add(-time.Hour)
	lab.managedCilium(mainBridgeName, map[string]time.Time{"devices": read.Add(-time.Hour)})
	agents := []*corev1.Pod{lab.agent("mb-w1", "cilium-mb-w1", read), lab.agent("mb-w2", "cilium-mb-w2", read)}
	for _, node := range []string{"mb-w1", "mb-w2"} {
		lab.reports(node, legacyNode(dhcp4))
		lab.legacy(node, policyApplied...)
	}
	b := askedBridge()
	lab.create(&b)

	for _, node := range []string{"mb-w1", "mb-w2"} {
		lab.reconcile()
		if !marks(lab.nncp(node)) {
			t.Fatalf("%s is not taken over at once: %+v", node, bridgeNode(lab.bridge(mainBridgeName), node))
		}
		for _, n := range lab.bridge(mainBridgeName).Status.Nodes {
			if !n.CarriesNodeAddress {
				t.Errorf("during the take-over of %s, %s does not carry its address: %+v", node, n.Name, n)
			}
		}
		lab.applies(node, legacyNode(dhcp4))
	}
	lab.reconcile()
	if got := lab.bridge(mainBridgeName); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("the object: %s, %+v", got.Status.Phase, got.Status.Nodes)
	}
	for _, agent := range agents {
		if lab.agentGone(agent) {
			t.Errorf("the agent %s was restarted for a take-over", agent.Name)
		}
	}
}

// The network controller runs when the ClusterConfig comes, or is noted as
// installed with the bridge: the seed does not wait for a bridge, a network
// or a node to change.
func TestMainBridge_SeedsWhenTheClusterConfigComes(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("mb-w1", false))
	lab.reports("mb-w1", plainNode())

	mgr, err := ctrl.NewManager(envtestConfig(t), ctrl.Options{
		Scheme: gateScheme(t), Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: ctrlConfigSkipNameValidation(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := (&NetworkReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Lock: &NodeLock{}}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("manager: %v", err)
		}
	}()
	time.Sleep(2 * time.Second)
	if err := lab.c.Get(ctx, types.NamespacedName{Name: mainBridgeName}, &k4allv1alpha1.NetworkBridge{}); !apierrors.IsNotFound(err) {
		t.Fatalf("before any ClusterConfig: %v", err)
	}

	lab.clusterConfig(true, nil)

	err = wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, 30*time.Second, true, func(context.Context) (bool, error) {
		return lab.seedMark() == seededYes && lab.nncp("mb-w1") != nil, nil
	})
	if err != nil {
		t.Fatalf("the seed did not run when the ClusterConfig came: mark %q, %v", lab.seedMark(), err)
	}
}
