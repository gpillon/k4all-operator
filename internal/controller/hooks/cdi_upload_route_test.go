package hooks_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

const (
	uploadIngressIP     = "10.11.12.20"
	uploadHost          = "cdi-uploadproxy." + uploadIngressIP + ".nip.io"
	uploadTransportRef  = "cdi-cdi-uploadproxy@kubernetescrd"
	transportAnnotation = "traefik.ingress.kubernetes.io/service.serverstransport"
	// adminUploadIngress names an Ingress of the admin's to the proxy.
	adminUploadIngress = "upload"
)

var (
	serversTransportGVK = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "ServersTransport"}
	cdiConfigGVK        = schema.GroupVersionKind{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "CDIConfig"}
	uploadKey           = types.NamespacedName{Namespace: "cdi", Name: "cdi-uploadproxy"}
	cdiSpec             = k4allv1alpha1.ComponentSpec{Type: "manifest", Version: "v1.66.1", Namespace: "cdi"}
)

// uploadScheme is the operator's scheme with the kinds the CDI hook reads
// that it has no Go types for: Traefik's ServersTransport, CDI's CDIConfig.
func uploadScheme() *runtime.Scheme {
	s := dashboardScheme()
	for _, gvk := range []schema.GroupVersionKind{serversTransportGVK, cdiConfigGVK} {
		s.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		s.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	return s
}

// uploadProxyService is the Service cdi-operator creates for the proxy.
func uploadProxyService() *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "cdi", Name: "cdi-uploadproxy",
			Labels: map[string]string{"app.kubernetes.io/managed-by": "cdi-operator"}},
		Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 443}}},
	}
}

// cdiConfig is CDI's CDIConfig, with override as uploadProxyURLOverride
// when not "".
func cdiConfig(override string) *unstructured.Unstructured {
	cfg := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{}}}
	cfg.SetGroupVersionKind(cdiConfigGVK)
	cfg.SetName("config")
	if override != "" {
		_ = unstructured.SetNestedField(cfg.Object, override, "spec", "uploadProxyURLOverride")
	}
	return cfg
}

// legacyUploadIngress is the Ingress k4all 1.x applied
// (cdi-ingress-routes.yaml, hosts patched by setup-feature-virt.sh), as a
// cluster restored from 1.x keeps it.
func legacyUploadIngress() *networkingv1.Ingress {
	class := "nginx"
	pathType := networkingv1.PathTypePrefix
	rule := func(host string) networkingv1.IngressRule {
		return networkingv1.IngressRule{Host: host, IngressRuleValue: networkingv1.IngressRuleValue{
			HTTP: &networkingv1.HTTPIngressRuleValue{Paths: []networkingv1.HTTPIngressPath{{
				Path: "/", PathType: &pathType,
				Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{
					Name: "cdi-uploadproxy", Port: networkingv1.ServiceBackendPort{Number: 443}}},
			}}},
		}}
	}
	return &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Namespace: "cdi", Name: "cdi-uploadproxy", Annotations: map[string]string{
			"nginx.ingress.kubernetes.io/backend-protocol":     "HTTPS",
			"nginx.ingress.kubernetes.io/ssl-passthrough":      "true",
			"nginx.ingress.kubernetes.io/proxy-body-size":      "0",
			"kubectl.kubernetes.io/last-applied-configuration": `{"kind":"Ingress"}`,
		}},
		Spec: networkingv1.IngressSpec{IngressClassName: &class, Rules: []networkingv1.IngressRule{
			rule("cdi-uploadproxy.192.168.6.10.nip.io"), rule("cdi-uploadproxy.k4all.example.com"),
		}},
	}
}

// movedUploadIngress is 1.x's Ingress moved to class traefik by hand, as on
// a restored cluster moved off ingress-nginx before k4all had Traefik
// (#53): a marker, the redirect Middleware, the NGINX annotations kept.
func movedUploadIngress() *networkingv1.Ingress {
	ing := legacyUploadIngress()
	ing.Annotations["k4all.magesgate.com/migrated-from-class"] = *ing.Spec.IngressClassName
	class := "traefik"
	ing.Spec.IngressClassName = &class
	redirect := redirectMiddleware()
	ing.Annotations[middlewareAnnotation] = redirect.GetNamespace() + "-" + redirect.GetName() + "@kubernetescrd"
	return ing
}

