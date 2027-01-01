package hooks_test

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
	"github.com/gpillon/k4all-operator/internal/operatorscheme"
)

const (
	dashboardNodeIP      = "10.11.12.10"
	dashboardFQDN        = "dashboard.k4all.example.com"
	dashboardNode        = "dashboard.cp1"
	middlewareAnnotation = "traefik.ingress.kubernetes.io/router.middlewares"
	traefikClass         = "traefik"
	nginxClass           = "nginx"
)

var middlewareGVK = schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "Middleware"}

// releaseManifest has the named components, Managed, and ingress-nginx
// Removed when traefik is among them, as from k4all v2.6.0.
func releaseManifest(components ...string) *k4allv1alpha1.ReleaseManifest {
	rm := &k4allv1alpha1.ReleaseManifest{
		ObjectMeta: metav1.ObjectMeta{Name: "k4all"},
		Spec:       k4allv1alpha1.ReleaseManifestSpec{Components: map[string]k4allv1alpha1.ComponentSpec{}},
	}
	for _, name := range components {
		rm.Spec.Components[name] = k4allv1alpha1.ComponentSpec{Type: "helm", Version: "1"}
	}
	if _, ok := rm.Spec.Components["traefik"]; ok {
		rm.Spec.Components["ingress-nginx"] = k4allv1alpha1.ComponentSpec{
			Type: "helm", Version: "1", Management: k4allv1alpha1.ComponentManagementRemoved,
		}
	}
	return rm
}

// redirectMiddleware is the Middleware the k4all Traefik values create.
func redirectMiddleware() *unstructured.Unstructured {
	m := &unstructured.Unstructured{}
	m.SetGroupVersionKind(middlewareGVK)
	m.SetNamespace("traefik")
	m.SetName("redirect-https")
	return m
}

// traefikIngressClass is the IngressClass the Traefik chart creates, under
// name.
func traefikIngressClass(name string) *networkingv1.IngressClass {
	return ingressClass(name, "traefik.io/ingress-controller")
}

func ingressClass(name, controller string) *networkingv1.IngressClass {
	return &networkingv1.IngressClass{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       networkingv1.IngressClassSpec{Controller: controller},
	}
}

// dashboard runs the headlamp post-install hook on a one-node cluster with
// objs and returns the dashboard Ingress.
func dashboard(t *testing.T, config k4allv1alpha1.ClusterConfigSpec, objs ...client.Object) *networkingv1.Ingress {
	t.Helper()
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "cp1"},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: dashboardNodeIP},
		}},
	}
	return dashboardOn(t, []client.Object{node}, config, objs...)
}

// dashboardOn runs the headlamp post-install hook on a cluster of nodes with
// objs and returns the dashboard Ingress.
func dashboardOn(t *testing.T, nodes []client.Object, config k4allv1alpha1.ClusterConfigSpec, objs ...client.Object) *networkingv1.Ingress {
	t.Helper()
	s := dashboardScheme()
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(append(objs, nodes...)...).Build()

	hook := hooks.NewRegistry(c, logr.Discard()).Get("headlamp")
	if err := hook.PostInstall(context.Background(), k4allv1alpha1.ComponentSpec{Namespace: "headlamp"}, config); err != nil {
		t.Fatal(err)
	}
	ing := &networkingv1.Ingress{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "headlamp", Name: "headlamp"}, ing); err != nil {
		t.Fatal(err)
	}
	return ing
}

