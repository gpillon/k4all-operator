package controller

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/external"
)

// A cluster patch with an external node: it is recognised by its operating
// system, gets what k4all-upgrade asks of every Node before the sync node is
// asked, and that never counts as its release. A node that may be k4all's and
// has not reported stops the upgrade until the admin says what it is.
func TestClusterUpgrade_ExternalNode(t *testing.T) {
	ext := upgradeNode("ex-ext", "", "")
	ext.Annotations = nil
	ext.Status.NodeInfo.OSImage, ext.Status.NodeInfo.KubeletVersion = "CachyOS", "v1.36.2"
	b := newUpgradeTestbed(t, upgradeNode("ex-cp", "bootstrap", imageRelease), upgradeNode("ex-w", "worker", imageRelease), ext)
	b.r.Graphs = staticGraph{clusterPatchGraph(t)}
	rm := b.releaseManifest(imageRelease)
	mark := func(name string) [2]string {
		a := b.node(name).Annotations
		return [2]string{a[k4allv1alpha1.NodeTypeAnnotation], a[k4allv1alpha1.NodeReleaseAnnotation]}
	}
	marked := [2]string{k4allv1alpha1.NodeTypeExternal, imageRelease}

	b.reconcile()
	if got := mark("ex-ext"); got != marked {
		t.Fatalf("ex-ext is marked %v, want %v before anything is asked", got, marked)
	}
	b.target(clusterPatch)
	cu := b.reconcile()
	if got := b.node("ex-cp").Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]; got != clusterPatch {
		t.Fatalf("ex-cp has upgrade-target %q, want %s (%s: %s)", got, clusterPatch, cu.Status.Phase, cu.Status.Message)
	}
	b.setImageTag(rm, clusterPatch)
	b.report("ex-cp", k4allv1alpha1.NodeUpgradeDoneAnnotation, clusterPatch)
	b.reconcile()
	cu = b.reconcile()
	if cu.Status.Phase != k4allv1alpha1.ClusterUpgradeSucceeded {
		t.Errorf("phase %s (%s), want Succeeded", cu.Status.Phase, cu.Status.Message)
	}
	for _, n := range cu.Status.Nodes {
		if n.Name == "ex-ext" && (n.Role != "external" || n.Release != "" || !strings.Contains(n.Message, "Kubernetes v1.36.2")) {
			t.Errorf("status of ex-ext: %+v", n)
		}
	}
	expectUntouched(t, b.node("ex-ext"))

	// The admin says that it is a k4all node: what the operator wrote goes,
	// and is no report.
	b.report("ex-ext", k4allv1alpha1.NodeExternalAnnotation, "false")
	cu = b.reconcile()
	if got := mark("ex-ext"); got != [2]string{} {
		t.Errorf("ex-ext keeps the mark %v", got)
	}
	if want := "ex-ext has no k4all.magesgate.com/release annotation"; cu.Status.Phase != k4allv1alpha1.ClusterUpgradeFailed ||
		!strings.Contains(cu.Status.Message, want) || !strings.Contains(cu.Status.Message, "kubectl annotate node ex-ext k4all.magesgate.com/external=true") {
		t.Errorf("phase %s %q, want Failed with %q and what to do", cu.Status.Phase, cu.Status.Message, want)
	}
	b.report("ex-ext", k4allv1alpha1.NodeExternalAnnotation, "true")
	if cu = b.reconcile(); mark("ex-ext") != marked || cu.Status.Phase == k4allv1alpha1.ClusterUpgradeFailed {
		t.Errorf("external again: mark %v, phase %s %q", mark("ex-ext"), cu.Status.Phase, cu.Status.Message)
	}
}

// The network of an external node is not k4all's: no NNCP is written for it,
// the bridge is Ready on the others, and its entry says why.
func TestNetwork_ExternalNodeIsLeftAlone(t *testing.T) {
	ext := labNode("net-ext", false)
	ext.Annotations = map[string]string{k4allv1alpha1.NodeExternalAnnotation: "true"}
	lab := newNetworkLab(t, true, labNode("net-w1", false), ext)
	lab.reports("net-w1", plainNode())
	lab.reports("net-ext", plainNode())
	const bridge = "brlab"
	b := &k4allv1alpha1.NetworkBridge{}
	b.Name = bridge
	lab.create(b)
	for range 4 {
		lab.reconcile()
	}
	if lab.nncp("net-w1") == nil {
		t.Error("net-w1 got no NNCP")
	}
	if lab.nncp("net-ext") != nil {
		t.Error("the external node got an NNCP")
	}
	if on := bridgeNode(lab.bridge(bridge), "net-ext"); on.Phase != k4allv1alpha1.NetworkPhaseSkipped || on.Message != external.LeftAlone {
		t.Errorf("the bridge on net-ext: %+v, want Skipped with the reason", on)
	}
}

func TestExternalNode_FirewallAndType(t *testing.T) {
	n := &corev1.Node{}
	n.Name, n.Status.NodeInfo.OSImage = "ext-0", "CachyOS"
	got := firewallNodeEntry(n, nil, labels.Everything(), nil, nil, "")
	if got.Phase != k4allv1alpha1.FirewallPhaseSkipped || got.Message != external.LeftAlone {
		t.Errorf("firewall entry = %+v, want Skipped with the reason", got)
	}
	if kind := resolveNodeType(n); kind != k4allv1alpha1.NodeTypeExternal {
		t.Errorf("type = %q, want external", kind)
	}
	r := &NodeConfigReconciler{}
	if out, err := r.reconcileOVSBridge(context.Background(), r.Log, n); err != nil || out.message != external.LeftAlone {
		t.Errorf("OVS bridge = %+v, %v; want none, with the reason", out, err)
	}
}
