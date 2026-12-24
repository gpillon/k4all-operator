package controller

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// cniRelease is a release with the two CNIs and MetalLB as k4all's has
// them, cut down to one object each, so that they apply and go without
// network access. Each CNI's object is one the operator knows the CNI by
// (cniTraces): Calico's Installation "default", which k4all's release
// carries inline too, and Cilium's cilium-config.
func cniRelease() map[string]k4allv1alpha1.ComponentSpec {
	return map[string]k4allv1alpha1.ComponentSpec{
		"calico": {
			Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1",
			InlineManifests: []string{`apiVersion: operator.tigera.io/v1
kind: Installation
metadata:
  name: default
spec:
  calicoNetwork: {}
`},
		},
		"cilium": {
			Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1",
			InlineManifests: []string{`apiVersion: v1
kind: ConfigMap
metadata:
  name: cilium-config
  namespace: kube-system
`},
		},
		"cilium-cli": gatedComponent("cilium-cli", ""),
		"metallb":    gatedComponent("metallb", "", "calico", "cilium"),
	}
}

// cniProbe is the hook of a component of cniRelease: it counts what the
// reconcile asks of it, and keeps the spec it was given last.
type cniProbe struct {
	hooks.BaseHook
	installs, cleanups int
	config             k4allv1alpha1.ClusterConfigSpec
}

func (p *cniProbe) PostInstall(_ context.Context, _ k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) error {
	p.installs++
	p.config = config
	return nil
}

func (p *cniProbe) Cleanup(context.Context, string, k4allv1alpha1.ClusterConfigSpec) error {
	p.cleanups++
	return nil
}

// cniLab is a cluster on the envtest API server with cniRelease, the
// tigera operator's Installation kind, and nothing of either CNI.
type cniLab struct {
	t      *testing.T
	c      client.Client
	r      *ReleaseReconciler
	probes map[string]*cniProbe
}

func newCNILab(t *testing.T, wanted string) *cniLab {
	t.Helper()
	serveCRDs(t, "calico-installation.yaml")
	lab := &cniLab{t: t, c: envtestClient(t)}
	ctx := context.Background()
	cc := &k4allv1alpha1.ClusterConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "k4all-cluster-config"},
		Spec: k4allv1alpha1.ClusterConfigSpec{
			Networking: k4allv1alpha1.NetworkingConfig{CNI: k4allv1alpha1.CNIConfig{Type: wanted}},
		},
	}
	rm := &k4allv1alpha1.ReleaseManifest{
		ObjectMeta: metav1.ObjectMeta{Name: "k4all"},
		Spec:       k4allv1alpha1.ReleaseManifestSpec{Components: cniRelease()},
	}
	for _, obj := range []client.Object{cc, rm} {
		if err := lab.c.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = lab.c.Delete(ctx, cc)
		_ = lab.c.Delete(ctx, rm)
		_ = deleteNow(lab.c, lab.installation())
		_ = lab.c.Delete(ctx, lab.ciliumConfig())
		for name := range cniRelease() {
			_ = lab.c.Delete(ctx, componentObject(name))
		}
	})
	lab.restart()
	return lab
}

// restart gives the lab a new operator: a reconciler that remembers
// nothing, with new probes.
func (l *cniLab) restart() {
	l.r = &ReleaseReconciler{Client: l.c, Scheme: l.c.Scheme(), RestConfig: envtestConfig(l.t), Log: logr.Discard()}
	l.r.hookReg = hooks.NewRegistry(l.c, logr.Discard())
	l.probes = map[string]*cniProbe{}
	for name := range cniRelease() {
		l.probes[name] = &cniProbe{}
		l.r.hookReg.Register(name, l.probes[name])
	}
}

func (l *cniLab) reconcile() {
	l.t.Helper()
	if _, err := l.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "k4all"}}); err != nil {
		l.t.Fatalf("Reconcile: %v", err)
	}
}

func (l *cniLab) installation() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(calicoInstallationGVK)
	u.SetName("default")
	return u
}

func (l *cniLab) ciliumConfig() *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: ciliumConfigMapName, Namespace: ciliumDefaultNamespace}}
}

// has tells whether the object is on the cluster and is not being deleted.
func (l *cniLab) has(obj client.Object) bool {
	l.t.Helper()
	err := l.c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj)
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		l.t.Fatal(err)
	}
	return obj.GetDeletionTimestamp() == nil
}

