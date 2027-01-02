package controller

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"helm.sh/helm/v3/pkg/action"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// gpillon/k4all-operator#226: the images of a DaemonSet are on the nodes before
// the DaemonSet changes. A real API server, and a test that is the kubelet: it
// answers each look at the pod that loads images.

const (
	loadsImages = "k4all.magesgate.com/loads-images" // written out: a rename must fail these tests
	imagesAgent = "agent"
	agentNode   = "images-probe-1"
	firstImage  = "registry.example/agent:1.0.0"

	// What a kubelet says of a container: it has the image, and there is no
	// such command in it; and it has not.
	hasTheImage   = "CreateContainerError"
	loadsTheImage = "ContainerCreating"
)

// agentTemplate is a DaemonSet whose image has the version tag.
func agentTemplate(namespace, tag string) string {
	return `apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: ` + imagesAgent + `
  namespace: ` + namespace + `
spec:
  selector:
    matchLabels:
      app: images-probe
  template:
    metadata:
      labels:
        app: images-probe
    spec:
      containers:
        - name: agent
          image: registry.example/agent:` + tag + `
`
}

// agentCluster is the probe component, applied as spec says it, with a node
// that runs a ready pod of its DaemonSet.
type agentCluster struct {
	t   *testing.T
	c   client.Client
	r   *ReleaseReconciler
	key types.NamespacedName
	// kubelet says the reason of the container that is to have the image.
	kubelet func() string
	// duringLoad are the DaemonSet's image and the component's message at each
	// look at a pod that loads images.
	duringLoad [][2]string
	recorder   *events.FakeRecorder
}

func newAgentCluster(t *testing.T, spec k4allv1alpha1.ComponentSpec, namespace string) *agentCluster {
	t.Helper()
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": spec})
	ensureNamespace(t, c, namespace)
	a := &agentCluster{
		t: t, c: c, r: r, key: types.NamespacedName{Namespace: namespace, Name: imagesAgent},
		kubelet: func() string { return hasTheImage }, recorder: events.NewFakeRecorder(20),
	}
	direct, err := client.NewWithWatch(r.RestConfig, client.Options{Scheme: r.Scheme})
	if err != nil {
		t.Fatal(err)
	}
	r.Recorder, r.imagesLook = a.recorder, 10*time.Millisecond
	r.APIReader = interceptor.NewClient(direct, interceptor.Funcs{Get: a.get})

	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: agentNode}}
	a.must(c.Create(t.Context(), node))
	t.Cleanup(func() {
		ctx := context.Background()
		_ = c.Delete(ctx, node)
		_ = c.Delete(ctx, &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: imagesAgent}})
		_ = c.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(namespace), client.GracePeriodSeconds(0))
	})
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	a.must(c.Status().Update(t.Context(), node))

	reconcileRelease(t, r) // the first apply: nothing runs that could stop
	if n := a.imagePods(); n != 0 || len(a.duringLoad) != 0 {
		t.Fatalf("a first install loaded images (%d pods)", n)
	}
	d := a.rolledOut()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace, Name: "agent-x", Labels: d.Spec.Selector.MatchLabels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(d, appsv1.SchemeGroupVersion.WithKind("DaemonSet"))},
		},
		Spec: corev1.PodSpec{NodeName: agentNode, Containers: d.Spec.Template.Spec.Containers},
	}
	a.must(c.Create(t.Context(), pod))
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	a.must(c.Status().Update(t.Context(), pod))
	seenTwice(t, c, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalled {
		t.Fatalf("the first version is %s (%s)", st.State, st.Message)
	}
	return a
}

func (a *agentCluster) must(err error) {
	a.t.Helper()
	if err != nil {
		a.t.Fatal(err)
	}
}

func (a *agentCluster) get(
	ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
) error {
	if err := c.Get(ctx, key, obj, opts...); err != nil {
		return err
	}
	pod, ok := obj.(*corev1.Pod)
	if !ok || pod.Labels[loadsImages] == "" {
		return nil
	}
	a.duringLoad = append(a.duringLoad, [2]string{a.image(), componentOf(a.t, a.c, "probe").Message})
	pod.Status.StartTime = ptr.To(metav1.Now())
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Image: pod.Spec.Containers[0].Image, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: a.kubelet()}},
	}}
	return nil
}

func (a *agentCluster) daemonSet() *appsv1.DaemonSet {
	a.t.Helper()
	d := &appsv1.DaemonSet{}
	a.must(a.c.Get(context.Background(), a.key, d))
	return d
}

func (a *agentCluster) image() string {
	return a.daemonSet().Spec.Template.Spec.Containers[0].Image
}

