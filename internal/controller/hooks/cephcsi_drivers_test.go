package hooks

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// k4allCephCSIDriversValues are the ceph-csi-drivers values of k4all's
// release manifest (k4all-release.yaml).
const k4allCephCSIDriversValues = `
operatorConfig:
  namespace: rook-ceph
  driverSpecDefaults:
    imageSet:
      name: rook-csi-operator-image-set-configmap
    nodePlugin:
      priorityClassName: system-node-critical
    controllerPlugin:
      priorityClassName: system-cluster-critical
      replicas: 1
drivers:
  rbd:
    enabled: true
    name: rook-ceph.rbd.csi.ceph.com
    snapshotPolicy: volumeSnapshot
  cephfs:
    enabled: false
    name: rook-ceph.cephfs.csi.ceph.com
  nfs:
    enabled: false
    name: rook-ceph.nfs.csi.ceph.com
  nvmeof:
    enabled: false
    name: rook-ceph.nvmeof.csi.ceph.com
`

// renderCephCSIDrivers renders ceph-csi-drivers 1.1.0 (its
// templates/driver.yaml, operatorConfig.yaml, _helpers.tpl and values.yaml, as
// published; Apache 2.0, in testdata/charts) with k4all's release values and
// extra on top, as the engine layers a hook's values, in namespace. By the
// template's file name.
func renderCephCSIDrivers(t *testing.T, namespace string, extra map[string]interface{}) map[string]string {
	t.Helper()
	ch, err := loader.Load(filepath.Join("testdata", "charts", "ceph-csi-drivers"))
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]interface{}{}
	if err := yaml.Unmarshal([]byte(k4allCephCSIDriversValues), &values); err != nil {
		t.Fatal(err)
	}
	values = chartutil.CoalesceTables(extra, values)
	render, err := chartutil.ToRenderValues(ch, values,
		chartutil.ReleaseOptions{Name: "ceph-csi-drivers", Namespace: namespace, IsInstall: true},
		chartutil.DefaultCapabilities)
	if err != nil {
		t.Fatal(err)
	}
	out, err := engine.Render(ch, render)
	if err != nil {
		t.Fatalf("render the chart: %v", err)
	}
	files := map[string]string{}
	for path, content := range out {
		files[filepath.Base(path)] = content
	}
	return files
}

// renderDrivers renders the Driver objects of ceph-csi-drivers.
func renderDrivers(t *testing.T, namespace string, extra map[string]interface{}) []*unstructured.Unstructured {
	t.Helper()
	var drivers []*unstructured.Unstructured
	for _, doc := range strings.Split(renderCephCSIDrivers(t, namespace, extra)["driver.yaml"], "\n---") {
		obj := map[string]interface{}{}
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			t.Fatalf("rendered Driver: %v\n%s", err, doc)
		}
		if obj["kind"] == csiDriverKind {
			drivers = append(drivers, &unstructured.Unstructured{Object: obj})
		}
	}
	return drivers
}

// imageSets are the imageSet names of the Drivers, by Driver name.
func imageSets(drivers []*unstructured.Unstructured) map[string]string {
	sets := map[string]string{}
	for _, d := range drivers {
		sets[d.GetName()], _, _ = unstructured.NestedString(d.Object, "spec", "imageSet", "name")
	}
	return sets
}

// The values the hook gives ceph-csi-drivers name its image set in the RBD
// Driver, and in the CephFS one once CephFS is on; a driver that is off
// renders no Driver. With a componentOverride that sets the image, the hook
// sets none, and the Drivers keep the OperatorConfig's.
func TestCephCSIDriversHook_ValuesRenderTheImageSet(t *testing.T) {
	now := testNow
	h, c := cephCSIHook(t, &now, amd64Node("a", "v2", testNow.Add(-time.Hour), "b"))
	ctx := context.Background()

	values, err := h.PreInstall(ctx, CephCSIDriversComponent, cephCSISpec, k4allv1alpha1.ClusterConfigSpec{}, map[string]interface{}{})
	if err != nil {
		t.Fatal(err)
	}
	if got := imageSets(renderDrivers(t, rookNamespace, values)); len(got) != 1 || got[cephRBDDriver] != testOlderCPUsSet {
		t.Errorf("Drivers' image sets %v, want only %s naming %s", got, cephRBDDriver, testOlderCPUsSet)
	}
	set := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: rookNamespace, Name: testOlderCPUsSet}, set); err != nil {
		t.Fatalf("the image set: %v", err)
	}
	if len(set.Data) != 1 || set.Data["plugin"] != testOlderCPUs || set.Labels[cephCSIImageSetLabel] != "true" {
		t.Errorf("image set %v %v, want only plugin: %s, and k4all's label", set.Labels, set.Data, testOlderCPUs)
	}

	withCephFS := chartutil.CoalesceTables(map[string]interface{}{
		"drivers": map[string]interface{}{"cephfs": map[string]interface{}{"enabled": true}},
	}, values)
	if got := imageSets(renderDrivers(t, rookNamespace, withCephFS)); got["rook-ceph.cephfs.csi.ceph.com"] != testOlderCPUsSet {
		t.Errorf("CephFS on: Drivers' image sets %v, want the CephFS Driver naming %s", got, testOlderCPUsSet)
	}

	overridden := k4allv1alpha1.ClusterConfigSpec{ComponentOverrides: map[string]k4allv1alpha1.ComponentOverride{
		"rook-ceph": {Values: rawJSON(`{"csi":{"cephcsi":{"repository":"quay.io/cephcsi/cephcsi","tag":"v3.18.2-rocky9"}}}`)},
	}}
	values, err = h.PreInstall(ctx, CephCSIDriversComponent, cephCSISpec, overridden, map[string]interface{}{})
	if err != nil {
		t.Fatal(err)
	}
	if len(values) != 0 {
		t.Errorf("values %v with a component override, want none", values)
	}
	if got := imageSets(renderDrivers(t, rookNamespace, values)); got[cephRBDDriver] != "" {
		t.Errorf("Drivers' image sets %v with a component override, want none", got)
	}
}

