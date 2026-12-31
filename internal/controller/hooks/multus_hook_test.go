package hooks

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// multusManifest is Multus's DaemonSet in the release, with env in the
// container that writes the kubeconfig.
func multusManifest(env ...interface{}) *unstructured.Unstructured {
	container := map[string]interface{}{"name": "kube-multus", "image": "multus"}
	if len(env) > 0 {
		container["env"] = env
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "DaemonSet",
		"metadata": map[string]interface{}{"name": "kube-multus-ds", "namespace": "kube-system"},
		"spec": map[string]interface{}{"template": map[string]interface{}{"spec": map[string]interface{}{
			"initContainers": []interface{}{map[string]interface{}{"name": "install-multus-binary"}},
			"containers":     []interface{}{map[string]interface{}{"name": "other"}, container},
		}}},
	}}
}

func envVar(name, value string) map[string]interface{} {
	return map[string]interface{}{"name": name, "value": value}
}

// labeledNode is a Node that is Ready, a control plane or a worker.
func labeledNode(name string, control bool, change ...func(*corev1.Node)) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{}},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	if control {
		n.Labels[ControlPlaneLabel] = ""
	}
	for _, c := range change {
		c(n)
	}
	return n
}

// nodeAway is a node that restarts or is upgraded: not Ready, cordoned, tainted.
func nodeAway(n *corev1.Node) {
	n.Status.Conditions[0].Status = corev1.ConditionUnknown
	n.Spec.Unschedulable = true
	n.Spec.Taints = []corev1.Taint{{Key: corev1.TaintNodeUnreachable, Effect: corev1.TaintEffectNoExecute}}
}

// With one control plane Multus's plugin gets the API server's endpoint, not
// the address of a Service that nothing serves yet right after a boot
// (k4all#377), with Cilium and with Calico. With several it keeps the Service,
// which has all the API servers, and a control plane that is away counts. What
// nobody can tell leaves the Service too, and an address that the release names
// stays.
func TestMultusHook_ThePluginAsksTheAPIServerItself(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		objects  []client.Object
		manifest *unstructured.Unstructured
		env      []interface{}
		inputs   string
	}{
		"one control plane": {[]client.Object{labeledNode("cp-1", true), labeledNode("w-1", false), kubeadmConfig(""), apiServerPod("cp-1", "192.0.2.10:6443")},
			multusManifest(),
			[]interface{}{envVar("KUBERNETES_SERVICE_HOST", "192.0.2.10"), envVar("KUBERNETES_SERVICE_PORT", "6443")},
			"api-server=192.0.2.10:6443"},
		"one that is away": {[]client.Object{labeledNode("cp-1", true, nodeAway), kubeadmConfig(""), apiServerPod("cp-1", "192.0.2.10:6443")},
			multusManifest(),
			[]interface{}{envVar("KUBERNETES_SERVICE_HOST", "192.0.2.10"), envVar("KUBERNETES_SERVICE_PORT", "6443")},
			"api-server=192.0.2.10:6443"},
		"one, with an address for several": {[]client.Object{labeledNode("cp-1", true), kubeadmConfig("api.example.com:8443"), apiServerPod("cp-1", "192.0.2.10:6443")},
			multusManifest(envVar("LOG", "debug")),
			[]interface{}{envVar("LOG", "debug"), envVar("KUBERNETES_SERVICE_HOST", "api.example.com"), envVar("KUBERNETES_SERVICE_PORT", "8443")},
			"api-server=api.example.com:8443"},
		"three control planes": {[]client.Object{labeledNode("cp-1", true), labeledNode("cp-2", true), labeledNode("cp-3", true), kubeadmConfig("192.0.2.9:6443")},
			multusManifest(), nil, ""},
		"two of three are away": {[]client.Object{labeledNode("cp-1", true), labeledNode("cp-2", true, nodeAway), labeledNode("cp-3", true, nodeAway), kubeadmConfig("192.0.2.9:6443")},
			multusManifest(), nil, ""},
		"no node is known as a control plane": {[]client.Object{labeledNode("n-1", false), kubeadmConfig("192.0.2.9:6443"), apiServerPod("n-1", "192.0.2.10:6443")},
			multusManifest(), nil, ""},
		"no endpoint": {[]client.Object{labeledNode("cp-1", true), kubeadmConfig("")}, multusManifest(), nil, ""},
		"an endpoint that is none": {[]client.Object{labeledNode("cp-1", true), kubeadmConfig("192.0.2.9:api")},
			multusManifest(), nil, ""},
		"the release names one": {[]client.Object{labeledNode("cp-1", true), kubeadmConfig("192.0.2.9:6443")}, multusManifest(envVar("KUBERNETES_SERVICE_HOST", "192.0.2.1")),
			[]interface{}{envVar("KUBERNETES_SERVICE_HOST", "192.0.2.1")}, "api-server=192.0.2.9:6443"},
	} {
		t.Run(name, func(t *testing.T) {
			h := NewMultusHook(fake.NewClientBuilder().WithObjects(tc.objects...).Build(), logr.Discard())
			for _, config := range []k4allv1alpha1.ClusterConfigSpec{ciliumConfig(false, true), {}} {
				got := tc.manifest.DeepCopy()
				mutator := ObjectMutator(h, config)
				if mutator == nil || !mutator.Mutates(got) {
					t.Fatal("Multus's DaemonSet is applied as it is")
				}
				if err := mutator.Mutate(ctx, k4allv1alpha1.ComponentSpec{}, got, nil); err != nil {
					t.Fatal(err)
				}
				if want := multusManifest(tc.env...); !reflect.DeepEqual(got, want) {
					t.Errorf("applied %v\nwant %v", got.Object, want.Object)
				}
			}
			if inputs, err := h.ClusterInputs(ctx, k4allv1alpha1.ComponentSpec{}, ciliumConfig(false, true)); err != nil || inputs != tc.inputs {
				t.Errorf("ClusterInputs = %q, %v; want %q", inputs, err, tc.inputs)
			}
		})
	}
}

