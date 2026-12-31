package controller

import (
	"context"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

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

// setStatus gives a component another status, as an earlier reconcile left it.
func (l *cniLab) setStatus(name string, edit func(*k4allv1alpha1.ComponentStatus)) {
	l.t.Helper()
	rm := releaseOf(l.t, l.c)
	st := rm.Status.Components[name]
	edit(&st)
	rm.Status.Components[name] = st
	if err := l.c.Status().Update(context.Background(), rm); err != nil {
		l.t.Fatal(err)
	}
}

// What a component waits for, or failed at, does not say that it is gone: out
// of the release its hook is asked, and it is uninstalled when that lets it
// go. It was Skipped, or Removed, with all of it still running.
func TestReconcile_AComponentThatRunsIsNotLeftBehind(t *testing.T) {
	for name, was := range map[string]k4allv1alpha1.ComponentStatus{
		"an apply of it failed":      {State: k4allv1alpha1.ComponentStateFailed, InstalledVersion: "v1", Message: "no answer"},
		"it is between two steps":    {State: k4allv1alpha1.ComponentStateUpgrading, InstalledVersion: "v1", Message: "waiting"},
		"it is to be applied again":  {State: k4allv1alpha1.ComponentStatePending, InstalledVersion: "v1", Message: "force resync requested"},
		"its downgrade was refused":  {State: k4allv1alpha1.ComponentStateFailed, InstalledVersion: "v1", Message: downgradeRefusedPrefix + "x"},
		"it is Installed, no hash":   {State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: "v1"},
		"its version is not written": {State: k4allv1alpha1.ComponentStateInstalled},
	} {
		t.Run(name, func(t *testing.T) {
			lab := newMetalLBLab(t, ciliumCNI, "192.0.2.10")
			createAll(t, lab.c, adminsPool()...)
			lab.setStatus(metallbComponent, func(st *k4allv1alpha1.ComponentStatus) { *st = was })
			lab.setDedicatedIP("")
			lab.reconcile()
			st := lab.status(metallbComponent)
			if st.State != k4allv1alpha1.ComponentStateInstalled || !strings.HasPrefix(st.Message, uninstallRefusedPrefix) {
				t.Errorf("with the admin's pools: %s (%s), want it kept, with the refusal", st.State, st.Message)
			}
			for _, obj := range adminsPool() {
				if err := lab.c.Delete(context.Background(), obj); err != nil {
					t.Fatal(err)
				}
			}
			lab.setStatus(metallbComponent, func(st *k4allv1alpha1.ComponentStatus) { *st = was })
			lab.editMetalLB(func(s *k4allv1alpha1.ComponentSpec) { s.Management = k4allv1alpha1.ComponentManagementRemoved })
			lab.reconcile()
			if lab.has(componentObject(metallbComponent)) {
				t.Errorf("management Removed: MetalLB is still there, its status is %+v", lab.status(metallbComponent))
			}
		})
	}
}

// The force-resync of a kept component is not lost: it is applied when it is
// back in the release, with the inputs of that time. With no hash in its
// status it was adopted, and what changed meanwhile was never written.
func TestForceResync_AKeptComponentIsAppliedWhenItIsBack(t *testing.T) {
	lab := newMetalLBLab(t, ciliumCNI, "192.0.2.10")
	createAll(t, lab.c, adminsPool()...)
	lab.setDedicatedIP("")
	lab.reconcileHeld("the IP is cleared")
	lab.forceResync("all")
	lab.reconcile()
	lab.wantMetalLBKept("after the force-resync")

	added := componentObject("metallb-added")
	t.Cleanup(func() { _ = lab.c.Delete(context.Background(), added) })
	lab.editMetalLB(func(s *k4allv1alpha1.ComponentSpec) {
		s.InlineManifests = append(s.InlineManifests, "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: "+added.Name+"\n  namespace: "+added.Namespace+"\n")
	})
	lab.setDedicatedIP("192.0.2.10")
	lab.installMetalLB()
	if !lab.has(added) {
		t.Error("what the release added to MetalLB meanwhile is not in the cluster")
	}
	if st := lab.status(metallbComponent); st.AppliedHash == "" || st.AppliedHash == applyAgainHash {
		t.Errorf("appliedHash %q after the apply", st.AppliedHash)
	}
	lab.wantReady("MetalLB is back")
}

// A component that the release does not list any more has nothing to be
// applied from: Pending, it held Ready for good.
func TestForceResync_LeavesAComponentAloneThatTheReleaseDoesNotList(t *testing.T) {
	gone := k4allv1alpha1.ComponentStatus{State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: "1"}
	cl := newCluster(t, map[string]k4allv1alpha1.ComponentSpec{}, map[string]k4allv1alpha1.ComponentStatus{"gone": gone})
	rm := cl.manifest()
	rm.Annotations = map[string]string{ForceResyncAnnotation: "all"}
	if err := cl.c.Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
	cl.reconcile()
	if st := cl.manifest().Status.Components["gone"]; st.State != gone.State {
		t.Errorf("gone is %s (%s), want it as it was", st.State, st.Message)
	}
}

// guardedRunning reports the version it runs, and refuses its uninstall.
type guardedRunning struct {
	runningProbe
	asked int
}

func (p *guardedRunning) UninstallBlocked(context.Context, string) (string, error) {
	p.asked++
	return "a VM exists", nil
}

// probeFeature turns the feature of the component "probe" on or off.
func probeFeature(t *testing.T, c client.Client, on bool) {
	t.Helper()
	spec := releaseOf(t, c).Spec.Components["probe"]
	if spec.FeatureGate = "virt"; on {
		spec.FeatureGate = ""
	}
	setProbe(t, c, spec)
}

// A component that is kept between two steps of its path does not jump one
// when it is back: the step was applied, and what runs has not got there.
func TestReconcile_AComponentKeptBetweenTwoStepsJumpsNone(t *testing.T) {
	for name, resync := range map[string]bool{"off and on": false, "a force-resync meanwhile": true} {
		t.Run(name, func(t *testing.T) {
			probe := &guardedRunning{runningProbe: runningProbe{version: webFrom, ready: true}}
			c, r := awaitedStepOnEnvtest(t, &probe.runningProbe)
			r.hookReg.Register("probe", probe)
			probe.ready = false
			rollOut(t, c, webKey)
			seenTwice(t, c, r)
			if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateUpgrading || st.Rollout != nil {
				t.Fatalf("probe is %s, rollout %+v, want it between two steps", st.State, st.Rollout)
			}
			probeFeature(t, c, false)
			reconcileRelease(t, r)
			if st := componentOf(t, c, "probe"); probe.asked == 0 || !strings.HasPrefix(st.Message, uninstallRefusedPrefix) {
				t.Fatalf("asked %d times, probe is %s (%s), want the refusal", probe.asked, st.State, st.Message)
			}
			if resync {
				rm := releaseOf(t, c)
				rm.Annotations = map[string]string{ForceResyncAnnotation: "all"}
				if err := c.Update(context.Background(), rm); err != nil {
					t.Fatal(err)
				}
				reconcileRelease(t, r)
			}
			probeFeature(t, c, true)
			for range 3 {
				reconcileRelease(t, r)
			}
			if got := webImage(t, c); got != webImageAt(webStep) {
				t.Errorf("image %s while %s runs, want the step's", got, probe.version)
			}
			probe.version, probe.ready = webStep, true
			reconcileRelease(t, r)
			if got := webImage(t, c); got != webImageAt(webTo) {
				t.Errorf("image %s once the step runs, want the release's", got)
			}
		})
	}
}
