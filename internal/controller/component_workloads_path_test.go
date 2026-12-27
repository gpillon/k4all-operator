package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/engine"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/repo"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The rollout check next to the other rules of the reconcile: the backoff
// of failed components, and the steps of an upgradePath
// (gpillon/k4all-operator#176).

// timePasses moves every time in the components' status back by d: the
// reconcile after it runs d later.
func timePasses(t *testing.T, c client.Client, d time.Duration) {
	t.Helper()
	rm := releaseOf(t, c)
	for name, st := range rm.Status.Components {
		st.LastTransitionTime = metav1.NewTime(st.LastTransitionTime.Add(-d))
		if st.Rollout != nil {
			rollout := *st.Rollout
			rollout.Since = metav1.NewTime(rollout.Since.Add(-d))
			st.Rollout = &rollout
		}
		rm.Status.Components[name] = st
	}
	if err := c.Status().Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
}

// brokenChartRepo serves a chart that the API server refuses: every install
// and upgrade of it fails, after Helm has written the revision. downloads
// counts the requests to the repository.
func brokenChartRepo(t *testing.T, name string) (url string, downloads *atomic.Int64) {
	t.Helper()
	dir := t.TempDir()
	ch := &chart.Chart{
		Metadata: &chart.Metadata{APIVersion: chart.APIVersionV2, Name: name, Version: "1.0.0"},
		Templates: []*chart.File{{Name: "templates/configmap.yaml", Data: []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: Not_A_Valid_Name
data:
  a: b
`)}},
	}
	if _, err := chartutil.Save(ch, dir); err != nil {
		t.Fatal(err)
	}
	downloads = &atomic.Int64{}
	files := http.FileServer(http.Dir(dir))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		downloads.Add(1)
		files.ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)
	index, err := repo.IndexDirectory(dir, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := index.WriteFile(filepath.Join(dir, "index.yaml"), 0o644); err != nil {
		t.Fatal(err)
	}
	return srv.URL, downloads
}

// A component that failed is tried again at every reconcile: its backoff
// only sets how soon the reconcile comes back. So a late rollout must not
// bring the reconcile back every ten seconds for as long as it is late: the
// component next to it that failed for another reason would be tried every
// ten seconds too, each time with the downloads of its chart and a new Helm
// revision. A registry that is down gives exactly these two.
//
// The test counts the tries of a broken chart over five minutes of looks at
// a late rollout. Looked at every ten seconds, that was 33 tries. Its own
// backoff allows three. A look once a minute gives six to eight: the
// reconcile also comes back for the backoff of each of the two failed
// components, three times each in five minutes, and those fall on a look
// or next to it.
func TestReconcile_ALateRolloutKeepsTheBackoffOfAFailedComponent(t *testing.T) {
	const brokenChart = "workloads-broken"
	url, downloads := brokenChartRepo(t, brokenChart)
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{
		"probe": webSpec("registry.example/web:no-such-tag"),
		"broken": {
			Type: k4allv1alpha1.ComponentTypeHelm, Namespace: takeoverNamespace, Version: "1.0.0", Repo: url, Chart: brokenChart,
		},
	})
	ensureNamespace(t, c, takeoverNamespace)
	helm := helmAs(t, r.RestConfig, "k4all-operator-test")
	t.Cleanup(func() {
		_, _ = action.NewUninstall(helm).Run("broken")
		_ = os.RemoveAll(filepath.Join(os.TempDir(), "k4all-helm-cache", brokenChart))
	})
	revision := func() int {
		t.Helper()
		last, err := helm.Releases.Last("broken")
		if err != nil {
			t.Fatalf("the helm release of broken: %v", err)
		}
		return last.Version
	}

	// The first reconcile applies both: probe waits, broken fails.
	reconcileRelease(t, r)
	if st := componentOf(t, c, "broken"); st.State != k4allv1alpha1.ComponentStateFailed {
		t.Fatalf("broken is %s (%s), want Failed", st.State, st.Message)
	}
	longAgo(t, c)
	reconcileRelease(t, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateFailed {
		t.Fatalf("probe is %s (%s), want Failed for a late rollout", st.State, st.Message)
	}

	// Five minutes of looks at the late rollout: each reconcile runs when
	// the one before asked for it.
	const watched = 5 * time.Minute
	revisionBefore, downloadsBefore := revision(), downloads.Load()
	var asked time.Duration
	looks := 0
	for asked < watched {
		res := reconcileRelease(t, r)
		if res.RequeueAfter <= 0 || res.RequeueAfter > workloadsLateLook {
			t.Fatalf("RequeueAfter %s with a late rollout, want a look within %s", res.RequeueAfter, workloadsLateLook)
		}
		asked += res.RequeueAfter
		looks++
		timePasses(t, c, res.RequeueAfter)
	}
	tries := revision() - revisionBefore
	t.Logf("%d reconciles in %s: the failed helm component was tried %d times, with %d downloads from its chart repository",
		looks, asked, tries, downloads.Load()-downloadsBefore)
	if most := int(watched/workloadsLateLook) + 2*3; tries > most {
		t.Errorf("the failed component was tried %d times in %s of looks at another component's late rollout, want %d at most",
			tries, asked, most)
	}
}

// webIsGone tells whether the web Deployment is not in the cluster.
func webIsGone(t *testing.T, c client.Client) bool {
	t.Helper()
	err := c.Get(context.Background(), webKey, &appsv1.Deployment{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err != nil
}

// awaitedStepOnEnvtest applies the first step of the upgradePath of
// "probe", which ran webFrom, and leaves it there: Upgrading at webStep,
// its Deployment not rolled out. With running, the component reports the
// version it runs as KubeVirt and CDI do, and that is still webFrom.
func awaitedStepOnEnvtest(t *testing.T, running *runningProbe) (client.Client, *ReleaseReconciler) {
	t.Helper()
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": {
		Type: k4allv1alpha1.ComponentTypeManifest, Version: webTo, Source: versionedWeb(t),
		UpgradePath: []k4allv1alpha1.UpgradeStep{{Version: webStep}},
	}})
	if running != nil {
		r.hookReg = hooks.NewRegistry(c, logr.Discard())
		r.hookReg.Register("probe", running)
	}
	rm := releaseOf(t, c)
	rm.Status.Components = map[string]k4allv1alpha1.ComponentStatus{"probe": {
		State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: webFrom, LastTransitionTime: metav1.Now(),
	}}
	if err := c.Status().Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
	reconcileRelease(t, r)
	expectAtStep(t, c, k4allv1alpha1.ComponentStateUpgrading, "the step applied")
	return c, r
}

// expectAtStep wants "probe" in state at the step of its path, with the
// step's image in the cluster and its rollout still awaited.
func expectAtStep(t *testing.T, c client.Client, state k4allv1alpha1.ComponentState, when string) k4allv1alpha1.ComponentStatus {
	t.Helper()
	st := componentOf(t, c, "probe")
	if st.State != state || st.InstalledVersion != webStep || st.Rollout == nil {
		t.Fatalf("%s: %s at %q (%s), rollout %+v, want %s at the step %s, its rollout awaited",
			when, st.State, st.InstalledVersion, st.Message, st.Rollout, state, webStep)
	}
	if webIsGone(t, c) {
		t.Fatalf("%s: the Deployment is not in the cluster", when)
	}
	if got := webImage(t, c); got != webImageAt(webStep) {
		t.Fatalf("%s: image %s, want the step's: the component left a step whose workloads were not seen rolled out", when, got)
	}
	return st
}

// A step of an upgradePath is applied, and its Deployment is deleted before
// the component runs the step (KubeVirt: virt-operator is deleted before
// the KubeVirt CR is at the step's version). The next step waits for the
// version the component reports, which it will never report: the step
// itself is applied again, with the backoff of a workload that is gone, and
// the path goes on from it when it has run.
func TestReconcile_AStepWhoseWorkloadIsGoneIsAppliedAgain(t *testing.T) {
	running := &runningProbe{version: webFrom, ready: true}
	c, r := awaitedStepOnEnvtest(t, running)
	first := componentOf(t, c, "probe").Rollout.Since
	if err := c.Delete(context.Background(), webDeployment(t, c)); err != nil {
		t.Fatal(err)
	}

	// Right after the apply: named, not applied yet.
	reconcileRelease(t, r)
	st := componentOf(t, c, "probe")
	if !webIsGone(t, c) || st.State != k4allv1alpha1.ComponentStateUpgrading || !strings.Contains(st.Message, "it is not in the cluster") {
		t.Fatalf("gone %t, %s (%s): want the Deployment named as gone, and not applied again at the first look",
			webIsGone(t, c), st.State, st.Message)
	}

	timePasses(t, c, time.Minute)
	first = metav1.NewTime(first.Add(-time.Minute))
	reconcileRelease(t, r)
	st = expectAtStep(t, c, k4allv1alpha1.ComponentStateUpgrading, "a minute later")
	if !st.Rollout.Since.Equal(&first) || st.Rollout.AppliedAgain == nil {
		t.Errorf("applied again: rollout %+v, want the time limit of the first apply (%s), and the apply recorded", st.Rollout, first)
	}

	// The step rolls out, then runs: the path goes on.
	rollOut(t, c, webKey)
	seenTwice(t, c, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateUpgrading || st.InstalledVersion != webStep || st.Rollout != nil {
		t.Fatalf("the step rolled out: %s at %q (%s), rollout %+v, want Upgrading at the step, no rollout", st.State, st.InstalledVersion, st.Message, st.Rollout)
	}
	if got := webImage(t, c); got != webImageAt(webStep) {
		t.Fatalf("image %s before the component runs the step, want the step's", got)
	}
	running.version = webStep
	reconcileRelease(t, r)
	if got := webImage(t, c); got != webImageAt(webTo) {
		t.Fatalf("image %s once the step runs, want the release's", got)
	}
}

// The same step is late (Failed), then its Deployment is deleted: a person
// does that to a Deployment that is stuck. For a Failed component nothing
// asks which version runs, so the next step would be applied while the
// component still runs the version before the step. That is the jump an
// upgradePath is there to prevent: the step is applied again.
func TestReconcile_ALateStepWhoseWorkloadIsGoneDoesNotJumpItsPath(t *testing.T) {
	c, r := awaitedStepOnEnvtest(t, &runningProbe{version: webFrom, ready: true})
	longAgo(t, c)
	reconcileRelease(t, r)
	expectAtStep(t, c, k4allv1alpha1.ComponentStateFailed, "a late step")
	if err := c.Delete(context.Background(), webDeployment(t, c)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		reconcileRelease(t, r)
	}
	st := expectAtStep(t, c, k4allv1alpha1.ComponentStateFailed, "a late step whose Deployment was deleted")
	if !strings.Contains(st.Message, workloadsLatePrefix) {
		t.Errorf("message %q, want the late rollout", st.Message)
	}
}

// k4all-operator#201: KubeVirt was stuck at a step, a person moved it on by
// hand, and then something made the operator apply it again: it put the step
// back, below what ran. The path goes on from what runs now.
func TestReconcile_AStepIsNotPutBackBelowWhatRuns(t *testing.T) {
	const (
		between, above = "v3.5.4", "v3.7.0"
		installing     = k4allv1alpha1.ComponentStateInstalling
	)
	for name, tc := range map[string]struct {
		running runningProbe
		image   string // in the cluster after two reconciles
		state   k4allv1alpha1.ComponentState
		message string
	}{
		"it runs a version after the step": {
			running: runningProbe{version: between, target: between, ready: true}, image: webTo, state: installing},
		"it runs the release's": {
			running: runningProbe{version: webTo, target: webTo, ready: true}, image: webTo, state: installing},
		"it rolls out the release's": { // applied again: an apply that failed half way is finished
			running: runningProbe{version: webFrom, target: webTo}, image: webTo, state: installing},
		"it rolls out another one": {
			running: runningProbe{version: webFrom, target: between}, image: webStep, state: k4allv1alpha1.ComponentStatePending,
			message: pastStepPrefix + webStep + " to " + between + ", which is not of the release: waiting for it to run"},
		"it runs a newer one than the release's": {
			running: runningProbe{version: above, target: above, ready: true}, image: webStep, state: k4allv1alpha1.ComponentStateFailed,
			message: "runs " + above + ", newer than the release's " + webTo + ": not downgrading it"},
		"nothing can be read": {
			running: runningProbe{err: errors.New("no answer")}, image: webStep, state: k4allv1alpha1.ComponentStateUpgrading},
	} {
		t.Run(name, func(t *testing.T) {
			probe := &runningProbe{version: webFrom, ready: true}
			c, r := awaitedStepOnEnvtest(t, probe)
			*probe = tc.running
			askForceResync(t, c)
			for range 2 {
				reconcileRelease(t, r)
			}
			st := componentOf(t, c, "probe")
			if got := webImage(t, c); got != webImageAt(tc.image) {
				t.Errorf("image %s, want %s", got, webImageAt(tc.image))
			}
			if st.State != tc.state || !strings.Contains(st.Message, tc.message) {
				t.Errorf("probe is %s (%s), want %s with %q", st.State, st.Message, tc.state, tc.message)
			}
			// Without it, nobody would know that it is in the cluster.
			if st.InstalledVersion != tc.image {
				t.Errorf("installedVersion %q, want %s", st.InstalledVersion, tc.image)
			}
		})
	}
}

func askForceResync(t *testing.T, c client.Client) {
	t.Helper()
	rm := releaseOf(t, c)
	rm.Annotations = map[string]string{ForceResyncAnnotation: "all"}
	if err := c.Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
}

// The version that a person moved it to never gets ready: after the time of a
// rollout the component is Failed, with that version in the message, and one
// Event. When it runs after all, the path goes on.
func TestReconcile_AVersionByHandThatNeverRunsIsFailed(t *testing.T) {
	const byHand = "v3.5.4"
	probe := &runningProbe{version: webFrom, ready: true}
	c, r := awaitedStepOnEnvtest(t, probe)
	rec := events.NewFakeRecorder(10)
	r.Recorder = rec
	longAgo(t, c) // the step itself was late: its time is not the one of what a person did
	*probe = runningProbe{version: webFrom, target: byHand}
	askForceResync(t, c)
	reconcileRelease(t, r)
	timePasses(t, c, workloadsWait+time.Minute) // Pending for another reason, for a long time
	for range 2 {
		reconcileRelease(t, r)
	}
	waiting := componentOf(t, c, "probe")
	if waiting.State != k4allv1alpha1.ComponentStatePending {
		t.Fatalf("probe is %s (%s), want Pending", waiting.State, waiting.Message)
	}
	// One answer that does not come: the step is not put back.
	probe.err = errors.New("etcdserver: request timed out")
	reconcileRelease(t, r)
	probe.err = nil
	if st := componentOf(t, c, "probe"); st.State != waiting.State || st.Message != waiting.Message {
		t.Errorf("after a read that failed probe is %s (%s), want it as it was", st.State, st.Message)
	}
	// Nobody looked while a node was upgraded: it has its whole time again.
	timePasses(t, c, workloadsWait+time.Minute)
	rm := releaseOf(t, c)
	engine.SetReadyCondition(rm, metav1.ConditionFalse, pausedReason, "a node is upgraded")
	if err := c.Status().Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
	reconcileRelease(t, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStatePending {
		t.Errorf("after the pause probe is %s (%s), want Pending", st.State, st.Message)
	}
	recordedEvents(rec)
	timePasses(t, c, workloadsWait+time.Minute)
	for range 2 {
		reconcileRelease(t, r)
	}
	st := componentOf(t, c, "probe")
	if want := "it does not run after 10 minutes"; st.State != k4allv1alpha1.ComponentStateFailed ||
		!strings.Contains(st.Message, byHand) || !strings.Contains(st.Message, want) {
		t.Errorf("probe is %s (%s), want Failed, naming %s and %q", st.State, st.Message, byHand, want)
	}
	if ready := readyOf(t, c); !strings.HasSuffix(ready.Reason, "Failed") {
		t.Errorf("Ready %s (%s), want ComponentsFailed", ready.Reason, ready.Message)
	}
	if got := recordedEvents(rec); len(got) != 1 || !strings.HasPrefix(got[0], "Warning RolloutLate probe: ") {
		t.Errorf("Events %q, want one Warning RolloutLate", got)
	}
	*probe = runningProbe{version: byHand, target: byHand, ready: true}
	reconcileRelease(t, r)
	if got := webImage(t, c); got != webImageAt(webTo) {
		t.Errorf("image %s once it runs, want the release's", got)
	}
	recordedEvents(rec)
	rollOut(t, c, webKey)
	seenTwice(t, c, r)
	if got := recordedEvents(rec); len(got) != 1 || !strings.HasPrefix(got[0], "Normal RolloutComplete probe: ") {
		t.Errorf("Events %q, want the one that answers RolloutLate", got)
	}
}

// Between two steps of its path a component is in the cluster, whatever it
// failed at: out of the release its hook is asked. Its status had no version
// any more, and it was Skipped with all of it running.
func TestReconcile_WhatFailsBetweenTwoStepsIsStillInstalled(t *testing.T) {
	for name, tc := range map[string]struct {
		running runningProbe // once the step's workloads run
		message string
	}{
		"it runs a newer version than the release's": {
			running: runningProbe{version: "v3.7.0", ready: true}, message: "newer than the release's"},
		"its values cannot be prepared": {
			running: runningProbe{version: webStep, ready: true, values: errors.New("no answer")}, message: "preparing values failed"},
	} {
		t.Run(name, func(t *testing.T) {
			probe := &guardedRunning{runningProbe: runningProbe{version: webFrom, ready: true}}
			c, r := awaitedStepOnEnvtest(t, &probe.runningProbe)
			r.hookReg.Register("probe", probe)
			probe.runningProbe = tc.running
			rollOut(t, c, webKey)
			seenTwice(t, c, r)
			reconcileRelease(t, r)
			st := componentOf(t, c, "probe")
			if st.State != k4allv1alpha1.ComponentStateFailed || !strings.Contains(st.Message, tc.message) || st.InstalledVersion != webStep {
				t.Fatalf("probe is %s at %q (%s), want Failed at the step, with %q", st.State, st.InstalledVersion, st.Message, tc.message)
			}
			probeFeature(t, c, false)
			reconcileRelease(t, r)
			if st := componentOf(t, c, "probe"); probe.asked == 0 || !strings.HasPrefix(st.Message, uninstallRefusedPrefix) {
				t.Errorf("asked %d times, probe is %s (%s), want the refusal", probe.asked, st.State, st.Message)
			}
			// Back, and what runs is not at the step: it is waited for.
			probe.runningProbe = runningProbe{version: webFrom, ready: true}
			probeFeature(t, c, true)
			reconcileRelease(t, r)
			if got := webImage(t, c); got != webImageAt(webStep) {
				t.Errorf("image %s while %s runs, want the step's", got, webFrom)
			}
			probe.version = webStep
			reconcileRelease(t, r)
			if got := webImage(t, c); got != webImageAt(webTo) {
				t.Errorf("image %s once the step runs, want the release's", got)
			}
		})
	}
}

// Values that cannot be prepared: nothing was applied, so the component is
// still at the step, and that is what comes next.
func TestReconcile_AStepSurvivesValuesThatCannotBePrepared(t *testing.T) {
	probe := &runningProbe{version: webFrom, ready: true}
	c, r := awaitedStepOnEnvtest(t, probe)
	probe.values = errors.New("no answer")
	askForceResync(t, c)
	for range 2 {
		reconcileRelease(t, r)
	}
	if st := expectAtStep(t, c, k4allv1alpha1.ComponentStateFailed, "the values fail"); !strings.Contains(st.Message, "no answer") {
		t.Errorf("message %q, want the reason", st.Message)
	}
	probe.values = nil
	reconcileRelease(t, r)
	expectAtStep(t, c, k4allv1alpha1.ComponentStateUpgrading, "the values are there again")
}

// Whatever applies a component again while it is at a step that was not
// seen rolled out applies that step, not the next one. The component here
// reports no version, so only the rollout holds it at the step.
func TestReconcile_AnAwaitedStepIsNotLeft(t *testing.T) {
	const note = `apiVersion: v1
kind: ConfigMap
metadata:
  namespace: ` + webNamespace + `
  name: note
`
	// with gives the component other inputs: one more manifest, or none.
	with := func(t *testing.T, c client.Client, manifests ...string) {
		t.Helper()
		spec := releaseOf(t, c).Spec.Components["probe"]
		spec.InlineManifests = manifests
		setProbe(t, c, spec)
	}
	goesOn := func(t *testing.T, c client.Client, r *ReleaseReconciler) {
		t.Helper()
		rollOut(t, c, webKey)
		seenTwice(t, c, r)
		reconcileRelease(t, r)
		if got := webImage(t, c); got != webImageAt(webTo) {
			t.Fatalf("image %s after the step rolled out, want the release's", got)
		}
	}

	t.Run("other inputs", func(t *testing.T) {
		c, r := awaitedStepOnEnvtest(t, nil)
		with(t, c, note)
		t.Cleanup(func() {
			_ = c.Delete(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: webNamespace, Name: "note"}})
		})
		reconcileRelease(t, r)
		expectAtStep(t, c, k4allv1alpha1.ComponentStateUpgrading, "other inputs at a step that waits")
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: webNamespace, Name: "note"}, &corev1.ConfigMap{}); err != nil {
			t.Fatalf("the new inputs were not applied: %v", err)
		}
		goesOn(t, c, r)
	})

	t.Run("other inputs, late", func(t *testing.T) {
		c, r := awaitedStepOnEnvtest(t, nil)
		longAgo(t, c)
		reconcileRelease(t, r)
		expectAtStep(t, c, k4allv1alpha1.ComponentStateFailed, "a late step")
		with(t, c, note)
		t.Cleanup(func() {
			_ = c.Delete(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: webNamespace, Name: "note"}})
		})
		reconcileRelease(t, r)
		st := expectAtStep(t, c, k4allv1alpha1.ComponentStateUpgrading, "other inputs at a late step")
		if time.Since(st.Rollout.Since.Time) > time.Minute {
			t.Errorf("rollout %+v, want the time limit of the new apply", st.Rollout)
		}
		goesOn(t, c, r)
	})

	t.Run("an apply that fails", func(t *testing.T) {
		c, r := awaitedStepOnEnvtest(t, nil)
		with(t, c, "kind: [not a manifest")
		reconcileRelease(t, r)
		st := expectAtStep(t, c, k4allv1alpha1.ComponentStateFailed, "the step applied again with a manifest that cannot be read")
		if strings.Contains(st.Message, workloadsLatePrefix) {
			t.Fatalf("message %q, want the error of the apply", st.Message)
		}
		with(t, c)
		reconcileRelease(t, r)
		expectAtStep(t, c, k4allv1alpha1.ComponentStateUpgrading, "the manifest taken back")
		goesOn(t, c, r)
	})

	// The component's hook is asked before the step is applied again, as
	// before any apply. While it refuses, the component stays at the step.
	t.Run("the hook refuses", func(t *testing.T) {
		c, r := awaitedStepOnEnvtest(t, nil)
		guard := &guardedProbe{refuses: "a gate is on"}
		r.hookReg = hooks.NewRegistry(c, logr.Discard())
		r.hookReg.Register("probe", guard)
		with(t, c, note)
		t.Cleanup(func() {
			_ = c.Delete(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: webNamespace, Name: "note"}})
		})
		for range 2 {
			reconcileRelease(t, r)
		}
		st := expectAtStep(t, c, k4allv1alpha1.ComponentStateFailed, "the hook refuses the step")
		if want := "not applying " + webStep + ": a gate is on"; st.Message != want {
			t.Errorf("message %q, want %q", st.Message, want)
		}
		err := c.Get(context.Background(), types.NamespacedName{Namespace: webNamespace, Name: "note"}, &corev1.ConfigMap{})
		if !apierrors.IsNotFound(err) {
			t.Fatalf("the new inputs were applied over the hook's refusal (%v)", err)
		}
		if guard.asked != webStep {
			t.Errorf("the hook was asked for %q, want the step %s", guard.asked, webStep)
		}
		guard.refuses = ""
		reconcileRelease(t, r)
		expectAtStep(t, c, k4allv1alpha1.ComponentStateUpgrading, "the hook lets the step go")
		goesOn(t, c, r)
	})

	t.Run("force-resync", func(t *testing.T) {
		c, r := awaitedStepOnEnvtest(t, nil)
		if err := c.Delete(context.Background(), webDeployment(t, c)); err != nil {
			t.Fatal(err)
		}
		rm := releaseOf(t, c)
		rm.Annotations = map[string]string{ForceResyncAnnotation: "probe"}
		if err := c.Update(context.Background(), rm); err != nil {
			t.Fatal(err)
		}
		reconcileRelease(t, r) // takes the annotation
		reconcileRelease(t, r)
		expectAtStep(t, c, k4allv1alpha1.ComponentStateUpgrading, "force-resync at a step that waits")
		goesOn(t, c, r)
	})
}

// guardedProbe is a hook that refuses an upgrade step while refuses is set
// (hooks.UpgradeGuard), and keeps the version it was last asked for.
type guardedProbe struct {
	hooks.BaseHook
	refuses string
	asked   string
}

func (g *guardedProbe) UpgradeBlocked(
	_ context.Context, spec k4allv1alpha1.ComponentSpec, _ string, _ k4allv1alpha1.ClusterConfigSpec,
) (string, error) {
	g.asked = spec.Version
	return g.refuses, nil
}

// A step of an upgradePath waits for its rollout (Upgrading) when a node
// upgrade pauses the operator. Its time limit starts again after the pause,
// as that of an Installing component does.
func TestReconcile_APauseGivesAnUpgradeStepItsTimeAgain(t *testing.T) {
	c, r := awaitedStepOnEnvtest(t, &runningProbe{version: webFrom, ready: true})
	ctx := context.Background()
	hop := func(on bool) {
		t.Helper()
		node := &corev1.Node{}
		if err := c.Get(ctx, types.NamespacedName{Name: "hopping-step"}, node); err != nil {
			t.Fatal(err)
		}
		node.Annotations = map[string]string{}
		if on {
			node.Annotations[UpgradeInProgressAnnotation] = "v2.8.0->v2.8.1"
		}
		if err := c.Update(ctx, node); err != nil {
			t.Fatal(err)
		}
	}
	nodeOnEnvtest(t, c, "hopping-step", corev1.ConditionTrue)
	hop(true)
	reconcileRelease(t, r)
	if ready := readyOf(t, c); ready.Reason != pausedReason {
		t.Fatalf("Ready reason %s, want %s while a node upgrades", ready.Reason, pausedReason)
	}
	longAgo(t, c)
	hop(false)
	reconcileRelease(t, r)
	st := componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateUpgrading || st.Rollout == nil || time.Since(st.Rollout.Since.Time) > time.Minute {
		t.Fatalf("after the pause: %s (%s), rollout %+v, want Upgrading with the time limit started again", st.State, st.Message, st.Rollout)
	}
}
