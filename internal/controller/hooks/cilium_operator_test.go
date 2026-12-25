package hooks

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// gpillon/k4all-operator#176: the chart's two cilium-operator replicas are
// kept on different nodes, so on a cluster of one node a change of the pod
// never rolls out. With one replica the chart lets the old pod go first.

// operatorNode is a node of the cluster; change sets what keeps
// cilium-operator off it, or does not.
func operatorNode(name string, change func(*corev1.Node)) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{corev1.LabelOSStable: "linux"}}}
	if change != nil {
		change(n)
	}
	return n
}

func tainted(key string, effect corev1.TaintEffect) func(*corev1.Node) {
	return func(n *corev1.Node) {
		n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: key, Effect: effect})
	}
}

func controlPlaneNode(name string) *corev1.Node {
	return operatorNode(name, tainted("node-role.kubernetes.io/control-plane", corev1.TaintEffectNoSchedule))
}

// ciliumOn is the Cilium hook on a cluster holding objects, and kube-proxy.
func ciliumOn(objects ...client.Object) *CiliumHook {
	c := fake.NewClientBuilder().WithObjects(append(objects, kubeProxyDaemonSet())...).Build()
	return NewCiliumHook(c, logr.Discard())
}

func TestCiliumHook_OneOperatorReplicaWhileOneNodeCanRunIt(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		nodes []client.Object
		one   bool
	}{
		// The clusters of the tests before this one: their values and their
		// applied hash stay as they were.
		{"no node read", nil, false},
		{"one node", []client.Object{controlPlaneNode("a")}, true},
		{"a control plane and a worker", []client.Object{controlPlaneNode("a"), operatorNode("b", nil)}, false},
		{"three control planes", []client.Object{controlPlaneNode("a"), controlPlaneNode("b"), controlPlaneNode("c")}, false},
		// A node in maintenance is still a node of the cluster: the answer
		// does not change while it is drained or restarts.
		{"the second node is cordoned", []client.Object{controlPlaneNode("a"), operatorNode("b", func(n *corev1.Node) {
			n.Spec.Unschedulable = true
			tainted("node.kubernetes.io/unschedulable", corev1.TaintEffectNoSchedule)(n)
		})}, false},
		{"the second node is not ready", []client.Object{controlPlaneNode("a"), operatorNode("b", func(n *corev1.Node) {
			tainted("node.kubernetes.io/not-ready", corev1.TaintEffectNoSchedule)(n)
			tainted("node.kubernetes.io/unreachable", corev1.TaintEffectNoExecute)(n)
			tainted(ciliumAgentNotReadyTaint, corev1.TaintEffectNoSchedule)(n)
		})}, false},
		{"the second node only prefers no pods", []client.Object{controlPlaneNode("a"),
			operatorNode("b", tainted("dedicated", corev1.TaintEffectPreferNoSchedule))}, false},
		// cilium-operator cannot run there: one node is left for it.
		{"the second node keeps pods away", []client.Object{controlPlaneNode("a"),
			operatorNode("b", tainted("dedicated", corev1.TaintEffectNoSchedule))}, true},
		{"the second node is not Linux", []client.Object{controlPlaneNode("a"),
			operatorNode("b", func(n *corev1.Node) { n.Labels[corev1.LabelOSStable] = "windows" })}, true},
		{"the second node evicts pods", []client.Object{controlPlaneNode("a"),
			operatorNode("b", tainted("dedicated", corev1.TaintEffectNoExecute))}, true},
		// The other taints the chart's Deployment tolerates.
		{"the second node is a control plane of an old cluster", []client.Object{controlPlaneNode("a"),
			operatorNode("b", tainted("node-role.kubernetes.io/master", corev1.TaintEffectNoSchedule))}, false},
		{"the second node waits for its cloud provider", []client.Object{controlPlaneNode("a"),
			operatorNode("b", tainted("node.cloudprovider.kubernetes.io/uninitialized", corev1.TaintEffectNoSchedule))}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := ciliumOn(tc.nodes...)
			values, err := h.PreInstall(ctx, "cilium", ciliumComponent, ciliumConfig(false, false), map[string]interface{}{})
			if err != nil {
				t.Fatal(err)
			}
			inputs, err := h.ClusterInputs(ctx, ciliumComponent, ciliumConfig(false, false))
			if err != nil {
				t.Fatal(err)
			}
			wantValues, wantInputs := interface{}(nil), ""
			if tc.one {
				wantValues, wantInputs = map[string]interface{}{"replicas": 1}, "operator-replicas=1"
			}
			if !reflect.DeepEqual(values["operator"], wantValues) {
				t.Errorf("values operator = %v, want %v", values["operator"], wantValues)
			}
			if inputs != wantInputs {
				t.Errorf("ClusterInputs = %q, want %q", inputs, wantInputs)
			}
			if tc.one {
				expectSchemasTake(t, "cilium", values)
			}
		})
	}
}

