package hooks

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

func TestVirtHook_UpgradeTo110AndMigrationStallDetection(t *testing.T) {
	const gate = "MigrationStallDetection"
	on := &k4allv1alpha1.KubeVirtSettings{FeatureGates: []string{"Sidecar", gate}}
	off := &k4allv1alpha1.KubeVirtSettings{DisabledFeatureGates: []string{gate}}
	ours := map[string]string{FeatureGatesAnnotation: gate + ",Sidecar"}
	both := []string{"HostDevices", gate}
	for _, tc := range []struct {
		name      string
		version   string
		installed string
		live      *unstructured.Unstructured
		settings  *k4allv1alpha1.KubeVirtSettings
		refused   string   // what the reason names; "": not refused
		waits     bool     // the hook prepares the step
		gates     []string // in the CR after the call
	}{
		{name: "the gate is off", version: "v1.10.0",
			live: liveKubeVirt(t, []string{"HostDevices"}, nil, nil, "v1.9.1"), gates: []string{"HostDevices"}},
		{name: "set in the CR by hand", version: "v1.10.0",
			live: liveKubeVirt(t, both, nil, nil, "v1.9.1"), refused: "in the KubeVirt CR", gates: both},
		{name: "set in the CR by hand, on a later 1.10", version: "v1.10.3",
			live: liveKubeVirt(t, both, nil, nil, "v1.9.1"), refused: "in the KubeVirt CR", gates: both},
		{name: "a version that is no semver may be 1.10", version: "latest",
			live: liveKubeVirt(t, both, nil, nil, "v1.9.1"), refused: "in the KubeVirt CR", gates: both},
		{name: "set by the ClusterConfig", version: "v1.10.0",
			live: liveKubeVirt(t, both, nil, ours, "v1.9.1"), settings: on,
			refused: "features.virt.kubevirt.featureGates", gates: both},
		{name: "about to be set by the ClusterConfig", version: "v1.10.0",
			live: liveKubeVirt(t, nil, nil, nil, "v1.9.1"), settings: on, refused: "features.virt.kubevirt.featureGates"},
		{name: "k4all's, and no longer in the ClusterConfig", version: "v1.10.0",
			live: liveKubeVirt(t, both, nil, ours, "v1.9.1"), waits: true, gates: []string{"HostDevices"}},
		{name: "turned off by the ClusterConfig", version: "v1.10.0",
			live: liveKubeVirt(t, both, nil, nil, "v1.9.1"), settings: off, waits: true, gates: []string{"HostDevices"}},
		{name: "a step below 1.10", version: "v1.9.1",
			live: liveKubeVirt(t, both, nil, nil, "v1.8.4"), gates: both},
		{name: "1.10 runs", version: "v1.10.1",
			live: liveKubeVirt(t, both, nil, nil, "v1.10.0"), settings: on, gates: both},
		{name: "1.10 applied, 1.9 still running", version: "v1.10.0", installed: "v1.10.0",
			live: liveKubeVirt(t, nil, nil, nil, "v1.9.1"), settings: on, refused: "features.virt.kubevirt.featureGates"},
		{name: "a fresh install that reports nothing yet", version: "v1.10.0",
			live: liveKubeVirt(t, both, nil, ours, ""), settings: on, gates: both},
		{name: "no version reported, 1.9 installed", version: "v1.10.0", installed: "v1.9.1",
			live: liveKubeVirt(t, both, nil, nil, ""), refused: "in the KubeVirt CR", gates: both},
		{name: "no KubeVirt CR", version: "v1.10.0", settings: on},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var objs []client.Object
			if tc.live != nil {
				objs = append(objs, tc.live)
			}
			c := settingsCluster(t, objs...)
			h := NewVirtHook(c, logr.Discard())
			reason, err := h.UpgradeBlocked(context.Background(), k4allv1alpha1.ComponentSpec{Version: tc.version},
				tc.installed, virtConfig(tc.settings))
			var waiting Waiting
			if waits := errors.As(err, &waiting); waits != tc.waits || (err != nil && !waits) {
				t.Fatalf("error %v, want waiting %v", err, tc.waits)
			}
			if (reason != "") != (tc.refused != "") || !strings.Contains(reason, tc.refused) {
				t.Errorf("reason %q, want one with %q", reason, tc.refused)
			}
			if tc.refused != "" && !strings.Contains(reason, gate) {
				t.Errorf("reason %q does not name the gate", reason)
			}
			if tc.live == nil {
				return
			}
			kv, _, err := getOperatorCR(context.Background(), c, kubeVirtAPIVersion, kubeVirtKind, kubeVirtKey)
			if err != nil {
				t.Fatal(err)
			}
			if got := list(t, kv, gatesPath); !slices.Equal(got, tc.gates) {
				t.Errorf("featureGates = %v, want %v", got, tc.gates)
			}
		})
	}
}