func (l *cniLab) config() *k4allv1alpha1.ClusterConfig {
	l.t.Helper()
	cc := &k4allv1alpha1.ClusterConfig{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: "k4all-cluster-config"}, cc); err != nil {
		l.t.Fatal(err)
	}
	return cc
}

// ask sets spec.networking.cni.type, as an admin would.
func (l *cniLab) ask(cni string) {
	l.t.Helper()
	cc := l.config()
	cc.Spec.Networking.CNI.Type = cni
	if err := l.c.Update(context.Background(), cc); err != nil {
		l.t.Fatal(err)
	}
}

func (l *cniLab) status(name string) k4allv1alpha1.ComponentStatus {
	l.t.Helper()
	return componentStatus(l.t, l.c, name)
}

// refusal is the message of the ClusterConfig's CNISwitch condition, which
// must be False with reason Refused; "" without the condition.
func (l *cniLab) refusal() string {
	l.t.Helper()
	cond := meta.FindStatusCondition(l.config().Status.Conditions, k4allv1alpha1.ConditionCNISwitch)
	if cond == nil {
		return ""
	}
	if cond.Status != metav1.ConditionFalse || cond.Reason != k4allv1alpha1.ReasonRefused {
		l.t.Errorf("CNISwitch is %s/%s, want False/Refused", cond.Status, cond.Reason)
	}
	return cond.Message
}

// A first install: the cluster has nothing of either CNI, so the spec's CNI
// is installed, with what goes with it, and it is no switch.
func TestCNI_AFirstInstallInstallsTheSpecsCNI(t *testing.T) {
	for _, tc := range []struct {
		cni, other    string
		metallb       k4allv1alpha1.ComponentState
		trace, absent func(*cniLab) client.Object
	}{
		{calicoCNI, ciliumCNI, k4allv1alpha1.ComponentStateInstalled,
			func(l *cniLab) client.Object { return l.installation() }, func(l *cniLab) client.Object { return l.ciliumConfig() }},
		{ciliumCNI, calicoCNI, k4allv1alpha1.ComponentStateSkipped,
			func(l *cniLab) client.Object { return l.ciliumConfig() }, func(l *cniLab) client.Object { return l.installation() }},
	} {
		t.Run(tc.cni, func(t *testing.T) {
			lab := newCNILab(t, tc.cni)

			lab.reconcile()

			if st := lab.status(tc.cni); st.State != k4allv1alpha1.ComponentStateInstalled {
				t.Errorf("%s is %s (%s), want Installed", tc.cni, st.State, st.Message)
			}
			if st := lab.status(tc.other); st.State != k4allv1alpha1.ComponentStateSkipped || st.Message != skippedMessage {
				t.Errorf("%s is %s (%s), want Skipped as any component out of the release", tc.other, st.State, st.Message)
			}
			if st := lab.status(metallbComponent); st.State != tc.metallb {
				t.Errorf("metallb is %s (%s), want %s", st.State, st.Message, tc.metallb)
			}
			if !lab.has(tc.trace(lab)) || lab.has(tc.absent(lab)) {
				t.Errorf("the cluster does not have %s's object alone", tc.cni)
			}
			if msg := lab.refusal(); msg != "" {
				t.Errorf("a first install is refused as a switch: %s", msg)
			}
			if got := lab.config().Status.ActiveCNI; got != tc.cni {
				t.Errorf("status.activeCNI = %q after the install, want %q", got, tc.cni)
			}
		})
	}
}

// status.activeCNI before anything is installed says so: it is what runs,
// not what the spec asks for.
func TestCNI_ActiveCNIIsNoneWhileNothingRuns(t *testing.T) {
	lab := newCNILab(t, ciliumCNI)
	// The release cannot install its CNI: no component of it is Managed.
	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := lab.c.Get(context.Background(), types.NamespacedName{Name: "k4all"}, rm); err != nil {
		t.Fatal(err)
	}
	for name, spec := range rm.Spec.Components {
		spec.Management = k4allv1alpha1.ComponentManagementUnmanaged
		rm.Spec.Components[name] = spec
	}
	if err := lab.c.Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}

	lab.reconcile()

	if got := lab.config().Status.ActiveCNI; got != k4allv1alpha1.ActiveCNINone {
		t.Errorf("status.activeCNI = %q with no CNI on the cluster, want %q (the spec asks for cilium)", got, k4allv1alpha1.ActiveCNINone)
	}
}

