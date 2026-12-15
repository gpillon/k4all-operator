package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

// veleroReleaseSpec is the velero component as the k4all release carries
// it (hooks/testdata/release/velero.yaml).
func veleroReleaseSpec(t *testing.T) k4allv1alpha1.ComponentSpec {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("hooks", "testdata", "release", "velero.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := yaml.Unmarshal(data, rm); err != nil {
		t.Fatal(err)
	}
	return rm.Spec.Components["velero"]
}

// Through the reconciler: componentOverrides.velero with extraArgs, as in
// the T1-lite run (fcos-k8s ai/velero/t1-kind.md §6), adds to the flags of
// the ConfigMaps Velero reads instead of replacing them (the velero hook is
// an OverrideMerger).
func TestComponentValues_VeleroOverrideKeepsTheConfigMapFlags(t *testing.T) {
	r := newValuesReconciler()
	config := veleroConfigOn(k4allv1alpha1.VeleroConfig{}).Spec
	config.ComponentOverrides = map[string]k4allv1alpha1.ComponentOverride{
		"velero": {Values: overrideValues(t,
			`{"configuration":{"extraArgs":["--log-level=debug"]},"nodeAgent":{"extraArgs":["--log-level=debug"]}}`)},
	}

	values, err := r.componentValues(context.Background(), "velero", veleroReleaseSpec(t), config, nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		path []string
		want []string
	}{
		{[]string{"configuration", "extraArgs"}, []string{
			"--repo-maintenance-job-configmap=velero-repo-maintenance",
			"--backup-repository-configmap=velero-backup-repository",
			"--global-backup-volume-policies-configmap=velero-global-volume-policies",
			"--default-resource-modifier-configmap=velero-default-resource-modifiers",
			"--log-level=debug",
		}},
		{[]string{"nodeAgent", "extraArgs"}, []string{
			"--node-agent-configmap=velero-node-agent",
			"--backup-repository-configmap=velero-backup-repository",
			"--log-level=debug",
		}},
	} {
		got, _, err := unstructured.NestedStringSlice(values, tc.path...)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%v = %v, want %v", tc.path, got, tc.want)
		}
	}
}

// Through the reconciler, with virtualization on: on a mixed cluster
// Velero's server loads the KubeVirt plugin and runs on amd64; on an
// arm64-only cluster it loads no KubeVirt plugin, an amd64-only image, and
// has no amd64 selector, componentOverrides.velero or not.
func TestComponentValues_VeleroKubevirtPluginFollowsTheNodes(t *testing.T) {
	archNode := func(name, arch string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{corev1.LabelArchStable: arch}}}
	}
	for _, tc := range []struct {
		name     string
		nodes    []client.Object
		inits    []string
		selector map[string]string
	}{
		{
			name:  "mixed",
			nodes: []client.Object{archNode("a1", "arm64"), archNode("x1", "amd64")},
			inits: []string{"velero-plugin-for-aws", "kubevirt-velero-plugin"}, selector: map[string]string{corev1.LabelArchStable: "amd64"},
		},
		{
			name:  "arm64 only",
			nodes: []client.Object{archNode("a1", "arm64"), archNode("a2", "arm64")},
			inits: []string{"velero-plugin-for-aws"},
		},
	} {
		for _, overridden := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, override %v", tc.name, overridden), func(t *testing.T) {
				r := &ReleaseReconciler{hookReg: hooks.NewRegistry(
					fake.NewClientBuilder().WithObjects(append(tc.nodes, kubeProxy())...).Build(), logr.Discard())}
				config := veleroConfigOn(k4allv1alpha1.VeleroConfig{}).Spec
				config.Features.Virt.Enabled = true
				if overridden {
					config.ComponentOverrides = map[string]k4allv1alpha1.ComponentOverride{
						"velero": {Values: overrideValues(t, `{"configuration":{"extraArgs":["--log-level=debug"]}}`)},
					}
				}
				spec := veleroReleaseSpec(t)
				values, err := r.componentValues(context.Background(), "velero", spec, config, nil)
				if err != nil {
					t.Fatal(err)
				}
				// The release's list applies where the hook's values have none.
				inits, found, _ := unstructured.NestedSlice(values, "initContainers")
				if !found {
					var release map[string]interface{}
					if err := json.Unmarshal(spec.Values.Raw, &release); err != nil {
						t.Fatal(err)
					}
					inits, _, _ = unstructured.NestedSlice(release, "initContainers")
				}
				var names []string
				for _, c := range inits {
					name, _, _ := unstructured.NestedString(c.(map[string]interface{}), "name")
					names = append(names, name)
				}
				if !slices.Equal(names, tc.inits) {
					t.Errorf("initContainers %v, want %v", names, tc.inits)
				}
				selector, _, _ := unstructured.NestedStringMap(values, "nodeSelector")
				if !reflect.DeepEqual(selector, tc.selector) {
					t.Errorf("nodeSelector %v, want %v", selector, tc.selector)
				}
			})
		}
	}
}
