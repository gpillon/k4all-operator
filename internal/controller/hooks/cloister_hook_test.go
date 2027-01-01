package hooks

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/testr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/operatorscheme"
	"github.com/gpillon/k4all-operator/internal/testcrd"
)

// withCloisterAPIs installs the CRDs the cloister hook reads for the test,
// and removes them when it ends, waiting until they are gone: the other
// tests of the package run without them.
func withCloisterAPIs(t *testing.T) client.Client {
	t.Helper()
	c, cfg := envtestClient(t)
	opts := envtest.CRDInstallOptions{
		Paths:              []string{filepath.Join("testdata", "crds", "cloister-cut-down.yaml")},
		ErrorIfPathMissing: true,
	}
	if _, err := envtest.InstallCRDs(cfg, opts); err != nil {
		t.Fatalf("install Cloister's CRDs: %v", err)
	}
	t.Cleanup(func() {
		if err := testcrd.Uninstall(t, cfg, opts, 30*time.Second); err != nil {
			t.Errorf("uninstall Cloister's CRDs: %v", err)
		}
	})
	return c
}

// createCloisterObject creates obj, its namespace first, and deletes it at
// the end of the test.
func createCloisterObject(t *testing.T, c client.Client, obj *unstructured.Unstructured) {
	t.Helper()
	if ns := obj.GetNamespace(); ns != "" {
		ensureNamespaceHooks(t, c, ns)
	}
	if err := c.Create(context.Background(), obj); err != nil {
		t.Fatalf("create %s %s: %v", obj.GetKind(), obj.GetName(), err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), obj) })
}

// Each component is refused while the clusters that need it exist: Cloister
// for a HostedCluster, the engine for a Cluster of Cluster API or a
// TenantControlPlane of Kamaji, whoever made them.
func TestCloisterHooks_RefuseTheUninstallWhileClustersExist(t *testing.T) {
	c := withCloisterAPIs(t)
	cloister, cloisterEngine := NewCloisterHook(c, logr.Discard()), NewCloisterEngineHook(c, logr.Discard())
	for _, tc := range []struct {
		name          string
		obj           *unstructured.Unstructured
		hook, another *CloisterHook
		want          string
	}{
		{"a HostedCluster", newObject("cloister.magesgate.com/v1alpha1", "HostedCluster", "", "demo"),
			cloister, cloisterEngine, "HostedCluster demo exists"},
		{"a Cluster of Cluster API", newObject("cluster.x-k8s.io/v1beta2", "Cluster", "cloister-demo", "demo"),
			cloisterEngine, cloister, "Cluster cloister-demo/demo exists"},
		{"a TenantControlPlane", newObject("kamaji.clastix.io/v1alpha1", "TenantControlPlane", "cloister-demo", "demo-cp"),
			cloisterEngine, cloister, "TenantControlPlane cloister-demo/demo-cp exists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			createCloisterObject(t, c, tc.obj)

			reason, err := tc.hook.UninstallBlocked(context.Background(), "the-component")
			if err != nil || !strings.HasPrefix(reason, tc.want+", and uninstalling the-component would") {
				t.Errorf("UninstallBlocked = %q, %v; want %q named", reason, err, tc.want)
			}
			if reason, err := tc.another.UninstallBlocked(context.Background(), "the-other"); reason != "" || err != nil {
				t.Errorf("the other component: %q, %v; want it not to refuse", reason, err)
			}

			if err := c.Delete(context.Background(), tc.obj); err != nil {
				t.Fatal(err)
			}
			if reason, err := tc.hook.UninstallBlocked(context.Background(), "the-component"); reason != "" || err != nil {
				t.Errorf("none left: %q, %v; want the uninstall to go on", reason, err)
			}
		})
	}
}

// A HostedCluster being deleted still holds Cloister, which takes its nodes
// and its control plane apart before it lets it go.
func TestCloisterHook_RefusesTheUninstallWhileAClusterIsBeingDeleted(t *testing.T) {
	c := withCloisterAPIs(t)
	hc := newObject("cloister.magesgate.com/v1alpha1", "HostedCluster", "", "demo")
	hc.SetFinalizers([]string{"cloister.magesgate.com/finalizer"})
	createCloisterObject(t, c, hc)
	if err := c.Delete(context.Background(), hc); err != nil {
		t.Fatal(err)
	}

	reason, err := NewCloisterHook(c, logr.Discard()).UninstallBlocked(context.Background(), CloisterComponent)
	if err != nil || !strings.Contains(reason, "HostedCluster demo exists") {
		t.Errorf("UninstallBlocked = %q, %v; want the HostedCluster named", reason, err)
	}

	hc.SetFinalizers(nil)
	if err := c.Patch(context.Background(), hc, client.RawPatch("application/merge-patch+json",
		[]byte(`{"metadata":{"finalizers":null}}`))); err != nil {
		t.Fatal(err)
	}
}

