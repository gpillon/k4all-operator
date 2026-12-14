package controller

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The API of Velero backups (fcos-k8s ai/velero/spec.md §3.2): optional, no
// CRD default; the spec's example is the API.
var veleroClusterConf = filepath.Join("testdata", "clusterconfig", "velero-example.yaml")

var veleroPath = []string{"spec", "features", "velero"}

// The spec's ClusterConfig is stored as sent, and reaches Go code in the
// fields it names.
func TestVeleroAPI_ExampleDecodes(t *testing.T) {
	c := envtestClient(t)
	sent := clusterConfigFile(t, veleroClusterConf, "velero-api-example")
	createWithStatus(t, c, sent)

	got := readBack(t, c, sent)
	sameFields(t, "Velero ClusterConfig", got, sent, "spec")
	sameFields(t, "Velero ClusterConfig", got, sent, "status")

	typed := &k4allv1alpha1.ClusterConfig{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: sent.GetName()}, typed); err != nil {
		t.Fatal(err)
	}
	on := true
	want := &k4allv1alpha1.VeleroConfig{
		Enabled:   true,
		NodeAgent: &on,
		Defaults: &k4allv1alpha1.VeleroDefaults{
			VolumeMethod: k4allv1alpha1.VeleroVolumeMethodSnapshotAndCopy,
			BackupTTL:    &metav1.Duration{Duration: 720 * time.Hour},
		},
	}
	if !equality.Semantic.DeepEqual(typed.Spec.Features.Velero, want) {
		t.Errorf("spec.features.velero decoded %s, want %s", asYAML(typed.Spec.Features.Velero), asYAML(want))
	}
}

// The v2.7.0 example, written back by a Go client, grows no velero key: it
// is a pointer.
func TestVeleroAPI_GoClientAddsNoVeleroKey(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()
	sent := clusterConfigFile(t, v270Example, "velero-api-v270")
	createWithStatus(t, c, sent)
	typed := &k4allv1alpha1.ClusterConfig{}
	if err := c.Get(ctx, client.ObjectKey{Name: sent.GetName()}, typed); err != nil {
		t.Fatal(err)
	}
	if typed.Spec.Features.Velero != nil {
		t.Errorf("velero %v: want none", typed.Spec.Features.Velero)
	}
	if err := c.Update(ctx, typed); err != nil {
		t.Fatal(err)
	}
	got := readBack(t, c, sent)
	if v, found, _ := unstructured.NestedFieldNoCopy(got.Object, veleroPath...); found {
		t.Errorf("a Go client update wrote %s: %v", strings.Join(veleroPath, "."), v)
	}
}

func veleroField(fields ...interface{}) apiField {
	v := map[string]interface{}{"enabled": true}
	for i := 0; i+1 < len(fields); i += 2 {
		v[fields[i].(string)] = fields[i+1]
	}
	return apiField{veleroPath, v}
}

func veleroDefaults(fields ...interface{}) map[string]interface{} {
	d := map[string]interface{}{}
	for i := 0; i+1 < len(fields); i += 2 {
		d[fields[i].(string)] = fields[i+1]
	}
	return d
}

