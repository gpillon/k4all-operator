package controller

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/crdcompat"
	"github.com/gpillon/k4all-operator/internal/migrations"
)

// v07ClusterConfigs is an API server of its own with the CRDs, that of the
// ClusterConfig changed by older to what k4all-operator v0.7 had. upgrade
// brings today's. (Not the shared one: its other tests need today's CRD.)
func v07ClusterConfigs(t *testing.T, older func(spec apiextensionsv1.JSONSchemaProps)) (c client.Client, upgrade func()) {
	t.Helper()
	envtestConfig(t) // skips without envtest
	crds, err := crdcompat.CRDsIn(filepath.Join("..", "..", "config", "crd", "bases"))
	if err != nil {
		t.Fatal(err)
	}
	install := make([]*apiextensionsv1.CustomResourceDefinition, 0, len(crds))
	var today *apiextensionsv1.CustomResourceDefinition
	for i := range crds {
		crd := &crds[i]
		if crd.Spec.Names.Kind == "ClusterConfig" {
			today = crd.DeepCopy()
			older(crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"])
		}
		install = append(install, crd)
	}
	env := &envtest.Environment{CRDs: install}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	s := gateScheme(t)
	if err := apiextensionsv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if c, err = client.New(cfg, client.Options{Scheme: s}); err != nil {
		t.Fatal(err)
	}
	return c, func() {
		t.Helper()
		live := &apiextensionsv1.CustomResourceDefinition{}
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(today), live); err != nil {
			t.Fatal(err)
		}
		live.Spec = today.Spec
		if err := c.Update(context.Background(), live); err != nil {
			t.Fatal(err)
		}
	}
}

// A ClusterConfig stored with ha.type keepalived, when the CRD loses the
// value: the operator's writes go through, spec and status, it says what to
// do and reconciles the rest; kube-vip clears it.
func TestReconcile_AStoredKeepalivedIsReportedAndLeftAlone(t *testing.T) {
	c, upgrade := v07ClusterConfigs(t, func(spec apiextensionsv1.JSONSchemaProps) {
		ha := spec.Properties["cluster"].Properties["ha"]
		typ := ha.Properties["type"]
		typ.Enum = append(typ.Enum, apiextensionsv1.JSON{Raw: []byte(`"keepalived"`)})
		ha.Properties["type"] = typ
	})
	ctx := context.Background()
	config := &k4allv1alpha1.ClusterConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "k4all-cluster-config"},
		Spec: k4allv1alpha1.ClusterConfigSpec{
			Networking: k4allv1alpha1.NetworkingConfig{CNI: k4allv1alpha1.CNIConfig{Type: "calico"}},
			Cluster:    k4allv1alpha1.ControlPlaneConfig{HA: haOf(haKeepalived, "auto")},
		},
	}
	createAll(t, c, config, &k4allv1alpha1.ReleaseManifest{
		ObjectMeta: metav1.ObjectMeta{Name: "k4all"},
		Spec: k4allv1alpha1.ReleaseManifestSpec{Components: map[string]k4allv1alpha1.ComponentSpec{
			// The migrations are due, and nothing is installed.
			"traefik": {Type: k4allv1alpha1.ComponentTypeHelm, Version: "1", Management: k4allv1alpha1.ComponentManagementUnmanaged},
		}},
	})
	upgrade()
	err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 30*time.Second, true, func(context.Context) (bool, error) {
		other := config.DeepCopy()
		other.ObjectMeta = metav1.ObjectMeta{Name: "new"}
		err := c.Create(ctx, other, client.DryRunAll)
		return apierrors.IsInvalid(err), nil
	})
	if err != nil {
		t.Fatal("a new ClusterConfig with keepalived is still accepted")
	}

	r := &ReleaseReconciler{Client: c, Scheme: c.Scheme(), Log: logr.Discard()}
	reconcile := func() *k4allv1alpha1.ClusterConfig {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "k4all"}}); err != nil {
			t.Fatalf("Reconcile: %v", err)
		}
		got := &k4allv1alpha1.ClusterConfig{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(config), got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	for range 2 {
		got := reconcile()
		cond := meta.FindStatusCondition(got.Status.Conditions, k4allv1alpha1.ConditionUnsupportedHA)
		if cond == nil || cond.Status != metav1.ConditionTrue || !strings.Contains(cond.Message, "wiki/Keepalived-to-kube-vip") {
			t.Fatalf("UnsupportedHA = %+v, want True with the guide", cond)
		}
		if got.Spec.Cluster.HA != config.Spec.Cluster.HA {
			t.Errorf("ha = %+v, want it as it was", got.Spec.Cluster.HA)
		}
		// The migrations write the spec.
		if got.Annotations[migrations.AppliedAnnotation] == "" {
			t.Error("the migrations did not run")
		}
	}

	got := reconcile()
	got.Spec.Cluster.HA.Type = haKubeVIP
	if err := c.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	if cond := meta.FindStatusCondition(reconcile().Status.Conditions, k4allv1alpha1.ConditionUnsupportedHA); cond != nil {
		t.Errorf("on kube-vip: UnsupportedHA %s, want none", cond.Status)
	}
}