var (
	driverCRDOnce sync.Once
	driverCRDErr  error
)

// withDriverCRD installs ceph-csi-operator's Driver CRD in the envtest.
func withDriverCRD(t *testing.T) client.Client {
	t.Helper()
	c, cfg := envtestClient(t)
	driverCRDOnce.Do(func() {
		_, driverCRDErr = envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{
			Paths:              []string{filepath.Join("testdata", "crds", "csi.ceph.io_drivers.yaml")},
			ErrorIfPathMissing: true,
		})
	})
	if driverCRDErr != nil {
		t.Fatalf("install the Driver CRD: %v", driverCRDErr)
	}
	return c
}

// applyDrivers applies the Drivers as Helm would.
func applyDrivers(t *testing.T, c client.Client, drivers []*unstructured.Unstructured) {
	t.Helper()
	for _, d := range drivers {
		if err := c.Apply(context.Background(), client.ApplyConfigurationFromUnstructured(d),
			client.FieldOwner("helm"), client.ForceOwnership); err != nil {
			t.Fatalf("apply Driver %s: %v", d.GetName(), err)
		}
	}
}

// A switch of the build changes the Drivers' imageSet: the image rule's
// inputs change (the component is applied again), the hook writes the new
// image set, and the Drivers rendered from its values name it. Sync then
// deletes the image set no Driver names any more, and Cleanup the rest.
func TestCephCSIDriversHook_ASwitchChangesTheDrivers(t *testing.T) {
	c := withDriverCRD(t)
	ctx := context.Background()
	namespace := envtestNamespace("cephcsi")
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}); err != nil {
		t.Fatal(err)
	}
	spec := cephCSISpec
	spec.Namespace = namespace
	node := amd64Node("cephcsi-switch", "v3", testNow.Add(-time.Hour), "b")
	if err := c.Create(ctx, node); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), node) })
	now := testNow
	h := NewCephCSIDriversHook(c, logr.Discard())
	h.now = func() time.Time { return now }
	config := k4allv1alpha1.ClusterConfigSpec{}

	apply := func() (inputs string) {
		t.Helper()
		inputs, err := h.ClusterInputs(ctx, spec, config)
		if err != nil {
			t.Fatal(err)
		}
		values, err := h.PreInstall(ctx, CephCSIDriversComponent, spec, config, map[string]interface{}{})
		if err != nil {
			t.Fatal(err)
		}
		applyDrivers(t, c, renderDrivers(t, namespace, values))
		if _, err := h.Sync(ctx, spec, config); err != nil {
			t.Fatal(err)
		}
		return inputs
	}
	driverSet := func() string {
		t.Helper()
		d := newObject(csiDriverAPIVersion, csiDriverKind, namespace, cephRBDDriver)
		if err := c.Get(ctx, client.ObjectKeyFromObject(d), d); err != nil {
			t.Fatal(err)
		}
		name, _, _ := unstructured.NestedString(d.Object, "spec", "imageSet", "name")
		return name
	}
	setExists := func(name string) bool {
		t.Helper()
		err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &corev1.ConfigMap{})
		if err != nil && !apierrors.IsNotFound(err) {
			t.Fatal(err)
		}
		return err == nil
	}

	standardInputs := apply()
	if got := driverSet(); got != testStandardSet {
		t.Fatalf("the RBD Driver names %q, want %s", got, testStandardSet)
	}

	// The node reports x86-64-v2 (a VM moved to an older CPU).
	node.Annotations[k4allv1alpha1.NodeX86LevelAnnotation] = "v2"
	if err := c.Update(ctx, node); err != nil {
		t.Fatal(err)
	}
	if inputs := apply(); inputs == standardInputs {
		t.Fatalf("inputs %q unchanged by the switch: the component would not be applied again", inputs)
	}
	if got := driverSet(); got != testOlderCPUsSet {
		t.Fatalf("after the switch the RBD Driver names %q, want %s", got, testOlderCPUsSet)
	}
	if setExists(testStandardSet) || !setExists(testOlderCPUsSet) {
		t.Errorf("image sets: %s there %t, %s there %t; want only the one a Driver names",
			testStandardSet, setExists(testStandardSet), testOlderCPUsSet, setExists(testOlderCPUsSet))
	}
}