// dashboardScheme is the operator's scheme with Traefik's Middleware, which
// the headlamp hook looks up.
func dashboardScheme() *runtime.Scheme {
	s := operatorscheme.New()
	s.AddKnownTypeWithName(middlewareGVK, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(middlewareGVK.GroupVersion().WithKind("MiddlewareList"), &unstructured.UnstructuredList{})
	return s
}

func traefikOn(ip string) k4allv1alpha1.ClusterConfigSpec {
	return k4allv1alpha1.ClusterConfigSpec{Ingress: k4allv1alpha1.IngressConfig{
		Traefik: &k4allv1alpha1.TraefikIngressConfig{DedicatedIP: ip, IsDefault: true},
	}}
}

func hosts(ing *networkingv1.Ingress) []string {
	out := make([]string, 0, len(ing.Spec.Rules))
	for _, r := range ing.Spec.Rules {
		out = append(out, r.Host)
	}
	return out
}

func class(ing *networkingv1.Ingress) string {
	if ing.Spec.IngressClassName == nil {
		return ""
	}
	return *ing.Spec.IngressClassName
}

func nginxAnnotations(ing *networkingv1.Ingress) []string {
	var out []string
	for key := range ing.Annotations {
		if strings.HasPrefix(key, "nginx.ingress.kubernetes.io/") {
			out = append(out, key)
		}
	}
	return out
}

func TestHeadlampHook_DashboardOnNginxBeforeTraefik(t *testing.T) {
	ing := dashboard(t, k4allv1alpha1.ClusterConfigSpec{Ingress: k4allv1alpha1.IngressConfig{
		Nginx: &k4allv1alpha1.NginxIngressConfig{IsDefault: true},
	}}, releaseManifest("ingress-nginx"))

	if class(ing) != nginxClass {
		t.Errorf("ingressClassName = %q, want nginx", class(ing))
	}
	if want := []string{"dashboard." + dashboardNodeIP + ".nip.io", dashboardNode}; !reflect.DeepEqual(hosts(ing), want) {
		t.Errorf("hosts = %v, want %v", hosts(ing), want)
	}
}

func TestHeadlampHook_DashboardOnTraefik(t *testing.T) {
	for name, tc := range map[string]struct{ dedicatedIP, host string }{
		"dedicated IP": {"10.11.12.13", "dashboard.10.11.12.13.nip.io"},
		"node ports":   {"", "dashboard." + dashboardNodeIP + ".nip.io"},
	} {
		t.Run(name, func(t *testing.T) {
			ing := dashboard(t, traefikOn(tc.dedicatedIP), releaseManifest("traefik", "headlamp"), traefikIngressClass("traefik"), redirectMiddleware())

			if class(ing) != traefikClass {
				t.Errorf("ingressClassName = %q, want traefik", class(ing))
			}
			if want := []string{tc.host, dashboardNode}; !reflect.DeepEqual(hosts(ing), want) {
				t.Errorf("hosts = %v, want %v", hosts(ing), want)
			}
			if v := ing.Annotations[middlewareAnnotation]; v != "traefik-redirect-https@kubernetescrd" {
				t.Errorf("%s = %q, want traefik-redirect-https@kubernetescrd", middlewareAnnotation, v)
			}
			if got := nginxAnnotations(ing); len(got) > 0 {
				t.Errorf("nginx annotations %v left on a traefik Ingress", got)
			}
		})
	}
}

// With a dedicated IP ingress-nginx is not on the node's ports: the dashboard
// host names the IP that serves it, as update-routes.sh does.
func TestHeadlampHook_DashboardOnTheNginxDedicatedIP(t *testing.T) {
	ing := dashboard(t, k4allv1alpha1.ClusterConfigSpec{Ingress: k4allv1alpha1.IngressConfig{
		Nginx: &k4allv1alpha1.NginxIngressConfig{DedicatedIP: "10.11.12.13", IsDefault: false},
	}}, releaseManifest("ingress-nginx"))

	if want := []string{"dashboard.10.11.12.13.nip.io", dashboardNode}; !reflect.DeepEqual(hosts(ing), want) {
		t.Errorf("hosts = %v, want %v", hosts(ing), want)
	}
}

// Traefik drops a router whose middleware does not exist: no redirect
// rather than no dashboard.
func TestHeadlampHook_NoRedirectWithoutTheMiddleware(t *testing.T) {
	ing := dashboard(t, traefikOn(""), releaseManifest("traefik", "headlamp"), traefikIngressClass("traefik"))

	if class(ing) != traefikClass {
		t.Errorf("ingressClassName = %q, want traefik", class(ing))
	}
	if v, ok := ing.Annotations[middlewareAnnotation]; ok {
		t.Errorf("%s = %q without the Middleware", middlewareAnnotation, v)
	}
}

// The rules, tls entries and annotations of a person, or of update-routes.sh
// on a node up to k4all v2.8.5, stay: the hook adds its own.
func TestHeadlampHook_KeepsWhatItDoesNotOwn(t *testing.T) {
	nip := "dashboard." + dashboardNodeIP + ".nip.io"
	nginx := nginxClass
	existing := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Namespace: "headlamp", Name: "headlamp", Annotations: map[string]string{
			"nginx.ingress.kubernetes.io/force-ssl-redirect": "true",
			"example.com/keep": "x",
		}},
		Spec: networkingv1.IngressSpec{
			IngressClassName: &nginx,
			Rules:            []networkingv1.IngressRule{{Host: nip}, {Host: dashboardFQDN}},
			TLS:              []networkingv1.IngressTLS{{Hosts: []string{dashboardFQDN}, SecretName: "dashboard-tls"}},
		},
	}

	ing := dashboard(t, traefikOn(""), releaseManifest("traefik", "headlamp"), traefikIngressClass("traefik"), redirectMiddleware(), existing)

	if want := []string{nip, dashboardFQDN, dashboardNode}; !reflect.DeepEqual(hosts(ing), want) {
		t.Errorf("hosts = %v, want %v", hosts(ing), want)
	}
	if len(ing.Spec.TLS) != 1 || ing.Spec.TLS[0].SecretName != "dashboard-tls" {
		t.Errorf("tls = %+v, want the host's entry kept", ing.Spec.TLS)
	}
	if ing.Annotations["example.com/keep"] != "x" {
		t.Errorf("annotations = %v, want example.com/keep kept", ing.Annotations)
	}
	if class(ing) != traefikClass || len(nginxAnnotations(ing)) > 0 || ing.Annotations[middlewareAnnotation] == "" {
		t.Errorf("class %q, annotations %v: want traefik, the redirect and no nginx ones", class(ing), ing.Annotations)
	}
	if rule := ing.Spec.Rules[0]; rule.HTTP == nil || len(rule.HTTP.Paths) != 1 ||
		rule.HTTP.Paths[0].Backend.Service == nil || rule.HTTP.Paths[0].Backend.Service.Name != "headlamp" {
		t.Errorf("rule %s = %+v, want the headlamp backend", nip, rule)
	}
}

