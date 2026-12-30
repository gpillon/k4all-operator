package hooks

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// multusApplied is Multus's DaemonSet as manager applied it.
func multusApplied(manager string) *appsv1.DaemonSet {
	return &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "kube-multus-ds",
		ManagedFields: []metav1.ManagedFieldsEntry{{Manager: manager, Operation: metav1.ManagedFieldsOperationApply, APIVersion: "apps/v1",
			FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1(`{"f:spec":{"f:template":{}}}`)}}}}
}

// multusOn is Multus's pod on a node, its container started at started (zero:
// not running).
func multusOn(node string, started time.Time) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "multus-" + node, UID: types.UID("m-" + node),
		Labels: map[string]string{"app": "multus", "name": "multus", "tier": "node"}}}
	pod.Spec.NodeName = node
	st := corev1.ContainerStatus{Name: "kube-multus"}
	if !started.IsZero() {
		st.State.Running = &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(started)}
	}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{st}
	return pod
}

// multusLab is a Cilium hook on a cluster with objs. deleted gets the pods it
// deletes; a delete fails with deleteErr when that is set.
func multusLab(objs ...client.Object) (h *CiliumHook, c client.Client, deleted *[]string, deleteErr *error) {
	deleted, deleteErr = &[]string{}, new(error)
	c = fake.NewClientBuilder().WithReturnManagedFields().WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, w client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if *deleteErr != nil {
				return *deleteErr
			}
			*deleted = append(*deleted, obj.GetName())
			return w.Delete(ctx, obj, opts...)
		}}).Build()
	return NewCiliumHook(c, logr.Discard()), c, deleted, deleteErr
}

// Multus restarts on a node once the node's agent has read cni-exclusive
// turned off, when it started before that agent, and on no other node.
func TestCiliumHook_MultusRestartsAfterTheAgentOfItsNode(t *testing.T) {
	const changed = `{"cni-exclusive":"2026-11-28T10:30:00Z"}`
	between, after, later := configChange.Add(time.Minute), configChange.Add(time.Hour), configChange.Add(2*time.Hour)
	ended := agentOn("n1", "a", after)
	ended.Status.ContainerStatuses[0].State = corev1.ContainerState{}
	for name, tc := range map[string]struct {
		config *corev1.ConfigMap
		ds     *appsv1.DaemonSet
		ovsCni bool
		pods   []client.Object
		want   string
		done   bool
	}{
		"the agent restarted after it": {exclusiveConfig("false", changed), multusApplied("k4all-operator"), true,
			[]client.Object{agentOn("n1", "a", after), multusOn("n1", between)}, "multus-n1", true},
		"it started after the agent": {exclusiveConfig("false", changed), multusApplied("k4all-operator"), true,
			[]client.Object{agentOn("n1", "a", after), multusOn("n1", later)}, "", true},
		"the agent is from before": {exclusiveConfig("false", changed), multusApplied("k4all-operator"), true,
			[]client.Object{agentOn("n1", "a", agentsStart), multusOn("n1", between)}, "", false},
		"the new agent does not run yet": {exclusiveConfig("false", changed), multusApplied("k4all-operator"), true,
			[]client.Object{ended, multusOn("n1", between)}, "", false},
		"it does not run": {exclusiveConfig("false", changed), multusApplied("k4all-operator"), true,
			[]client.Object{agentOn("n1", "a", after), multusOn("n1", time.Time{})}, "", true},
		"one node of two has its new agent": {exclusiveConfig("false", changed), multusApplied("k4all-operator"), true,
			[]client.Object{agentOn("n1", "a", agentsStart), multusOn("n1", between), agentOn("n2", "b", after), multusOn("n2", between)},
			"multus-n2", false},
		"a change k4all has no record of": {exclusiveConfig("false", `{"unknown":"2026-11-28T10:30:00Z"}`), multusApplied("k4all-operator"), true,
			[]client.Object{agentOn("n1", "a", after), multusOn("n1", between)}, "multus-n1", true},
		"cni-exclusive off from the start": {exclusiveConfig("false", `{"enable-hubble":"2026-11-28T10:30:00Z"}`),
			multusApplied("k4all-operator"), true, []client.Object{agentOn("n1", "a", after), multusOn("n1", between)}, "", false},
		"cni-exclusive on, the user's own": {exclusiveConfig("true", changed), multusApplied("k4all-operator"), true,
			[]client.Object{agentOn("n1", "a", after), multusOn("n1", between)}, "", false},
		"a Multus of somebody else's": {exclusiveConfig("false", changed), multusApplied("kubectl"), true,
			[]client.Object{agentOn("n1", "a", after), multusOn("n1", between)}, "", false},
		"features.ovsCni off": {exclusiveConfig("false", changed), multusApplied("k4all-operator"), false,
			[]client.Object{agentOn("n1", "a", after), multusOn("n1", between)}, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			h, c, deleted, _ := multusLab(append(tc.pods, tc.config, tc.ds)...)
			_ = syncReason(t, h, ciliumConfig(false, tc.ovsCni))
			slices.Sort(*deleted)
			if got := strings.Join(*deleted, " "); got != tc.want {
				t.Errorf("restarted %q, want %q", got, tc.want)
			}
			if _, done := readCiliumConfig(t, c).Annotations[ciliumMultusDoneAnnotation]; done != tc.done {
				t.Errorf("recorded as done: %t, want %t", done, tc.done)
			}
		})
	}
}

// Once every agent has read cni-exclusive turned off, an agent that restarts
// later takes no Multus with it. A delete that fails is tried again, and
// nothing is recorded before it worked.
func TestCiliumHook_MultusRestartsOncePerChange(t *testing.T) {
	ctx := context.Background()
	after := configChange.Add(time.Hour)
	h, c, deleted, deleteErr := multusLab(exclusiveConfig("false", `{"cni-exclusive":"2026-11-28T10:30:00Z"}`), multusApplied("k4all-operator"),
		agentOn("n1", "a", after), multusOn("n1", configChange.Add(time.Minute)))
	*deleteErr = errors.New("the API server is away")
	if _, err := h.Sync(ctx, ciliumComponent, ciliumConfig(false, true)); !errors.Is(err, *deleteErr) {
		t.Fatalf("Sync = %v, want the error of the delete", err)
	}
	if _, done := readCiliumConfig(t, c).Annotations[ciliumMultusDoneAnnotation]; done {
		t.Error("recorded as done, with Multus not restarted")
	}
	*deleteErr = nil
	if got := syncReason(t, h, ciliumConfig(false, true)); got != "" || len(*deleted) != 1 {
		t.Fatalf("reason %q, restarted %v, want one restart and nothing said", got, *deleted)
	}

	if err := c.Create(ctx, multusOn("n1", after.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, agentOn("n1", "a", after)); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, agentOn("n1", "b", after.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	*deleted = nil
	if got := syncReason(t, h, ciliumConfig(false, true)); got != "" || len(*deleted) != 0 {
		t.Errorf("after a later restart of the agent: reason %q, restarted %v, want nothing", got, *deleted)
	}
}
