package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The versions of the operator: the one that runs, the one that does not get
// Ready, and a later one.
const (
	opRuns  = "v0.10.0"
	opBad   = "v0.10.1"
	opLater = "v0.10.2"
	// opEnv is a variable that only the manifest of opRuns has.
	opEnv = "ONLY_IN_THE_FIRST"
)

// operatorUpdate is a cluster whose operator is the web Deployment of the
// workloads tests, with the test in the place of the Deployment controller.
type operatorUpdate struct {
	t      *testing.T
	c      client.Client
	r      *ReleaseReconciler
	source string
	// fetched is how often the manifest of opRuns was downloaded.
	fetched atomic.Int32
}

func (u *operatorUpdate) entry(version string) k4allv1alpha1.ComponentSpec {
	return k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeManifest, Management: k4allv1alpha1.ComponentManagementManaged, Version: version, Source: u.source}
}

// installedOperator is a cluster where opRuns is Installed and leads: its pod
// is of the Deployment's ReplicaSet.
func installedOperator(t *testing.T) *operatorUpdate {
	t.Helper()
	u := &operatorUpdate{t: t}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		version := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")[0]
		manifest := webManifest(webImageAt(version))
		if version == opRuns {
			u.fetched.Add(1)
			manifest += "          env:\n            - name: " + opEnv + "\n              value: \"1\"\n"
		}
		_, _ = w.Write([]byte(manifest))
	}))
	t.Cleanup(srv.Close)
	u.source = srv.URL + "/{{ version }}/install.yaml"
	u.c, u.r = releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{operatorComponent: u.entry(opRuns)})
	u.r.Self = types.NamespacedName{Namespace: webNamespace, Name: "web-old-1"}
	u.r.Version = opRuns
	u.r.AskPod = func(context.Context, string) string { return "" }
	reconcileRelease(t, u.r)
	u.replicaSet("web-old")
	rollOut(t, u.c, webKey)
	seenTwice(t, u.c, u.r)
	if st := u.component(); st.State != k4allv1alpha1.ComponentStateInstalled || st.InstalledVersion != opRuns {
		t.Fatalf("the operator is %s %s (%s)", st.State, st.InstalledVersion, st.Message)
	}
	return u
}

// replicaSet is what the Deployment controller makes of the Deployment's
// template: a ReplicaSet and its pod.
func (u *operatorUpdate) replicaSet(name string) {
	u.t.Helper()
	ctx := context.Background()
	d := webDeployment(u.t, u.c)
	template := *d.Spec.Template.DeepCopy()
	template.Labels[appsv1.DefaultDeploymentUniqueLabelKey] = name
	rs := &appsv1.ReplicaSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: webNamespace, Name: name, Labels: template.Labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(d, appsv1.SchemeGroupVersion.WithKind("Deployment"))}},
		Spec: appsv1.ReplicaSetSpec{Replicas: ptr.To(int32(1)), Template: template,
			Selector: &metav1.LabelSelector{MatchLabels: template.Labels}},
	}
	if err := u.c.Create(ctx, rs); err != nil {
		u.t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: webNamespace, Name: name + "-1", Labels: template.Labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(rs, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}},
		Spec: template.Spec,
	}
	if err := u.c.Create(ctx, pod); err != nil {
		u.t.Fatal(err)
	}
	u.t.Cleanup(func() { _ = u.c.Delete(context.Background(), rs) })
}

// ask writes the entry of version as k4all-upgrade's first step does.
func (u *operatorUpdate) ask(version string) {
	u.t.Helper()
	patch, err := json.Marshal([]map[string]any{{"op": "add", "path": "/spec/components/" + operatorComponent, "value": u.entry(version)}})
	if err != nil {
		u.t.Fatal(err)
	}
	rm := &k4allv1alpha1.ReleaseManifest{ObjectMeta: metav1.ObjectMeta{Name: "k4all"}}
	if err := u.c.Patch(context.Background(), rm, client.RawPatch(types.JSONPatchType, patch), client.FieldOwner("kubectl-patch")); err != nil {
		u.t.Fatal(err)
	}
}

func (u *operatorUpdate) component() k4allv1alpha1.ComponentStatus {
	u.t.Helper()
	return componentOf(u.t, u.c, operatorComponent)
}

