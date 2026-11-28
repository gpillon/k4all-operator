package hooks

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/testr"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
	"github.com/gpillon/k4all-operator/internal/operatorscheme"
)

// The guest bridge's manifest as Hangar v0.2.0's GitHub Release ships it
// (hangar-guest-bridge.yaml: .github/scripts/cluster-bundles.sh, which
// builds distribution/guest-bridge with kustomize).
var hangarGuestBridgeBundle = filepath.Join("testdata", "upstream", "hangar", "v0.2.0", "hangar-guest-bridge.yaml")

// hangarBundlesRelease serves the node agent's (v0.1.0) and the guest
// bridge's (v0.2.0) bundles with their namespace renamed ns, as GitHub serves
// the release assets: <version>/<file>. envtest never finishes deleting a
// namespace, so each test has its own.
func hangarBundlesRelease(t *testing.T, ns string) (agent, bridge k4allv1alpha1.ComponentSpec) {
	t.Helper()
	files := map[string]string{
		"/v0.1.0/hangar-node-agent.yaml":   hangarNodeAgentBundle,
		"/v0.2.0/hangar-guest-bridge.yaml": hangarGuestBridgeBundle,
	}
	bodies := map[string]string{}
	for path, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		bodies[path] = strings.ReplaceAll(string(raw), "hangar-system", ns)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := bodies[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	agent = k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeManifest, Version: "v0.1.0", FeatureGate: "virt",
		Source: srv.URL + "/{{ version }}/hangar-node-agent.yaml",
	}
	bridge = k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeManifest, Version: "v0.2.0", FeatureGate: "virt",
		Source: srv.URL + "/{{ version }}/hangar-guest-bridge.yaml",
	}
	return agent, bridge
}

// applyBundle applies the component's manifest as the reconciler does
// (engine.ManifestApplier, its URL templated), so both bundles apply their
// shared Namespace.
func applyBundle(t *testing.T, c client.Client, name string, spec k4allv1alpha1.ComponentSpec) {
	t.Helper()
	spec.Source = strings.ReplaceAll(spec.Source, "{{ version }}", spec.Version)
	if _, err := engine.NewManifestApplier(c, logr.Discard()).Apply(context.Background(), name, spec, nil); err != nil {
		t.Fatalf("apply %s: %v", name, err)
	}
}

// installGuestBridge applies the bridge's bundle and creates what its pods
// create (the certificate Secret, the Lease). The bundle's cluster-wide
// objects have the same names in every test: they go at the end of each,
// the APIService first, since without its server it breaks discovery for
// the tests after.
func installGuestBridge(t *testing.T, c client.Client, ns string, spec k4allv1alpha1.ComponentSpec) {
	t.Helper()
	_, cfg := envtestClient(t)
	t.Cleanup(func() { removeGuestBridgeClusterObjects(t, c, cfg) })
	applyBundle(t, c, "hangar-guest-bridge", spec)
	labels := map[string]string{"app.kubernetes.io/name": "hangar-guest-bridge", "app.kubernetes.io/part-of": "hangar"}
	for _, obj := range []client.Object{
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hangar-guest-bridge-tls", Labels: labels},
			Data: map[string][]byte{"ca.crt": []byte("ca")}},
		&coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hangar-guest-bridge", Labels: labels}},
	} {
		if err := c.Create(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
	}
}

// removeGuestBridgeClusterObjects deletes the bridge's cluster-wide objects,
// and waits until discovery is whole again: the tests after this one tell
// whether a namespace is empty from it.
func removeGuestBridgeClusterObjects(t *testing.T, c client.Client, cfg *rest.Config) {
	t.Helper()
	ctx := context.Background()
	defer waitForWholeDiscovery(t, cfg)
	as := guestBridgeAPIService()
	if err := c.Get(ctx, client.ObjectKeyFromObject(as), as); err == nil && len(as.GetFinalizers()) > 0 {
		as.SetFinalizers(nil)
		_ = c.Update(ctx, as)
	}
	for _, obj := range []client.Object{
		as,
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "hangar-guest-bridge"}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "hangar-guest-bridge"}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "hangar-guest-bridge:auth-delegator"}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system",
			Name: "hangar-guest-bridge:extension-apiserver-authentication-reader"}},
	} {
		_ = c.Delete(ctx, obj)
	}
}

