package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// gpillon/k4all-operator#176, where the nodes of the cluster decide whether
// a rollout can end: a DaemonSet with a node that is down.

// nodeOnEnvtest creates a node whose Ready condition is ready, and removes
// it at the end.
func nodeOnEnvtest(t *testing.T, c client.Client, name string, ready corev1.ConditionStatus) *corev1.Node {
	t.Helper()
	ctx := context.Background()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{corev1.LabelOSStable: "linux"}}}
	if err := c.Create(ctx, node); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}) })
	setNodeCondition(t, c, name, ready)
	return node
}

func setNodeCondition(t *testing.T, c client.Client, name string, ready corev1.ConditionStatus) {
	t.Helper()
	ctx := context.Background()
	node := &corev1.Node{}
	if err := c.Get(ctx, types.NamespacedName{Name: name}, node); err != nil {
		t.Fatal(err)
	}
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}}
	if err := c.Status().Update(ctx, node); err != nil {
		t.Fatal(err)
	}
}

const agentName = "agent"

// agentManifest is a DaemonSet running image.
func agentManifest(image string) string {
	return `apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: ` + agentName + `
  namespace: ` + webNamespace + `
spec:
  selector:
    matchLabels:
      app: agent
  template:
    metadata:
      labels:
        app: agent
    spec:
      containers:
        - name: agent
          image: ` + image + `
`
}

// agentPodOn is what the DaemonSet controller and the kubelet leave on
// node: a pod of the revision hash, ready or not.
func agentPodOn(t *testing.T, c client.Client, ds *appsv1.DaemonSet, node, hash string, ready corev1.ConditionStatus) {
	t.Helper()
	ctx := context.Background()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ds.Namespace, Name: agentName + "-" + node,
			Labels:          map[string]string{"app": "agent", appsv1.DefaultDaemonSetUniqueLabelKey: hash},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ds, appsv1.SchemeGroupVersion.WithKind("DaemonSet"))},
		},
		Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "agent", Image: "registry.example/agent:" + hash}}},
	}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: ready, LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Minute))}}
	if err := c.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
}

// One of three nodes is down (in maintenance): its pod cannot be replaced
// until it is back. The component is Installed once the two nodes that are
// up run the new pod, and is not Failed for the third. When the node comes
// back with its old pod the DaemonSet controller replaces it; the operator
// does not look again, as for any Installed component.
func TestReconcile_ADaemonSetIsInstalledWithANodeThatIsDown(t *testing.T) {
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": {
		Type: k4allv1alpha1.ComponentTypeManifest, Version: "v2.0.0", InlineManifests: []string{agentManifest("registry.example/agent:new")},
	}})
	ctx := context.Background()
	t.Cleanup(func() {
		ctx := context.Background()
		_ = c.Delete(ctx, &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: webNamespace, Name: agentName}})
		_ = c.DeleteAllOf(ctx, &appsv1.ControllerRevision{}, client.InNamespace(webNamespace))
	})
	nodeOnEnvtest(t, c, "up-1", corev1.ConditionTrue)
	nodeOnEnvtest(t, c, "up-2", corev1.ConditionTrue)
	nodeOnEnvtest(t, c, "down", corev1.ConditionUnknown)

	reconcileRelease(t, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalling {
		t.Fatalf("applied: %s (%s), want Installing", st.State, st.Message)
	}

	// What the DaemonSet controller leaves: the new pod on the nodes that
	// are up, the old one on the node that is down, and counts that are
	// short for as long as that node is away.
	ds := &appsv1.DaemonSet{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: webNamespace, Name: agentName}, ds); err != nil {
		t.Fatal(err)
	}
	for hash, revision := range map[string]int64{"old": 1, "new": 2} {
		rev := &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: webNamespace, Name: agentName + "-" + hash,
				Labels:          map[string]string{"app": "agent", appsv1.DefaultDaemonSetUniqueLabelKey: hash},
				OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(ds, appsv1.SchemeGroupVersion.WithKind("DaemonSet"))},
			},
			Data:     runtime.RawExtension{Raw: []byte("{}")},
			Revision: revision,
		}
		if err := c.Create(ctx, rev); err != nil {
			t.Fatal(err)
		}
	}
	agentPodOn(t, c, ds, "up-1", "new", corev1.ConditionTrue)
	agentPodOn(t, c, ds, "up-2", "new", corev1.ConditionFalse) // still starting
	agentPodOn(t, c, ds, "down", "old", corev1.ConditionFalse)
	ds.Status = appsv1.DaemonSetStatus{
		ObservedGeneration: ds.Generation, DesiredNumberScheduled: 3, CurrentNumberScheduled: 3,
		UpdatedNumberScheduled: 2, NumberReady: 1, NumberAvailable: 1,
	}
	if err := c.Status().Update(ctx, ds); err != nil {
		t.Fatal(err)
	}

	reconcileRelease(t, r)
	st := componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateInstalling ||
		!strings.Contains(st.Message, "1 of 2 pods on the nodes that are up are updated and available (nodes that are down: 1)") {
		t.Fatalf("a node that is up still starts its pod: %s (%s), want Installing, counting the nodes that are up", st.State, st.Message)
	}

	// The second node that is up runs the pod: nothing more is waited for.
	pod := &corev1.Pod{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: webNamespace, Name: agentName + "-up-2"}, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Conditions[0].Status = corev1.ConditionTrue
	if err := c.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	longAgo(t, c) // past the time limit: the node that is down fails nothing
	reconcileRelease(t, r)
	st = componentOf(t, c, "probe")
	if st.State != k4allv1alpha1.ComponentStateInstalled || st.Rollout != nil {
		t.Fatalf("the nodes that are up run the new pod: %s (%s), rollout %+v, want Installed", st.State, st.Message, st.Rollout)
	}
	if ready := readyOf(t, c); ready.Status != metav1.ConditionTrue {
		t.Errorf("Ready = %s (%s), want True", ready.Status, ready.Message)
	}

	// The node is back, with its old pod.
	setNodeCondition(t, c, "down", corev1.ConditionTrue)
	reconcileRelease(t, r)
	if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalled || st.Rollout != nil {
		t.Fatalf("the node is back with its old pod: %s (%s), want still Installed", st.State, st.Message)
	}
}
