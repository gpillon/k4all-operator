package hooks

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"helm.sh/helm/v3/pkg/chartutil"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// Helm v3.22 checks the values against the chart's values.schema.json
// (gpillon/k4all-operator#90). These tests run the values the hooks build
// through the schema of each chart version k4all pins that ships one
// (Traefik's and Headlamp's as of k4all v2.8.0), with Helm's own check,
// after the engine's NormalizeHelmValues, as HelmInstaller applies them. The schemas are kept verbatim from the charts
// in testdata/upstream/<chart>/<version>/values.schema.json. Velero's
// schema requires keys at the top level, which only the chart's own values
// have: its values are checked as Helm does, on the chart's values with
// the release's and the hook's on top (renderVelero). Of the other
// pinned charts, cert-manager has a schema and no hook (its values are the
// release's, decoded from JSON); TopoLVM's cert-manager subchart has one
// and is off; Rook, ceph-csi-drivers, csi-driver-nfs and Argo CD have none.
// A release that pins another version of one of these charts brings its
// schema here.
var pinnedSchemas = map[string][]string{
	// 1.19.10 is the upgradePath step of Cilium, applied with the same values.
	"cilium":   {"1.20.5", "1.19.10"},
	"traefik":  {"43.3.1"},
	"headlamp": {"0.47.0"},
	"velero":   {"12.2.5"},
}

func chartSchema(t *testing.T, chart, version string) []byte {
	t.Helper()
	schema, err := os.ReadFile(filepath.Join("testdata", "upstream", chart, version, "values.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	return schema
}

// expectSchemasTake checks values against every pinned schema of chart.
func expectSchemasTake(t *testing.T, chart string, values map[string]interface{}) {
	t.Helper()
	versions := pinnedSchemas[chart]
	if len(versions) == 0 {
		t.Fatalf("no pinned schema of %s", chart)
	}
	for _, version := range versions {
		err := chartutil.ValidateAgainstSingleSchema(engine.NormalizeHelmValues(values), chartSchema(t, chart, version))
		if err != nil {
			t.Errorf("the %s %s chart refuses the values:\n%v\nvalues: %v", chart, version, err, values)
		}
	}
}

// The values of the VM round's cluster (a new cluster pool, the OVS bridge),
// as the hook builds them: the pinned chart refuses them, as Helm v3.22 did,
// and takes them after the engine's step.
func TestChartSchemas_CiliumRefusesTheHooksGoTypes(t *testing.T) {
	config := ciliumConfig(false, false)
	config.Features.OVSBridge.Enabled = true
	values, err := ciliumPreInstall(t, config, kubeProxyDaemonSet())
	if err != nil {
		t.Fatal(err)
	}
	schema := chartSchema(t, "cilium", "1.20.5")

	err = chartutil.ValidateAgainstSingleSchema(values, schema)
	if err == nil {
		t.Fatal("the chart took the Go-typed values: the test no longer shows the bug")
	}
	for _, refused := range []string{
		"'/devices': invalid jsonType []string",
		"'/ipam/operator/clusterPoolIPv4PodCIDRList': invalid jsonType []string",
	} {
		if !strings.Contains(err.Error(), refused) {
			t.Errorf("the check does not refuse %s:\n%v", refused, err)
		}
	}
	if err := chartutil.ValidateAgainstSingleSchema(engine.NormalizeHelmValues(values), schema); err != nil {
		t.Errorf("the chart refuses the normalized values:\n%v", err)
	}
}

func TestChartSchemas_CiliumTakesTheHooksValues(t *testing.T) {
	bridge := ciliumConfig(false, false)
	bridge.Features.OVSBridge.Enabled = true
	bridge.Networking.CNI.Cilium.AdditionalDevices = []string{"eth1"}

	devices := ciliumConfig(false, false)
	devices.Networking.CNI.Cilium.AdditionalDevices = []string{"eth1", "eth2"}

	everything := ciliumConfig(true, true)
	everything.Features.OVSBridge.Enabled = true
	everything.Networking.CNI.Cilium.AdditionalDevices = []string{"eth1"}
	everything.Networking.CNI.Cilium.L2Announcements = true
	everything.Networking.CNI.Cilium.GatewayAPI = true
	everything.Networking.CNI.Cilium.Hubble = true

	overridden := ciliumConfig(false, false)
	overridden.ComponentOverrides = map[string]k4allv1alpha1.ComponentOverride{"cilium": {
		Values:   &apiextensionsv1.JSON{Raw: []byte(`{"bpf":{"masquerade":true},"devices":["eth3"]}`)},
		HelmArgs: []string{"--set operator.replicas=1", "--set ipam.operator.clusterPoolIPv4MaskSize=25"},
	}}

	metalLB := ciliumConfig(false, false)
	metalLB.Ingress.Traefik = &k4allv1alpha1.TraefikIngressConfig{DedicatedIP: "192.0.2.30", IsDefault: true}

	runningPool := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "cilium-config"},
		Data: map[string]string{"ipam": "cluster-pool",
			"cluster-pool-ipv4-cidr": "10.100.0.0/18 10.101.0.0/18", "cluster-pool-ipv4-mask-size": "26"},
	}
	otherMode := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "cilium-config"},
		Data:       map[string]string{"ipam": "kubernetes"},
	}

	for _, tc := range []struct {
		name    string
		config  k4allv1alpha1.ClusterConfigSpec
		objects []client.Object
	}{
		{"the cluster pool of a new cluster", ciliumConfig(false, false), []client.Object{kubeProxyDaemonSet()}},
		{"the pool the cluster runs", ciliumConfig(false, false), []client.Object{kubeProxyDaemonSet(), runningPool}},
		{"another IPAM mode", ciliumConfig(false, false), []client.Object{kubeProxyDaemonSet(), otherMode}},
		{"the OVS bridge and an additional device", bridge, []client.Object{kubeProxyDaemonSet()}},
		{"additional devices without the bridge", devices, []client.Object{kubeProxyDaemonSet()}},
		{"every option", everything, []client.Object{kubeProxyDaemonSet(), runningPool}},
		{"MetalLB for the ingress's dedicated IP", metalLB, []client.Object{kubeProxyDaemonSet()}},
		{"componentOverrides", overridden, []client.Object{kubeProxyDaemonSet()}},
		{"no kube-proxy: kubeadm's endpoint", bridge, []client.Object{kubeadmConfig("192.0.2.10:6443")}},
		{"no kube-proxy: the advertised address", bridge,
			[]client.Object{kubeadmConfig(""), apiServerPod("node1", "192.0.2.11:6443")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values, err := ciliumPreInstall(t, tc.config, tc.objects...)
			if err != nil {
				t.Fatal(err)
			}
			// componentOverrides come after the hook, as componentValues
			// layers them.
			if override, ok := tc.config.ComponentOverrides["cilium"]; ok {
				if values, err = engine.ApplyOverride(values, override); err != nil {
					t.Fatal(err)
				}
			}
			expectSchemasTake(t, "cilium", values)
		})
	}
}

