package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	helmengine "helm.sh/helm/v3/pkg/engine"
	kubefake "helm.sh/helm/v3/pkg/kube/fake"
	"helm.sh/helm/v3/pkg/storage"
	"helm.sh/helm/v3/pkg/storage/driver"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// veleroRelease is the velero component of the release (testdata/release,
// as the k4all release carries it).
func veleroRelease(t *testing.T) k4allv1alpha1.ComponentSpec {
	t.Helper()
	return releaseComponent(t, VeleroComponent)
}

func releaseComponent(t *testing.T, name string) k4allv1alpha1.ComponentSpec {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "release", "velero.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := yaml.Unmarshal(data, rm); err != nil {
		t.Fatal(err)
	}
	spec, ok := rm.Spec.Components[name]
	if !ok {
		t.Fatalf("no %s in testdata/release/velero.yaml", name)
	}
	return spec
}

// veleroOn is a ClusterConfig with Velero, virt as given.
func veleroOn(virt bool, velero k4allv1alpha1.VeleroConfig) k4allv1alpha1.ClusterConfigSpec {
	velero.Enabled = true
	return k4allv1alpha1.ClusterConfigSpec{Features: k4allv1alpha1.FeaturesConfig{
		Virt:   k4allv1alpha1.VirtConfig{Enabled: virt},
		Velero: &velero,
	}}
}

// hookValues are the hook's values on a cluster with an amd64 node.
func hookValues(t *testing.T, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) map[string]interface{} {
	t.Helper()
	return hookValuesOn(t, spec, config, true)
}

// hookValuesOn are the hook's values, amd64Node as PreInstall found it.
func hookValuesOn(t *testing.T, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
	amd64Node bool) map[string]interface{} {
	t.Helper()
	values, err := veleroValues(spec, config, amd64Node, map[string]interface{}{})
	if err != nil {
		t.Fatal(err)
	}
	return values
}

// helmVeleroValues are the values Helm gets: the release's with the hook's
// on top, as the engine layers them (maps merge, lists and nulls replace),
// normalized as HelmInstaller hands them over.
func helmVeleroValues(t *testing.T, spec k4allv1alpha1.ComponentSpec, hook map[string]interface{}) map[string]interface{} {
	t.Helper()
	release, err := releaseValues(spec)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(hook)
	if err != nil {
		t.Fatal(err)
	}
	merged, err := engine.ApplyOverride(release, k4allv1alpha1.ComponentOverride{Values: &apiextensionsv1.JSON{Raw: raw}})
	if err != nil {
		t.Fatal(err)
	}
	return engine.NormalizeHelmValues(merged)
}

// veleroChart is chart vmware-tanzu/velero 12.2.5 (its Chart.yaml,
// values.yaml and templates, as published; Apache 2.0, in testdata/charts;
// no CRDs) with its values.schema.json (testdata/upstream), which Helm
// checks the values against before it renders.
func veleroChart(t *testing.T) *chart.Chart {
	t.Helper()
	ch, err := loader.Load(filepath.Join("testdata", "charts", "velero"))
	if err != nil {
		t.Fatal(err)
	}
	ch.Schema = chartSchema(t, "velero", "12.2.5")
	return ch
}

// renderVelero renders the chart with values as Helm would install it in
// namespace velero, and returns the objects by kind/name.
func renderVelero(t *testing.T, values map[string]interface{}) map[string]*unstructured.Unstructured {
	t.Helper()
	ch := veleroChart(t)
	render, err := chartutil.ToRenderValues(ch, values,
		chartutil.ReleaseOptions{Name: VeleroComponent, Namespace: veleroNamespace, IsInstall: true},
		chartutil.DefaultCapabilities)
	if err != nil {
		t.Fatalf("the chart refuses the values: %v", err)
	}
	out, err := helmengine.Render(ch, render)
	if err != nil {
		t.Fatalf("render the chart: %v", err)
	}
	objects := map[string]*unstructured.Unstructured{}
	for file, content := range out {
		if strings.HasSuffix(file, ".yaml") {
			addObjects(t, objects, file, content)
		}
	}
	return objects
}

// addObjects adds the objects of content, YAML documents, to objects by
// kind/name.
func addObjects(t *testing.T, objects map[string]*unstructured.Unstructured, file, content string) {
	t.Helper()
	for _, doc := range strings.Split(content, "\n---") {
		obj := map[string]interface{}{}
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			t.Fatalf("%s: %v\n%s", file, err, doc)
		}
		if len(obj) == 0 {
			continue
		}
		u := &unstructured.Unstructured{Object: obj}
		objects[u.GetKind()+"/"+u.GetName()] = u
	}
}

// containerOf is the first container of a rendered Deployment or DaemonSet.
func containerOf(t *testing.T, obj *unstructured.Unstructured) map[string]interface{} {
	t.Helper()
	containers, _, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "containers")
	if len(containers) == 0 {
		t.Fatalf("%s %s has no container", obj.GetKind(), obj.GetName())
	}
	return containers[0].(map[string]interface{})
}

func argsOf(t *testing.T, obj *unstructured.Unstructured) []string {
	t.Helper()
	args, _, _ := unstructured.NestedStringSlice(containerOf(t, obj), "args")
	return args
}

func initContainerNames(obj *unstructured.Unstructured) []string {
	inits, _, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "initContainers")
	names := make([]string, 0, len(inits))
	for _, c := range inits {
		names = append(names, entryName(c))
	}
	return names
}

// expectFlagOnce checks that args hold arg, and no other value of its flag.
func expectFlagOnce(t *testing.T, what string, args []string, arg string) {
	t.Helper()
	var found []string
	for _, a := range args {
		if flagName(a) == flagName(arg) {
			found = append(found, a)
		}
	}
	if len(found) != 1 || found[0] != arg {
		t.Errorf("%s: %s given as %v, want once as %s (args %v)", what, flagName(arg), found, arg, args)
	}
}

