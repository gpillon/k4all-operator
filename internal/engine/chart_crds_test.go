package engine

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// A CRD that the API server never serves ends the apply after a limit in time,
// with the API server's own reason.
func TestWaitEstablished_EndsAndSaysWhy(t *testing.T) {
	crd := func(conditions ...interface{}) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
			"metadata": map[string]interface{}{"name": "routes.chartcrds.test"},
			"status":   map[string]interface{}{"conditions": conditions},
		}}
	}
	h := NewHelmInstaller(nil, logr.Discard())
	h.crdsWait = 20 * time.Millisecond

	refused := crd(map[string]interface{}{"type": "NamesAccepted", "status": "False", "message": `"Route" is already in use`})
	h.client = fake.NewClientBuilder().WithObjects(refused).Build()
	err := h.waitEstablished(context.Background(), []*unstructured.Unstructured{refused})
	if err == nil || !strings.Contains(err.Error(), `routes.chartcrds.test ("Route" is already in use)`) {
		t.Errorf("error %v, want one that names the CRD and says why", err)
	}

	served := crd(map[string]interface{}{"type": "Established", "status": "True"})
	if err := h.waitEstablished(context.Background(), []*unstructured.Unstructured{served}); err != nil {
		t.Errorf("a CRD that is served: %v", err)
	}
}
