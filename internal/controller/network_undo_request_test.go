package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
)

// askedUpgrade is a ClusterUpgrade that asked node for a cluster patch at.
func askedUpgrade(node string, at time.Time) *k4allv1alpha1.ClusterUpgrade {
	since := metav1.NewTime(at)
	return &k4allv1alpha1.ClusterUpgrade{Spec: k4allv1alpha1.ClusterUpgradeSpec{TargetRelease: clusterPatch},
		Status: k4allv1alpha1.ClusterUpgradeStatus{Phase: k4allv1alpha1.ClusterUpgradeProgressing,
			Nodes: []k4allv1alpha1.NodeUpgradeStatus{{Name: node, Phase: k4allv1alpha1.NodeUpgradeUpgrading, StartedAt: &since}}}}
}

// An undo goes past a request for a cluster patch only when the node had the
// time to read it and has not started, and when nothing else is in work.
func TestUndoPasses(t *testing.T) {
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	const (
		target, done, phase = k4allv1alpha1.NodeUpgradeTargetAnnotation, k4allv1alpha1.NodeUpgradeDoneAnnotation, k4allv1alpha1.NodeUpgradePhaseAnnotation
		reason              = k4allv1alpha1.NodeUpgradeReasonAnnotation
	)
	long := askedUpgrade("cp", now.Add(-time.Hour))
	failed := func(why k4allv1alpha1.NodeUpgradeReason) *k4allv1alpha1.ClusterUpgrade {
		cu := askedUpgrade("cp", now.Add(-time.Hour))
		cu.Status.Phase = k4allv1alpha1.ClusterUpgradeFailed
		cu.Status.Nodes[0].Phase, cu.Status.Nodes[0].Reason = k4allv1alpha1.NodeUpgradeFailed, why
		return cu
	}
	unknown := askedUpgrade("cp", now)
	unknown.Status.Nodes[0].StartedAt = nil
	before := askedUpgrade("cp", now.Add(-time.Hour))
	before.Status.Nodes[0].Phase = k4allv1alpha1.NodeUpgradeDone
	for name, c := range map[string]struct {
		cu     *k4allv1alpha1.ClusterUpgrade
		cp, w  []string
		passes bool
	}{
		"the node does not answer":             {cu: long, cp: []string{target, clusterPatch}, passes: true},
		"an old mark is no answer":             {cu: long, cp: []string{target, clusterPatch, phase, "ABANDONED"}, passes: true},
		"it waits before it starts":            {cu: long, cp: []string{target, clusterPatch, phase, "PREFLIGHT"}, passes: true},
		"it refused the target":                {cu: failed(k4allv1alpha1.NodeReasonTargetRejected), cp: []string{target, clusterPatch, phase, "HOLD", reason, "TargetRejected"}, passes: true},
		"the time of the request was lost":     {cu: unknown, cp: []string{target, clusterPatch}, passes: true},
		"asked just now":                       {cu: askedUpgrade("cp", now.Add(-2*time.Minute)), cp: []string{target, clusterPatch}},
		"asked, and the status is from before": {cu: before, cp: []string{target, clusterPatch}},
		"it syncs":                             {cu: long, cp: []string{target, clusterPatch, phase, "SYNC"}},
		"its sync stopped":                     {cu: failed(k4allv1alpha1.NodeReasonHostHold), cp: []string{target, clusterPatch, phase, "HOLD"}},
		"it synced":                            {cu: long, cp: []string{target, clusterPatch, done, clusterPatch}},
		"a hop":                                {cu: long, cp: []string{target, "v2.8.3", k4allv1alpha1.NodeUpgradeCordonedAnnotation, "true"}},
		"another node syncs on its own":        {cu: long, cp: []string{target, clusterPatch}, w: []string{phase, "SYNC"}},
		"a CNI switch too":                     {cu: long, cp: []string{target, clusterPatch}, w: []string{k4allv1alpha1.NodeCNISwitchAnnotation, "x"}},
		"node settings too":                    {cu: long, cp: []string{target, clusterPatch}, w: []string{"k4all.magesgate.com/node-settings-step", "x"}},
		"no request":                           {cu: long},
		"no ClusterUpgrade":                    {cp: []string{target, clusterPatch}},
	} {
		node := func(name string, kv []string) corev1.Node {
			n := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{}}}
			for i := 0; i < len(kv); i += 2 {
				n.Annotations[kv[i]] = kv[i+1]
			}
			return n
		}
		nodes := []corev1.Node{node("cp", c.cp), node("w", c.w)}
		if got := undoPasses(c.cu, nodes, now); got != c.passes {
			t.Errorf("%s: %v, want %v", name, got, c.passes)
		}
		if c.passes && networkBusy(c.cu, nodes) == "" && c.cu.Status.Phase == k4allv1alpha1.ClusterUpgradeProgressing {
			t.Errorf("%s: another change does not wait", name)
		}
		if len(c.cp) > 0 && nodes[0].Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation] == "" {
			t.Errorf("%s: the Node read was changed", name)
		}
	}
}