// calicoThenCilium asks a cluster installed with Calico (and MetalLB) for
// Cilium.
func calicoThenCilium(t *testing.T) *cniLab {
	t.Helper()
	lab := newCNILab(t, calicoCNI)
	lab.reconcile()
	if !lab.has(lab.installation()) || !lab.has(componentObject(metallbComponent)) {
		t.Fatal("the install with Calico left no Installation, or no MetalLB")
	}
	lab.ask(ciliumCNI)
	return lab
}

// Calico to Cilium on a running cluster is refused: Calico and MetalLB stay
// as they are, Cilium is not installed, and the ClusterConfig and the
// components say why. The operator of v0.7.5 deleted the Installation and
// MetalLB in the same second, and pulled Cilium's chart with no way out.
func TestCNI_CalicoToCiliumIsRefused(t *testing.T) {
	lab := calicoThenCilium(t)

	check := func(when string) {
		t.Helper()
		lab.reconcile()
		if !lab.has(lab.installation()) {
			t.Fatalf("%s: Calico's Installation is gone or being deleted", when)
		}
		if !lab.has(componentObject(metallbComponent)) {
			t.Errorf("%s: MetalLB was uninstalled", when)
		}
		if lab.has(lab.ciliumConfig()) || lab.has(componentObject("cilium-cli")) {
			t.Errorf("%s: Cilium, or its CLI, was installed next to Calico", when)
		}
		for _, name := range []string{calicoCNI, metallbComponent} {
			if st := lab.status(name); st.State != k4allv1alpha1.ComponentStateInstalled || st.Message != engine.InstalledMessage {
				t.Errorf("%s: %s is %s (%s), want Installed as before", when, name, st.State, st.Message)
			}
			if n := lab.probes[name].cleanups; n != 0 {
				t.Errorf("%s: %s's Cleanup hook ran %d times", when, name, n)
			}
		}
		for _, name := range []string{ciliumCNI, "cilium-cli"} {
			st := lab.status(name)
			if st.State != k4allv1alpha1.ComponentStateSkipped || !strings.HasPrefix(st.Message, cniSwitchRefusedPrefix) {
				t.Errorf("%s: %s is %s (%s), want Skipped with the refusal", when, name, st.State, st.Message)
			}
		}
		msg := lab.refusal()
		for _, want := range []string{"asks for cilium", "the cluster runs calico", "Installation default", "refused",
			"Set spec.networking.cni.type back to calico"} {
			if !strings.Contains(msg, want) {
				t.Errorf("%s: the CNISwitch condition does not say %q: %q", when, want, msg)
			}
		}
		if got := lab.config().Status.ActiveCNI; got != calicoCNI {
			t.Errorf("%s: status.activeCNI = %q, want calico: it is what runs, not the spec", when, got)
		}
		if got := lab.config().Spec.Networking.CNI.Type; got != ciliumCNI {
			t.Errorf("%s: the operator wrote spec.networking.cni.type = %q", when, got)
		}
	}
	check("first reconcile")
	if n := lab.probes[calicoCNI].installs; n != 1 {
		t.Errorf("Calico was applied %d times, want once (at the install)", n)
	}
	check("second reconcile")

	// An operator that starts in the refused state remembers nothing: it
	// must not uninstall then either.
	lab.restart()
	check("after a restart")
	if n := lab.probes[calicoCNI].installs; n != 0 {
		t.Errorf("Calico was applied again after the restart (%d times)", n)
	}

	// The type put back: nothing is refused any more.
	lab.ask(calicoCNI)
	lab.reconcile()
	if msg := lab.refusal(); msg != "" {
		t.Errorf("the type is back, the condition stays: %s", msg)
	}
	if st := lab.status(ciliumCNI); st.State != k4allv1alpha1.ComponentStateSkipped || st.Message != skippedMessage {
		t.Errorf("cilium is %s (%s) once the type is back, want Skipped as any component out of the release", st.State, st.Message)
	}
	if !lab.has(lab.installation()) {
		t.Error("the Installation is gone once the type is back")
	}
}

