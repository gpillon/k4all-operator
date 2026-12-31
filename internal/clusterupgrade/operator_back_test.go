package clusterupgrade

import (
	"reflect"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The operator's own update that was taken back makes the ClusterUpgrade
// Failed: with nothing asked for here (k4all-upgrade on a node synced the
// release by itself), and at once while a node still waits for that version.
// The request stays on the node, whose tool ends that sync.
func TestDecide_AnOperatorThatWentBackIsAFailedUpgrade(t *testing.T) {
	const why = "k4all-operator v0.10.1 did not get Ready"
	noTarget := func(kv ...string) Input {
		in := clusterStepInput(t)
		in.Spec = k4allv1alpha1.ClusterUpgradeSpec{}
		if len(kv) > 0 {
			annotate(t, &in, opNode, kv...)
		}
		return in
	}
	succeeded := asked(t, k4allv1alpha1.NodeUpgradeDoneAnnotation, wantedPatch)
	succeeded.ManifestRelease = wantedPatch
	for _, n := range succeeded.Nodes {
		delete(n.Annotations, k4allv1alpha1.NodeUpgradeTargetAnnotation)
		delete(n.Annotations, k4allv1alpha1.NodeUpgradeDoneAnnotation)
	}
	for _, tc := range []struct {
		name  string
		in    Input
		phase k4allv1alpha1.ClusterUpgradePhase
	}{
		{"nothing is asked for", noTarget(), k4allv1alpha1.ClusterUpgradeFailed},
		{"nothing is asked for, and a node syncs", noTarget(k4allv1alpha1.NodeUpgradePhaseAnnotation, hostSync), k4allv1alpha1.ClusterUpgradeFailed},
		{"the cluster step syncs", asked(t, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostSync), k4allv1alpha1.ClusterUpgradeFailed},
		{"the cluster step has not started", asked(t), k4allv1alpha1.ClusterUpgradeProgressing},
		{"the target was reached before", succeeded, k4allv1alpha1.ClusterUpgradeSucceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, actionsBefore := Decide(tc.in)
			if before.Phase == k4allv1alpha1.ClusterUpgradeFailed {
				t.Fatalf("Failed before anything went back: %s", before.Message)
			}
			tc.in.OperatorWentBack = why
			status, actions := Decide(tc.in)
			if status.Phase != tc.phase {
				t.Errorf("phase %s (%s), want %s", status.Phase, status.Message, tc.phase)
			}
			if says := strings.Contains(status.Message, why); says != (tc.phase != k4allv1alpha1.ClusterUpgradeProgressing) {
				t.Errorf("message: %s", status.Message)
			}
			if !reflect.DeepEqual(actions, actionsBefore) {
				t.Errorf("actions = %+v, want the same as before: %+v", actions, actionsBefore)
			}
			c := condition(status, k4allv1alpha1.ConditionFailed)
			if failed := tc.phase == k4allv1alpha1.ClusterUpgradeFailed; c == nil || (c.Status == metav1.ConditionTrue) != failed ||
				failed && c.Reason != k4allv1alpha1.ConditionOperatorWentBack {
				t.Errorf("condition Failed: %+v", c)
			}
		})
	}
}

// When k4all-upgrade stops waiting, its HOLD is what the ClusterUpgrade says.
func TestDecide_TheHoldAfterAnOperatorThatWentBack(t *testing.T) {
	in := asked(t, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostHold,
		k4allv1alpha1.NodeUpgradeMessageAnnotation, "k4all-operator v0.10.1 not running after 45 minutes")
	in.OperatorWentBack = "it went back"
	status, _ := Decide(in)
	if status.Phase != k4allv1alpha1.ClusterUpgradeFailed || !strings.Contains(status.Message, "after 45 minutes") {
		t.Errorf("%s: %s", status.Phase, status.Message)
	}
	if c := condition(status, k4allv1alpha1.ConditionFailed); c == nil || c.Reason != string(k4allv1alpha1.NodeReasonHostHold) {
		t.Errorf("condition Failed: %+v", c)
	}
}