// When the ingress IP changes, the hook's rule moves with it, in place.
func TestHeadlampHook_MovesItsRuleWhenTheIPChanges(t *testing.T) {
	old := "dashboard." + dashboardNodeIP + ".nip.io"
	existing := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Namespace: "headlamp", Name: "headlamp", Annotations: map[string]string{
			hooks.DashboardHostAnnotation: old,
		}},
		Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{Host: old}, {Host: dashboardFQDN}}},
	}

	ing := dashboard(t, traefikOn("10.11.12.13"), releaseManifest("traefik", "headlamp"), traefikIngressClass("traefik"), redirectMiddleware(), existing)

	if want := []string{"dashboard.10.11.12.13.nip.io", dashboardFQDN, dashboardNode}; !reflect.DeepEqual(hosts(ing), want) {
		t.Errorf("hosts = %v, want %v", hosts(ing), want)
	}
	if v := ing.Annotations[hooks.DashboardHostAnnotation]; v != "dashboard.10.11.12.13.nip.io" {
		t.Errorf("%s = %q, want the new host", hooks.DashboardHostAnnotation, v)
	}
}

// #131: the hook's rule moves to the admin's domain, to another one, and back
// when it is removed. The other names are there after every write, also
// <ip>.nip.io.
func TestHeadlampHook_MovesItsRuleWithTheDomain(t *testing.T) {
	nip := "dashboard." + dashboardNodeIP + ".nip.io"
	ing := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Namespace: "headlamp", Name: "headlamp", Annotations: map[string]string{
			hooks.DashboardHostAnnotation: nip,
		}},
		Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{Host: nip}, {Host: dashboardFQDN}}},
	}
	step := func(domain, owned string, want ...string) {
		t.Helper()
		ing.ResourceVersion = ""
		ing = dashboard(t, onDomain(traefikOn(""), domain), releaseManifest("traefik", "headlamp"),
			traefikIngressClass("traefik"), redirectMiddleware(), ing)
		if !reflect.DeepEqual(hosts(ing), want) {
			t.Errorf("domain %q: hosts = %v, want %v", domain, hosts(ing), want)
		}
		if v := ing.Annotations[hooks.DashboardHostAnnotation]; v != owned {
			t.Errorf("domain %q: %s = %q, want %q", domain, hooks.DashboardHostAnnotation, v, owned)
		}
	}
	step("apps.example.com", "dashboard.apps.example.com", "dashboard.apps.example.com", dashboardFQDN, nip, dashboardNode)
	step("k4all.example.net", "dashboard.k4all.example.net", "dashboard.k4all.example.net", dashboardFQDN, nip, dashboardNode)
	step("", nip, nip, dashboardFQDN, dashboardNode)
}

func onKubeVIP(config k4allv1alpha1.ClusterConfigSpec, vip string) k4allv1alpha1.ClusterConfigSpec {
	config.Cluster.HA = k4allv1alpha1.HAConfig{Type: "kubevip", ApiControlEndpoint: vip}
	return config
}

// A new dashboard has all its names at once: the ingress domain, the nip.io
// names of the addresses where Traefik answers, the name of the node.
func TestHeadlampHook_ANewDashboardHasAllItsNames(t *testing.T) {
	const domain, node = "dashboard.apps.example.com", "dashboard.x-boot"
	const nip, vip, dedicated = "dashboard.192.0.2.10.nip.io", "dashboard.192.0.2.100.nip.io", "dashboard.198.51.100.30.nip.io"
	notDefault := traefikOn("")
	notDefault.Ingress.Traefik.IsDefault = false
	for name, tc := range map[string]struct {
		config k4allv1alpha1.ClusterConfigSpec
		want   []string
	}{
		"no domain":              {traefikOn(""), []string{nip, node}},
		"a domain":               {onDomain(traefikOn(""), "apps.example.com"), []string{domain, nip, node}},
		"the node's name":        {onDomain(traefikOn(""), "x-boot"), []string{node, nip}},
		"the nip.io name chosen": {onDomain(traefikOn(""), "192.0.2.10.nip.io"), []string{nip, node}},
		"a dedicated IP":         {onDomain(traefikOn("198.51.100.30"), "apps.example.com"), []string{domain, dedicated, node}},
		"kube-vip":               {onKubeVIP(traefikOn(""), "192.0.2.100"), []string{nip, vip, node}},
		"kube-vip and a domain":  {onDomain(onKubeVIP(traefikOn(""), "192.0.2.100"), "apps.example.com"), []string{domain, nip, vip, node}},
		// Nothing of Traefik answers on kube-vip's API address here.
		"kube-vip, a dedicated IP":  {onKubeVIP(traefikOn("198.51.100.30"), "192.0.2.100"), []string{dedicated, node}},
		"kube-vip, not the default": {onKubeVIP(notDefault, "192.0.2.100"), []string{nip, node}},
		// An Ingress refuses a host with colons, and all the names with it.
		"an IPv6 kube-vip": {onKubeVIP(traefikOn(""), "2001:db8::10"), []string{nip, node}},
	} {
		t.Run(name, func(t *testing.T) {
			ing := dashboardOn(t, labNodes(), tc.config, traefikIngressClass("traefik"), redirectMiddleware())
			if !reflect.DeepEqual(hosts(ing), tc.want) {
				t.Errorf("hosts = %v, want %v", hosts(ing), tc.want)
			}
			for _, r := range ing.Spec.Rules {
				if r.HTTP == nil || len(r.HTTP.Paths) != 1 || r.HTTP.Paths[0].Backend.Service.Name != "headlamp" {
					t.Errorf("rule %s = %+v, want the headlamp backend", r.Host, r)
				}
			}
		})
	}
}

