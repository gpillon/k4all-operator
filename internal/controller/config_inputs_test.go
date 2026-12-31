package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/engine"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"
)

// allHooked are all the components with a hook.
var allHooked = append(slices.Clone(hookedComponents), hooks.CephCSIDriversComponent, hooks.NFSComponent,
	hooks.VeleroComponent, hooks.CloisterEngineComponent, hooks.CloisterComponent, hooks.MetadataComponent, hooks.MultusComponent)

// operatorHooks are all the hooks the operator starts with.
func operatorHooks(c client.Client) *hooks.Registry {
	r := &ReleaseReconciler{Client: c, Log: logr.Discard(), hookReg: hooks.NewRegistry(c, logr.Discard())}
	r.registerMultusHooks()
	return r.hookReg
}

// concernedBy are the hooked components whose appliedHash differs between
// two ClusterConfigs, sorted.
func concernedBy(before, after k4allv1alpha1.ClusterConfigSpec) []string {
	r := &ReleaseReconciler{Log: logr.Discard(), hookReg: operatorHooks(nil)}
	spec := k4allv1alpha1.ComponentSpec{Type: "helm", Version: "1.0.0"}
	var out []string
	for _, name := range allHooked {
		if r.appliedHash(name, spec, before, nil) != r.appliedHash(name, spec, after, nil) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// An edit of the ClusterConfig applies the components it concerns, and no
// other (k4all-operator#182: features.ovsCni on a Calico cluster applied
// Calico, Headlamp, MetalLB, nmstate, TopoLVM and Traefik again).
func TestAppliedHash_AnEditAppliesOnlyWhatItConcerns(t *testing.T) {
	yes := true
	for _, tc := range []struct {
		name string
		edit func(*k4allv1alpha1.ClusterConfigSpec)
		want string
	}{
		{"nothing", func(*k4allv1alpha1.ClusterConfigSpec) {}, ""},
		{"features.ovsCni", func(c *k4allv1alpha1.ClusterConfigSpec) { c.Features.OVSCNI.Enabled = true }, ""},
		{"features.ovsBridge", func(c *k4allv1alpha1.ClusterConfigSpec) { c.Features.OVSBridge.Enabled = true }, "cilium"},
		{"features.argocd", func(c *k4allv1alpha1.ClusterConfigSpec) { c.Features.ArgoCD.Enabled = true }, ""},
		{"features.virt", func(c *k4allv1alpha1.ClusterConfigSpec) { c.Features.Virt.Enabled = true }, "cilium headlamp velero"},
		{"features.virt.emulation", func(c *k4allv1alpha1.ClusterConfigSpec) { c.Features.Virt.Emulation = "auto" }, ""},
		{"features.virt.kubevirt", func(c *k4allv1alpha1.ClusterConfigSpec) {
			c.Features.Virt.KubeVirt = &k4allv1alpha1.KubeVirtSettings{FeatureGates: []string{"GPU"}}
		}, "kubevirt"},
		{"features.rook", func(c *k4allv1alpha1.ClusterConfigSpec) {
			c.Features.Rook = &k4allv1alpha1.RookConfig{Enabled: true,
				Monitoring: &k4allv1alpha1.RookMonitoring{Enabled: true}}
		}, "ceph-csi-drivers headlamp rook-ceph"},
		{"features.nfs", func(c *k4allv1alpha1.ClusterConfigSpec) { c.Features.NFS = &k4allv1alpha1.NFSConfig{Enabled: true} }, ""},
		{"features.velero", func(c *k4allv1alpha1.ClusterConfigSpec) {
			c.Features.Velero = &k4allv1alpha1.VeleroConfig{Enabled: true}
		}, "headlamp velero"},
		{"storage.defaultClass", func(c *k4allv1alpha1.ClusterConfigSpec) {
			c.Storage = &k4allv1alpha1.StorageConfig{DefaultClass: "ceph-rbd"}
		}, "topolvm"},
		{"cluster.podNetwork", func(c *k4allv1alpha1.ClusterConfigSpec) { c.Cluster.PodNetwork = "10.64.0.0/16" }, "calico cilium"},
		{"cluster.ha", func(c *k4allv1alpha1.ClusterConfigSpec) { c.Cluster.HA.Type = "kubevip" }, "ingress-nginx metallb traefik"},
		{"networking.loadBalancer", func(c *k4allv1alpha1.ClusterConfigSpec) {
			c.Networking.LoadBalancer = &k4allv1alpha1.LoadBalancerConfig{AnnounceFromControlPlane: &yes}
		}, "metallb"},
		{"networking.firewalld", func(c *k4allv1alpha1.ClusterConfigSpec) { c.Networking.Firewalld.Enabled = true }, ""},
		{"networking.cni.cilium", func(c *k4allv1alpha1.ClusterConfigSpec) { c.Networking.CNI.Cilium.Hubble = true }, "cilium"},
		{"the first dedicated ingress IP", func(c *k4allv1alpha1.ClusterConfigSpec) {
			c.Ingress.Traefik = &k4allv1alpha1.TraefikIngressConfig{IsDefault: true, DedicatedIP: "192.0.2.80"}
		}, "cilium headlamp metallb traefik"},
		{"nodes", func(c *k4allv1alpha1.ClusterConfigSpec) {
			c.Nodes = &k4allv1alpha1.NodesConfig{Hugepages: map[string]int32{"2Mi": 512}}
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var before k4allv1alpha1.ClusterConfigSpec
			before.Networking.CNI.Type = ciliumCNI
			before.Ingress.Traefik = &k4allv1alpha1.TraefikIngressConfig{IsDefault: true}
			after := *before.DeepCopy()
			tc.edit(&after)
			if got := strings.Join(concernedBy(before, after), " "); got != tc.want {
				t.Errorf("applied again: %q, want %q", got, tc.want)
			}
		})
	}

	// Another address: Cilium follows only that MetalLB runs.
	var before k4allv1alpha1.ClusterConfigSpec
	before.Networking.CNI.Type = ciliumCNI
	before.Ingress.Traefik = &k4allv1alpha1.TraefikIngressConfig{DedicatedIP: "192.0.2.80"}
	after := *before.DeepCopy()
	after.Ingress.Traefik.DedicatedIP = "192.0.2.81"
	if got := strings.Join(concernedBy(before, after), " "); got != "headlamp metallb traefik" {
		t.Errorf("another dedicated IP applies %q again", got)
	}
}

// configLeaves calls visit with a copy of base for each field of the
// ClusterConfig spec, with that one field set to something base has not.
func configLeaves(base k4allv1alpha1.ClusterConfigSpec, visit func(path string, config k4allv1alpha1.ClusterConfigSpec)) {
	var walk func(path string, typ reflect.Type, at func(root reflect.Value) reflect.Value)
	walk = func(path string, typ reflect.Type, at func(root reflect.Value) reflect.Value) {
		leaf := func(value func(old reflect.Value) reflect.Value) {
			config := *base.DeepCopy()
			field := at(reflect.ValueOf(&config).Elem())
			field.Set(value(field))
			visit(path, config)
		}
		switch typ.Kind() {
		case reflect.Struct:
			for i := range typ.NumField() {
				walk(path+"."+typ.Field(i).Name, typ.Field(i).Type, func(root reflect.Value) reflect.Value { return at(root).Field(i) })
			}
		case reflect.Pointer:
			leaf(func(reflect.Value) reflect.Value { return reflect.New(typ.Elem()) })
			walk(path, typ.Elem(), func(root reflect.Value) reflect.Value {
				p := at(root)
				if p.IsNil() {
					p.Set(reflect.New(typ.Elem()))
				}
				return p.Elem()
			})
		case reflect.Bool:
			leaf(func(old reflect.Value) reflect.Value { return reflect.ValueOf(!old.Bool()).Convert(typ) })
		case reflect.String:
			leaf(func(old reflect.Value) reflect.Value {
				text, known := map[string]string{"spec.Cluster.PodNetwork": "10.99.0.0/16", "spec.Cluster.HA.Type": "kubevip",
					"spec.Storage.DefaultClass": "ceph-rbd"}[path]
				if !known || text == old.String() {
					text = "192.0.2.99"
				}
				return reflect.ValueOf(text).Convert(typ)
			})
		case reflect.Int32, reflect.Int64:
			leaf(func(reflect.Value) reflect.Value { return reflect.ValueOf(7).Convert(typ) })
		case reflect.Slice:
			leaf(func(reflect.Value) reflect.Value {
				list := reflect.MakeSlice(typ, 1, 1)
				if typ.Elem().Kind() == reflect.String {
					list.Index(0).SetString("eth9")
				}
				return list
			})
		}
	}
	walk("spec", reflect.TypeFor[k4allv1alpha1.ClusterConfigSpec](), func(root reflect.Value) reflect.Value { return root })
}

// applyLab is a cluster in which the hooks run as in an apply.
type applyLab struct {
	t       *testing.T
	scheme  *runtime.Scheme
	objects []client.Object
	specs   map[string]k4allv1alpha1.ComponentSpec
	// manifests are the objects a ManifestMutator changes.
	manifests []*unstructured.Unstructured
}

func newApplyLab(t *testing.T, traefik bool) *applyLab {
	t.Helper()
	lab := &applyLab{t: t, scheme: gateScheme(t), specs: map[string]k4allv1alpha1.ComponentSpec{}}
	lab.objects = []client.Object{
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1", Labels: map[string]string{
			"node-role.kubernetes.io/control-plane": "", corev1.LabelArchStable: "amd64"}},
			Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "192.0.2.10"}}}},
	}
	// The default StorageClass, once spec.storage names it.
	lab.objects = append(lab.objects, &storagev1.StorageClass{Provisioner: "rbd.csi.ceph.com", ObjectMeta: metav1.ObjectMeta{
		Name: "ceph-rbd", Annotations: map[string]string{"storageclass.kubernetes.io/is-default-class": "true"}}})
	// With kube-proxy, Cilium needs no address of the API server.
	lab.objects = append(lab.objects, &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "kube-proxy", Namespace: metav1.NamespaceSystem}})
	if traefik {
		lab.objects = append(lab.objects, &networkingv1.IngressClass{ObjectMeta: metav1.ObjectMeta{Name: "traefik"},
			Spec: networkingv1.IngressClassSpec{Controller: "traefik.io/ingress-controller"}})
	}
	for name, values := range map[string]string{
		"headlamp": `{"initContainers":[{"name":"hangar-plugin"},{"name":"cairn-plugin"},{"name":"cellar-plugin"},` +
			`{"name":"cloister-plugin"},{"name":"galleria-plugin"}]}`,
		"topolvm": `{"storageClasses":[{"name":"topolvm-provisioner","storageClass":{"isDefaultClass":true}}]}`,
	} {
		lab.specs[name] = k4allv1alpha1.ComponentSpec{Values: &apiextensionsv1.JSON{Raw: []byte(values)}}
	}
	for _, text := range []string{
		"{apiVersion: operator.tigera.io/v1, kind: Installation, metadata: {name: default}, spec: {}}",
		"{apiVersion: apps/v1, kind: DaemonSet, metadata: {name: speaker, namespace: metallb-system}, " +
			"spec: {template: {spec: {containers: [{name: speaker, args: [--port=7472]}]}}}}",
		"{apiVersion: kubevirt.io/v1, kind: KubeVirt, metadata: {name: kubevirt, namespace: kubevirt}, spec: {}}",
		"{apiVersion: cdi.kubevirt.io/v1beta1, kind: CDI, metadata: {name: cdi}, spec: {}}",
	} {
		obj := &unstructured.Unstructured{}
		if err := yaml.Unmarshal([]byte(text), obj); err != nil {
			t.Fatal(err)
		}
		lab.manifests = append(lab.manifests, obj)
	}
	return lab
}

