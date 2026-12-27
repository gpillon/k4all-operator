package controller

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// k4all-operator#207: a refusal can last for months. The reason of Ready says
// it only when nothing else is in work, so an upgrade waits for the rest.
func TestSetReadySummary_ARefusalHidesNothingInWork(t *testing.T) {
	const (
		installed    = k4allv1alpha1.ComponentStateInstalled
		uninstalling = k4allv1alpha1.ComponentStateUninstalling
	)
	refused := k4allv1alpha1.ComponentStatus{State: installed, Message: uninstallRefusedPrefix + "pools exist"}
	queued := k4allv1alpha1.ComponentStatus{State: installed, Message: uninstallQueuedPrefix + "metallb"}
	for name, tc := range map[string]struct {
		other  k4allv1alpha1.ComponentStatus
		reason string
		waits  bool
		names  string
	}{
		"nothing else":      {k4allv1alpha1.ComponentStatus{State: installed}, uninstallRefusedReason, false, "metallb"},
		"queued behind it":  {queued, uninstallRefusedReason, false, "metallb"},
		"one rolls out":     {k4allv1alpha1.ComponentStatus{State: k4allv1alpha1.ComponentStateInstalling}, componentsUpgradingReason, true, "other"},
		"one is at a step":  {k4allv1alpha1.ComponentStatus{State: k4allv1alpha1.ComponentStateUpgrading}, componentsUpgradingReason, true, "other"},
		"one is going away": {k4allv1alpha1.ComponentStatus{State: uninstalling}, componentsUninstallingReason, true, "other"},
		"one failed":        {k4allv1alpha1.ComponentStatus{State: k4allv1alpha1.ComponentStateFailed}, componentsFailedReason, true, ""},
	} {
		rm := &k4allv1alpha1.ReleaseManifest{}
		rm.Status.Components = map[string]k4allv1alpha1.ComponentStatus{"metallb": refused, "other": tc.other}
		setReadySummary(rm, false, 2)
		ready := meta.FindStatusCondition(rm.Status.Conditions, "Ready")
		if ready.Status != metav1.ConditionFalse || ready.Reason != tc.reason || clusterupgrade.ManifestUnsettled(ready.Reason) != tc.waits {
			t.Errorf("%s: Ready %s/%s, an upgrade waits: %v; want False/%s, %v", name,
				ready.Status, ready.Reason, clusterupgrade.ManifestUnsettled(ready.Reason), tc.reason, tc.waits)
		}
		if !strings.Contains(ready.Message, tc.names) || (tc.names != "" && !strings.Contains(ready.Message, "metallb")) {
			t.Errorf("%s: message %q, want it to name %s and metallb", name, ready.Message, tc.names)
		}
	}
	rm := &k4allv1alpha1.ReleaseManifest{}
	rm.Status.Components = map[string]k4allv1alpha1.ComponentStatus{"other": queued}
	setReadySummary(rm, true, 1)
	if ready := meta.FindStatusCondition(rm.Status.Conditions, "Ready"); ready.Reason != componentsUninstallingReason {
		t.Errorf("queued behind one that goes away: %s, want ComponentsUninstalling", ready.Reason)
	}
}

// A force-resync of all applies the components of the release again. One that
// is kept out of it stays as it is, with the reason.
func TestForceResync_LeavesAKeptComponentAlone(t *testing.T) {
	status := map[string]k4allv1alpha1.ComponentStatus{
		"inside":  {State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: "1", Message: engine.InstalledMessage},
		"refused": {State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: "1", Message: uninstallRefusedPrefix + "pools exist"},
		"queued":  {State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: "1", Message: uninstallQueuedPrefix + "refused"},
		"held":    {State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: "1", Message: cniHeldPrefix + "x"},
	}
	components := map[string]k4allv1alpha1.ComponentSpec{}
	for name := range status {
		components[name] = k4allv1alpha1.ComponentSpec{Type: "unsupported", Version: "1"}
	}
	for _, target := range []string{"all", "refused"} {
		cl := newCluster(t, components, status)
		rm := cl.manifest()
		rm.Annotations = map[string]string{ForceResyncAnnotation: target}
		if err := cl.c.Update(context.Background(), rm); err != nil {
			t.Fatal(err)
		}
		cl.reconcile() // takes the annotation, and applies nothing yet
		after := cl.manifest()
		if after.Annotations[ForceResyncAnnotation] != "" {
			t.Errorf("%s: the annotation is still there", target)
		}
		for name, was := range status {
			st := after.Status.Components[name]
			if name == "inside" && target == "all" {
				if st.State != k4allv1alpha1.ComponentStatePending {
					t.Errorf("%s: %s is %s, want Pending", target, name, st.State)
				}
				continue
			}
			if st.State != was.State || st.Message != was.Message {
				t.Errorf("%s: %s is %s (%s), want it as it was: %s (%s)", target, name, st.State, st.Message, was.State, was.Message)
			}
		}
	}
}
