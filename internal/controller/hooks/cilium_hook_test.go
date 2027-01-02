package hooks

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
)

func ciliumConfig(virt, ovsCni bool) k4allv1alpha1.ClusterConfigSpec {
	var c k4allv1alpha1.ClusterConfigSpec
	c.Networking.CNI.Type = "cilium"
	c.Features.Virt.Enabled = virt
	c.Features.OVSCNI.Enabled = ovsCni
	return c
}

func TestBuildCiliumValues_PlainClusterKeepsChartDefaults(t *testing.T) {
	v := BuildCiliumValues(ciliumConfig(false, false))
	if _, ok := v["socketLB"]; ok {
		t.Errorf("socketLB set without KubeVirt: %v", v["socketLB"])
	}
	if v["kubeProxyReplacement"] != true {
		t.Errorf("kubeProxyReplacement = %v, want true", v["kubeProxyReplacement"])
	}
}

func TestBuildCiliumValues_KubeVirtKeepsSocketLBInTheHost(t *testing.T) {
	v := BuildCiliumValues(ciliumConfig(true, false))
	if want := map[string]interface{}{"hostNamespaceOnly": true}; !reflect.DeepEqual(v["socketLB"], want) {
		t.Errorf("socketLB = %v, want %v", v["socketLB"], want)
	}
}

// cni.exclusive is off on every cluster, and features.ovsCni, turned on or
// off, changes no value of Cilium's: an agent reads it at its start only, so
// a value that came with Multus would need a restart of all agents
// (k4all-operator#180). A value of the user's own wins, and keeps the rest.
func TestBuildCiliumValues_CiliumIsNotExclusiveWithMultusOrWithout(t *testing.T) {
	for _, virt := range []bool{false, true} {
		with, without := BuildCiliumValues(ciliumConfig(virt, true)), BuildCiliumValues(ciliumConfig(virt, false))
		if want := map[string]interface{}{"exclusive": false}; !reflect.DeepEqual(without["cni"], want) {
			t.Errorf("cni = %v without Multus, want %v", without["cni"], want)
		}
		if !reflect.DeepEqual(with, without) {
			t.Errorf("with Multus %v, without %v: want the same values", with, without)
		}
	}
	for raw, want := range map[string]map[string]interface{}{
		`{"cni":{"exclusive":true}}`:           {"exclusive": true},
		`{"cni":{"logFile":"/var/log/c.log"}}`: {"exclusive": false, "logFile": "/var/log/c.log"},
	} {
		values, err := engine.ApplyOverride(BuildCiliumValues(ciliumConfig(false, false)),
			k4allv1alpha1.ComponentOverride{Values: &apiextensionsv1.JSON{Raw: []byte(raw)}})
		if err != nil || !reflect.DeepEqual(values["cni"], want) {
			t.Errorf("componentOverrides %s: cni = %v, %v, want %v", raw, values["cni"], err, want)
		}
	}
}

// After a boot the agent makes the networks of the node's pods at 10 a second,
// not at Cilium's 0.5, at which they waited 30 seconds more, and can be refused
// (k4all#377). A rate of the user's wins. A cluster that had none gets it:
// with the revision of an earlier operator it would keep its applied hash.
func TestBuildCiliumValues_ANodeThatBootsMakesItsPodNetworksFaster(t *testing.T) {
	const rate = "endpoint-create=rate-limit:10/s"
	values := BuildCiliumValues(ciliumConfig(false, false))
	if values["apiRateLimit"] != rate {
		t.Errorf("apiRateLimit = %v, want %s", values["apiRateLimit"], rate)
	}
	expectSchemasTake(t, "cilium", values)
	const own = "endpoint-create=rate-limit:1/s"
	values, err := engine.ApplyOverride(values, k4allv1alpha1.ComponentOverride{
		Values: &apiextensionsv1.JSON{Raw: []byte(`{"apiRateLimit":"` + own + `"}`)}})
	if err != nil || values["apiRateLimit"] != own {
		t.Errorf("with an override apiRateLimit = %v, %v, want %s", values["apiRateLimit"], err, own)
	}
	if revision := NewCiliumHook(nil, logr.Discard()).ValuesRevision(); slices.Contains([]string{"", "1", "2", "3", "4", "5", "6"}, revision) {
		t.Errorf("values revision %q: an operator without the rate had it already", revision)
	}
}