func expectNoFlag(t *testing.T, what string, args []string, flag string) {
	t.Helper()
	for _, a := range args {
		if flagName(a) == flag {
			t.Errorf("%s: %s given (%s), want none", what, flag, a)
		}
	}
}

// With Velero on and nothing else said, the chart renders a server that
// moves snapshot data by default and reads k4all's ConfigMaps, a privileged
// node agent that reads its own, the S3 plugin only (virt is off), and no
// storage location, snapshot location, schedule, credentials Secret or
// ConfigMap of its own: Cellar makes those, and k4all seeds the ConfigMaps.
func TestVeleroHook_TheChartRendersTheDefaults(t *testing.T) {
	spec := veleroRelease(t)
	objects := renderVelero(t, helmVeleroValues(t, spec, hookValues(t, spec, veleroOn(false, k4allv1alpha1.VeleroConfig{}))))

	server, ok := objects["Deployment/"+VeleroServerDeployment]
	if !ok {
		t.Fatalf("no Deployment %s rendered", VeleroServerDeployment)
	}
	args := argsOf(t, server)
	for _, f := range veleroServerFlags {
		expectFlagOnce(t, "server", args, f)
	}
	expectFlagOnce(t, "server", args, "--default-snapshot-move-data=true")
	expectFlagOnce(t, "server", args, "--features=EnableCSI")
	expectFlagOnce(t, "server", args, "--uploader-type=kopia")
	expectNoFlag(t, "server", args, "--default-volumes-to-fs-backup")
	expectNoFlag(t, "server", args, "--default-backup-ttl")
	if got := initContainerNames(server); !slices.Equal(got, []string{"velero-plugin-for-aws"}) {
		t.Errorf("server initContainers %v, want the S3 plugin only without virt", got)
	}
	if image, _ := containerOf(t, server)["image"].(string); image != "velero/velero:v1.19.0" {
		t.Errorf("server image %q", image)
	}

	agent, ok := objects["DaemonSet/"+VeleroNodeAgentDaemonSet]
	if !ok {
		t.Fatalf("no DaemonSet %s rendered", VeleroNodeAgentDaemonSet)
	}
	agentArgs := argsOf(t, agent)
	for _, f := range veleroNodeAgentFlags {
		expectFlagOnce(t, "node agent", agentArgs, f)
	}
	if privileged, _, _ := unstructured.NestedBool(containerOf(t, agent), "securityContext", "privileged"); !privileged {
		t.Errorf("node agent securityContext %v, want privileged", containerOf(t, agent)["securityContext"])
	}

	for key, obj := range objects {
		switch obj.GetKind() {
		case "BackupStorageLocation", "VolumeSnapshotLocation", "Schedule", "Secret", "ConfigMap":
			t.Errorf("rendered %s: Cellar's (or k4all's seed), not the chart's", key)
		}
	}
}

// What spec.features.velero says reaches the chart: no node agent, the
// file copy or snapshot-only default, a backup lifetime; the KubeVirt plugin
// with virt.
func TestVeleroHook_TheChartRendersTheClusterConfig(t *testing.T) {
	spec := veleroRelease(t)
	off := false
	for _, tc := range []struct {
		name        string
		config      k4allv1alpha1.ClusterConfigSpec
		agent       bool
		inits       []string
		want, never []string
	}{
		{
			name:   "virt on: the KubeVirt plugin",
			config: veleroOn(true, k4allv1alpha1.VeleroConfig{}),
			agent:  true,
			inits:  []string{"velero-plugin-for-aws", kubevirtVeleroPlugin},
			want:   []string{"--default-snapshot-move-data=true"},
			never:  []string{"--default-volumes-to-fs-backup", "--default-backup-ttl"},
		},
		{
			name: "file copy, a week",
			config: veleroOn(false, k4allv1alpha1.VeleroConfig{Defaults: &k4allv1alpha1.VeleroDefaults{
				VolumeMethod: k4allv1alpha1.VeleroVolumeMethodFileCopy,
				BackupTTL:    &metav1.Duration{Duration: 7 * 24 * time.Hour},
			}}),
			agent: true,
			inits: []string{"velero-plugin-for-aws"},
			want:  []string{"--default-volumes-to-fs-backup", "--default-backup-ttl=168h0m0s"},
			never: []string{"--default-snapshot-move-data"},
		},
		{
			name:   "no node agent: snapshots only",
			config: veleroOn(false, k4allv1alpha1.VeleroConfig{NodeAgent: &off}),
			agent:  false,
			inits:  []string{"velero-plugin-for-aws"},
			never:  []string{"--default-snapshot-move-data", "--default-volumes-to-fs-backup", "--default-backup-ttl"},
		},
		{
			name: "snapshots only, with the node agent",
			config: veleroOn(false, k4allv1alpha1.VeleroConfig{Defaults: &k4allv1alpha1.VeleroDefaults{
				VolumeMethod: k4allv1alpha1.VeleroVolumeMethodSnapshot}}),
			agent: true,
			inits: []string{"velero-plugin-for-aws"},
			never: []string{"--default-snapshot-move-data", "--default-volumes-to-fs-backup"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := renderVelero(t, helmVeleroValues(t, spec, hookValues(t, spec, tc.config)))
			server := objects["Deployment/"+VeleroServerDeployment]
			args := argsOf(t, server)
			for _, f := range tc.want {
				expectFlagOnce(t, "server", args, f)
			}
			for _, f := range tc.never {
				expectNoFlag(t, "server", args, f)
			}
			for _, f := range veleroServerFlags {
				expectFlagOnce(t, "server", args, f)
			}
			if got := initContainerNames(server); !slices.Equal(got, tc.inits) {
				t.Errorf("initContainers %v, want %v", got, tc.inits)
			}
			if _, got := objects["DaemonSet/"+VeleroNodeAgentDaemonSet]; got != tc.agent {
				t.Errorf("node agent rendered %v, want %v", got, tc.agent)
			}
		})
	}
}

