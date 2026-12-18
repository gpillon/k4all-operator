package controller

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const nodeIP = "192.168.56.100"

// traefikValues returns the Helm values the operator computes for the traefik
// component on a single-node cluster whose node has InternalIP nodeIP.
// Expected values follow IngressNginxHook, which Traefik replaces in v2.6.0.
func traefikValues(t *testing.T, config k4allv1alpha1.ClusterConfigSpec) map[string]interface{} {
	t.Helper()
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "k4all"},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: nodeIP},
		}},
	}
	r := &ReleaseReconciler{
		hookReg: hooks.NewRegistry(fake.NewClientBuilder().WithObjects(node).Build(), logr.Discard()),
	}
	got, err := r.componentValues(context.Background(), "traefik", k4allv1alpha1.ComponentSpec{}, config, nil)
	if err != nil {
		t.Fatal(err)
	}
	return normalize(t, got)
}

// An existing cluster only has ingress.nginx: Traefik takes its place on the
// node's own ports 80/443, as nginx did without a dedicated IP or kube-vip.
func TestComponentValues_TraefikTakesOverNginxHostPorts(t *testing.T) {
	config := k4allv1alpha1.ClusterConfigSpec{
		Ingress: k4allv1alpha1.IngressConfig{Nginx: &k4allv1alpha1.NginxIngressConfig{IsDefault: true}},
	}

	got := traefikValues(t, config)

	expectValue(t, got, float64(80), "ports", "web", "hostPort")
	expectValue(t, got, float64(443), "ports", "websecure", "hostPort")
	expectValue(t, got, "ClusterIP", "service", "spec", "type")
	expectValue(t, got, []interface{}{nodeIP}, "service", "spec", "externalIPs")
	expectValue(t, got, "traefik", "service", "labels", "k4all-ingress")
	expectValue(t, got, true, "ingressClass", "isDefaultClass")
	// With host ports a surge pod cannot start next to the old one.
	expectValue(t, got, float64(1), "updateStrategy", "rollingUpdate", "maxUnavailable")
	expectValue(t, got, float64(0), "updateStrategy", "rollingUpdate", "maxSurge")
}

func TestComponentValues_TraefikDedicatedIPUsesALoadBalancer(t *testing.T) {
	config := k4allv1alpha1.ClusterConfigSpec{
		Ingress: k4allv1alpha1.IngressConfig{Nginx: &k4allv1alpha1.NginxIngressConfig{
			DedicatedIP: "192.168.56.200", IsDefault: true,
		}},
	}

	got := traefikValues(t, config)

	expectValue(t, got, "LoadBalancer", "service", "spec", "type")
	expectValue(t, got, "192.168.56.200", "service", "spec", "loadBalancerIP")
	for _, path := range [][]string{
		{"ports", "web", "hostPort"},
		{"ports", "websecure", "hostPort"},
		{"service", "spec", "externalIPs"},
		{"service", "spec", "loadBalancerClass"}, // MetalLB's, without a class
	} {
		if v, ok := valueAt(got, path...); ok {
			t.Errorf("%v = %v, want unset with a dedicated IP", path, v)
		}
	}
}

// Not the default class, without a dedicated IP: the service carries the
// node IP, as nginx's did.
func TestComponentValues_TraefikWithoutHostPorts(t *testing.T) {
	got := traefikValues(t, k4allv1alpha1.ClusterConfigSpec{
		Ingress: k4allv1alpha1.IngressConfig{Nginx: &k4allv1alpha1.NginxIngressConfig{IsDefault: false}},
	})

	expectValue(t, got, "LoadBalancer", "service", "spec", "type")
	expectValue(t, got, nodeIP, "service", "spec", "loadBalancerIP")
	expectValue(t, got, []interface{}{nodeIP}, "service", "spec", "externalIPs")
	expectNoHostPorts(t, got)
	if v, ok := valueAt(got, "service", "spec", "loadBalancerClass"); ok {
		t.Errorf("loadBalancerClass = %v, want none", v)
	}
}

func kubeVIPCluster(ingress k4allv1alpha1.IngressConfig) k4allv1alpha1.ClusterConfigSpec {
	return k4allv1alpha1.ClusterConfigSpec{
		Cluster: k4allv1alpha1.ControlPlaneConfig{HA: k4allv1alpha1.HAConfig{Type: "kubevip"}},
		Ingress: ingress,
	}
}

