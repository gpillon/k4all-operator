package hooks

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/gpillon/k4all-operator/internal/testcrd"
)

// The nudges of testcrd.Uninstall do not hide a CRD that something holds:
// the call fails and names it. Once nothing holds it, the call succeeds.
func TestUninstallCRDs_FailsWhileAFinalizerHoldsTheCRD(t *testing.T) {
	_, cfg := envtestClient(t)
	c, err := client.New(cfg, client.Options{}) // the scheme envtest adds the CRD kind to
	if err != nil {
		t.Fatal(err)
	}
	opts := envtest.CRDInstallOptions{
		Paths:              []string{filepath.Join("testdata", "crds", "velero.io_backups.yaml")},
		ErrorIfPathMissing: true,
	}
	crds, err := envtest.InstallCRDs(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	key := client.ObjectKeyFromObject(crds[0])
	setFinalizers := func(finalizers string) {
		t.Helper()
		crd := &apiextensionsv1.CustomResourceDefinition{}
		crd.Name = key.Name
		patch := client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"finalizers":`+finalizers+`}}`))
		if err := c.Patch(ctx, crd, patch); err != nil {
			t.Errorf("set the finalizers %s: %v", finalizers, err)
		}
	}
	setFinalizers(`["k4all.magesgate.com/test-hold"]`)

	err = testcrd.Uninstall(t, cfg, opts, 5*time.Second)
	if err == nil || !strings.Contains(err.Error(), key.Name) {
		t.Errorf("Uninstall of a held CRD: %v, want an error that names %s", err, key.Name)
	}
	held := &apiextensionsv1.CustomResourceDefinition{}
	if err := c.Get(ctx, key, held); err != nil {
		t.Fatalf("the held CRD: %v", err)
	}
	if held.Annotations[testcrd.NudgeAnnotation] == "" {
		t.Error("Uninstall did not nudge the CRD that stayed")
	}

	setFinalizers(`null`)
	if err := testcrd.Uninstall(t, cfg, opts, 30*time.Second); err != nil {
		t.Errorf("Uninstall once nothing holds the CRD: %v", err)
	}
}