// syncedDashboard is a cluster with an installed Headlamp, and counts what is
// written to the dashboard Ingress.
type syncedDashboard struct {
	t      *testing.T
	c      client.WithWatch
	writes int
	fails  error
}

func newSyncedDashboard(t *testing.T, objs ...client.Object) *syncedDashboard {
	d := &syncedDashboard{t: t}
	objs = append(objs, traefikIngressClass("traefik"), redirectMiddleware())
	d.c = interceptor.NewClient(fake.NewClientBuilder().WithScheme(dashboardScheme()).WithObjects(objs...).Build(), interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if _, ok := obj.(*networkingv1.Ingress); ok {
				d.writes++
				if d.fails != nil {
					return d.fails
				}
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	return d
}

// sync is one reconcile of the installed Headlamp; it returns the hosts.
func (d *syncedDashboard) sync(config k4allv1alpha1.ClusterConfigSpec) []string {
	d.t.Helper()
	syncer, ok := hooks.NewRegistry(d.c, logr.Discard()).Get("headlamp").(hooks.Syncer)
	if !ok {
		d.t.Fatal("the headlamp hook has no Sync: the names follow the cluster only when Headlamp is applied")
	}
	if after, err := syncer.Sync(context.Background(), k4allv1alpha1.ComponentSpec{Namespace: "headlamp"}, config); err != nil || after != 0 {
		d.t.Fatalf("Sync: %s, %v", after, err)
	}
	return hosts(d.ingress())
}

func (d *syncedDashboard) ingress() *networkingv1.Ingress {
	d.t.Helper()
	ing := &networkingv1.Ingress{}
	if err := d.c.Get(context.Background(), types.NamespacedName{Namespace: "headlamp", Name: "headlamp"}, ing); err != nil {
		d.t.Fatal(err)
	}
	return ing
}

// addHosts is another writer: a person, or update-routes.sh.
func (d *syncedDashboard) addHosts(names ...string) {
	d.t.Helper()
	ing := d.ingress()
	for _, name := range names {
		if !slices.Contains(hosts(ing), name) {
			ing.Spec.Rules = append(ing.Spec.Rules, networkingv1.IngressRule{Host: name})
		}
	}
	if err := d.c.Update(context.Background(), ing); err != nil {
		d.t.Fatal(err)
	}
	d.writes = 0
}

func (d *syncedDashboard) expect(what string, got []string, writes int, want ...string) {
	d.t.Helper()
	if !reflect.DeepEqual(got, want) {
		d.t.Errorf("%s: hosts = %v, want %v", what, got, want)
	}
	if d.writes != writes {
		d.t.Errorf("%s: %d writes, want %d", what, d.writes, writes)
	}
	d.writes = 0
}

// A node up to k4all v2.8.5 still runs update-routes.sh, which adds its names
// when they are missing. Its FQDN and its address are the node's own answer,
// and can be others than the operator's. Both sides come to rest, and no name
// goes: not at the operator's upgrade, not when the domain changes.
func TestHeadlampHook_NoFightWithTheNodesScript(t *testing.T) {
	const nip, node = "dashboard.192.0.2.10.nip.io", "dashboard.x-boot"
	const otherIP = "dashboard.192.0.2.99.nip.io"
	script := []string{dashboardFQDN, nip, otherIP}
	d := newSyncedDashboard(t, append(labNodes(), &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Namespace: "headlamp", Name: "headlamp",
			Annotations: map[string]string{hooks.DashboardHostAnnotation: nip}},
		Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{Host: nip}, {Host: dashboardFQDN}, {Host: otherIP}}},
	})...)
	config := traefikOn("")
	d.expect("the operator's upgrade", d.sync(config), 1, nip, dashboardFQDN, otherIP, node)
	for range 3 {
		d.addHosts(script...)
		d.expect("the script ran", d.sync(config), 0, nip, dashboardFQDN, otherIP, node)
	}

	config = onDomain(config, "apps.example.com")
	d.expect("a domain", d.sync(config), 1, "dashboard.apps.example.com", dashboardFQDN, otherIP, node, nip)
	for range 3 {
		d.addHosts(script...)
		d.expect("the script ran again", d.sync(config), 0, "dashboard.apps.example.com", dashboardFQDN, otherIP, node, nip)
	}
}