// With HA kube-vip, the host's kube-vip (lb_class_only) announces the
// ingress IP, not MetalLB: the service asks for it through its class.
func TestComponentValues_TraefikDedicatedIPOnKubeVIP(t *testing.T) {
	got := traefikValues(t, kubeVIPCluster(k4allv1alpha1.IngressConfig{
		Traefik: &k4allv1alpha1.TraefikIngressConfig{DedicatedIP: "198.51.100.201", IsDefault: true},
	}))

	expectValue(t, got, "LoadBalancer", "service", "spec", "type")
	expectValue(t, got, "198.51.100.201", "service", "spec", "loadBalancerIP")
	expectValue(t, got, "kube-vip.io/kube-vip-class", "service", "spec", "loadBalancerClass")
	expectNoHostPorts(t, got)
}

// Without a dedicated IP there is no address for kube-vip to announce: a
// node's IP is that node's, and the API VIP is announced already. Traefik,
// a DaemonSet on the control planes, takes their ports 80/443, so the
// routes answer on every control plane and on the API VIP.
func TestComponentValues_TraefikOnKubeVIPWithoutDedicatedIPUsesHostPorts(t *testing.T) {
	got := traefikValues(t, kubeVIPCluster(k4allv1alpha1.IngressConfig{
		Traefik: &k4allv1alpha1.TraefikIngressConfig{IsDefault: true},
	}))

	expectValue(t, got, "ClusterIP", "service", "spec", "type")
	expectValue(t, got, float64(80), "ports", "web", "hostPort")
	expectValue(t, got, float64(443), "ports", "websecure", "hostPort")
	for _, path := range [][]string{
		{"service", "spec", "loadBalancerClass"},
		{"service", "spec", "loadBalancerIP"},
	} {
		if v, ok := valueAt(got, path...); ok {
			t.Errorf("%v = %v, want unset", path, v)
		}
	}
}

// Once ingress.traefik is present it wins, even when it is all defaults:
// nginx settings are only the fallback for clusters installed before v2.6.0.
func TestComponentValues_TraefikConfigWinsOverNginx(t *testing.T) {
	config := k4allv1alpha1.ClusterConfigSpec{
		Ingress: k4allv1alpha1.IngressConfig{
			Nginx:   &k4allv1alpha1.NginxIngressConfig{DedicatedIP: "192.168.56.200", IsDefault: true},
			Traefik: &k4allv1alpha1.TraefikIngressConfig{},
		},
	}

	got := traefikValues(t, config)

	expectValue(t, got, false, "ingressClass", "isDefaultClass")
	expectValue(t, got, nodeIP, "service", "spec", "loadBalancerIP")
}