// The operator never rolls the agents: on a node with the OVS bridge an
// agent restarted without devices=ovs-bridge crash-loops (Cilium 1.20).
func TestBuildCiliumValues_NeverRollsTheAgents(t *testing.T) {
	for _, c := range []k4allv1alpha1.ClusterConfigSpec{ciliumConfig(true, true), ciliumConfig(false, false)} {
		if _, ok := BuildCiliumValues(c)["rollOutCiliumPods"]; ok {
			t.Errorf("rollOutCiliumPods set for %+v", c.Features)
		}
	}
}

func TestCiliumHookHasAValuesRevision(t *testing.T) {
	var h Hook = NewCiliumHook(nil, logr.Discard())
	rev, ok := h.(ValuesRevisioner)
	if !ok || rev.ValuesRevision() == "" {
		t.Fatalf("the cilium hook must report a values revision, so clusters re-apply Cilium after the operator upgrade")
	}
}

func TestBuildCiliumValues_OVSBridgeIsNamedAndAutoDetectionStays(t *testing.T) {
	c := ciliumConfig(false, false)
	c.Features.OVSBridge.Enabled = true
	v := BuildCiliumValues(c)
	if want := []string{"ovs-bridge"}; !reflect.DeepEqual(v["devices"], want) {
		t.Errorf("devices = %v, want %v", v["devices"], want)
	}
	if v["forceDeviceDetection"] != true {
		t.Errorf("forceDeviceDetection = %v, want true (the NIC before the bridge exists)", v["forceDeviceDetection"])
	}

	c.Networking.CNI.Cilium.AdditionalDevices = []string{"eth1"}
	v = BuildCiliumValues(c)
	if want := []string{"ovs-bridge", "eth1"}; !reflect.DeepEqual(v["devices"], want) {
		t.Errorf("devices = %v, want %v", v["devices"], want)
	}
}

func TestBuildCiliumValues_AdditionalDevicesWithoutTheBridge(t *testing.T) {
	c := ciliumConfig(false, false)
	c.Networking.CNI.Cilium.AdditionalDevices = []string{"eth1", "eth2"}
	v := BuildCiliumValues(c)
	if want := []string{"eth1", "eth2"}; !reflect.DeepEqual(v["devices"], want) {
		t.Errorf("devices = %v, want %v", v["devices"], want)
	}
	if _, ok := v["forceDeviceDetection"]; ok {
		t.Errorf("forceDeviceDetection set without the OVS bridge")
	}
}

func TestBuildCiliumValues_NoDevicesWithoutBridgeOrAdditionalDevices(t *testing.T) {
	v := BuildCiliumValues(ciliumConfig(true, true))
	for _, k := range []string{"devices", "forceDeviceDetection"} {
		if _, ok := v[k]; ok {
			t.Errorf("%s set: %v", k, v[k])
		}
	}
}

// gpillon/k4all#114: on a cluster without kube-proxy the Cilium agents reach
// the API server only through k8sServiceHost/k8sServicePort; with kube-proxy
// replacement too (gpillon/k4all-operator#91).

func kubeProxyDaemonSet() *appsv1.DaemonSet {
	return &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "kube-proxy"}}
}

// kubeadmConfig is kube-system/kubeadm-config with controlPlaneEndpoint
// endpoint ("" for none, as kubeadm writes it on a single node).
func kubeadmConfig(endpoint string) *corev1.ConfigMap {
	cluster := "apiVersion: kubeadm.k8s.io/v1beta4\nkind: ClusterConfiguration\nkubernetesVersion: v1.35.1\n"
	if endpoint != "" {
		cluster += "controlPlaneEndpoint: \"" + endpoint + "\"\n"
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "kubeadm-config"},
		Data:       map[string]string{"ClusterConfiguration": cluster},
	}
}