// uploadCluster is a fake cluster on Traefik with a dedicated ingress IP,
// CDI's upload proxy Service and CDIConfig, and objs.
func uploadCluster(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	all := make([]client.Object, 0, 3+len(objs))
	all = append(all, traefikIngressClass("traefik"), uploadProxyService(), cdiConfig(""))
	return fake.NewClientBuilder().WithScheme(uploadScheme()).WithObjects(append(all, objs...)...).Build()
}

// syncCDI runs the CDI hook's Sync with config.
func syncCDI(t *testing.T, c client.Client, config k4allv1alpha1.ClusterConfigSpec) (time.Duration, error) {
	t.Helper()
	syncer, ok := hooks.NewRegistry(c, logr.Discard()).Get("cdi").(hooks.Syncer)
	if !ok {
		t.Fatal("the cdi hook is not a Syncer")
	}
	return syncer.Sync(context.Background(), cdiSpec, config)
}

func mustSyncCDI(t *testing.T, c client.Client, config k4allv1alpha1.ClusterConfigSpec) {
	t.Helper()
	if after, err := syncCDI(t, c, config); err != nil || after != 0 {
		t.Fatalf("Sync = %v, %v; want 0, nil", after, err)
	}
}

func getUploadIngress(t *testing.T, c client.Client) (*networkingv1.Ingress, bool) {
	t.Helper()
	ing := &networkingv1.Ingress{}
	err := c.Get(context.Background(), uploadKey, ing)
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return ing, true
}

func getUploadTransport(t *testing.T, c client.Client) (*unstructured.Unstructured, bool) {
	t.Helper()
	st := &unstructured.Unstructured{}
	st.SetGroupVersionKind(serversTransportGVK)
	err := c.Get(context.Background(), uploadKey, st)
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return st, true
}

func uploadServiceAnnotation(t *testing.T, c client.Client) string {
	t.Helper()
	svc := &corev1.Service{}
	if err := c.Get(context.Background(), uploadKey, svc); err != nil {
		t.Fatal(err)
	}
	return svc.Annotations[transportAnnotation]
}

// expectPublished checks the route the hook writes: the Ingress on host,
// the ServersTransport, and the Service naming it.
// hostsOf are the hosts of ing's rules, in order.
func hostsOf(ing *networkingv1.Ingress) []string {
	hosts := make([]string, 0, len(ing.Spec.Rules))
	for _, rule := range ing.Spec.Rules {
		hosts = append(hosts, rule.Host)
	}
	return hosts
}

func expectPublished(t *testing.T, c client.Client, host string, others ...string) {
	t.Helper()
	ing, ok := getUploadIngress(t, c)
	if !ok {
		t.Fatal("no Ingress cdi/cdi-uploadproxy")
	}
	if ing.Labels["app.kubernetes.io/managed-by"] != "k4all-operator" {
		t.Errorf("labels = %v, want managed-by k4all-operator", ing.Labels)
	}
	if ing.Spec.IngressClassName == nil || *ing.Spec.IngressClassName != "traefik" {
		t.Errorf("class = %v, want traefik", ing.Spec.IngressClassName)
	}
	if got := ing.Annotations["traefik.ingress.kubernetes.io/router.entrypoints"]; got != "websecure" {
		t.Errorf("entry points = %q, want websecure only", got)
	}
	if got := ing.Annotations["traefik.ingress.kubernetes.io/router.tls"]; got != "true" {
		t.Errorf("router.tls = %q, want true", got)
	}
	if got, want := hostsOf(ing), append([]string{host}, others...); !slices.Equal(got, want) {
		t.Fatalf("rules on %v, want on %v", got, want)
	}
	paths := ing.Spec.Rules[0].HTTP.Paths
	if len(paths) != 1 || paths[0].Path != "/" || paths[0].Backend.Service == nil ||
		paths[0].Backend.Service.Name != "cdi-uploadproxy" || paths[0].Backend.Service.Port.Number != 443 {
		t.Errorf("paths = %+v, want / to cdi-uploadproxy:443", paths)
	}
	st, ok := getUploadTransport(t, c)
	if !ok {
		t.Fatal("no ServersTransport cdi/cdi-uploadproxy")
	}
	if skip, _, _ := unstructured.NestedBool(st.Object, "spec", "insecureSkipVerify"); !skip {
		t.Errorf("ServersTransport spec = %v, want insecureSkipVerify", st.Object["spec"])
	}
	if st.GetLabels()["app.kubernetes.io/managed-by"] != "k4all-operator" {
		t.Errorf("ServersTransport labels = %v, want managed-by k4all-operator", st.GetLabels())
	}
	if got := uploadServiceAnnotation(t, c); got != uploadTransportRef {
		t.Errorf("Service %s = %q, want %q", transportAnnotation, got, uploadTransportRef)
	}
}