// late is the cluster past the time limit of the rollout: the old pod is
// there, and the new one is not Ready.
func (u *operatorUpdate) late(deadline bool) {
	u.t.Helper()
	ctx := context.Background()
	rm := releaseOf(u.t, u.c)
	st := rm.Status.Components[operatorComponent]
	if st.Rollout == nil {
		u.t.Fatalf("the operator waits for no rollout (%s: %s)", st.State, st.Message)
	}
	st.Rollout.Since = metav1.NewTime(time.Now().Add(-workloadsWait - time.Minute))
	rm.Status.Components[operatorComponent] = st
	if err := u.c.Status().Update(ctx, rm); err != nil {
		u.t.Fatal(err)
	}
	d := webDeployment(u.t, u.c)
	progressing := appsv1.DeploymentCondition{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue, Reason: "ReplicaSetUpdated"}
	if deadline {
		progressing.Status, progressing.Reason = corev1.ConditionFalse, "ProgressDeadlineExceeded"
	}
	d.Status = appsv1.DeploymentStatus{ObservedGeneration: d.Generation, Replicas: 2, UpdatedReplicas: 1, ReadyReplicas: 1,
		AvailableReplicas: 1, UnavailableReplicas: 1, Conditions: []appsv1.DeploymentCondition{progressing}}
	if err := u.c.Status().Update(ctx, d); err != nil {
		u.t.Fatal(err)
	}
}

// podWaits is a container of the pod that cannot start.
func (u *operatorUpdate) podWaits(name, reason string) {
	u.t.Helper()
	pod := &corev1.Pod{}
	if err := u.c.Get(context.Background(), types.NamespacedName{Namespace: webNamespace, Name: name}, pod); err != nil {
		u.t.Fatal(err)
	}
	pod.Status = corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{{
		Name: "web", Image: pod.Spec.Containers[0].Image, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}}}}
	if err := u.c.Status().Update(context.Background(), pod); err != nil {
		u.t.Fatal(err)
	}
}

// fails is an update to opBad that does not get Ready, up to the reconcile
// that goes back.
func (u *operatorUpdate) fails() {
	u.t.Helper()
	u.ask(opBad)
	reconcileRelease(u.t, u.r)
	if got := webImage(u.t, u.c); got != webImageAt(opBad) {
		u.t.Fatalf("the Deployment has the image %s: the new version was not applied", got)
	}
	u.replicaSet("web-new")
	u.podWaits("web-new-1", "ImagePullBackOff")
	u.late(true)
}

func (u *operatorUpdate) condition() *metav1.Condition {
	u.t.Helper()
	return meta.FindStatusCondition(releaseOf(u.t, u.c).Status.Conditions, k4allv1alpha1.ConditionOperatorWentBack)
}

// isBack checks that opRuns is what the cluster asks for and has, that nothing
// of its manifest was applied for it, and that the release is Ready.
func (u *operatorUpdate) isBack() {
	u.t.Helper()
	rs := &appsv1.ReplicaSet{}
	if err := u.c.Get(context.Background(), types.NamespacedName{Namespace: webNamespace, Name: "web-old"}, rs); err != nil {
		u.t.Fatal(err)
	}
	if d := webDeployment(u.t, u.c); !sameTemplate(rs.Spec.Template, d.Spec.Template) {
		u.t.Errorf("the Deployment's pod template is not the old ReplicaSet's:\n%+v\n%+v", d.Spec.Template, rs.Spec.Template)
	}
	rm := releaseOf(u.t, u.c)
	if got := rm.Spec.Components[operatorComponent].Version; got != opRuns {
		u.t.Errorf("the entry asks for %s, want %s", got, opRuns)
	}
	st := rm.Status.Components[operatorComponent]
	if st.State != k4allv1alpha1.ComponentStateInstalled || st.InstalledVersion != opRuns || st.Rollout != nil {
		u.t.Errorf("the component is %s %s, rollout %v (%s)", st.State, st.InstalledVersion, st.Rollout, st.Message)
	}
	if ready := readyOf(u.t, u.c); ready.Status != metav1.ConditionTrue {
		u.t.Errorf("Ready = %s %s: %s", ready.Status, ready.Reason, ready.Message)
	}
	if c := u.condition(); c == nil || c.Status != metav1.ConditionTrue || c.Message != st.Message {
		u.t.Errorf("OperatorWentBack = %+v, want True with the component's message", c)
	}
	if n := u.fetched.Load(); n != 1 {
		u.t.Errorf("the old version's manifest was read %d times: it brings its CRDs back", n)
	}
}

