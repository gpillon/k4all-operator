package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

// kubeVirtRuns makes the KubeVirt CR report version, as virt-operator does
// once all of KubeVirt runs it.
func kubeVirtRuns(t *testing.T, c client.Client, version string) {
	t.Helper()
	patch := []byte(`{"status":{"observedKubeVirtVersion":"` + version + `","targetKubeVirtVersion":"` + version +
		`","conditions":[{"type":"Available","status":"True"}]}}`)
	kv := kubeVirtCR.get(t, c)
	if err := c.Status().Patch(context.Background(), kv, client.RawPatch(types.MergePatchType, patch)); err != nil {
		t.Fatal(err)
	}
	if got := hooksObserved(t, c); got != version {
		t.Fatalf("the KubeVirt CR reports %q, want %q", got, version)
	}
}

// outdatedVMs makes the KubeVirt CR count n VMs on an older virt-launcher, as
// virt-controller does.
func outdatedVMs(t *testing.T, c client.Client, n int) {
	t.Helper()
	patch := []byte(fmt.Sprintf(`{"status":{"outdatedVirtualMachineInstanceWorkloads":%d}}`, n))
	if err := c.Status().Patch(context.Background(), kubeVirtCR.get(t, c), client.RawPatch(types.MergePatchType, patch)); err != nil {
		t.Fatal(err)
	}
}

func hooksObserved(t *testing.T, c client.Client) string {
	t.Helper()
	status, _ := kubeVirtCR.get(t, c).Object["status"].(map[string]interface{})
	v, _ := status["observedKubeVirtVersion"].(string)
	return v
}

// KubeVirt 1.10 is not applied while MigrationStallDetection is on: refused
// while the ClusterConfig turns it on, taken out of the CR first once the
// ClusterConfig no longer does, then applied.
func TestReconcile_KubeVirtDoesNotGoTo110WithMigrationStallDetection(t *testing.T) {
	const gate = "MigrationStallDetection"
	const from = "v1.9.1"
	srv, c, r := kubeVirtOnEnvtest(t, from,
		&k4allv1alpha1.KubeVirtSettings{FeatureGates: []string{gate, "VGPULiveMigration"}})
	reconcileKubeVirt(t, c, r)
	kubeVirtRuns(t, c, from)

	setComponent(t, c, "kubevirt", kubeVirtComponent(srv, "v1.10.0"))
	for range 2 {
		reconcileProbe(t, r)
		st := componentStatus(t, c, "kubevirt")
		if st.State != k4allv1alpha1.ComponentStateFailed || st.InstalledVersion != from ||
			!strings.Contains(st.Message, "not upgrading to v1.10.0") || !strings.Contains(st.Message, gate) {
			t.Fatalf("kubevirt is %s at %s (%s), want the upgrade refused", st.State, st.InstalledVersion, st.Message)
		}
	}
	assertList(t, c, "refused", kvGatesPath, []string{gate, "VGPULiveMigration"})

	setVirt(t, c, &k4allv1alpha1.KubeVirtSettings{FeatureGates: []string{"VGPULiveMigration"}})
	if res := reconcileProbe(t, r); res.RequeueAfter != upgradeStepInterval {
		t.Errorf("requeue after %s, want %s", res.RequeueAfter, upgradeStepInterval)
	}
	if st := componentStatus(t, c, "kubevirt"); st.State != k4allv1alpha1.ComponentStatePending ||
		st.InstalledVersion != from {
		t.Fatalf("kubevirt is %s at %s (%s), want it Pending on v1.9.1", st.State, st.InstalledVersion, st.Message)
	}
	assertList(t, c, "turned off first", kvGatesPath, []string{"VGPULiveMigration"})

	reconcileKubeVirt(t, c, r)
	if st := componentStatus(t, c, "kubevirt"); st.InstalledVersion != "v1.10.0" {
		t.Fatalf("kubevirt is at %s, want v1.10.0", st.InstalledVersion)
	}
	assertList(t, c, "v1.10.0", kvGatesPath, []string{"MDevVGPULiveMigration"})
	assertAnnotation(t, c, "v1.10.0", hooks.FeatureGatesAnnotation, "MDevVGPULiveMigration")

	// 1.10 runs, one VM is still on the virt-launcher of 1.9.
	kubeVirtRuns(t, c, "v1.10.0")
	outdatedVMs(t, c, 1)
	setVirt(t, c, &k4allv1alpha1.KubeVirtSettings{FeatureGates: []string{gate}})
	reconcileProbe(t, r)
	if st := componentStatus(t, c, "kubevirt"); st.State != k4allv1alpha1.ComponentStateFailed ||
		!strings.Contains(st.Message, "not applying v1.10.0") || !strings.Contains(st.Message, "1 running VMs") {
		t.Fatalf("kubevirt is %s (%s), want the gate refused until the VM is migrated", st.State, st.Message)
	}
	assertList(t, c, "a VM to migrate", kvGatesPath, []string{"MDevVGPULiveMigration"})

	outdatedVMs(t, c, 0)
	reconcileKubeVirt(t, c, r)
	assertList(t, c, "every VM migrated", kvGatesPath, []string{gate})
}

// An admin who set VGPULiveMigration in the CR is told that 1.10 ignores it,
// also with no KubeVirt settings in the ClusterConfig.
func TestReconcile_KubeVirt110ReportsTheOldVGPUGate(t *testing.T) {
	_, c, r := kubeVirtOnEnvtest(t, "v1.10.0", nil)
	reconcileKubeVirt(t, c, r)
	kubeVirtRuns(t, c, "v1.10.0")
	kubeVirtCR.patchByHand(t, c,
		`{"spec":{"configuration":{"developerConfiguration":{"featureGates":["VGPULiveMigration"]}}}}`)
	reconcileKubeVirt(t, c, r)
	assertKubeVirtSettings(t, c, "the old name", metav1.ConditionFalse, "RenamedGate")

	kubeVirtCR.patchByHand(t, c,
		`{"spec":{"configuration":{"developerConfiguration":{"featureGates":["MDevVGPULiveMigration"]}}}}`)
	reconcileKubeVirt(t, c, r)
	if cond := kubeVirtSettingsCondition(t, c); cond != nil {
		t.Errorf("the new name: KubeVirtSettings %s %s, want none", cond.Status, cond.Reason)
	}
}