// rolledOut is the DaemonSet controller at the end of a rollout.
func (a *agentCluster) rolledOut() *appsv1.DaemonSet {
	a.t.Helper()
	d := a.daemonSet()
	d.Status = appsv1.DaemonSetStatus{
		ObservedGeneration: d.Generation, DesiredNumberScheduled: 1, CurrentNumberScheduled: 1,
		UpdatedNumberScheduled: 1, NumberReady: 1, NumberAvailable: 1,
	}
	a.must(a.c.Status().Update(context.Background(), d))
	return d
}

func (a *agentCluster) imagePods() int {
	a.t.Helper()
	pods := &corev1.PodList{}
	a.must(a.c.List(context.Background(), pods, client.HasLabels{loadsImages}))
	return len(pods.Items)
}

// event is the next Event with the reason, "" when there is none.
func (a *agentCluster) event(reason string) string {
	for {
		select {
		case e := <-a.recorder.Events:
			if strings.Contains(e, " "+reason+" ") {
				return e
			}
		default:
			return ""
		}
	}
}

func agentSpec(tag string) k4allv1alpha1.ComponentSpec {
	return k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeManifest, Version: tag, InlineManifests: []string{agentTemplate(webNamespace, tag)},
	}
}

func TestReconcile_TheImagesAreOnTheNodesBeforeTheDaemonSetChanges(t *testing.T) {
	chart := k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeHelm, Namespace: takeoverNamespace, Version: "1.0.0", Chart: workloadChart,
	}
	for name, tc := range map[string]struct {
		spec      func(t *testing.T) k4allv1alpha1.ComponentSpec
		next      func(k4allv1alpha1.ComponentSpec) k4allv1alpha1.ComponentSpec
		namespace string
	}{
		"manifest": {
			spec:      func(*testing.T) k4allv1alpha1.ComponentSpec { return agentSpec("1.0.0") },
			next:      func(k4allv1alpha1.ComponentSpec) k4allv1alpha1.ComponentSpec { return agentSpec("1.1.0") },
			namespace: webNamespace,
		},
		"helm": {
			spec: func(t *testing.T) k4allv1alpha1.ComponentSpec {
				chart.Repo = chartRepo(t, agentTemplate(takeoverNamespace, "{{ .Chart.Version }}"), "1.0.0", "1.1.0")
				return chart
			},
			next: func(spec k4allv1alpha1.ComponentSpec) k4allv1alpha1.ComponentSpec {
				spec.Version = "1.1.0"
				return spec
			},
			namespace: takeoverNamespace,
		},
	} {
		t.Run(name, func(t *testing.T) {
			spec := tc.spec(t)
			a := newAgentCluster(t, spec, tc.namespace)
			if spec.Type == k4allv1alpha1.ComponentTypeHelm {
				t.Cleanup(func() {
					_, _ = action.NewUninstall(helmAs(t, a.r.RestConfig, "k4all-operator-test")).Run("probe")
					_ = os.RemoveAll(filepath.Join(os.TempDir(), "k4all-helm-cache", workloadChart))
				})
			}
			setProbe(t, a.c, tc.next(spec))
			reconcileRelease(t, a.r)

			if len(a.duringLoad) == 0 {
				t.Fatal("the DaemonSet changed, and no node was told to load its image")
			}
			for _, seen := range a.duringLoad {
				if seen[0] != firstImage || !strings.Contains(seen[1], "loads its images on node "+agentNode+" first (1 of 1)") {
					t.Errorf("while the image was loaded the DaemonSet had %s, and the component said %q", seen[0], seen[1])
				}
			}
			if got := a.image(); got != "registry.example/agent:1.1.0" {
				t.Errorf("after it the DaemonSet has %s, want the new image", got)
			}
			if n := a.imagePods(); n != 0 {
				t.Errorf("%d pods are left", n)
			}
			st := componentOf(t, a.c, "probe")
			if st.State != k4allv1alpha1.ComponentStateInstalling || strings.Contains(st.Message, "images") {
				t.Errorf("the component is %s (%s), want Installing, with nothing to say of its images", st.State, st.Message)
			}
			if e := a.event("ImagesLoaded"); !strings.Contains(e, agentNode) {
				t.Errorf("Event %q does not name the node", e)
			}

			// The same images again, from other inputs: nothing to load.
			a.rolledOut()
			seenTwice(t, a.c, a.r)
			a.duringLoad = nil
			again := tc.next(spec)
			again.HelmArgs = []string{"--set other=1"}
			setProbe(t, a.c, again)
			reconcileRelease(t, a.r)
			if st := componentOf(t, a.c, "probe"); len(a.duringLoad) != 0 || st.State != k4allv1alpha1.ComponentStateInstalling {
				t.Errorf("the same version applied again (%s) loaded its images again (%d looks)", st.State, len(a.duringLoad))
			}
		})
	}
}

