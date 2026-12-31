package controller

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// #267: up to operator v0.9.x a ClusterConfig with ingress.nginx and no
// ingress.traefik gave Traefik the settings of the old key. The CRD without
// that key takes them away at the moment it is applied: the API server drops
// ingress.nginx from the stored object at every read, whichever operator runs,
// and leaves no trace that it was there. So nothing in this operator can keep
// Traefik's dedicated IP, its ports on the node or its default class. A copy
// in ingress.traefik, made before the CRD is applied (the k4all v2.9.0 upgrade
// makes it), does. Not on a cluster with HA kube-vip and a dedicated IP: the
// copy gives the address from MetalLB to kube-vip, and with it a
// loadBalancerClass, which the API server refuses on Traefik's existing
// Service.
//
// The CRD is this tree's under a group of its own: the other tests share the
// API server and its ClusterConfig CRD.
func TestClusterConfigCRD_WithoutIngressNginxDropsTheStoredSettings(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()
	const group = "ingress-nginx-removed.example.com"

	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "crd", "bases", "k4all.magesgate.com_clusterconfigs.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	now := &apiextensionsv1.CustomResourceDefinition{}
	if err := yaml.Unmarshal(raw, now); err != nil {
		t.Fatal(err)
	}
	now.Name, now.Spec.Group = now.Spec.Names.Plural+"."+group, group
	version := now.Spec.Versions[0].Name

	// The CRD of operator v0.9.x, as far as the ingress goes.
	before := now.DeepCopy()
	ingress := before.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties["ingress"].Properties
	if _, there := ingress["nginx"]; there {
		t.Fatal("the CRD still has spec.ingress.nginx")
	}
	ingress["nginx"] = apiextensionsv1.JSONSchemaProps{Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{
		"dedicatedIP": {Type: "string"},
		"isDefault":   {Type: "boolean", Default: &apiextensionsv1.JSON{Raw: []byte("true")}},
	}}
	cfg := envtestConfig(t)
	if _, err := envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{CRDs: []*apiextensionsv1.CustomResourceDefinition{before}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = envtest.UninstallCRDs(cfg, envtest.CRDInstallOptions{CRDs: []*apiextensionsv1.CustomResourceDefinition{now}})
	})

	const dedicated = "192.168.56.200"
	onDedicatedIP := map[string]interface{}{"dedicatedIP": dedicated, "isDefault": true}
	onNodePorts := map[string]interface{}{"dedicatedIP": "", "isDefault": true}
	stored := map[string]map[string]interface{}{
		"old-key-dedicated-ip":    {"nginx": onDedicatedIP},
		"copied-dedicated-ip":     {"nginx": onDedicatedIP, "traefik": onDedicatedIP},
		"old-key-the-nodes-ports": {"nginx": onNodePorts},
		"copied-the-nodes-ports":  {"nginx": onNodePorts, "traefik": onNodePorts},
	}
	read := func(name string) *unstructured.Unstructured {
		t.Helper()
		u := &unstructured.Unstructured{}
		u.SetAPIVersion(group + "/" + version)
		u.SetKind("ClusterConfig")
		if err := c.Get(ctx, client.ObjectKey{Name: name}, u); err != nil {
			t.Fatal(err)
		}
		return u
	}
	hasOldKey := func(name string) bool {
		_, there, _ := unstructured.NestedMap(read(name).Object, "spec", "ingress", "nginx")
		return there
	}
	for name, settings := range stored {
		u := &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": group + "/" + version, "kind": "ClusterConfig",
			"metadata": map[string]interface{}{"name": name},
			"spec": map[string]interface{}{
				"networking": map[string]interface{}{"cni": map[string]interface{}{"type": ciliumCNI}},
				"cluster":    map[string]interface{}{},
				"features":   map[string]interface{}{},
				"ingress":    runtime.DeepCopyJSON(settings),
			},
		}}
		if err := c.Create(ctx, u); err != nil {
			t.Fatal(err)
		}
		if !hasOldKey(name) {
			t.Fatalf("%s: ingress.nginx is not stored under the CRD before", name)
		}
	}

	// The upgrade applies the CRD; nobody writes the ClusterConfigs.
	live := &apiextensionsv1.CustomResourceDefinition{}
	if err := c.Get(ctx, client.ObjectKey{Name: now.Name}, live); err != nil {
		t.Fatal(err)
	}
	live.Spec = now.Spec
	if err := c.Update(ctx, live); err != nil {
		t.Fatal(err)
	}
	specs := map[string]k4allv1alpha1.ClusterConfigSpec{}
	for name := range stored {
		for deadline := time.Now().Add(30 * time.Second); hasOldKey(name); time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: ingress.nginx is still read 30 s after the CRD without it", name)
			}
		}
		cc := &k4allv1alpha1.ClusterConfig{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(read(name).Object, cc); err != nil {
			t.Fatal(err)
		}
		specs[name] = cc.Spec
	}

	// The dedicated IP: gone with the old key, and MetalLB with it on Cilium.
	lost, kept := specs["old-key-dedicated-ip"], specs["copied-dedicated-ip"]
	expectValue(t, traefikValues(t, lost), nodeIP, "service", "spec", "loadBalancerIP")
	expectValue(t, traefikValues(t, kept), dedicated, "service", "spec", "loadBalancerIP")
	if engine.MetalLBWanted(lost) || !engine.MetalLBWanted(kept) {
		t.Errorf("MetalLB wanted: %t without the copy, %t with it; want false and true",
			engine.MetalLBWanted(lost), engine.MetalLBWanted(kept))
	}
	// Without a dedicated IP: the node's ports and the default class.
	lost, kept = specs["old-key-the-nodes-ports"], specs["copied-the-nodes-ports"]
	expectNoHostPorts(t, traefikValues(t, lost))
	expectValue(t, traefikValues(t, lost), false, "ingressClass", "isDefaultClass")
	expectValue(t, traefikValues(t, kept), float64(443), "ports", "websecure", "hostPort")
	expectValue(t, traefikValues(t, kept), true, "ingressClass", "isDefaultClass")
}
