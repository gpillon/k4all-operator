package hooks

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/egress"
	"github.com/gpillon/k4all-operator/internal/engine"
)

const siteProxy = "http://operator:pa55word@proxy.example.com:3128"

func proxyCluster(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, k4allv1alpha1.AddToScheme} {
		if err := add(s); err != nil {
			t.Fatal(err)
		}
	}
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).WithReturnManagedFields().Build()
}

func nodeAt(name string, ips ...string) *corev1.Node {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	for _, ip := range ips {
		node.Status.Addresses = append(node.Status.Addresses, corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: ip})
	}
	return node
}

// What the cluster reaches without the proxy is there whatever the admin
// wrote: the Services, the pods, the nodes and the address of the API server.
func TestDownloadSource_CompletesNoProxyFromTheCluster(t *testing.T) {
	config := k4allv1alpha1.ClusterConfigSpec{Proxy: &k4allv1alpha1.ProxyConfig{HTTPSProxy: siteProxy, NoProxy: "registry.example.com"}}
	config.Networking.CNI.Type = "calico"
	config.Cluster.ServiceNetwork = "10.32.0.0/16,fd00:32::/108"
	config.Cluster.PodNetwork = "10.64.0.0/14"
	kubeadm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: kubeSystem, Name: kubeadmConfigName},
		Data: map[string]string{kubeadmClusterConfiguration: "controlPlaneEndpoint: api.k4all.example:6443\n"}}
	c := proxyCluster(t, &k4allv1alpha1.ClusterConfig{ObjectMeta: metav1.ObjectMeta{Name: "k4all-cluster-config"}, Spec: config}, kubeadm,
		nodeAt("b", "192.0.2.12", "2001:db8::12"), nodeAt("a", "198.51.100.5"), nodeAt("c", "192.0.2.13"))

	settings, err := DownloadSource(c).Current(context.Background())
	want := "registry.example.com,127.0.0.1,localhost,.svc,.cluster.local,10.32.0.0/16,fd00:32::/108,10.64.0.0/14," +
		"192.0.2.0/24,198.51.100.0/24,2001:db8::/64,api.k4all.example"
	if err != nil || settings.NoProxy != want {
		t.Errorf("noProxy %q, %v\nwant    %q", settings.NoProxy, err, want)
	}
}

// Without a proxy nothing is read but the ClusterConfig, and the environment
// counts: a new cluster has none either.
func TestDownloadSource_WithoutAProxy(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://env.example.com:3128")
	for name, c := range map[string]client.Client{
		"no ClusterConfig": proxyCluster(t),
		"empty fields": proxyCluster(t, &k4allv1alpha1.ClusterConfig{ObjectMeta: metav1.ObjectMeta{Name: "k4all-cluster-config"},
			Spec: k4allv1alpha1.ClusterConfigSpec{Proxy: &k4allv1alpha1.ProxyConfig{}}}),
	} {
		settings, err := DownloadSource(c).Current(context.Background())
		if err != nil || settings.FromClusterConfig() || settings.HTTPSProxy != "http://env.example.com:3128" {
			t.Errorf("%s: %v, not that of the environment (%v)", name, settings.HTTPSProxy, err)
		}
	}
}

// liveCDI is the CDI CR with importProxy, whose fields in ours k4all applied.
func liveCDI(t *testing.T, importProxy map[string]string, ours ...string) *unstructured.Unstructured {
	t.Helper()
	cr := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{"config": map[string]interface{}{}}}}
	cr.SetAPIVersion(cdiAPIVersion)
	cr.SetKind(cdiKind)
	cr.SetName("cdi")
	if importProxy == nil {
		return cr
	}
	if err := unstructured.SetNestedStringMap(cr.Object, importProxy, cdiImportProxyPath...); err != nil {
		t.Fatal(err)
	}
	if len(ours) == 0 {
		return cr
	}
	fields := map[string]interface{}{".": map[string]interface{}{}}
	for _, name := range ours {
		fields["f:"+name] = map[string]interface{}{}
	}
	raw, err := json.Marshal(map[string]interface{}{"f:spec": map[string]interface{}{"f:config": map[string]interface{}{"f:importProxy": fields}}})
	if err != nil {
		t.Fatal(err)
	}
	cr.SetManagedFields([]metav1.ManagedFieldsEntry{{Manager: engine.FieldManager, Operation: metav1.ManagedFieldsOperationApply,
		APIVersion: cdiAPIVersion, FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1(string(raw))}})
	return cr
}