// An update whose pod never gets Ready: at the Deployment's deadline the old
// operator puts its pod template and its entry back and says why, and it stays
// so. The entry that failed, written again, is not applied and not fought
// over; a person allows it once more, and a later version needs nobody.
func TestReconcile_AnOperatorThatDoesNotGetReadyGoesBack(t *testing.T) {
	u := installedOperator(t)
	u.fails()
	reconcileRelease(t, u.r)
	u.isBack()
	message := u.component().Message
	for _, want := range []string{opBad + " did not get Ready", "(" + opRuns + ")", "ImagePullBackOff",
		"kubectl annotate releasemanifest k4all " + RetryOperatorAnnotation + "=" + opBad} {
		if !strings.Contains(message, want) {
			t.Errorf("the message does not say %q: %s", want, message)
		}
	}
	for _, f := range releaseOf(t, u.c).ManagedFields {
		if f.Manager == releaseFieldManager && f.Operation == metav1.ManagedFieldsOperationUpdate {
			message = ""
		}
	}
	if message != "" {
		t.Errorf("the entry was not put back as %s", releaseFieldManager)
	}

	// It stays so.
	generation := webDeployment(t, u.c).Generation
	reconcileRelease(t, u.r)
	u.isBack()

	// The same entry again (a sync that goes on, a GitOps tool): nothing is
	// applied, the entry is left, and the component says why.
	u.ask(opBad)
	for range 2 {
		reconcileRelease(t, u.r)
		st := u.component()
		if st.State != k4allv1alpha1.ComponentStateFailed || st.InstalledVersion != opRuns || !strings.HasPrefix(st.Message, operatorRefusedPrefix) {
			t.Errorf("the entry that failed, again: %s %s (%s)", st.State, st.InstalledVersion, st.Message)
		}
		if got := releaseOf(t, u.c).Spec.Components[operatorComponent].Version; got != opBad {
			t.Errorf("the entry was changed to %s: two writers would fight over it", got)
		}
	}
	// Back at the entry of what runs: Installed, with no apply.
	u.ask(opRuns)
	reconcileRelease(t, u.r)
	u.isBack()
	if got := webDeployment(t, u.c).Generation; got != generation {
		t.Errorf("the Deployment changed (generation %d, was %d)", got, generation)
	}

	// A person allows another try of that version; the annotation of another
	// one allows nothing.
	for _, tc := range []struct{ allowed, image string }{{opLater, opRuns}, {opBad, opBad}} {
		rm := releaseOf(t, u.c)
		metav1.SetMetaDataAnnotation(&rm.ObjectMeta, RetryOperatorAnnotation, tc.allowed)
		if err := u.c.Update(context.Background(), rm); err != nil {
			t.Fatal(err)
		}
		u.ask(opBad)
		reconcileRelease(t, u.r)
		if got := webImage(t, u.c); got != webImageAt(tc.image) {
			t.Errorf("%s allowed: the Deployment has the image %s, want %s", tc.allowed, got, webImageAt(tc.image))
		}
	}
	if _, still := releaseOf(t, u.c).Annotations[RetryOperatorAnnotation]; still {
		t.Error("the annotation is still there after the try it allowed")
	}
	if c := u.condition(); c != nil {
		t.Errorf("the condition is there during the new try: %+v", c)
	}
	u.late(true)
	reconcileRelease(t, u.r)
	u.isBack()

	// A later version is applied, and ends all of it once it is Installed.
	u.ask(opLater)
	reconcileRelease(t, u.r)
	if c := u.condition(); c == nil {
		t.Error("the condition went away before another version works")
	}
	rollOut(t, u.c, webKey)
	u.r.Version = opLater
	seenTwice(t, u.c, u.r)
	rm := releaseOf(t, u.c)
	if st := rm.Status.Components[operatorComponent]; st.State != k4allv1alpha1.ComponentStateInstalled || st.InstalledVersion != opLater {
		t.Errorf("the later version: %s %s (%s)", st.State, st.InstalledVersion, st.Message)
	}
	if o := rm.Status.Operator; u.condition() != nil || o == nil || o.WentBack != nil || ptr.Deref(notedEntry(rm), k4allv1alpha1.ComponentSpec{}).Version != opLater {
		t.Errorf("after the later version: condition %+v, status.operator %+v", u.condition(), o)
	}
	// What came back with the old template goes with the next version that
	// does not have it.
	if env := webDeployment(t, u.c).Spec.Template.Spec.Containers[0].Env; len(env) != 0 {
		t.Errorf("%v stayed in the Deployment", env)
	}
}

