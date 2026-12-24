package migrations

import (
	"context"
	"errors"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/operatorscheme"
)

const configName = "k4all-cluster-config"

// manifest is a ReleaseManifest with the given component managements.
func manifest(components map[string]k4allv1alpha1.ComponentManagement) *k4allv1alpha1.ReleaseManifest {
	rm := &k4allv1alpha1.ReleaseManifest{
		ObjectMeta: metav1.ObjectMeta{Name: "k4all"},
		Spec:       k4allv1alpha1.ReleaseManifestSpec{Components: map[string]k4allv1alpha1.ComponentSpec{}},
	}
	for name, m := range components {
		rm.Spec.Components[name] = k4allv1alpha1.ComponentSpec{Type: "helm", Version: "1", Management: m}
	}
	return rm
}

// v26 is the reconcile right after the v2.4.0 sync: Traefik in,
// ingress-nginx Removed but not uninstalled yet (its namespace migration,
// the next one, is not due yet).
func v26() *k4allv1alpha1.ReleaseManifest {
	rm := manifest(map[string]k4allv1alpha1.ComponentManagement{
		"traefik":       k4allv1alpha1.ComponentManagementManaged,
		"ingress-nginx": k4allv1alpha1.ComponentManagementRemoved,
	})
	rm.Status.Components = map[string]k4allv1alpha1.ComponentStatus{
		"ingress-nginx": {State: k4allv1alpha1.ComponentStateInstalled},
	}
	return rm
}

func clusterConfig(ingress k4allv1alpha1.IngressConfig, annotations map[string]string) *k4allv1alpha1.ClusterConfig {
	return &k4allv1alpha1.ClusterConfig{
		ObjectMeta: metav1.ObjectMeta{Name: configName, Annotations: annotations},
		Spec: k4allv1alpha1.ClusterConfigSpec{
			Networking: k4allv1alpha1.NetworkingConfig{CNI: k4allv1alpha1.CNIConfig{Type: "calico"}},
			Ingress:    ingress,
		},
	}
}

func newClient(t *testing.T, cc *k4allv1alpha1.ClusterConfig, cluster ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(operatorscheme.New()).WithObjects(append(cluster, cc)...).Build()
}

// run runs the migrations on cc and returns what is stored afterwards.
func run(t *testing.T, rm *k4allv1alpha1.ReleaseManifest, cc *k4allv1alpha1.ClusterConfig, cluster ...client.Object) (*k4allv1alpha1.ClusterConfig, bool) {
	t.Helper()
	c := newClient(t, cc, cluster...)
	inMemory := &k4allv1alpha1.ClusterConfig{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: configName}, inMemory); err != nil {
		t.Fatal(err)
	}
	changed, err := Run(context.Background(), c, rm, inMemory)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	stored := &k4allv1alpha1.ClusterConfig{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: configName}, stored); err != nil {
		t.Fatal(err)
	}
	if inMemory.ResourceVersion != stored.ResourceVersion {
		t.Errorf("Run left the caller's ClusterConfig at resourceVersion %s, stored is %s",
			inMemory.ResourceVersion, stored.ResourceVersion)
	}
	return stored, changed
}

// v27 is a cluster of k4all v2.7: Traefik in, ingress-nginx gone for good.
func v27() *k4allv1alpha1.ReleaseManifest {
	return manifest(map[string]k4allv1alpha1.ComponentManagement{
		"traefik": k4allv1alpha1.ComponentManagementManaged,
	})
}

// A ClusterConfig with no ingress.traefik gets the settings of the Traefik
// that runs: those of an ingress.nginx the API server no longer keeps.
func TestRun_ReadsTheSettingsOfTheRunningTraefik(t *testing.T) {
	service := func(spec corev1.ServiceSpec) *corev1.Service {
		return &corev1.Service{ObjectMeta: metav1.ObjectMeta{
			Name: "traefik", Namespace: "traefik", Labels: map[string]string{"k4all-ingress": "traefik"},
		}, Spec: spec}
	}
	class := func(isDefault string) *networkingv1.IngressClass {
		return &networkingv1.IngressClass{
			ObjectMeta: metav1.ObjectMeta{Name: "traefik", Annotations: map[string]string{
				networkingv1.AnnotationIsDefaultIngressClass: isDefault,
			}},
			Spec: networkingv1.IngressClassSpec{Controller: "traefik.io/ingress-controller"},
		}
	}
	set := &k4allv1alpha1.TraefikIngressConfig{DedicatedIP: "198.51.100.194", IsDefault: true}
	onDedicatedIP := service(corev1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer, LoadBalancerIP: "198.51.100.193"})
	for name, tc := range map[string]struct {
		stored  *k4allv1alpha1.TraefikIngressConfig
		cluster []client.Object
		want    *k4allv1alpha1.TraefikIngressConfig
	}{
		"dedicated IP, not the default class": {nil, []client.Object{onDedicatedIP, class("false")},
			&k4allv1alpha1.TraefikIngressConfig{DedicatedIP: "198.51.100.193"}},
		"dedicated IP, the default class": {nil, []client.Object{onDedicatedIP, class("true")},
			&k4allv1alpha1.TraefikIngressConfig{DedicatedIP: "198.51.100.193", IsDefault: true}},
		"the node's ports": {nil, []client.Object{service(corev1.ServiceSpec{
			Type: corev1.ServiceTypeClusterIP, ExternalIPs: []string{"192.0.2.10"},
		}), class("true")}, &k4allv1alpha1.TraefikIngressConfig{IsDefault: true}},
		// Neither default nor dedicated: loadBalancerIP is the node's own.
		"the node's IP": {nil, []client.Object{service(corev1.ServiceSpec{
			Type: corev1.ServiceTypeLoadBalancer, LoadBalancerIP: "192.0.2.10", ExternalIPs: []string{"192.0.2.10"},
		}), class("false")}, &k4allv1alpha1.TraefikIngressConfig{}},
		"Traefik does not run":        {nil, nil, nil},
		"ingress.traefik already set": {set, []client.Object{onDedicatedIP, class("false")}, set},
	} {
		t.Run(name, func(t *testing.T) {
			got, changed := run(t, v27(), clusterConfig(k4allv1alpha1.IngressConfig{Traefik: tc.stored},
				map[string]string{AppliedAnnotation: "2"}), tc.cluster...)

			if !changed || got.Annotations[AppliedAnnotation] != "3" {
				t.Errorf("changed %t, %s = %q; want true and \"3\"", changed, AppliedAnnotation, got.Annotations[AppliedAnnotation])
			}
			if !reflect.DeepEqual(got.Spec.Ingress.Traefik, tc.want) {
				t.Errorf("ingress.traefik = %+v, want %+v", got.Spec.Ingress.Traefik, tc.want)
			}
		})
	}
}

