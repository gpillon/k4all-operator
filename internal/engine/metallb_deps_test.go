package engine

import (
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// A cluster installed with k4all v2.6.0 or later has ingress.traefik and no
// nginx key. On Cilium, MetalLB only comes up for dedicated ingress IPs, and
// Traefik's is one of them.
func TestFilterActiveComponents_MetalLBForTraefikDedicatedIP(t *testing.T) {
	components := map[string]k4allv1alpha1.ComponentSpec{
		"metallb": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "v0.16.2"},
	}
	config := k4allv1alpha1.ClusterConfigSpec{
		Networking: k4allv1alpha1.NetworkingConfig{CNI: k4allv1alpha1.CNIConfig{Type: "cilium"}},
		Ingress: k4allv1alpha1.IngressConfig{
			Traefik: &k4allv1alpha1.TraefikIngressConfig{DedicatedIP: "198.51.100.193", IsDefault: true},
		},
	}

	if _, ok := FilterActiveComponents(components, config)["metallb"]; !ok {
		t.Error("metallb not installed on Cilium with ingress.traefik.dedicatedIP set")
	}
}

// MetalLBWanted is the rule of the component's install, read by the Cilium
// hook too (gpillon/k4all#176).
func TestMetalLBWanted(t *testing.T) {
	for _, tc := range []struct {
		name, cni, ip string
		want          bool
	}{
		{"Calico", "calico", "", true},
		{"Calico with a dedicated IP", "calico", "198.51.100.193", true},
		{"no CNI of k4all's", "none", "", true},
		{"Cilium", "cilium", "", false},
		{"Cilium with a dedicated IP", "cilium", "198.51.100.193", true},
	} {
		config := k4allv1alpha1.ClusterConfigSpec{Ingress: k4allv1alpha1.IngressConfig{
			Traefik: &k4allv1alpha1.TraefikIngressConfig{DedicatedIP: tc.ip}}}
		config.Networking.CNI.Type = tc.cni
		_, installed := FilterActiveComponents(map[string]k4allv1alpha1.ComponentSpec{"metallb": {}}, config)["metallb"]
		if got := MetalLBWanted(config); got != tc.want || installed != tc.want {
			t.Errorf("%s: wanted %t, installed %t; want %t", tc.name, got, installed, tc.want)
		}
	}
}
