package controller

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/upgradegraph"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Cluster patches in the ClusterUpgrade controller (k4all#300).

// The releases of clusterPatchGraph: the image release, and its two cluster
// patches.
const (
	imageRelease = "v2.8.0"
	clusterPatch = "v2.8.1"
	nextPatch    = "v2.8.2"
)

// clusterPatchGraph is v2.8.0 with two cluster patches, and a node patch
// after them.
func clusterPatchGraph(t *testing.T) *upgradegraph.Graph {
	t.Helper()
	patch := func(version string) map[string]interface{} {
		return map[string]interface{}{"version": version, "imageRelease": imageRelease, "blocked": false,
			"manifest":       "https://github.com/gpillon/k4all/releases/download/" + version + "/k4all-release.yaml",
			"manifestSha256": strings.Repeat("a", 64)}
	}
	doc, _ := json.Marshal(map[string]interface{}{
		"releases": []map[string]interface{}{
			{"version": imageRelease, "kind": "minor", "minFrom": "v2.7.8", "kubernetes": "1.36.6", "crio": "1.36", "fedora": 45},
			{"version": "v2.8.3", "kind": "patch", "minFrom": imageRelease, "kubernetes": "1.36.7", "crio": "1.36", "fedora": 45},
		},
		"clusterPatches": []map[string]interface{}{patch(clusterPatch), patch(nextPatch)},
	})
	g, err := upgradegraph.Parse(doc)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// releaseManifest creates the cluster's ReleaseManifest with that imageTag.
func (b *upgradeTestbed) releaseManifest(imageTag string) *k4allv1alpha1.ReleaseManifest {
	b.t.Helper()
	rm := &k4allv1alpha1.ReleaseManifest{
		ObjectMeta: metav1.ObjectMeta{Name: "k4all"},
		Spec: k4allv1alpha1.ReleaseManifestSpec{
			OSImage:    k4allv1alpha1.OSImageSpec{Name: "k4all-bootc", Repository: "ghcr.io/gpillon", ImageTag: imageTag},
			Components: map[string]k4allv1alpha1.ComponentSpec{"probe": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1"}},
		},
	}
	if err := b.c.Create(context.Background(), rm); err != nil {
		b.t.Fatal(err)
	}
	b.t.Cleanup(func() { _ = b.c.Delete(context.Background(), rm) })
	return rm
}

// setImageTag is a manifest sync as the ClusterUpgrade sees it: the
// ReleaseManifest's imageTag moves.
func (b *upgradeTestbed) setImageTag(rm *k4allv1alpha1.ReleaseManifest, imageTag string) {
	b.t.Helper()
	if err := b.c.Get(context.Background(), client.ObjectKeyFromObject(rm), rm); err != nil {
		b.t.Fatal(err)
	}
	rm.Spec.OSImage.ImageTag = imageTag
	if err := b.c.Update(context.Background(), rm); err != nil {
		b.t.Fatal(err)
	}
}

// The status says which release the nodes run and which release the cluster
// runs: the second one is read from the ReleaseManifest's imageTag.
func TestClusterUpgrade_StatusHasTheNodesReleaseAndTheClustersRelease(t *testing.T) {
	b := newUpgradeTestbed(t, upgradeNode("cu-rel-cp", "bootstrap", imageRelease), upgradeNode("cu-rel-w", "worker", imageRelease))
	b.r.Graphs = staticGraph{clusterPatchGraph(t)}

	// No ReleaseManifest: the cluster's release is the nodes'.
	cu := b.reconcile()
	if cu.Status.NodeRelease != imageRelease || cu.Status.CurrentRelease != imageRelease {
		t.Errorf("nodeRelease %q, currentRelease %q; want %s for both without a ReleaseManifest",
			cu.Status.NodeRelease, cu.Status.CurrentRelease, imageRelease)
	}

	rm := b.releaseManifest(imageRelease)
	b.setImageTag(rm, clusterPatch)
	cu = b.reconcile()
	if cu.Status.NodeRelease != imageRelease || cu.Status.CurrentRelease != clusterPatch {
		t.Errorf("nodeRelease %q, currentRelease %q; want %s and the cluster patch %s",
			cu.Status.NodeRelease, cu.Status.CurrentRelease, imageRelease, clusterPatch)
	}
	if info := cu.Status.CurrentReleaseInfo; info == nil || !info.ClusterPatch || info.Kind != "patch" {
		t.Errorf("currentReleaseInfo = %+v, want a cluster patch of kind patch", info)
	}
	available := map[string]k4allv1alpha1.ReleaseInfo{}
	for _, r := range cu.Status.AvailableReleases {
		available[r.Version] = r
	}
	if _, listed := available[clusterPatch]; listed || len(available) != 2 {
		t.Errorf("availableReleases = %+v, want %s and v2.8.3: %s is synced", cu.Status.AvailableReleases, nextPatch, clusterPatch)
	}
	if next := available[nextPatch]; !next.ClusterPatch || len(next.Path) != 1 || next.Path[0] != nextPatch {
		t.Errorf("availableReleases has %+v, want the cluster patch %s with itself as its path", next, nextPatch)
	}
	if hop := available["v2.8.3"]; hop.ClusterPatch || len(hop.Path) != 1 {
		t.Errorf("availableReleases has %+v, want the node patch v2.8.3, one hop away", hop)
	}
}
