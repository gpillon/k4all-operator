package controller

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/engine"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/repo"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// gpillon/k4all-operator#176: a component said Installed, and the release
// Ready, when the apply returned, before the pods of what was applied ran.
// A release whose image cannot be pulled was Ready, and k4all-upgrade, which
// waits for the components to be Installed, said DONE.
//
// These tests run the release reconcile on a real API server (envtest). It
// runs no controller, so a Deployment has no status until a test writes one:
// the test is the Deployment controller, and decides when a rollout ends.

const (
	webNamespace = "workloads-probe"
	webName      = "web"
)

// stillChanging is the reason of a Ready condition that is False while a
// component waits for its rollout. It is the reason of the components on
// their upgrade path, on purpose: k4all-upgrade (RECONCILE_ENDED_REASONS)
// and the ClusterUpgrade (clusterupgrade.ManifestUnsettled) know it as "the
// reconcile ended, components still change", and take a reason they do not
// know as no answer. Written out here: a rename must fail these tests.
const stillChanging = componentsUpgradingReason

var webKey = types.NamespacedName{Namespace: webNamespace, Name: webName}

// webManifest is a Deployment of one replica running image.
func webManifest(image string) string {
	return `apiVersion: apps/v1
kind: Deployment
metadata:
  name: ` + webName + `
  namespace: ` + webNamespace + `
spec:
  replicas: 1
  selector:
    matchLabels:
      app: web
  template:
    metadata:
      labels:
        app: web
    spec:
      containers:
        - name: web
          image: ` + image + `
`
}

// webSpec is a manifest component whose one object is the web Deployment.
func webSpec(image string) k4allv1alpha1.ComponentSpec {
	return k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1.0.0", InlineManifests: []string{webManifest(image)},
	}
}

// releaseOnEnvtest creates a ClusterConfig and a ReleaseManifest with
// components, none of them applied yet, and removes the web Deployment and
// its pods at the end.
func releaseOnEnvtest(t *testing.T, components map[string]k4allv1alpha1.ComponentSpec) (client.Client, *ReleaseReconciler) {
	t.Helper()
	cfg := envtestConfig(t)
	s := gateScheme(t)
	c, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ensureNamespace(t, c, webNamespace)
	cc := &k4allv1alpha1.ClusterConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "k4all-cluster-config"},
		Spec: k4allv1alpha1.ClusterConfigSpec{
			Networking: k4allv1alpha1.NetworkingConfig{CNI: k4allv1alpha1.CNIConfig{Type: "calico"}},
		},
	}
	rm := &k4allv1alpha1.ReleaseManifest{
		ObjectMeta: metav1.ObjectMeta{Name: "k4all"},
		Spec:       k4allv1alpha1.ReleaseManifestSpec{Components: components},
	}
	for _, obj := range []client.Object{cc, rm} {
		if err := c.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Delete(context.Background(), obj) })
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_ = c.Delete(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: webNamespace, Name: webName}})
		_ = c.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(webNamespace), client.GracePeriodSeconds(0))
		_ = c.DeleteAllOf(ctx, &corev1.ConfigMap{}, client.InNamespace(webNamespace))
	})
	return c, &ReleaseReconciler{Client: c, Scheme: s, RestConfig: cfg, Log: logr.Discard()}
}

func reconcileRelease(t *testing.T, r *ReleaseReconciler) ctrl.Result {
	t.Helper()
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "k4all"}})
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	return res
}

func releaseOf(t *testing.T, c client.Client) *k4allv1alpha1.ReleaseManifest {
	t.Helper()
	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "k4all"}, rm); err != nil {
		t.Fatal(err)
	}
	return rm
}

func componentOf(t *testing.T, c client.Client, name string) k4allv1alpha1.ComponentStatus {
	t.Helper()
	return releaseOf(t, c).Status.Components[name]
}

func readyOf(t *testing.T, c client.Client) metav1.Condition {
	t.Helper()
	ready := meta.FindStatusCondition(releaseOf(t, c).Status.Conditions, "Ready")
	if ready == nil {
		t.Fatal("the ReleaseManifest has no Ready condition")
	}
	return *ready
}

func webDeployment(t *testing.T, c client.Client) *appsv1.Deployment {
	t.Helper()
	d := &appsv1.Deployment{}
	if err := c.Get(context.Background(), webKey, d); err != nil {
		t.Fatalf("the web Deployment: %v", err)
	}
	return d
}

// rollOut is the Deployment controller ending the rollout of key: it has
// seen the last spec, and every replica is of it and available.
func rollOut(t *testing.T, c client.Client, key types.NamespacedName) {
	t.Helper()
	d := &appsv1.Deployment{}
	if err := c.Get(context.Background(), key, d); err != nil {
		t.Fatal(err)
	}
	n := ptr.Deref(d.Spec.Replicas, 1)
	d.Status = appsv1.DeploymentStatus{
		ObservedGeneration: d.Generation, Replicas: n, UpdatedReplicas: n, ReadyReplicas: n, AvailableReplicas: n,
	}
	if err := c.Status().Update(context.Background(), d); err != nil {
		t.Fatal(err)
	}
}

// podDown is a pod of the web Deployment restarting later: the Deployment
// controller has seen the spec, and no replica is available.
func podDown(t *testing.T, c client.Client) {
	t.Helper()
	d := webDeployment(t, c)
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: 1, UpdatedReplicas: 1, UnavailableReplicas: 1}
	if err := c.Status().Update(context.Background(), d); err != nil {
		t.Fatal(err)
	}
}

// imageCannotBePulled is what the cluster shows for an image that does not
// exist: the Deployment controller created the pod, and its container waits.
func imageCannotBePulled(t *testing.T, c client.Client, image string) {
	t.Helper()
	ctx := context.Background()
	podDown(t, c)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: webNamespace, Name: "web-5d4f8-x2x9q", Labels: map[string]string{"app": "web"}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: image}}},
	}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status = corev1.PodStatus{
		Phase: corev1.PodPending,
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: "web", Image: image,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}},
		}},
	}
	if err := c.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
}

