package hooks

import (
	"context"
	"fmt"
	"slices"

	"github.com/Masterminds/semver/v3"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The upgrade to KubeVirt 1.10, which is one way, and its feature gates.

const (
	// stallDetectionGate must be off while KubeVirt goes from 1.9 to 1.10
	// (kubevirt/kubevirt#18303): 1.10 changed the migration options that
	// virt-handler sends to virt-launcher when it is on, and the running VMs
	// keep the virt-launcher of 1.9 until they are migrated or restarted.
	stallDetectionGate = "MigrationStallDetection"
	// vgpuMigrationGate is called mdevVGPUMigrationGate from 1.10
	// (kubevirt/kubevirt#19546), which ignores the old name.
	vgpuMigrationGate     = "VGPULiveMigration"
	mdevVGPUMigrationGate = "MDevVGPULiveMigration"
)

// atLeastKubeVirt tells whether version is KubeVirt 1.minor or later; false
// when it is no semver.
func atLeastKubeVirt(version string, minor uint64) bool {
	v, err := semver.NewVersion(version)
	return err == nil && (v.Major() > 1 || (v.Major() == 1 && v.Minor() >= minor))
}

// observedKubeVirt is the version virt-operator reports on the KubeVirt CR:
// it changes only once the whole of KubeVirt runs the new one.
func observedKubeVirt(kv *unstructured.Unstructured) string {
	observed, _, _ := unstructured.NestedString(kv.Object, "status", "observedKubeVirtVersion")
	return observed
}

// UpgradeBlocked implements UpgradeGuard: KubeVirt does not go to 1.10 while
// MigrationStallDetection is on. A gate the ClusterConfig turns on, or one
// set in the KubeVirt CR by someone else, is theirs to turn off: refused.
// One that k4all added and the ClusterConfig no longer lists, or that it
// turns off, is k4all's: it is removed from the CR now, before the new
// version, and the step waits for the next reconcile. (The step's own apply
// would remove it too late: virt-operator goes first.)
//
// Once 1.10 runs, the ClusterConfig cannot turn the gate on while VMs are
// still to leave their old virt-launcher (stallDetectionTooEarly).
func (h *VirtHook) UpgradeBlocked(
	ctx context.Context, spec k4allv1alpha1.ComponentSpec, installed string, config k4allv1alpha1.ClusterConfigSpec,
) (string, error) {
	// A version that is no semver ("latest") may be 1.10.
	if _, err := semver.NewVersion(spec.Version); err == nil && !atLeastKubeVirt(spec.Version, 10) {
		return "", nil
	}
	kv, found, err := getOperatorCR(ctx, h.client, kubeVirtAPIVersion, kubeVirtKind, kubeVirtKey)
	if err != nil || !found {
		return "", err
	}
	running := observedKubeVirt(kv)
	if running == "" {
		running = installed
	}
	if running == "" {
		return "", nil // nothing has run yet
	}
	var s k4allv1alpha1.KubeVirtSettings
	if config.Features.Virt.KubeVirt != nil {
		s = *config.Features.Virt.KubeVirt
	}
	if atLeastKubeVirt(running, 10) {
		return stallDetectionTooEarly(kv, s)
	}

	const after = "KubeVirt 1.10 cannot be reached with it on, and live migrations would fail while VMs " +
		"still run on the virt-launcher of 1.9; it can be turned on again once every VM runs on the new one"
	if slices.Contains(s.FeatureGates, stallDetectionGate) {
		return fmt.Sprintf("the feature gate %s is on: remove it from the ClusterConfig's "+
			"features.virt.kubevirt.featureGates (%s)", stallDetectionGate, after), nil
	}
	live, _, err := unstructured.NestedStringSlice(kv.Object, featureGatesPath...)
	if err != nil {
		return "", fmt.Errorf("KubeVirt featureGates: %w", err)
	}
	if !slices.Contains(live, stallDetectionGate) {
		return "", nil
	}
	if !slices.Contains(s.DisabledFeatureGates, stallDetectionGate) &&
		!slices.Contains(annotatedGates(kv, FeatureGatesAnnotation), stallDetectionGate) {
		return fmt.Sprintf("the feature gate %s is on in the KubeVirt CR, where k4all did not set it: remove it from "+
			"spec.configuration.developerConfiguration.featureGates of KubeVirt %s (%s)",
			stallDetectionGate, kubeVirtKey, after), nil
	}

	before := kv.DeepCopy()
	live = slices.DeleteFunc(live, func(g string) bool { return g == stallDetectionGate })
	if err := unstructured.SetNestedStringSlice(kv.Object, live, featureGatesPath...); err != nil {
		return "", fmt.Errorf("KubeVirt featureGates: %w", err)
	}
	h.log.Info("turning a feature gate off before the upgrade of KubeVirt", "gate", stallDetectionGate,
		"version", spec.Version)
	// The list is atomic: a gate someone sets meanwhile must not be lost.
	err = h.client.Patch(ctx, kv, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	if err != nil && !apierrors.IsConflict(err) {
		return "", fmt.Errorf("turn off %s: %w", stallDetectionGate, err)
	}
	return "", Waiting{Reason: fmt.Sprintf("turning the feature gate %s off before KubeVirt goes to %s",
		stallDetectionGate, spec.Version)}
}

// stallDetectionTooEarly refuses to turn MigrationStallDetection on while VMs
// run on an older virt-launcher than KubeVirt's. virt-operator reports the new
// version before virt-controller migrates them, and with the gate on a VM on
// the virt-launcher of 1.9 could not be migrated any more. The count does not
// tell which older one: from one 1.10 to the next the gate waits too. A gate
// that is on already is left alone: refusing would not turn it off.
func stallDetectionTooEarly(kv *unstructured.Unstructured, s k4allv1alpha1.KubeVirtSettings) (string, error) {
	if !slices.Contains(s.FeatureGates, stallDetectionGate) {
		return "", nil
	}
	live, _, err := unstructured.NestedStringSlice(kv.Object, featureGatesPath...)
	if err != nil {
		return "", fmt.Errorf("KubeVirt featureGates: %w", err)
	}
	if slices.Contains(live, stallDetectionGate) {
		return "", nil
	}
	outdated, _, err := unstructured.NestedInt64(kv.Object, "status", "outdatedVirtualMachineInstanceWorkloads")
	if err != nil {
		return "", fmt.Errorf("KubeVirt outdatedVirtualMachineInstanceWorkloads: %w", err)
	}
	if outdated == 0 {
		return "", nil
	}
	return fmt.Sprintf("the feature gate %s cannot be turned on yet: %d running VMs still have an older virt-launcher, "+
		"and with the gate on those of KubeVirt 1.9 could not be live-migrated. k4all applies it once they are migrated "+
		"or restarted; until then no change of KubeVirt is applied, unless the gate leaves the ClusterConfig's "+
		"features.virt.kubevirt.featureGates", stallDetectionGate, outdated), nil
}

// renamedGates are gates as the KubeVirt version being applied calls them,
// each once.
func renamedGates(version string, gates []string) []string {
	if !slices.Contains(gates, vgpuMigrationGate) || !atLeastKubeVirt(version, 10) {
		return gates
	}
	renamed := make([]string, 0, len(gates))
	for _, g := range gates {
		if g == vgpuMigrationGate {
			g = mdevVGPUMigrationGate
		}
		if !slices.Contains(renamed, g) {
			renamed = append(renamed, g)
		}
	}
	return renamed
}

// staleVGPUGate tells whether the KubeVirt CR turns on vGPU live migration
// by its old name only, which the KubeVirt that runs ignores.
func staleVGPUGate(kv *unstructured.Unstructured) bool {
	live, _, _ := unstructured.NestedStringSlice(kv.Object, featureGatesPath...)
	return atLeastKubeVirt(observedKubeVirt(kv), 10) &&
		slices.Contains(live, vgpuMigrationGate) && !slices.Contains(live, mdevVGPUMigrationGate)
}
