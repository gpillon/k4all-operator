package controller

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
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