// byHand changes the web Deployment's replicas as another field manager. An
// apply of the component takes the field back (server-side apply, forced):
// while the replicas stay, the component was not applied again.
func byHand(t *testing.T, c client.Client, replicas int32) {
	t.Helper()
	d := webDeployment(t, c)
	d.Spec.Replicas = ptr.To(replicas)
	if err := c.Update(context.Background(), d, client.FieldOwner("by-hand")); err != nil {
		t.Fatal(err)
	}
}

func appliedAgain(t *testing.T, c client.Client, byHandReplicas int32) bool {
	t.Helper()
	return ptr.Deref(webDeployment(t, c).Spec.Replicas, 1) != byHandReplicas
}

// seenTwice is the two looks that end a rollout: the reconcile now, which
// sees the workloads rolled out for the first time, and the next one, ten
// seconds later. The test does not wait: it moves the first look back.
func seenTwice(t *testing.T, c client.Client, r *ReleaseReconciler) {
	t.Helper()
	reconcileRelease(t, r)
	aLookAgo(t, c, workloadsSettle)
	reconcileRelease(t, r)
}

// aLookAgo moves the look that first saw a rollout complete back by ago.
func aLookAgo(t *testing.T, c client.Client, ago time.Duration) {
	t.Helper()
	rm := releaseOf(t, c)
	for name, st := range rm.Status.Components {
		if st.Rollout == nil || st.Rollout.RolledOutSince == nil {
			continue
		}
		st.Rollout.RolledOutSince = ptr.To(metav1.NewTime(st.Rollout.RolledOutSince.Add(-ago)))
		rm.Status.Components[name] = st
	}
	if err := c.Status().Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
}

// longAgo moves the apply of "probe" back past the time limit of its
// rollout.
func longAgo(t *testing.T, c client.Client) {
	const name = "probe"
	t.Helper()
	rm := releaseOf(t, c)
	st := rm.Status.Components[name]
	if st.Rollout == nil {
		t.Fatalf("%s waits for no rollout (%s: %s)", name, st.State, st.Message)
	}
	st.Rollout.Since = metav1.NewTime(time.Now().Add(-workloadsWait - time.Minute))
	rm.Status.Components[name] = st
	if err := c.Status().Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
}