func TestChartSchemas_TraefikTakesTheHooksValues(t *testing.T) {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node1"},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: "192.0.2.20"},
		}},
	}
	kubeVIP := k4allv1alpha1.ClusterConfigSpec{
		Ingress: k4allv1alpha1.IngressConfig{Traefik: &k4allv1alpha1.TraefikIngressConfig{
			DedicatedIP: "192.0.2.30", IsDefault: true}},
	}
	kubeVIP.Cluster.HA.Type = haTypeKubeVIP

	for _, tc := range []struct {
		name    string
		config  k4allv1alpha1.ClusterConfigSpec
		objects []client.Object
	}{
		{"the node's ports (nginx settings)", k4allv1alpha1.ClusterConfigSpec{
			Ingress: k4allv1alpha1.IngressConfig{Nginx: &k4allv1alpha1.NginxIngressConfig{IsDefault: true}},
		}, []client.Object{node}},
		{"the node's ports", k4allv1alpha1.ClusterConfigSpec{
			Ingress: k4allv1alpha1.IngressConfig{Traefik: &k4allv1alpha1.TraefikIngressConfig{IsDefault: true}},
		}, []client.Object{node}},
		{"not the default class", k4allv1alpha1.ClusterConfigSpec{
			Ingress: k4allv1alpha1.IngressConfig{Traefik: &k4allv1alpha1.TraefikIngressConfig{}},
		}, []client.Object{node}},
		{"a dedicated IP", k4allv1alpha1.ClusterConfigSpec{
			Ingress: k4allv1alpha1.IngressConfig{Traefik: &k4allv1alpha1.TraefikIngressConfig{
				DedicatedIP: "192.0.2.30", IsDefault: true}},
		}, []client.Object{node}},
		{"a dedicated IP with kube-vip", kubeVIP, []client.Object{node}},
		{"no node address", k4allv1alpha1.ClusterConfigSpec{
			Ingress: k4allv1alpha1.IngressConfig{Traefik: &k4allv1alpha1.TraefikIngressConfig{IsDefault: true}},
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithObjects(tc.objects...).Build()
			values, err := NewTraefikHook(c, logr.Discard()).PreInstall(context.Background(), "traefik",
				k4allv1alpha1.ComponentSpec{}, tc.config, map[string]interface{}{})
			if err != nil {
				t.Fatal(err)
			}
			expectSchemasTake(t, "traefik", values)
		})
	}
}