// Many clusters: the first ones named, the rest counted.
func TestCloisterHook_TheRefusalNamesAFewClusters(t *testing.T) {
	c := withCloisterAPIs(t)
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		createCloisterObject(t, c, newObject("cloister.magesgate.com/v1alpha1", "HostedCluster", "", name))
	}

	reason, err := NewCloisterHook(c, logr.Discard()).UninstallBlocked(context.Background(), CloisterComponent)

	if err != nil || !strings.Contains(reason, "HostedCluster e, 2 more exist, and uninstalling cloister would") {
		t.Errorf("UninstallBlocked = %q, %v; want 5 named and 2 counted", reason, err)
	}
}

// A cluster without Cloister's and the engine's CRDs has no hosted cluster.
func TestCloisterHooks_WithoutTheirCRDsNothingRefuses(t *testing.T) {
	c, _ := envtestClient(t)
	for name, h := range map[string]*CloisterHook{
		CloisterComponent:       NewCloisterHook(c, logr.Discard()),
		CloisterEngineComponent: NewCloisterEngineHook(c, logr.Discard()),
	} {
		if reason, err := h.UninstallBlocked(context.Background(), name); reason != "" || err != nil {
			t.Errorf("%s: %q, %v; want no refusal", name, reason, err)
		}
	}
}

// A machine that has begun to install needs the boot server to the end.
func TestCloisterBootHook_RefusesTheUninstallWhileAMachineInstalls(t *testing.T) {
	approval := newObject("k4all.cloister.magesgate.com/v1alpha1", "NodeApproval", "cloister-system", "worker-3")
	for name, tc := range map[string]struct {
		status  map[string]interface{}
		refused bool
	}{
		"not begun": {map[string]interface{}{"phase": "Accepted"}, false},
		"begun":     {map[string]interface{}{"phase": "Accepted", "fetchedAt": "2026-12-30T10:00:00Z"}, true},
		"installs":  {map[string]interface{}{"phase": "Installing", "fetchedAt": "2026-12-30T10:00:00Z"}, true},
		"installed": {map[string]interface{}{"phase": "Installed", "fetchedAt": "2026-12-30T10:00:00Z"}, false},
		"failed":    {map[string]interface{}{"phase": "Failed", "fetchedAt": "2026-12-30T10:00:00Z"}, false},
	} {
		obj := approval.DeepCopy()
		obj.Object["status"] = tc.status
		c := fake.NewClientBuilder().WithObjects(obj).Build()
		reason, err := NewCloisterBootHook(c, logr.Discard()).UninstallBlocked(context.Background(), CloisterBootComponent)
		if err != nil || (reason != "") != tc.refused || tc.refused && !strings.Contains(reason, "NodeApproval cloister-system/worker-3") {
			t.Errorf("%s: %q, %v; want refused %t", name, reason, err, tc.refused)
		}
	}
}

// cloisterBundle is cloister-cluster.yaml cut down to one object of each
// sort, in its order, with its namespace named ns.
func cloisterBundle(ns string) string {
	return strings.ReplaceAll(`apiVersion: v1
kind: Namespace
metadata:
  name: NS
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: cloister-gateway
  namespace: NS
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: hostedclusters.cloister.magesgate.com
spec:
  group: cloister.magesgate.com
  names: {kind: HostedCluster, listKind: HostedClusterList, plural: hostedclusters, singular: hostedcluster}
  scope: Cluster
  versions:
    - name: v1alpha1
      served: true
      storage: true
      schema:
        openAPIV3Schema:
          type: object
          x-kubernetes-preserve-unknown-fields: true
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: cloister-viewer
rules: []
---
apiVersion: v1
kind: Service
metadata:
  name: cloister-gateway
  namespace: NS
spec:
  ports:
    - port: 443
---
apiVersion: apiregistration.k8s.io/v1
kind: APIService
metadata:
  name: v1alpha1.gateway.cloister.magesgate.com
spec:
  group: gateway.cloister.magesgate.com
  version: v1alpha1
  groupPriorityMinimum: 1000
  versionPriority: 15
  service:
    name: cloister-gateway
    namespace: NS
`, "NS", ns)
}

