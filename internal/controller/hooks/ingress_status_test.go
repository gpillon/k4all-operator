package hooks_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/operatorscheme"
)

// ingressCase is a cluster and its ClusterConfig, and the status.ingress
// they give (#129, k4all ADR-0013): the ingress IP, the ingress domain
// (the admin's, or <IP>.nip.io) and k4all's IngressClass.
type ingressCase struct {
	name   string
	config k4allv1alpha1.ClusterConfigSpec
	objs   []client.Object
	want   *k4allv1alpha1.IngressStatus
}

func ingressCases() []ingressCase {
	return []ingressCase{
		{
			name:   "Traefik's dedicated IP",
			config: traefikOn("198.51.100.30"),
			objs:   append(labNodes(), traefikIngressClass("traefik")),
			want:   &k4allv1alpha1.IngressStatus{IP: "198.51.100.30", Domain: "198.51.100.30.nip.io", ClassName: "traefik"},
		},
		{
			// #103's lab: the bootstrap node, never a worker whose name
			// sorts first.
			name:   "Traefik on the bootstrap node",
			config: traefikOn(""),
			objs:   append(labNodes(), traefikIngressClass("traefik")),
			want:   &k4allv1alpha1.IngressStatus{IP: "192.0.2.10", Domain: "192.0.2.10.nip.io", ClassName: "traefik"},
		},
		{
			// A cluster restored from 1.x: no IngressClass of Traefik's
			// controller yet, NGINX's settings (#65).
			name: "NGINX's dedicated IP before Traefik's IngressClass",
			config: k4allv1alpha1.ClusterConfigSpec{Ingress: k4allv1alpha1.IngressConfig{
				Nginx: &k4allv1alpha1.NginxIngressConfig{DedicatedIP: "198.51.100.40"},
			}},
			objs: append(labNodes(), ingressClass("nginx", "k8s.io/ingress-nginx")),
			want: &k4allv1alpha1.IngressStatus{IP: "198.51.100.40", Domain: "198.51.100.40.nip.io", ClassName: "nginx"},
		},
		{
			name:   "the bootstrap node before Traefik's IngressClass",
			config: k4allv1alpha1.ClusterConfigSpec{},
			objs:   labNodes(),
			want:   &k4allv1alpha1.IngressStatus{IP: "192.0.2.10", Domain: "192.0.2.10.nip.io", ClassName: "nginx"},
		},
		{
			// Traefik's chart under another name: that class.
			name:   "Traefik's IngressClass under another name",
			config: traefikOn(""),
			objs:   append(labNodes(), traefikIngressClass("edge")),
			want:   &k4allv1alpha1.IngressStatus{IP: "192.0.2.10", Domain: "192.0.2.10.nip.io", ClassName: "edge"},
		},
		{
			// Not set up by k4all: no control-plane label, any node by
			// name.
			name:   "no control-plane label",
			config: traefikOn(""),
			objs: []client.Object{
				unlabelledNode("b-node", "192.0.2.22"), unlabelledNode("a-node", "192.0.2.21"),
				traefikIngressClass("traefik"),
			},
			want: &k4allv1alpha1.IngressStatus{IP: "192.0.2.21", Domain: "192.0.2.21.nip.io", ClassName: "traefik"},
		},
		{
			name:   "the admin's domain, on a dedicated IP",
			config: onDomain(traefikOn("198.51.100.30"), "apps.example.com"),
			objs:   append(labNodes(), traefikIngressClass("traefik")),
			want:   &k4allv1alpha1.IngressStatus{IP: "198.51.100.30", Domain: "apps.example.com", ClassName: "traefik"},
		},
		{
			name:   "the admin's domain, on the bootstrap node",
			config: onDomain(traefikOn(""), "apps.example.com"),
			objs:   append(labNodes(), traefikIngressClass("traefik")),
			want:   &k4allv1alpha1.IngressStatus{IP: "192.0.2.10", Domain: "apps.example.com", ClassName: "traefik"},
		},
		{
			// Nothing answers under the domain: consoles propose no host.
			name:   "the admin's domain, and no node to choose",
			config: onDomain(traefikOn(""), "apps.example.com"),
			objs:   []client.Object{traefikIngressClass("traefik")},
			want:   nil,
		},
		{
			name:   "no node to choose",
			config: traefikOn(""),
			objs:   []client.Object{traefikIngressClass("traefik")},
			want:   nil,
		},
	}
}

// onDomain is config with the admin's ingress domain.
func onDomain(config k4allv1alpha1.ClusterConfigSpec, domain string) k4allv1alpha1.ClusterConfigSpec {
	config.Ingress.Domain = domain
	return config
}

