package hooks

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// veleroOverride is componentOverrides.velero with values (a JSON object)
// and helmArgs.
func veleroOverride(t *testing.T, values string, helmArgs ...string) k4allv1alpha1.ComponentOverride {
	t.Helper()
	override := k4allv1alpha1.ComponentOverride{HelmArgs: helmArgs}
	if values != "" {
		if !json.Valid([]byte(values)) {
			t.Fatalf("invalid JSON in test: %s", values)
		}
		override.Values = &apiextensionsv1.JSON{Raw: []byte(values)}
	}
	return override
}

// overriddenValues are the hook's values with the override layered by the
// hook, as the reconciler hands them to the engine, on a cluster with an
// amd64 node.
func overriddenValues(t *testing.T, config k4allv1alpha1.ClusterConfigSpec,
	override k4allv1alpha1.ComponentOverride) map[string]interface{} {
	t.Helper()
	return overriddenValuesOn(t, config, true, override)
}

// overriddenValuesOn are overriddenValues, amd64Node as PreInstall found it.
func overriddenValuesOn(t *testing.T, config k4allv1alpha1.ClusterConfigSpec, amd64Node bool,
	override k4allv1alpha1.ComponentOverride) map[string]interface{} {
	t.Helper()
	spec := veleroRelease(t)
	out, err := NewVeleroHook(nil, logr.Discard()).MergeOverride(spec, config, nil,
		hookValuesOn(t, spec, config, amd64Node), override)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func listAt(t *testing.T, values map[string]interface{}, path ...string) []interface{} {
	t.Helper()
	v, found, err := unstructured.NestedFieldNoCopy(values, path...)
	if err != nil || !found {
		t.Fatalf("no %v in the values (%v)", path, err)
	}
	list, ok := v.([]interface{})
	if !ok {
		t.Fatalf("%v is %T, want a list", path, v)
	}
	return list
}

func strs(list ...string) []interface{} {
	return stringsList(list)
}

// The T1-lite override (fcos-k8s ai/velero/t1-kind.md §6): extraArgs with
// a log level for the server and the node agent. Helm replaced the lists,
// and Velero ran without its ConfigMaps (no global volume policy, file copy
// pods not privileged). The log level now comes on top of the flags.
func TestVeleroHook_AnOverrideAddsToTheConfigMapFlags(t *testing.T) {
	spec := veleroRelease(t)
	values := overriddenValues(t, veleroOn(false, k4allv1alpha1.VeleroConfig{}), veleroOverride(t,
		`{"configuration":{"extraArgs":["--log-level=debug"]},"nodeAgent":{"extraArgs":["--log-level=debug"]}}`))

	objects := renderVelero(t, helmVeleroValues(t, spec, values))
	server := argsOf(t, objects["Deployment/"+VeleroServerDeployment])
	agent := argsOf(t, objects["DaemonSet/"+VeleroNodeAgentDaemonSet])
	expectFlagOnce(t, "server", server, "--log-level=debug")
	for _, f := range veleroServerFlags {
		expectFlagOnce(t, "server", server, f)
	}
	expectFlagOnce(t, "node agent", agent, "--log-level=debug")
	for _, f := range veleroNodeAgentFlags {
		expectFlagOnce(t, "node agent", agent, f)
	}
}

// A flag the override sets takes the place of the hook's, in either form
// (--name=value, or --name and its value): the admin may point Velero at
// another ConfigMap. The hook's other flags stay.
func TestVeleroHook_AnOverrideFlagWins(t *testing.T) {
	values := overriddenValues(t, veleroOn(false, k4allv1alpha1.VeleroConfig{}), veleroOverride(t,
		`{"configuration":{"extraArgs":["--backup-repository-configmap=mine",
		  "--global-backup-volume-policies-configmap","my-policies","--log-level","debug"]},
		  "nodeAgent":{"extraArgs":["--node-agent-configmap","my-agent"]}}`))

	want := strs(
		"--repo-maintenance-job-configmap="+VeleroRepoMaintenanceConfigMap,
		"--default-resource-modifier-configmap="+VeleroResourceModifiersConfigMap,
		"--backup-repository-configmap=mine",
		"--global-backup-volume-policies-configmap", "my-policies",
		"--log-level", "debug")
	if got := listAt(t, values, "configuration", "extraArgs"); !reflect.DeepEqual(got, want) {
		t.Errorf("server extraArgs\n%v\nwant\n%v", got, want)
	}
	want = strs("--backup-repository-configmap="+VeleroBackupRepositoryConfigMap, "--node-agent-configmap", "my-agent")
	if got := listAt(t, values, "nodeAgent", "extraArgs"); !reflect.DeepEqual(got, want) {
		t.Errorf("node agent extraArgs\n%v\nwant\n%v", got, want)
	}
}

// An empty list in the override empties it, as with Helm: the admin who
// wants Velero without the ConfigMaps says so. A null keeps the hook's
// flags, and so does a helmArgs that sets an element of the list.
func TestVeleroHook_OnlyAnEmptyOverrideListDropsTheFlags(t *testing.T) {
	config := veleroOn(false, k4allv1alpha1.VeleroConfig{})

	values := overriddenValues(t, config, veleroOverride(t, `{"configuration":{"extraArgs":[]}}`))
	if got := listAt(t, values, "configuration", "extraArgs"); len(got) != 0 {
		t.Errorf("extraArgs [] in the override: server extraArgs %v, want none", got)
	}
	if got := listAt(t, values, "nodeAgent", "extraArgs"); !reflect.DeepEqual(got, stringsList(veleroNodeAgentFlags)) {
		t.Errorf("node agent extraArgs %v, want the hook's %v", got, veleroNodeAgentFlags)
	}

	values = overriddenValues(t, config, veleroOverride(t, `{"configuration":{"extraArgs":null},"nodeAgent":{"extraArgs":null}}`))
	if got := listAt(t, values, "configuration", "extraArgs"); !reflect.DeepEqual(got, stringsList(veleroServerFlags)) {
		t.Errorf("extraArgs null: server extraArgs %v, want the hook's %v", got, veleroServerFlags)
	}
	if got := listAt(t, values, "nodeAgent", "extraArgs"); !reflect.DeepEqual(got, stringsList(veleroNodeAgentFlags)) {
		t.Errorf("extraArgs null: node agent extraArgs %v, want the hook's %v", got, veleroNodeAgentFlags)
	}

	values = overriddenValues(t, config, veleroOverride(t, "", "configuration.extraArgs[0]=--log-level=debug"))
	args := listAt(t, values, "configuration", "extraArgs")
	strArgs := make([]string, 0, len(args))
	for _, a := range args {
		strArgs = append(strArgs, a.(string))
	}
	expectFlagOnce(t, "helmArgs", strArgs, "--log-level=debug")
	for _, f := range veleroServerFlags {
		expectFlagOnce(t, "helmArgs", strArgs, f)
	}
}

// pluginEntry is an initContainer of Velero's plugins, as the release has
// them.
func pluginEntry(name, image string) map[string]interface{} {
	return map[string]interface{}{
		"name": name, "image": image, "imagePullPolicy": "IfNotPresent",
		"volumeMounts": []interface{}{map[string]interface{}{"mountPath": "/target", "name": "plugins"}},
	}
}

func initContainersJSON(t *testing.T, entries ...map[string]interface{}) string {
	t.Helper()
	raw, err := json.Marshal(map[string]interface{}{"initContainers": entries})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// pluginImages are the image of each initContainer, by name, in order.
func pluginImages(t *testing.T, values map[string]interface{}) [][2]string {
	t.Helper()
	inits := listAt(t, values, "initContainers")
	if len(inits) == 0 {
		return nil
	}
	out := make([][2]string, 0, len(inits))
	for _, e := range inits {
		out = append(out, [2]string{entryName(e), field(e, "image")})
	}
	return out
}

const (
	awsPlugin      = "velero/velero-plugin-for-aws:v1.15.0"
	kubevirtPlugin = "quay.io/kubevirt/kubevirt-velero-plugin:v0.9.1"
)

// The plugins merge by name, as Headlamp's: an override adds its plugin to
// the release's, with virt or without; a copy of a release plugin at
// another tag gives way to the release's (k4all pins them), one from
// another repository (a mirror) replaces it; without virt, or with no
// amd64 node, there is no KubeVirt plugin, even in a copy of the release's
// list or from a mirror; an empty list empties it, a null keeps the
// release's.
func TestVeleroHook_AnOverrideAddsItsPluginToTheRelease(t *testing.T) {
	gcp := pluginEntry("velero-plugin-for-gcp", "velero/velero-plugin-for-gcp:v1.13.0")
	for _, tc := range []struct {
		name     string
		virt     bool
		noAMD64  bool
		override string
		want     [][2]string
	}{
		{
			name: "another plugin, virt on", virt: true, override: initContainersJSON(t, gcp),
			want: [][2]string{{"velero-plugin-for-aws", awsPlugin}, {kubevirtVeleroPlugin, kubevirtPlugin},
				{"velero-plugin-for-gcp", "velero/velero-plugin-for-gcp:v1.13.0"}},
		},
		{
			name: "another plugin, virt off", override: initContainersJSON(t, gcp),
			want: [][2]string{{"velero-plugin-for-aws", awsPlugin}, {"velero-plugin-for-gcp", "velero/velero-plugin-for-gcp:v1.13.0"}},
		},
		{
			name: "a copy of the release's list at older tags, virt off",
			override: initContainersJSON(t, pluginEntry("velero-plugin-for-aws", "velero/velero-plugin-for-aws:v1.14.0"),
				pluginEntry(kubevirtVeleroPlugin, "quay.io/kubevirt/kubevirt-velero-plugin:v0.8.0")),
			want: [][2]string{{"velero-plugin-for-aws", awsPlugin}},
		},
		{
			name: "the S3 plugin from a mirror", virt: true,
			override: initContainersJSON(t, pluginEntry("velero-plugin-for-aws", "mirror.example.com/velero/velero-plugin-for-aws:v1.15.0")),
			want: [][2]string{{"velero-plugin-for-aws", "mirror.example.com/velero/velero-plugin-for-aws:v1.15.0"},
				{kubevirtVeleroPlugin, kubevirtPlugin}},
		},
		{
			name: "null, virt off", override: `{"initContainers":null}`,
			want: [][2]string{{"velero-plugin-for-aws", awsPlugin}},
		},
		{
			name: "the KubeVirt plugin from a mirror, virt on, no amd64 node", virt: true, noAMD64: true,
			override: initContainersJSON(t, gcp, pluginEntry(kubevirtVeleroPlugin, "mirror.example.com/kubevirt/kubevirt-velero-plugin:v0.9.1")),
			want:     [][2]string{{"velero-plugin-for-aws", awsPlugin}, {"velero-plugin-for-gcp", "velero/velero-plugin-for-gcp:v1.13.0"}},
		},
		{
			name: "null, virt on, no amd64 node", virt: true, noAMD64: true, override: `{"initContainers":null}`,
			want: [][2]string{{"velero-plugin-for-aws", awsPlugin}},
		},
		{name: "an empty list", virt: true, override: `{"initContainers":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := overriddenValuesOn(t, veleroOn(tc.virt, k4allv1alpha1.VeleroConfig{}), !tc.noAMD64, veleroOverride(t, tc.override))
			if got := pluginImages(t, values); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("initContainers %v, want %v", got, tc.want)
			}
		})
	}

	spec := veleroRelease(t)
	values := overriddenValues(t, veleroOn(true, k4allv1alpha1.VeleroConfig{}), veleroOverride(t, initContainersJSON(t, gcp)))
	server := renderVelero(t, helmVeleroValues(t, spec, values))["Deployment/"+VeleroServerDeployment]
	if got, want := initContainerNames(server), []string{"velero-plugin-for-aws", kubevirtVeleroPlugin, "velero-plugin-for-gcp"}; !slices.Equal(got, want) {
		t.Errorf("rendered initContainers %v, want %v", got, want)
	}
}

// Without an override the hook's values go through unchanged: with virt on
// and an amd64 node the release's plugin list applies as it is (no
// initContainers in the values); with no amd64 node the KubeVirt plugin
// stays out.
func TestVeleroHook_NoOverrideChangesNothing(t *testing.T) {
	for _, virt := range []bool{false, true} {
		for _, amd64 := range []bool{false, true} {
			config := veleroOn(virt, k4allv1alpha1.VeleroConfig{})
			spec := veleroRelease(t)
			want := hookValuesOn(t, spec, config, amd64)
			if got := overriddenValuesOn(t, config, amd64, k4allv1alpha1.ComponentOverride{}); !reflect.DeepEqual(got, want) {
				t.Errorf("virt %v, amd64 node %v: values\n%v\nwant the hook's\n%v", virt, amd64, got, want)
			}
		}
	}
}

// componentOverrides.velero's nodeSelector merges with the hook's amd64
// selector (maps merge), on the server and the CRD upgrade Job, never on
// the node agent; on the same key the override wins, and an admin who pins
// the server to arm64, or unpins it (nodeSelector: null), with virt on
// keeps the KubeVirt plugin, by their choice. Without the hook's selector
// (virt off, or no amd64 node) the override's stands alone.
func TestVeleroHook_AnOverrideNodeSelectorMergesWithTheHooks(t *testing.T) {
	spec := veleroRelease(t)
	withPlugin := []string{"velero-plugin-for-aws", kubevirtVeleroPlugin}
	for _, tc := range []struct {
		name     string
		virt     bool
		noAMD64  bool
		override k4allv1alpha1.ComponentOverride
		selector map[string]string
		inits    []string
	}{
		{
			name: "another key", virt: true, override: veleroOverride(t, `{"nodeSelector":{"disktype":"ssd"}}`),
			selector: map[string]string{corev1.LabelArchStable: "amd64", "disktype": "ssd"}, inits: withPlugin,
		},
		{
			name: "another key, by helmArgs", virt: true, override: veleroOverride(t, "", "nodeSelector.disktype=ssd"),
			selector: map[string]string{corev1.LabelArchStable: "amd64", "disktype": "ssd"}, inits: withPlugin,
		},
		{
			name: "the same key: the override's", virt: true,
			override: veleroOverride(t, `{"nodeSelector":{"kubernetes.io/arch":"arm64"}}`),
			selector: map[string]string{corev1.LabelArchStable: "arm64"}, inits: withPlugin,
		},
		{
			name: "a null nodeSelector: no pin", virt: true, override: veleroOverride(t, `{"nodeSelector":null}`),
			inits: withPlugin,
		},
		{
			name: "virt off", override: veleroOverride(t, `{"nodeSelector":{"disktype":"ssd"}}`),
			selector: map[string]string{"disktype": "ssd"}, inits: []string{"velero-plugin-for-aws"},
		},
		{
			name: "virt on, no amd64 node", virt: true, noAMD64: true, override: veleroOverride(t, `{"nodeSelector":{"disktype":"ssd"}}`),
			selector: map[string]string{"disktype": "ssd"}, inits: []string{"velero-plugin-for-aws"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := overriddenValuesOn(t, veleroOn(tc.virt, k4allv1alpha1.VeleroConfig{}), !tc.noAMD64, tc.override)
			objects := renderVelero(t, helmVeleroValues(t, spec, values))
			expectScheduling(t, objects, tc.selector)
			if got := initContainerNames(objects["Deployment/"+VeleroServerDeployment]); !slices.Equal(got, tc.inits) {
				t.Errorf("server initContainers %v, want %v", got, tc.inits)
			}
		})
	}
}

// An argument list as Helm values: flags with their value in one element
// or two, and an element that is no flag. A flag of args takes the place
// of base's values of it, whatever their form.
func TestMergeArgs(t *testing.T) {
	for _, tc := range []struct {
		name             string
		base, args, want []interface{}
	}{
		{
			name: "two forms", base: strs("--a", "1", "--b=2", "--c"), args: strs("--a=3", "--b", "4"),
			want: strs("--c", "--a=3", "--b", "4"),
		},
		{
			name: "a flag followed by a flag has no value", base: strs("--a", "--b", "x"), args: strs("--b=y"),
			want: strs("--a", "--b=y"),
		},
		{
			name: "elements that are no flag stay", base: strs("server", "--a=1"), args: strs("--a=2"),
			want: strs("server", "--a=2"),
		},
		{
			name: "every value of a repeated flag goes", base: strs("--a=1", "--a=2", "--b=3"), args: strs("--a=4"),
			want: strs("--b=3", "--a=4"),
		},
		{name: "nothing to add", base: strs("--a=1"), want: strs("--a=1")},
		{name: "no base", args: strs("--a=1"), want: strs("--a=1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := mergeArgs(tc.base, tc.args); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("mergeArgs(%v, %v) = %v, want %v", tc.base, tc.args, got, tc.want)
			}
		})
	}
}
