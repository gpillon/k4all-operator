package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The node-settings rollout and the network rollout take a sync in work as
// busy (upgradeBusy is what both read): the request of a cluster step, or a
// node in SYNC or HOLD.
func TestUpgradeBusy_ASyncInWork(t *testing.T) {
	nodes := func(kv ...string) []corev1.Node {
		return []corev1.Node{*upgradeNode("cp-0", "bootstrap", imageRelease, kv...), *upgradeNode("w-0", "worker", imageRelease)}
	}
	for name, tc := range map[string]struct {
		nodes []corev1.Node
		want  string
	}{
		"nothing in work": {nodes: nodes()},
		"the request of a cluster step": {nodes: nodes(k4allv1alpha1.NodeUpgradeTargetAnnotation, clusterPatch),
			want: "node cp-0 is asked for the cluster patch v2.8.1"},
		"the sync runs": {nodes: nodes(k4allv1alpha1.NodeUpgradePhaseAnnotation, "SYNC"),
			want: "node cp-0 syncs a release manifest (SYNC)"},
		"the sync stopped": {nodes: nodes(k4allv1alpha1.NodeUpgradePhaseAnnotation, "HOLD"),
			want: "node cp-0 is in HOLD"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := upgradeBusy(nil, tc.nodes); got != tc.want {
				t.Errorf("upgradeBusy = %q, want %q", got, tc.want)
			}
		})
	}
}
