package controller

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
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

// forceResync sets the annotation and lets one reconcile take it; the next
// one applies.
func (l *cniLab) forceResync(target string) {
	l.t.Helper()
	rm := releaseOf(l.t, l.c)
	rm.Annotations = map[string]string{ForceResyncAnnotation: target}
	if err := l.c.Update(context.Background(), rm); err != nil {
		l.t.Fatal(err)
	}
	l.reconcile()
}

// k4all-operator#207: a force-resync made a component that is kept out of the
// release Skipped, and the ReleaseManifest Ready, with all of it still there.
func TestForceResync_AKeptComponentStaysKept(t *testing.T) {
	lab := newMetalLBLab(t, ciliumCNI, "192.0.2.10")
	createAll(t, lab.c, adminsPool()...)
	lab.setDedicatedIP("")
	lab.reconcileHeld("the IP is cleared")
	lab.wantMetalLBKept("the IP is cleared")

	for _, target := range []string{"all", metallbComponent} {
		lab.forceResync(target)
		lab.reconcile()
		lab.wantMetalLBKept("after the force-resync of " + target)
	}

	// The refusal ends: MetalLB goes, also when a force-resync comes first.
	for _, obj := range adminsPool() {
		if err := lab.c.Delete(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
	}
	lab.forceResync("all")
	lab.reconcile()
	if lab.has(componentObject(metallbComponent)) {
		t.Errorf("MetalLB is still there, its status is %+v", lab.status(metallbComponent))
	}
	if st := lab.status(metallbComponent); st.State != k4allv1alpha1.ComponentStateSkipped {
		t.Errorf("metallb is %s (%s), want Skipped", st.State, st.Message)
	}
	lab.wantReady("MetalLB is gone")
}

// The way back that the docs name for a CNI that is half removed. The
// annotation comes before a reconcile has seen that the removal is over, or
// while it still runs.
func TestForceResync_BringsAHeldCNIBackWithoutAReconcileBetween(t *testing.T) {
	for name, whileHeld := range map[string]bool{"once the removal is over": false, "while it still runs": true} {
		t.Run(name, func(t *testing.T) {
			lab := newCNILab(t, calicoCNI)
			lab.reconcile()
			lab.holdInstallation(true)
			if err := lab.c.Delete(context.Background(), lab.installation()); err != nil {
				t.Fatal(err)
			}
			lab.restart()
			lab.reconcile()
			if !strings.HasPrefix(lab.status(calicoCNI).Message, cniHeldPrefix) {
				t.Fatalf("calico is not held: %+v", lab.status(calicoCNI))
			}
			if whileHeld {
				lab.forceResync(calicoCNI)
				lab.reconcile()
			}
			lab.holdInstallation(false)
			if !whileHeld {
				lab.forceResync(calicoCNI)
			}
			lab.reconcile()
			if !lab.has(lab.installation()) {
				t.Errorf("Calico's Installation is not written again, its status is %+v", lab.status(calicoCNI))
			}
			if got := lab.config().Status.ActiveCNI; got != calicoCNI {
				t.Errorf("status.activeCNI = %q, want calico", got)
			}
		})
	}
}

// A component that waits to be applied again and is then taken out: it was
// Removed with its objects left in the cluster.
func TestReconcileRemoved_UninstallsAPendingComponentThatRuns(t *testing.T) {
	if pendingInstalled(k4allv1alpha1.ComponentStatus{State: k4allv1alpha1.ComponentStatePending}) {
		t.Error("a component that was never applied counts as installed")
	}
	lab := newMetalLBLab(t, ciliumCNI, "192.0.2.10")
	lab.forceResync(metallbComponent)
	if st := lab.status(metallbComponent); st.State != k4allv1alpha1.ComponentStatePending {
		t.Fatalf("metallb is %s, want Pending", st.State)
	}
	lab.editMetalLB(func(s *k4allv1alpha1.ComponentSpec) { s.Management = k4allv1alpha1.ComponentManagementRemoved })
	lab.reconcile()
	if lab.has(componentObject(metallbComponent)) {
		t.Errorf("MetalLB is still there, its status is %+v", lab.status(metallbComponent))
	}
}