// The names follow the address of the node, also under a chosen domain. A
// nip.io name that the operator did not write stays.
func TestHeadlampHook_TheNamesFollowTheAddress(t *testing.T) {
	const node, person = "dashboard.x-boot", "dashboard.203.0.113.7.nip.io"
	for domain, first := range map[string][]string{"": nil, "apps.example.com": {"dashboard.apps.example.com"}} {
		d := newSyncedDashboard(t, append(labNodes(), nginxDashboard())...)
		config := onDomain(traefikOn(""), domain)
		d.sync(config)
		d.addHosts(person)

		boot := &corev1.Node{}
		if err := d.c.Get(context.Background(), types.NamespacedName{Name: "x-boot"}, boot); err != nil {
			t.Fatal(err)
		}
		boot.Status.Addresses[0].Address = "192.0.2.20"
		if err := d.c.Status().Update(context.Background(), boot); err != nil {
			t.Fatal(err)
		}

		got := d.sync(config)
		for _, want := range append(first, "dashboard.192.0.2.20.nip.io", node, person) {
			if !slices.Contains(got, want) {
				t.Errorf("domain %q: hosts = %v, without %s", domain, got, want)
			}
		}
		if slices.Contains(got, "dashboard.192.0.2.10.nip.io") {
			t.Errorf("domain %q: hosts = %v, with the address before", domain, got)
		}
		d.writes = 0
		d.expect("again", d.sync(config), 0, got...)
	}
}

// Without the bootstrap node the names of the next control plane come. The
// name of the node that is gone stays: its DNS record is the admin's, and can
// point at the ingress IP.
func TestHeadlampHook_TheBootstrapNodeIsGone(t *testing.T) {
	for _, ip := range []string{"", "198.51.100.30"} {
		d := newSyncedDashboard(t, append(labNodes(), nginxDashboard())...)
		d.sync(traefikOn(ip))
		if err := d.c.Delete(context.Background(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "x-boot"}}); err != nil {
			t.Fatal(err)
		}
		nip := "dashboard.192.0.2.13.nip.io"
		if ip != "" {
			nip = "dashboard." + ip + ".nip.io"
		}
		got := d.sync(traefikOn(ip))
		for _, want := range []string{nip, "dashboard.x-boot", "dashboard.c-control"} {
			if !slices.Contains(got, want) {
				t.Errorf("dedicated IP %q: hosts = %v, without %s", ip, got, want)
			}
		}
	}
}

// A rule that somebody deleted comes back with the next reconcile, and a
// write that meets another writer is no failure of Headlamp.
func TestHeadlampHook_SyncRepairsAndTriesAgain(t *testing.T) {
	d := newSyncedDashboard(t, append(labNodes(), nginxDashboard())...)
	want := d.sync(traefikOn(""))
	ing := d.ingress()
	ing.Spec.Rules = ing.Spec.Rules[:1]
	if err := d.c.Update(context.Background(), ing); err != nil {
		t.Fatal(err)
	}

	d.fails = apierrors.NewConflict(schema.GroupResource{Resource: "ingresses"}, "headlamp", nil)
	syncer := hooks.NewRegistry(d.c, logr.Discard()).Get("headlamp").(hooks.Syncer)
	if after, err := syncer.Sync(context.Background(), k4allv1alpha1.ComponentSpec{Namespace: "headlamp"}, traefikOn("")); err != nil || after <= 0 {
		t.Errorf("a conflict: %s, %v; want to come back soon, without an error", after, err)
	}
	d.fails, d.writes = nil, 0
	d.expect("a deleted rule", d.sync(traefikOn("")), 1, want...)

	// Who deletes the whole Ingress wants no route.
	if err := d.c.Delete(context.Background(), d.ingress()); err != nil {
		t.Fatal(err)
	}
	if _, err := syncer.Sync(context.Background(), k4allv1alpha1.ComponentSpec{Namespace: "headlamp"}, traefikOn("")); err != nil {
		t.Fatal(err)
	}
	err := d.c.Get(context.Background(), types.NamespacedName{Namespace: "headlamp", Name: "headlamp"}, &networkingv1.Ingress{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("a deleted Ingress: %v, want it left away", err)
	}
}

// labNodes are the nodes of #103's lab: the bootstrap node, a control
// plane, and two workers whose names sort first. Documentation addresses.
func labNodes() []client.Object {
	node := func(name, ip string, labels map[string]string, boot bool) *corev1.Node {
		n := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
			Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}}},
		}
		if boot {
			n.Annotations = map[string]string{k4allv1alpha1.NodeTypeAnnotation: "bootstrap"}
		}
		return n
	}
	controlPlane := map[string]string{"node-role.kubernetes.io/control-plane": ""}
	return []client.Object{
		node("a-worker", "192.0.2.11", nil, false),
		node("b-worker", "192.0.2.12", nil, false),
		node("c-control", "192.0.2.13", controlPlane, false),
		node("x-boot", "192.0.2.10", map[string]string{"node-role.kubernetes.io/control-plane": "", "node-role.kubernetes.io/worker": ""}, true),
	}
}