// The release's own extraArgs stay; a flag the hook sets takes the place of
// the release's value of it. The release's repository maintenance settings
// do not bring back the chart's ConfigMap.
func TestVeleroHook_KeepsTheReleaseArguments(t *testing.T) {
	spec := veleroRelease(t)
	release, err := releaseValues(spec)
	if err != nil {
		t.Fatal(err)
	}
	conf := release["configuration"].(map[string]interface{})
	conf["extraArgs"] = []interface{}{"--log-level=debug", "--backup-repository-configmap=other"}
	conf["repositoryMaintenanceJob"] = map[string]interface{}{"repositoryConfigData": map[string]interface{}{
		"global":       map[string]interface{}{"keepLatestMaintenanceJobs": 1},
		"repositories": map[string]interface{}{"ns-default-kopia": map[string]interface{}{"keepLatestMaintenanceJobs": 2}},
	}}
	release["nodeAgent"].(map[string]interface{})["extraArgs"] = []interface{}{"--node-agent-configmap=other", "--log-format=json"}
	raw, err := json.Marshal(release)
	if err != nil {
		t.Fatal(err)
	}
	spec.Values = &apiextensionsv1.JSON{Raw: raw}

	objects := renderVelero(t, helmVeleroValues(t, spec, hookValues(t, spec, veleroOn(false, k4allv1alpha1.VeleroConfig{}))))
	args := argsOf(t, objects["Deployment/"+VeleroServerDeployment])
	expectFlagOnce(t, "server", args, "--log-level=debug")
	for _, f := range veleroServerFlags {
		expectFlagOnce(t, "server", args, f)
	}
	agentArgs := argsOf(t, objects["DaemonSet/"+VeleroNodeAgentDaemonSet])
	expectFlagOnce(t, "node agent", agentArgs, "--log-format=json")
	for _, f := range veleroNodeAgentFlags {
		expectFlagOnce(t, "node agent", agentArgs, f)
	}
	if cm, ok := objects["ConfigMap/"+VeleroRepoMaintenanceConfigMap]; ok {
		t.Errorf("the chart renders its own %s: %v", VeleroRepoMaintenanceConfigMap, cm.Object["data"])
	}
}

// Without the hook, chart 12.2.5 renders its own velero-repo-maintenance
// ConfigMap and flag: the release must not, or Helm would own the
// ConfigMap k4all seeds and put back what Cellar changes.
func TestVeleroHook_TheChartAloneRendersItsRepoMaintenanceConfigMap(t *testing.T) {
	spec := veleroRelease(t)
	release, err := releaseValues(spec)
	if err != nil {
		t.Fatal(err)
	}
	objects := renderVelero(t, engine.NormalizeHelmValues(release))
	if _, ok := objects["ConfigMap/"+VeleroRepoMaintenanceConfigMap]; !ok {
		t.Fatal("the chart no longer renders velero-repo-maintenance by default: the hook's nulls may be useless")
	}
}

// The seeds are what Velero v1.19.0 reads, in its own types' JSON: the node
// agent's and the global policies' one key, every repository value JSON.
func TestVeleroHook_SeedsAreWhatVeleroReads(t *testing.T) {
	for _, s := range veleroSeeds {
		if s.key == "" || strings.TrimSpace(s.value) == "" {
			t.Errorf("%s: empty seed (Velero refuses a ConfigMap without data)", s.name)
		}
		switch s.name {
		case VeleroNodeAgentConfigMap:
			var cfg struct {
				PrivilegedFsBackup bool `json:"privilegedFsBackup"`
				BackupPVC          map[string]struct {
					StorageClass    string `json:"storageClass"`
					ReadOnly        bool   `json:"readOnly"`
					SPCNoRelabeling bool   `json:"spcNoRelabeling"`
				} `json:"backupPVC"`
			}
			if err := json.Unmarshal([]byte(s.value), &cfg); err != nil || !cfg.PrivilegedFsBackup {
				t.Errorf("%s: %q decodes to %+v (%v), want privilegedFsBackup", s.name, s.value, cfg, err)
			}
			// CephFS only: a read-only backup volume, without relabeling (spc_t), and
			// the volume's own class (no storageClass).
			pvc, ok := cfg.BackupPVC[cephFSStorageClassName]
			if len(cfg.BackupPVC) != 1 || !ok || !pvc.ReadOnly || !pvc.SPCNoRelabeling || pvc.StorageClass != "" {
				t.Errorf("%s: backupPVC = %+v, want only %s with readOnly and spcNoRelabeling", s.name, cfg.BackupPVC, cephFSStorageClassName)
			}
		case VeleroRepoMaintenanceConfigMap:
			var cfg struct {
				KeepLatestMaintenanceJobs *int `json:"keepLatestMaintenanceJobs"`
			}
			if err := json.Unmarshal([]byte(s.value), &cfg); err != nil || s.key != "global" ||
				cfg.KeepLatestMaintenanceJobs == nil || *cfg.KeepLatestMaintenanceJobs != 3 {
				t.Errorf("%s: %s=%q, want global with keepLatestMaintenanceJobs 3 (%v)", s.name, s.key, s.value, err)
			}
		case VeleroBackupRepositoryConfigMap:
			var cfg map[string]interface{}
			if err := json.Unmarshal([]byte(s.value), &cfg); err != nil || s.key != "kopia" {
				t.Errorf("%s: %s=%q, want kopia with a JSON object (%v)", s.name, s.key, s.value, err)
			}
		case VeleroGlobalVolumePoliciesConfigMap:
			var cfg struct {
				Version        string        `json:"version"`
				VolumePolicies []interface{} `json:"volumePolicies"`
			}
			if err := yaml.UnmarshalStrict([]byte(s.value), &cfg); err != nil || cfg.Version != "v1" {
				t.Errorf("%s: %q decodes to %+v (%v), want version v1", s.name, s.value, cfg, err)
			}
		default:
			t.Errorf("seed %s: no check for it", s.name)
		}
	}
}

