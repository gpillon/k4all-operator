package controller

import (
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// What a request asked a node for is on the Node with upgrade-target, and
// stays when the step is given up there: also a pass that cannot read the
// graph does not lead to a second try (#223). It goes with the request, and
// with the end of the step.
func TestClusterUpgrade_AStepGivenUpIsNotAskedAgain(t *testing.T) {
	const target, asked, phase = k4allv1alpha1.NodeUpgradeTargetAnnotation, k4allv1alpha1.NodeUpgradeAskedAnnotation, k4allv1alpha1.NodeUpgradePhaseAnnotation
	for prefix, tc := range map[string]struct{ release, asked string }{
		"gh": {release: "v2.8.3", asked: "v2.8.3 for v2.8.3"},
		"gs": {release: clusterPatch, asked: clusterPatch + " for " + clusterPatch},
	} {
		t.Run(tc.release, func(t *testing.T) {
			b, _ := clusterStepBed(t, prefix)
			cp := prefix + "-cp"
			has := func(when, wantTarget, wantAsked string) {
				t.Helper()
				on := b.node(cp).Annotations
				if on[target] != wantTarget || on[asked] != wantAsked {
					t.Fatalf("%s: upgrade-target %q, upgrade-asked %q, want %q and %q", when, on[target], on[asked], wantTarget, wantAsked)
				}
			}
			ask := func() {
				t.Helper()
				b.target(tc.release)
				for range 3 {
					b.reconcile()
				}
			}
			b.reconcile()
			ask()
			has("asked", tc.release, tc.asked)

			b.report(cp, target, "", phase, "ABANDONED")
			b.reconcile()
			graphs := b.r.Graphs
			b.r.Graphs = staticGraph{nil}
			b.reconcile()
			b.r.Graphs = graphs
			for range 3 {
				b.reconcile()
			}
			has("given up", "", tc.asked)
			if cu := b.reconcile(); cu.Status.Phase != k4allv1alpha1.ClusterUpgradeFailed {
				t.Errorf("%s %q, want Failed", cu.Status.Phase, cu.Status.Message)
			}

			b.target("")
			b.reconcile()
			b.reconcile()
			has("the request is taken back", "", "")
			if b.node(cp).Spec.Unschedulable {
				t.Errorf("%s is still cordoned", cp)
			}
			ask()
			has("asked by a new request", tc.release, tc.asked)
		})
	}
}