// apply is all that the hook of a component does at an apply with config:
// its values, the objects it changes, what it writes, its errors.
func (l *applyLab) apply(name string, config k4allv1alpha1.ClusterConfigSpec) string {
	ctx := context.Background()
	var did []string
	note := func(what string, value any, err error) {
		raw, _ := json.Marshal(value)
		did = append(did, fmt.Sprintf("%s %s %v", what, raw, err))
	}
	objects := make([]client.Object, 0, len(l.objects))
	for _, obj := range l.objects {
		objects = append(objects, obj.DeepCopyObject().(client.Object))
	}
	c := fake.NewClientBuilder().WithScheme(l.scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			note("create", obj, nil)
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			note("update", obj, nil)
			return c.Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			data, err := patch.Data(obj)
			note("patch "+client.ObjectKeyFromObject(obj).String(), string(data), err)
			return c.Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	hook := operatorHooks(c).Get(name)
	if hook == nil {
		l.t.Fatalf("%s has no hook", name)
	}
	spec := l.specs[name]
	values, err := hook.PreInstall(ctx, name, spec, config, map[string]interface{}{})
	note("values", values, err)
	if merger, ok := hook.(hooks.OverrideMerger); ok {
		merged, err := merger.MergeOverride(spec, config, nil, values, k4allv1alpha1.ComponentOverride{})
		note("merged", merged, err)
	}
	if mutator := hooks.ObjectMutator(hook, config); mutator != nil {
		for _, obj := range l.manifests {
			if mutator.Mutates(obj) {
				desired := obj.DeepCopy()
				note("mutated", desired, mutator.Mutate(ctx, spec, desired, nil))
			}
		}
	}
	note("post-install", nil, hook.PostInstall(ctx, spec, config))
	return strings.Join(did, "\n")
}

// What a hook names (hooks.ConfigReader) is all that an apply of its
// component reads: with the rest of the ClusterConfig left out, the apply is
// the same, whatever field is set. A field that a hook reads and does not
// name fails here: a change of it would not reach the cluster.
func TestConfigInputs_AreAllThatAnApplyReads(t *testing.T) {
	bases := map[string]k4allv1alpha1.ClusterConfigSpec{}
	var plain, full k4allv1alpha1.ClusterConfigSpec
	plain.Networking.CNI.Type = ciliumCNI
	bases["plain"] = plain
	full.Networking.CNI.Type = calicoCNI
	full.Features.Virt.Enabled = true
	full.Features.Rook = &k4allv1alpha1.RookConfig{Enabled: true}
	full.Features.Velero = &k4allv1alpha1.VeleroConfig{Enabled: true}
	full.Cluster.HA.Type = "kubevip"
	full.Ingress.Traefik = &k4allv1alpha1.TraefikIngressConfig{IsDefault: true, DedicatedIP: "192.0.2.80"}
	full.Ingress.Nginx = &k4allv1alpha1.NginxIngressConfig{DedicatedIP: "192.0.2.81"}
	bases["full"] = full

	for _, name := range allHooked {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			reader, ok := operatorHooks(nil).Get(name).(hooks.ConfigReader)
			if !ok {
				t.Fatal("it names nothing: any edit of the ClusterConfig applies it again")
			}
			names, exercised := false, false
			for base, config := range bases {
				lab := newApplyLab(t, base == "full")
				unchanged := lab.apply(name, hookedConfig(config))
				applied := map[string]string{} // by what the hook names: most edits leave it
				before := reader.ConfigInputs(hookedConfig(config))
				configLeaves(config, func(path string, edited k4allv1alpha1.ClusterConfigSpec) {
					whole := lab.apply(name, hookedConfig(edited))
					exercised = exercised || whole != unchanged
					inputs := reader.ConfigInputs(hookedConfig(edited))
					names = names || !reflect.DeepEqual(inputs, before)
					key, _ := json.Marshal(inputs)
					if _, ran := applied[string(key)]; !ran {
						applied[string(key)] = lab.apply(name, inputs)
					}
					if own := applied[string(key)]; own != whole {
						t.Errorf("%s: the hook reads something it does not name (seen with %s)\nall:\n%s\nnamed:\n%s", base, path, whole, own)
					}
				})
			}
			// The test sees something: a hook that names a field does
			// something else with another value of one.
			if names && !exercised {
				t.Error("no field changes its apply here: the test says nothing of it")
			}
		})
	}
}