func TestCDISync_PublishesTheUploadProxy(t *testing.T) {
	c := uploadCluster(t)
	mustSyncCDI(t, c, traefikOn(uploadIngressIP))
	expectPublished(t, c, uploadHost)
}

// An installed CDI is synced at every reconcile: once in place, the route
// is not written again.
func TestCDISync_WritesNothingWhenInPlace(t *testing.T) {
	c := uploadCluster(t)
	mustSyncCDI(t, c, traefikOn(uploadIngressIP))
	ing, _ := getUploadIngress(t, c)
	st, _ := getUploadTransport(t, c)

	mustSyncCDI(t, c, traefikOn(uploadIngressIP))

	again, _ := getUploadIngress(t, c)
	stAgain, _ := getUploadTransport(t, c)
	if again.ResourceVersion != ing.ResourceVersion || stAgain.GetResourceVersion() != st.GetResourceVersion() {
		t.Errorf("written again: Ingress %s -> %s, ServersTransport %s -> %s",
			ing.ResourceVersion, again.ResourceVersion, st.GetResourceVersion(), stAgain.GetResourceVersion())
	}
}

// Rules others add after the operator's, on other hosts, are theirs: kept,
// and nothing is written. One on the operator's host goes.
func TestCDISync_KeepsTheRulesOthersAdd(t *testing.T) {
	c := uploadCluster(t)
	mustSyncCDI(t, c, traefikOn(uploadIngressIP))
	ing, _ := getUploadIngress(t, c)
	added := *ing.Spec.Rules[0].DeepCopy()
	added.Host = "uploads.k4all.example.com"
	ing.Spec.Rules = append(ing.Spec.Rules, added)
	if err := c.Update(context.Background(), ing); err != nil {
		t.Fatal(err)
	}
	ing, _ = getUploadIngress(t, c)

	mustSyncCDI(t, c, traefikOn(uploadIngressIP))

	expectIngressUnchanged(t, c, ing)

	twice := *ing.Spec.Rules[0].DeepCopy()
	ing.Spec.Rules = append(ing.Spec.Rules, twice)
	if err := c.Update(context.Background(), ing); err != nil {
		t.Fatal(err)
	}
	mustSyncCDI(t, c, traefikOn(uploadIngressIP))
	expectPublished(t, c, uploadHost, "uploads.k4all.example.com")
}

// The host follows the ingress domain (k4all ADR-0013), as the dashboard's.
func TestCDISync_TheHostFollowsTheIngressDomain(t *testing.T) {
	c := uploadCluster(t)
	mustSyncCDI(t, c, traefikOn(uploadIngressIP))
	mustSyncCDI(t, c, traefikOn("10.11.12.21"))
	expectPublished(t, c, "cdi-uploadproxy.10.11.12.21.nip.io")
	mustSyncCDI(t, c, onDomain(traefikOn("10.11.12.21"), "apps.example.com"))
	expectPublished(t, c, "cdi-uploadproxy.apps.example.com")
}

