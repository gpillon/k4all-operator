package controller

import (
	"context"
	"encoding/json"
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/upgradegraph"
)

// The node downloads the image of its hop, is drained, and is asked for the hop
// (k4all#356). A Stop takes the request back.
func TestClusterUpgrade_DownloadsTheImageBeforeTheDrain(t *testing.T) {
	const release = "v2.9.0"
	b := newUpgradeTestbed(t, upgradeNode("cu-cp", "bootstrap", "v2.8.6"), upgradeNode("cu-w", "worker", "v2.8.6"))
	doc, _ := json.Marshal(map[string]interface{}{"releases": []map[string]interface{}{
		{"version": "v2.8.6", "kind": "minor", "minFrom": "v2.7.0", "kubernetes": "1.37.1", "crio": "1.37", "fedora": 45},
		{"version": release, "kind": "minor", "minFrom": "v2.8.6", "kubernetes": "1.37.1", "crio": "1.37", "fedora": 45},
	}})
	g, err := upgradegraph.Parse(doc)
	if err != nil {
		t.Fatal(err)
	}
	b.r.Graphs = staticGraph{g}
	setTarget := func(to string) {
		cu := b.reconcile()
		cu.Spec.TargetRelease = to
		if err := b.c.Update(context.Background(), &cu); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(step, download, says, target string, cordoned bool) {
		t.Helper()
		n := b.node("cu-cp")
		got := []string{n.Annotations[k4allv1alpha1.NodeUpgradeDownloadAnnotation],
			n.Annotations[k4allv1alpha1.NodeUpgradeDownloadStateAnnotation], n.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]}
		if got[0] != download || got[1] != says || got[2] != target || n.Spec.Unschedulable != cordoned {
			t.Fatalf("%s: download, its state, target = %q, cordoned = %v", step, got, n.Spec.Unschedulable)
		}
		if other := b.node("cu-w").Annotations[k4allv1alpha1.NodeUpgradeDownloadAnnotation]; other != "" {
			t.Fatalf("%s: cu-w is asked for %s too", step, other)
		}
	}
	answer := func(says string) {
		n := b.node("cu-cp")
		n.Annotations[k4allv1alpha1.NodeUpgradeDownloadStateAnnotation] = says
		if err := b.c.Update(context.Background(), n); err != nil {
			t.Fatal(err)
		}
	}

	setTarget(release)
	b.reconcile()
	expect("asked", release, "", "", false)
	setTarget("") // its first pass still asks
	b.reconcile()
	expect("stopped", "", "", "", false)

	setTarget(release)
	b.reconcile()
	answer(release + " Failed: no space left on device")
	cu := b.reconcile()
	expect("failed", release, release+" Failed: no space left on device", "", false)
	if n := cu.Status.Nodes[0]; n.Reason != k4allv1alpha1.NodeReasonDownloadFailed || n.DownloadStartedAt == nil {
		t.Errorf("status of the node = %+v", n)
	}
	answer(release + " Done")
	b.reconcile()
	expect("the image is there", release, release+" Done", "", true)
	for range 3 {
		b.reconcile()
	}
	expect("drained", "", "", release, true)
}