// Uninstalled with the drivers, k4all's image sets go; another ConfigMap
// stays.
func TestCephCSIDriversHook_CleanupDeletesTheImageSets(t *testing.T) {
	now := testNow
	mine := func(name string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Namespace: rookNamespace, Name: name, Labels: map[string]string{cephCSIImageSetLabel: "true"},
		}}
	}
	other := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: rookNamespace, Name: "rook-csi-operator-image-set-configmap"}}
	h, c := cephCSIHook(t, &now, mine(testStandardSet), mine(testOlderCPUsSet), other)

	if err := h.Cleanup(context.Background(), CephCSIDriversComponent, k4allv1alpha1.ClusterConfigSpec{}); err != nil {
		t.Fatal(err)
	}
	sets := &corev1.ConfigMapList{}
	if err := c.List(context.Background(), sets, client.InNamespace(rookNamespace)); err != nil {
		t.Fatal(err)
	}
	if len(sets.Items) != 1 || sets.Items[0].Name != other.Name {
		t.Errorf("ConfigMaps left %v, want only %s", sets.Items, other.Name)
	}
}

func rawJSON(raw string) *apiextensionsv1.JSON { return &apiextensionsv1.JSON{Raw: []byte(raw)} }

// createWithStatus creates obj, then writes its status as given (the API
// server ignores the status of a create).
func createWithStatus(t *testing.T, c client.Client, obj client.Object) {
	t.Helper()
	ctx := context.Background()
	want := obj.DeepCopyObject().(client.Object)
	if err := c.Create(ctx, obj); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), obj) })
	switch o := obj.(type) {
	case *corev1.Node:
		o.Status = want.(*corev1.Node).Status
	case *corev1.Pod:
		o.Status = want.(*corev1.Pod).Status
	}
	if err := c.Status().Update(ctx, obj); err != nil {
		t.Fatal(err)
	}
}