// apiServerPod is the mirror pod of a kube-apiserver static pod kubeadm wrote,
// advertising endpoint.
func apiServerPod(node, endpoint string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "kube-system", Name: "kube-apiserver-" + node,
		Labels:      map[string]string{"component": "kube-apiserver", "tier": "control-plane"},
		Annotations: map[string]string{"kubeadm.kubernetes.io/kube-apiserver.advertise-address.endpoint": endpoint},
	}}
}

var ciliumComponent = k4allv1alpha1.ComponentSpec{Type: "helm-oci", Version: "1.20.4", Namespace: "kube-system"}

// ciliumPreInstall runs the Cilium hook's PreInstall on a cluster holding objects.
func ciliumPreInstall(t *testing.T, config k4allv1alpha1.ClusterConfigSpec, objects ...client.Object) (map[string]interface{}, error) {
	t.Helper()
	c := fake.NewClientBuilder().WithObjects(objects...).Build()
	return NewCiliumHook(c, logr.Discard()).PreInstall(context.Background(), "cilium", ciliumComponent, config, map[string]interface{}{})
}

// kprOff is componentOverrides.cilium turning kube-proxy replacement off.
func kprOff(config k4allv1alpha1.ClusterConfigSpec) k4allv1alpha1.ClusterConfigSpec {
	config.ComponentOverrides = map[string]k4allv1alpha1.ComponentOverride{"cilium": {
		Values: &apiextensionsv1.JSON{Raw: []byte(`{"kubeProxyReplacement":false}`)}}}
	return config
}

// gpillon/k4all-operator#91: the agents get the API server's endpoint
// whenever kube-proxy replacement is on, kube-proxy running or not, and on a
// cluster without kube-proxy. Only with kube-proxy and kube-proxy
// replacement off do the values stay as they were.
func TestCiliumHook_TheAPIServerEndpointFollowsKubeProxyReplacement(t *testing.T) {
	endpoint := []client.Object{kubeadmConfig(""), apiServerPod("node1", "192.0.2.11:6443")}
	for _, tc := range []struct {
		name      string
		kpr       bool
		kubeProxy bool
		set       bool
	}{
		{"kube-proxy replacement next to kube-proxy", true, true, true},
		{"kube-proxy replacement without kube-proxy", true, false, true},
		{"kube-proxy without kube-proxy replacement", false, true, false},
		{"neither", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := ciliumConfig(true, false)
			config.Features.OVSBridge.Enabled = true
			if !tc.kpr {
				config = kprOff(config)
			}
			objects := append([]client.Object{}, endpoint...)
			if tc.kubeProxy {
				objects = append(objects, kubeProxyDaemonSet())
			}

			got, err := ciliumPreInstall(t, config, objects...)
			if err != nil {
				t.Fatal(err)
			}

			want := BuildCiliumValues(config)
			ipam, err := newClusterPool(config)
			if err != nil {
				t.Fatal(err)
			}
			want["ipam"] = ipam.helmValues()
			if tc.set {
				want["k8sServiceHost"] = "192.0.2.11"
				want["k8sServicePort"] = 6443
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("values = %v, want exactly %v", got, want)
			}
			// The values the chart gets, componentOverrides on top, pass its
			// schema.
			values, err := engine.ApplyOverride(got, config.ComponentOverrides["cilium"])
			if err != nil {
				t.Fatal(err)
			}
			expectSchemasTake(t, "cilium", values)
		})
	}
}

// Next to kube-proxy too, the endpoint is kubeadm's controlPlaneEndpoint
// first (the API VIP), as without kube-proxy.
func TestCiliumHook_KubeProxyReplacementNextToKubeProxyNamesTheControlPlaneEndpoint(t *testing.T) {
	got, err := ciliumPreInstall(t, ciliumConfig(false, false), kubeProxyDaemonSet(),
		kubeadmConfig("192.0.2.10:6443"), apiServerPod("node1", "192.0.2.11:6443"), apiServerPod("node2", "192.0.2.12:6443"))
	if err != nil {
		t.Fatal(err)
	}
	if got["k8sServiceHost"] != "192.0.2.10" || got["k8sServicePort"] != 6443 {
		t.Errorf("k8sServiceHost %v, k8sServicePort %v; want 192.0.2.10, 6443", got["k8sServiceHost"], got["k8sServicePort"])
	}
}