// #103: operator v0.7.0 took the first node the cache listed. The lab's
// dashboard Ingress had its annotation on a worker's host, a rule for the
// other worker from an earlier reconcile, the bootstrap node's rule
// (update-routes.sh) and the FQDN's. The hook's rule moves to the bootstrap
// node's host, the workers' rules go (nothing answers there), the FQDN stays.
func TestHeadlampHook_MovesOffTheWorkers(t *testing.T) {
	w1, w2, boot := "dashboard.192.0.2.11.nip.io", "dashboard.192.0.2.12.nip.io", "dashboard.192.0.2.10.nip.io"
	existing := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Namespace: "headlamp", Name: "headlamp", Annotations: map[string]string{
			hooks.DashboardHostAnnotation: w1,
		}},
		Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{Host: w1}, {Host: w2}, {Host: boot}, {Host: dashboardFQDN}}},
	}

	ing := dashboardOn(t, labNodes(), traefikOn(""), releaseManifest("traefik", "headlamp"), traefikIngressClass("traefik"),
		redirectMiddleware(), existing)

	if want := []string{boot, dashboardFQDN, "dashboard.x-boot"}; !reflect.DeepEqual(hosts(ing), want) {
		t.Errorf("hosts = %v, want %v", hosts(ing), want)
	}
	if v := ing.Annotations[hooks.DashboardHostAnnotation]; v != boot {
		t.Errorf("%s = %q, want %q", hooks.DashboardHostAnnotation, v, boot)
	}
}

// Headlamp's appliedHash follows the address of the node chosen when the
// dashboard is on it, so that PostInstall runs again and moves the
// Ingress; with a dedicated IP the nodes add nothing.
func TestHeadlampHook_ClusterInputs(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(operatorscheme.New()).WithObjects(append(labNodes(), traefikIngressClass("traefik"))...).Build()
	inputs, ok := hooks.NewRegistry(c, logr.Discard()).Get("headlamp").(hooks.ClusterInputs)
	if !ok {
		t.Fatal("the headlamp hook has no ClusterInputs: a cluster would keep a worker's dashboard host")
	}
	ctx := context.Background()
	if got, err := inputs.ClusterInputs(ctx, k4allv1alpha1.ComponentSpec{}, traefikOn("")); err != nil || got != "ingress-node-ip=192.0.2.10" {
		t.Errorf("node ports: %q, %v", got, err)
	}
	if got, err := inputs.ClusterInputs(ctx, k4allv1alpha1.ComponentSpec{}, traefikOn("198.51.100.30")); err != nil || got != "" {
		t.Errorf("dedicated IP: %q, %v; want empty", got, err)
	}
	// The admin's domain (#131) takes the place of both addresses.
	for _, ip := range []string{"", "198.51.100.30"} {
		config := onDomain(traefikOn(ip), "apps.example.com")
		if got, err := inputs.ClusterInputs(ctx, k4allv1alpha1.ComponentSpec{}, config); err != nil || got != "ingress-domain=apps.example.com" {
			t.Errorf("domain with dedicated IP %q: %q, %v", ip, got, err)
		}
	}
	// With no ingress IP nothing is published: the first one applies Headlamp.
	bare := fake.NewClientBuilder().WithScheme(operatorscheme.New()).WithObjects(traefikIngressClass("traefik")).Build()
	inputs = hooks.NewRegistry(bare, logr.Discard()).Get("headlamp").(hooks.ClusterInputs)
	if got, err := inputs.ClusterInputs(ctx, k4allv1alpha1.ComponentSpec{}, onDomain(traefikOn(""), "apps.example.com")); err != nil || got != "" {
		t.Errorf("domain without an ingress IP: %q, %v; want empty", got, err)
	}
}

// nginxDashboard is the dashboard Ingress as k4all 1.x left it on a
// restored cluster: class nginx, its nip.io rule.
func nginxDashboard() *networkingv1.Ingress {
	nginx := nginxClass
	host := "dashboard." + dashboardNodeIP + ".nip.io"
	return &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Namespace: "headlamp", Name: "headlamp", Annotations: map[string]string{
			"nginx.ingress.kubernetes.io/backend-protocol": "HTTP",
		}},
		Spec: networkingv1.IngressSpec{IngressClassName: &nginx, Rules: []networkingv1.IngressRule{{Host: host}}},
	}
}