// waitForWholeDiscovery waits until the API server lists every API group
// it serves, none stale.
func waitForWholeDiscovery(t *testing.T, cfg *rest.Config) {
	t.Helper()
	disco, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(discoverySettle)
	for {
		_, err := disco.ServerPreferredNamespacedResources()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("discovery still incomplete: %v", err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func guestBridgeAPIService() *unstructured.Unstructured {
	return newObject("apiregistration.k8s.io/v1", "APIService", "", "v1alpha1.subresources.hangar.magesgate.com")
}

func hangarGuestBridgeHook(t *testing.T, c client.Client) *HangarGuestBridgeHook {
	t.Helper()
	_, cfg := envtestClient(t)
	h := NewHangarGuestBridgeHook(c, testr.New(t))
	h.restConfig, h.settle, h.poll = cfg, discoverySettle, 200*time.Millisecond
	return h
}

// discoverySettle is how long the namespace checks of these tests wait: the
// API server lists the bridge's group, stale, for some seconds after its
// APIService is gone (in envtest, until its last discovery call to the
// Service, which has no pods, times out), and until then no namespace is
// known empty.
const discoverySettle = 60 * time.Second

// hangarAgentHookAfterTheBridge is the node agent's hook (hangarNodeAgentHook),
// its namespace check waiting as long as the bridge's.
func hangarAgentHookAfterTheBridge(t *testing.T, c client.Client) *HangarNodeAgentHook {
	t.Helper()
	h := hangarNodeAgentHook(t, c)
	h.settle = discoverySettle
	return h
}

// guestBridgeObjects are the bridge's objects in ns and the cluster: its
// bundle but the Namespace, and what its pods create.
func guestBridgeObjects(ns string) []client.Object {
	return []client.Object{
		guestBridgeAPIService(),
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hangar-guest-bridge"}},
		&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hangar-guest-bridge"}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hangar-guest-bridge"}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hangar-guest-bridge"}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hangar-guest-bridge"}},
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "hangar-guest-bridge"}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "hangar-guest-bridge"}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "hangar-guest-bridge:auth-delegator"}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system",
			Name: "hangar-guest-bridge:extension-apiserver-authentication-reader"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hangar-guest-bridge-tls"}},
		&coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hangar-guest-bridge"}},
	}
}

// Removal deletes the APIService before anything else, the DaemonSet and the
// Service behind it included: discovery never points at a server that is
// going away. Then the rest goes, what the bridge made itself too, and,
// with nothing else in it, the namespace.
func TestHangarGuestBridgeRemoval_DeletesTheAPIServiceFirst(t *testing.T) {
	c, cfg := envtestClient(t)
	ns := envtestNamespace("hangar-bridge-alone")
	_, spec := hangarBundlesRelease(t, ns)
	installGuestBridge(t, c, ns, spec)

	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: operatorscheme.New()})
	if err != nil {
		t.Fatal(err)
	}
	var deleted []string
	var servedAfter []string
	recording := interceptor.NewClient(watching, interceptor.Funcs{
		Delete: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			gvk, err := cl.GroupVersionKindFor(obj)
			if err != nil {
				return err
			}
			kind := gvk.Kind
			if kind != "APIService" && len(deleted) > 0 && exists(t, cl, guestBridgeAPIService()) {
				servedAfter = append(servedAfter, kind)
			}
			deleted = append(deleted, kind+" "+obj.GetName())
			return cl.Delete(ctx, obj, opts...)
		},
	})
	h := hangarGuestBridgeHook(t, recording)

	if err := h.Remove(context.Background(), spec, k4allv1alpha1.ClusterConfigSpec{}); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	if len(deleted) == 0 || deleted[0] != "APIService v1alpha1.subresources.hangar.magesgate.com" {
		t.Fatalf("deleted %v, want the APIService first", deleted)
	}
	if len(servedAfter) > 0 {
		t.Errorf("%v deleted while the APIService was still there", servedAfter)
	}
	for _, obj := range guestBridgeObjects(ns) {
		if exists(t, c, obj) {
			t.Errorf("%T %s left", obj, client.ObjectKeyFromObject(obj))
		}
	}
	if !deleting(t, c, ns) {
		t.Errorf("namespace %s kept, holding only what the bridge left", ns)
	}
}