// kube-proxy replacement is off only when componentOverrides.cilium says so,
// in its values or its helmArgs, as a boolean or the chart's string.
func TestCiliumHook_KubeProxyReplacementIsReadFromTheOverride(t *testing.T) {
	for _, tc := range []struct {
		name     string
		override k4allv1alpha1.ComponentOverride
		on       bool
	}{
		{"no override", k4allv1alpha1.ComponentOverride{}, true},
		{"another value", k4allv1alpha1.ComponentOverride{
			Values: &apiextensionsv1.JSON{Raw: []byte(`{"operator":{"replicas":1}}`)}}, true},
		{"values false", k4allv1alpha1.ComponentOverride{
			Values: &apiextensionsv1.JSON{Raw: []byte(`{"kubeProxyReplacement":false}`)}}, false},
		{`values "false"`, k4allv1alpha1.ComponentOverride{
			Values: &apiextensionsv1.JSON{Raw: []byte(`{"kubeProxyReplacement":"false"}`)}}, false},
		{`values "true"`, k4allv1alpha1.ComponentOverride{
			Values: &apiextensionsv1.JSON{Raw: []byte(`{"kubeProxyReplacement":"true"}`)}}, true},
		{"helmArgs false", k4allv1alpha1.ComponentOverride{
			HelmArgs: []string{"--set kubeProxyReplacement=false"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := ciliumConfig(false, false)
			config.ComponentOverrides = map[string]k4allv1alpha1.ComponentOverride{"cilium": tc.override}
			got, err := ciliumPreInstall(t, config, kubeProxyDaemonSet(), kubeadmConfig("192.0.2.10:6443"))
			if err != nil {
				t.Fatal(err)
			}
			if _, set := got["k8sServiceHost"]; set != tc.on {
				t.Errorf("k8sServiceHost set: %t, want %t (values %v)", set, tc.on, got)
			}
		})
	}
}

// With kube-proxy the agents reach the API server through the kubernetes
// Service as before when its endpoint cannot be read: Cilium is applied,
// without k8sServiceHost (without kube-proxy it is not:
// TestCiliumHook_WithoutKubeProxyAndNoEndpointIsNotApplied).
func TestCiliumHook_KubeProxyReplacementNextToKubeProxyWithoutEndpointIsApplied(t *testing.T) {
	for name, objects := range map[string][]client.Object{
		"no kubeadm endpoint, no API server pod": {kubeadmConfig("")},
		"no kubeadm-config":                      nil,
		"several API servers, no endpoint": {kubeadmConfig(""),
			apiServerPod("node1", "192.0.2.11:6443"), apiServerPod("node2", "192.0.2.12:6443")},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ciliumPreInstall(t, ciliumConfig(false, false), append(objects, kubeProxyDaemonSet())...)
			if err != nil {
				t.Fatalf("Cilium is not applied: %v", err)
			}
			for _, k := range []string{"k8sServiceHost", "k8sServicePort"} {
				if v, set := got[k]; set {
					t.Errorf("%s = %v, want none", k, v)
				}
			}
		})
	}
}