// Cilium is applied again when a second node joins, and when the cluster is
// back to one: what the reconciler adds to the applied hash changes.
func TestCiliumHook_IsAppliedAgainWhenTheClusterComesToOneNodeOrLeavesIt(t *testing.T) {
	ctx := context.Background()
	inputs := func(nodes ...client.Object) string {
		t.Helper()
		got, err := ciliumOn(nodes...).ClusterInputs(ctx, ciliumComponent, ciliumConfig(false, false))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	one := inputs(controlPlaneNode("a"))
	two := inputs(controlPlaneNode("a"), operatorNode("b", nil))
	three := inputs(controlPlaneNode("a"), operatorNode("b", nil), operatorNode("c", nil))
	back := inputs(controlPlaneNode("a"))
	if one == two || back != one {
		t.Errorf("inputs: one node %q, two %q, one again %q: want a change at each step", one, two, back)
	}
	if two != three {
		t.Errorf("inputs: two nodes %q, three %q: Cilium is not applied again for a third node", two, three)
	}
}

// A hook without a cluster (the hash of a component is worked out with one
// in tests) reads no nodes.
func TestCiliumHook_WithoutAClusterItCountsNoNodes(t *testing.T) {
	inputs, err := NewCiliumHook(nil, logr.Discard()).ClusterInputs(context.Background(), ciliumComponent, ciliumConfig(false, false))
	if err != nil || inputs != "" {
		t.Errorf("ClusterInputs = %q, %v; want none", inputs, err)
	}
}

// When the nodes cannot be listed nobody knows how many replicas fit: the
// hook says so, and Cilium is not applied on a guess.
func TestCiliumHook_SaysWhenTheNodesCannotBeRead(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithObjects(kubeProxyDaemonSet()).WithInterceptorFuncs(interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, nodes := list.(*corev1.NodeList); nodes {
				return errors.New("nodes is forbidden")
			}
			return c.List(ctx, list, opts...)
		},
	}).Build()
	h := NewCiliumHook(c, logr.Discard())
	if inputs, err := h.ClusterInputs(ctx, ciliumComponent, ciliumConfig(false, false)); err == nil || inputs != "" {
		t.Errorf("ClusterInputs = %q, %v; want the error of the node list", inputs, err)
	}
	if _, err := h.PreInstall(ctx, "cilium", ciliumComponent, ciliumConfig(false, false), map[string]interface{}{}); err == nil {
		t.Error("PreInstall: no error, want the error of the node list")
	}
}

// componentOverrides come after the hook: an admin who wants two replicas
// on one node, or one on three, keeps them.
func TestCiliumHook_AnOverrideOfTheOperatorReplicasWins(t *testing.T) {
	values, err := ciliumOn(controlPlaneNode("a")).PreInstall(context.Background(), "cilium", ciliumComponent,
		ciliumConfig(false, false), map[string]interface{}{})
	if err != nil {
		t.Fatal(err)
	}
	values, err = engine.ApplyOverride(values, k4allv1alpha1.ComponentOverride{
		Values: &apiextensionsv1.JSON{Raw: []byte(`{"operator":{"replicas":2,"rollOutPods":true}}`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	operator, _ := values["operator"].(map[string]interface{})
	if replicas, _ := operator["replicas"].(float64); replicas != 2 || operator["rollOutPods"] != true {
		t.Errorf("operator = %v, want the override's 2 replicas and rollOutPods", values["operator"])
	}
}