// hangar-system holds both bundles. Removing the guest bridge keeps it, and
// the node agent in it; removing the node agent then deletes it.
func TestHangarGuestBridgeRemoval_KeepsTheNamespaceWhileTheNodeAgentIsInIt(t *testing.T) {
	c, _ := envtestClient(t)
	ns := envtestNamespace("hangar-bridge-first")
	agentSpec, bridgeSpec := hangarBundlesRelease(t, ns)
	applyBundle(t, c, "hangar-node-agent", agentSpec)
	installGuestBridge(t, c, ns, bridgeSpec)
	agentDaemonSet := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hangar-node-agent"}}

	if err := hangarGuestBridgeHook(t, c).Remove(context.Background(), bridgeSpec, k4allv1alpha1.ClusterConfigSpec{}); err != nil {
		t.Fatalf("Remove the guest bridge: %v", err)
	}
	if deleting(t, c, ns) {
		t.Fatalf("namespace %s deleted with the node agent in it", ns)
	}
	if !exists(t, c, agentDaemonSet) {
		t.Fatal("the node agent's DaemonSet was deleted with the guest bridge")
	}
	for _, obj := range guestBridgeObjects(ns) {
		if exists(t, c, obj) {
			t.Errorf("%T %s left", obj, client.ObjectKeyFromObject(obj))
		}
	}

	if err := hangarAgentHookAfterTheBridge(t, c).Remove(context.Background(), agentSpec, k4allv1alpha1.ClusterConfigSpec{}); err != nil {
		t.Fatalf("Remove the node agent: %v", err)
	}
	if !deleting(t, c, ns) {
		t.Errorf("namespace %s kept once neither bundle is in it", ns)
	}
}

// And the other way round: removing the node agent keeps the namespace, and
// the guest bridge serving in it; removing the bridge then deletes it.
func TestHangarNodeAgentRemoval_KeepsTheNamespaceWhileTheGuestBridgeIsInIt(t *testing.T) {
	c, _ := envtestClient(t)
	ns := envtestNamespace("hangar-agent-first")
	agentSpec, bridgeSpec := hangarBundlesRelease(t, ns)
	applyBundle(t, c, "hangar-node-agent", agentSpec)
	installGuestBridge(t, c, ns, bridgeSpec)

	if err := hangarAgentHookAfterTheBridge(t, c).Remove(context.Background(), agentSpec, k4allv1alpha1.ClusterConfigSpec{}); err != nil {
		t.Fatalf("Remove the node agent: %v", err)
	}
	if deleting(t, c, ns) {
		t.Fatalf("namespace %s deleted with the guest bridge in it", ns)
	}
	if exists(t, c, &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hangar-node-agent"}}) {
		t.Error("the node agent's DaemonSet left")
	}
	for _, obj := range guestBridgeObjects(ns) {
		if !exists(t, c, obj) {
			t.Errorf("%T %s deleted with the node agent", obj, client.ObjectKeyFromObject(obj))
		}
	}

	if err := hangarGuestBridgeHook(t, c).Remove(context.Background(), bridgeSpec, k4allv1alpha1.ClusterConfigSpec{}); err != nil {
		t.Fatalf("Remove the guest bridge: %v", err)
	}
	if !deleting(t, c, ns) {
		t.Errorf("namespace %s kept once neither bundle is in it", ns)
	}
}

