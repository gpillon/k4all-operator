package controller

import (
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// cloisterComponents is the cloister feature as the k4all release has it:
// the engine, and Cloister on top of it.
func cloisterComponents() map[string]k4allv1alpha1.ComponentSpec {
	return map[string]k4allv1alpha1.ComponentSpec{
		"cloister-engine": gatedComponent("cloister-engine", "cloister"),
		"cloister":        gatedComponent("cloister", "cloister", "cloister-engine"),
	}
}

// Cloister turned off while a hosted cluster exists: cloister refuses its
// uninstall, and the engine, of the same gate, stays with it, though nothing
// of its own holds it here. Once the cluster is deleted Cloister goes first,
// then the engine, each through its built-in Remover.
func TestReconcile_CloisterGoesBeforeItsEngineOnceNoHostedClusterIsLeft(t *testing.T) {
	c, r := groupsOnEnvtest(t, cloisterComponents())
	withTestCRD(t, c, "cloister-cut-down.yaml", "hostedclusters.cloister.magesgate.com")
	hosted := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "cloister.magesgate.com/v1alpha1",
		"kind":       "HostedCluster",
		"metadata":   map[string]interface{}{"name": "demo"},
	}}
	createAll(t, c, hosted)
	deleted := recordDeletes(t, r)
	for name := range cloisterComponents() {
		builtInRemover(t, r, name)
	}

	res := reconcileProbe(t, r)

	if len(*deleted) > 0 {
		t.Errorf("deleted %v while a hosted cluster exists, want nothing", *deleted)
	}
	if res.RequeueAfter != uninstallRefusedPollInterval {
		t.Errorf("RequeueAfter %s while the uninstall is refused, want %s", res.RequeueAfter, uninstallRefusedPollInterval)
	}
	for name := range cloisterComponents() {
		st := componentStatus(t, c, name)
		if st.State != k4allv1alpha1.ComponentStateInstalled ||
			!strings.HasPrefix(st.Message, "uninstall refused: cloister: HostedCluster demo exists") {
			t.Errorf("%s: %s (%s), want Installed, refused by cloister", name, st.State, st.Message)
		}
	}

	if err := deleteNow(c, hosted); err != nil {
		t.Fatal(err)
	}
	reconcileProbe(t, r)

	if want := []string{"cloister", "cloister-engine"}; !slices.Equal(*deleted, want) {
		t.Fatalf("deleted %v, want %v", *deleted, want)
	}
	assertGone(t, c, "cloister", "cloister-engine")
}
