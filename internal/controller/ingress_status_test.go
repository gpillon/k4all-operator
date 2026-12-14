package controller

import (
	"context"
	"errors"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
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