// A cluster restored from 1.x: the release lists Traefik, but the 1.x
// controller still serves, and no IngressClass of Traefik's controller
// exists. Class traefik would be served by nobody, and the dashboard would
// answer 404 (#65): the Ingress keeps its class.
func TestHeadlampHook_DashboardKeepsItsClassWithoutTraefiksIngressClass(t *testing.T) {
	for name, classes := range map[string][]client.Object{
		"no IngressClass":               {},
		"only another controller's":     {ingressClass(nginxClass, "k8s.io/ingress-nginx")},
		"traefik, another controller's": {ingressClass("traefik", "example.com/other")},
	} {
		t.Run(name, func(t *testing.T) {
			objs := append([]client.Object{releaseManifest("traefik", "headlamp"), redirectMiddleware(), nginxDashboard()},
				classes...)
			ing := dashboard(t, traefikOn(""), objs...)

			if class(ing) != nginxClass {
				t.Errorf("ingressClassName = %q, want nginx kept", class(ing))
			}
			if v, ok := ing.Annotations[middlewareAnnotation]; ok {
				t.Errorf("%s = %q on an Ingress Traefik does not serve", middlewareAnnotation, v)
			}
			if want := []string{"dashboard." + dashboardNodeIP + ".nip.io", dashboardNode}; !reflect.DeepEqual(hosts(ing), want) {
				t.Errorf("hosts = %v, want %v", hosts(ing), want)
			}
		})
	}
}

// With Traefik's IngressClass the dashboard moves to it, as before, also
// when that class has another name.
func TestHeadlampHook_DashboardMovesToTraefiksIngressClass(t *testing.T) {
	for name, tc := range map[string]struct {
		classes []client.Object
		want    string
	}{
		"traefik":            {[]client.Object{traefikIngressClass("traefik")}, "traefik"},
		"another name":       {[]client.Object{traefikIngressClass("edge")}, "edge"},
		"traefik and others": {[]client.Object{traefikIngressClass("edge"), traefikIngressClass("traefik")}, "traefik"},
	} {
		t.Run(name, func(t *testing.T) {
			objs := append([]client.Object{releaseManifest("traefik", "headlamp"), redirectMiddleware(), nginxDashboard()},
				tc.classes...)
			ing := dashboard(t, traefikOn(""), objs...)

			if class(ing) != tc.want {
				t.Errorf("ingressClassName = %q, want %s", class(ing), tc.want)
			}
			if got := nginxAnnotations(ing); len(got) > 0 {
				t.Errorf("nginx annotations %v left on a traefik Ingress", got)
			}
			if v := ing.Annotations[middlewareAnnotation]; v != "traefik-redirect-https@kubernetescrd" {
				t.Errorf("%s = %q, want traefik-redirect-https@kubernetescrd", middlewareAnnotation, v)
			}
		})
	}
}

// A new dashboard Ingress, with no IngressClass of Traefik's controller, is
// on nginx: the class of the dashboard before Traefik.
func TestHeadlampHook_ANewDashboardIsOnNginxWithoutTraefik(t *testing.T) {
	ing := dashboard(t, traefikOn(""), releaseManifest("traefik", "headlamp"), redirectMiddleware())

	if class(ing) != nginxClass {
		t.Errorf("ingressClassName = %q, want nginx", class(ing))
	}
}

// The dashboard login is the token of ServiceAccount headlamp/headlamp-admin:
// cluster-admin through the operator's own binding.
const loginBinding = "k4all-headlamp-admin"

var loginSubject = rbacv1.Subject{Kind: "ServiceAccount", Name: "headlamp-admin", Namespace: "headlamp"}

var clusterAdmin = rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "cluster-admin"}

// chartAdminBinding is the binding the Headlamp chart writes under the
// name headlamp-admin (clusterRoleBinding.create), for the pod's
// ServiceAccount.
func chartAdminBinding() *rbacv1.ClusterRoleBinding {
	return &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "headlamp-admin", Labels: map[string]string{"app.kubernetes.io/managed-by": "Helm"}},
		RoleRef:    clusterAdmin,
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: "headlamp", Namespace: "headlamp"}},
	}
}

func headlampCluster(objs ...client.Object) client.Client {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "cp1"},
		Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: dashboardNodeIP}}},
	}
	return fake.NewClientBuilder().WithScheme(operatorscheme.New()).WithObjects(append(objs, node)...).Build()
}

func binding(t *testing.T, c client.Client, name string) *rbacv1.ClusterRoleBinding {
	t.Helper()
	crb := &rbacv1.ClusterRoleBinding{}
	err := c.Get(context.Background(), types.NamespacedName{Name: name}, crb)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return crb
}

// expectLoginBinding checks that k4all-headlamp-admin gives the login's
// ServiceAccount cluster-admin, and nothing else.
func expectLoginBinding(t *testing.T, c client.Client) {
	t.Helper()
	crb := binding(t, c, loginBinding)
	if crb == nil {
		t.Fatalf("no ClusterRoleBinding %s", loginBinding)
	}
	if crb.RoleRef != clusterAdmin {
		t.Errorf("%s roleRef = %+v, want ClusterRole cluster-admin", loginBinding, crb.RoleRef)
	}
	if want := []rbacv1.Subject{loginSubject}; !reflect.DeepEqual(crb.Subjects, want) {
		t.Errorf("%s subjects = %+v, want %+v", loginBinding, crb.Subjects, want)
	}
}