// The undo goes past what is busy, also behind a node whose other change
// waits for it, and never two nodes at once.
func TestDecideRollout_AnUndoPastARequest(t *testing.T) {
	const busy = "node cp is asked for the cluster patch v2.8.1"
	change := func(name string, undo bool) rolloutNode {
		return rolloutNode{name: name, kind: nodeTypeWorker, ready: true, wanted: true, wantHash: "new", nncpHash: "old", nncpState: nncpAvailable,
			revertOnly: undo, pastBusy: undo}
	}
	d := decideRollout([]rolloutNode{change("a", false), change("b", true), change("c", true)}, busy)
	if d.apply != "b" || !d.pastBusy || d.held != busy {
		t.Errorf("apply %q (past %v), held %q", d.apply, d.pastBusy, d.held)
	}
	for name, reason := range map[string]string{"a": k4allv1alpha1.NetworkReasonNodesBusy, "b": k4allv1alpha1.NetworkReasonApplying, "c": k4allv1alpha1.NetworkReasonWaitsForTurn} {
		if s := d.nodes[name]; s.reason != reason {
			t.Errorf("%s: %+v, want %s", name, s, reason)
		}
	}
	held := change("b", true)
	held.pastBusy = false
	if d := decideRollout([]rolloutNode{held}, busy); d.apply != "" || d.nodes["b"].reason != k4allv1alpha1.NetworkReasonNodesBusy {
		t.Errorf("an undo that must wait: apply %q, %+v", d.apply, d.nodes["b"])
	}
	// nmstate works on a: b waits for its turn, not for what is busy.
	at := change("a", false)
	at.nncpState, at.nncpHash = nncpProgressing, at.wantHash
	if d := decideRollout([]rolloutNode{at, change("b", true)}, busy); d.apply != "" {
		t.Errorf("two nodes at once: apply %q", d.apply)
	}
}