// The operator owns the rules and the class of its Ingress; what others add
// to it (a certificate's TLS entry, cert-manager's annotation) stays.
func TestCDISync_PutsBackItsRulesAndKeepsWhatOthersAdd(t *testing.T) {
	c := uploadCluster(t)
	mustSyncCDI(t, c, traefikOn(uploadIngressIP))
	ing, _ := getUploadIngress(t, c)
	other := "nginx"
	ing.Spec.IngressClassName = &other
	ing.Spec.Rules[0].Host = "elsewhere.example.com"
	ing.Annotations["cert-manager.io/cluster-issuer"] = "lab"
	ing.Spec.TLS = []networkingv1.IngressTLS{{Hosts: []string{uploadHost}, SecretName: "upload-tls"}}
	if err := c.Update(context.Background(), ing); err != nil {
		t.Fatal(err)
	}

	mustSyncCDI(t, c, traefikOn(uploadIngressIP))

	expectPublished(t, c, uploadHost)
	ing, _ = getUploadIngress(t, c)
	if ing.Annotations["cert-manager.io/cluster-issuer"] != "lab" {
		t.Errorf("annotations = %v, want cert-manager's kept", ing.Annotations)
	}
	if len(ing.Spec.TLS) != 1 || ing.Spec.TLS[0].SecretName != "upload-tls" {
		t.Errorf("tls = %+v, want the admin's kept", ing.Spec.TLS)
	}
}

// uploadProxyURLOverride is the admin's choice of address: the operator
// publishes nothing, and removes the Ingress it wrote. How Traefik reaches
// the proxy stays, for any route of the admin's on it.
func TestCDISync_StepsBackForUploadProxyURLOverride(t *testing.T) {
	c := uploadCluster(t)
	mustSyncCDI(t, c, traefikOn(uploadIngressIP))
	cfg := cdiConfig("upload.example.com")
	live := cdiConfig("")
	if err := c.Get(context.Background(), types.NamespacedName{Name: "config"}, live); err != nil {
		t.Fatal(err)
	}
	cfg.SetResourceVersion(live.GetResourceVersion())
	if err := c.Update(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}

	mustSyncCDI(t, c, traefikOn(uploadIngressIP))

	if _, ok := getUploadIngress(t, c); ok {
		t.Error("the operator's Ingress is still there with uploadProxyURLOverride set")
	}
	if _, ok := getUploadTransport(t, c); !ok {
		t.Error("the ServersTransport was removed")
	}
	if got := uploadServiceAnnotation(t, c); got != uploadTransportRef {
		t.Errorf("Service %s = %q, want %q kept", transportAnnotation, got, uploadTransportRef)
	}
}

// A cluster restored from k4all 1.x keeps the Ingress 1.x applied, under the
// same name: passed through, it hands the browser CDI's own certificate, on
// 1.x's host. k4all wrote it: on Traefik the operator takes it over.
func TestCDISync_TakesOverTheIngressOf1x(t *testing.T) {
	c := uploadCluster(t, legacyUploadIngress())
	before, _ := getUploadIngress(t, c)

	mustSyncCDI(t, c, traefikOn(uploadIngressIP))

	// 1.x's rule on its old ingress IP goes, the one on the node's FQDN
	// stays, after the operator's.
	expectPublished(t, c, uploadHost, "cdi-uploadproxy.k4all.example.com")
	after, _ := getUploadIngress(t, c)
	if after.UID != before.UID {
		t.Error("the 1.x Ingress was made again, not taken over")
	}
	for key := range after.Annotations {
		if strings.HasPrefix(key, "nginx.ingress.kubernetes.io/") || key == "kubectl.kubernetes.io/last-applied-configuration" {
			t.Errorf("annotation %s of 1.x kept", key)
		}
	}

	// Taken over, it is the operator's: the next Sync keeps the FQDN rule
	// and writes nothing.
	mustSyncCDI(t, c, traefikOn(uploadIngressIP))
	again, _ := getUploadIngress(t, c)
	if again.ResourceVersion != after.ResourceVersion {
		t.Errorf("written again: %s -> %s, rules on %v", after.ResourceVersion, again.ResourceVersion, hostsOf(again))
	}
}

