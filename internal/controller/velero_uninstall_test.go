package controller

import (
	"context"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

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

// Velero turned off while a backup runs: velero refuses its uninstall, and
// Cellar, of the same gate, stays with it (the refusal tells the admin to
// look there). Once the backup is over, Cellar goes first, then Velero.
func TestReconcile_VeleroGoesCellarFirstOnceNoBackupRuns(t *testing.T) {
	c, r := groupsOnEnvtest(t, veleroGroup())
	withTestCRD(t, c, "velero.io_backups.yaml", "backups.velero.io")
	backup := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "velero.io/v1",
		"kind":       "Backup",
		"metadata":   map[string]interface{}{"name": "nightly", "namespace": metav1.NamespaceDefault},
		"spec":       map[string]interface{}{},
		"status":     map[string]interface{}{"phase": "InProgress"},
	}}
	createAll(t, c, backup)
	deleted := recordDeletes(t, r)

	reconcileProbe(t, r)

	if len(*deleted) > 0 {
		t.Errorf("deleted %v while a backup runs, want nothing", *deleted)
	}
	for _, name := range []string{"velero", "cellar"} {
		st := componentStatus(t, c, name)
		if st.State != k4allv1alpha1.ComponentStateInstalled ||
			!strings.HasPrefix(st.Message, "uninstall refused: velero: Velero has work in progress (1 Backup: Backup default/nightly (InProgress))") {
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
}