// PreInstall makes the namespace, PodSecurity privileged, and the
// ConfigMaps before Helm runs, and puts the labels on a namespace there
// without them, keeping its other labels.
func TestVeleroHook_PreInstallPreparesTheNamespace(t *testing.T) {
	ctx := context.Background()
	spec := veleroRelease(t)
	for name, objects := range map[string][]client.Object{
		"no namespace": nil,
		"a namespace without labels": {&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: veleroNamespace, Labels: map[string]string{"team": "backup"}}}},
	} {
		t.Run(name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithObjects(objects...).Build()
			h := NewVeleroHook(c, logr.Discard())
			if _, err := h.PreInstall(ctx, VeleroComponent, spec, veleroOn(false, k4allv1alpha1.VeleroConfig{}), nil); err != nil {
				t.Fatal(err)
			}
			ns := &corev1.Namespace{}
			if err := c.Get(ctx, client.ObjectKey{Name: veleroNamespace}, ns); err != nil {
				t.Fatal(err)
			}
			for k, v := range podSecurityLabels {
				if ns.Labels[k] != v {
					t.Errorf("namespace label %s=%q, want %q", k, ns.Labels[k], v)
				}
			}
			if len(objects) > 0 && ns.Labels["team"] != "backup" {
				t.Errorf("namespace labels %v: the admin's team label is gone", ns.Labels)
			}
			for _, s := range veleroSeeds {
				cm := &corev1.ConfigMap{}
				if err := c.Get(ctx, client.ObjectKey{Namespace: veleroNamespace, Name: s.name}, cm); err != nil {
					t.Errorf("ConfigMap %s: %v", s.name, err)
					continue
				}
				if len(cm.Data) != 1 || cm.Data[s.key] != s.value {
					t.Errorf("ConfigMap %s data %v, want %s=%q", s.name, cm.Data, s.key, s.value)
				}
			}
		})
	}
}

// A seeded ConfigMap is Cellar's: Sync never changes one there, and makes
// one that was deleted again, since Velero does not start without it.
func TestVeleroHook_SeedsAreCreatedWhenMissingOnly(t *testing.T) {
	ctx := context.Background()
	spec := veleroRelease(t)
	cellars := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: veleroNamespace, Name: VeleroNodeAgentConfigMap},
		Data:       map[string]string{"config.json": `{"loadConcurrency":{"globalConfig":2}}`},
	}
	c := fake.NewClientBuilder().WithObjects(cellars).Build()
	h := NewVeleroHook(c, logr.Discard())
	if _, err := h.Sync(ctx, spec, veleroOn(false, k4allv1alpha1.VeleroConfig{})); err != nil {
		t.Fatal(err)
	}
	got := &corev1.ConfigMap{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(cellars), got); err != nil {
		t.Fatal(err)
	}
	if len(got.Data) != 1 || got.Data["config.json"] != cellars.Data["config.json"] {
		t.Errorf("Cellar's node agent ConfigMap changed to %v", got.Data)
	}

	repo := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: veleroNamespace, Name: VeleroRepoMaintenanceConfigMap}}
	if err := c.Delete(ctx, repo); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Sync(ctx, spec, veleroOn(false, k4allv1alpha1.VeleroConfig{})); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKeyFromObject(repo), repo); err != nil {
		t.Errorf("deleted %s not made again: %v", VeleroRepoMaintenanceConfigMap, err)
	}
}

// veleroCRDs are the Velero v1.19.0 CRDs the uninstall guard and VeleroReady
// read (config/crd at the tag, as published).
var veleroCRDs = []string{
	filepath.Join("testdata", "crds", "velero.io_backups.yaml"),
	filepath.Join("testdata", "crds", "velero.io_restores.yaml"),
	filepath.Join("testdata", "crds", "velero.io_datauploads.yaml"),
	filepath.Join("testdata", "crds", "velero.io_datadownloads.yaml"),
	filepath.Join("testdata", "crds", "velero.io_podvolumebackups.yaml"),
	filepath.Join("testdata", "crds", "velero.io_podvolumerestores.yaml"),
	filepath.Join("testdata", "crds", "velero.io_backupstoragelocations.yaml"),
}

// withVeleroCRDs installs Velero's CRDs for the test, and removes them when
// it ends, waiting until they are gone; it returns a client made after the
// install, which maps their kinds.
func withVeleroCRDs(t *testing.T) client.Client {
	t.Helper()
	_, cfg := envtestClient(t)
	opts := envtest.CRDInstallOptions{Paths: veleroCRDs, ErrorIfPathMissing: true}
	crds, err := envtest.InstallCRDs(cfg, opts)
	if err != nil {
		t.Fatalf("install Velero's CRDs: %v", err)
	}
	c, _ := envtestClient(t)
	t.Cleanup(func() {
		if err := envtest.UninstallCRDs(cfg, opts); err != nil {
			t.Errorf("uninstall Velero's CRDs: %v", err)
		}
		ctx := context.Background()
		for _, crd := range crds {
			u := newObject("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", crd.GetName())
			err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, time.Minute, true,
				func(ctx context.Context) (bool, error) {
					return apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(u), u)), nil
				})
			if err != nil {
				t.Errorf("CRD %s still there: %v", crd.GetName(), err)
			}
		}
	})
	return c
}