// The answer follows the control planes: the endpoint goes with the second one,
// stays away with the third, and is back with the last but one deleted. In
// between a control plane that is away changes nothing.
func TestMultusHook_FollowsTheNumberOfControlPlanes(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithObjects(labeledNode("cp-1", true), kubeadmConfig("192.0.2.9:6443")).Build()
	h := NewMultusHook(c, logr.Discard())
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const endpoint = "api-server=192.0.2.9:6443"
	for _, step := range []struct {
		name   string
		change func()
		want   string
	}{
		{"one", func() {}, endpoint},
		{"it is away", func() { must(c.Update(ctx, labeledNode("cp-1", true, nodeAway))) }, endpoint},
		{"a second one, without its label yet", func() { must(c.Create(ctx, labeledNode("cp-2", false))) }, endpoint},
		{"a second one", func() { must(c.Update(ctx, labeledNode("cp-2", true))) }, ""},
		{"a third one", func() { must(c.Create(ctx, labeledNode("cp-3", true))) }, ""},
		{"two are away", func() {
			must(c.Update(ctx, labeledNode("cp-2", true, nodeAway)))
			must(c.Update(ctx, labeledNode("cp-3", true, nodeAway)))
		}, ""},
		{"one is deleted", func() { must(c.Delete(ctx, labeledNode("cp-3", true))) }, ""},
		{"back to one", func() { must(c.Delete(ctx, labeledNode("cp-2", true))) }, endpoint},
	} {
		step.change()
		if got, err := h.ClusterInputs(ctx, k4allv1alpha1.ComponentSpec{}, ciliumConfig(false, true)); err != nil || got != step.want {
			t.Errorf("%s: ClusterInputs = %q, %v; want %q", step.name, got, err, step.want)
		}
	}
}

// A read that fails is no answer, neither for the nodes nor for the endpoint:
// Multus is not applied for it, and its hash does not change.
func TestMultusHook_AReadThatFails(t *testing.T) {
	ctx := context.Background()
	refused := errors.New("the API server is away")
	for name, fails := range map[string]interceptor.Funcs{
		"the nodes": {List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return refused }},
		"the endpoint": {Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return refused
		}},
	} {
		c := interceptor.NewClient(fake.NewClientBuilder().WithObjects(labeledNode("cp-1", true)).Build(), fails)
		h := NewMultusHook(c, logr.Discard())
		if err := h.MutateManifest(ctx, k4allv1alpha1.ComponentSpec{}, ciliumConfig(false, true), multusManifest(), nil); !errors.Is(err, refused) {
			t.Errorf("%s: MutateManifest = %v, want the error of the read", name, err)
		}
		if _, err := h.ClusterInputs(ctx, k4allv1alpha1.ComponentSpec{}, ciliumConfig(false, true)); !errors.Is(err, refused) {
			t.Errorf("%s: ClusterInputs = %v, want the error of the read", name, err)
		}
	}
}