// editConfig changes the cluster's ClusterConfig spec.
func (cl *cluster) editConfig(edit func(*k4allv1alpha1.ClusterConfigSpec)) {
	cl.t.Helper()
	cc := &k4allv1alpha1.ClusterConfig{}
	if err := cl.c.Get(context.Background(), client.ObjectKey{Name: "k4all-cluster-config"}, cc); err != nil {
		cl.t.Fatal(err)
	}
	edit(&cc.Spec)
	if err := cl.c.Update(context.Background(), cc); err != nil {
		cl.t.Fatal(err)
	}
}

// A component that operator v0.8.x applied has the hash of the whole
// ClusterConfig, here with what MetalLB follows in the cluster: the new
// operator takes it over and applies nothing. ovsCni then applies nothing
// either, and a setting of MetalLB's own does. With an edit made while no
// operator ran, nothing tells whether it concerned the component: it is
// applied, as before.
func TestReconcile_TheUpgradeFromV08AppliesNothingAgain(t *testing.T) {
	spec := k4allv1alpha1.ComponentSpec{Type: "unsupported", Version: "1"} // applying it fails at once
	v08 := func(cl *cluster) string {
		cc := &k4allv1alpha1.ClusterConfig{}
		if err := cl.c.Get(context.Background(), client.ObjectKey{Name: "k4all-cluster-config"}, cc); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(oldAppliedHash(t, spec, cc.Spec) + "\nannounce-from-control-plane=true"))
		return hex.EncodeToString(sum[:])
	}
	lab := func() *cluster {
		cl := newCluster(t, map[string]k4allv1alpha1.ComponentSpec{metallbComponent: spec},
			map[string]k4allv1alpha1.ComponentStatus{metallbComponent: {State: k4allv1alpha1.ComponentStateInstalled,
				InstalledVersion: "1", Message: engine.InstalledMessage, AppliedHash: "of another operator"}})
		rm := cl.manifest()
		st := rm.Status.Components[metallbComponent]
		st.AppliedHash = v08(cl)
		rm.Status.Components[metallbComponent] = st
		if err := cl.c.Status().Update(context.Background(), rm); err != nil {
			t.Fatal(err)
		}
		return cl
	}
	ovsCNI := func(c *k4allv1alpha1.ClusterConfigSpec) { c.Features.OVSCNI.Enabled = true }

	cl := lab()
	stored := cl.manifest().Status.Components[metallbComponent].AppliedHash
	cl.reconcile()
	taken := cl.manifest().Status.Components[metallbComponent]
	if taken.State != k4allv1alpha1.ComponentStateInstalled || taken.AppliedHash == stored {
		t.Fatalf("after the upgrade: %s with the hash %s, want Installed with a new hash", taken.State, taken.AppliedHash)
	}
	cl.editConfig(ovsCNI)
	cl.reconcile()
	if st := cl.manifest().Status.Components[metallbComponent]; !reflect.DeepEqual(st, taken) {
		t.Errorf("after ovsCni: %+v, want it as it was: %+v", st, taken)
	}
	cl.editConfig(func(c *k4allv1alpha1.ClusterConfigSpec) { c.Ingress.Cilium.DedicatedIP = "192.0.2.80" })
	cl.reconcile()
	if st := cl.state(metallbComponent); st != k4allv1alpha1.ComponentStateFailed {
		t.Errorf("after a dedicated IP: %s, want Failed, which is applied again", st)
	}

	cl = lab()
	cl.editConfig(ovsCNI)
	cl.reconcile()
	if st := cl.state(metallbComponent); st != k4allv1alpha1.ComponentStateFailed {
		t.Errorf("edited while no operator ran: %s, want Failed, which is applied again", st)
	}
}