// What cannot be loaded in time does not hold the update, and the component
// says it until the rollout is over.
func TestReconcile_ImagesThatAreNotLoadedInTimeDoNotHoldTheUpdate(t *testing.T) {
	a := newAgentCluster(t, agentSpec("1.0.0"), webNamespace)
	a.kubelet = func() string { return loadsTheImage }
	setProbe(t, a.c, agentSpec("1.1.0"))
	// The components before it took the time but for a moment.
	a.r.imagesSpent = imagesTime{generation: releaseOf(t, a.c).Generation, spent: imagesLimit - 200*time.Millisecond}
	began := time.Now()
	reconcileRelease(t, a.r)
	if took := time.Since(began); took > 30*time.Second {
		t.Errorf("it took %s", took)
	}
	const says = "its images are not on every node before its pods restart"
	st := componentOf(t, a.c, "probe")
	if a.image() != "registry.example/agent:1.1.0" || st.State != k4allv1alpha1.ComponentStateInstalling ||
		!strings.Contains(st.Message, says) || !strings.Contains(st.Message, workloadsWaitingPrefix) {
		t.Errorf("DaemonSet with %s, component %s (%s)", a.image(), st.State, st.Message)
	}
	if e := a.event("ImagesNotLoaded"); !strings.Contains(e, agentNode+": not in time") {
		t.Errorf("Event %q does not say why", e)
	}
	if n := a.imagePods(); n != 0 {
		t.Errorf("%d pods are left", n)
	}
	aLookAgo(t, a.c, time.Minute)
	reconcileRelease(t, a.r)
	if st := componentOf(t, a.c, "probe"); !strings.Contains(st.Message, says) {
		t.Errorf("a look later the component says %q", st.Message)
	}
	a.rolledOut()
	seenTwice(t, a.c, a.r)
	if st := componentOf(t, a.c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalled || strings.Contains(st.Message, says) {
		t.Errorf("rolled out, the component is %s (%s)", st.State, st.Message)
	}
	// Another release has its own time.
	a.kubelet, a.duringLoad = func() string { return hasTheImage }, nil
	setProbe(t, a.c, agentSpec("1.2.0"))
	reconcileRelease(t, a.r)
	if len(a.duringLoad) == 0 || a.r.imagesSpent.spent > time.Minute {
		t.Errorf("the next release had no time of its own: %+v", a.r.imagesSpent)
	}
}

// A node upgrade that begins, or another release, while a node loads: nothing
// is applied, and the reconcile after it goes on from there.
func TestReconcile_NothingIsAppliedWhenTheReasonForItChangedDuringTheLoad(t *testing.T) {
	a := newAgentCluster(t, agentSpec("1.0.0"), webNamespace)
	hop := func(value any) {
		t.Helper()
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: agentNode}}
		patch := client.MergeFrom(node.DeepCopy())
		node.Annotations = map[string]string{UpgradeInProgressAnnotation: "a->b"}
		if value == nil {
			patch, node = client.MergeFrom(node), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: agentNode}}
		}
		a.must(a.c.Patch(t.Context(), node, patch))
	}
	a.kubelet = func() string { hop("a->b"); return loadsTheImage }
	setProbe(t, a.c, agentSpec("1.1.0"))
	res := reconcileRelease(t, a.r)
	st := componentOf(t, a.c, "probe")
	if a.image() != firstImage || st.State != k4allv1alpha1.ComponentStatePending ||
		!strings.Contains(st.Message, "a node upgrade began") || a.imagePods() != 0 || res.RequeueAfter > time.Minute {
		t.Fatalf("DaemonSet with %s, component %s (%s), %d pods left, again in %s",
			a.image(), st.State, st.Message, a.imagePods(), res.RequeueAfter)
	}

	hop(nil)
	a.kubelet = func() string { setProbe(t, a.c, agentSpec("1.2.0")); return loadsTheImage }
	reconcileRelease(t, a.r)
	if a.image() != firstImage {
		t.Fatalf("the release changed during the load, and %s of the one before was applied", a.image())
	}
	a.kubelet = func() string { return hasTheImage }
	reconcileRelease(t, a.r)
	if a.image() != "registry.example/agent:1.2.0" || a.imagePods() != 0 {
		t.Errorf("DaemonSet with %s, %d pods left; want 1.2.0 and none", a.image(), a.imagePods())
	}
}

// An operator that was killed while a node loaded left its pod: the next one
// deletes it, whatever it has to do.
func TestReconcile_ANewOperatorDeletesThePodThatAnOldOneLeft(t *testing.T) {
	a := newAgentCluster(t, agentSpec("1.0.0"), webNamespace)
	a.must(a.c.Create(t.Context(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: webNamespace, Name: "load-images-probe-x", Labels: map[string]string{loadsImages: "probe"}},
		Spec:       corev1.PodSpec{NodeName: agentNode, Containers: []corev1.Container{{Name: "x", Image: "x"}}},
	}))
	reconcileRelease(t, &ReleaseReconciler{Client: a.c, Scheme: a.r.Scheme, RestConfig: a.r.RestConfig, Log: a.r.Log})
	if n := a.imagePods(); n != 0 {
		t.Errorf("%d pods are left", n)
	}
}