// #103: operator v0.7.0 published Traefik and the dashboard on the first
// node the cache listed, a worker at times, and recorded their appliedHash
// without that address. The address of the node chosen is now an input of
// both: a cluster coming from v0.7.0 applies each once more, and the
// values and the dashboard's Ingress move to the control plane. With a
// dedicated IP the nodes are no input, and nothing is applied again.
func TestReconcile_TheIngressNodeAppliesTraefikAndHeadlampAgain(t *testing.T) {
	for _, tc := range []struct {
		name      string
		dedicated string
		want      k4allv1alpha1.ComponentState
	}{
		{"on the node's ports", "", k4allv1alpha1.ComponentStateFailed},
		{"on a dedicated IP", "198.51.100.30", k4allv1alpha1.ComponentStateInstalled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// "unsupported": applying fails at once, so Failed means applied again.
			spec := k4allv1alpha1.ComponentSpec{Type: "unsupported", Version: "1"}
			config := k4allv1alpha1.ClusterConfigSpec{
				Networking: k4allv1alpha1.NetworkingConfig{CNI: k4allv1alpha1.CNIConfig{Type: calicoCNI}},
				Ingress: k4allv1alpha1.IngressConfig{Traefik: &k4allv1alpha1.TraefikIngressConfig{
					IsDefault: true, DedicatedIP: tc.dedicated}},
			}
			v070 := &ReleaseReconciler{hookReg: hooks.NewRegistry(nil, logr.Discard())}
			status := map[string]k4allv1alpha1.ComponentStatus{}
			for _, name := range []string{"traefik", "headlamp"} {
				status[name] = k4allv1alpha1.ComponentStatus{State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: "1",
					AppliedHash: v070.appliedHash(name, spec, config, nil)}
			}
			cl := newCluster(t, map[string]k4allv1alpha1.ComponentSpec{"traefik": spec, "headlamp": spec}, status)
			cc := &k4allv1alpha1.ClusterConfig{}
			if err := cl.c.Get(context.Background(), client.ObjectKey{Name: "k4all-cluster-config"}, cc); err != nil {
				t.Fatal(err)
			}
			cc.Spec = config
			if err := cl.c.Update(context.Background(), cc); err != nil {
				t.Fatal(err)
			}
			// The cluster runs Traefik: the dashboard is on its dedicated IP.
			class := &networkingv1.IngressClass{ObjectMeta: metav1.ObjectMeta{Name: "traefik"},
				Spec: networkingv1.IngressClassSpec{Controller: "traefik.io/ingress-controller"}}
			if err := cl.c.Create(context.Background(), class); err != nil {
				t.Fatal(err)
			}
			for _, n := range []*corev1.Node{
				{ObjectMeta: metav1.ObjectMeta{Name: "a-worker"},
					Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.0.2.11"}}}},
				{ObjectMeta: metav1.ObjectMeta{Name: "x-boot", Labels: map[string]string{"node-role.kubernetes.io/control-plane": ""}},
					Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.0.2.10"}}}},
			} {
				if err := cl.c.Create(context.Background(), n); err != nil {
					t.Fatal(err)
				}
			}

			cl.reconcile()
			for _, name := range []string{"traefik", "headlamp"} {
				if st := cl.state(name); st != tc.want {
					t.Errorf("%s: %s, want %s", name, st, tc.want)
				}
			}
		})
	}
}

// traefikValuesWith is traefikValues with the release's values for Traefik
// and the ClusterConfig's componentOverrides.traefik, each when not "".
func traefikValuesWith(t *testing.T, release, override string) map[string]interface{} {
	t.Helper()
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "k4all"},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: nodeIP},
		}},
	}
	r := &ReleaseReconciler{
		hookReg: hooks.NewRegistry(fake.NewClientBuilder().WithObjects(node).Build(), logr.Discard()),
	}
	spec := k4allv1alpha1.ComponentSpec{}
	if release != "" {
		spec.Values = overrideValues(t, release)
	}
	config := k4allv1alpha1.ClusterConfigSpec{
		Ingress: k4allv1alpha1.IngressConfig{Traefik: &k4allv1alpha1.TraefikIngressConfig{IsDefault: true}},
	}
	if override != "" {
		config.ComponentOverrides = map[string]k4allv1alpha1.ComponentOverride{
			"traefik": {Values: overrideValues(t, override)},
		}
	}
	got, err := r.componentValues(context.Background(), "traefik", spec, config, nil)
	if err != nil {
		t.Fatal(err)
	}
	return normalize(t, got)
}

// #138: Traefik v3 reads a request for at most 60 s on an entry point, so an
// upload to CDI's upload proxy that takes longer (an ISO from a browser)
// got a 504. The HTTPS entry point reads for up to 12 h, as long as Hangar
// waits for an upload, unless the release or the admin sets a limit.
// componentValues is what the engine layers on the release's values: the
// release's own timeout stays when it leaves it out.
func TestComponentValues_TraefikReadsLongUploads(t *testing.T) {
	timeout := []string{"ports", "websecure", "transport", "respondingTimeouts", "readTimeout"}

	expectValue(t, traefikValuesWith(t, "", ""), "12h", timeout...)

	release := `{"ports":{"websecure":{"transport":{"respondingTimeouts":{"readTimeout":"30m"}}}}}`
	if v, ok := valueAt(traefikValuesWith(t, release, ""), timeout...); ok {
		t.Errorf("%v = %v over the release's 30m, want it left out", timeout, v)
	}

	override := `{"ports":{"websecure":{"transport":{"respondingTimeouts":{"readTimeout":"2h"}}}}}`
	expectValue(t, traefikValuesWith(t, release, override), "2h", timeout...)
	expectValue(t, traefikValuesWith(t, "", override), "2h", timeout...)
	// The plain HTTP entry point keeps Traefik's default.
	if v, ok := valueAt(traefikValuesWith(t, "", ""), "ports", "web", "transport"); ok {
		t.Errorf("ports.web.transport = %v, want unset", v)
	}
}

// The read limit is a value no ClusterConfig change brings: a values
// revision makes every cluster apply Traefik once after the operator upgrade.
func TestTraefikHook_HasAValuesRevision(t *testing.T) {
	rev, ok := hooks.NewRegistry(nil, logr.Discard()).Get("traefik").(hooks.ValuesRevisioner)
	if !ok || rev.ValuesRevision() == "" {
		t.Fatal("the traefik hook has no values revision")
	}
}

// expectNoHostPorts checks that Traefik does not take the node's ports.
func expectNoHostPorts(t *testing.T, values map[string]interface{}) {
	t.Helper()
	for _, port := range []string{"web", "websecure"} {
		if v, ok := valueAt(values, "ports", port, "hostPort"); ok {
			t.Errorf("ports.%s.hostPort = %v, want no host ports", port, v)
		}
	}
}