// veleroObject is a Velero object of kind in ns, in phase ("" for none).
func veleroObject(apiVersion, kind, ns, name, phase string, spec map[string]interface{}) *unstructured.Unstructured {
	u := newObject(apiVersion, kind, ns, name)
	if spec == nil {
		spec = map[string]interface{}{}
	}
	u.Object["spec"] = spec
	if phase != "" {
		u.Object["status"] = map[string]interface{}{"phase": phase}
	}
	return u
}

func setPhase(t *testing.T, c client.Client, u *unstructured.Unstructured, phase string) {
	t.Helper()
	live := u.DeepCopy()
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(u), live); err != nil {
		t.Fatal(err)
	}
	live.Object["status"] = map[string]interface{}{"phase": phase}
	if err := c.Update(context.Background(), live); err != nil {
		t.Fatal(err)
	}
}

// The uninstall of velero waits while Velero works: a Backup or a Restore
// not in a final phase, or a data mover or file copy that runs, in the
// component's namespace; it is let through once they end. Velero ignores
// the objects of every other namespace: a Backup made there by mistake
// stays New forever, and holds nothing. Without Velero's CRDs nothing holds
// it.
func TestVeleroHook_GuardsTheUninstallWhileVeleroWorks(t *testing.T) {
	ctx := context.Background()
	plain, _ := envtestClient(t)
	if reason, err := NewVeleroHook(plain, logr.Discard()).UninstallBlocked(ctx, VeleroComponent); err != nil || reason != "" {
		t.Fatalf("without Velero's CRDs: refused (%q, %v), want it let through", reason, err)
	}

	c := withVeleroCRDs(t)
	h := NewVeleroHook(c, logr.Discard())
	ns, elsewhere := envtestNamespace("velero"), envtestNamespace("app")
	for _, name := range []string{ns, elsewhere} {
		if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
			t.Fatal(err)
		}
	}
	spec := k4allv1alpha1.ComponentSpec{Namespace: ns}
	done := []*unstructured.Unstructured{
		veleroObject(veleroAPIVersion, "Backup", ns, "done", "Completed", nil),
		veleroObject(veleroAPIVersion, "Backup", ns, "partly", "PartiallyFailed", nil),
		veleroObject(veleroAPIVersion, "Backup", ns, "invalid", "FailedValidation", nil),
		veleroObject(veleroAPIVersion, "Restore", ns, "restored", "Completed", nil),
		veleroObject(veleroAPIVersion, "Backup", elsewhere, "stray", "", nil),
		veleroObject(veleroAPIVersion, "Restore", elsewhere, "stray", "InProgress", nil),
	}
	for _, u := range done {
		if err := c.Create(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	if reason, err := h.UninstallBlockedFor(ctx, VeleroComponent, spec); err != nil || reason != "" {
		t.Fatalf("only finished backups and restores, and strays in %s: refused (%q, %v), want it let through",
			elsewhere, reason, err)
	}

	nightly := veleroObject(veleroAPIVersion, "Backup", ns, "nightly", "InProgress", nil)
	queued := veleroObject(veleroAPIVersion, "Restore", ns, "queued", "", nil)
	upload := veleroObject(veleroV2Alpha1Version, "DataUpload", ns, "nightly-x7k2p", "Accepted", map[string]interface{}{
		"backupStorageLocation": "default", "operationTimeout": "10m", "snapshotType": "CSI",
		"sourceNamespace": "app", "sourcePVC": "data",
	})
	for _, u := range []*unstructured.Unstructured{nightly, queued, upload} {
		if err := c.Create(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	reason, err := h.UninstallBlockedFor(ctx, VeleroComponent, spec)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Backup " + ns + "/nightly (InProgress)",
		"Restore " + ns + "/queued (New)",
		"DataUpload " + ns + "/nightly-x7k2p (Accepted)",
		"1 Backup, 1 DataUpload, 1 Restore",
		"uninstalling velero now would leave it half done",
		"pause the schedules in Cellar",
	} {
		if !strings.Contains(reason, want) {
			t.Errorf("refusal %q\nlacks %q", reason, want)
		}
	}
	for _, name := range []string{"done", "partly", "invalid", "restored", "stray"} {
		if strings.Contains(reason, "/"+name+" ") {
			t.Errorf("refusal %q names the finished or stray %s", reason, name)
		}
	}
	if strings.Contains(reason, "Deleting") {
		t.Errorf("refusal %q speaks of a deletion, none runs", reason)
	}

	setPhase(t, c, nightly, "Completed")
	setPhase(t, c, queued, "Failed")
	setPhase(t, c, upload, "Canceled")
	if reason, err := h.UninstallBlockedFor(ctx, VeleroComponent, spec); err != nil || reason != "" {
		t.Errorf("everything finished: refused (%q, %v), want it let through", reason, err)
	}
}

// Every kind the guard checks blocks while not final: file copies and
// data movers of backups and restores, a backup being deleted, and a phase
// a later Velero may add. The refusal names five and counts the rest.
func TestVeleroHook_GuardNamesWhatRuns(t *testing.T) {
	objs := make([]client.Object, 0, 8)
	for i, o := range []struct{ apiVersion, kind, phase string }{
		{veleroAPIVersion, "Backup", "Deleting"},
		{veleroAPIVersion, "Backup", "WaitingForPluginOperations"},
		{veleroAPIVersion, "Backup", "SomethingNew"},
		{veleroAPIVersion, "PodVolumeBackup", "InProgress"},
		{veleroAPIVersion, "PodVolumeRestore", "Prepared"},
		{veleroV2Alpha1Version, "DataDownload", "Canceling"},
		{veleroV2Alpha1Version, "DataUpload", "Completed"},
		{veleroAPIVersion, "Restore", "PartiallyFailed"},
	} {
		objs = append(objs, veleroObject(o.apiVersion, o.kind, veleroNamespace, "w"+string(rune('a'+i)), o.phase, nil))
	}
	c := fake.NewClientBuilder().WithObjects(objs...).Build()
	reason, err := NewVeleroHook(c, logr.Discard()).UninstallBlocked(context.Background(), VeleroComponent)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"3 Backups, 1 DataDownload, 1 PodVolumeBackup, 1 PodVolumeRestore",
		"Backup velero/wa (Deleting)",
		"Backup velero/wc (SomethingNew)",
		"1 more",
		// how to unblock the Backup that stays Deleting
		"Backup velero/wa is Deleting: Velero deletes the data in the storage location, then the Backup. " +
			"If it stays Deleting, Velero could not: read status.errors of the DeleteBackupRequest whose " +
			"spec.backupName is wa (kubectl -n velero get deletebackuprequests -o yaml), fix the cause " +
			"and delete the backup again in Cellar; if Velero cannot finish it, delete the Backup object " +
			"(kubectl -n velero delete backup wa)",
	} {
		if !strings.Contains(reason, want) {
			t.Errorf("refusal %q\nlacks %q", reason, want)
		}
	}
	for _, finished := range []string{"velero/wg", "velero/wh"} {
		if strings.Contains(reason, finished) {
			t.Errorf("refusal %q names the finished %s", reason, finished)
		}
	}
}

// Backups that stay Deleting are named in the way out, even when the list
// of what runs counts them among "more"; the commands then take <name>.
func TestVeleroHook_GuardNamesEveryDeletingBackup(t *testing.T) {
	objs := make([]client.Object, 0, 7)
	for i := range 5 {
		objs = append(objs, veleroObject(veleroAPIVersion, "Restore", veleroNamespace, "r"+string(rune('a'+i)), "InProgress", nil))
	}
	objs = append(objs,
		veleroObject(veleroAPIVersion, "Backup", veleroNamespace, "old-1", "Deleting", nil),
		veleroObject(veleroAPIVersion, "Backup", veleroNamespace, "old-2", "Deleting", nil))
	c := fake.NewClientBuilder().WithObjects(objs...).Build()
	reason, err := NewVeleroHook(c, logr.Discard()).UninstallBlocked(context.Background(), VeleroComponent)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"2 more",
		"Backups velero/old-1, velero/old-2 are Deleting",
		"spec.backupName is <name>",
		"kubectl -n velero delete backup <name>",
	} {
		if !strings.Contains(reason, want) {
			t.Errorf("refusal %q\nlacks %q", reason, want)
		}
	}
}