// 1.x's Ingress moved to class traefik by hand was changed, so it is the
// admin's: left as it is, and it gives CDI its address. The Service's
// annotation lets Traefik reach the proxy for it too.
func TestCDISync_LeavesThe1xIngressMovedToTraefik(t *testing.T) {
	c := uploadCluster(t, movedUploadIngress())
	before, _ := getUploadIngress(t, c)

	mustSyncCDI(t, c, traefikOn(uploadIngressIP))

	expectIngressUnchanged(t, c, before)
	if got := uploadServiceAnnotation(t, c); got != uploadTransportRef {
		t.Errorf("Service %s = %q, want %q", transportAnnotation, got, uploadTransportRef)
	}
}

// When the admin chose another way (uploadProxyURLOverride, which may name
// one of 1.x's hosts, or an Ingress of their own), 1.x's Ingress stays as it
// is: the operator deletes only what it wrote.
func TestCDISync_KeepsTheIngressOf1xWhenTheAdminChose(t *testing.T) {
	for name, extra := range map[string][]client.Object{
		"uploadProxyURLOverride": nil,
		"the admin's Ingress":    {func() client.Object { i := legacyUploadIngress(); i.Name = adminUploadIngress; return i }()},
	} {
		t.Run(name, func(t *testing.T) {
			objs := append([]client.Object{traefikIngressClass("traefik"), uploadProxyService(), legacyUploadIngress()}, extra...)
			if extra == nil {
				objs = append(objs, cdiConfig("cdi-uploadproxy.k4all.example.com"))
			} else {
				objs = append(objs, cdiConfig(""))
			}
			c := fake.NewClientBuilder().WithScheme(uploadScheme()).WithObjects(objs...).Build()
			before, _ := getUploadIngress(t, c)

			mustSyncCDI(t, c, traefikOn(uploadIngressIP))

			expectIngressUnchanged(t, c, before)
		})
	}
}

// A 1.x Ingress the admin changed (here: no passthrough any more) is
// theirs: left as it is, and it gives CDI its address.
func TestCDISync_LeavesA1xIngressTheAdminChanged(t *testing.T) {
	changed := legacyUploadIngress()
	delete(changed.Annotations, "nginx.ingress.kubernetes.io/ssl-passthrough")
	c := uploadCluster(t, changed)
	before, _ := getUploadIngress(t, c)

	mustSyncCDI(t, c, traefikOn(uploadIngressIP))

	expectIngressUnchanged(t, c, before)
}

// Before Traefik's IngressClass, ingress-nginx still serves the 1.x
// Ingress: it stays.
func TestCDISync_KeepsTheIngressOf1xBeforeTraefik(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(uploadScheme()).
		WithObjects(uploadProxyService(), cdiConfig(""), legacyUploadIngress()).Build()
	before, _ := getUploadIngress(t, c)

	mustSyncCDI(t, c, traefikOn(uploadIngressIP))

	expectIngressUnchanged(t, c, before)
}

func expectIngressUnchanged(t *testing.T, c client.Client, before *networkingv1.Ingress) {
	t.Helper()
	after, ok := getUploadIngress(t, c)
	if !ok {
		t.Fatal("the Ingress was deleted")
	}
	if after.ResourceVersion != before.ResourceVersion || !reflect.DeepEqual(after.Spec, before.Spec) ||
		!reflect.DeepEqual(after.Annotations, before.Annotations) || !reflect.DeepEqual(after.Labels, before.Labels) {
		t.Errorf("the Ingress changed:\nbefore %+v\nafter  %+v", before, after)
	}
}

// Another Ingress that gives CDI an address (an admin's, under its own
// name) takes over: the operator removes its own and leaves the other.
func TestCDISync_StepsBackForAnotherIngress(t *testing.T) {
	c := uploadCluster(t)
	mustSyncCDI(t, c, traefikOn(uploadIngressIP))
	admins := legacyUploadIngress()
	admins.Name = adminUploadIngress
	if err := c.Create(context.Background(), admins); err != nil {
		t.Fatal(err)
	}

	mustSyncCDI(t, c, traefikOn(uploadIngressIP))

	if _, ok := getUploadIngress(t, c); ok {
		t.Error("the operator's Ingress is still there beside the admin's")
	}
	kept := &networkingv1.Ingress{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "cdi", Name: adminUploadIngress}, kept); err != nil {
		t.Fatalf("the admin's Ingress: %v", err)
	}

	// The admin's Ingress gone, the operator publishes again.
	if err := c.Delete(context.Background(), kept); err != nil {
		t.Fatal(err)
	}
	mustSyncCDI(t, c, traefikOn(uploadIngressIP))
	expectPublished(t, c, uploadHost)
}