// A manifest component with no upgradePath: applied without an error, it is
// not Installed, and the release not Ready, until its Deployment is rolled
// out. The reconcile does not wait for it: it comes back.
func TestReconcile_AComponentIsInstalledOnlyWhenItsWorkloadsAreRolledOut(t *testing.T) {
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": webSpec("registry.example/web:v1")})
	rec := events.NewFakeRecorder(10)
	r.Recorder = rec

	start := time.Now()
	res := reconcileRelease(t, r)
	if took := time.Since(start); took > time.Minute {
		t.Errorf("the reconcile took %s: it must not wait for the rollout", took)
	}

	st := componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateInstalling {
		t.Fatalf("applied, its Deployment not rolled out: %s (%s), want Installing", st.State, st.Message)
	}
	want := k4allv1alpha1.WorkloadReference{Kind: "Deployment", Namespace: webNamespace, Name: webName}
	if st.Rollout == nil || len(st.Rollout.Workloads) != 1 || st.Rollout.Workloads[0] != want {
		t.Errorf("rollout %+v, want the web Deployment", st.Rollout)
	}
	if !strings.Contains(st.Message, "deployment "+webNamespace+"/"+webName+": ") {
		t.Errorf("message %q does not name the workload it waits for", st.Message)
	}
	if st.InstalledVersion != "v1.0.0" || st.AppliedHash == "" {
		t.Errorf("version %q, hash %q: want what was applied, so nothing applies it again", st.InstalledVersion, st.AppliedHash)
	}
	if ready := readyOf(t, c); ready.Status != metav1.ConditionFalse || ready.Reason != stillChanging ||
		!strings.Contains(ready.Message, "probe") {
		t.Errorf("Ready = %s %s %q, want False, %s, naming probe", ready.Status, ready.Reason, ready.Message, stillChanging)
	}
	if !clusterupgrade.ManifestUnsettled(stillChanging) {
		t.Errorf("the ClusterUpgrade takes the reason %s as a settled release", stillChanging)
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > 30*time.Second {
		t.Errorf("RequeueAfter %s: the reconcile should come back soon to look at the rollout", res.RequeueAfter)
	}

	// Still not rolled out: nothing changes, and nothing is applied again.
	byHand(t, c, 2)
	res = reconcileRelease(t, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalling {
		t.Fatalf("still not rolled out: %s (%s), want Installing", st.State, st.Message)
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > 30*time.Second {
		t.Errorf("RequeueAfter %s: each look at the rollout should ask for the next one soon", res.RequeueAfter)
	}
	if appliedAgain(t, c, 2) {
		t.Error("the component was applied again while its rollout was awaited")
	}

	rollOut(t, c, webKey)
	seenTwice(t, c, r)
	st = componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateInstalled || st.Message != engine.InstalledMessage || st.Rollout != nil {
		t.Fatalf("rolled out: %s (%s), rollout %+v, want Installed and no rollout", st.State, st.Message, st.Rollout)
	}
	if ready := readyOf(t, c); ready.Status != metav1.ConditionTrue || ready.Message != "1/1 components installed" {
		t.Errorf("Ready = %s %q, want True, 1/1 components installed", ready.Status, ready.Message)
	}
	if appliedAgain(t, c, 2) {
		t.Error("the component was applied again when its rollout ended")
	}
	// A rollout that ends in time is no news.
	if got := recordedEvents(rec); len(got) != 0 {
		t.Errorf("Events of a rollout that ended in time: %q, want none", got)
	}
}

// An apply that changes no workload has no rollout to wait for, only the
// second look: the component is Installed ten seconds after the reconcile
// that applied it.
func TestReconcile_AnApplyThatChangesNoWorkloadIsInstalledAtTheSecondLook(t *testing.T) {
	spec := webSpec("registry.example/web:v1")
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": spec})
	reconcileRelease(t, r)
	rollOut(t, c, webKey)
	seenTwice(t, c, r)

	// The same Deployment under a spec that hashes differently.
	spec.Custom = map[string]string{"note": "changed"}
	setProbe(t, c, spec)
	reconcileRelease(t, r)
	st := componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateInstalling || st.Message != workloadsWaitingPrefix+workloadsSettling ||
		st.Rollout == nil || st.Rollout.RolledOutSince == nil {
		t.Fatalf("applied, the Deployment did not change: %s (%s), rollout %+v, want Installing until the second look",
			st.State, st.Message, st.Rollout)
	}

	aLookAgo(t, c, workloadsSettle)
	reconcileRelease(t, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalled || st.Rollout != nil {
		t.Fatalf("the second look: %s (%s), rollout %+v, want Installed", st.State, st.Message, st.Rollout)
	}
}

// The case of the issue: an image that does not exist. The component is not
// Installed and the release not Ready; the message names the workload and
// the pod's reason. After the time limit it is Failed, still without a new
// apply, and when the pod runs after all it is Installed by itself.
func TestReconcile_AnImageThatDoesNotExistIsNotInstalledAndHealsByItself(t *testing.T) {
	const image = "registry.example/web:no-such-tag"
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": webSpec(image)})
	rec := events.NewFakeRecorder(10)
	r.Recorder = rec
	reconcileRelease(t, r)
	imageCannotBePulled(t, c, image)
	byHand(t, c, 1) // the marker of appliedAgain; same replicas, another manager

	reconcileRelease(t, r)
	st := componentOf(t, c, "probe")
	wantWaits := "deployment " + webNamespace + "/" + webName + ": 0 of 1 updated replicas are available; " +
		"pod web-5d4f8-x2x9q: container web: ImagePullBackOff (image " + image + ")"
	if st.State != k4allv1alpha1.ComponentStateInstalling || st.Message != workloadsWaitingPrefix+wantWaits {
		t.Fatalf("%s: %q\nwant Installing: %q", st.State, st.Message, workloadsWaitingPrefix+wantWaits)
	}
	if ready := readyOf(t, c); ready.Status != metav1.ConditionFalse {
		t.Errorf("Ready = %s (%s), want False while the image cannot be pulled", ready.Status, ready.Message)
	}

	// Past the time limit.
	longAgo(t, c)
	res := reconcileRelease(t, r)
	st = componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateFailed || st.Message != "rollout not complete after 10 minutes: "+wantWaits {
		t.Fatalf("after the time limit: %s: %q\nwant Failed: rollout not complete after 10 minutes: %s", st.State, st.Message, wantWaits)
	}
	if st.Rollout == nil || st.InstalledVersion != "v1.0.0" {
		t.Errorf("rollout %+v, version %q: a late rollout is still looked at", st.Rollout, st.InstalledVersion)
	}
	if ready := readyOf(t, c); ready.Status != metav1.ConditionFalse || ready.Reason != componentsFailedReason {
		t.Errorf("Ready = %s %s, want False, ComponentsFailed", ready.Status, ready.Reason)
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > resyncInterval {
		t.Errorf("RequeueAfter %s: the reconcile should come back to look at the rollout", res.RequeueAfter)
	}
	// One Warning Event says so, with the component's message; none before.
	if got, want := recordedEvents(rec), []string{"Warning RolloutLate probe: rollout not complete after 10 minutes: " + wantWaits}; !reflect.DeepEqual(got, want) {
		t.Errorf("Events when the rollout goes late: %q, want %q", got, want)
	}
	failedAt := st.LastTransitionTime

	// Still late: it stays Failed since the same time, and is not applied
	// again (an apply would not make the image exist).
	byHand(t, c, 3)
	reconcileRelease(t, r)
	st = componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateFailed || !st.LastTransitionTime.Equal(&failedAt) {
		t.Fatalf("still late: %s since %s, want Failed since %s", st.State, st.LastTransitionTime, failedAt)
	}
	if appliedAgain(t, c, 3) {
		t.Error("a component whose rollout is late was applied again")
	}
	if got := recordedEvents(rec); len(got) != 0 {
		t.Errorf("Events at a later look at a late rollout: %q, want none", got)
	}

	// The image is pushed, the pod runs.
	rollOut(t, c, webKey)
	seenTwice(t, c, r)
	st = componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateInstalled || st.Message != engine.InstalledMessage || st.Rollout != nil {
		t.Fatalf("the pod runs: %s (%s), rollout %+v, want Installed", st.State, st.Message, st.Rollout)
	}
	if ready := readyOf(t, c); ready.Status != metav1.ConditionTrue {
		t.Errorf("Ready = %s (%s), want True", ready.Status, ready.Message)
	}
	if appliedAgain(t, c, 3) {
		t.Error("the component was applied again to heal")
	}
	// One Normal Event says that it ended after all.
	got := recordedEvents(rec)
	if len(got) != 1 || !strings.HasPrefix(got[0], "Normal RolloutComplete probe: its workloads are rolled out, ") {
		t.Errorf("Events when the late rollout ends: %q, want one Normal RolloutComplete", got)
	}
	reconcileRelease(t, r)
	if got := recordedEvents(rec); len(got) != 0 {
		t.Errorf("Events once Installed: %q, want none", got)
	}
}

// The time limit, at its edge: 10 minutes from the apply, not before.
func TestWorkloadsWaiting_FailsOnlyPastTheTimeLimit(t *testing.T) {
	applied := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	status := func() *k4allv1alpha1.ComponentStatus {
		return &k4allv1alpha1.ComponentStatus{
			State:              k4allv1alpha1.ComponentStateInstalling,
			LastTransitionTime: metav1.NewTime(applied),
			Rollout:            &k4allv1alpha1.ComponentRollout{Since: metav1.NewTime(applied)},
		}
	}
	for _, c := range []struct {
		after time.Duration
		late  bool
	}{{0, false}, {workloadsWait, false}, {workloadsWait + time.Second, true}, {24 * time.Hour, true}} {
		st := status()
		late := workloadsWaiting(st, workloadsLook{waits: "deployment a/b: 0 of 1 replicas are updated"}, applied.Add(c.after), workloadsWait)
		wantState := k4allv1alpha1.ComponentStateInstalling
		wantMessage := "applied, rollout not complete: deployment a/b: 0 of 1 replicas are updated"
		wantSince := applied
		if c.late {
			wantState = k4allv1alpha1.ComponentStateFailed
			wantMessage = "rollout not complete after 10 minutes: deployment a/b: 0 of 1 replicas are updated"
			wantSince = applied.Add(c.after)
		}
		if late != c.late || st.State != wantState || st.Message != wantMessage || !st.LastTransitionTime.Time.Equal(wantSince) {
			t.Errorf("%s after the apply: late %t, %s since %s: %q\nwant late %t, %s since %s: %q",
				c.after, late, st.State, st.LastTransitionTime.Time, st.Message, c.late, wantState, wantSince, wantMessage)
		}
	}

	// Rolled out past the time limit, the second look still to come: that
	// is not late. A rollout that was late stays late until that look.
	st := status()
	if workloadsWaiting(st, workloadsLook{settling: true, waits: workloadsSettling}, applied.Add(time.Hour), workloadsWait) ||
		st.State != k4allv1alpha1.ComponentStateInstalling || st.Message != workloadsWaitingPrefix+workloadsSettling {
		t.Errorf("rolled out an hour after the apply, looking again: %s: %q, want Installing", st.State, st.Message)
	}
	st = status()
	st.State = k4allv1alpha1.ComponentStateFailed
	if !workloadsWaiting(st, workloadsLook{settling: true, waits: workloadsSettling}, applied.Add(time.Hour), workloadsWait) ||
		st.State != k4allv1alpha1.ComponentStateFailed || !st.LastTransitionTime.Time.Equal(applied) ||
		st.Message != workloadsLatePrefix+"10 minutes: "+workloadsSettling {
		t.Errorf("late, then rolled out, looking again: %s since %s: %q, want Failed since %s",
			st.State, st.LastTransitionTime.Time, st.Message, applied)
	}

	// A step of an upgradePath, and a hook that waits, keep their words in
	// front; and what is in front is found again at the next look.
	for _, front := range []string{
		upgradeStepApplied(webStep, webTo), hookWaitingPrefix + "the CRD is not served yet", hookFailedPrefix + "boom",
	} {
		for _, after := range []time.Duration{time.Minute, time.Hour} {
			st := status()
			st.Message = front
			workloadsWaiting(st, workloadsLook{waits: "deployment a/b: 0 of 1 replicas are updated"}, applied.Add(after), workloadsWait)
			if !strings.HasPrefix(st.Message, front+"; ") || workloadsBase(st.Message) != front {
				t.Errorf("%q, %s after the apply: message %q, base %q", front, after, st.Message, workloadsBase(st.Message))
			}
		}
	}
	for message, want := range map[string]string{
		"":                                    "",
		engine.InstalledMessage:               engine.InstalledMessage,
		workloadsWaitingPrefix + "x":          "",
		workloadsLatePrefix + "10 minutes: x": "",
	} {
		if got := workloadsBase(message); got != want {
			t.Errorf("workloadsBase(%q) = %q, want %q", message, got, want)
		}
	}
}

// An Installed component stays Installed when a pod of it restarts later (a
// node reboot, a drain during a later upgrade): the rollout is looked at
// only after an apply. Nor does a rollout left in an Installed status start
// it again.
func TestReconcile_AnInstalledComponentDoesNotLeaveInstalledWhenItsPodRestarts(t *testing.T) {
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": webSpec("registry.example/web:v1")})
	reconcileRelease(t, r)
	rollOut(t, c, webKey)
	seenTwice(t, c, r)
	installed := componentOf(t, c, "probe")
	if installed.State != k4allv1alpha1.ComponentStateInstalled {
		t.Fatalf("%s (%s), want Installed", installed.State, installed.Message)
	}

	podDown(t, c)
	for range 2 {
		reconcileRelease(t, r)
		st := componentOf(t, c, "probe")
		if st.State != k4allv1alpha1.ComponentStateInstalled || st.Message != engine.InstalledMessage ||
			!st.LastTransitionTime.Equal(&installed.LastTransitionTime) {
			t.Fatalf("its pod restarts: %s (%s) since %s, want Installed as it was", st.State, st.Message, st.LastTransitionTime)
		}
		if ready := readyOf(t, c); ready.Status != metav1.ConditionTrue {
			t.Fatalf("Ready = %s (%s), want True", ready.Status, ready.Message)
		}
	}
}

// The operator restarts while a rollout is awaited (it is its own
// component's rollout, for one): the next one reads the wait from the
// status, applies nothing again, and ends it.
func TestReconcile_AnOperatorThatRestartsGoesOnWaitingForTheRollout(t *testing.T) {
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": webSpec("registry.example/web:v1")})
	reconcileRelease(t, r)
	since := componentOf(t, c, "probe").Rollout.Since
	byHand(t, c, 2)

	restarted := &ReleaseReconciler{Client: c, Scheme: r.Scheme, RestConfig: r.RestConfig, Log: logr.Discard()}
	reconcileRelease(t, restarted)
	st := componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateInstalling || st.Rollout == nil || !st.Rollout.Since.Equal(&since) {
		t.Fatalf("after the restart: %s, rollout %+v, want Installing since %s", st.State, st.Rollout, since)
	}
	if appliedAgain(t, c, 2) {
		t.Error("the operator that restarted applied the component again")
	}

	rollOut(t, c, webKey)
	seenTwice(t, c, restarted)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalled {
		t.Fatalf("rolled out after the restart: %s (%s), want Installed", st.State, st.Message)
	}
	if appliedAgain(t, c, 2) {
		t.Error("the component was applied again when its rollout ended")
	}
}

const settingsManifest = `apiVersion: v1
kind: ConfigMap
metadata:
  name: settings
  namespace: ` + webNamespace + `
data:
  value: "%s"
`

func settingsValue(t *testing.T, c client.Client) string {
	t.Helper()
	cm := &corev1.ConfigMap{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: webNamespace, Name: "settings"}, cm); err != nil {
		t.Fatalf("the settings ConfigMap: %v", err)
	}
	return cm.Data["value"]
}

// A component that waits for its rollout holds no other one: the one that
// depends on it is applied in the same reconcile (as on a first install,
// where what comes after the CNI is applied while its agents start), and a
// later change of it is applied while the first still waits.
func TestReconcile_OtherComponentsGoOnWhileOneWaitsForItsRollout(t *testing.T) {
	settings := func(value string) k4allv1alpha1.ComponentSpec {
		return k4allv1alpha1.ComponentSpec{
			Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1.0.0", DependsOn: []string{"probe-web"},
			InlineManifests: []string{fmt.Sprintf(settingsManifest, value)},
		}
	}
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{
		"probe-web": webSpec("registry.example/web:v1"), "probe-settings": settings("one"),
	})

	reconcileRelease(t, r)
	if st := componentOf(t, c, "probe-web"); st.State != k4allv1alpha1.ComponentStateInstalling {
		t.Fatalf("probe-web: %s (%s), want Installing", st.State, st.Message)
	}
	if st := componentOf(t, c, "probe-settings"); st.State != k4allv1alpha1.ComponentStateInstalled || settingsValue(t, c) != "one" {
		t.Fatalf("probe-settings: %s (%s), want Installed while probe-web waits", st.State, st.Message)
	}
	if ready := readyOf(t, c); ready.Status != metav1.ConditionFalse || !strings.Contains(ready.Message, "probe-web") ||
		strings.Contains(ready.Message, "probe-settings") {
		t.Errorf("Ready = %s %q, want False naming probe-web only", ready.Status, ready.Message)
	}

	rm := releaseOf(t, c)
	rm.Spec.Components["probe-settings"] = settings("two")
	if err := c.Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
	reconcileRelease(t, r)
	if got := settingsValue(t, c); got != "two" {
		t.Errorf("probe-settings was not applied again while probe-web waits: value %q", got)
	}
	if st := componentOf(t, c, "probe-web"); st.State != k4allv1alpha1.ComponentStateInstalling {
		t.Errorf("probe-web: %s (%s), want Installing still", st.State, st.Message)
	}

	rollOut(t, c, webKey)
	seenTwice(t, c, r)
	if ready := readyOf(t, c); ready.Status != metav1.ConditionTrue || ready.Message != "2/2 components installed" {
		t.Errorf("Ready = %s %q, want True, 2/2 components installed", ready.Status, ready.Message)
	}
}

// versionedWeb serves "/<version>/web.yaml": the web Deployment at the
// image of that version, as a release asset.
func versionedWeb(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		version, file, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if !ok || file != "web.yaml" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(webManifest(webImageAt(version))))
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/{{ version }}/web.yaml"
}

// The versions of the web component on its upgradePath: installed, the
// step, and the release's.
const (
	webFrom = "v3.4.0"
	webStep = "v3.5.0"
	webTo   = "v3.6.0"
)

func webImageAt(version string) string { return "registry.example/web:" + version }

func webImage(t *testing.T, c client.Client) string {
	t.Helper()
	return webDeployment(t, c).Spec.Template.Spec.Containers[0].Image
}

// The steps of an upgradePath: the next step is not applied before the one
// before is rolled out, and the last step, which had no wait at all, is not
// Installed before its own rollout ends.
func TestReconcile_EveryStepOfAnUpgradePathWaitsForItsRollout(t *testing.T) {
	spec := k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeManifest, Version: webFrom, Source: versionedWeb(t),
		UpgradePath: []k4allv1alpha1.UpgradeStep{{Version: webStep}},
	}
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": spec})
	reconcileRelease(t, r)
	rollOut(t, c, webKey)
	seenTwice(t, c, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalled || st.InstalledVersion != webFrom {
		t.Fatalf("%s at %q (%s), want Installed at the first version", st.State, st.InstalledVersion, st.Message)
	}

	spec.Version = webTo
	setProbe(t, c, spec)

	// The intermediate step is applied, and waits.
	for range 2 {
		reconcileRelease(t, r)
		st := componentOf(t, c, "probe")
		if st.State != k4allv1alpha1.ComponentStateUpgrading || st.InstalledVersion != webStep || st.Rollout == nil {
			t.Fatalf("on the step: %s at %q (%s), rollout %+v, want Upgrading at the step with a rollout",
				st.State, st.InstalledVersion, st.Message, st.Rollout)
		}
		if got := webImage(t, c); got != webImageAt(webStep) {
			t.Fatalf("image %s: the next step was applied before the step was rolled out", got)
		}
		if !strings.HasPrefix(st.Message, "upgrade step "+webStep+" applied, upgrading towards "+webTo+"; "+workloadsWaitingPrefix) {
			t.Errorf("message %q does not say the step waits for its rollout", st.Message)
		}
	}

	// The step is rolled out: the last step is applied, and waits too.
	rollOut(t, c, webKey)
	seenTwice(t, c, r)
	st := componentOf(t, c, "probe")
	if got := webImage(t, c); got != webImageAt(webTo) {
		t.Fatalf("image %s, want the last step applied once the step is rolled out", got)
	}
	if st.State != k4allv1alpha1.ComponentStateInstalling || st.InstalledVersion != webTo {
		t.Fatalf("the last step applied: %s at %q (%s), want Installing at the release's version", st.State, st.InstalledVersion, st.Message)
	}
	if ready := readyOf(t, c); ready.Status != metav1.ConditionFalse {
		t.Errorf("Ready = %s (%s), want False until the last step is rolled out", ready.Status, ready.Message)
	}

	rollOut(t, c, webKey)
	seenTwice(t, c, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalled || st.InstalledVersion != webTo {
		t.Fatalf("%s at %q (%s), want Installed at the release's version", st.State, st.InstalledVersion, st.Message)
	}
}

// A step whose rollout is late is Failed; when it rolls out after all the
// path goes on from it, it is not Installed at the step's version.
func TestReconcile_ALateUpgradeStepGoesOnWhenItRollsOut(t *testing.T) {
	spec := k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeManifest, Version: webTo, Source: versionedWeb(t),
		UpgradePath: []k4allv1alpha1.UpgradeStep{{Version: webStep}},
	}
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": spec})
	rm := releaseOf(t, c)
	rm.Status.Components = map[string]k4allv1alpha1.ComponentStatus{"probe": {
		State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: webFrom, LastTransitionTime: metav1.Now(),
	}}
	if err := c.Status().Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}

	reconcileRelease(t, r)
	longAgo(t, c)
	reconcileRelease(t, r)
	st := componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateFailed || st.InstalledVersion != webStep ||
		!strings.Contains(st.Message, "rollout not complete after 10 minutes: deployment "+webNamespace+"/"+webName) {
		t.Fatalf("a late step: %s at %q (%s), want Failed at the step naming the Deployment", st.State, st.InstalledVersion, st.Message)
	}
	if got := webImage(t, c); got != webImageAt(webStep) {
		t.Fatalf("image %s: the next step was applied over a step that is not rolled out", got)
	}

	rollOut(t, c, webKey)
	seenTwice(t, c, r)
	st = componentOf(t, c, "probe")
	if got := webImage(t, c); got != webImageAt(webTo) || st.InstalledVersion != webTo {
		t.Fatalf("the step rolled out: image %s, %s at %q (%s), want the last step applied", got, st.State, st.InstalledVersion, st.Message)
	}
}

// A component that reports the version it runs (KubeVirt, CDI: their
// operator rolls the workloads out after the apply) keeps that check: a step
// whose own Deployment is rolled out is not gone on from until the
// component says it runs the step.
func TestReconcile_ARolledOutStepStillWaitsForTheVersionItsComponentReports(t *testing.T) {
	spec := k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeManifest, Version: webTo, Source: versionedWeb(t),
		UpgradePath: []k4allv1alpha1.UpgradeStep{{Version: webStep}},
	}
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": spec})
	running := &runningProbe{version: webFrom, ready: true}
	r.hookReg = hooks.NewRegistry(c, logr.Discard())
	r.hookReg.Register("probe", running)
	rm := releaseOf(t, c)
	rm.Status.Components = map[string]k4allv1alpha1.ComponentStatus{"probe": {
		State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: webFrom, LastTransitionTime: metav1.Now(),
	}}
	if err := c.Status().Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}

	reconcileRelease(t, r) // applies the step
	rollOut(t, c, webKey)
	reconcileRelease(t, r) // the first look at the step rolled out
	aLookAgo(t, c, workloadsSettle)
	for range 2 {
		reconcileRelease(t, r)
		st := componentOf(t, c, "probe")
		if got := webImage(t, c); got != webImageAt(webStep) {
			t.Fatalf("image %s: the last step was applied while the component still runs the first version", got)
		}
		if st.State != k4allv1alpha1.ComponentStateUpgrading || st.InstalledVersion != webStep || st.Rollout != nil ||
			!strings.Contains(st.Message, "waiting for it to run") {
			t.Fatalf("the step is rolled out, the first version runs: %s at %q (%s), rollout %+v, want Upgrading, waiting for the step to run",
				st.State, st.InstalledVersion, st.Message, st.Rollout)
		}
	}

	running.version = webStep
	reconcileRelease(t, r)
	if got := webImage(t, c); got != webImageAt(webTo) {
		t.Fatalf("image %s, want the last step applied once the component runs the step", got)
	}
}

