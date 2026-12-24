package controller

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// switches plays a CNI switch: it sets its mark on a Node, or removes it
// (mark "").
func (l *networkLab) switches(node, mark string) {
	l.t.Helper()
	ctx := context.Background()
	n := &corev1.Node{}
	if err := l.c.Get(ctx, types.NamespacedName{Name: node}, n); err != nil {
		l.t.Fatal(err)
	}
	if n.Annotations == nil {
		n.Annotations = map[string]string{}
	}
	if mark == "" {
		delete(n.Annotations, k4allv1alpha1.NodeCNISwitchAnnotation)
	} else {
		n.Annotations[k4allv1alpha1.NodeCNISwitchAnnotation] = mark
	}
	if err := l.c.Update(ctx, n); err != nil {
		l.t.Fatal(err)
	}
}

// A rollout that a CNI switch holds half way says so in a way the upgrade
// side can read without the message (k4all#300, open point 1): the object is
// Pending, and every node that is Pending has the reason NodesBusy. So does a
// network on the bridge, with or without an interface on the nodes: an
// upgrade that waited for one of them would wait for ever, as they wait for
// it.
func TestNetwork_PendingBecauseNodesBusyIsRecognisable(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-w2", false), labNode("net-w3", false))
	for _, node := range []string{"net-w1", "net-w2", "net-w3"} {
		lab.reports(node, plainNode())
	}
	b := testBridge(labBrlab, nics("ens19"))
	lab.create(&b)
	ported := testNetwork("stor", labBrlab, 7, staticAccess("net-w1", "192.168.77.11/24", "net-w2", "192.168.77.12/24", "net-w3", "192.168.77.13/24"))
	lab.create(&ported)
	plain := testNetwork("vms", labBrlab, 100, nil)
	lab.create(&plain)

	// The first node has the change; then a CNI switch begins.
	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	lab.reports("net-w1", bridgedNode("192.168.77.11"))
	lab.switches("net-w3", `{"id":"0a1b2c3d","from":"calico","step":"Pending","bootID":""}`)
	requeue := lab.reconcile()

	const busy = "waits: a CNI switch is in work (node net-w3)"
	if lab.nncp("net-w2") != nil || lab.nncp("net-w3") != nil {
		t.Fatal("a node's network changed during a CNI switch")
	}
	if requeue <= 0 || requeue > nmstatePoll {
		t.Errorf("a rollout that is held is looked at again in %s", requeue)
	}
	got := lab.bridge(labBrlab)
	if got.Status.Phase != k4allv1alpha1.NetworkPhasePending || bridgeNode(got, "net-w1").Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("the bridge: %s, %+v", got.Status.Phase, got.Status.Nodes)
	}
	for _, node := range []string{"net-w2", "net-w3"} {
		if s := bridgeNode(got, node); s.Phase != k4allv1alpha1.NetworkPhasePending || s.Reason != k4allv1alpha1.NetworkReasonNodesBusy || s.Message != busy {
			t.Errorf("the bridge on %s: %+v", node, s)
		}
	}
	for _, name := range []string{"stor", "vms"} {
		n := lab.network(name)
		if n.Status.Phase != k4allv1alpha1.NetworkPhasePending || networkNode(n, "net-w1").Phase != k4allv1alpha1.NetworkPhaseReady {
			t.Errorf("the network %s: %s, %+v", name, n.Status.Phase, n.Status.Nodes)
		}
		for _, node := range []string{"net-w2", "net-w3"} {
			if s := networkNode(n, node); s.Phase != k4allv1alpha1.NetworkPhasePending || s.Reason != k4allv1alpha1.NetworkReasonNodesBusy ||
				!strings.Contains(s.Message, busy) {
				t.Errorf("the network %s on %s: %+v", name, node, s)
			}
		}
	}
	if s := networkNode(lab.network("vms"), "net-w2"); s.Message != "waits for the bridge brlab on this node: "+busy {
		t.Errorf("a network that waits for its bridge: %q", s.Message)
	}

	// The switch is over: the rollout goes on by itself.
	lab.switches("net-w3", "")
	lab.reconcile()
	if lab.nncp("net-w2") == nil {
		t.Fatal("the rollout did not go on after the CNI switch")
	}
	if s := bridgeNode(lab.bridge(labBrlab), "net-w3"); s.Reason != k4allv1alpha1.NetworkReasonWaitsForTurn {
		t.Errorf("the next node: %+v", s)
	}
	if s := networkNode(lab.network("vms"), "net-w3"); s.Reason != k4allv1alpha1.NetworkReasonWaitsForBridge {
		t.Errorf("a network whose bridge waits for its turn: %+v", s)
	}
}
