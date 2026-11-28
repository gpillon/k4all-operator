package hooks_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/operatorscheme"
)

const (
	dashboardNodeIP      = "192.168.6.10"
	dashboardFQDN        = "dashboard.k4all.example.com"
	middlewareAnnotation = "traefik.ingress.kubernetes.io/router.middlewares"
	traefikClass         = "traefik"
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

// dashboard runs the headlamp post-install hook on a one-node cluster with
// objs and returns the dashboard Ingress.
func dashboard(t *testing.T, config k4allv1alpha1.ClusterConfigSpec, objs ...client.Object) *networkingv1.Ingress {
	t.Helper()
	s := operatorscheme.New()
	s.AddKnownTypeWithName(middlewareGVK, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(middlewareGVK.GroupVersion().WithKind("MiddlewareList"), &unstructured.UnstructuredList{})
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "cp1"},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: dashboardNodeIP},
		}},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(append(objs, node)...).Build()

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

	if class(ing) != "nginx" {
		t.Errorf("ingressClassName = %q, want nginx", class(ing))
	}
	if want := []string{"dashboard." + dashboardNodeIP + ".nip.io"}; !reflect.DeepEqual(hosts(ing), want) {
		t.Errorf("hosts = %v, want %v", hosts(ing), want)
	}
}

func TestHeadlampHook_DashboardOnTraefik(t *testing.T) {
	for name, tc := range map[string]struct{ dedicatedIP, host string }{
		"dedicated IP": {"192.168.6.193", "dashboard.192.168.6.193.nip.io"},
		"node ports":   {"", "dashboard." + dashboardNodeIP + ".nip.io"},
	} {
		t.Run(name, func(t *testing.T) {
			ing := dashboard(t, traefikOn(tc.dedicatedIP), releaseManifest("traefik", "headlamp"), redirectMiddleware())

			if class(ing) != traefikClass {
				t.Errorf("ingressClassName = %q, want traefik", class(ing))
			}
			if want := []string{tc.host}; !reflect.DeepEqual(hosts(ing), want) {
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
		Nginx: &k4allv1alpha1.NginxIngressConfig{DedicatedIP: "192.168.6.193", IsDefault: false},
	}}, releaseManifest("ingress-nginx"))

	if want := []string{"dashboard.192.168.6.193.nip.io"}; !reflect.DeepEqual(hosts(ing), want) {
		t.Errorf("hosts = %v, want %v", hosts(ing), want)
	}
}

// Traefik drops a router whose middleware does not exist: no redirect
// rather than no dashboard.
func TestHeadlampHook_NoRedirectWithoutTheMiddleware(t *testing.T) {
	ing := dashboard(t, traefikOn(""), releaseManifest("traefik", "headlamp"))

	if class(ing) != traefikClass {
		t.Errorf("ingressClassName = %q, want traefik", class(ing))
	}
	if v, ok := ing.Annotations[middlewareAnnotation]; ok {
		t.Errorf("%s = %q without the Middleware", middlewareAnnotation, v)
	}
}

// update-routes.sh on the host adds the FQDN rule to the same Ingress: the
// hook only manages its own nip.io rule, the class and its annotations.
func TestHeadlampHook_KeepsWhatItDoesNotOwn(t *testing.T) {
	nip := "dashboard." + dashboardNodeIP + ".nip.io"
	nginx := "nginx"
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

	ing := dashboard(t, traefikOn(""), releaseManifest("traefik", "headlamp"), redirectMiddleware(), existing)

	if want := []string{nip, dashboardFQDN}; !reflect.DeepEqual(hosts(ing), want) {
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

	ing := dashboard(t, traefikOn("192.168.6.193"), releaseManifest("traefik", "headlamp"), redirectMiddleware(), existing)

	if want := []string{"dashboard.192.168.6.193.nip.io", dashboardFQDN}; !reflect.DeepEqual(hosts(ing), want) {
		t.Errorf("hosts = %v, want %v", hosts(ing), want)
	}
	if v := ing.Annotations[hooks.DashboardHostAnnotation]; v != "dashboard.192.168.6.193.nip.io" {
		t.Errorf("%s = %q, want the new host", hooks.DashboardHostAnnotation, v)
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