const (
	workloadChart     = "workloads-probe"
	workloadChartName = "workloads-probe-web"
)

// workloadChartRepo serves a chart repository with the workload chart at
// each version: one Deployment, its image tag the chart's version.
func workloadChartRepo(t *testing.T, versions ...string) string {
	t.Helper()
	return chartRepo(t, `apiVersion: apps/v1
kind: Deployment
metadata:
  name: `+workloadChartName+`
spec:
  replicas: 1
  selector:
    matchLabels:
      app: workloads-probe-web
  template:
    metadata:
      labels:
        app: workloads-probe-web
    spec:
      containers:
        - name: web
          image: registry.example/web:{{ .Chart.Version }}
`, versions...)
}

// chartRepo serves workloadChart at each of versions, with template as its
// only one.
func chartRepo(t *testing.T, template string, versions ...string) string {
	t.Helper()
	charts := make([]*chart.Chart, 0, len(versions))
	for _, version := range versions {
		charts = append(charts, &chart.Chart{
			Metadata:  &chart.Metadata{APIVersion: chart.APIVersionV2, Name: workloadChart, Version: version},
			Templates: []*chart.File{{Name: "templates/workload.yaml", Data: []byte(template)}},
		})
	}
	return serveCharts(t, charts...)
}

// serveCharts is a Helm repository with charts.
func serveCharts(t *testing.T, charts ...*chart.Chart) string {
	t.Helper()
	dir := t.TempDir()
	for _, ch := range charts {
		if _, err := chartutil.Save(ch, dir); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	t.Cleanup(srv.Close)
	index, err := repo.IndexDirectory(dir, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := index.WriteFile(filepath.Join(dir, "index.yaml"), 0o644); err != nil {
		t.Fatal(err)
	}
	return srv.URL
}

// A Helm component: its workloads are those of the release Helm wrote, in
// the release's namespace. With no upgradePath, and on the last step of
// one, Helm is not asked to wait: the component is Installed when the
// Deployment is rolled out, not when `helm upgrade` returns.
func TestReconcile_AHelmComponentIsInstalledOnlyWhenItsWorkloadsAreRolledOut(t *testing.T) {
	spec := k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeHelm, Namespace: takeoverNamespace, Version: "1.0.0",
		Repo: workloadChartRepo(t, "1.0.0", "1.1.0"), Chart: workloadChart,
	}
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": spec})
	ensureNamespace(t, c, takeoverNamespace)
	key := types.NamespacedName{Namespace: takeoverNamespace, Name: workloadChartName}
	t.Cleanup(func() {
		_, _ = action.NewUninstall(helmAs(t, r.RestConfig, "k4all-operator-test")).Run("probe")
		_ = c.Delete(context.Background(), &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}})
		_ = os.RemoveAll(filepath.Join(os.TempDir(), "k4all-helm-cache", workloadChart))
	})

	for _, version := range []string{"1.0.0", "1.1.0"} {
		spec.Version = version
		setProbe(t, c, spec)
		reconcileRelease(t, r)
		st := componentOf(t, c, "probe")
		want := k4allv1alpha1.WorkloadReference{Kind: "Deployment", Namespace: key.Namespace, Name: key.Name}
		if st.State != k4allv1alpha1.ComponentStateInstalling || st.InstalledVersion != version ||
			st.Rollout == nil || len(st.Rollout.Workloads) != 1 || st.Rollout.Workloads[0] != want {
			t.Fatalf("chart %s applied: %s at %q (%s), rollout %+v, want Installing with the chart's Deployment",
				version, st.State, st.InstalledVersion, st.Message, st.Rollout)
		}
		if !strings.Contains(st.Message, "deployment "+key.Namespace+"/"+key.Name+": ") {
			t.Errorf("message %q does not name the workload", st.Message)
		}
		if ready := readyOf(t, c); ready.Status != metav1.ConditionFalse {
			t.Errorf("chart %s: Ready = %s (%s), want False", version, ready.Status, ready.Message)
		}

		rollOut(t, c, key)
		seenTwice(t, c, r)
		if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalled || st.InstalledVersion != version {
			t.Fatalf("chart %s rolled out: %s at %q (%s), want Installed", version, st.State, st.InstalledVersion, st.Message)
		}
	}
}