// The API server refuses a default the operator could not give Velero: a
// method the node agent runs without it, an unknown method, a lifetime that
// is no duration or below a minute.
func TestVeleroAPI_Validation(t *testing.T) {
	c := envtestClient(t)
	newConfig := func() *unstructured.Unstructured {
		obj := minimalClusterConfig("")
		obj.SetGenerateName("velero-api-")
		return obj
	}
	checkAPICases(t, c, newConfig, []apiCase{
		{name: "enabled alone", field: veleroField()},
		{name: "off", field: apiField{veleroPath, map[string]interface{}{"enabled": false}}},
		{name: "no node agent", field: veleroField("nodeAgent", false)},
		{name: "SnapshotAndCopy", field: veleroField("defaults", veleroDefaults("volumeMethod", "SnapshotAndCopy"))},
		{name: "FileCopy with the node agent", field: veleroField("nodeAgent", true,
			"defaults", veleroDefaults("volumeMethod", "FileCopy"))},
		{name: "Snapshot without the node agent", field: veleroField("nodeAgent", false,
			"defaults", veleroDefaults("volumeMethod", "Snapshot"))},
		{name: "no method without the node agent", field: veleroField("nodeAgent", false,
			"defaults", veleroDefaults("backupTTL", "168h"))},
		{name: "SnapshotAndCopy without the node agent", field: veleroField("nodeAgent", false,
			"defaults", veleroDefaults("volumeMethod", "SnapshotAndCopy")), refused: "need the node agent"},
		{name: "FileCopy without the node agent", field: veleroField("nodeAgent", false,
			"defaults", veleroDefaults("volumeMethod", "FileCopy")), refused: "need the node agent"},
		{name: "an unknown method", field: veleroField("defaults", veleroDefaults("volumeMethod", "Restic")),
			refused: "Unsupported value"},
		{name: "a lifetime of 30 days", field: veleroField("defaults", veleroDefaults("backupTTL", "720h"))},
		{name: "a lifetime as Go writes it", field: veleroField("defaults", veleroDefaults("backupTTL", "720h0m0s"))},
		{name: "a lifetime of a minute", field: veleroField("defaults", veleroDefaults("backupTTL", "1m"))},
		{name: "a lifetime of 30s", field: veleroField("defaults", veleroDefaults("backupTTL", "30s")),
			refused: "1m or more"},
		{name: "a lifetime in days", field: veleroField("defaults", veleroDefaults("backupTTL", "30d")),
			refused: "backupTTL"},
		{name: "a lifetime of 0", field: veleroField("defaults", veleroDefaults("backupTTL", "0s")),
			refused: "1m or more"},
	})
}

// NodeAgentWanted and EffectiveVolumeMethod read the defaults the API
// documents: the node agent unless false, SnapshotAndCopy with it, Snapshot
// without.
func TestVeleroAPI_Defaults(t *testing.T) {
	off, on := false, true
	for _, tc := range []struct {
		name   string
		config *k4allv1alpha1.VeleroConfig
		agent  bool
		method string
	}{
		{"no velero", nil, true, k4allv1alpha1.VeleroVolumeMethodSnapshotAndCopy},
		{"enabled alone", &k4allv1alpha1.VeleroConfig{Enabled: true}, true, k4allv1alpha1.VeleroVolumeMethodSnapshotAndCopy},
		{"node agent true", &k4allv1alpha1.VeleroConfig{Enabled: true, NodeAgent: &on}, true,
			k4allv1alpha1.VeleroVolumeMethodSnapshotAndCopy},
		{"no node agent", &k4allv1alpha1.VeleroConfig{Enabled: true, NodeAgent: &off}, false,
			k4allv1alpha1.VeleroVolumeMethodSnapshot},
		{"FileCopy", &k4allv1alpha1.VeleroConfig{Enabled: true,
			Defaults: &k4allv1alpha1.VeleroDefaults{VolumeMethod: k4allv1alpha1.VeleroVolumeMethodFileCopy}}, true,
			k4allv1alpha1.VeleroVolumeMethodFileCopy},
		{"defaults without a method", &k4allv1alpha1.VeleroConfig{Enabled: true, NodeAgent: &off,
			Defaults: &k4allv1alpha1.VeleroDefaults{}}, false, k4allv1alpha1.VeleroVolumeMethodSnapshot},
	} {
		if got := tc.config.NodeAgentWanted(); got != tc.agent {
			t.Errorf("%s: NodeAgentWanted %v, want %v", tc.name, got, tc.agent)
		}
		if got := tc.config.EffectiveVolumeMethod(); got != tc.method {
			t.Errorf("%s: EffectiveVolumeMethod %s, want %s", tc.name, got, tc.method)
		}
	}
}