// CDI takes no address from a rule without a host: such an Ingress does not
// stop the operator.
func TestCDISync_AnIngressWithoutAHostDoesNotCount(t *testing.T) {
	noHost := legacyUploadIngress()
	noHost.Name = "no-host"
	noHost.Spec.Rules = noHost.Spec.Rules[:1]
	noHost.Spec.Rules[0].Host = ""
	c := uploadCluster(t, noHost)

	mustSyncCDI(t, c, traefikOn(uploadIngressIP))

	expectPublished(t, c, uploadHost)
}

// Before Traefik's IngressClass (a new cluster where CDI comes first, a
// cluster restored from 1.x) the hook writes nothing; once it is there, the
// next Sync publishes the route.
func TestCDISync_NothingBeforeTraefikThenTheRoute(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(uploadScheme()).
		WithObjects(uploadProxyService(), cdiConfig("")).Build()

	mustSyncCDI(t, c, traefikOn(uploadIngressIP))

	if _, ok := getUploadIngress(t, c); ok {
		t.Error("an Ingress before Traefik's IngressClass")
	}
	if _, ok := getUploadTransport(t, c); ok {
		t.Error("a ServersTransport before Traefik's IngressClass")
	}
	if got := uploadServiceAnnotation(t, c); got != "" {
		t.Errorf("Service annotated before Traefik's IngressClass: %q", got)
	}

	if err := c.Create(context.Background(), traefikIngressClass("traefik")); err != nil {
		t.Fatal(err)
	}
	mustSyncCDI(t, c, traefikOn(uploadIngressIP))
	expectPublished(t, c, uploadHost)
}

// When Traefik goes (its IngressClass removed), the operator's Ingress goes
// too: nothing serves it, and CDI would give its host to clients.
func TestCDISync_RemovesItsIngressWhenTraefikGoes(t *testing.T) {
	c := uploadCluster(t)
	mustSyncCDI(t, c, traefikOn(uploadIngressIP))
	expectPublished(t, c, uploadHost)

	if err := c.Delete(context.Background(), traefikIngressClass("traefik")); err != nil {
		t.Fatal(err)
	}
	mustSyncCDI(t, c, traefikOn(uploadIngressIP))

	if _, ok := getUploadIngress(t, c); ok {
		t.Error("the operator's Ingress is still there without Traefik")
	}
}

// Without an ingress IP (no dedicated IP, no node) there is no host to name.
func TestCDISync_NothingWithoutAnIngressIP(t *testing.T) {
	c := uploadCluster(t)
	mustSyncCDI(t, c, traefikOn(""))
	if _, ok := getUploadIngress(t, c); ok {
		t.Error("an Ingress without an ingress IP")
	}
}

// Right after CDI's manifests are applied cdi-operator has not created the
// proxy's Service yet: the hook waits, and comes back soon.
func TestCDISync_WaitsForTheService(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(uploadScheme()).
		WithObjects(traefikIngressClass("traefik"), cdiConfig("")).Build()

	after, err := syncCDI(t, c, traefikOn(uploadIngressIP))

	var waiting hooks.Waiting
	if !errors.As(err, &waiting) || after <= 0 {
		t.Fatalf("Sync = %v, %v; want a Waiting and a requeue", after, err)
	}
	if _, ok := getUploadIngress(t, c); ok {
		t.Error("an Ingress before the Service")
	}
}

