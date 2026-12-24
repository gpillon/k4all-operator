package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The node-settings rollout and the network rollout take a sync in work as
// busy: the request of a cluster step, or a node in SYNC or HOLD. A HOLD
// with no request and no cordon holds the node settings and not the network:
// it lasts until a person acts, and the undo of a network change nobody
// confirmed must run meanwhile.
func TestUpgradeBusy_ASyncInWork(t *testing.T) {
	const held = "node cp-0 is in HOLD: its upgrade stopped and waits for a person (k4all-upgrade status on the node says why; " +
		"k4all-upgrade resume or clear-hold --abandon there ends it)"
	nodes := func(kv ...string) []corev1.Node {
		return []corev1.Node{*upgradeNode("cp-0", "bootstrap", imageRelease, kv...), *upgradeNode("w-0", "worker", imageRelease)}
	}
	for name, tc := range map[string]struct {
		nodes []corev1.Node
		want  string
		// network is what the network rollout reads when it differs.
		network *string
	}{
		"nothing in work": {nodes: nodes()},
		"the request of a cluster step": {nodes: nodes(k4allv1alpha1.NodeUpgradeTargetAnnotation, clusterPatch),
			want: "node cp-0 is asked for the cluster patch v2.8.1"},
		"the sync runs": {nodes: nodes(k4allv1alpha1.NodeUpgradePhaseAnnotation, "SYNC"),
			want: "node cp-0 syncs a release manifest (SYNC)"},
		"the sync stopped, its request taken back": {nodes: nodes(k4allv1alpha1.NodeUpgradePhaseAnnotation, "HOLD"),
			want: held, network: new(string)},
		"the sync stopped, its request on the node": {nodes: nodes(k4allv1alpha1.NodeUpgradePhaseAnnotation, "HOLD",
			k4allv1alpha1.NodeUpgradeTargetAnnotation, clusterPatch),
			want: "node cp-0 is asked for the cluster patch v2.8.1"},
		"a hop stopped, the node cordoned": {nodes: nodes(k4allv1alpha1.NodeUpgradePhaseAnnotation, "HOLD",
			k4allv1alpha1.NodeUpgradeTargetAnnotation, "v2.8.3", k4allv1alpha1.NodeUpgradeCordonedAnnotation, k4allv1alpha1.NodeCordonedByOperator),
			want: "node cp-0 is in its upgrade hop"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := upgradeBusy(nil, tc.nodes); got != tc.want {
				t.Errorf("upgradeBusy = %q, want %q", got, tc.want)
			}
			want := tc.want
			if tc.network != nil {
				want = *tc.network
			}
			if got := upgradeBusyForNetwork(nil, tc.nodes); got != want {
				t.Errorf("upgradeBusyForNetwork = %q, want %q", got, want)
			}
			// What the network rollout calls: the same, after the CNI switch.
			if got := networkBusy(nil, tc.nodes); got != want {
				t.Errorf("networkBusy = %q, want %q", got, want)
			}
			tc.nodes[1].Annotations[k4allv1alpha1.NodeCNISwitchAnnotation] = "x"
			if got, first := networkBusy(nil, tc.nodes), "a CNI switch is in work (node w-0)"; got != first {
				t.Errorf("networkBusy with a CNI switch = %q, want %q", got, first)
			}
			delete(tc.nodes[1].Annotations, k4allv1alpha1.NodeCNISwitchAnnotation)
			// The caller's nodes are read, not changed.
			if got := upgradeBusy(nil, tc.nodes); got != tc.want {
				t.Errorf("upgradeBusy after the network read them = %q, want %q", got, tc.want)
			}
		})
	}
}