// An APIService held by a finalizer is not gone yet: nothing else goes, and
// the error keeps the component for the next reconcile.
func TestHangarGuestBridgeRemoval_WaitsForTheAPIServiceToBeGone(t *testing.T) {
	c, _ := envtestClient(t)
	ns := envtestNamespace("hangar-bridge-held")
	_, spec := hangarBundlesRelease(t, ns)
	installGuestBridge(t, c, ns, spec)
	as := guestBridgeAPIService()
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(as), as); err != nil {
		t.Fatal(err)
	}
	as.SetFinalizers([]string{"example.com/hold"})
	if err := c.Update(context.Background(), as); err != nil {
		t.Fatal(err)
	}

	err := hangarGuestBridgeHook(t, c).Remove(context.Background(), spec, k4allv1alpha1.ClusterConfigSpec{})
	if err == nil || !strings.Contains(err.Error(), "still being deleted") {
		t.Fatalf("Remove = %v, want it to wait for the APIService", err)
	}
	for _, obj := range []client.Object{
		&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hangar-guest-bridge"}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "hangar-guest-bridge"}},
	} {
		if !exists(t, c, obj) {
			t.Errorf("%T %s deleted before the APIService was gone", obj, obj.GetName())
		}
	}
}

// Without its manifest the hook cannot tell the bridge's objects: nothing is
// deleted, the APIService included, and the error keeps the component.
func TestHangarGuestBridgeRemoval_KeepsEverythingWithoutItsManifest(t *testing.T) {
	c, _ := envtestClient(t)
	ns := envtestNamespace("hangar-bridge-offline")
	_, spec := hangarBundlesRelease(t, ns)
	installGuestBridge(t, c, ns, spec)
	spec.Version = "v9.9.9" // not served

	if err := hangarGuestBridgeHook(t, c).Remove(context.Background(), spec, k4allv1alpha1.ClusterConfigSpec{}); err == nil {
		t.Fatal("Remove without the manifest succeeded")
	}
	for _, obj := range guestBridgeObjects(ns) {
		if !exists(t, c, obj) {
			t.Errorf("%T %s deleted", obj, client.ObjectKeyFromObject(obj))
		}
	}
}

// The bridge sets the APIService's caBundle (a merge patch, its own field
// manager). The bundle has none: k4all's next apply of it keeps the bridge's
// caBundle and does not own the field.
func TestHangarGuestBridgeApply_LeavesTheCABundleToTheBridge(t *testing.T) {
	c, _ := envtestClient(t)
	ns := envtestNamespace("hangar-bridge-cabundle")
	_, spec := hangarBundlesRelease(t, ns)
	installGuestBridge(t, c, ns, spec)
	ca := []byte("-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n")
	patch := []byte(`{"spec":{"caBundle":"` + base64.StdEncoding.EncodeToString(ca) + `"}}`)
	if err := c.Patch(context.Background(), guestBridgeAPIService(), client.RawPatch(types.MergePatchType, patch),
		client.FieldOwner("hangar-guest-bridge")); err != nil {
		t.Fatal(err)
	}

	applyBundle(t, c, "hangar-guest-bridge", spec)

	as := guestBridgeAPIService()
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(as), as); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := unstructured.NestedString(as.Object, "spec", "caBundle"); got != base64.StdEncoding.EncodeToString(ca) {
		t.Errorf("caBundle %q after k4all's apply, want the bridge's", got)
	}
	for _, mf := range as.GetManagedFields() {
		if mf.Manager == engine.FieldManager && mf.FieldsV1 != nil &&
			strings.Contains(string(mf.FieldsV1.GetRawBytes()), "caBundle") {
			t.Errorf("k4all owns the caBundle: %s", mf.FieldsV1.GetRawBytes())
		}
	}
}

// The registry gives hangar-guest-bridge this hook: a Remover, and a Syncer
// for the APIService's availability.
func TestHangarGuestBridge_HasARemoverAndASyncer(t *testing.T) {
	hook := NewRegistry(fake.NewClientBuilder().Build(), logr.Discard()).Get("hangar-guest-bridge")
	if _, ok := hook.(Remover); !ok {
		t.Error("hangar-guest-bridge has no hook that removes it")
	}
	if _, ok := hook.(Syncer); !ok {
		t.Error("hangar-guest-bridge has no hook that syncs it")
	}
}

