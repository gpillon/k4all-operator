package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/upgradegraph"
)

// onlyControlPlane is cu-cp with a worker, and on it app, which can run on the
// worker, pinned, which cannot, and the operator.
func onlyControlPlane(t *testing.T) (b *upgradeTestbed, app, pinned, self *corev1.Pod) {
	cp := upgradeNode("cu-cp", "bootstrap", "v2.5.0")
	cp.Labels = map[string]string{corev1.LabelHostname: "cu-cp"}
	b = newUpgradeTestbed(t, cp, upgradeNode("cu-w", "worker", "v2.5.0"))
	b.reconcile()
	app = b.pod("app")
	pinned = b.createPod("pinned", []metav1.OwnerReference{replicaSet}, func(p *corev1.Pod) {
		p.Spec.NodeSelector = map[string]string{corev1.LabelHostname: "cu-cp"}
	})
	self = b.pod("k4all-operator")
	return b, app, pinned, self
}

// asked is the release that cu-cp was asked to go to.
func (b *upgradeTestbed) asked() string {
	return b.node("cu-cp").Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]
}

// The drain of the only control plane moves what the worker can take, and asks
// for the hop with the rest still there: the pinned pod and the operator.
func TestClusterUpgrade_TheOnlyControlPlaneKeepsWhatFitsNowhereElse(t *testing.T) {
	b, app, pinned, self := onlyControlPlane(t)
	b.targetNextRelease()

	b.reconcile() // cordon
	cu := b.reconcile()
	if !b.evicted(app) || b.evicted(pinned) || b.evicted(self) {
		t.Fatalf("evicted app %v, pinned %v, the operator %v; want app alone", b.evicted(app), b.evicted(pinned), b.evicted(self))
	}
	if msg := cu.Status.Nodes[0].Message; msg != "1 pods left: default/app; 1 stay until the reboot" || b.asked() != "" {
		t.Errorf("message %q, asked for %q", msg, b.asked())
	}

	if err := b.c.Delete(context.Background(), app, client.GracePeriodSeconds(0)); client.IgnoreNotFound(err) != nil {
		t.Fatal(err)
	}
	cu = b.reconcile()
	if b.asked() != nextRelease || b.evicted(pinned) || b.evicted(self) {
		t.Errorf("asked for %q, evicted pinned %v, the operator %v", b.asked(), b.evicted(pinned), b.evicted(self))
	}
	if msg := cu.Status.Nodes[0].Message; !strings.HasSuffix(msg, "stay on the node until its reboot: default/pinned") {
		t.Errorf("message %q", msg)
	}
}

// Every other node is lost while the drain waits for a budget, and with them the
// way to the upgrade graph. The budget can no longer be met: the hop is asked
// for once they are away for readiness.LostAfter, not when the drain times out.
func TestClusterUpgrade_TheOnlyControlPlaneGoesOnWithoutTheOtherNodes(t *testing.T) {
	b, app, _, _ := onlyControlPlane(t)
	labels := map[string]string{"app": "app"}
	b.runningPod(app, labels)
	budget := b.pdb("app", labels, policyv1.PodDisruptionBudgetStatus{ObservedGeneration: 1, DisruptionsAllowed: 1, CurrentHealthy: 2, DesiredHealthy: 1, ExpectedPods: 2})
	b.targetNextRelease()
	b.reconcile() // cordon

	setPDBStatus(t, b.c, budget, policyv1.PodDisruptionBudgetStatus{ObservedGeneration: 1, DisruptionsAllowed: 0, CurrentHealthy: 1, DesiredHealthy: 1, ExpectedPods: 2})
	b.reconcile()
	if b.evicted(app) || b.asked() != "" {
		t.Fatalf("app evicted %v, asked for %q: want the budget to refuse", b.evicted(app), b.asked())
	}

	away := func(ago time.Duration) {
		n := b.node("cu-w")
		for i := range n.Status.Conditions {
			if c := &n.Status.Conditions[i]; c.Type == corev1.NodeReady {
				c.Status, c.LastTransitionTime = corev1.ConditionUnknown, metav1.NewTime(time.Now().Add(-ago))
			}
		}
		if err := b.c.Status().Update(context.Background(), n); err != nil {
			t.Fatal(err)
		}
	}
	b.r.Graphs = unreadableGraph{}
	away(30 * time.Second)
	b.reconcile()
	if b.asked() != "" {
		t.Fatalf("asked for %q half a minute after the worker was lost", b.asked())
	}
	away(3 * time.Minute)
	b.reconcile()
	if b.asked() != nextRelease || b.evicted(app) {
		t.Errorf("asked for %q, app evicted %v", b.asked(), b.evicted(app))
	}
}

// With a second control plane the drain moves every pod, as before: an external
// one counts, as its API server answers too. An external worker is one more node
// that can take pods, and no control plane.
func TestClusterUpgrade_TheOtherNodeOfTheDrain(t *testing.T) {
	controlPlane := func(n *corev1.Node) { metav1.SetMetaDataLabel(&n.ObjectMeta, hooks.ControlPlaneLabel, "") }
	external := func(n *corev1.Node) { n.Annotations[k4allv1alpha1.NodeExternalAnnotation] = labelTrue }
	for name, tc := range map[string]struct {
		other []func(*corev1.Node)
		whole bool
	}{
		"a control plane that k4all-upgrade tells": {whole: true, other: []func(*corev1.Node){
			func(n *corev1.Node) { n.Annotations[k4allv1alpha1.NodeTypeAnnotation] = "control" }}},
		"an external control plane": {whole: true, other: []func(*corev1.Node){external, controlPlane}},
		"an external worker":        {other: []func(*corev1.Node){external}},
	} {
		t.Run(name, func(t *testing.T) {
			b, app, pinned, _ := onlyControlPlane(t)
			n := b.node("cu-w")
			for _, is := range tc.other {
				is(n)
			}
			if err := b.c.Update(context.Background(), n); err != nil {
				t.Fatal(err)
			}
			b.targetNextRelease()
			b.reconcile()
			b.reconcile()
			if !b.evicted(app) || b.evicted(pinned) != tc.whole {
				t.Errorf("evicted app %v, pinned %v; want app, and pinned %v", b.evicted(app), b.evicted(pinned), tc.whole)
			}
		})
	}
}

// unreadableGraph is a graph whose server cannot be reached.
type unreadableGraph struct{}

func (unreadableGraph) Get(context.Context, string) (*upgradegraph.Graph, error) {
	return nil, errors.New("no route to host")
}

func (g unreadableGraph) Reread(ctx context.Context, url string) (*upgradegraph.Graph, error) {
	return g.Get(ctx, url)
}