// On a real API server the seeded ConfigMaps carry the seed manager alone,
// which Cellar reads as "made by k4all, now yours" (not k4all-operator,
// whose fields the consoles show read-only); the namespace's PodSecurity
// labels are k4all-operator's.
func TestVeleroHook_SeedsAreTheSeedManagers(t *testing.T) {
	c, _ := envtestClient(t)
	ctx := context.Background()
	spec := veleroRelease(t)
	spec.Namespace = envtestNamespace("velero")
	h := NewVeleroHook(c, logr.Discard())
	if _, err := h.PreInstall(ctx, VeleroComponent, spec, veleroOn(false, k4allv1alpha1.VeleroConfig{}), nil); err != nil {
		t.Fatal(err)
	}
	for _, s := range veleroSeeds {
		isSeed(t, getObject(t, c, "v1", "ConfigMap", spec.Namespace, s.name))
	}
	ns := getObject(t, c, "v1", "Namespace", "", spec.Namespace)
	if got := managers(ns); !slices.Contains(got, ownedFieldManager) {
		t.Errorf("namespace managers %v, want %s for its PodSecurity labels", got, ownedFieldManager)
	}
}

// archNode is a Node labelled kubernetes.io/arch=arch, unlabelled when
// arch is "".
func archNode(name, arch string) *corev1.Node {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if arch != "" {
		node.Labels = map[string]string{corev1.LabelArchStable: arch}
	}
	return node
}

// Every node counts, Ready or not, schedulable or not. When the hook
// cannot tell (no node, or no amd64 node and one without the arch label),
// it fails instead of saying no: a wrong no drops the KubeVirt plugin on a
// cluster that can run it.
func TestAMD64NodeIn(t *testing.T) {
	cordoned := archNode("x1", "amd64")
	cordoned.Spec.Unschedulable = true
	cordoned.Spec.Taints = []corev1.Taint{{Key: "dedicated", Value: "db", Effect: corev1.TaintEffectNoSchedule}}
	cordoned.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}
	for _, tc := range []struct {
		name  string
		nodes []*corev1.Node
		want  bool
		err   string
	}{
		{name: "amd64 only", nodes: []*corev1.Node{archNode("x1", "amd64"), archNode("x2", "amd64")}, want: true},
		{name: "mixed", nodes: []*corev1.Node{archNode("a1", "arm64"), archNode("x1", "amd64")}, want: true},
		{name: "arm64 only", nodes: []*corev1.Node{archNode("a1", "arm64"), archNode("a2", "arm64")}},
		{name: "no node", err: "the cluster has no node"},
		{
			name:  "unlabelled, no amd64",
			nodes: []*corev1.Node{archNode("a1", "arm64"), archNode("u2", ""), archNode("u1", "")},
			err:   "no node is labelled kubernetes.io/arch=amd64, and 2 nodes without that label (u1, u2)",
		},
		{name: "unlabelled only", nodes: []*corev1.Node{archNode("u1", "")}, err: "1 node without that label (u1)"},
		{name: "unlabelled and amd64", nodes: []*corev1.Node{archNode("u1", ""), archNode("x1", "amd64")}, want: true},
		{name: "the amd64 node cordoned, tainted, NotReady", nodes: []*corev1.Node{archNode("a1", "arm64"), cordoned}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nodes := make([]corev1.Node, 0, len(tc.nodes))
			for _, n := range tc.nodes {
				nodes = append(nodes, *n)
			}
			got, err := amd64NodeIn(nodes)
			switch {
			case tc.err != "":
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Errorf("err = %v, want one with %q", err, tc.err)
				}
			case err != nil:
				t.Errorf("err = %v", err)
			case got != tc.want:
				t.Errorf("amd64 node %v, want %v", got, tc.want)
			}
		})
	}
}