func TestReadIngressStatus(t *testing.T) {
	for _, tc := range ingressCases() {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(operatorscheme.New()).WithObjects(tc.objs...).Build()
			got, err := hooks.ReadIngressStatus(context.Background(), c, tc.config)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("status.ingress = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// The dashboard is dashboard.<ingress domain>, on k4all's class when it
// creates the Ingress: the hook and status.ingress agree in every case. With
// no ingress IP there is neither a dashboard Ingress nor a status.ingress.
func TestDashboardHostIsTheIngressDomain(t *testing.T) {
	for _, tc := range ingressCases() {
		t.Run(tc.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(dashboardScheme()).WithObjects(append(tc.objs, redirectMiddleware())...).Build()
			ctx := context.Background()

			hook := hooks.NewRegistry(c, logr.Discard()).Get("headlamp")
			if err := hook.PostInstall(ctx, k4allv1alpha1.ComponentSpec{Namespace: "headlamp"}, tc.config); err != nil {
				t.Fatal(err)
			}
			st, err := hooks.ReadIngressStatus(ctx, c, tc.config)
			if err != nil {
				t.Fatal(err)
			}
			ing := &networkingv1.Ingress{}
			err = c.Get(ctx, types.NamespacedName{Namespace: "headlamp", Name: "headlamp"}, ing)
			if st == nil {
				if !apierrors.IsNotFound(err) {
					t.Fatalf("no status.ingress, but the dashboard Ingress is %+v (%v)", ing.Spec.Rules, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			host := "dashboard." + st.Domain
			if got := ing.Annotations[hooks.DashboardHostAnnotation]; got != host {
				t.Errorf("%s = %q, want %q", hooks.DashboardHostAnnotation, got, host)
			}
			if got := hosts(ing); !reflect.DeepEqual(got, []string{host}) {
				t.Errorf("hosts = %v, want [%s]", got, host)
			}
			if got := class(ing); got != st.ClassName {
				t.Errorf("class %q, status.ingress.className %q", got, st.ClassName)
			}
		})
	}
}

// A list that fails is an error, not an absent status.ingress: the status
// keeps what it had rather than dropping the address. The nodes are listed
// only without a dedicated IP.
func TestReadIngressStatus_AFailedListIsAnError(t *testing.T) {
	cases := []struct {
		name  string
		fails client.ObjectList
	}{
		{name: "IngressClasses", fails: &networkingv1.IngressClassList{}},
		{name: "nodes", fails: &corev1.NodeList{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := fake.NewClientBuilder().WithScheme(operatorscheme.New()).
				WithObjects(append(labNodes(), traefikIngressClass("traefik"))...).Build()
			c := failingList(base, tc.fails)
			got, err := hooks.ReadIngressStatus(context.Background(), c, traefikOn(""))
			if err == nil {
				t.Fatalf("status.ingress = %+v and no error, want the list's error", got)
			}
		})
	}
}

// The hook leaves the dashboard Ingress alone when it cannot list the nodes
// (no dedicated IP): Headlamp's install does not fail for it.
func TestHeadlampHook_SkipsTheIngressWhenTheNodesCannotBeListed(t *testing.T) {
	base := fake.NewClientBuilder().WithScheme(dashboardScheme()).
		WithObjects(append(labNodes(), traefikIngressClass("traefik"), redirectMiddleware())...).Build()
	c := failingList(base, &corev1.NodeList{})
	ctx := context.Background()

	hook := hooks.NewRegistry(c, logr.Discard()).Get("headlamp")
	if err := hook.PostInstall(ctx, k4allv1alpha1.ComponentSpec{Namespace: "headlamp"}, traefikOn("")); err != nil {
		t.Fatalf("PostInstall: %v, want the Ingress skipped without an error", err)
	}
	err := c.Get(ctx, types.NamespacedName{Namespace: "headlamp", Name: "headlamp"}, &networkingv1.Ingress{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("dashboard Ingress: %v, want none", err)
	}
}

// failingList is c with every list of the type of fails failing.
func failingList(c client.WithWatch, fails client.ObjectList) client.Client {
	return interceptor.NewClient(c, interceptor.Funcs{
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if reflect.TypeOf(list) == reflect.TypeOf(fails) {
				return errors.New("the cache is not synced")
			}
			return cl.List(ctx, list, opts...)
		},
	})
}

// unlabelledNode is a node with InternalIP ip and no k4all label or
// annotation.
func unlabelledNode(name, ip string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}}},
	}
}
