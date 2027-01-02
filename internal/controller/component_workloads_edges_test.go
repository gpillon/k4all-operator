package controller

import (
	"context"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/engine"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// gpillon/k4all-operator#176, the cases the review of the pull request
// found: a container that crashes between two looks, a workload that is
// gone, a rollout that is late, a pause, a rollout left on a state that does
// not read it, and workloads that never roll out by design.

// webPod is the pod of the web Deployment, ready, whose container has
// restarted restarts times.
func webPod(t *testing.T, c client.Client, restarts int32) {
	t.Helper()
	ctx := context.Background()
	key := types.NamespacedName{Namespace: webNamespace, Name: "web-7c9d4-k2m8x"}
	pod := &corev1.Pod{}
	if err := c.Get(ctx, key, pod); apierrors.IsNotFound(err) {
		pod = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, Labels: map[string]string{"app": "web"}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "web", Image: "registry.example/web:v1"}}},
		}
		if err := c.Create(ctx, pod); err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	pod.Status = corev1.PodStatus{
		Phase:      corev1.PodRunning,
		Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: "web", Image: "registry.example/web:v1", Ready: true, RestartCount: restarts,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}},
	}
	if err := c.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
}

// One look sees one instant. A container that starts, runs a few seconds
// and crashes is available at that instant, and again after each restart: a
// crash loop must not be Installed for that. The workloads count as rolled
// out on two looks in a row, ten seconds apart, with no restart between
// them.
func TestReconcile_AContainerThatRestartsBetweenTwoLooksIsNotInstalled(t *testing.T) {
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": webSpec("registry.example/web:v1")})
	reconcileRelease(t, r)

	// The container runs, between two crashes: the Deployment says
	// available.
	rollOut(t, c, webKey)
	webPod(t, c, 1)
	res := reconcileRelease(t, r)
	st := componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateInstalling || st.Message != workloadsWaitingPrefix+workloadsSettling ||
		st.Rollout == nil || st.Rollout.RolledOutSince == nil || st.Rollout.Restarts != 1 {
		t.Fatalf("seen rolled out once: %s (%s), rollout %+v, want Installing until the next look", st.State, st.Message, st.Rollout)
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > workloadsSettle {
		t.Errorf("RequeueAfter %s, want the second look within %s", res.RequeueAfter, workloadsSettle)
	}
	if ready := readyOf(t, c); ready.Status != metav1.ConditionFalse || ready.Reason != stillChanging {
		t.Errorf("Ready = %s %s, want False, %s until the second look", ready.Status, ready.Reason, stillChanging)
	}

	// It crashed and started again: available again at the second look.
	webPod(t, c, 2)
	aLookAgo(t, c, workloadsSettle)
	reconcileRelease(t, r)
	st = componentOf(t, c, "probe")
	restarted := "a container restarted after the workloads were rolled out (2 restarts of their pods' containers, 1 at the look before)"
	if st.State != k4allv1alpha1.ComponentStateInstalling || st.Message != workloadsWaitingPrefix+restarted {
		t.Fatalf("a restart between two looks: %s (%s), want Installing: %s", st.State, st.Message, restarted)
	}

	// It goes on crashing: the component is late, not Installed.
	longAgo(t, c)
	webPod(t, c, 3)
	aLookAgo(t, c, workloadsSettle)
	reconcileRelease(t, r)
	st = componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateFailed || !strings.HasPrefix(st.Message, workloadsLatePrefix) ||
		!strings.Contains(st.Message, "a container restarted after the workloads were rolled out (3 restarts") {
		t.Fatalf("still crashing past the time limit: %s (%s), want Failed, naming the restarts", st.State, st.Message)
	}

	// The crashes stop. A look that comes too soon ends nothing. The status
	// keeps whole seconds and the test takes time, so "too soon" is half the
	// wait here, not one second less than it.
	aLookAgo(t, c, workloadsSettle/2)
	reconcileRelease(t, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateFailed || st.Rollout == nil {
		t.Fatalf("a second look five seconds after the first: %s (%s), want still waiting", st.State, st.Message)
	}
	aLookAgo(t, c, workloadsSettle/2)
	reconcileRelease(t, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalled || st.Rollout != nil {
		t.Fatalf("ten seconds with no restart: %s (%s), rollout %+v, want Installed", st.State, st.Message, st.Rollout)
	}
}

// A pod is replaced between two looks: the pods have fewer restarts than at
// the look before. The two looks did not see the same pods, so the row of
// looks starts again.
func TestReconcile_FewerRestartsStartTheLooksAgain(t *testing.T) {
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": webSpec("registry.example/web:v1")})
	reconcileRelease(t, r)
	rollOut(t, c, webKey)
	webPod(t, c, 5)
	reconcileRelease(t, r) // the first look: rolled out, five restarts
	aLookAgo(t, c, workloadsSettle)
	webPod(t, c, 1) // another pod now
	reconcileRelease(t, r)
	st := componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateInstalling || st.Rollout == nil || st.Rollout.Restarts != 1 ||
		st.Rollout.RolledOutSince == nil || time.Since(st.Rollout.RolledOutSince.Time) > time.Minute {
		t.Fatalf("fewer restarts than at the look before: %s (%s), rollout %+v, want Installing, the row of looks started again with 1 restart",
			st.State, st.Message, st.Rollout)
	}
	aLookAgo(t, c, workloadsSettle)
	reconcileRelease(t, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalled {
		t.Fatalf("the same pods at two looks: %s (%s), want Installed", st.State, st.Message)
	}
}

// The second look compares restarts. When they cannot be read, nobody knows
// that no container restarted: the workloads are not rolled out, and the row
// of looks starts again.
func TestLookOnce_RestartsThatCannotBeReadEndNoRollout(t *testing.T) {
	web := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: webNamespace, Name: webName, Generation: 1},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)), Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}},
		},
		Status: appsv1.DeploymentStatus{ObservedGeneration: 1, Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1},
	}
	forbidden := false
	reader := fake.NewClientBuilder().WithScheme(gateScheme(t)).WithObjects(web).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if forbidden {
				return errors.New("pods is forbidden")
			}
			return c.List(ctx, list, opts...)
		},
	}).Build()
	r := &ReleaseReconciler{APIReader: reader}
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	st := &k4allv1alpha1.ComponentStatus{
		State: k4allv1alpha1.ComponentStateInstalling,
		Rollout: &k4allv1alpha1.ComponentRollout{Since: metav1.NewTime(now), Workloads: []k4allv1alpha1.WorkloadReference{
			{Kind: "Deployment", Namespace: webNamespace, Name: webName}}},
	}
	ctx := context.Background()

	if seen := r.lookOnce(ctx, "web", st, now); !seen.settling || seen.rolledOut || st.Rollout.RolledOutSince == nil {
		t.Fatalf("the first look: %+v, rollout %+v, want settling", seen, st.Rollout)
	}
	forbidden = true
	seen := r.lookOnce(ctx, "web", st, now.Add(workloadsSettle))
	if seen.rolledOut || seen.settling || !strings.HasPrefix(seen.waits, "the restarts of its pods cannot be read: ") ||
		st.Rollout.RolledOutSince != nil {
		t.Fatalf("the pods cannot be read: %+v, rollout %+v, want waiting, and the row of looks over", seen, st.Rollout)
	}
	forbidden = false
	if seen := r.lookOnce(ctx, "web", st, now.Add(2*workloadsSettle)); !seen.settling {
		t.Fatalf("the pods can be read again: %+v, want the first look of a new row", seen)
	}
	if seen := r.lookOnce(ctx, "web", st, now.Add(3*workloadsSettle)); !seen.rolledOut {
		t.Fatalf("ten seconds later: %+v, want rolled out", seen)
	}
}

