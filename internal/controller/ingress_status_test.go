package controller

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

// ingressCluster is a cluster whose bootstrap control plane has InternalIP
// 192.0.2.10, with Traefik's IngressClass.
func ingressCluster(t *testing.T) *cluster {
	t.Helper()
	cl := newCluster(t,
		map[string]k4allv1alpha1.ComponentSpec{"probe": {Type: "unsupported", Version: "1"}},
		map[string]k4allv1alpha1.ComponentStatus{"probe": {State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: "1"}},
	)
	boot := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "boot",
			Labels:      map[string]string{"node-role.kubernetes.io/control-plane": ""},
			Annotations: map[string]string{k4allv1alpha1.NodeTypeAnnotation: "bootstrap"},
		},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.0.2.10"}}},
	}
	traefik := &networkingv1.IngressClass{
		ObjectMeta: metav1.ObjectMeta{Name: "traefik"},
		Spec:       networkingv1.IngressClassSpec{Controller: "traefik.io/ingress-controller"},
	}
	for _, obj := range []client.Object{boot, traefik} {
		if err := cl.c.Create(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
	}
	return cl
}

func (cl *cluster) ingressStatus() *k4allv1alpha1.IngressStatus {
	cl.t.Helper()
	cc := &k4allv1alpha1.ClusterConfig{}
	if err := cl.c.Get(context.Background(), client.ObjectKey{Name: "k4all-cluster-config"}, cc); err != nil {
		cl.t.Fatal(err)
	}
	return cc.Status.Ingress
}

// #129: every release reconcile writes status.ingress, the ingress IP, the
// ingress domain and k4all's IngressClass, through the status write that
// copies only the release reconciler's own fields (copyReleaseStatus).
func TestReconcile_WritesTheIngressStatus(t *testing.T) {
	cl := ingressCluster(t)

	cl.reconcile()

	want := &k4allv1alpha1.IngressStatus{IP: "192.0.2.10", Domain: "192.0.2.10.nip.io", ClassName: "traefik"}
	if got := cl.ingressStatus(); !reflect.DeepEqual(got, want) {
		t.Errorf("status.ingress = %+v, want %+v", got, want)
	}
}

// #131: the admin's domain takes the place of <IP>.nip.io in status.ingress.
func TestReconcile_TheIngressStatusHasTheAdminsDomain(t *testing.T) {
	cl := ingressCluster(t)
	cc := &k4allv1alpha1.ClusterConfig{}
	if err := cl.c.Get(context.Background(), client.ObjectKey{Name: "k4all-cluster-config"}, cc); err != nil {
		t.Fatal(err)
	}
	cc.Spec.Ingress.Domain = "apps.example.com"
	if err := cl.c.Update(context.Background(), cc); err != nil {
		t.Fatal(err)
	}

	cl.reconcile()

	want := &k4allv1alpha1.IngressStatus{IP: "192.0.2.10", Domain: "apps.example.com", ClassName: "traefik"}
	if got := cl.ingressStatus(); !reflect.DeepEqual(got, want) {
		t.Errorf("status.ingress = %+v, want %+v", got, want)
	}
}

