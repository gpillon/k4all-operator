package hooks

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/go-logr/logr"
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

// Multus's plugin gets the API server's endpoint, not the address of a Service
// that nothing serves yet right after a boot (k4all#377), with Cilium and with
// Calico. An endpoint nobody can tell leaves the Service, and one that the
// release names stays.
func TestMultusHook_ThePluginAsksTheAPIServerItself(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		objects  []client.Object
		manifest *unstructured.Unstructured
		env      []interface{}
		inputs   string
	}{
		"one control plane": {[]client.Object{kubeadmConfig(""), apiServerPod("cp-1", "192.0.2.10:6443")}, multusManifest(),
			[]interface{}{envVar("KUBERNETES_SERVICE_HOST", "192.0.2.10"), envVar("KUBERNETES_SERVICE_PORT", "6443")},
			"api-server=192.0.2.10:6443"},
		"an address for several": {
			[]client.Object{kubeadmConfig("api.example.com:8443"), apiServerPod("cp-1", "192.0.2.10:6443"), apiServerPod("cp-2", "192.0.2.11:6443")},
			multusManifest(envVar("LOG", "debug")),
			[]interface{}{envVar("LOG", "debug"), envVar("KUBERNETES_SERVICE_HOST", "api.example.com"), envVar("KUBERNETES_SERVICE_PORT", "8443")},
			"api-server=api.example.com:8443"},
		"nobody can tell": {[]client.Object{kubeadmConfig(""), apiServerPod("cp-1", "192.0.2.10:6443"), apiServerPod("cp-2", "192.0.2.11:6443")},
			multusManifest(), nil, ""},
		"the release names one": {[]client.Object{kubeadmConfig("192.0.2.9:6443")}, multusManifest(envVar("KUBERNETES_SERVICE_HOST", "192.0.2.1")),
			[]interface{}{envVar("KUBERNETES_SERVICE_HOST", "192.0.2.1")}, "api-server=192.0.2.9:6443"},
	} {
		t.Run(name, func(t *testing.T) {
			h := NewRegistry(fake.NewClientBuilder().WithObjects(tc.objects...).Build(), logr.Discard()).Get("multus-cni")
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
			if inputs, err := h.(ClusterInputs).ClusterInputs(ctx, k4allv1alpha1.ComponentSpec{}, ciliumConfig(false, true)); err != nil || inputs != tc.inputs {
				t.Errorf("ClusterInputs = %q, %v; want %q", inputs, err, tc.inputs)
			}
		})
	}
}

// A read that fails is no answer: Multus is not applied with the Service for
// it, and its hash does not change.
func TestMultusHook_AnEndpointThatCannotBeRead(t *testing.T) {
	ctx := context.Background()
	refused := errors.New("the API server is away")
	c := interceptor.NewClient(fake.NewClientBuilder().Build(), interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return refused
		}})
	h := NewMultusHook(c, logr.Discard())
	if err := h.MutateManifest(ctx, k4allv1alpha1.ComponentSpec{}, ciliumConfig(false, true), multusManifest(), nil); !errors.Is(err, refused) {
		t.Errorf("MutateManifest = %v, want the error of the read", err)
	}
	if _, err := h.ClusterInputs(ctx, k4allv1alpha1.ComponentSpec{}, ciliumConfig(false, true)); !errors.Is(err, refused) {
		t.Errorf("ClusterInputs = %v, want the error of the read", err)
	}
}
