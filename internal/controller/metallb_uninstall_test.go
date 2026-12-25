package controller

import (
	"context"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// metalLBKey is MetalLB's controller, which the Cilium hook looks for.
var metalLBKey = types.NamespacedName{Namespace: "metallb-system", Name: "controller"}

const metalLBDeployment = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: controller
  namespace: metallb-system
spec:
  replicas: 1
  selector:
    matchLabels: {app: metallb}
  template:
    metadata:
      labels: {app: metallb}
    spec:
      containers:
        - name: controller
          image: metallb
`

// newMetalLBLab is newCNILab with MetalLB installed as k4all ships it: its
// hook, and in the component's manifest its controller and its CRDs, so that
// an uninstall takes the CRDs away with every object of theirs.
func newMetalLBLab(t *testing.T, cni, dedicatedIP string) *cniLab {
	t.Helper()
	crds, err := os.ReadFile("testdata/crds/metallb.yaml")
	if err != nil {
		t.Fatal(err)
	}
	serveCRDs(t, "metallb.yaml")
	lab := newCNILab(t, cni)
	ensureNamespace(t, lab.c, "metallb-system")
	t.Cleanup(func() {
		for _, obj := range ownPoolAndAdvertisement() {
			_ = lab.c.Delete(context.Background(), obj)
		}
		_ = lab.c.Delete(context.Background(), &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: metalLBKey.Namespace, Name: metalLBKey.Name}})
	})
	lab.editMetalLB(func(spec *k4allv1alpha1.ComponentSpec) {
		spec.InlineManifests = append(spec.InlineManifests, metalLBDeployment, string(crds))
	})
	lab.r.hookReg.Register(metallbComponent, hooks.NewMetalLBHook(lab.c, logr.Discard()))
	lab.setDedicatedIP(dedicatedIP)
	lab.installMetalLB()
	return lab
}

// installMetalLB reconciles until MetalLB is applied and rolled out: the
// operator looks at the pods twice.
func (l *cniLab) installMetalLB() {
	l.t.Helper()
	l.reconcile()
	rollOut(l.t, l.c, metalLBKey)
	l.reconcile()
	aLookAgo(l.t, l.c, workloadsSettle)
	l.reconcile()
	if st := l.status(metallbComponent); st.State != k4allv1alpha1.ComponentStateInstalled || st.Message != engine.InstalledMessage {
		l.t.Fatalf("metallb is %s (%s), want Installed", st.State, st.Message)
	}
}

func (l *cniLab) editMetalLB(edit func(*k4allv1alpha1.ComponentSpec)) {
	l.t.Helper()
	rm := releaseOf(l.t, l.c)
	spec := rm.Spec.Components[metallbComponent]
	edit(&spec)
	rm.Spec.Components[metallbComponent] = spec
	if err := l.c.Update(context.Background(), rm); err != nil {
		l.t.Fatal(err)
	}
}

// setDedicatedIP sets Traefik's address, as an admin would; "" clears it.
func (l *cniLab) setDedicatedIP(ip string) {
	l.t.Helper()
	cc := l.config()
	cc.Spec.Ingress.Traefik = &k4allv1alpha1.TraefikIngressConfig{DedicatedIP: ip, IsDefault: true}
	if err := l.c.Update(context.Background(), cc); err != nil {
		l.t.Fatal(err)
	}
}

func metalLBTestObject(kind, name string, spec map[string]interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{"spec": spec}}
	u.SetAPIVersion("metallb.io/v1beta1")
	u.SetKind(kind)
	u.SetNamespace("metallb-system")
	u.SetName(name)
	return u
}

func ownPoolAndAdvertisement() []*unstructured.Unstructured {
	return []*unstructured.Unstructured{
		metalLBTestObject("IPAddressPool", "k4all-ingress-pool", nil),
		metalLBTestObject("L2Advertisement", "k4all-l2adv", nil),
	}
}

// adminsPool is what an admin gives VMs their addresses with.
func adminsPool() []client.Object {
	return []client.Object{
		metalLBTestObject("IPAddressPool", "lan", map[string]interface{}{"addresses": []interface{}{"192.0.2.100-192.0.2.120"}}),
		metalLBTestObject("L2Advertisement", "lan", map[string]interface{}{"ipAddressPools": []interface{}{"lan"}}),
	}
}

// addresses are those of an IPAddressPool; nil when it is not there.
func (l *cniLab) addresses(pool string) []interface{} {
	l.t.Helper()
	obj := metalLBTestObject("IPAddressPool", pool, nil)
	if err := l.c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj); err != nil {
		return nil
	}
	addresses, _, _ := unstructured.NestedSlice(obj.Object, "spec", "addresses")
	return addresses
}

// versions are the resourceVersions of what a reconcile of MetalLB may write.
func (l *cniLab) versions() map[string]string {
	l.t.Helper()
	objs := map[string]client.Object{
		"the ReleaseManifest":                  releaseOf(l.t, l.c),
		"MetalLB's object":                     componentObject(metallbComponent),
		"the IPAddressPool lan":                adminsPool()[0],
		"the L2Advertisement lan":              adminsPool()[1],
		"the IPAddressPool k4all-ingress-pool": ownPoolAndAdvertisement()[0],
		"the L2Advertisement k4all-l2adv":      ownPoolAndAdvertisement()[1],
		"the CRD of the pools":                 poolsCRD(),
	}
	versions := map[string]string{}
	for what, obj := range objs {
		if err := l.c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj); err != nil {
			l.t.Fatalf("%s: %v", what, err)
		}
		versions[what] = obj.GetResourceVersion()
	}
	return versions
}

func poolsCRD() *unstructured.Unstructured {
	crd := &unstructured.Unstructured{}
	crd.SetAPIVersion("apiextensions.k8s.io/v1")
	crd.SetKind("CustomResourceDefinition")
	crd.SetName("ipaddresspools.metallb.io")
	return crd
}

// wantMetalLBKept checks that MetalLB is refused its uninstall for the admin's
// objects: everything is there, and the status says why and what to do.
func (l *cniLab) wantMetalLBKept(when string) {
	l.t.Helper()
	if !l.has(componentObject(metallbComponent)) || !l.has(poolsCRD()) {
		l.t.Fatalf("%s: MetalLB was uninstalled", when)
	}
	if got, want := l.addresses("lan"), []interface{}{"192.0.2.100-192.0.2.120"}; !reflect.DeepEqual(got, want) {
		l.t.Fatalf("%s: the admin's pool has %v, want %v", when, got, want)
	}
	st := l.status(metallbComponent)
	if st.State != k4allv1alpha1.ComponentStateInstalled || st.InstalledVersion != "v1" || !strings.HasPrefix(st.Message,
		"uninstall refused: 1 IPAddressPool (metallb-system/lan) and 1 L2Advertisement (metallb-system/lan) exist: "+
			"delete them or set metallb Unmanaged first") || !strings.Contains(st.Message, "spec.ingress.traefik.dedicatedIP") {
		l.t.Errorf("%s: metallb is %s at %q (%s), want Installed at v1 with the refusal", when, st.State, st.InstalledVersion, st.Message)
	}
	ready := l.ready()
	if ready.Status != metav1.ConditionFalse || ready.Reason != uninstallRefusedReason || !strings.Contains(ready.Message, metallbComponent) {
		l.t.Errorf("%s: the ReleaseManifest is Ready %s/%s (%s), want False/%s naming metallb",
			when, ready.Status, ready.Reason, ready.Message, uninstallRefusedReason)
	}
	// An upgrade and a cluster patch wait for a manifest that is held or
	// still changes: this one does neither.
	if ready.Reason == clusterupgrade.ManifestHeldReason || clusterupgrade.ManifestUnsettled(ready.Reason) {
		l.t.Errorf("%s: reason %s holds the upgrades", when, ready.Reason)
	}
}

// wantMetalLBLeft checks whether the Cilium hook sees a MetalLB that nobody
// asks for any more: Cilium then leaves it the LoadBalancer Services without a
// class (defaultLBServiceIPAM none, gpillon/k4all#176), and takes them back
// once it is gone.
func (l *cniLab) wantMetalLBLeft(when string, want bool) {
	l.t.Helper()
	inputs, err := hooks.NewCiliumHook(l.c, logr.Discard()).ClusterInputs(
		context.Background(), k4allv1alpha1.ComponentSpec{}, l.config().Spec)
	if err != nil {
		l.t.Fatal(err)
	}
	if got := strings.Contains(inputs, "metallb-left"); got != want {
		l.t.Errorf("%s: the Cilium hook reads %q, want a MetalLB that is left: %t", when, inputs, want)
	}
}

func (l *cniLab) wantReady(when string) {
	l.t.Helper()
	if ready := l.ready(); ready.Status != metav1.ConditionTrue {
		l.t.Errorf("%s: the ReleaseManifest is Ready %s/%s (%s), want True", when, ready.Status, ready.Reason, ready.Message)
	}
}

// gpillon/k4all-operator#177: on Cilium the ingress's dedicated IP brings
// MetalLB, and without it MetalLB goes with its CRDs, and took the admin's own
// address pools with it. It stays while they exist, and nothing is written
// meanwhile. The refusal ends by itself, whichever way the admin takes.
func TestMetalLB_StaysForTheAdminsPools(t *testing.T) {
	lab := newMetalLBLab(t, ciliumCNI, "192.0.2.10")
	createAll(t, lab.c, adminsPool()...)

	lab.setDedicatedIP("")
	lab.reconcileHeld("the IP is cleared")
	lab.wantMetalLBKept("the IP is cleared")
	lab.wantMetalLBLeft("the IP is cleared", true)
	// k4all's own pool stays with it, with the address the ingress let go.
	if got, want := lab.addresses("k4all-ingress-pool"), []interface{}{"192.0.2.10/32"}; !reflect.DeepEqual(got, want) {
		t.Errorf("k4all-ingress-pool has %v, want %v", got, want)
	}

	before := lab.versions()
	for range 3 {
		lab.reconcileHeld("still refused")
	}
	lab.wantMetalLBKept("still refused")
	if after := lab.versions(); !reflect.DeepEqual(after, before) {
		t.Errorf("written again while the uninstall is refused:\nbefore %v\nafter  %v", before, after)
	}

	// The same IP again: MetalLB is not applied again.
	lab.setDedicatedIP("192.0.2.10")
	lab.reconcile()
	if st := lab.status(metallbComponent); st.Message != engine.InstalledMessage {
		t.Errorf("the IP is back, metallb still says: %s", st.Message)
	}
	lab.wantReady("the IP is back")
	lab.wantMetalLBLeft("the IP is back", false)
	if got, want := lab.addresses("k4all-ingress-pool"), []interface{}{"192.0.2.10/32"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the IP is back: k4all-ingress-pool has %v, want %v", got, want)
	}

	// Another IP, after a refusal.
	lab.setDedicatedIP("")
	lab.reconcile()
	lab.wantMetalLBKept("the IP is cleared again")
	lab.setDedicatedIP("192.0.2.11")
	lab.installMetalLB()
	lab.wantReady("another IP")
	if got, want := lab.addresses("k4all-ingress-pool"), []interface{}{"192.0.2.11/32"}; !reflect.DeepEqual(got, want) {
		t.Errorf("another IP: k4all-ingress-pool has %v, want %v", got, want)
	}

	// The admin's objects are gone: k4all's own hold nothing.
	lab.setDedicatedIP("")
	lab.reconcile()
	lab.wantMetalLBKept("the IP is cleared a third time")
	for _, obj := range adminsPool() {
		if err := lab.c.Delete(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
	}
	lab.reconcile()
	if lab.has(componentObject(metallbComponent)) || lab.has(poolsCRD()) {
		t.Error("MetalLB is still there, with no object left but k4all's own")
	}
	if st := lab.status(metallbComponent); st.State != k4allv1alpha1.ComponentStateSkipped || st.Message != skippedMessage {
		t.Errorf("metallb is %s (%s), want Skipped", st.State, st.Message)
	}
	lab.wantReady("the admin's objects are gone")
	lab.wantMetalLBLeft("the admin's objects are gone", false)
}

// The same dedicated IP set again, after a cleanup that took k4all's own pool
// and advertisement too while a BGPPeer still held MetalLB: nothing is applied
// again, but the hook writes both, or the ingress would have no address with
// the ReleaseManifest Ready.
func TestMetalLB_TheSameIPAgainBringsK4allsPoolBack(t *testing.T) {
	lab := newMetalLBLab(t, ciliumCNI, "192.0.2.10")
	peer := metalLBTestObject("BGPPeer", "router", nil)
	peer.SetAPIVersion("metallb.io/v1beta2")
	createAll(t, lab.c, peer)
	lab.setDedicatedIP("")
	lab.reconcile()
	for _, obj := range ownPoolAndAdvertisement() {
		if err := lab.c.Delete(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
	}
	lab.reconcile()
	if st := lab.status(metallbComponent); !strings.HasPrefix(st.Message, "uninstall refused: 1 BGPPeer (metallb-system/router) exists") {
		t.Fatalf("metallb is %s (%s), want the refusal for the BGPPeer", st.State, st.Message)
	}

	lab.setDedicatedIP("192.0.2.10")
	lab.reconcile()

	lab.wantReady("the IP is back")
	if got, want := lab.addresses("k4all-ingress-pool"), []interface{}{"192.0.2.10/32"}; !reflect.DeepEqual(got, want) {
		t.Errorf("k4all-ingress-pool has %v, want %v", got, want)
	}
	if !lab.has(ownPoolAndAdvertisement()[1]) {
		t.Error("the L2Advertisement k4all-l2adv is not there")
	}
}

// metallb set Removed on Calico: the admin's pools hold it too. A dedicated IP
// would not keep it there, so the message does not offer one.
func TestMetalLB_RemovedIsRefusedToo(t *testing.T) {
	lab := newMetalLBLab(t, calicoCNI, "")
	createAll(t, lab.c, adminsPool()...)
	lab.editMetalLB(func(spec *k4allv1alpha1.ComponentSpec) { spec.Management = k4allv1alpha1.ComponentManagementRemoved })

	lab.reconcile()

	if !lab.has(poolsCRD()) || lab.addresses("lan") == nil {
		t.Fatal("MetalLB was removed with the admin's pool")
	}
	st := lab.status(metallbComponent)
	if !strings.HasPrefix(st.Message, "uninstall refused: 1 IPAddressPool (metallb-system/lan)") ||
		!strings.Contains(st.Message, "set metallb Unmanaged") || strings.Contains(st.Message, "dedicated IP") {
		t.Errorf("metallb is %s (%s), want the refusal, without a dedicated IP as a way on", st.State, st.Message)
	}
}

// The third way on: metallb Unmanaged. MetalLB and every object of it stay,
// and the ReleaseManifest is Ready.
func TestMetalLB_UnmanagedKeepsItForGood(t *testing.T) {
	lab := newMetalLBLab(t, ciliumCNI, "192.0.2.10")
	createAll(t, lab.c, adminsPool()...)
	lab.setDedicatedIP("")
	lab.reconcile()
	lab.wantMetalLBKept("the IP is cleared")

	lab.editMetalLB(func(spec *k4allv1alpha1.ComponentSpec) { spec.Management = k4allv1alpha1.ComponentManagementUnmanaged })
	lab.reconcile()

	if !lab.has(componentObject(metallbComponent)) || !lab.has(poolsCRD()) || lab.addresses("lan") == nil {
		t.Error("an Unmanaged MetalLB was uninstalled")
	}
	if st := lab.status(metallbComponent); st.State != k4allv1alpha1.ComponentStateUnmanaged {
		t.Errorf("metallb is %s (%s), want Unmanaged", st.State, st.Message)
	}
	lab.wantReady("metallb is Unmanaged")
}

// A person removed Calico by hand and asks for Cilium, with no dedicated IP:
// a first install of Cilium, which MetalLB is not part of (cni_change.go).
// Cilium comes all the same; Calico's own uninstall, of which nothing is
// left, waits behind the MetalLB that stays, and goes with it.
func TestMetalLB_StaysWhenCalicoWasRemovedByHand(t *testing.T) {
	lab := newMetalLBLab(t, calicoCNI, "")
	createAll(t, lab.c, adminsPool()...)
	if err := deleteNow(lab.c, lab.installation()); err != nil {
		t.Fatal(err)
	}
	lab.ask(ciliumCNI)

	lab.reconcile()

	lab.wantMetalLBKept("Calico is gone")
	if !lab.has(lab.ciliumConfig()) || lab.status(ciliumCNI).State != k4allv1alpha1.ComponentStateInstalled {
		t.Errorf("Cilium is not installed: %s (%s)", lab.status(ciliumCNI).State, lab.status(ciliumCNI).Message)
	}
	if st := lab.status(calicoCNI); !strings.HasPrefix(st.Message, uninstallQueuedPrefix) {
		t.Errorf("calico is %s (%s), want it queued behind metallb", st.State, st.Message)
	}

	lab.editMetalLB(func(spec *k4allv1alpha1.ComponentSpec) { spec.Management = k4allv1alpha1.ComponentManagementUnmanaged })
	lab.reconcile()

	if st := lab.status(calicoCNI); st.State != k4allv1alpha1.ComponentStateSkipped {
		t.Errorf("metallb is Unmanaged: calico is %s (%s), want Skipped", st.State, st.Message)
	}
	if lab.addresses("lan") == nil {
		t.Error("metallb is Unmanaged: the admin's pool is gone")
	}
	lab.wantReady("metallb is Unmanaged")
}