// 1.10 runs, but not every VM on its virt-launcher: the ClusterConfig cannot
// turn MigrationStallDetection on yet.
func TestVirtHook_MigrationStallDetectionWaitsForTheVMs(t *testing.T) {
	const gate = "MigrationStallDetection"
	on := &k4allv1alpha1.KubeVirtSettings{FeatureGates: []string{gate}}
	for _, tc := range []struct {
		name     string
		live     []string
		outdated int64 // -1: not reported
		settings *k4allv1alpha1.KubeVirtSettings
		refused  bool
	}{
		{name: "VMs to migrate", outdated: 3, settings: on, refused: true},
		{name: "every VM migrated", outdated: 0, settings: on},
		{name: "no count", outdated: -1, settings: on},
		{name: "on already", live: []string{gate}, outdated: 3, settings: on},
		{name: "not asked for", outdated: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kv := liveKubeVirt(t, tc.live, nil, nil, "v1.10.0")
			if tc.outdated >= 0 {
				if err := unstructured.SetNestedField(kv.Object, tc.outdated,
					"status", "outdatedVirtualMachineInstanceWorkloads"); err != nil {
					t.Fatal(err)
				}
			}
			h := NewVirtHook(settingsCluster(t, kv), logr.Discard())
			reason, err := h.UpgradeBlocked(context.Background(), k4allv1alpha1.ComponentSpec{Version: "v1.10.0"},
				"v1.10.0", virtConfig(tc.settings))
			if err != nil {
				t.Fatal(err)
			}
			if (reason != "") != tc.refused || (tc.refused && !strings.Contains(reason, "3 running VMs")) {
				t.Errorf("reason %q, want refused %v", reason, tc.refused)
			}
		})
	}
}

// From 1.10 the ClusterConfig's VGPULiveMigration is written as
// MDevVGPULiveMigration; a gate others set in the CR is left to them.
func TestVirtHook_VGPULiveMigrationIsRenamedFrom110(t *testing.T) {
	const old, renamed = "VGPULiveMigration", "MDevVGPULiveMigration"
	on := &k4allv1alpha1.KubeVirtSettings{FeatureGates: []string{old}}
	ours := map[string]string{FeatureGatesAnnotation: old}
	for _, tc := range []struct {
		name            string
		version         string
		live            *unstructured.Unstructured
		settings        *k4allv1alpha1.KubeVirtSettings
		gates, disabled []string
		annotation      string
	}{
		{name: "1.9", version: "v1.9.1", settings: on, gates: []string{old}, annotation: old},
		{name: "fresh 1.10", version: "v1.10.0", settings: on, gates: []string{renamed}, annotation: renamed},
		{name: "from 1.9", version: "v1.10.0", live: liveKubeVirt(t, []string{"HostDevices", old}, nil, ours, "v1.9.1"),
			settings: on, gates: []string{"HostDevices", renamed}, annotation: renamed},
		{name: "both names", version: "v1.10.0",
			settings: &k4allv1alpha1.KubeVirtSettings{FeatureGates: []string{renamed, old}},
			gates:    []string{renamed}, annotation: renamed},
		{name: "no longer in the ClusterConfig", version: "v1.10.1",
			live:  liveKubeVirt(t, []string{renamed}, nil, map[string]string{FeatureGatesAnnotation: renamed}, "v1.10.0"),
			gates: []string{}},
		{name: "turned off", version: "v1.10.0", live: liveKubeVirt(t, []string{old, renamed}, nil, nil, "v1.10.0"),
			settings: &k4allv1alpha1.KubeVirtSettings{DisabledFeatureGates: []string{old}},
			gates:    []string{}, disabled: []string{renamed}},
		{name: "set by hand", version: "v1.10.0", live: liveKubeVirt(t, []string{old}, nil, nil, "v1.9.1"),
			gates: []string{old}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := mutated(t, tc.version, tc.live, tc.settings)
			if g := list(t, got, gatesPath); !slices.Equal(g, tc.gates) {
				t.Errorf("featureGates = %v, want %v", g, tc.gates)
			}
			if g := list(t, got, disabledGatesPath); !slices.Equal(g, tc.disabled) {
				t.Errorf("disabledFeatureGates = %v, want %v", g, tc.disabled)
			}
			if a := got.GetAnnotations()[FeatureGatesAnnotation]; a != tc.annotation {
				t.Errorf("annotation %q, want %q", a, tc.annotation)
			}
		})
	}
}