// The operator restarts (an upgrade of its own, a new leader): a new hook
// over the same cluster reads the memory from the image set the Drivers
// name, so a node proven before the restart stays proven while its plugin
// is younger than 2 minutes (it rolled), the choice and the inputs stay the
// same, and the component is not applied again. The 10-minute hold goes on
// from when it started, not from the restart.
func TestCephCSIDriversHook_ARestartKeepsTheChoice(t *testing.T) {
	c := withDriverCRD(t)
	ctx := context.Background()
	namespace := envtestNamespace("cephcsi-restart")
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}); err != nil {
		t.Fatal(err)
	}
	spec := cephCSISpec
	spec.Namespace = namespace
	config := k4allv1alpha1.ClusterConfigSpec{}
	old := amd64Node("restart-old-release", "", testNow.Add(-time.Hour), "boot-1")
	createWithStatus(t, c, old)
	v3 := amd64Node("restart-v3", "v3", testNow.Add(-time.Hour), "boot-2")
	createWithStatus(t, c, v3)
	plugin := func(name string, started time.Time) {
		t.Helper()
		pod := cephCSIPlugin(name, old.Name, "quay.io/cephcsi/cephcsi:v3.18.1", started)
		pod.Namespace = namespace
		createWithStatus(t, c, pod)
	}
	plugin("plugin-before", testNow.Add(-3*time.Minute))

	now := testNow
	newHook := func() *CephCSIDriversHook {
		h := NewCephCSIDriversHook(c, logr.Discard())
		h.now = func() time.Time { return now }
		return h
	}
	apply := func(h *CephCSIDriversHook) string {
		t.Helper()
		inputs, err := h.ClusterInputs(ctx, spec, config)
		if err != nil {
			t.Fatal(err)
		}
		values, err := h.PreInstall(ctx, CephCSIDriversComponent, spec, config, map[string]interface{}{})
		if err != nil {
			t.Fatal(err)
		}
		applyDrivers(t, c, renderDrivers(t, namespace, values))
		if _, err := h.Sync(ctx, spec, config); err != nil {
			t.Fatal(err)
		}
		return inputs
	}
	inputsOf := func(h *CephCSIDriversHook) (string, CephCSIImage) {
		t.Helper()
		inputs, err := h.ClusterInputs(ctx, spec, config)
		if err != nil {
			t.Fatal(err)
		}
		image, err := h.Image(ctx, spec, config)
		if err != nil {
			t.Fatal(err)
		}
		return inputs, image
	}
	memoryOn := func(set string) cephCSIMemory {
		t.Helper()
		cm := &corev1.ConfigMap{}
		if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: set}, cm); err != nil {
			t.Fatal(err)
		}
		m, err := decodeCephCSIMemory(cm.Annotations[cephCSIMemoryAnnotation])
		if err != nil {
			t.Fatalf("memory on %s: %v", set, err)
		}
		return m
	}

	first := apply(newHook())
	if m := memoryOn(testStandardSet); m.Proven[old.Name].Boot != "boot-1" || len(m.Proven) != 1 {
		t.Fatalf("memory on %s: %+v, want %s proven in boot-1", testStandardSet, m, old.Name)
	}

	// The roll the switch started: the old node's plugin is seconds old.
	// No kubelet in envtest: the pod goes at once, not after its grace period.
	if err := c.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "plugin-before"}},
		client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	plugin("plugin-after", testNow.Add(50*time.Second))
	now = testNow.Add(time.Minute)

	restarted := newHook()
	if inputs, image := inputsOf(restarted); inputs != first || image.Variant != standardBuild {
		t.Fatalf("after a restart: inputs %q (%s, %s), want %q: the Drivers would be re-rendered: %s",
			inputs, image.Variant, image.Reason, first, image.Message)
	}

	// The older build, then every node v3 again: the hold starts.
	v3.Annotations[k4allv1alpha1.NodeX86LevelAnnotation] = "v2"
	if err := c.Update(ctx, v3); err != nil {
		t.Fatal(err)
	}
	apply(restarted)
	v3.Annotations[k4allv1alpha1.NodeX86LevelAnnotation] = "v3"
	if err := c.Update(ctx, v3); err != nil {
		t.Fatal(err)
	}
	held := apply(restarted)
	holdStart := now
	if m := memoryOn(testOlderCPUsSet); m.StandardSince == nil || !m.StandardSince.Equal(holdStart) ||
		m.Proven[old.Name].Boot != "boot-1" {
		t.Fatalf("memory on %s: %+v, want the hold since %s and the proof kept", testOlderCPUsSet, m, holdStart)
	}

	now = holdStart.Add(6 * time.Minute)
	again := newHook()
	if inputs, image := inputsOf(again); inputs != held || image.Reason != reasonPending ||
		!strings.Contains(image.Message, holdStart.UTC().Format(time.RFC3339)) {
		t.Fatalf("6 minutes into the hold, after a restart: inputs %q, %s (%s): %s; want the hold kept",
			inputs, image.Variant, image.Reason, image.Message)
	}
	now = holdStart.Add(10 * time.Minute)
	if _, image := inputsOf(again); image.Variant != standardBuild {
		t.Fatalf("10 minutes after the hold started: %s (%s), want the standard build", image.Variant, image.Reason)
	}
}

// The memory's format: what it encodes it reads back; another version is
// refused; at most cephCSIMemoryMaxNodes proofs, the newest.
func TestCephCSIMemory(t *testing.T) {
	h := NewCephCSIDriversHook(nil, logr.Discard())
	h.standardSince = testNow
	h.proven = map[string]cephCSIProof{}
	for i := range cephCSIMemoryMaxNodes + 10 {
		h.proven[fmt.Sprintf("node-%03d", i)] = cephCSIProof{Boot: "b", At: testNow.Add(time.Duration(i) * time.Second)}
	}
	value, err := h.memory().encode()
	if err != nil {
		t.Fatal(err)
	}
	m, err := decodeCephCSIMemory(value)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Proven) != cephCSIMemoryMaxNodes || !m.StandardSince.Equal(testNow) {
		t.Errorf("read back %d proofs, hold %v", len(m.Proven), m.StandardSince)
	}
	if _, kept := m.Proven["node-000"]; kept {
		t.Error("the oldest proof kept over a newer one")
	}
	if _, kept := m.Proven[fmt.Sprintf("node-%03d", cephCSIMemoryMaxNodes+9)]; !kept {
		t.Error("the newest proof dropped")
	}
	if len(value) > 32*1024 {
		t.Errorf("memory of %d bytes for %d nodes", len(value), cephCSIMemoryMaxNodes)
	}
	if _, err := decodeCephCSIMemory(`{"v":2}`); err == nil {
		t.Error("format 2 read")
	}
}
