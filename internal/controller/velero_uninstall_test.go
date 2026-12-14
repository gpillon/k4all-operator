package controller

import (
	"context"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// veleroGroup is the velero feature as the k4all release has it: Velero's
// chart, and Cellar's roles after it (hooks/testdata/release/velero.yaml).
func veleroGroup() map[string]k4allv1alpha1.ComponentSpec {
	return map[string]k4allv1alpha1.ComponentSpec{
		"velero": gatedComponent("velero", "velero"),
		"cellar": gatedComponent("cellar", "velero", "velero"),
	}
}

// veleroBackup is a Backup in ns, in phase.
func veleroBackup(ns, name, phase string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "velero.io/v1",
		"kind":       "Backup",
		"metadata":   map[string]interface{}{"name": name, "namespace": ns},
		"spec":       map[string]interface{}{},
		"status":     map[string]interface{}{"phase": phase},
	}}
}

// veleroReadyOn is the ClusterConfig's VeleroReady; nil when it has none.
func veleroReadyOn(t *testing.T, c client.Client) *metav1.Condition {
	t.Helper()
	cc := &k4allv1alpha1.ClusterConfig{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "k4all-cluster-config"}, cc); err != nil {
		t.Fatal(err)
	}
	return meta.FindStatusCondition(cc.Status.Conditions, k4allv1alpha1.ConditionVeleroReady)
}

// Velero turned off while a backup runs: velero refuses its uninstall, and
// Cellar, of the same gate, stays with it (the refusal tells the admin to
// look there); VeleroReady says Velero stays, and why, and the reconcile
// comes back at the refusal's pace. Once the backup is over, Cellar goes
// first, then Velero, and VeleroReady goes. The guard looks in the
// namespace the release gives velero: a Backup in another one (Velero
// never runs it) holds nothing.
func TestReconcile_VeleroGoesCellarFirstOnceNoBackupRuns(t *testing.T) {
	group := veleroGroup()
	velero := group["velero"]
	velero.Namespace = "velero-guard"
	group["velero"] = velero
	c, r := groupsOnEnvtest(t, group)
	withTestCRD(t, c, "velero.io_backups.yaml", "backups.velero.io")
	ensureNamespace(t, c, velero.Namespace)
	backup := veleroBackup(velero.Namespace, "nightly", "InProgress")
	createAll(t, c, backup, veleroBackup(metav1.NamespaceDefault, "stray", "InProgress"))
	deleted := recordDeletes(t, r)

	res := reconcileProbe(t, r)

	if len(*deleted) > 0 {
		t.Errorf("deleted %v while a backup runs, want nothing", *deleted)
	}
	cond := veleroReadyOn(t, c)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != k4allv1alpha1.ReasonVeleroUninstallRefused ||
		!strings.HasPrefix(cond.Message, "velero stays installed: uninstall refused: velero: Velero has work in progress") {
		t.Errorf("VeleroReady %+v, want False, UninstallRefused, with the refusal", cond)
	}
	if res.RequeueAfter != uninstallRefusedPollInterval {
		t.Errorf("RequeueAfter %s while the uninstall is refused, want %s", res.RequeueAfter, uninstallRefusedPollInterval)
	}
	for _, name := range []string{"velero", "cellar"} {
		st := componentStatus(t, c, name)
		if st.State != k4allv1alpha1.ComponentStateInstalled ||
			!strings.HasPrefix(st.Message, "uninstall refused: velero: Velero has work in progress (1 Backup: Backup velero-guard/nightly (InProgress))") {
			t.Errorf("%s: %s (%s), want Installed, refused by velero", name, st.State, st.Message)
		}
	}

	backup.Object["status"] = map[string]interface{}{"phase": "Completed"}
	if err := c.Update(context.Background(), backup); err != nil {
		t.Fatal(err)
	}
	reconcileProbe(t, r)

	if want := []string{"cellar", "velero"}; !slices.Equal(*deleted, want) {
		t.Fatalf("deleted %v, want %v", *deleted, want)
	}
	assertGone(t, c, "cellar", "velero")
	if cond := veleroReadyOn(t, c); cond != nil {
		t.Errorf("Velero off and uninstalled: VeleroReady %s (%s), want none", cond.Status, cond.Reason)
	}
}