// What k4all applies as importProxy, over what the CDI CR has. The API server
// keeps what others set and removes what k4all had applied and does not now.
func TestCDIHook_ImportProxy(t *testing.T) {
	const noProxy = "127.0.0.1,localhost,.svc,.cluster.local,10.96.0.0/16,10.100.0.0/18"
	set := &k4allv1alpha1.ProxyConfig{HTTPSProxy: siteProxy}
	all := map[string]string{"HTTPSProxy": siteProxy, "noProxy": noProxy}
	for _, tc := range []struct {
		name  string
		proxy *k4allv1alpha1.ProxyConfig
		live  *unstructured.Unstructured
		want  map[string]string // nil: importProxy is not in the apply
	}{
		{"a new CDI", set, nil, all},
		{"a CDI without one", set, liveCDI(t, nil), all},
		{"k4all's own", set, liveCDI(t, map[string]string{"HTTPSProxy": "http://old:1", "noProxy": "a"}, "HTTPSProxy", "noProxy"), all},
		{"written by hand", set, liveCDI(t, map[string]string{"HTTPSProxy": "http://mine:1"}), nil},
		{"one field written by hand", set, liveCDI(t, map[string]string{"HTTPSProxy": siteProxy, "noProxy": "mine"}, "HTTPSProxy"),
			map[string]string{"HTTPSProxy": siteProxy}},
		{"a certificate authority by hand", set, liveCDI(t, map[string]string{"trustedCAProxy": "ca"}), all},
		{"no proxy", nil, liveCDI(t, nil), nil},
		{"no proxy, empty fields", &k4allv1alpha1.ProxyConfig{}, nil, nil},
		{"no proxy any more", nil, liveCDI(t, all, "HTTPSProxy", "noProxy"), nil},
		{"no proxy any more, a field by hand", nil, liveCDI(t, map[string]string{"HTTPSProxy": siteProxy, "trustedCAProxy": "ca"}, "HTTPSProxy"), map[string]string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objs := []client.Object{}
			if tc.live != nil {
				objs = append(objs, tc.live)
			}
			h := NewCDIHook(proxyCluster(t, objs...), logr.Discard())
			config := k4allv1alpha1.ClusterConfigSpec{Proxy: tc.proxy}
			config.Networking.CNI.Type = "calico"
			desired := liveCDI(t, nil)
			if err := h.MutateManifest(context.Background(), k4allv1alpha1.ComponentSpec{}, config, desired, tc.live); err != nil {
				t.Fatal(err)
			}
			got, found, err := unstructured.NestedStringMap(desired.Object, cdiImportProxyPath...)
			if err != nil || found != (tc.want != nil) || !maps.Equal(got, tc.want) {
				t.Errorf("importProxy in the apply: %q (there: %t, %v), want %q", got, found, err, tc.want)
			}

			// CDI's appliedHash changes with what is written, and has it as a hash.
			inputs, err := h.ClusterInputs(context.Background(), k4allv1alpha1.ComponentSpec{}, config)
			if err != nil || (inputs != "") != (len(tc.want) > 0) || strings.Contains(inputs, "proxy.example.com") || strings.Contains(inputs, "pa55word") {
				t.Errorf("ClusterInputs %q, %v; want some only for an importProxy, and no address in it", inputs, err)
			}
		})
	}
}

// A patch of the component in the ReleaseManifest has the last word, and the
// feature gates of the cluster stay with a proxy too.
func TestCDIHook_ImportProxyOfAPatch(t *testing.T) {
	h := NewCDIHook(proxyCluster(t), logr.Discard())
	desired, live := liveCDI(t, map[string]string{"HTTPSProxy": "http://patched:1"}), liveCDI(t, nil)
	gates := []string{"spec", "config", "featureGates"}
	if err := unstructured.SetNestedStringSlice(desired.Object, []string{"A"}, gates...); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedStringSlice(live.Object, []string{"B"}, gates...); err != nil {
		t.Fatal(err)
	}
	config := k4allv1alpha1.ClusterConfigSpec{Proxy: &k4allv1alpha1.ProxyConfig{HTTPSProxy: siteProxy}}
	if err := h.MutateManifest(context.Background(), k4allv1alpha1.ComponentSpec{}, config, desired, live); err != nil {
		t.Fatal(err)
	}
	got, _, _ := unstructured.NestedStringMap(desired.Object, cdiImportProxyPath...)
	if !maps.Equal(got, map[string]string{"HTTPSProxy": "http://patched:1"}) {
		t.Errorf("importProxy %q, want the one of the patch", got)
	}
	if kept, _, _ := unstructured.NestedStringSlice(desired.Object, gates...); !slices.Contains(kept, "A") || !slices.Contains(kept, "B") {
		t.Errorf("feature gates %q, want A and B", kept)
	}
}

// A spec.proxy that names no proxy is said in CDI's status: it is an input,
// so the component is applied, and the apply fails before it writes anything.
func TestCDIHook_AnAddressThatIsNone(t *testing.T) {
	h := NewCDIHook(proxyCluster(t), logr.Discard())
	config := k4allv1alpha1.ClusterConfigSpec{Proxy: &k4allv1alpha1.ProxyConfig{HTTPSProxy: "http://user:pa55#word@proxy.example.com"}}
	inputs, err := h.ClusterInputs(context.Background(), k4allv1alpha1.ComponentSpec{}, config)
	if err != nil || inputs == "" || strings.Contains(inputs, "pa55") {
		t.Errorf("ClusterInputs %q, %v; want the field's name", inputs, err)
	}
	err = h.MutateManifest(context.Background(), k4allv1alpha1.ComponentSpec{}, config, liveCDI(t, nil), nil)
	if want := (egress.AddressError{Field: "httpsProxy"}).Error(); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("MutateManifest: %v, want %q", err, want)
	}
}