// veleroApplied is what an apply of velero renders on a cluster with c's
// objects: PreInstall, then MergeOverride with override, as the
// reconciler's componentValues runs them, on the release's values, through
// the chart. log gets the hook's log.
func veleroApplied(t *testing.T, c client.Client, log logr.Logger, config k4allv1alpha1.ClusterConfigSpec,
	override k4allv1alpha1.ComponentOverride) (map[string]*unstructured.Unstructured, error) {
	t.Helper()
	values, err := veleroAppliedValues(t, c, log, config, override)
	if err != nil {
		return nil, err
	}
	return renderVelero(t, helmVeleroValues(t, veleroRelease(t), values)), nil
}

func veleroAppliedValues(t *testing.T, c client.Client, log logr.Logger, config k4allv1alpha1.ClusterConfigSpec,
	override k4allv1alpha1.ComponentOverride) (map[string]interface{}, error) {
	t.Helper()
	spec := veleroRelease(t)
	h := NewVeleroHook(c, log)
	values, err := h.PreInstall(context.Background(), VeleroComponent, spec, config, map[string]interface{}{})
	if err != nil {
		return nil, err
	}
	return h.MergeOverride(spec, config, nil, values, override)
}

// nodeSelectorOf is the pod nodeSelector of a rendered Deployment,
// DaemonSet or Job; nil when it has none.
func nodeSelectorOf(t *testing.T, obj *unstructured.Unstructured) map[string]string {
	t.Helper()
	if obj == nil {
		t.Fatal("no such object rendered")
	}
	selector, _, err := unstructured.NestedStringMap(obj.Object, "spec", "template", "spec", "nodeSelector")
	if err != nil {
		t.Fatalf("%s %s: %v", obj.GetKind(), obj.GetName(), err)
	}
	return selector
}

// veleroUpgradeCRDsJob is chart 12.2.5's CRD upgrade Job, a pre-install
// and pre-upgrade Helm hook: it takes the server's nodeSelector.
const veleroUpgradeCRDsJob = "Job/velero-upgrade-crds"

// expectScheduling checks where the rendered pods may run: the server and
// the CRD upgrade Job on server (nil: anywhere), the node agent on every
// node.
func expectScheduling(t *testing.T, objects map[string]*unstructured.Unstructured, server map[string]string) {
	t.Helper()
	if got := nodeSelectorOf(t, objects["Deployment/"+VeleroServerDeployment]); !reflect.DeepEqual(got, server) {
		t.Errorf("server nodeSelector %v, want %v", got, server)
	}
	if got := nodeSelectorOf(t, objects[veleroUpgradeCRDsJob]); !reflect.DeepEqual(got, server) {
		t.Errorf("CRD upgrade Job nodeSelector %v, want the server's %v", got, server)
	}
	if got := nodeSelectorOf(t, objects["DaemonSet/"+VeleroNodeAgentDaemonSet]); got != nil {
		t.Errorf("node agent nodeSelector %v, want none: it runs on every node", got)
	}
}

var amd64Only = map[string]string{corev1.LabelArchStable: "amd64"}

// kubevirt-velero-plugin v0.9.1 is an amd64 image only. With virt on, the
// server loads it and runs on amd64 when the cluster has an amd64 node; it
// goes without, as with virt off, when no node is amd64 (said at info
// level). The node agent runs everywhere. Without virt the nodes are not
// read.
func TestVeleroHook_TheServerFollowsTheNodes(t *testing.T) {
	withPlugin := []string{"velero-plugin-for-aws", kubevirtVeleroPlugin}
	withoutPlugin := []string{"velero-plugin-for-aws"}
	for _, tc := range []struct {
		name     string
		virt     bool
		nodes    []client.Object
		inits    []string
		selector map[string]string
		logged   bool
	}{
		{name: "virt off, no node read", inits: withoutPlugin},
		{name: "virt off, amd64", nodes: []client.Object{archNode("x1", "amd64")}, inits: withoutPlugin},
		{
			name: "virt on, amd64 only", virt: true, nodes: []client.Object{archNode("x1", "amd64"), archNode("x2", "amd64")},
			inits: withPlugin, selector: amd64Only,
		},
		{
			name: "virt on, mixed", virt: true, nodes: []client.Object{archNode("a1", "arm64"), archNode("x1", "amd64")},
			inits: withPlugin, selector: amd64Only,
		},
		{
			name: "virt on, arm64 only", virt: true, nodes: []client.Object{archNode("a1", "arm64"), archNode("a2", "arm64")},
			inits: withoutPlugin, logged: true,
		},
		{
			name: "virt on, unlabelled and amd64", virt: true, nodes: []client.Object{archNode("u1", ""), archNode("x1", "amd64")},
			inits: withPlugin, selector: amd64Only,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log, lines := logLines()
			c := fake.NewClientBuilder().WithObjects(tc.nodes...).Build()
			objects, err := veleroApplied(t, c, log, veleroOn(tc.virt, k4allv1alpha1.VeleroConfig{}),
				k4allv1alpha1.ComponentOverride{})
			if err != nil {
				t.Fatal(err)
			}
			if got := initContainerNames(objects["Deployment/"+VeleroServerDeployment]); !slices.Equal(got, tc.inits) {
				t.Errorf("server initContainers %v, want %v", got, tc.inits)
			}
			expectScheduling(t, objects, tc.selector)
			logged := slices.ContainsFunc(*lines, func(l string) bool { return strings.Contains(l, "no amd64 node") })
			if logged != tc.logged {
				t.Errorf("logged the plugin's drop %v, want %v: %v", logged, tc.logged, *lines)
			}
		})
	}
}