// What runs cannot be read: nothing is saved, and the next run tries again.
func TestRun_DoesNotCountAMigrationThatCouldNotRead(t *testing.T) {
	cc := clusterConfig(k4allv1alpha1.IngressConfig{}, map[string]string{AppliedAnnotation: "2"})
	c := interceptor.NewClient(newClient(t, cc).(client.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			return errors.New("no answer")
		},
	})
	if err := c.Get(context.Background(), types.NamespacedName{Name: configName}, cc); err != nil {
		t.Fatal(err)
	}
	if changed, err := Run(context.Background(), c, v27(), cc); err == nil || changed {
		t.Errorf("changed %t, err %v; want an error and no change", changed, err)
	}
	stored := &k4allv1alpha1.ClusterConfig{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: configName}, stored); err != nil {
		t.Fatal(err)
	}
	if v := stored.Annotations[AppliedAnnotation]; v != "2" {
		t.Errorf("%s = %q, want \"2\"", AppliedAnnotation, v)
	}
}

func TestRun_WaitsWhileNginxIsTheController(t *testing.T) {
	for name, rm := range map[string]*k4allv1alpha1.ReleaseManifest{
		"no traefik": manifest(map[string]k4allv1alpha1.ComponentManagement{
			"ingress-nginx": k4allv1alpha1.ComponentManagementManaged,
		}),
		"both managed": manifest(map[string]k4allv1alpha1.ComponentManagement{
			"ingress-nginx": k4allv1alpha1.ComponentManagementManaged,
			"traefik":       k4allv1alpha1.ComponentManagementManaged,
		}),
		"traefik Removed": manifest(map[string]k4allv1alpha1.ComponentManagement{
			"traefik": k4allv1alpha1.ComponentManagementRemoved,
		}),
	} {
		t.Run(name, func(t *testing.T) {
			got, changed := run(t, rm, clusterConfig(k4allv1alpha1.IngressConfig{}, nil))

			if changed {
				t.Error("Run reported a change")
			}
			if v, ok := got.Annotations[AppliedAnnotation]; ok {
				t.Errorf("%s = %q, want none", AppliedAnnotation, v)
			}
		})
	}
}

// A migration runs once: an ingress.traefik removed after it stays out.
func TestRun_RunsOnce(t *testing.T) {
	got, changed := run(t, v27(), clusterConfig(k4allv1alpha1.IngressConfig{},
		map[string]string{AppliedAnnotation: "3"}), &corev1.Service{ObjectMeta: metav1.ObjectMeta{
		Name: "traefik", Namespace: "traefik", Labels: map[string]string{"k4all-ingress": "traefik"},
	}})

	if changed || got.Spec.Ingress.Traefik != nil {
		t.Errorf("changed %t, ingress.traefik %+v; want no change", changed, got.Spec.Ingress.Traefik)
	}
}

func TestRun_RecordsAMigrationWithNothingToMove(t *testing.T) {
	got, changed := run(t, v26(), clusterConfig(k4allv1alpha1.IngressConfig{}, nil))

	if !changed {
		t.Error("Run reported no change")
	}
	if got.Spec.Ingress.Traefik != nil {
		t.Errorf("ingress = %+v, want it empty", got.Spec.Ingress)
	}
	if v := got.Annotations[AppliedAnnotation]; v != "1" {
		t.Errorf("%s = %q, want \"1\"", AppliedAnnotation, v)
	}
}

func TestRun_RefusesAnUnreadableCount(t *testing.T) {
	cc := clusterConfig(k4allv1alpha1.IngressConfig{}, map[string]string{AppliedAnnotation: "one"})
	c := newClient(t, cc)
	if _, err := Run(context.Background(), c, v26(), cc); err == nil {
		t.Error("Run accepted migrations: \"one\"")
	}
}