// Without kube-proxy the agents get kubeadm's controlPlaneEndpoint: the API
// VIP with kube-vip, or a custom endpoint, as a 1.x install
// gave its release.
func TestCiliumHook_WithoutKubeProxyNamesTheControlPlaneEndpoint(t *testing.T) {
	for _, tc := range []struct {
		endpoint, host string
		port           int
	}{
		{"192.0.2.10:6443", "192.0.2.10", 6443},
		{"api.k4all.lab:7443", "api.k4all.lab", 7443},
		// kubeadm takes its default port for an endpoint without one.
		{"192.0.2.10", "192.0.2.10", 6443},
		{"[2001:db8::10]:6443", "2001:db8::10", 6443},
	} {
		t.Run(tc.endpoint, func(t *testing.T) {
			got, err := ciliumPreInstall(t, ciliumConfig(false, false), kubeadmConfig(tc.endpoint),
				apiServerPod("node1", "192.0.2.11:6443"))
			if err != nil {
				t.Fatal(err)
			}
			if got["k8sServiceHost"] != tc.host || got["k8sServicePort"] != tc.port {
				t.Errorf("k8sServiceHost %v, k8sServicePort %v; want %s, %d",
					got["k8sServiceHost"], got["k8sServicePort"], tc.host, tc.port)
			}
		})
	}
}

// A single node without a controlPlaneEndpoint (no HA, no custom endpoint,
// a 1.x node restored as it was): the address its API server advertises,
// the node's IP that 1.x gave the release.
func TestCiliumHook_WithoutKubeProxyOrEndpointTakesTheAdvertisedAddress(t *testing.T) {
	got, err := ciliumPreInstall(t, ciliumConfig(false, false), kubeadmConfig(""), apiServerPod("node1", "192.0.2.53:6443"))
	if err != nil {
		t.Fatal(err)
	}
	if got["k8sServiceHost"] != "192.0.2.53" || got["k8sServicePort"] != 6443 {
		t.Errorf("k8sServiceHost %v, k8sServicePort %v; want 192.0.2.53, 6443", got["k8sServiceHost"], got["k8sServicePort"])
	}
}

// No endpoint to be found: the endpoint is never guessed, and Cilium is not
// applied without it (an agent restarted without one loses the API server).
// The error says how to go on: componentOverrides.cilium.
func TestCiliumHook_WithoutKubeProxyAndNoEndpointIsNotApplied(t *testing.T) {
	for name, objects := range map[string][]client.Object{
		"no kubeadm endpoint, no API server pod": {kubeadmConfig("")},
		"no kubeadm-config":                      nil,
		"several API servers, no endpoint": {kubeadmConfig(""),
			apiServerPod("node1", "192.0.2.11:6443"), apiServerPod("node2", "192.0.2.12:6443")},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ciliumPreInstall(t, ciliumConfig(false, false), objects...)
			if err == nil {
				t.Fatalf("values = %v, want an error: no endpoint for k8sServiceHost", got)
			}
			for _, want := range []string{"kube-proxy", "k8sServiceHost", "componentOverrides.cilium"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not say %q", err, want)
				}
			}
		})
	}

	t.Run("the override sets it", func(t *testing.T) {
		config := ciliumConfig(false, false)
		config.ComponentOverrides = map[string]k4allv1alpha1.ComponentOverride{
			"cilium": {Values: &apiextensionsv1.JSON{Raw: []byte(`{"k8sServiceHost":"192.0.2.10","k8sServicePort":6443}`)}},
		}
		got, err := ciliumPreInstall(t, config, kubeadmConfig(""))
		if err != nil {
			t.Fatalf("error %v, want none: componentOverrides.cilium sets k8sServiceHost", err)
		}
		if _, ok := got["k8sServiceHost"]; ok {
			t.Errorf("k8sServiceHost = %v, want it left to the override", got["k8sServiceHost"])
		}
	})
}