// Cilium to Calico on a running cluster is refused: Cilium stays, and
// neither Calico nor the MetalLB that goes with it is installed. The
// operator of v0.7.5 reported both installed in 15 seconds, over a node
// where no new pod could start.
func TestCNI_CiliumToCalicoIsRefused(t *testing.T) {
	lab := newCNILab(t, ciliumCNI)
	lab.reconcile()
	if !lab.has(lab.ciliumConfig()) {
		t.Fatal("the install with Cilium left no cilium-config")
	}
	lab.ask(calicoCNI)

	check := func(when string) {
		t.Helper()
		lab.reconcile()
		if !lab.has(lab.ciliumConfig()) || !lab.has(componentObject("cilium-cli")) {
			t.Fatalf("%s: Cilium, or its CLI, is gone or being deleted", when)
		}
		if lab.has(lab.installation()) {
			t.Errorf("%s: Calico was installed next to Cilium", when)
		}
		if lab.has(componentObject(metallbComponent)) {
			t.Errorf("%s: MetalLB was installed for a Calico that does not run", when)
		}
		for _, name := range []string{ciliumCNI, "cilium-cli"} {
			if st := lab.status(name); st.State != k4allv1alpha1.ComponentStateInstalled || st.Message != engine.InstalledMessage {
				t.Errorf("%s: %s is %s (%s), want Installed as before", when, name, st.State, st.Message)
			}
			if n := lab.probes[name].cleanups; n != 0 {
				t.Errorf("%s: %s's Cleanup hook ran %d times", when, name, n)
			}
		}
		if st := lab.status(calicoCNI); st.State != k4allv1alpha1.ComponentStateSkipped || !strings.HasPrefix(st.Message, cniSwitchRefusedPrefix) {
			t.Errorf("%s: calico is %s (%s), want Skipped with the refusal", when, st.State, st.Message)
		}
		msg := lab.refusal()
		for _, want := range []string{"asks for calico", "the cluster runs cilium", "ConfigMap kube-system/cilium-config",
			"refused", "Set spec.networking.cni.type back to cilium"} {
			if !strings.Contains(msg, want) {
				t.Errorf("%s: the CNISwitch condition does not say %q: %q", when, want, msg)
			}
		}
		if got := lab.config().Status.ActiveCNI; got != ciliumCNI {
			t.Errorf("%s: status.activeCNI = %q, want cilium: it is what runs, not the spec", when, got)
		}
	}
	check("first reconcile")
	check("second reconcile")
	lab.restart()
	check("after a restart")

	lab.ask(ciliumCNI)
	lab.reconcile()
	if msg := lab.refusal(); msg != "" {
		t.Errorf("the type is back, the condition stays: %s", msg)
	}
}

// The hooks of the components that stay get the spec with the CNI that
// runs: Headlamp's plugins, the ingress and MetalLB's pools all read the
// type, and none may be set up for a CNI the cluster does not have.
func TestCNI_TheHooksGetTheCNIThatRuns(t *testing.T) {
	lab := calicoThenCilium(t)
	// MetalLB is applied again: its spec changed.
	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := lab.c.Get(context.Background(), types.NamespacedName{Name: "k4all"}, rm); err != nil {
		t.Fatal(err)
	}
	metallb := rm.Spec.Components[metallbComponent]
	metallb.Version = "v2"
	rm.Spec.Components[metallbComponent] = metallb
	if err := lab.c.Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}

	lab.reconcile()

	if st := lab.status(metallbComponent); st.InstalledVersion != "v2" {
		t.Fatalf("metallb is at %q (%s), want v2: it runs with Calico and is still reconciled", st.InstalledVersion, st.Message)
	}
	if got := lab.probes[metallbComponent].config.Networking.CNI.Type; got != calicoCNI {
		t.Errorf("metallb's hook got networking.cni.type = %q, want calico, the CNI that runs", got)
	}
}