// apiServiceCluster is a fake cluster with the bridge's APIService, created
// at created, its Available condition (none when status is "").
func apiServiceCluster(t *testing.T, created time.Time, status, reason, message string, since time.Time) client.Client {
	t.Helper()
	s := operatorscheme.New()
	s.AddKnownTypeWithName(apiServiceGVK, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(apiServiceGVK.GroupVersion().WithKind("APIServiceList"), &unstructured.UnstructuredList{})
	as := guestBridgeAPIService()
	as.SetCreationTimestamp(metav1.NewTime(created))
	_ = unstructured.SetNestedMap(as.Object, map[string]interface{}{
		"namespace": "hangar-system", "name": "hangar-guest-bridge", "port": int64(443),
	}, "spec", "service")
	if status != "" {
		_ = unstructured.SetNestedSlice(as.Object, []interface{}{map[string]interface{}{
			"type": "Available", "status": status, "reason": reason, "message": message,
			"lastTransitionTime": since.UTC().Format(time.RFC3339),
		}}, "status", "conditions")
	}
	return fake.NewClientBuilder().WithScheme(s).WithObjects(as).Build()
}

func syncGuestBridge(t *testing.T, c client.Client, now time.Time) (time.Duration, error) {
	t.Helper()
	h := NewHangarGuestBridgeHook(c, logr.Discard())
	h.now = func() time.Time { return now }
	return h.Sync(context.Background(), k4allv1alpha1.ComponentSpec{}, k4allv1alpha1.ClusterConfigSpec{})
}

// An APIService that stays unavailable makes API discovery incomplete for the
// whole cluster: after 10 minutes the component's message says so, with the
// API server's reason and the Service to look at.
func TestHangarGuestBridgeSync_SaysWhenTheAPIServiceStaysUnavailable(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	c := apiServiceCluster(t, now.Add(-time.Hour), "False", "MissingEndpoints",
		`endpoints for service/hangar-guest-bridge in "hangar-system" have no addresses with port name "https"`,
		now.Add(-12*time.Minute-30*time.Second))

	_, err := syncGuestBridge(t, c, now)

	want := `APIService v1alpha1.subresources.hangar.magesgate.com unavailable for 12m (MissingEndpoints: ` +
		`endpoints for service/hangar-guest-bridge in "hangar-system" have no addresses with port name "https"): ` +
		`the cluster's API discovery is incomplete until it is back; see the pods behind Service hangar-system/hangar-guest-bridge`
	if err == nil || err.Error() != want {
		t.Fatalf("Sync = %v,\nwant %s", err, want)
	}
}

// Before the 10 minutes (a fresh install pulls the image, a rollout restarts
// the pods) it says nothing and comes back when they are up.
func TestHangarGuestBridgeSync_WaitsTenMinutesBeforeSayingSo(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		c    client.Client
	}{
		{"unavailable for 3 minutes", apiServiceCluster(t, now.Add(-time.Hour), "False", "MissingEndpoints", "", now.Add(-3*time.Minute))},
		{"no condition yet, created 3 minutes ago", apiServiceCluster(t, now.Add(-3*time.Minute), "", "", "", time.Time{})},
	} {
		after, err := syncGuestBridge(t, tc.c, now)
		if err != nil || after != 7*time.Minute {
			t.Errorf("%s: Sync = %v, %v; want nothing said, back in 7m", tc.name, after, err)
		}
	}
}

// An APIService Available, or not there, says nothing: the message of an
// earlier Sync is cleared.
func TestHangarGuestBridgeSync_SaysNothingWhileAvailable(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		c    client.Client
	}{
		{"Available", apiServiceCluster(t, now.Add(-time.Hour), "True", "Passed", "all checks passed", now.Add(-time.Hour))},
		{"not there", fake.NewClientBuilder().Build()},
	} {
		if after, err := syncGuestBridge(t, tc.c, now); err != nil || after != 0 {
			t.Errorf("%s: Sync = %v, %v; want nothing", tc.name, after, err)
		}
	}
}

// Unavailable since it was created, without a condition, for more than 10
// minutes: said too.
func TestHangarGuestBridgeSync_CountsFromCreationWithoutACondition(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	_, err := syncGuestBridge(t, apiServiceCluster(t, now.Add(-75*time.Minute), "", "", "", time.Time{}), now)
	if err == nil || !strings.Contains(err.Error(), "unavailable for 1h15m: ") {
		t.Fatalf("Sync = %v, want it unavailable for 1h15m", err)
	}
}