// #131: setting, changing and removing the domain applies Headlamp again, for
// the dashboard's host, and no other component.
func TestAppliedHash_TheIngressDomainAppliesHeadlampAlone(t *testing.T) {
	cl := ingressCluster(t)
	r := &ReleaseReconciler{Client: cl.c, Log: logr.Discard(), hookReg: hooks.NewRegistry(cl.c, logr.Discard())}
	spec := k4allv1alpha1.ComponentSpec{Type: "helm", Version: "1.0.0"}
	hash := func(name, domain string) string {
		t.Helper()
		var config k4allv1alpha1.ClusterConfigSpec
		config.Networking.CNI.Type = ciliumCNI
		config.Ingress.Traefik = &k4allv1alpha1.TraefikIngressConfig{IsDefault: true, DedicatedIP: "192.0.2.80"}
		config.Ingress.Domain = domain
		got, _, err := r.appliedHashWithInputs(context.Background(), name, spec, config, nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return got
	}
	for _, name := range hookedComponents {
		none, one, other := hash(name, ""), hash(name, "apps.example.com"), hash(name, "k4all.example.net")
		if name == "headlamp" {
			if none == one || one == other || none == other {
				t.Errorf("headlamp: a change of the domain does not apply it again (%s, %s, %s)", none, one, other)
			}
		} else if none != one || one != other {
			t.Errorf("%s: a change of the domain applies it again", name)
		}
	}
}

// The CRD takes a DNS name as the domain and refuses the rest with a message
// that says what to type.
func TestIngressDomainAPI_Validation(t *testing.T) {
	c := envtestClient(t)
	label := strings.Repeat("a", 63)
	create := func(domain string) error {
		cc := &k4allv1alpha1.ClusterConfig{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "ingress-domain-"},
			Spec: k4allv1alpha1.ClusterConfigSpec{
				Networking: k4allv1alpha1.NetworkingConfig{CNI: k4allv1alpha1.CNIConfig{Type: "calico"}},
				Ingress:    k4allv1alpha1.IngressConfig{Domain: domain},
			},
		}
		return c.Create(context.Background(), cc, client.DryRunAll)
	}
	for _, domain := range []string{"", "apps.example.com", "lan", "k4all-1.lab.example", "192.0.2.10.nip.io", label + ".example.com"} {
		if err := create(domain); err != nil {
			t.Errorf("%q refused: %v", domain, err)
		}
	}
	for _, domain := range []string{
		"*.apps.example.com", "192.0.2.10", "2001:db8::10", "Apps.example.com", "https://apps.example.com",
		"apps.example.com:443", "apps.example.com.", ".example.com", "apps..example.com", "-apps.example.com", "apps_1.example.com",
		"apps.example.com ", label + "a.example.com",
	} {
		err := create(domain)
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "type the domain alone, in small letters, e.g. apps.example.com") {
			t.Errorf("%q: %v, want it refused with what to type", domain, err)
		}
	}
	// A name of 63 characters in front still makes a host of 253 at most.
	long := strings.Repeat(label[:62]+".", 3)
	if err := create(long[:188] + "a"); err != nil {
		t.Errorf("189 characters refused: %v", err)
	}
	if err := create(long + "a"); !apierrors.IsInvalid(err) {
		t.Errorf("190 characters: %v, want it refused", err)
	}
}

// Without an ingress IP (no dedicated IP, no node left to choose) the
// reconcile removes status.ingress: consoles then propose no host rather than
// a stale one.
func TestReconcile_RemovesTheIngressStatusWithoutAnIngressIP(t *testing.T) {
	cl := ingressCluster(t)
	cl.reconcile()
	if cl.ingressStatus() == nil {
		t.Fatal("no status.ingress after the first reconcile")
	}
	if err := cl.c.Delete(context.Background(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "boot"}}); err != nil {
		t.Fatal(err)
	}

	cl.reconcile()

	if got := cl.ingressStatus(); got != nil {
		t.Errorf("status.ingress = %+v, want none", got)
	}
}

// A reconcile that cannot read where the ingress controller answers (here
// the IngressClasses: the reconcile needs the nodes for other things) keeps
// status.ingress as it was.
func TestReconcile_KeepsTheIngressStatusWhenItCannotBeRead(t *testing.T) {
	cl := ingressCluster(t)
	cl.reconcile()
	before := cl.ingressStatus()
	if before == nil {
		t.Fatal("no status.ingress after the first reconcile")
	}
	cl.r.Client = interceptor.NewClient(cl.c.(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*networkingv1.IngressClassList); ok {
				return errors.New("the cache is not synced")
			}
			return c.List(ctx, list, opts...)
		},
	})

	cl.reconcile()

	if got := cl.ingressStatus(); !reflect.DeepEqual(got, before) {
		t.Errorf("status.ingress = %+v, want it kept: %+v", got, before)
	}
}

// The CRD keeps status.ingress, and lets the reconcile remove it: an API
// server prunes a status field its schema does not list, which the fake
// client of the tests above does not.
func TestIngressStatusAPI_TheCRDKeepsIt(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()
	cc := &k4allv1alpha1.ClusterConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "ingress-status-api"},
		Spec: k4allv1alpha1.ClusterConfigSpec{
			Networking: k4allv1alpha1.NetworkingConfig{CNI: k4allv1alpha1.CNIConfig{Type: "calico"}},
		},
	}
	if err := c.Create(ctx, cc); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), cc) })
	read := func() *k4allv1alpha1.IngressStatus {
		t.Helper()
		got := &k4allv1alpha1.ClusterConfig{}
		if err := c.Get(ctx, client.ObjectKeyFromObject(cc), got); err != nil {
			t.Fatal(err)
		}
		return got.Status.Ingress
	}

	want := &k4allv1alpha1.IngressStatus{IP: "192.0.2.10", Domain: "192.0.2.10.nip.io", ClassName: "traefik"}
	cc.Status.Ingress = want.DeepCopy()
	if err := c.Status().Update(ctx, cc); err != nil {
		t.Fatal(err)
	}
	if got := read(); !reflect.DeepEqual(got, want) {
		t.Fatalf("status.ingress read back %+v, want %+v", got, want)
	}

	cc.Status.Ingress = nil
	if err := c.Status().Update(ctx, cc); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != nil {
		t.Errorf("status.ingress read back %+v after its removal, want none", got)
	}
}