// A CNI that is half removed is still on the cluster: an Installation that
// waits on its finalizers (what the operator of v0.7.5 left when it deleted
// the tigera operator in the same second), with a status that already says
// Skipped. Cilium is not installed over it.
func TestCNI_AHalfRemovedCNIStillRuns(t *testing.T) {
	lab := newCNILab(t, calicoCNI)
	lab.reconcile()
	ctx := context.Background()
	installation := lab.installation()
	if err := lab.c.Get(ctx, client.ObjectKeyFromObject(installation), installation); err != nil {
		t.Fatal(err)
	}
	installation.SetFinalizers([]string{"tigera.io/operator-cleanup"})
	if err := lab.c.Update(ctx, installation); err != nil {
		t.Fatal(err)
	}
	if err := lab.c.Delete(ctx, installation); err != nil {
		t.Fatal(err)
	}
	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := lab.c.Get(ctx, types.NamespacedName{Name: "k4all"}, rm); err != nil {
		t.Fatal(err)
	}
	rm.Status.Components[calicoCNI] = k4allv1alpha1.ComponentStatus{State: k4allv1alpha1.ComponentStateSkipped, Message: skippedMessage}
	rm.Status.Components[ciliumCNI] = k4allv1alpha1.ComponentStatus{State: k4allv1alpha1.ComponentStateFailed, Message: "pull OCI chart"}
	if err := lab.c.Status().Update(ctx, rm); err != nil {
		t.Fatal(err)
	}
	lab.ask(ciliumCNI)
	lab.restart()

	lab.reconcile()

	if lab.has(lab.ciliumConfig()) {
		t.Error("Cilium was installed over a Calico that is being deleted")
	}
	if msg := lab.refusal(); !strings.Contains(msg, "Installation default (being deleted)") {
		t.Errorf("the CNISwitch condition does not name the Installation that is being deleted: %q", msg)
	}
	if got := lab.config().Status.ActiveCNI; got != calicoCNI {
		t.Errorf("status.activeCNI = %q, want calico", got)
	}
	if st := lab.status(ciliumCNI); st.State != k4allv1alpha1.ComponentStateSkipped || !strings.HasPrefix(st.Message, cniSwitchRefusedPrefix) {
		t.Errorf("cilium is %s (%s), want Skipped with the refusal", st.State, st.Message)
	}
}

// Objects of both CNIs: nothing tells which one carries the pods, so no CNI
// component is installed, upgraded or uninstalled, and MetalLB stays, until
// one of the two is gone.
func TestCNI_WithTwoCNIsNothingIsTouched(t *testing.T) {
	lab := newCNILab(t, calicoCNI)
	lab.reconcile()
	ctx := context.Background()
	// Somebody put Cilium on the cluster, and the release moves Calico on.
	createAll(t, lab.c, lab.ciliumConfig())
	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := lab.c.Get(ctx, types.NamespacedName{Name: "k4all"}, rm); err != nil {
		t.Fatal(err)
	}
	calico := rm.Spec.Components[calicoCNI]
	calico.Version = "v2"
	rm.Spec.Components[calicoCNI] = calico
	if err := lab.c.Update(ctx, rm); err != nil {
		t.Fatal(err)
	}

	check := func(when, wanted string) {
		t.Helper()
		lab.ask(wanted)
		lab.reconcile()
		if !lab.has(lab.installation()) || !lab.has(lab.ciliumConfig()) {
			t.Fatalf("%s: an object of one of the two CNIs is gone or being deleted", when)
		}
		if !lab.has(componentObject(metallbComponent)) {
			t.Errorf("%s: MetalLB was uninstalled", when)
		}
		if lab.has(componentObject("cilium-cli")) {
			t.Errorf("%s: Cilium's CLI was installed", when)
		}
		st := lab.status(calicoCNI)
		if st.State != k4allv1alpha1.ComponentStateInstalled || st.InstalledVersion != "v1" || !strings.HasPrefix(st.Message, cniHeldPrefix) {
			t.Errorf("%s: calico is %s at %q (%s), want Installed at v1, left as it is", when, st.State, st.InstalledVersion, st.Message)
		}
		if st := lab.status(ciliumCNI); st.State != k4allv1alpha1.ComponentStateSkipped || !strings.HasPrefix(st.Message, cniHeldPrefix) {
			t.Errorf("%s: cilium is %s (%s), want Skipped, left as it is", when, st.State, st.Message)
		}
		for name, probe := range lab.probes {
			if probe.cleanups != 0 {
				t.Errorf("%s: %s's Cleanup hook ran", when, name)
			}
		}
		msg := lab.refusal()
		for _, want := range []string{"two CNIs", "calico (Installation default)", "cilium (ConfigMap kube-system/cilium-config)",
			"delete what is left of the other one"} {
			if !strings.Contains(msg, want) {
				t.Errorf("%s: the CNISwitch condition does not say %q: %q", when, want, msg)
			}
		}
		if got := lab.config().Status.ActiveCNI; got != k4allv1alpha1.ActiveCNIMixed {
			t.Errorf("%s: status.activeCNI = %q, want %q", when, got, k4allv1alpha1.ActiveCNIMixed)
		}
	}
	check("the spec asks for calico", calicoCNI)
	// With Cilium and no dedicated ingress address MetalLB is out of the
	// release: it is not uninstalled while nothing tells what runs.
	check("the spec asks for cilium", ciliumCNI)
	if st := lab.status(metallbComponent); st.State != k4allv1alpha1.ComponentStateInstalled || !strings.HasPrefix(st.Message, cniHeldPrefix) {
		t.Errorf("metallb is %s (%s), want Installed, left as it is", st.State, st.Message)
	}

	// What is left of Cilium is deleted: Calico is the cluster's CNI again.
	if err := lab.c.Delete(ctx, lab.ciliumConfig()); err != nil {
		t.Fatal(err)
	}
	lab.ask(calicoCNI)
	lab.reconcile()
	if msg := lab.refusal(); msg != "" {
		t.Errorf("one CNI is left, the condition stays: %s", msg)
	}
	if st := lab.status(calicoCNI); st.State != k4allv1alpha1.ComponentStateInstalled || st.InstalledVersion != "v2" {
		t.Errorf("calico is %s at %q (%s), want Installed at v2 now", st.State, st.InstalledVersion, st.Message)
	}
	if st := lab.status(metallbComponent); st.Message != engine.InstalledMessage {
		t.Errorf("metallb's message is still %q", st.Message)
	}
	if st := lab.status(ciliumCNI); st.Message != skippedMessage {
		t.Errorf("cilium's message is still %q", st.Message)
	}
	if got := lab.config().Status.ActiveCNI; got != calicoCNI {
		t.Errorf("status.activeCNI = %q, want calico", got)
	}
}