// A cluster that cannot tell whether kube-proxy runs gets no values: an
// error, not a guess either way.
func TestCiliumHook_AnUnreadableKubeProxyIsAnError(t *testing.T) {
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Name == "kube-proxy" {
				return errors.New("connection refused")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()

	got, err := NewCiliumHook(c, logr.Discard()).PreInstall(context.Background(), "cilium", ciliumComponent,
		ciliumConfig(false, false), map[string]interface{}{})

	if err == nil {
		t.Fatalf("values = %v, want an error", got)
	}
}

// restored1xRelease are the values of the Cilium release of a node restored
// from k4all 1.x, upgraded by hand while Unmanaged (`helm get values`, the
// node's IP replaced): no kube-proxy, KPR, egress gateway.
func restored1xRelease() map[string]interface{} {
	return map[string]interface{}{
		"bpf":                  map[string]interface{}{"masquerade": true},
		"cluster":              map[string]interface{}{"name": "kubernetes"},
		"egressGateway":        map[string]interface{}{"enabled": true},
		"k8sClientRateLimit":   map[string]interface{}{"burst": 20, "qps": 10},
		"k8sServiceHost":       "192.0.2.53",
		"k8sServicePort":       6443,
		"kubeProxyReplacement": true,
		"l2announcements":      map[string]interface{}{"enabled": true},
		"operator":             map[string]interface{}{"replicas": 1},
		"routingMode":          "tunnel",
		"tunnelProtocol":       "vxlan",
	}
}

// restored1xConfig is that node's ClusterConfig, as the 2.x installer wrote
// it: Cilium, virt, the OVS bridge; no l2announcements.
func restored1xConfig() k4allv1alpha1.ClusterConfigSpec {
	config := ciliumConfig(true, false)
	config.Features.OVSBridge.Enabled = true
	return config
}

// restored1xCluster is that node: no kube-proxy, no controlPlaneEndpoint, the
// pool Cilium's chart default gave it.
func restored1xCluster() []client.Object {
	return []client.Object{
		kubeadmConfig(""),
		apiServerPod("node1", "192.0.2.53:6443"),
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "cilium-config"},
			Data:       map[string]string{"ipam": "cluster-pool", "cluster-pool-ipv4-cidr": "10.0.0.0/8"},
		},
	}
}

// restored1xValues are the values k4all applies to that node's Cilium
// (PreInstall, then componentOverrides.cilium).
func restored1xValues(t *testing.T, override string) map[string]interface{} {
	t.Helper()
	config := restored1xConfig()
	values, err := ciliumPreInstall(t, config, restored1xCluster()...)
	if err != nil {
		t.Fatal(err)
	}
	if override == "" {
		return values
	}
	values, err = engine.ApplyOverride(values, k4allv1alpha1.ComponentOverride{
		Values: &apiextensionsv1.JSON{Raw: []byte(override)}})
	if err != nil {
		t.Fatal(err)
	}
	return values
}

// The takeover of that release names every value k4all's values drop or
// change. k8sServiceHost/k8sServicePort are not among them (the hook sets
// the node's), nor kubeProxyReplacement (k4all sets it too).
func TestCiliumTakeover_A1xReleaseNamesEveryValueItWouldLose(t *testing.T) {
	got := engine.DroppedValues(restored1xRelease(), restored1xValues(t, ""))

	want := []string{
		"bpf.masquerade", "cluster.name", "egressGateway.enabled",
		"k8sClientRateLimit.burst", "k8sClientRateLimit.qps", "l2announcements.enabled",
		"operator.replicas", "routingMode", "tunnelProtocol",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("dropped = %v, want %v", got, want)
	}
}

// With the override the admin plans (egress gateway, BPF masquerading, one
// Cilium operator, the cluster's name), the values still left out are
// named: the admin sees them before the takeover.
func TestCiliumTakeover_ThePlannedOverrideLeavesTheRestNamed(t *testing.T) {
	override := `{"egressGateway":{"enabled":true},"bpf":{"masquerade":true},` +
		`"operator":{"replicas":1},"cluster":{"name":"kubernetes"}}`

	got := engine.DroppedValues(restored1xRelease(), restored1xValues(t, override))

	want := []string{
		"k8sClientRateLimit.burst", "k8sClientRateLimit.qps", "l2announcements.enabled",
		"routingMode", "tunnelProtocol",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("dropped = %v, want %v", got, want)
	}

	all := override[:len(override)-1] + `,"k8sClientRateLimit":{"burst":20,"qps":10},` +
		`"l2announcements":{"enabled":true},"routingMode":"tunnel","tunnelProtocol":"vxlan"}`
	if got := engine.DroppedValues(restored1xRelease(), restored1xValues(t, all)); len(got) != 0 {
		t.Errorf("dropped = %v with every value carried, want none", got)
	}
}