// A change that nobody confirmed is undone while a cluster patch is asked of
// a node that does not answer: the change may be why (#188). A sync that
// begins before the write still stops it.
func TestNetwork_AnUndoGoesPastARequestNobodyAnswers(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-w2", false))
	ctx := context.Background()
	lab.reports("net-w1", plainNode())
	lab.reports("net-w2", plainNode())
	kept := testBridge("brlab", nics("ens19"))
	kept.Spec.NodeSelector = hostnameIn("net-w2")
	lab.create(&kept)
	lab.reconcile()
	lab.enacts("net-w2", "Available", "")
	lab.reconcile()
	b := lab.bridge("brlab")
	mtu := int32(9000)
	b.Spec.MTU = &mtu
	b.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation] = "10m"
	lab.update(b)
	lab.reconcile()
	lab.enacts("net-w2", "Available", "")
	lab.reconcile()

	// The upgrade asked net-w2, which the change cut off.
	cu := askedUpgrade("net-w2", lab.now)
	cu.Name = k4allv1alpha1.ClusterUpgradeName
	status := cu.Status
	if err := lab.c.Create(ctx, cu); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lab.c.Delete(context.Background(), cu) })
	cu.Status = status
	if err := lab.c.Status().Update(ctx, cu); err != nil {
		t.Fatal(err)
	}
	says := func(kv ...string) {
		t.Helper()
		n := &corev1.Node{}
		if err := lab.c.Get(ctx, types.NamespacedName{Name: "net-w2"}, n); err != nil {
			t.Fatal(err)
		}
		if n.Annotations == nil {
			n.Annotations = map[string]string{}
		}
		for i := 0; i < len(kv); i += 2 {
			n.Annotations[kv[i]] = kv[i+1]
		}
		if err := lab.c.Update(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	says(k4allv1alpha1.NodeUpgradeTargetAnnotation, clusterPatch, k4allv1alpha1.NodeUpgradePhaseAnnotation, "SYNC")
	lab.now = lab.now.Add(11 * time.Minute)
	lab.reconcile()
	written := lab.generations("net-w2")["net-w2"]
	lab.reconcile()
	s := bridgeNode(lab.bridge("brlab"), "net-w2")
	if lab.generations("net-w2")["net-w2"] != written || s.Reason != k4allv1alpha1.NetworkReasonNodesBusy {
		t.Fatalf("the undo runs during a sync: %+v", s)
	}
	if c := lab.bridge("brlab").Status.Confirmation; c == nil || c.State != confirmationReverting {
		t.Fatalf("after the deadline: %+v", c)
	}

	says(k4allv1alpha1.NodeUpgradePhaseAnnotation, "")
	// The node begins its sync between the decision and the write.
	reader := lab.r.APIReader
	lists := 0
	lab.r.APIReader = listHook{Reader: lab.c, nodes: func() {
		if lists++; lists == 2 {
			says(k4allv1alpha1.NodeUpgradePhaseAnnotation, "SYNC")
		}
	}}
	lab.reconcile()
	lab.r.APIReader = reader
	if lists < 2 || lab.generations("net-w2")["net-w2"] != written {
		t.Fatalf("the undo was written over a sync that had begun (%d reads of the nodes)", lists)
	}

	says(k4allv1alpha1.NodeUpgradePhaseAnnotation, "")
	lab.reconcile()
	if lab.generations("net-w2")["net-w2"] == written {
		t.Fatalf("the undo waits for the request, and the request for the node: %+v", bridgeNode(lab.bridge("brlab"), "net-w2"))
	}
	lab.enacts("net-w2", "Available", "")
	lab.reconcile()
	if c := lab.bridge("brlab").Status.Confirmation; c == nil || c.State != confirmationReverted {
		t.Errorf("the node has the spec of before: %+v", c)
	}
	if clusterupgrade.WaitsForNetwork(cu.Status) {
		t.Error("the test's upgrade waits for the network: the undo would pass anyway")
	}
}

// The change is on the first node when a cluster patch is asked of a node, and
// that one does not answer. The rollout cannot go on, and the change that may
// be why is undone after the repair time.
func TestNetwork_AChangeHalfWayIsUndoneBehindARequest(t *testing.T) {
	const first, second = "net-w1", "net-w2"
	lab := newNetworkLab(t, true, labNode(first, false), labNode(second, false))
	ctx := context.Background()
	b := testBridge("brlab", nics("ens19"))
	for _, node := range []string{first, second} {
		lab.reports(node, plainNode())
	}
	lab.create(&b)
	for _, node := range []string{first, second} {
		lab.reconcile()
		lab.enacts(node, "Available", "")
	}
	lab.reconcile()
	changed := lab.bridge("brlab")
	if changed.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Fatalf("at rest: %s (%s)", changed.Status.Phase, changed.Status.Message)
	}
	mtu := int32(9000)
	changed.Spec.MTU = &mtu
	changed.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation] = "2m"
	lab.update(changed)
	lab.reconcile()

	cu := askedUpgrade(first, lab.now)
	cu.Name = k4allv1alpha1.ClusterUpgradeName
	status := cu.Status
	if err := lab.c.Create(ctx, cu); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lab.c.Delete(context.Background(), cu) })
	cu.Status = status
	if err := lab.c.Status().Update(ctx, cu); err != nil {
		t.Fatal(err)
	}
	n := &corev1.Node{}
	if err := lab.c.Get(ctx, types.NamespacedName{Name: first}, n); err != nil {
		t.Fatal(err)
	}
	if n.Annotations == nil {
		n.Annotations = map[string]string{}
	}
	n.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation] = clusterPatch
	if err := lab.c.Update(ctx, n); err != nil {
		t.Fatal(err)
	}
	lab.enacts(first, "Available", "")
	lab.reconcile()
	if c := lab.bridge("brlab").Status.Confirmation; c == nil || c.State != confirmationWaiting || c.Deadline != nil {
		t.Fatalf("the node had no time to read the request: %+v, want no deadline", c)
	}
	lab.now = lab.now.Add(20 * time.Minute)
	lab.reconcile()
	c := lab.bridge("brlab").Status.Confirmation
	if c == nil || c.State != confirmationWaiting || c.Deadline == nil || !strings.Contains(c.Message, "1 of 2 nodes") {
		t.Fatalf("the node does not answer: %+v, want a deadline", c)
	}
	lab.now = lab.now.Add(networkRepairTimeout + time.Minute)
	for range 3 {
		lab.reconcile()
	}
	if c := lab.bridge("brlab").Status.Confirmation; c == nil || c.State != confirmationReverting {
		t.Errorf("after the repair time: %+v, want the change undone", c)
	}
	if s := bridgeNode(lab.bridge("brlab"), first); s.Reason != k4allv1alpha1.NetworkReasonApplying {
		t.Errorf("%s: %+v, want the undo on its way", first, s)
	}
}

// listHook runs nodes before each list of the Nodes.
type listHook struct {
	client.Reader
	nodes func()
}

func (r listHook) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*corev1.NodeList); ok {
		r.nodes()
	}
	return r.Reader.List(ctx, list, opts...)
}