// What the cluster runs cannot be read: nothing is installed on a guess,
// which on a cluster with a CNI would be a second one.
func TestCNI_NothingIsInstalledWhenTheClusterCannotBeRead(t *testing.T) {
	lab := newCNILab(t, ciliumCNI)
	watching, err := client.NewWithWatch(envtestConfig(t), client.Options{Scheme: gateScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	lab.r.Client = interceptor.NewClient(watching, interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, isNamespace := obj.(*corev1.Namespace); isNamespace {
				return errors.New("the API server is away")
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	})

	_, err = lab.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "k4all"}})

	if err == nil || !strings.Contains(err.Error(), "cannot tell which CNI the cluster runs") {
		t.Errorf("Reconcile returned %v, want the error of the read", err)
	}
	if lab.has(lab.ciliumConfig()) {
		t.Error("Cilium was installed though the cluster could not be read")
	}
}

// What the operator knows each CNI by, named as the messages name it: the
// objects that install it and run its agents, also while they are deleted.
func TestCNITraces_NamesWhatTheClusterHasOfEachCNI(t *testing.T) {
	lab := newCNILab(t, calicoCNI)
	ctx := context.Background()
	traces := func() map[string][]string {
		t.Helper()
		found, err := cniTraces(ctx, lab.c, cniRelease())
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	if found := traces(); len(found) != 0 {
		t.Fatalf("a cluster with no CNI has %v", found)
	}

	labels := map[string]string{"app": "cilium"}
	agents := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: "cilium", Namespace: "kube-system"},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "agent", Image: "cilium"}}},
			},
		},
	}
	release := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "sh.helm.release.v1.cilium.v1", Namespace: "kube-system", Labels: map[string]string{"owner": "helm", "name": "cilium"},
	}}
	// Another chart's release in the same namespace is not Cilium's.
	other := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "sh.helm.release.v1.traefik.v1", Namespace: "kube-system", Labels: map[string]string{"owner": "helm", "name": "traefik"},
	}}
	installation := lab.installation()
	installation.SetFinalizers([]string{"tigera.io/operator-cleanup"})
	createAll(t, lab.c, other)
	if found := traces(); len(found) != 0 {
		t.Fatalf("another chart's Helm release counts as a CNI: %v", found)
	}
	createAll(t, lab.c, agents, lab.ciliumConfig(), release, installation)
	if err := lab.c.Delete(ctx, installation); err != nil {
		t.Fatal(err)
	}

	found := traces()
	wantCilium := []string{"DaemonSet kube-system/cilium", "ConfigMap kube-system/cilium-config", "Helm release kube-system/cilium"}
	if !slices.Equal(found[ciliumCNI], wantCilium) {
		t.Errorf("of Cilium: %v, want %v", found[ciliumCNI], wantCilium)
	}
	if want := []string{"Installation default (being deleted)"}; !slices.Equal(found[calicoCNI], want) {
		t.Errorf("of Calico: %v, want %v", found[calicoCNI], want)
	}
}