// A release that fixes the image is applied at once: the rollout of what
// was applied before, which will never end, is not waited for.
func TestReconcile_ANewSpecIsAppliedOverARolloutThatDoesNotEnd(t *testing.T) {
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": webSpec("registry.example/web:no-such-tag")})
	reconcileRelease(t, r)
	longAgo(t, c)
	reconcileRelease(t, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateFailed {
		t.Fatalf("%s (%s), want Failed for a late rollout", st.State, st.Message)
	}

	setProbe(t, c, webSpec("registry.example/web:v1"))
	reconcileRelease(t, r)
	st := componentOf(t, c, "probe")
	if got := webImage(t, c); got != "registry.example/web:v1" {
		t.Fatalf("image %s, want the new spec applied", got)
	}
	if st.State != k4allv1alpha1.ComponentStateInstalling || st.Rollout == nil || time.Since(st.Rollout.Since.Time) > time.Minute {
		t.Fatalf("the new spec applied: %s (%s), rollout %+v, want Installing, its time limit from this apply",
			st.State, st.Message, st.Rollout)
	}
}

// A component that is applied and waits for its rollout has its objects in
// the cluster: set to Removed, or its feature turned off, it is uninstalled,
// not only marked.
func TestReconcile_AComponentThatWaitsForItsRolloutIsUninstalled(t *testing.T) {
	gone := func(t *testing.T, c client.Client) {
		t.Helper()
		if err := c.Get(context.Background(), webKey, &appsv1.Deployment{}); !apierrors.IsNotFound(err) {
			t.Errorf("the web Deployment is still there (%v): the component was not uninstalled", err)
		}
	}
	t.Run("Removed", func(t *testing.T) {
		spec := webSpec("registry.example/web:v1")
		c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": spec})
		reconcileRelease(t, r)
		spec.Management = k4allv1alpha1.ComponentManagementRemoved
		setProbe(t, c, spec)
		reconcileRelease(t, r)
		if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateRemoved {
			t.Fatalf("%s (%s), want Removed", st.State, st.Message)
		}
		gone(t, c)
	})
	t.Run("its feature off", func(t *testing.T) {
		spec := webSpec("registry.example/web:v1")
		spec.FeatureGate = "argocd"
		c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": spec})
		setArgoCD := func(enabled bool) {
			cc := &k4allv1alpha1.ClusterConfig{}
			if err := c.Get(context.Background(), types.NamespacedName{Name: "k4all-cluster-config"}, cc); err != nil {
				t.Fatal(err)
			}
			cc.Spec.Features.ArgoCD.Enabled = enabled
			if err := c.Update(context.Background(), cc); err != nil {
				t.Fatal(err)
			}
		}
		setArgoCD(true)
		reconcileRelease(t, r)
		if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalling {
			t.Fatalf("%s (%s), want Installing", st.State, st.Message)
		}
		setArgoCD(false)
		reconcileRelease(t, r)
		if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateSkipped {
			t.Fatalf("%s (%s), want Skipped", st.State, st.Message)
		}
		gone(t, c)
	})
}

// force-resync applies a component whose rollout does not end again: a
// person asks for it, when the workload was changed by hand, say.
func TestReconcile_ForceResyncAppliesAComponentWhoseRolloutIsLateAgain(t *testing.T) {
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": webSpec("registry.example/web:v1")})
	reconcileRelease(t, r)
	longAgo(t, c)
	reconcileRelease(t, r)
	byHand(t, c, 2)

	rm := releaseOf(t, c)
	rm.Annotations = map[string]string{ForceResyncAnnotation: "probe"}
	if err := c.Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
	reconcileRelease(t, r) // takes the annotation
	reconcileRelease(t, r)
	if !appliedAgain(t, c, 2) {
		t.Error("force-resync did not apply the component again")
	}
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalling || st.Rollout == nil ||
		time.Since(st.Rollout.Since.Time) > time.Minute {
		t.Fatalf("%s (%s), rollout %+v, want Installing, its time limit from the new apply", st.State, st.Message, st.Rollout)
	}
}

// waitingHook is a hook whose PostInstall waits until done.
type waitingHook struct {
	hooks.BaseHook
	done  bool
	calls int
}

func (h *waitingHook) PostInstall(context.Context, k4allv1alpha1.ComponentSpec, k4allv1alpha1.ClusterConfigSpec) error {
	h.calls++
	if h.done {
		return nil
	}
	return hooks.Waiting{Reason: "the CRD is not served yet"}
}

// A hook runs right after the apply, as it always did: some finish what the
// pods need to start. While the rollout is awaited, a PostInstall that
// waits runs again at each reconcile, and one that is done does not; the
// message says both things.
func TestReconcile_HooksRunWhileTheRolloutIsAwaited(t *testing.T) {
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": webSpec("registry.example/web:v1")})
	hook := &waitingHook{}
	r.hookReg = hooks.NewRegistry(c, logr.Discard())
	r.hookReg.Register("probe", hook)

	reconcileRelease(t, r)
	st := componentOf(t, c, "probe")
	if hook.calls != 1 || st.State != k4allv1alpha1.ComponentStateInstalling ||
		!strings.HasPrefix(st.Message, hookWaitingPrefix+"the CRD is not served yet; "+workloadsWaitingPrefix) {
		t.Fatalf("after the apply: PostInstall ran %d times, %s: %q", hook.calls, st.State, st.Message)
	}

	reconcileRelease(t, r)
	if st := componentOf(t, c, "probe"); hook.calls != 2 || !strings.HasPrefix(st.Message, hookWaitingPrefix) {
		t.Fatalf("a PostInstall that waits: ran %d times, message %q, want it run again", hook.calls, st.Message)
	}

	hook.done = true
	reconcileRelease(t, r)
	if st := componentOf(t, c, "probe"); hook.calls != 3 || !strings.HasPrefix(st.Message, workloadsWaitingPrefix) {
		t.Fatalf("the PostInstall is done: ran %d times, message %q, want only the rollout in it", hook.calls, st.Message)
	}
	reconcileRelease(t, r)
	if hook.calls != 3 {
		t.Errorf("a PostInstall that is done ran again while the rollout is awaited (%d times)", hook.calls)
	}

	// The rollout ends while the hook waits again: Installed, and the hook
	// goes on running until it is done.
	hook.done = false
	rm := releaseOf(t, c)
	st = rm.Status.Components["probe"]
	st.Message = hookWaitingPrefix + "the CRD is not served yet; " + st.Message
	rm.Status.Components["probe"] = st
	if err := c.Status().Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
	rollOut(t, c, webKey)
	seenTwice(t, c, r)
	st = componentOf(t, c, "probe")
	// Two looks end the rollout, and the hook ran at each.
	if st.State != k4allv1alpha1.ComponentStateInstalled || st.Message != hookWaitingPrefix+"the CRD is not served yet" || hook.calls != 5 {
		t.Fatalf("rolled out, its hook waits: %s: %q, PostInstall ran %d times", st.State, st.Message, hook.calls)
	}
}

// The Ready condition counts only the components that are Installed, and is
// not True while one waits for its rollout.
func TestSetReadySummary_AComponentThatWaitsForItsRolloutIsNotReady(t *testing.T) {
	rm := &k4allv1alpha1.ReleaseManifest{Status: k4allv1alpha1.ReleaseManifestStatus{
		Components: map[string]k4allv1alpha1.ComponentStatus{
			"a": {State: k4allv1alpha1.ComponentStateInstalled},
			"b": {State: k4allv1alpha1.ComponentStateInstalling, Rollout: &k4allv1alpha1.ComponentRollout{}},
			"c": {State: k4allv1alpha1.ComponentStateUpgrading},
			"d": {State: k4allv1alpha1.ComponentStateInstalling, Rollout: &k4allv1alpha1.ComponentRollout{}},
		},
	}}
	setReadySummary(rm, true, 4)
	ready := meta.FindStatusCondition(rm.Status.Conditions, "Ready")
	want := "components on their upgrade path (see their status): c; " +
		"components applied, their workloads not rolled out yet (see their status): b, d"
	if ready.Status != metav1.ConditionFalse || ready.Reason != stillChanging || ready.Message != want {
		t.Errorf("Ready = %s %s %q\nwant False %s %q", ready.Status, ready.Reason, ready.Message, stillChanging, want)
	}

	delete(rm.Status.Components, "c")
	setReadySummary(rm, true, 3)
	ready = meta.FindStatusCondition(rm.Status.Conditions, "Ready")
	if ready.Status != metav1.ConditionFalse || ready.Reason != stillChanging ||
		ready.Message != "components applied, their workloads not rolled out yet (see their status): b, d" {
		t.Errorf("Ready = %s %s %q, want False for b and d", ready.Status, ready.Reason, ready.Message)
	}

	for _, name := range []string{"b", "d"} {
		rm.Status.Components[name] = k4allv1alpha1.ComponentStatus{State: k4allv1alpha1.ComponentStateInstalled}
	}
	setReadySummary(rm, true, 3)
	ready = meta.FindStatusCondition(rm.Status.Conditions, "Ready")
	if ready.Status != metav1.ConditionTrue || ready.Message != "3/3 components installed" {
		t.Errorf("Ready = %s %q, want True, 3/3 components installed", ready.Status, ready.Message)
	}
}