// Before the Helm step, so that a failed or partial Helm upgrade never
// leaves the login token without its rights (#64): PreInstall writes the
// binding, and passes the values on as they are.
func TestHeadlampHook_TheLoginHasItsBindingBeforeTheHelmStep(t *testing.T) {
	c := headlampCluster()
	values := map[string]interface{}{"replicaCount": 1}

	got, err := hooks.NewRegistry(c, logr.Discard()).Get("headlamp").PreInstall(context.Background(), "headlamp",
		k4allv1alpha1.ComponentSpec{Namespace: "headlamp"}, k4allv1alpha1.ClusterConfigSpec{}, values)
	if err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(got, map[string]interface{}{"replicaCount": 1}) {
		t.Errorf("values = %v, want them as given", got)
	}
	expectLoginBinding(t, c)
}

// The binding's roleRef and subject are put back when they changed: the
// roleRef cannot change in place, so the binding is made again.
func TestHeadlampHook_TheLoginBindingIsPutBack(t *testing.T) {
	view := rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: "view"}
	other := rbacv1.Subject{Kind: "ServiceAccount", Name: "someone", Namespace: "default"}
	for name, crb := range map[string]*rbacv1.ClusterRoleBinding{
		"another role":    {RoleRef: view, Subjects: []rbacv1.Subject{loginSubject}},
		"another subject": {RoleRef: clusterAdmin, Subjects: []rbacv1.Subject{other}},
		"one more":        {RoleRef: clusterAdmin, Subjects: []rbacv1.Subject{loginSubject, other}},
		"no subject":      {RoleRef: clusterAdmin},
	} {
		t.Run(name, func(t *testing.T) {
			crb.Name = loginBinding
			c := headlampCluster(crb)

			hook := hooks.NewRegistry(c, logr.Discard()).Get("headlamp")
			if _, err := hook.PreInstall(context.Background(), "headlamp",
				k4allv1alpha1.ComponentSpec{Namespace: "headlamp"}, k4allv1alpha1.ClusterConfigSpec{}, nil); err != nil {
				t.Fatal(err)
			}

			expectLoginBinding(t, c)
		})
	}
}

// After the Helm step too. The binding headlamp-admin is the chart's: the
// operator no longer writes it, and an existing cluster keeps it as it is.
func TestHeadlampHook_LeavesTheChartsBindingAlone(t *testing.T) {
	c := headlampCluster(chartAdminBinding())

	if err := hooks.NewRegistry(c, logr.Discard()).Get("headlamp").PostInstall(context.Background(),
		k4allv1alpha1.ComponentSpec{Namespace: "headlamp"}, k4allv1alpha1.ClusterConfigSpec{}); err != nil {
		t.Fatal(err)
	}

	expectLoginBinding(t, c)
	chart := binding(t, c, "headlamp-admin")
	if chart == nil {
		t.Fatal("ClusterRoleBinding headlamp-admin deleted")
	}
	want := chartAdminBinding()
	if !reflect.DeepEqual(chart.Subjects, want.Subjects) || !reflect.DeepEqual(chart.Labels, want.Labels) {
		t.Errorf("headlamp-admin = %+v %v, want the chart's %+v %v", chart.Subjects, chart.Labels, want.Subjects, want.Labels)
	}
}

// Headlamp uninstalled: the login's binding goes. Of headlamp-admin only the
// one an operator up to v0.6.1 created (its label says so): with its
// ServiceAccount gone it would give cluster-admin to whoever made one with
// that name again.
func TestHeadlampHook_CleanupDeletesTheLoginBinding(t *testing.T) {
	legacy := chartAdminBinding()
	legacy.Labels = map[string]string{"app.kubernetes.io/managed-by": "k4all-operator"}
	legacy.Subjects = []rbacv1.Subject{loginSubject}
	for name, tc := range map[string]struct {
		headlampAdmin *rbacv1.ClusterRoleBinding
		kept          bool
	}{
		"the operator's headlamp-admin": {legacy, false},
		"the chart's headlamp-admin":    {chartAdminBinding(), true},
	} {
		t.Run(name, func(t *testing.T) {
			login := &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: loginBinding}, RoleRef: clusterAdmin,
				Subjects: []rbacv1.Subject{loginSubject}}
			c := headlampCluster(login, tc.headlampAdmin.DeepCopy())

			if err := hooks.NewRegistry(c, logr.Discard()).Get("headlamp").Cleanup(context.Background(), "headlamp",
				k4allv1alpha1.ClusterConfigSpec{}); err != nil {
				t.Fatal(err)
			}

			if binding(t, c, loginBinding) != nil {
				t.Errorf("ClusterRoleBinding %s kept", loginBinding)
			}
			if kept := binding(t, c, "headlamp-admin") != nil; kept != tc.kept {
				t.Errorf("ClusterRoleBinding headlamp-admin kept: %v, want %v", kept, tc.kept)
			}
		})
	}
}