// The decision, case by case.
func TestDecideCNI(t *testing.T) {
	calico := []string{"Installation default"}
	cilium := []string{"DaemonSet kube-system/cilium"}
	for _, tc := range []struct {
		name      string
		wanted    string
		traces    map[string][]string
		effective string
		active    string
		refused   bool
		held      []string
	}{
		{"a first install of calico", calicoCNI, nil, calicoCNI, "none", false, nil},
		{"a first install of cilium", ciliumCNI, map[string][]string{}, ciliumCNI, "none", false, nil},
		{"calico runs", calicoCNI, map[string][]string{calicoCNI: calico}, calicoCNI, calicoCNI, false, nil},
		{"cilium runs", ciliumCNI, map[string][]string{ciliumCNI: cilium}, ciliumCNI, ciliumCNI, false, nil},
		{"calico to cilium", ciliumCNI, map[string][]string{calicoCNI: calico}, calicoCNI, calicoCNI, true,
			[]string{"cilium", "cilium-cli"}},
		{"cilium to calico", calicoCNI, map[string][]string{ciliumCNI: cilium}, ciliumCNI, ciliumCNI, true, []string{"calico"}},
		{"both, calico asked", calicoCNI, map[string][]string{calicoCNI: calico, ciliumCNI: cilium}, calicoCNI, "mixed", true,
			[]string{"calico", "cilium", "cilium-cli"}},
		{"both, cilium asked", ciliumCNI, map[string][]string{calicoCNI: calico, ciliumCNI: cilium}, ciliumCNI, "mixed", true,
			[]string{"calico", "cilium", "cilium-cli"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := decideCNI(tc.wanted, tc.traces)
			if d.effective != tc.effective {
				t.Errorf("the reconcile works with %q, want %q", d.effective, tc.effective)
			}
			if got := d.active(); got != tc.active {
				t.Errorf("activeCNI = %q, want %q", got, tc.active)
			}
			if (d.refused != "") != tc.refused {
				t.Errorf("refused %q, want refused %t", d.refused, tc.refused)
			}
			if _, has := d.condition(1); has != tc.refused {
				t.Errorf("the condition is there: %t, want %t", has, tc.refused)
			}
			if len(d.held) != len(tc.held) {
				t.Errorf("held %v, want %v", d.held, tc.held)
			}
			for _, name := range tc.held {
				if _, ok := d.held[name]; !ok {
					t.Errorf("%s is not held", name)
				}
			}
		})
	}
}

// No procedure yet: every switch is refused, with a reason, and so is a
// switch between two CNIs this operator does not know.
func TestCNISwitchRefusal_AlwaysRefusesForNow(t *testing.T) {
	for _, pair := range [][2]string{{calicoCNI, ciliumCNI}, {ciliumCNI, calicoCNI}} {
		if why := cniSwitchRefusal(pair[0], pair[1]); why == "" {
			t.Errorf("%s to %s can be carried out: nothing does it yet", pair[0], pair[1])
		}
	}
}

// What works with the CNI outside the release reconcile follows the status
// when it names a CNI, never a spec that asks for another one.
func TestRunningCNI(t *testing.T) {
	for _, tc := range []struct{ spec, status, want string }{
		{ciliumCNI, calicoCNI, calicoCNI},
		{calicoCNI, ciliumCNI, ciliumCNI},
		{ciliumCNI, "", ciliumCNI},
		{ciliumCNI, k4allv1alpha1.ActiveCNINone, ciliumCNI},
		{calicoCNI, k4allv1alpha1.ActiveCNIMixed, calicoCNI},
	} {
		cc := &k4allv1alpha1.ClusterConfig{}
		cc.Spec.Networking.CNI.Type = tc.spec
		cc.Status.ActiveCNI = tc.status
		if got := runningCNI(cc); got != tc.want {
			t.Errorf("spec %q, status %q: runningCNI = %q, want %q", tc.spec, tc.status, got, tc.want)
		}
	}
}