// Traefik installed without its CRDs: no route without the ServersTransport,
// which Traefik needs to reach the proxy (an Ingress alone answers 500).
func TestCDISync_WaitsWithoutTheServersTransportKind(t *testing.T) {
	base := uploadCluster(t)
	c := interceptor.NewClient(base.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if obj.GetObjectKind().GroupVersionKind().Kind == serversTransportGVK.Kind {
				return &meta.NoKindMatchError{GroupKind: serversTransportGVK.GroupKind(), SearchedVersions: []string{"v1alpha1"}}
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	})

	after, err := syncCDI(t, c, traefikOn(uploadIngressIP))

	var waiting hooks.Waiting
	if !errors.As(err, &waiting) || after <= 0 {
		t.Fatalf("Sync = %v, %v; want a Waiting and a requeue", after, err)
	}
	if _, ok := getUploadIngress(t, base); ok {
		t.Error("an Ingress without a ServersTransport")
	}
}

// A ServersTransport the admin named on the Service is theirs, and stays.
func TestCDISync_KeepsTheAdminsServersTransport(t *testing.T) {
	svc := uploadProxyService()
	svc.Annotations = map[string]string{transportAnnotation: "cdi-verified@kubernetescrd"}
	c := fake.NewClientBuilder().WithScheme(uploadScheme()).
		WithObjects(traefikIngressClass("traefik"), svc, cdiConfig("")).Build()

	mustSyncCDI(t, c, traefikOn(uploadIngressIP))

	if got := uploadServiceAnnotation(t, c); got != "cdi-verified@kubernetescrd" {
		t.Errorf("Service %s = %q, want the admin's kept", transportAnnotation, got)
	}
}

// Its ServersTransport changed by hand gets insecureSkipVerify back; the rest
// of its spec stays.
func TestCDISync_PutsBackInsecureSkipVerify(t *testing.T) {
	c := uploadCluster(t)
	mustSyncCDI(t, c, traefikOn(uploadIngressIP))
	st, _ := getUploadTransport(t, c)
	st.Object["spec"] = map[string]interface{}{"insecureSkipVerify": false, "maxIdleConnsPerHost": int64(5)}
	if err := c.Update(context.Background(), st); err != nil {
		t.Fatal(err)
	}

	mustSyncCDI(t, c, traefikOn(uploadIngressIP))

	st, _ = getUploadTransport(t, c)
	want := map[string]interface{}{"insecureSkipVerify": true, "maxIdleConnsPerHost": int64(5)}
	if !reflect.DeepEqual(st.Object["spec"], want) {
		t.Errorf("ServersTransport spec = %v, want %v", st.Object["spec"], want)
	}
}

// CDI uninstalled: its Cleanup removes the route it wrote, not an Ingress or
// a ServersTransport of someone else.
func TestCDICleanup_RemovesOnlyTheOperatorsRoute(t *testing.T) {
	c := uploadCluster(t)
	mustSyncCDI(t, c, traefikOn(uploadIngressIP))
	admins := legacyUploadIngress()
	admins.Name = adminUploadIngress
	if err := c.Create(context.Background(), admins); err != nil {
		t.Fatal(err)
	}
	hook := hooks.NewRegistry(c, logr.Discard()).Get("cdi")

	if err := hook.Cleanup(context.Background(), "cdi", traefikOn(uploadIngressIP)); err != nil {
		t.Fatal(err)
	}

	if _, ok := getUploadIngress(t, c); ok {
		t.Error("the operator's Ingress is still there")
	}
	if _, ok := getUploadTransport(t, c); ok {
		t.Error("the operator's ServersTransport is still there")
	}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "cdi", Name: adminUploadIngress}, &networkingv1.Ingress{}); err != nil {
		t.Errorf("the admin's Ingress: %v", err)
	}
}

// Cleanup deletes only what the operator wrote: 1.x's Ingress, never taken
// over (no Traefik), goes with CDI's namespace.
func TestCDICleanup_KeepsTheIngressOf1x(t *testing.T) {
	c := uploadCluster(t, legacyUploadIngress())
	hook := hooks.NewRegistry(c, logr.Discard()).Get("cdi")

	if err := hook.Cleanup(context.Background(), "cdi", traefikOn(uploadIngressIP)); err != nil {
		t.Fatal(err)
	}

	if _, ok := getUploadIngress(t, c); !ok {
		t.Error("the 1.x Ingress was deleted")
	}
}