// Neither a rollout that the Deployment has not given up nor the new operator
// itself goes back.
func TestReconcile_WhatIsNoReasonToGoBack(t *testing.T) {
	u := installedOperator(t)
	u.fails()
	u.late(false)
	reconcileRelease(t, u.r)
	if st := u.component(); st.State != k4allv1alpha1.ComponentStateFailed || webImage(t, u.c) != webImageAt(opBad) || u.condition() != nil {
		t.Errorf("before the Deployment's deadline: %s (%s), image %s", st.State, st.Message, webImage(t, u.c))
	}

	u.late(true)
	u.r.Self.Name = "web-new-1"
	u.r.Version = opBad
	reconcileRelease(t, u.r)
	if webImage(t, u.c) != webImageAt(opBad) || u.condition() != nil {
		t.Errorf("the new operator went back: image %s, condition %+v", webImage(t, u.c), u.condition())
	}

	// Nor does it when the old one had begun to: it got Ready just then.
	rm := releaseOf(t, u.c)
	rm.Status.Operator.WentBack = &k4allv1alpha1.OperatorWentBack{
		Version: opBad, Hash: rm.Status.Components[operatorComponent].AppliedHash, At: metav1.Now(), Message: "given up"}
	if err := u.c.Status().Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
	rollOut(t, u.c, webKey)
	seenTwice(t, u.c, u.r)
	rm = releaseOf(t, u.c)
	if st := rm.Status.Components[operatorComponent]; rm.Spec.Components[operatorComponent].Version != opBad || webImage(t, u.c) != webImageAt(opBad) ||
		st.State != k4allv1alpha1.ComponentStateInstalled || st.InstalledVersion != opBad || rm.Status.Operator.WentBack != nil {
		t.Errorf("the new operator, given up and Ready: entry %s, %s %s (%s), %+v", rm.Spec.Components[operatorComponent].Version,
			st.State, st.InstalledVersion, st.Message, rm.Status.Operator.WentBack)
	}
}

// A pod that runs and does not get Ready is asked why.
func TestReconcile_TheWayBackSaysWhatTheNewPodAnswers(t *testing.T) {
	u := installedOperator(t)
	u.r.AskPod = func(_ context.Context, url string) string { return "a right is missing, asked at " + url }
	u.ask(opBad)
	reconcileRelease(t, u.r)
	d := webDeployment(t, u.c)
	d.Spec.Template.Spec.Containers[0].ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
		HTTPGet: &corev1.HTTPGetAction{Path: "/readyz", Port: intstr.FromInt32(8081)}}}
	if err := u.c.Update(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	u.replicaSet("web-new")
	pod := &corev1.Pod{}
	if err := u.c.Get(context.Background(), types.NamespacedName{Namespace: webNamespace, Name: "web-new-1"}, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.7", PodIPs: []corev1.PodIP{{IP: "10.0.0.7"}}}
	if err := u.c.Status().Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	u.late(true)
	reconcileRelease(t, u.r)
	if message := u.component().Message; !strings.Contains(message, "its pod says: a right is missing, asked at http://10.0.0.7:8081/readyz") {
		t.Errorf("message: %s", message)
	}
}

// An operator that stops on the way back, or whose write is refused, goes on
// from the note; with none of what it noted when it was Installed, it still
// knows its own version.
func TestReconcile_AWayBackThatIsInterruptedGoesOn(t *testing.T) {
	u := installedOperator(t)
	rm := releaseOf(t, u.c)
	rm.Status.Operator = nil
	if err := u.c.Status().Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
	u.fails()

	cfg := envtestConfig(t)
	watcher, err := client.NewWithWatch(cfg, client.Options{Scheme: gateScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	good := u.r.Client
	u.r.Client = interceptor.NewClient(watcher, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if patch.Type() == types.JSONPatchType {
				return errors.New("the API server went away")
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	reconcileRelease(t, u.r)
	st := u.component()
	if st.State != k4allv1alpha1.ComponentStateFailed || !strings.Contains(st.Message, "going back is not over") {
		t.Errorf("after a write that failed: %s (%s)", st.State, st.Message)
	}
	if got := webImage(t, u.c); got != webImageAt(opRuns) {
		t.Errorf("the Deployment has the image %s", got)
	}

	// Another process of the same operator.
	u.r = &ReleaseReconciler{Client: good, Scheme: u.r.Scheme, RestConfig: cfg, Log: logr.Discard(), Self: u.r.Self, Version: u.r.Version}
	reconcileRelease(t, u.r)
	u.isBack()
	if entry := releaseOf(t, u.c).Spec.Components[operatorComponent]; entry.Source != u.source {
		t.Errorf("the entry has the source %s", entry.Source)
	}
}

func TestAskPod_GivesTheAnswerThatIsNotGood(t *testing.T) {
	code := http.StatusServiceUnavailable
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		_, _ = fmt.Fprintln(w, "the CRD x is older\nthan this operator")
	}))
	defer srv.Close()
	if got := askPod(context.Background(), srv.URL); got != "the CRD x is older than this operator" {
		t.Errorf("got %q", got)
	}
	code = http.StatusOK
	if got := askPod(context.Background(), srv.URL); got != "" {
		t.Errorf("a pod that is Ready says %q", got)
	}
}
