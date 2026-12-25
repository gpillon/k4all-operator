package hooks

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The reconcile with this hook runs in internal/controller, on a real API
// server (calico_pod_network_test.go).

func TestCalicoMutatesManifest_OnlyTheInstallation(t *testing.T) {
	h := NewCalicoHook(nil, logr.Discard())
	for _, tc := range []struct {
		apiVersion, kind, name string
		want                   bool
	}{
		{"operator.tigera.io/v1", "Installation", "default", true},
		{"operator.tigera.io/v1", "Installation", "overlay", false}, // laid over default by the tigera operator: an admin's
		{"operator.tigera.io/v1", "APIServer", "default", false},
		{"example.com/v1", "Installation", "default", false},
	} {
		obj := &unstructured.Unstructured{}
		obj.SetAPIVersion(tc.apiVersion)
		obj.SetKind(tc.kind)
		obj.SetName(tc.name)
		if got := h.MutatesManifest(obj); got != tc.want {
			t.Errorf("MutatesManifest(%s %s %s) = %t, want %t", tc.apiVersion, tc.kind, tc.name, got, tc.want)
		}
	}
}

// An Installation that cannot take the pod network is not applied without
// it.
func TestCalicoMutateManifest_ABrokenInstallationIsAnError(t *testing.T) {
	broken := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{"calicoNetwork": "none"},
	}}
	h := NewCalicoHook(nil, logr.Discard())
	if err := h.MutateManifest(context.Background(), k4allv1alpha1.ComponentSpec{}, k4allv1alpha1.ClusterConfigSpec{}, broken, nil); err == nil {
		t.Error("no error for a calicoNetwork that is no object")
	}
}