// Headlamp's hook adds no values of its own: it merges the plugin lists of
// the release and of componentOverrides.headlamp (MergeOverride).
func TestChartSchemas_HeadlampTakesTheMergedPluginLists(t *testing.T) {
	plugin := func(name string) string {
		return `{"name":"` + name + `","image":"registry.example/` + name + `:1.0.0","command":["sh","-c","cp -R /plugins/. /` +
			name + `/"],"volumeMounts":[{"name":"` + name + `","mountPath":"/` + name + `"}]}`
	}
	volume := func(name string) string { return `{"name":"` + name + `","emptyDir":{"sizeLimit":"16Mi"}}` }
	mount := func(name string) string {
		return `{"name":"` + name + `","mountPath":"/headlamp/plugins/` + name + `","readOnly":true}`
	}
	release := `{"config":{"pluginsDir":"/headlamp/plugins"},"service":{"type":"NodePort","port":4466,"nodePort":32323},` +
		`"initContainers":[` + plugin("k4all-plugin") + `,` + plugin("hangar-plugin") + `,` + plugin("cairn-plugin") + `],` +
		`"volumes":[` + volume("k4all-plugin") + `,` + volume("hangar-plugin") + `,` + volume("cairn-plugin") + `],` +
		`"volumeMounts":[` + mount("k4all-plugin") + `,` + mount("hangar-plugin") + `,` + mount("cairn-plugin") + `]}`
	spec := k4allv1alpha1.ComponentSpec{Values: &apiextensionsv1.JSON{Raw: []byte(release)}}
	override := k4allv1alpha1.ComponentOverride{
		Values: &apiextensionsv1.JSON{Raw: []byte(`{"initContainers":[` + plugin("extra-plugin") + `],` +
			`"volumes":[` + volume("extra-plugin") + `],"volumeMounts":[` + mount("extra-plugin") + `]}`)},
		HelmArgs: []string{"--set replicaCount=1"},
	}

	for name, config := range map[string]k4allv1alpha1.ClusterConfigSpec{
		"virt on":  ciliumConfig(true, false),
		"virt off": ciliumConfig(false, false),
	} {
		t.Run(name, func(t *testing.T) {
			values, err := NewHeadlampHook(nil, logr.Discard()).MergeOverride(spec, config, nil,
				map[string]interface{}{}, override)
			if err != nil {
				t.Fatal(err)
			}
			expectSchemasTake(t, "headlamp", values)
		})
	}
}

// The velero values of every ClusterConfig the hook knows, on the release's
// (testdata/release), pass chart 12.2.5's schema as Helm checks it: on the
// chart's own values with them on top, with an amd64 node (the server's
// nodeSelector with virt) and without. The check is live: a storage
// location without its provider and bucket is refused.
func TestChartSchemas_VeleroTakesTheHooksValues(t *testing.T) {
	spec := veleroRelease(t)
	off := false
	week := &metav1.Duration{Duration: 7 * 24 * time.Hour}
	for name, config := range map[string]k4allv1alpha1.ClusterConfigSpec{
		"the defaults":   veleroOn(false, k4allv1alpha1.VeleroConfig{}),
		"virt":           veleroOn(true, k4allv1alpha1.VeleroConfig{}),
		"no node agent":  veleroOn(false, k4allv1alpha1.VeleroConfig{NodeAgent: &off}),
		"file copy, TTL": veleroOn(true, k4allv1alpha1.VeleroConfig{Defaults: &k4allv1alpha1.VeleroDefaults{VolumeMethod: k4allv1alpha1.VeleroVolumeMethodFileCopy, BackupTTL: week}}),
		"snapshots, TTL": veleroOn(false, k4allv1alpha1.VeleroConfig{Defaults: &k4allv1alpha1.VeleroDefaults{VolumeMethod: k4allv1alpha1.VeleroVolumeMethodSnapshot, BackupTTL: week}}),
	} {
		for _, amd64 := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, amd64 node %v", name, amd64), func(t *testing.T) {
				renderVelero(t, helmVeleroValues(t, spec, hookValuesOn(t, spec, config, amd64)))
			})
		}
	}

	values := helmVeleroValues(t, spec, hookValues(t, spec, veleroOn(false, k4allv1alpha1.VeleroConfig{})))
	values["configuration"].(map[string]interface{})["backupStorageLocation"] = []interface{}{map[string]interface{}{"name": "default"}}
	_, err := chartutil.ToRenderValues(veleroChart(t), values,
		chartutil.ReleaseOptions{Name: VeleroComponent, Namespace: veleroNamespace, IsInstall: true}, chartutil.DefaultCapabilities)
	if err == nil || !strings.Contains(err.Error(), "provider") {
		t.Errorf("a storage location without provider: err = %v, want the schema's refusal", err)
	}
}