// With virt on, PreInstall fails when it cannot tell whether an amd64 node
// is there, before it writes anything: the reconcile tries again. It never
// takes "cannot tell" for "no amd64 node", which would drop the plugin.
func TestVeleroHook_PreInstallFailsWhenItCannotTellTheNodes(t *testing.T) {
	listFails := interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList,
		opts ...client.ListOption) error {
		if _, ok := list.(*corev1.NodeList); ok {
			return errors.New("the API server is away")
		}
		return c.List(ctx, list, opts...)
	}}
	for _, tc := range []struct {
		name  string
		nodes []client.Object
		funcs *interceptor.Funcs
		err   string
	}{
		{name: "no node", err: "the cluster has no node"},
		{
			name: "the list fails", nodes: []client.Object{archNode("x1", "amd64")}, funcs: &listFails,
			err: "list the nodes, to tell whether kubevirt-velero-plugin (amd64 only) can run: the API server is away",
		},
		{
			name: "unlabelled, no amd64", nodes: []client.Object{archNode("a1", "arm64"), archNode("u1", "")},
			err: "and 1 node without that label (u1): cannot tell whether kubevirt-velero-plugin can run",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithObjects(tc.nodes...)
			if tc.funcs != nil {
				builder = builder.WithInterceptorFuncs(*tc.funcs)
			}
			c := builder.Build()
			values, err := veleroAppliedValues(t, c, logr.Discard(), veleroOn(true, k4allv1alpha1.VeleroConfig{}),
				k4allv1alpha1.ComponentOverride{})
			if err == nil || !strings.Contains(err.Error(), tc.err) {
				t.Fatalf("err = %v, want one with %q (values %v)", err, tc.err, values)
			}
			if err := c.Get(context.Background(), client.ObjectKey{Name: veleroNamespace}, &corev1.Namespace{}); !apierrors.IsNotFound(err) {
				t.Errorf("namespace %s: %v, want none made before the nodes are read", veleroNamespace, err)
			}
		})
	}
}

// A mixed cluster that turns arm64-only: the next apply's values have no
// amd64 selector and no KubeVirt plugin, and Helm's upgrade, as the engine
// runs it (installOrUpgrade: the values whole, no ReuseValues), keeps
// nothing of the earlier ones: the selector is gone from the Deployment
// and the Job.
func TestVeleroHook_AnArm64OnlyApplyDropsTheSelector(t *testing.T) {
	ctx := context.Background()
	spec := veleroRelease(t)
	config := veleroOn(true, k4allv1alpha1.VeleroConfig{})
	cfg := &action.Configuration{
		Releases: storage.Init(driver.NewMemory()), KubeClient: &kubefake.PrintingKubeClient{Out: io.Discard},
		Capabilities: chartutil.DefaultCapabilities, Log: func(string, ...interface{}) {},
	}
	c := fake.NewClientBuilder().WithObjects(archNode("a1", "arm64"), archNode("x1", "amd64")).Build()

	for i, step := range []struct {
		inits    []string
		selector map[string]string
	}{
		{[]string{"velero-plugin-for-aws", kubevirtVeleroPlugin}, amd64Only},
		{[]string{"velero-plugin-for-aws"}, nil},
	} {
		if i == 1 {
			if err := c.Delete(ctx, archNode("x1", "amd64")); err != nil {
				t.Fatal(err)
			}
		}
		values, err := veleroAppliedValues(t, c, logr.Discard(), config, k4allv1alpha1.ComponentOverride{})
		if err != nil {
			t.Fatal(err)
		}
		helmValues := helmVeleroValues(t, spec, values)
		if i == 0 {
			install := action.NewInstall(cfg)
			install.ReleaseName, install.Namespace = VeleroComponent, veleroNamespace
			_, err = install.RunWithContext(ctx, veleroChart(t), helmValues)
		} else {
			upgrade := action.NewUpgrade(cfg)
			upgrade.Namespace, upgrade.MaxHistory = veleroNamespace, 3
			_, err = upgrade.RunWithContext(ctx, VeleroComponent, veleroChart(t), helmValues)
		}
		if err != nil {
			t.Fatalf("step %d: %v", i+1, err)
		}

		rel, err := cfg.Releases.Last(VeleroComponent)
		if err != nil {
			t.Fatal(err)
		}
		objects := map[string]*unstructured.Unstructured{}
		addObjects(t, objects, "manifest", rel.Manifest)
		for _, hook := range rel.Hooks {
			addObjects(t, objects, hook.Path, hook.Manifest)
		}
		if got := initContainerNames(objects["Deployment/"+VeleroServerDeployment]); !slices.Equal(got, step.inits) {
			t.Errorf("revision %d: server initContainers %v, want %v", rel.Version, got, step.inits)
		}
		expectScheduling(t, objects, step.selector)
	}
}