// A workload the apply wrote is deleted while its rollout is awaited (a
// person, a namespace that was made again). Waiting does not bring it back:
// the component is applied again. Not at every look: something may delete
// it again and again.
func TestReconcile_AWorkloadThatIsGoneIsAppliedAgain(t *testing.T) {
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": webSpec("registry.example/web:v1")})
	rec := events.NewFakeRecorder(10)
	r.Recorder = rec
	ctx := context.Background()
	gone := func() bool {
		t.Helper()
		err := c.Get(ctx, webKey, &appsv1.Deployment{})
		if err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		return err != nil
	}
	reconcileRelease(t, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalling {
		t.Fatalf("%s (%s), want Installing", st.State, st.Message)
	}
	if err := c.Delete(ctx, webDeployment(t, c)); err != nil {
		t.Fatal(err)
	}

	// Right after the apply: not yet.
	reconcileRelease(t, r)
	st := componentOf(t, c, "probe")
	if !strings.Contains(st.Message, "it is not in the cluster") || !gone() {
		t.Fatalf("message %q, Deployment gone %t: want it named as gone, and not applied again at the first look", st.Message, gone())
	}

	// Past the time limit: applied again, and the time limit still counts
	// from the first apply.
	longAgo(t, c)
	first := componentOf(t, c, "probe").Rollout.Since
	res := reconcileRelease(t, r)
	st = componentOf(t, c, "probe")
	if gone() {
		t.Fatalf("the Deployment is still gone; the component is %s (%s): nothing applied it again", st.State, st.Message)
	}
	if st.State != k4allv1alpha1.ComponentStateFailed || st.Rollout == nil || !st.Rollout.Since.Equal(&first) ||
		st.Rollout.AppliedAgain == nil || !strings.HasPrefix(st.Message, workloadsLatePrefix) {
		t.Fatalf("applied again: %s (%s), rollout %+v, want Failed for a late rollout that started at %s", st.State, st.Message, st.Rollout, first)
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > upgradeStepInterval {
		t.Errorf("RequeueAfter %s, want the next look within %s", res.RequeueAfter, upgradeStepInterval)
	}
	// It went late in the reconcile that applied it again: the Warning is
	// written there, once.
	if got := recordedEvents(rec); len(got) != 1 || !strings.HasPrefix(got[0], "Warning RolloutLate probe: "+workloadsLatePrefix) {
		t.Errorf("Events when it is applied again past the time limit: %q, want one Warning RolloutLate", got)
	}

	// Gone again at once: the next looks do not apply it, the backoff does.
	if err := c.Delete(ctx, webDeployment(t, c)); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		reconcileRelease(t, r)
	}
	if !gone() {
		t.Fatal("a workload that is gone again was applied again at the next look: that is an apply every ten seconds")
	}
	rm := releaseOf(t, c)
	st = rm.Status.Components["probe"]
	st.Rollout.AppliedAgain = ptr.To(metav1.NewTime(time.Now().Add(-retryBackoffCap)))
	rm.Status.Components["probe"] = st
	if err := c.Status().Update(ctx, rm); err != nil {
		t.Fatal(err)
	}
	reconcileRelease(t, r)
	if gone() {
		t.Fatal("five minutes after the last apply the Deployment is still gone")
	}
	if got := recordedEvents(rec); len(got) != 0 {
		t.Errorf("Events of a late rollout that is applied again: %q, want none", got)
	}

	// It rolls out: Installed, as any late rollout.
	rollOut(t, c, webKey)
	seenTwice(t, c, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalled || st.Rollout != nil {
		t.Fatalf("rolled out: %s (%s), rollout %+v, want Installed", st.State, st.Message, st.Rollout)
	}
}

// applyAgainDue: 30 s after the apply, then after twice the time the try
// before took, and every five minutes in the end.
func TestApplyAgainDue(t *testing.T) {
	applied := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	at := func(after time.Duration) *metav1.Time { return ptr.To(metav1.NewTime(applied.Add(after))) }
	for _, c := range []struct {
		again *metav1.Time
		after time.Duration
		due   bool
	}{
		{nil, 10 * time.Second, false},
		{nil, 29 * time.Second, false},
		{nil, 30 * time.Second, true},
		{at(30 * time.Second), 59 * time.Second, false},
		{at(30 * time.Second), time.Minute, true},
		{at(time.Minute), 119 * time.Second, false},
		{at(time.Minute), 2 * time.Minute, true},
		{at(4 * time.Minute), 8*time.Minute - time.Second, false},
		{at(4 * time.Minute), 8 * time.Minute, true},
		{at(8 * time.Minute), 13*time.Minute - time.Second, false},
		{at(8 * time.Minute), 13 * time.Minute, true},
		{at(time.Hour), time.Hour + 5*time.Minute - time.Second, false},
		{at(time.Hour), time.Hour + 5*time.Minute, true},
		// Applied again before the time limit started again (a pause).
		{at(-time.Hour), 29 * time.Second, false},
		{at(-time.Hour), 30 * time.Second, true},
	} {
		rollout := &k4allv1alpha1.ComponentRollout{Since: metav1.NewTime(applied), AppliedAgain: c.again}
		if got := applyAgainDue(rollout, applied.Add(c.after)); got != c.due {
			again := "never"
			if c.again != nil {
				again = c.again.Sub(applied).String()
			}
			t.Errorf("applied again %s after the apply, looked at %s after it: due %t, want %t", again, c.after, got, c.due)
		}
	}
}

// A late rollout heals with no new apply, at the next look: that look is
// all that can end it, so it comes once a minute, not with the backoff of
// failed components (five minutes in the end). Not every ten seconds
// either: see TestReconcile_ALateRolloutKeepsTheBackoffOfAFailedComponent.
// When the workloads are rolled out, the second look comes ten seconds
// later, as for any rollout.
func TestReconcile_ALateRolloutIsLookedAtOnceAMinute(t *testing.T) {
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": webSpec("registry.example/web:no-such-tag")})
	reconcileRelease(t, r)
	longAgo(t, c)
	reconcileRelease(t, r)

	// Failed for twenty minutes now.
	rm := releaseOf(t, c)
	st := rm.Status.Components["probe"]
	if st.State != k4allv1alpha1.ComponentStateFailed {
		t.Fatalf("%s (%s), want Failed for a late rollout", st.State, st.Message)
	}
	st.LastTransitionTime = metav1.NewTime(time.Now().Add(-20*time.Minute - 10*time.Second))
	rm.Status.Components["probe"] = st
	if err := c.Status().Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}

	res := reconcileRelease(t, r)
	if res.RequeueAfter <= upgradeStepInterval || res.RequeueAfter > workloadsLateLook {
		t.Errorf("RequeueAfter %s for a rollout that is late, want the next look within %s, and not within %s",
			res.RequeueAfter, workloadsLateLook, upgradeStepInterval)
	}
	if ready := readyOf(t, c); ready.Status != metav1.ConditionFalse || ready.Reason != componentsFailedReason {
		t.Errorf("Ready = %s %s, want False, ComponentsFailed", ready.Status, ready.Reason)
	}

	// The image is pushed: the second look comes soon, and the component is
	// Installed from now, not from when it failed.
	rollOut(t, c, webKey)
	res = reconcileRelease(t, r)
	if res.RequeueAfter <= 0 || res.RequeueAfter > workloadsSettle {
		t.Errorf("RequeueAfter %s when the late rollout is complete, want its second look within %s", res.RequeueAfter, workloadsSettle)
	}
	aLookAgo(t, c, workloadsSettle)
	reconcileRelease(t, r)
	st = componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateInstalled || time.Since(st.LastTransitionTime.Time) > time.Minute {
		t.Errorf("rolled out: %s since %s (%s), want Installed since now", st.State, st.LastTransitionTime, st.Message)
	}
}

// A component waits for its rollout. The release pins an older version for
// a moment (refused: no downgrades), then the version it had again. The
// refusal does not read the rollout, and keeps it for the release that comes
// next (keepsRollout): back at the version that was applied the component is
// applied again and waits, as after any apply. It is not Failed, and its message does not speak of a
// downgrade.
func TestReconcile_ARefusedDowngradeDoesNotStayOnAWaitingComponent(t *testing.T) {
	spec := webSpec("registry.example/web:v1")
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": spec})
	reconcileRelease(t, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalling {
		t.Fatalf("%s (%s), want Installing", st.State, st.Message)
	}

	older := spec
	older.Version = "v0.9.0"
	setProbe(t, c, older)
	reconcileRelease(t, r)
	st := componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateFailed || !strings.HasPrefix(st.Message, downgradeRefusedPrefix) || st.Rollout == nil {
		t.Fatalf("an older pin: %s (%s), rollout %+v, want Failed, downgrade refused, with its rollout", st.State, st.Message, st.Rollout)
	}

	setProbe(t, c, spec)
	reconcileRelease(t, r)
	st = componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateInstalling || st.Rollout == nil {
		t.Errorf("back at the version that was applied: %s, rollout %+v, want Installing", st.State, st.Rollout)
	}
	if strings.Contains(st.Message, downgradeRefusedPrefix) {
		t.Errorf("message %q still speaks of a refused downgrade", st.Message)
	}

	// And when the rollout ends, nothing of it is left.
	rollOut(t, c, webKey)
	seenTwice(t, c, r)
	st = componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateInstalled || st.Rollout != nil {
		t.Errorf("rolled out: %s (%s), rollout %+v, want Installed", st.State, st.Message, st.Rollout)
	}
}

// Only a component that waits, or is late, carries a rollout. Failed for
// another reason, or Pending, it carries none after the reconcile; one that
// is out of the release keeps what it has.
func TestDropUnreadRollouts(t *testing.T) {
	rollout := func() *k4allv1alpha1.ComponentRollout { return &k4allv1alpha1.ComponentRollout{Since: metav1.Now()} }
	late := workloadsLatePrefix + "10 minutes: deployment a/b: 0 of 1 replicas are updated"
	rm := &k4allv1alpha1.ReleaseManifest{Status: k4allv1alpha1.ReleaseManifestStatus{
		Components: map[string]k4allv1alpha1.ComponentStatus{
			"installing":    {State: k4allv1alpha1.ComponentStateInstalling, Rollout: rollout()},
			"upgrading":     {State: k4allv1alpha1.ComponentStateUpgrading, Rollout: rollout()},
			"late":          {State: k4allv1alpha1.ComponentStateFailed, Message: late, Rollout: rollout()},
			"late-and-hook": {State: k4allv1alpha1.ComponentStateFailed, Message: hookFailedPrefix + "boom; " + late, Rollout: rollout()},
			"refused":       {State: k4allv1alpha1.ComponentStateFailed, Message: downgradeRefusedPrefix + "older", Rollout: rollout()},
			"pending":       {State: k4allv1alpha1.ComponentStatePending, Rollout: rollout()},
			"installed":     {State: k4allv1alpha1.ComponentStateInstalled, Rollout: rollout()},
			"kept":          {State: k4allv1alpha1.ComponentStateInstalled, Message: uninstallRefusedPrefix + "VMs run", Rollout: rollout()},
		},
	}}
	active := map[string]k4allv1alpha1.ComponentSpec{}
	for name := range rm.Status.Components {
		if name != "kept" {
			active[name] = k4allv1alpha1.ComponentSpec{}
		}
	}
	dropUnreadRollouts(rm, active)
	var kept []string
	for name, st := range rm.Status.Components {
		if st.Rollout != nil {
			kept = append(kept, name)
		}
		if workloadsPending(st) != (st.Rollout != nil && name != "kept") {
			t.Errorf("%s: workloadsPending %t with rollout %+v", name, workloadsPending(st), st.Rollout)
		}
	}
	want := []string{"installing", "kept", "late", "late-and-hook", "upgrading"}
	if sort.Strings(kept); !reflect.DeepEqual(kept, want) {
		t.Errorf("components that keep their rollout: %v, want %v", kept, want)
	}
}

// A component whose feature is turned off while its rollout is awaited, and
// whose hook refuses the uninstall (KubeVirt with VMs), is kept Installed
// with its rollout. Back in the release it must not be Installed with
// nobody having seen its workloads rolled out: they are looked at, with the
// whole time limit.
func TestReconcile_AComponentKeptInstalledInTheMiddleOfARolloutIsLookedAtWhenItIsBack(t *testing.T) {
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": webSpec("registry.example/web:v1")})
	reconcileRelease(t, r)

	// What refusedUninstall leaves, hours ago.
	rm := releaseOf(t, c)
	st := rm.Status.Components["probe"]
	st.State = k4allv1alpha1.ComponentStateInstalled
	st.Message = uninstallRefusedPrefix + "virtual machines exist"
	st.Rollout.Since = metav1.NewTime(time.Now().Add(-3 * time.Hour))
	rm.Status.Components["probe"] = st
	if err := c.Status().Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}

	reconcileRelease(t, r)
	st = componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateInstalling || st.Rollout == nil ||
		!strings.HasPrefix(st.Message, workloadsWaitingPrefix+"deployment "+webNamespace+"/"+webName) {
		t.Fatalf("back in the release: %s (%s), rollout %+v, want Installing, waiting for its Deployment", st.State, st.Message, st.Rollout)
	}
	if time.Since(st.Rollout.Since.Time) > time.Minute {
		t.Errorf("the time limit counts from %s, want it to start again", st.Rollout.Since)
	}

	rollOut(t, c, webKey)
	seenTwice(t, c, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalled || st.Rollout != nil {
		t.Fatalf("rolled out: %s (%s), rollout %+v, want Installed", st.State, st.Message, st.Rollout)
	}
}

// While a node upgrade pauses the operator nobody looks at a rollout, so
// its time limit does not run: a hop of twelve minutes must not make a pod
// that needs two late. A rollout that was late before the pause stays late.
func TestReconcile_TheTimeLimitDoesNotRunWhileANodeUpgradePausesTheOperator(t *testing.T) {
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": webSpec("registry.example/web:v1")})
	rec := events.NewFakeRecorder(10)
	r.Recorder = rec
	ctx := context.Background()
	reconcileRelease(t, r)

	hop := func(on bool) {
		t.Helper()
		node := &corev1.Node{}
		if err := c.Get(ctx, types.NamespacedName{Name: "hopping"}, node); err != nil {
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
	nodeOnEnvtest(t, c, "hopping", corev1.ConditionTrue)
	hop(true)
	reconcileRelease(t, r)
	if ready := readyOf(t, c); ready.Reason != pausedReason {
		t.Fatalf("Ready reason %s, want %s while a node upgrades", ready.Reason, pausedReason)
	}

	// Twelve minutes later the hop is over.
	longAgo(t, c)
	hop(false)
	reconcileRelease(t, r)
	st := componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateInstalling || time.Since(st.Rollout.Since.Time) > time.Minute {
		t.Fatalf("after the pause: %s (%s), rollout since %s, want Installing with the time limit started again",
			st.State, st.Message, st.Rollout.Since)
	}
	if got := recordedEvents(rec); len(got) != 0 {
		t.Errorf("Events after the pause: %q, want none", got)
	}

	// With no pause the same wait is late.
	longAgo(t, c)
	reconcileRelease(t, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateFailed {
		t.Fatalf("eleven minutes with the operator looking: %s (%s), want Failed", st.State, st.Message)
	}

	// And a pause does not make a late rollout young again.
	late := componentOf(t, c, "probe").Rollout.Since
	hop(true)
	reconcileRelease(t, r)
	hop(false)
	reconcileRelease(t, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateFailed || !st.Rollout.Since.Equal(&late) {
		t.Fatalf("late, then a pause: %s (%s), rollout since %s, want Failed since %s", st.State, st.Message, st.Rollout.Since, late)
	}
}

// operatorHook is the hook of a component whose operator makes the real
// workloads: waits is what they still wait for.
type operatorHook struct {
	hooks.BaseHook
	waits string
	asked []string
}

func (h *operatorHook) RolloutWaits(_ context.Context, _ client.Reader, version string) (string, bool) {
	h.asked = append(h.asked, version)
	return h.waits, false
}

func (*operatorHook) RolloutLimit(int) time.Duration { return 30 * time.Minute }

// A component that is an operator (KubeVirt, CDI) is not Installed when that
// operator runs, but when what it rolls out runs too (hooks.RolloutReporter,
// #195), and it has a longer limit for that.
func TestReconcile_AnOperatorIsInstalledWhenWhatItRollsOutRuns(t *testing.T) {
	const waits = "KubeVirt runs v1.9.4, and its operator is rolling out v1.10.0"
	spec := webSpec("registry.example/web:v1")
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": spec})
	hook := &operatorHook{waits: waits}
	r.hookReg = hooks.NewRegistry(c, logr.Discard())
	r.hookReg.Register("probe", hook)

	reconcileRelease(t, r)
	if len(hook.asked) != 0 {
		t.Fatalf("asked for %v while the operator itself does not run", hook.asked)
	}
	rollOut(t, c, webKey)
	reconcileRelease(t, r)
	aLookAgo(t, c, workloadsSettle)
	reconcileRelease(t, r)
	st := componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateInstalling || st.Rollout == nil || st.Message != workloadsWaitingPrefix+waits {
		t.Fatalf("the operator runs, its workloads do not: %s (%s), want Installing", st.State, st.Message)
	}
	if len(hook.asked) == 0 || hook.asked[0] != spec.Version {
		t.Fatalf("asked for %v, want the applied version %s", hook.asked, spec.Version)
	}

	// Past the limit of the component's own workloads it goes on waiting,
	// past its own limit it is Failed.
	for _, late := range []struct {
		after time.Duration
		state k4allv1alpha1.ComponentState
	}{{workloadsWait + time.Minute, k4allv1alpha1.ComponentStateInstalling}, {31 * time.Minute, k4allv1alpha1.ComponentStateFailed}} {
		rm := releaseOf(t, c)
		st := rm.Status.Components["probe"]
		st.Rollout.Since = metav1.NewTime(time.Now().Add(-late.after))
		rm.Status.Components["probe"] = st
		if err := c.Status().Update(context.Background(), rm); err != nil {
			t.Fatal(err)
		}
		reconcileRelease(t, r)
		if st := componentOf(t, c, "probe"); st.State != late.state || !strings.HasSuffix(st.Message, waits) {
			t.Fatalf("%s after the apply: %s (%s), want %s", late.after, st.State, st.Message, late.state)
		}
	}
	if st := componentOf(t, c, "probe"); !strings.HasPrefix(st.Message, "rollout not complete after 30 minutes: ") {
		t.Fatalf("late: %q", st.Message)
	}

	hook.waits = ""
	seenTwice(t, c, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalled || st.Rollout != nil {
		t.Fatalf("all runs: %s (%s), want Installed", st.State, st.Message)
	}
}

// driversHook is the hook of a component that applies no workload.
type driversHook struct{ operatorHook }

func (*driversHook) AwaitsOtherOperator() bool { return true }

// A component that applies no workload at all (ceph-csi-drivers: Driver
// resources) still waits for the ones that another component's operator
// makes from it.
func TestReconcile_AComponentWithoutWorkloadsWaitsForWhatItsOperatorMakes(t *testing.T) {
	const waits = "daemonset rook-ceph/nodeplugin: its operator has not made it yet"
	spec := webSpec("registry.example/web:v1")
	spec.InlineManifests = []string{"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: driver\n  namespace: " + webNamespace + "\n"}
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": spec})
	hook := &driversHook{operatorHook{waits: waits}}
	r.hookReg = hooks.NewRegistry(c, logr.Discard())
	r.hookReg.Register("probe", hook)
	if _, ok := r.hookReg.Get(hooks.CephCSIDriversComponent).(hooks.OtherOperatorsRollout); !ok {
		t.Fatal("the hook of ceph-csi-drivers is no OtherOperatorsRollout")
	}

	for range 2 {
		reconcileRelease(t, r)
		st := componentOf(t, c, "probe")
		if st.State != k4allv1alpha1.ComponentStateInstalling || st.Message != workloadsWaitingPrefix+waits {
			t.Fatalf("applied: %s (%s), want Installing", st.State, st.Message)
		}
	}
	hook.waits = ""
	seenTwice(t, c, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalled || st.Rollout != nil {
		t.Fatalf("all runs: %s (%s), want Installed", st.State, st.Message)
	}
}

// The operator is updated to one whose hook asks for more: a component that
// is Installed stays so, is not asked about and not applied again. Neither is
// one that is Unmanaged.
func TestReconcile_AHookThatAsksMoreLeavesAnInstalledComponentAlone(t *testing.T) {
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": webSpec("registry.example/web:v1")})
	r.hookReg = hooks.NewRegistry(c, logr.Discard())
	r.hookReg.Register("probe", skippingHook{}) // the hook as it was: it asks nothing
	reconcileRelease(t, r)
	rollOut(t, c, webKey)
	seenTwice(t, c, r)
	installed := componentOf(t, c, "probe")
	if installed.State != k4allv1alpha1.ComponentStateInstalled {
		t.Fatalf("%s (%s), want Installed", installed.State, installed.Message)
	}

	hook := &operatorHook{waits: "not all runs"}
	r = &ReleaseReconciler{Client: r.Client, Scheme: r.Scheme, RestConfig: r.RestConfig, Log: r.Log}
	r.hookReg = hooks.NewRegistry(c, logr.Discard())
	r.hookReg.Register("probe", hook)
	byHand(t, c, 3)
	for range 2 {
		reconcileRelease(t, r)
		st := componentOf(t, c, "probe")
		if st.State != k4allv1alpha1.ComponentStateInstalled || !st.LastTransitionTime.Equal(&installed.LastTransitionTime) {
			t.Fatalf("after the update: %s (%s), want Installed as it was", st.State, st.Message)
		}
	}

	unmanaged := webSpec("registry.example/web:v2")
	unmanaged.Management = k4allv1alpha1.ComponentManagementUnmanaged
	setProbe(t, c, unmanaged)
	reconcileRelease(t, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateUnmanaged {
		t.Fatalf("%s (%s), want Unmanaged", st.State, st.Message)
	}
	if len(hook.asked) != 0 || appliedAgain(t, c, 3) {
		t.Fatalf("asked %d times, applied again: %t, want neither", len(hook.asked), appliedAgain(t, c, 3))
	}
}

// skippingHook is a hook that does not want the rollout of the DaemonSet
// "agent" waited for.
type skippingHook struct{ hooks.BaseHook }

func (skippingHook) SkipsRollout(_ k4allv1alpha1.ComponentSpec, w k4allv1alpha1.WorkloadReference) bool {
	return w.Kind == "DaemonSet" && w.Name == agentName
}

// A hook can name workloads whose rollout is not waited for
// (hooks.RolloutSkipper): a DaemonSet that cannot roll out on a node the
// cluster supports, as TopoLVM's on a node with no volume group (the
// hook's own test). The component still waits for its other workloads.
func TestReconcile_AWorkloadItsHookSkipsIsNotWaitedFor(t *testing.T) {
	spec := webSpec("registry.example/web:v1")
	spec.InlineManifests = append(spec.InlineManifests, agentManifest("registry.example/agent:v1"))
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": spec})
	ctx := context.Background()
	agent := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: webNamespace, Name: agentName}}
	t.Cleanup(func() { _ = c.Delete(context.Background(), agent) })
	r.hookReg = hooks.NewRegistry(c, logr.Discard())
	r.hookReg.Register("probe", skippingHook{})

	reconcileRelease(t, r)
	st := componentOf(t, c, "probe")
	want := []k4allv1alpha1.WorkloadReference{{Kind: "Deployment", Namespace: webNamespace, Name: webName}}
	if st.State != k4allv1alpha1.ComponentStateInstalling || st.Rollout == nil || !reflect.DeepEqual(st.Rollout.Workloads, want) {
		t.Fatalf("applied: %s (%s), rollout %+v, want Installing, waiting only for %v", st.State, st.Message, st.Rollout, want)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(agent), agent); err != nil {
		t.Fatalf("the DaemonSet was not applied: %v", err)
	}

	// The Deployment runs; no pod of the DaemonSet ever does.
	rollOut(t, c, webKey)
	seenTwice(t, c, r)
	st = componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateInstalled || st.Message != engine.InstalledMessage {
		t.Fatalf("the Deployment is rolled out: %s (%s), want Installed", st.State, st.Message)
	}

	// A component all of whose workloads are skipped waits for nothing.
	only := spec
	only.InlineManifests = []string{agentManifest("registry.example/agent:v2")}
	setProbe(t, c, only)
	reconcileRelease(t, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalled || st.Rollout != nil {
		t.Fatalf("only the DaemonSet is applied: %s (%s), rollout %+v, want Installed at once", st.State, st.Message, st.Rollout)
	}
}