// readerProbe is a hook that names a part of the ClusterConfig, and records
// when its component is applied.
type readerProbe struct {
	hooks.BaseHook
	name    string
	applied *[]string
	reads   func(from, to *k4allv1alpha1.ClusterConfigSpec)
}

func (p *readerProbe) ConfigInputs(config k4allv1alpha1.ClusterConfigSpec) (in k4allv1alpha1.ClusterConfigSpec) {
	p.reads(&config, &in)
	return in
}

func (p *readerProbe) PostInstall(context.Context, k4allv1alpha1.ComponentSpec, k4allv1alpha1.ClusterConfigSpec) error {
	*p.applied = append(*p.applied, p.name)
	return nil
}

// An edit applies the components it concerns in the order of their
// dependencies, also with one between them that it does not concern. That one
// stays Installed, at the hash and the time it had; the others are Installed
// again.
func TestReconcile_AnEditAppliesInOrderAndLeavesTheOthersInstalled(t *testing.T) {
	component := func(name string, after ...string) k4allv1alpha1.ComponentSpec {
		return k4allv1alpha1.ComponentSpec{Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1", DependsOn: after,
			InlineManifests: []string{strings.ReplaceAll(probeConfigMap, "upgrade-path-probe", name)}}
	}
	// By name the last is first: the order comes from dependsOn.
	cl := newCluster(t, map[string]k4allv1alpha1.ComponentSpec{
		"z-first": component("z-first"), "m-between": component("m-between", "z-first"), "a-last": component("a-last", "m-between"),
	}, nil)
	cl.r.hookReg = hooks.NewRegistry(cl.c, logr.Discard())
	var applied []string
	ingress := func(from, to *k4allv1alpha1.ClusterConfigSpec) { to.Ingress = from.Ingress }
	for name, reads := range map[string]func(from, to *k4allv1alpha1.ClusterConfigSpec){
		"z-first": ingress, "a-last": ingress,
		"m-between": func(from, to *k4allv1alpha1.ClusterConfigSpec) { to.Features.OVSCNI = from.Features.OVSCNI },
	} {
		cl.r.hookReg.Replace(name, &readerProbe{name: name, applied: &applied, reads: reads})
	}
	expect := func(when, want string) map[string]k4allv1alpha1.ComponentStatus {
		t.Helper()
		applied = nil
		cl.reconcile()
		cl.reconcile()
		if got := strings.Join(applied, " "); got != want {
			t.Errorf("%s: applied %q, want %q", when, got, want)
		}
		status := cl.manifest().Status.Components
		for name, st := range status {
			if st.State != k4allv1alpha1.ComponentStateInstalled {
				t.Errorf("%s: %s is %s (%s), want Installed", when, name, st.State, st.Message)
			}
		}
		return status
	}

	before := expect("the install", "z-first m-between a-last")
	after := expect("no edit", "")
	if !reflect.DeepEqual(before, after) {
		t.Errorf("no edit: %+v, want %+v", after, before)
	}
	cl.editConfig(func(c *k4allv1alpha1.ClusterConfigSpec) {
		c.Ingress.Traefik = &k4allv1alpha1.TraefikIngressConfig{DedicatedIP: "192.0.2.80"}
	})
	after = expect("an edit of the ingress", "z-first a-last")
	if !reflect.DeepEqual(after["m-between"], before["m-between"]) {
		t.Errorf("an edit of the ingress: m-between is %+v, want it as it was: %+v", after["m-between"], before["m-between"])
	}
	cl.editConfig(func(c *k4allv1alpha1.ClusterConfigSpec) { c.Features.OVSCNI.Enabled = true })
	expect("ovsCni", "m-between")
}
