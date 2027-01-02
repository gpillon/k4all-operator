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
	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
	"github.com/gpillon/k4all-operator/internal/upgradegraph"
)

// The versions of the operator: the one that runs, the one that does not get
// Ready, and a later one.
const (
	opRuns  = "v0.10.0"
	opBad   = "v0.10.1"
	opLater = "v0.10.2"
	// opNewPod is the pod of opBad.
	opNewPod = "web-new-1"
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

// complete is the Deployment controller back at the old ReplicaSet: the way
// back is over.
func (u *operatorUpdate) complete() {
	u.t.Helper()
	rollOut(u.t, u.c, webKey)
	reconcileRelease(u.t, u.r)
	if back := wentBack(releaseOf(u.t, u.c)); back == nil || back.DoneAt == nil {
		u.t.Fatalf("the way back is not over: %+v", back)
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
	u.podWaits(opNewPod, "ImagePullBackOff")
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

// operatorWentBack is a cluster whose update to opBad just went back: the
// template and the entry of opRuns are in place, and the Deployment is not
// complete on them yet.
func operatorWentBack(t *testing.T) *operatorUpdate {
	t.Helper()
	u := installedOperator(t)
	u.fails()
	reconcileRelease(t, u.r)
	u.isBack()
	return u
}

// An update whose pod never gets Ready: at the Deployment's deadline the old
// operator puts its pod template and its entry back and says why, and it stays
// so.
func TestReconcile_AnOperatorThatDoesNotGetReadyGoesBack(t *testing.T) {
	u := operatorWentBack(t)
	message := u.component().Message
	for _, want := range []string{opBad + " did not get Ready", "(" + opRuns + ")", "ImagePullBackOff", "try 1 of 3"} {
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

	// It stays so, and the way back is over when the Deployment is complete on
	// the old template, which is looked at soon.
	if after := reconcileRelease(t, u.r).RequeueAfter; after > upgradeStepInterval {
		t.Errorf("the next look at the way back is after %s", after)
	}
	u.isBack()
	if back := wentBack(releaseOf(t, u.c)); back == nil || back.DoneAt != nil {
		t.Errorf("the way back is over before the Deployment is complete: %+v", back)
	}
	u.complete()
	u.isBack()
}

// The entry that failed, written again (a sync that goes on, a GitOps tool), is
// not applied and not fought over: the entry is left, no try is added, and the
// component says why. So it is before the way back is over, and after.
func TestReconcile_TheEntryThatWentBackWrittenAgainIsNoTry(t *testing.T) {
	u := operatorWentBack(t)
	generation := webDeployment(t, u.c).Generation
	u.ask(opBad)
	for over := range 2 {
		if over == 1 {
			u.complete()
		}
		reconcileRelease(t, u.r)
		if back := wentBack(releaseOf(t, u.c)); back.Tries != 1 || len(back.Reasons) != 1 {
			t.Errorf("the entry that failed, again, is a try: %+v", back)
		}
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
}

// A person starts that version again, at zero; the annotation of another one
// allows nothing.
func TestReconcile_APersonStartsTheOperatorThatWentBackAgain(t *testing.T) {
	u := operatorWentBack(t)
	u.complete()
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
	if back := wentBack(releaseOf(t, u.c)); back.Tries != 1 || len(back.Reasons) != 1 {
		t.Errorf("a person did not start the count at zero: %+v", back)
	}
}

// A later version needs nobody: it is applied, and ends all of it once it is
// Installed.
func TestReconcile_ALaterOperatorEndsTheWayBack(t *testing.T) {
	u := operatorWentBack(t)
	u.complete()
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
	u.r.Self.Name = opNewPod
	u.r.Version = opBad
	reconcileRelease(t, u.r)
	if webImage(t, u.c) != webImageAt(opBad) || u.condition() != nil {
		t.Errorf("the new operator went back: image %s, condition %+v", webImage(t, u.c), u.condition())
	}

	// Nor does it when the old one had begun to: it got Ready just then.
	rm := releaseOf(t, u.c)
	rm.Status.Operator.WentBack = &k4allv1alpha1.OperatorWentBack{
		Version: opBad, Hash: rm.Status.Components[operatorComponent].AppliedHash, Tries: 1, Reasons: []string{"late"},
		At: metav1.Now(), Message: "given up"}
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
	if err := u.c.Get(context.Background(), types.NamespacedName{Namespace: webNamespace, Name: opNewPod}, pod); err != nil {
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

// The release whose sync brings opBad, and its graph: blocked changes it.
const opRelease = "v2.5.1"

func opGraph(t *testing.T, blocked bool) staticGraph {
	t.Helper()
	doc, err := json.Marshal(map[string]any{
		"releases": []map[string]any{
			{"version": "v2.5.0", "kind": "minor", "minFrom": "v2.4.0", "kubernetes": "1.35.10", "crio": "1.35", "fedora": 45}},
		"clusterPatches": []map[string]any{{"version": opRelease, "imageRelease": "v2.5.0", "blocked": blocked,
			"manifest": "https://example.invalid/k4all-release.yaml", "manifestSha256": strings.Repeat("a", 64)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	g, err := upgradegraph.Parse(doc)
	if err != nil {
		t.Fatal(err)
	}
	return staticGraph{g}
}

// operatorTries is an operatorUpdate with the ClusterUpgrade that asks for
// opRelease, and the clock of that controller.
type operatorTries struct {
	*operatorUpdate
	up *upgradeTestbed
	// ahead is how far that clock is before the real one, which the release
	// controller writes the end of a way back with.
	ahead time.Duration
}

// triedOperator is a cluster where the first try of opBad failed, for the
// release that the ClusterUpgrade asks for, and its way back is over.
func triedOperator(t *testing.T) *operatorTries {
	t.Helper()
	u := &operatorTries{operatorUpdate: installedOperator(t), up: newUpgradeTestbed(t, upgradeNode("op-cp", "bootstrap", "v2.5.0"))}
	u.up.r.Graphs = opGraph(t, false)
	u.restart()
	u.up.reconcile() // creates the ClusterUpgrade
	u.upgrade(func(cu *k4allv1alpha1.ClusterUpgrade) { cu.Spec.TargetRelease = opRelease })
	u.up.reconcile()
	if got := u.up.node("op-cp").Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]; got != opRelease {
		t.Fatalf("the node is asked for %q", got)
	}
	// k4all-upgrade takes the request, and writes the entry.
	u.node(k4allv1alpha1.NodeUpgradePhaseAnnotation, "SYNC")
	u.fails()
	reconcileRelease(t, u.r)
	u.isBack()
	u.complete()
	if back := wentBack(releaseOf(t, u.c)); back.Release != opRelease {
		t.Fatalf("the release that asked is %q", back.Release)
	}
	return u
}

// restart is another process of the same operator: nothing but the cluster
// tells it where the update is.
func (u *operatorTries) restart() {
	u.r = &ReleaseReconciler{Client: u.r.Client, Scheme: u.r.Scheme, RestConfig: u.r.RestConfig, Log: logr.Discard(),
		Self: u.r.Self, Version: u.r.Version, AskPod: u.r.AskPod}
	u.up.r = &ClusterUpgradeReconciler{Client: u.c, Scheme: u.up.r.Scheme, APIReader: u.c, Graphs: u.up.r.Graphs, Self: u.up.r.Self,
		Now: func() time.Time { return time.Now().Add(u.ahead) }}
}

func (u *operatorTries) upgrade(change func(*k4allv1alpha1.ClusterUpgrade)) {
	u.t.Helper()
	cu := &k4allv1alpha1.ClusterUpgrade{}
	if err := u.c.Get(context.Background(), types.NamespacedName{Name: k4allv1alpha1.ClusterUpgradeName}, cu); err != nil {
		u.t.Fatal(err)
	}
	change(cu)
	if err := u.c.Update(context.Background(), cu); err != nil {
		u.t.Fatal(err)
	}
}

// node is what k4all-upgrade says on its Node.
func (u *operatorTries) node(annotation, value string) {
	u.t.Helper()
	n := u.up.node("op-cp")
	metav1.SetMetaDataAnnotation(&n.ObjectMeta, annotation, value)
	if err := u.c.Update(context.Background(), n); err != nil {
		u.t.Fatal(err)
	}
}

// pass is a reconcile of the ClusterUpgrade, and the two that a try takes of
// the release: it is counted and its entry written, and then it is applied.
func (u *operatorTries) pass() k4allv1alpha1.ClusterUpgradeStatus {
	u.t.Helper()
	cu := u.up.reconcile()
	reconcileRelease(u.t, u.r)
	reconcileRelease(u.t, u.r)
	return cu.Status
}

// allow writes RetryOperatorAnnotation: opBad is a person's word, and
// retryOperator what the ClusterUpgrade controller writes.
func (u *operatorTries) allow(value string) {
	u.t.Helper()
	rm := releaseOf(u.t, u.c)
	metav1.SetMetaDataAnnotation(&rm.ObjectMeta, RetryOperatorAnnotation, value)
	if err := u.c.Update(context.Background(), rm); err != nil {
		u.t.Fatal(err)
	}
}

// retry is a person's retry of the ClusterUpgrade.
func (u *operatorTries) retry() {
	u.t.Helper()
	u.upgrade(func(cu *k4allv1alpha1.ClusterUpgrade) {
		metav1.SetMetaDataAnnotation(&cu.ObjectMeta, k4allv1alpha1.ClusterUpgradeRetryAnnotation, "now")
	})
}

// counted checks how many tries began and failed, and whether opBad is what the
// Deployment has now.
func (u *operatorTries) counted(tries, failed int, runs bool) {
	u.t.Helper()
	back := wentBack(releaseOf(u.t, u.c))
	if back == nil || int(back.Tries) != tries || len(back.Reasons) != failed {
		u.t.Fatalf("%+v, want %d tries of which %d failed", back, tries, failed)
	}
	want := webImageAt(opRuns)
	if runs {
		want = webImageAt(opBad)
	}
	if got := webImage(u.t, u.c); got != want {
		u.t.Fatalf("the Deployment has the image %s, want %s", got, want)
	}
}

// says checks what the ClusterUpgrade is, and what it says.
func (u *operatorTries) says(status k4allv1alpha1.ClusterUpgradeStatus, phase k4allv1alpha1.ClusterUpgradePhase, what ...string) {
	u.t.Helper()
	if status.Phase != phase {
		u.t.Errorf("the ClusterUpgrade is %s, want %s: %s", status.Phase, phase, status.Message)
	}
	for _, want := range what {
		if !strings.Contains(status.Message, want) {
			u.t.Errorf("the ClusterUpgrade does not say %q: %s", want, status.Message)
		}
	}
}

// failsAgain is the try that runs at the Deployment's deadline, for reason, and
// its way back.
func (u *operatorTries) failsAgain(reason string) {
	u.t.Helper()
	u.podWaits(opNewPod, reason)
	u.late(true)
	reconcileRelease(u.t, u.r)
	u.isBack()
	u.complete()
}

// Three tries, 15 minutes after the way back each, with the reason of each one
// at the end; then only a person. The operator restarts after every step, and
// neither loses nor adds a try.
func TestOperatorTries_ThreeAndThenAPerson(t *testing.T) {
	u := triedOperator(t)
	for try := 2; try <= 3; try++ {
		u.restart()
		u.ahead = clusterupgrade.OperatorTryPause - time.Minute
		u.says(u.pass(), k4allv1alpha1.ClusterUpgradeProgressing, "ImagePullBackOff", fmt.Sprintf("try %d of 3", try), "starts at")
		u.counted(try-1, try-1, false)

		u.ahead = clusterupgrade.OperatorTryPause + time.Minute
		u.restart()
		u.pass()
		u.counted(try, try-1, true)
		if rm := releaseOf(t, u.c); rm.Annotations[RetryOperatorAnnotation] != "" || rm.Spec.Components[operatorComponent].Version != opBad {
			t.Errorf("in try %d: annotation %q, entry %s", try, rm.Annotations[RetryOperatorAnnotation], rm.Spec.Components[operatorComponent].Version)
		}

		// In the middle of it.
		u.restart()
		u.says(u.pass(), k4allv1alpha1.ClusterUpgradeProgressing, fmt.Sprintf("try %d of 3", try), " runs")
		u.counted(try, try-1, true)

		u.restart()
		u.failsAgain([]string{"ImagePullBackOff", "CrashLoopBackOff"}[try-2])
		u.counted(try, try, false)

		// What allowed the try that is over allows no other one.
		u.allow(retryOperator(opBad, int32(try)))
		reconcileRelease(t, u.r)
		reconcileRelease(t, u.r)
		u.counted(try, try, false)
		if said := releaseOf(t, u.c).Annotations[RetryOperatorAnnotation]; said != "" {
			t.Errorf("the annotation %q is still there", said)
		}
	}

	u.ahead = 24 * time.Hour
	u.says(u.pass(), k4allv1alpha1.ClusterUpgradeFailed, "try 1: ", "try 2: ", "try 3: ", "CrashLoopBackOff", "not tried again by itself")
	u.counted(3, 3, false)
	if message := u.component().Message; !strings.Contains(message, "kubectl annotate releasemanifest k4all "+RetryOperatorAnnotation+"="+opBad) {
		t.Errorf("the component does not say how it is tried again: %s", message)
	}

	// A person retries: the count starts at zero, and the first try at once.
	u.retry()
	u.pass()
	u.counted(0, 0, false)
	if c := u.condition(); c != nil {
		t.Errorf("the condition is there after a person started again: %+v", c)
	}
	u.pass()
	u.counted(1, 0, true)
}

// k4all-upgrade stops waiting after the second try, in HOLD with what the
// component said then. After the third the upgrade is Failed because of the
// tries, without that text. What it says to do works in that order: the retry
// with the node in HOLD, and there clear-hold and resume once the version runs.
func TestOperatorTries_TheNodeIsInHold(t *testing.T) {
	u := triedOperator(t)
	u.ahead = clusterupgrade.OperatorTryPause + time.Minute
	u.pass()
	u.failsAgain("ImagePullBackOff")
	u.counted(2, 2, false)
	u.up.report("op-cp", k4allv1alpha1.NodeUpgradePhaseAnnotation, "HOLD", k4allv1alpha1.NodeUpgradeMessageAnnotation,
		"cluster patch "+opRelease+": k4all-operator "+opBad+" not running after 45 minutes (state Installed): "+u.component().Message)
	if said := u.up.node("op-cp").Annotations[k4allv1alpha1.NodeUpgradeMessageAnnotation]; !strings.Contains(said, "That was try 2 of 3: the next one starts") {
		t.Fatalf("the node says: %s", said)
	}
	// The agent has read the request.
	u.ahead += 2 * time.Minute
	const onTheNode = "k4all-upgrade on op-cp has stopped waiting for k4all-operator " + opBad + " (HOLD): once that version runs, " +
		"run there: sudo k4all-upgrade clear-hold && sudo k4all-upgrade resume"
	u.says(u.pass(), k4allv1alpha1.ClusterUpgradeProgressing, "try 3 of 3", onTheNode)
	u.counted(3, 2, true)
	u.failsAgain("ImagePullBackOff")
	u.counted(3, 3, false)

	status := u.pass()
	u.says(status, k4allv1alpha1.ClusterUpgradeFailed)
	want := wentBack(releaseOf(t, u.c)).Message + "; it is not tried again by itself; a newer version is. To try it again, once the cause is gone: " +
		"kubectl annotate clusterupgrade k4all " + k4allv1alpha1.ClusterUpgradeRetryAnnotation + "=now --overwrite; " + onTheNode
	failed := meta.FindStatusCondition(status.Conditions, k4allv1alpha1.ConditionFailed)
	if failed == nil || failed.Status != metav1.ConditionTrue || failed.Reason != k4allv1alpha1.ConditionOperatorWentBack ||
		failed.Message != want || status.Message != want {
		t.Errorf("after the third try: %s\ncondition %+v\nwant %s", status.Message, failed, want)
	}
	if n := status.Nodes[0]; n.Reason != k4allv1alpha1.NodeReasonHostHold || n.Message != onTheNode {
		t.Errorf("the node after the third try: %+v", n)
	}

	u.retry()
	u.says(u.pass(), k4allv1alpha1.ClusterUpgradeProgressing, onTheNode)
	u.counted(0, 0, false)
	u.says(u.pass(), k4allv1alpha1.ClusterUpgradeProgressing, "try 1 of 3", onTheNode)
	u.counted(1, 0, true)
	// A retry while it runs is of that try.
	u.retry()
	u.says(u.pass(), k4allv1alpha1.ClusterUpgradeProgressing, "that runs is the first one now")
	u.counted(1, 0, true)
	rollOut(t, u.c, webKey)
	u.r.Self.Name, u.r.Version = opNewPod, opBad
	u.restart()
	seenTwice(t, u.c, u.r)
	if back := wentBack(releaseOf(t, u.c)); back != nil {
		t.Fatalf("the version runs, and %+v", back)
	}

	// clear-hold and resume: the sync goes on, finds the version there and
	// writes the rest of the release.
	u.up.report("op-cp", k4allv1alpha1.NodeUpgradePhaseAnnotation, "SYNC", k4allv1alpha1.NodeUpgradeMessageAnnotation, "")
	u.says(u.pass(), k4allv1alpha1.ClusterUpgradeProgressing)
	u.up.setImageTag(releaseOf(t, u.c), opRelease)
	u.up.report("op-cp", k4allv1alpha1.NodeUpgradePhaseAnnotation, "", k4allv1alpha1.NodeUpgradeDoneAnnotation, opRelease)
	u.pass()
	u.says(u.pass(), k4allv1alpha1.ClusterUpgradeSucceeded)
}

// A retry while the second try runs makes it the first: two more follow.
func TestOperatorTries_ARetryWhileATryRuns(t *testing.T) {
	u := triedOperator(t)
	u.ahead = clusterupgrade.OperatorTryPause + time.Minute
	u.pass()
	u.counted(2, 1, true)
	u.retry()
	u.says(u.pass(), k4allv1alpha1.ClusterUpgradeProgressing, "that runs is the first one now")
	u.counted(1, 0, true)
	u.says(u.pass(), k4allv1alpha1.ClusterUpgradeProgressing, "try 1 of 3", " runs")
	u.failsAgain("ImagePullBackOff")
	u.counted(1, 1, false)
}

// A person's word that the release controller has not read yet stays, when the
// next try is due just then: the count starts at zero.
func TestOperatorTries_APersonIsNotOvertakenByTheNextTry(t *testing.T) {
	for _, where := range []string{"ClusterUpgrade", "ReleaseManifest"} {
		t.Run(where, func(t *testing.T) {
			u := triedOperator(t)
			if where == "ClusterUpgrade" {
				u.retry()
				u.up.reconcile()
			} else {
				u.allow(opBad)
			}
			u.ahead = clusterupgrade.OperatorTryPause
			u.up.reconcile()
			reconcileRelease(t, u.r)
			u.counted(0, 0, false)
			u.pass()
			u.counted(1, 0, true)
		})
	}
}

// A retry of the ClusterUpgrade while the release has the entry that failed
// again, as after a sync of k4all-upgrade that went on: the old entry is put
// back, and the first try begins once nothing holds it. The entry that comes
// again meanwhile does not start it.
func TestOperatorTries_ARetryAsksWhatEveryTryAsks(t *testing.T) {
	pause := func(u *operatorTries, paused bool) {
		u.upgrade(func(cu *k4allv1alpha1.ClusterUpgrade) { cu.Spec.Paused = paused })
	}
	create := func(u *operatorTries, obj client.Object, status func()) {
		u.t.Helper()
		if err := u.c.Create(context.Background(), obj); err != nil {
			u.t.Fatal(err)
		}
		u.t.Cleanup(func() { _ = u.c.Delete(context.Background(), obj) })
		if status != nil {
			status()
			if err := u.c.Status().Update(context.Background(), obj); err != nil {
				u.t.Fatal(err)
			}
		}
	}
	remove := func(u *operatorTries, obj client.Object) {
		u.t.Helper()
		if err := u.c.Delete(context.Background(), obj); err != nil {
			u.t.Fatal(err)
		}
	}
	network := &k4allv1alpha1.ClusterNetwork{ObjectMeta: metav1.ObjectMeta{Name: "tries"}, Spec: k4allv1alpha1.ClusterNetworkSpec{Bridge: "br-tries"}}
	join := &k4allv1alpha1.NodeJoinRequest{ObjectMeta: metav1.ObjectMeta{Name: "tries"}, Spec: k4allv1alpha1.NodeJoinRequestSpec{Role: k4allv1alpha1.NodeJoinControl}}
	for _, tc := range []struct {
		name        string
		hold, allow func(*operatorTries)
		phase       k4allv1alpha1.ClusterUpgradePhase
		says        string
	}{
		{name: "nothing holds it"},
		{"paused", func(u *operatorTries) { pause(u, true) }, func(u *operatorTries) { pause(u, false) },
			k4allv1alpha1.ClusterUpgradePaused, "the upgrade is paused"},
		{"a network change", func(u *operatorTries) { create(u, network, nil) }, func(u *operatorTries) { remove(u, network) },
			k4allv1alpha1.ClusterUpgradeProgressing, "until the network change is over"},
		{"a control plane joins", func(u *operatorTries) {
			create(u, join, func() {
				join.Status.Phase, join.Status.ExpiresAt = k4allv1alpha1.NodeJoinReady, ptr.To(metav1.NewTime(time.Now().Add(time.Hour)))
			})
		}, func(u *operatorTries) { remove(u, join) }, k4allv1alpha1.ClusterUpgradeProgressing, "waiting for the new control plane"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := triedOperator(t)
			u.ask(opBad)
			reconcileRelease(t, u.r)
			u.counted(1, 1, false)
			if tc.hold != nil {
				tc.hold(u)
			}
			u.retry()
			u.pass()
			u.counted(0, 0, false)
			rm := releaseOf(t, u.c)
			if st := rm.Status.Components[operatorComponent]; rm.Spec.Components[operatorComponent].Version != opRuns ||
				st.State != k4allv1alpha1.ComponentStateInstalled || st.InstalledVersion != opRuns {
				t.Errorf("after the retry the entry is %s, and the component %s %s (%s)", rm.Spec.Components[operatorComponent].Version,
					st.State, st.InstalledVersion, st.Message)
			}
			if tc.hold != nil {
				u.says(u.pass(), tc.phase, "try 1 of 3", tc.says)
				u.counted(0, 0, false)
				u.ask(opBad)
				u.says(u.pass(), tc.phase, "try 1 of 3", tc.says)
				u.counted(0, 0, false)
				tc.allow(u)
			}
			u.pass()
			u.counted(1, 0, true)
		})
	}
}

// A person's word on the ReleaseManifest asks nothing: with the entry that
// failed there, the first try begins at once, also while the ClusterUpgrade is
// paused, and after a retry there that waits.
func TestOperatorTries_TheWordOnTheReleaseManifestAsksNothing(t *testing.T) {
	u := triedOperator(t)
	u.upgrade(func(cu *k4allv1alpha1.ClusterUpgrade) { cu.Spec.Paused = true })
	u.retry()
	u.pass()
	u.ask(opBad)
	u.says(u.pass(), k4allv1alpha1.ClusterUpgradePaused, "the upgrade is paused")
	u.counted(0, 0, false)
	u.allow(opBad)
	// A retry of the ClusterUpgrade does not take its place.
	u.retry()
	u.up.reconcile()
	reconcileRelease(t, u.r)
	u.counted(1, 0, true)
}

// A try that is counted and whose entry is not written yet, because the
// operator stopped there, goes on and is counted once.
func TestOperatorTries_ATryThatIsInterruptedAtItsStart(t *testing.T) {
	u := triedOperator(t)
	u.ahead = clusterupgrade.OperatorTryPause
	watcher, err := client.NewWithWatch(envtestConfig(t), client.Options{Scheme: gateScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	u.r.Client = interceptor.NewClient(watcher, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if patch.Type() == types.JSONPatchType {
				return errors.New("the API server went away")
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	u.pass()
	u.counted(2, 1, false)

	u.r.Client = u.c
	u.restart()
	u.pass()
	u.counted(2, 1, true)
}

// A try that succeeds ends all of it: the new operator leads.
func TestOperatorTries_TheSecondSucceeds(t *testing.T) {
	u := triedOperator(t)
	u.ahead = clusterupgrade.OperatorTryPause
	u.pass()
	u.counted(2, 1, true)
	rollOut(t, u.c, webKey)
	u.r.Self.Name, u.r.Version = opNewPod, opBad
	u.restart()
	seenTwice(t, u.c, u.r)
	rm := releaseOf(t, u.c)
	if st := rm.Status.Components[operatorComponent]; st.State != k4allv1alpha1.ComponentStateInstalled || st.InstalledVersion != opBad ||
		wentBack(rm) != nil || u.condition() != nil {
		t.Errorf("the second try: %s %s (%s), %+v, %+v", st.State, st.InstalledVersion, st.Message, wentBack(rm), u.condition())
	}
	status := u.up.reconcile().Status
	u.says(status, k4allv1alpha1.ClusterUpgradeProgressing)
	if strings.Contains(status.Message, "did not get Ready") {
		t.Errorf("the ClusterUpgrade still says: %s", status.Message)
	}
}

// What holds a try between two of them, and what ends them.
func TestOperatorTries_BlockedPausedStopped(t *testing.T) {
	u := triedOperator(t)
	u.ahead = time.Hour

	u.up.r.Graphs = opGraph(t, true)
	u.says(u.pass(), k4allv1alpha1.ClusterUpgradeFailed, "blocks "+opRelease)
	u.counted(1, 1, false)
	u.up.r.Graphs = opGraph(t, false)

	u.upgrade(func(cu *k4allv1alpha1.ClusterUpgrade) { cu.Spec.Paused = true })
	u.says(u.pass(), k4allv1alpha1.ClusterUpgradePaused, "ImagePullBackOff", "paused")
	u.counted(1, 1, false)

	u.upgrade(func(cu *k4allv1alpha1.ClusterUpgrade) { cu.Spec.Paused, cu.Spec.TargetRelease = false, "" })
	u.says(u.pass(), k4allv1alpha1.ClusterUpgradeProgressing, "stopping after op-cp", "nothing asks for "+opRelease)
	u.counted(1, 1, false)
	// k4all-upgrade stops waiting, and the request is taken back.
	u.node(k4allv1alpha1.NodeUpgradePhaseAnnotation, "HOLD")
	u.pass()
	u.says(u.pass(), k4allv1alpha1.ClusterUpgradeIdle, "nothing asks for "+opRelease)
	u.counted(1, 1, false)

	// A new request is a person's: it starts at zero.
	u.upgrade(func(cu *k4allv1alpha1.ClusterUpgrade) { cu.Spec.TargetRelease = opRelease })
	u.pass()
	u.counted(0, 0, false)
}

// Another version, and another entry of the same version, start at zero, and a
// try never takes the place of one.
func TestOperatorTries_AnotherEntryStartsAtZero(t *testing.T) {
	u := triedOperator(t)
	failed := wentBack(releaseOf(t, u.c)).Hash
	good := u.source
	for i, tc := range []struct{ version, source string }{{opBad, good + "?other"}, {opLater, good}} {
		u.source = tc.source
		u.ask(tc.version)
		// The next try of the one before was due just then: it does not begin.
		u.allow(retryOperator(opBad, 2))
		reconcileRelease(t, u.r)
		if back := wentBack(releaseOf(t, u.c)); back == nil || back.Hash != failed || back.Tries != 1 {
			t.Fatalf("before %s works: %+v", tc.version, back)
		}
		if got := releaseOf(t, u.c).Spec.Components[operatorComponent]; got.Version != tc.version || got.Source != tc.source {
			t.Fatalf("the entry is %s from %s", got.Version, got.Source)
		}
		if got := webImage(t, u.c); got != webImageAt(tc.version) {
			t.Fatalf("the Deployment has the image %s", got)
		}
		// The ClusterUpgrade does not say that one starts, until this one is there.
		u.ahead = time.Hour
		if status := u.up.reconcile().Status; strings.Contains(status.Message, "starts now") || releaseOf(t, u.c).Annotations[RetryOperatorAnnotation] != "" {
			t.Errorf("while %s from %s rolls out: %s", tc.version, tc.source, status.Message)
		}
		u.replicaSet(fmt.Sprintf("web-other-%d", i))
		u.late(true)
		reconcileRelease(t, u.r)
		back := wentBack(releaseOf(t, u.c))
		if back == nil || back.Version != tc.version || back.Hash == failed || back.Tries != 1 || len(back.Reasons) != 1 {
			t.Fatalf("after %s from %s: %+v", tc.version, tc.source, back)
		}
		failed = back.Hash
		u.complete()
	}
}

// The entry of before, written by somebody in the middle of a try, ends that
// try, and the operator goes back at once. Another version ends all of them.
func TestOperatorTries_AnotherEntryInTheMiddleOfATry(t *testing.T) {
	u := triedOperator(t)
	u.ahead = clusterupgrade.OperatorTryPause
	u.pass()
	u.counted(2, 1, true)
	u.ask(opRuns)
	reconcileRelease(t, u.r)
	u.isBack()
	u.counted(2, 2, false)
	u.complete()
	if message := u.component().Message; !strings.Contains(message, "try 2: its entry was taken back") {
		t.Errorf("the component says: %s", message)
	}

	u.ahead += time.Minute
	u.pass()
	u.counted(3, 2, true)
	u.ask(opLater)
	reconcileRelease(t, u.r)
	if back := wentBack(releaseOf(t, u.c)); back != nil || webImage(t, u.c) != webImageAt(opLater) {
		t.Errorf("another version in the middle of a try: %+v, image %s", back, webImage(t, u.c))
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
