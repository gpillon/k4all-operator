package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The status follows a sync at once: the controller watches the
// ReleaseManifest's spec. With no upgrade asked for nothing else starts a
// reconcile for minutes, and status.currentRelease would name the release
// before the sync all that time.
func TestClusterUpgrade_TheStatusFollowsTheReleaseManifestAtOnce(t *testing.T) {
	cfg := envtestConfig(t)
	s := gateScheme(t)
	b := newUpgradeTestbed(t, upgradeNode("rw-cp", "bootstrap", imageRelease), upgradeNode("rw-w", "worker", imageRelease))
	rm := b.releaseManifest(imageRelease)

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:     s,
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	})
	if err != nil {
		t.Fatal(err)
	}
	r := &ClusterUpgradeReconciler{Client: mgr.GetClient(), Scheme: s, APIReader: mgr.GetAPIReader(),
		Graphs: staticGraph{clusterPatchGraph(t)}, Self: types.NamespacedName{Namespace: "default", Name: "k4all-operator"}}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = mgr.Start(ctx) }()

	current := func() string {
		cu := &k4allv1alpha1.ClusterUpgrade{}
		if err := b.c.Get(ctx, types.NamespacedName{Name: k4allv1alpha1.ClusterUpgradeName}, cu); err != nil {
			return "(" + err.Error() + ")"
		}
		return cu.Status.CurrentRelease
	}
	waitFor := func(want string, within time.Duration) {
		t.Helper()
		deadline := time.Now().Add(within)
		for current() != want {
			if time.Now().After(deadline) {
				t.Fatalf("status.currentRelease = %q after %s, want %s", current(), within, want)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	// The first reconcile: the ClusterUpgrade is made, with no target.
	if err := b.c.Create(ctx, &k4allv1alpha1.ClusterUpgrade{ObjectMeta: metav1.ObjectMeta{Name: k4allv1alpha1.ClusterUpgradeName}}); err != nil &&
		!strings.Contains(err.Error(), "already exists") {
		t.Fatal(err)
	}
	waitFor(imageRelease, 30*time.Second)

	// A sync: only the ReleaseManifest changes. No Node, no ClusterUpgrade.
	b.setImageTag(rm, clusterPatch)
	waitFor(clusterPatch, 20*time.Second)
}