// installedCloister is a cluster with Cloister's CRDs and the bundle of
// cloisterBundle(ns) applied, and the component that installed it.
func installedCloister(t *testing.T, ns string) (client.Client, k4allv1alpha1.ComponentSpec) {
	t.Helper()
	c := withCloisterAPIs(t)
	_, cfg := envtestClient(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v0.1.0/cloister-cluster.yaml" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(cloisterBundle(ns)))
	}))
	t.Cleanup(srv.Close)
	spec := k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeManifest, Version: "v0.1.0", FeatureGate: "cloister",
		Source: srv.URL + "/{{ version }}/cloister-cluster.yaml",
	}
	t.Cleanup(func() {
		for _, obj := range cloisterObjects(ns) {
			if obj.GetKind() != "Namespace" {
				_ = c.Delete(context.Background(), obj)
			}
		}
		waitForWholeDiscovery(t, cfg)
	})
	applyBundle(t, c, CloisterComponent, spec)
	return c, spec
}

// cloisterObjects are the objects of cloisterBundle(ns) but the CRD.
func cloisterObjects(ns string) []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		newObject("v1", "Namespace", "", ns),
		newObject("v1", "ServiceAccount", ns, "cloister-gateway"),
		newObject("rbac.authorization.k8s.io/v1", "ClusterRole", "", "cloister-viewer"),
		newObject("v1", "Service", ns, "cloister-gateway"),
		newObject("apiregistration.k8s.io/v1", "APIService", "", "v1alpha1.gateway.cloister.magesgate.com"),
	}
}

func hostedClustersCRD() *unstructured.Unstructured {
	return newObject("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", "hostedclusters.cloister.magesgate.com")
}

// The removal deletes what the manifest lists, the APIService before
// anything else and the namespace last, and keeps the CRD: a HostedCluster
// made after the guard looked must not go with it.
func TestCloisterRemoval_KeepsTheCRDs(t *testing.T) {
	ns := envtestNamespace("cloister-alone")
	c, spec := installedCloister(t, ns)
	late := newObject("cloister.magesgate.com/v1alpha1", "HostedCluster", "", "late")
	createCloisterObject(t, c, late)
	_, cfg := envtestClient(t)
	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: operatorscheme.New()})
	if err != nil {
		t.Fatal(err)
	}
	var deleted []string
	recording := interceptor.NewClient(watching, interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			deleted = append(deleted, obj.GetObjectKind().GroupVersionKind().Kind)
			return cl.Delete(ctx, obj, opts...)
		},
	})

	if err := NewCloisterHook(recording, testr.New(t)).Remove(context.Background(), spec, k4allv1alpha1.ClusterConfigSpec{}); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	if want := []string{"APIService", "Service", "ClusterRole", "ServiceAccount", "Namespace"}; !slices.Equal(deleted, want) {
		t.Errorf("deleted %v, want %v", deleted, want)
	}
	for _, obj := range cloisterObjects(ns) {
		if obj.GetKind() != "Namespace" && exists(t, c, obj) {
			t.Errorf("%s %s left", obj.GetKind(), obj.GetName())
		}
	}
	if !deleting(t, c, ns) {
		t.Errorf("namespace %s kept with nothing of an admin in it", ns)
	}
	if !exists(t, c, hostedClustersCRD()) || !exists(t, c, late) {
		t.Error("the HostedCluster's CRD was deleted, and the HostedClusters with it")
	}
}

// Machines registered in Cloister's namespace keep it: a Host has a
// finalizer only Cloister removes, so the namespace would never go, and the
// registration is the admin's. The rest goes.
func TestCloisterRemoval_KeepsTheNamespaceWithRegisteredMachines(t *testing.T) {
	ns := envtestNamespace("cloister-hosts")
	c, spec := installedCloister(t, ns)
	host := newObject("cloister.magesgate.com/v1alpha1", "Host", ns, "under-the-desk")
	createCloisterObject(t, c, host)

	if err := NewCloisterHook(c, testr.New(t)).Remove(context.Background(), spec, k4allv1alpha1.ClusterConfigSpec{}); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	if deleting(t, c, ns) {
		t.Errorf("namespace %s deleted with a Host in it", ns)
	}
	if !exists(t, c, host) {
		t.Error("the Host was deleted")
	}
	if exists(t, c, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "cloister-gateway"}}) {
		t.Error("the gateway's ServiceAccount left")
	}
}

// Without its manifest the hook cannot tell what is Cloister's: it deletes
// nothing and fails, and the component stays for the next reconcile.
func TestCloisterRemoval_WithoutTheManifestDeletesNothing(t *testing.T) {
	ns := envtestNamespace("cloister-offline")
	c, spec := installedCloister(t, ns)
	spec.Version = "v0.0.0"

	if err := NewCloisterHook(c, testr.New(t)).Remove(context.Background(), spec, k4allv1alpha1.ClusterConfigSpec{}); err == nil {
		t.Error("Remove succeeded without the manifest")
	}

	for _, obj := range cloisterObjects(ns) {
		if !exists(t, c, obj) {
			t.Errorf("%s %s deleted", obj.GetKind(), obj.GetName())
		}
	}
}
