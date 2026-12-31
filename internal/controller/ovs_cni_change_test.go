package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/engine"
	"github.com/gpillon/k4all-operator/internal/operatorscheme"
)

// multusManifest is Multus's DaemonSet, cut down to what the API server
// asks for.
const multusManifest = `apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: kube-multus-ds
  namespace: kube-system
spec:
  selector:
    matchLabels:
      name: multus
  template:
    metadata:
      labels:
        name: multus
    spec:
      containers:
      - name: kube-multus
        image: multus
`

// secondaryRelease is the feature as the k4all release has it: multus-cni
// with its DaemonSet, ovs-cni after it, both behind the gate ovsCni; and
// "probe", whose hook keeps the spec it is given (what Cilium's values, its
// cni.exclusive, are made from).
func secondaryRelease() map[string]k4allv1alpha1.ComponentSpec {
	return map[string]k4allv1alpha1.ComponentSpec{
		"probe": gatedComponent("probe", ""),
		multusComponent: {Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1", FeatureGate: "ovsCni",
			InlineManifests: []string{multusManifest}},
		"ovs-cni": gatedComponent("ovs-cni", "ovsCni", multusComponent),
	}
}

// secondaryLab is a cluster on the envtest API server with secondaryRelease.
type secondaryLab struct {
	t     *testing.T
	c     client.Client
	r     *ReleaseReconciler
	probe *cniProbe
}

func multusDS() *appsv1.DaemonSet {
	return &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: metav1.NamespaceSystem, Name: multusDaemonSet}}
}

func newSecondaryLab(t *testing.T, ovsCni bool) *secondaryLab {
	t.Helper()
	lab := &secondaryLab{t: t, c: envtestClient(t)}
	ctx := context.Background()
	cc := &k4allv1alpha1.ClusterConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "k4all-cluster-config"},
		Spec: k4allv1alpha1.ClusterConfigSpec{
			Networking: k4allv1alpha1.NetworkingConfig{CNI: k4allv1alpha1.CNIConfig{Type: calicoCNI}},
			Features:   k4allv1alpha1.FeaturesConfig{OVSCNI: k4allv1alpha1.OVSCNIConfig{Enabled: ovsCni}},
		},
	}
	rm := &k4allv1alpha1.ReleaseManifest{
		ObjectMeta: metav1.ObjectMeta{Name: "k4all"},
		Spec:       k4allv1alpha1.ReleaseManifestSpec{Components: secondaryRelease()},
	}
	for _, obj := range []client.Object{cc, rm} {
		if err := lab.c.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = lab.c.Delete(ctx, cc)
		_ = lab.c.Delete(ctx, rm)
		_ = lab.c.Delete(ctx, multusDS())
		for _, name := range []string{"probe", "ovs-cni"} {
			_ = lab.c.Delete(ctx, componentObject(name))
		}
	})
	lab.restart()
	return lab
}

// restart gives the lab a new operator, which remembers nothing.
func (l *secondaryLab) restart() {
	l.r = &ReleaseReconciler{Client: l.c, Scheme: l.c.Scheme(), RestConfig: envtestConfig(l.t), Log: logr.Discard()}
	l.r.hookReg = hooks.NewRegistry(l.c, logr.Discard())
	l.probe = &cniProbe{}
	l.r.hookReg.Register("probe", l.probe)
	l.r.Runner = &NodeRunner{Client: l.c, Namespace: "default"}
	l.r.registerMultusHooks()
}

// reconcile runs the release reconcile. When it applied Multus, the lab is
// the DaemonSet controller, which envtest does not run: it sees the
// DaemonSet (no node takes its pods, so its rollout is over). The release
// reconcile then runs again until Multus is Installed: one look finds it
// rolled out, and the next, ten seconds later, finds it so again.
func (l *secondaryLab) reconcile() {
	l.t.Helper()
	l.reconcileOnce()
	l.daemonSetSeen()
	for range 2 {
		if !l.rolloutAwaited() {
			return
		}
		aLookAgo(l.t, l.c, workloadsSettle)
		l.reconcileOnce()
	}
}

// rolloutAwaited tells whether a component of the release waits for its
// rollout.
func (l *secondaryLab) rolloutAwaited() bool {
	l.t.Helper()
	for _, st := range releaseOf(l.t, l.c).Status.Components {
		if st.Rollout != nil {
			return true
		}
	}
	return false
}

func (l *secondaryLab) reconcileOnce() {
	l.t.Helper()
	if _, err := l.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "k4all"}}); err != nil {
		l.t.Fatalf("Reconcile: %v", err)
	}
}

// daemonSetSeen records, as the DaemonSet controller does, that it has seen
// the last spec of Multus's DaemonSet, when there is one.
func (l *secondaryLab) daemonSetSeen() {
	l.t.Helper()
	ds := multusDS()
	if err := l.c.Get(context.Background(), client.ObjectKeyFromObject(ds), ds); err != nil ||
		ds.Status.ObservedGeneration == ds.Generation {
		return
	}
	ds.Status.ObservedGeneration = ds.Generation
	if err := l.c.Status().Update(context.Background(), ds); err != nil {
		l.t.Fatal(err)
	}
}

func (l *secondaryLab) config() *k4allv1alpha1.ClusterConfig {
	l.t.Helper()
	cc := &k4allv1alpha1.ClusterConfig{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: "k4all-cluster-config"}, cc); err != nil {
		l.t.Fatal(err)
	}
	return cc
}

// set edits spec.features.ovsCni.enabled, as an admin would.
func (l *secondaryLab) set(enabled bool) {
	l.t.Helper()
	cc := l.config()
	cc.Spec.Features.OVSCNI.Enabled = enabled
	if err := l.c.Update(context.Background(), cc); err != nil {
		l.t.Fatal(err)
	}
}

// release sets the version of a component, as a release sync does.
func (l *secondaryLab) release(name, version string) {
	l.t.Helper()
	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: "k4all"}, rm); err != nil {
		l.t.Fatal(err)
	}
	spec := rm.Spec.Components[name]
	spec.Version = version
	rm.Spec.Components[name] = spec
	if err := l.c.Update(context.Background(), rm); err != nil {
		l.t.Fatal(err)
	}
}

// refusal is the message of the ClusterConfig's SecondaryNetworks condition,
// which must be False with reason Refused; "" without the condition.
func (l *secondaryLab) refusal() string {
	l.t.Helper()
	cond := meta.FindStatusCondition(l.config().Status.Conditions, k4allv1alpha1.ConditionSecondaryNetworks)
	if cond == nil {
		return ""
	}
	if cond.Status != metav1.ConditionFalse || cond.Reason != k4allv1alpha1.ReasonRefused {
		l.t.Errorf("SecondaryNetworks is %s/%s, want False/Refused", cond.Status, cond.Reason)
	}
	return cond.Message
}

// multus is Multus's DaemonSet; nil when the cluster has none.
func (l *secondaryLab) multus() *appsv1.DaemonSet {
	l.t.Helper()
	ds := multusDS()
	err := l.c.Get(context.Background(), client.ObjectKeyFromObject(ds), ds)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		l.t.Fatal(err)
	}
	return ds
}

// wantInstalled checks that Multus and OVS CNI are installed and managed:
// both Installed, Multus's DaemonSet the one that was there, OVS CNI's object
// there, the release Ready, and the feature reported as ready.
func (l *secondaryLab) wantInstalled(when string, uid types.UID) {
	l.t.Helper()
	for _, name := range []string{multusComponent, "ovs-cni"} {
		if st := componentStatus(l.t, l.c, name); st.State != k4allv1alpha1.ComponentStateInstalled {
			l.t.Errorf("%s: %s is %s (%s), want Installed", when, name, st.State, st.Message)
		}
	}
	if ds := l.multus(); ds == nil || ds.UID != uid || ds.DeletionTimestamp != nil {
		l.t.Errorf("%s: Multus's DaemonSet is not the one that was there: %+v", when, ds)
	}
	if err := l.c.Get(context.Background(), client.ObjectKeyFromObject(componentObject("ovs-cni")), componentObject("ovs-cni")); err != nil {
		l.t.Errorf("%s: OVS CNI's object: %v", when, err)
	}
	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: "k4all"}, rm); err != nil {
		l.t.Fatal(err)
	}
	if cond := meta.FindStatusCondition(rm.Status.Conditions, "Ready"); cond == nil || cond.Status != metav1.ConditionTrue {
		l.t.Errorf("%s: the release's Ready is %+v, want True", when, cond)
	}
	if !l.config().Status.Features.OVSCNIReady {
		l.t.Errorf("%s: status.features.ovsCniReady is false", when)
	}
}

// secondaryRefusal is the condition's message while holds keeps Multus.
func secondaryRefusal(holds string) string {
	return "features.ovsCni.enabled is false, and Multus and OVS CNI stay installed and managed because of " + holds +
		". k4all-operator removes them as soon as nothing holds them. To keep them, set the field back to true."
}

// heldByPod is what holds Multus while the pod of attached runs.
const heldByPod = "the pod default/attached with a secondary network"

// attached makes a pod with a secondary network, which holds Multus.
func (l *secondaryLab) attached() *corev1.Pod {
	l.t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "attached",
			Annotations: map[string]string{podNetworksAnnotation: "lan"}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "app"}}},
	}
	if err := l.c.Create(context.Background(), pod); err != nil {
		l.t.Fatal(err)
	}
	l.t.Cleanup(func() { _ = l.c.Delete(context.Background(), pod, client.GracePeriodSeconds(0)) })
	return pod
}

// features.ovsCni turned off while a pod has a secondary network is refused:
// nothing is uninstalled, Multus and OVS CNI stay managed (a new version of the
// release is applied), the hooks are given the feature as on (Cilium keeps
// cni.exclusive off), the ClusterConfig says why, also to an operator that
// started in between, and the field put back ends it. The spec is not
// written back.
func TestOVSCNI_TurningTheFeatureOffIsRefused(t *testing.T) {
	lab := newSecondaryLab(t, true)
	lab.reconcile()
	ds := lab.multus()
	if ds == nil {
		t.Fatal("the feature did not install Multus")
	}
	lab.wantInstalled("with the feature on", ds.UID)
	if got := lab.refusal(); got != "" {
		t.Errorf("with the feature on: condition %q", got)
	}
	// An operator that comes to a cluster with the feature on changes nothing.
	lab.restart()
	lab.reconcile()
	if now := lab.multus(); now == nil || now.Generation != ds.Generation || lab.refusal() != "" {
		t.Errorf("after an operator restart with the feature on: %+v, condition %q", now, lab.refusal())
	}

	// The admin turns it off, and the operator restarts before it reconciles.
	lab.attached()
	lab.set(false)
	lab.restart()
	lab.reconcile()
	lab.wantInstalled("turned off", ds.UID)
	if got := lab.refusal(); got != secondaryRefusal(heldByPod) {
		t.Errorf("condition %q, want %q", got, secondaryRefusal(heldByPod))
	}
	if lab.config().Spec.Features.OVSCNI.Enabled {
		t.Error("the spec was written back")
	}
	for _, name := range []string{multusComponent, "ovs-cni"} {
		if st := componentStatus(t, lab.c, name); keptOutOfRelease(st.Message) || strings.Contains(st.Message, "uninstall") {
			t.Errorf("%s is not managed: %q", name, st.Message)
		}
	}

	// Still managed: a new version of the release is applied, and the hooks
	// read the feature as on.
	lab.release(multusComponent, "v2")
	lab.release("probe", "v2")
	lab.reconcile()
	lab.wantInstalled("after a release sync while refused", ds.UID)
	if st := componentStatus(t, lab.c, multusComponent); st.InstalledVersion != "v2" {
		t.Errorf("Multus was not upgraded while refused: %+v", st)
	}
	if !lab.probe.config.Features.OVSCNI.Enabled {
		t.Error("a hook was given the feature as off while its removal is refused")
	}
	if got := lab.refusal(); got != secondaryRefusal(heldByPod) {
		t.Errorf("after a release sync: condition %q", got)
	}

	lab.set(true)
	lab.reconcile()
	lab.wantInstalled("put back", ds.UID)
	if got := lab.refusal(); got != "" {
		t.Errorf("after the field was put back: condition %q", got)
	}
}

// A cluster whose feature is off and that has no Multus is left alone:
// nothing is installed, nothing is said. Also when the release's status
// still says Installed (an operator that stopped between the uninstall and
// its status): the rule never installs Multus again.
func TestOVSCNI_AClusterWithoutMultusIsNeverTurnedBackOn(t *testing.T) {
	lab := newSecondaryLab(t, false)
	check := func(when string) {
		t.Helper()
		if ds := lab.multus(); ds != nil {
			t.Errorf("%s: Multus was installed", when)
		}
		if got := lab.refusal(); got != "" {
			t.Errorf("%s: condition %q", when, got)
		}
		for _, name := range []string{multusComponent, "ovs-cni"} {
			if st := componentStatus(t, lab.c, name); st.State != k4allv1alpha1.ComponentStateSkipped {
				t.Errorf("%s: %s is %s (%s), want Skipped", when, name, st.State, st.Message)
			}
		}
		if lab.config().Status.Features.OVSCNIReady {
			t.Errorf("%s: status.features.ovsCniReady is true", when)
		}
	}
	lab.reconcile()
	check("feature off")
	lab.release("probe", "v2")
	lab.reconcile()
	if lab.probe.config.Features.OVSCNI.Enabled {
		t.Error("a hook was given the feature as on")
	}

	// A status that still says Installed, and no DaemonSet.
	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := lab.c.Get(context.Background(), types.NamespacedName{Name: "k4all"}, rm); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{multusComponent, "ovs-cni"} {
		st := rm.Status.Components[name]
		st.State, st.InstalledVersion, st.Message = k4allv1alpha1.ComponentStateInstalled, "v1", "installed successfully"
		rm.Status.Components[name] = st
	}
	if err := lab.c.Status().Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
	lab.restart()
	lab.reconcile()
	check("with a stale Installed status")
}

// multusInstalled: the DaemonSet has to be there, and to be k4all's.
func TestMultusInstalled(t *testing.T) {
	applied := []metav1.ManagedFieldsEntry{{Manager: engine.FieldManager, Operation: metav1.ManagedFieldsOperationApply,
		APIVersion: "apps/v1", FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1(`{"f:spec":{}}`)}}
	byHand := []metav1.ManagedFieldsEntry{{Manager: "kubectl-client-side-apply", Operation: metav1.ManagedFieldsOperationUpdate,
		APIVersion: "apps/v1", FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1(`{"f:spec":{}}`)}}
	daemonSet := func(fields []metav1.ManagedFieldsEntry) *appsv1.DaemonSet {
		ds := multusDS()
		ds.ManagedFields = fields
		return ds
	}
	leaving := daemonSet(applied)
	now := metav1.Now()
	leaving.DeletionTimestamp, leaving.Finalizers = &now, []string{"test/hold"}
	managed := k4allv1alpha1.ComponentSpec{Type: k4allv1alpha1.ComponentTypeManifest}
	unmanaged := k4allv1alpha1.ComponentSpec{Type: k4allv1alpha1.ComponentTypeManifest, Management: k4allv1alpha1.ComponentManagementUnmanaged}
	removed := k4allv1alpha1.ComponentSpec{Type: k4allv1alpha1.ComponentTypeManifest, Management: k4allv1alpha1.ComponentManagementRemoved}
	for name, tc := range map[string]struct {
		spec  *k4allv1alpha1.ComponentSpec
		state k4allv1alpha1.ComponentState
		ds    *appsv1.DaemonSet
		want  bool
	}{
		"never installed":                              {&managed, k4allv1alpha1.ComponentStateSkipped, nil, false},
		"no status yet, no DaemonSet":                  {&managed, "", nil, false},
		"a stale Installed status, no DaemonSet":       {&managed, k4allv1alpha1.ComponentStateInstalled, nil, false},
		"installed, the DaemonSet applied by k4all":    {&managed, k4allv1alpha1.ComponentStateInstalled, daemonSet(applied), true},
		"installed, the DaemonSet from an old install": {&managed, k4allv1alpha1.ComponentStateInstalled, daemonSet(byHand), true},
		"a failed upgrade of k4all's Multus":           {&managed, k4allv1alpha1.ComponentStateFailed, daemonSet(applied), true},
		"k4all's DaemonSet being deleted":              {&managed, k4allv1alpha1.ComponentStateSkipped, leaving, true},
		"somebody else's Multus":                       {&managed, k4allv1alpha1.ComponentStateSkipped, daemonSet(byHand), false},
		"left to the admin in the release":             {&unmanaged, k4allv1alpha1.ComponentStateInstalled, daemonSet(applied), false},
		"reported as Unmanaged":                        {&managed, k4allv1alpha1.ComponentStateUnmanaged, daemonSet(applied), false},
		"marked Removed: the component's own guard":    {&removed, k4allv1alpha1.ComponentStateInstalled, daemonSet(applied), false},
		"not in the release":                           {nil, "", daemonSet(applied), false},
	} {
		t.Run(name, func(t *testing.T) {
			rm := &k4allv1alpha1.ReleaseManifest{
				Spec:   k4allv1alpha1.ReleaseManifestSpec{Components: map[string]k4allv1alpha1.ComponentSpec{}},
				Status: k4allv1alpha1.ReleaseManifestStatus{Components: map[string]k4allv1alpha1.ComponentStatus{}},
			}
			if tc.spec != nil {
				rm.Spec.Components[multusComponent] = *tc.spec
			}
			if tc.state != "" {
				rm.Status.Components[multusComponent] = k4allv1alpha1.ComponentStatus{State: tc.state}
			}
			b := fake.NewClientBuilder().WithScheme(operatorscheme.New()).WithReturnManagedFields()
			if tc.ds != nil {
				b = b.WithObjects(tc.ds.DeepCopy())
			}
			got, err := multusInstalled(context.Background(), b.Build(), rm)
			if err != nil || got != tc.want {
				t.Errorf("multusInstalled = %v, %v, want %v", got, err, tc.want)
			}
		})
	}

	// A cluster that cannot be read is not taken for one without Multus.
	rm := &k4allv1alpha1.ReleaseManifest{Spec: k4allv1alpha1.ReleaseManifestSpec{
		Components: map[string]k4allv1alpha1.ComponentSpec{multusComponent: managed}}}
	broken := fake.NewClientBuilder().WithScheme(operatorscheme.New()).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("the API server is away")
		}}).Build()
	if got, err := multusInstalled(context.Background(), broken, rm); err == nil || got ||
		!strings.Contains(err.Error(), "cannot tell whether Multus is installed") {
		t.Errorf("multusInstalled on a read that fails = %v, %v", got, err)
	}
}

// Only the removal of an installed Multus that something needs is refused; the
// reconcile then works with the feature on.
func TestDecideOVSCNI(t *testing.T) {
	for name, tc := range map[string]struct {
		wanted, installed bool
		holds             string
		enabled, refused  bool
	}{
		"on, installed":             {true, true, "", true, false},
		"on, not installed":         {true, false, "", true, false},
		"off, not installed":        {false, false, "", false, false},
		"off, installed, needed":    {false, true, heldByPod, true, true},
		"off, installed, no longer": {false, true, "", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			d := decideOVSCNI(tc.wanted, tc.installed, tc.holds)
			cond, has := d.condition(7)
			if d.enabled != tc.enabled || (d.refused != "") != tc.refused || has != tc.refused {
				t.Fatalf("%+v, condition %v", d, has)
			}
			if tc.refused && (cond.Type != k4allv1alpha1.ConditionSecondaryNetworks || cond.Status != metav1.ConditionFalse ||
				cond.Reason != k4allv1alpha1.ReasonRefused || cond.Message != secondaryRefusal(tc.holds) || cond.ObservedGeneration != 7) {
				t.Errorf("%+v, %+v", d, cond)
			}
		})
	}
}

// The condition is one the release reconciler owns: a status write of
// another controller does not drop it.
func TestOVSCNI_TheConditionIsTheReleaseReconcilers(t *testing.T) {
	found := false
	for _, kind := range releaseConditionTypes {
		found = found || kind == k4allv1alpha1.ConditionSecondaryNetworks
	}
	if !found {
		t.Errorf("%s is not among releaseConditionTypes", k4allv1alpha1.ConditionSecondaryNetworks)
	}
}

// multusReadFails gives the lab's operator a client whose read of Multus's
// DaemonSet answers with answer; every other call goes to the API server.
func (l *secondaryLab) multusReadFails(answer error) client.Client {
	l.t.Helper()
	watching, err := client.NewWithWatch(envtestConfig(l.t), client.Options{Scheme: gateScheme(l.t)})
	if err != nil {
		l.t.Fatal(err)
	}
	return interceptor.NewClient(watching, interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, isDaemonSet := obj.(*appsv1.DaemonSet); isDaemonSet && key.Name == multusDaemonSet {
				return answer
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	})
}

// A cluster where Multus's DaemonSet cannot be read is not taken for one
// without Multus: with the feature turned off, the reconcile stops with the
// error of the read, at every try, and uninstalls nothing.
func TestOVSCNI_NothingIsUninstalledWhenMultusCannotBeRead(t *testing.T) {
	lab := newSecondaryLab(t, true)
	lab.reconcile()
	ds := lab.multus()
	if ds == nil {
		t.Fatal("the feature did not install Multus")
	}
	lab.attached()
	lab.set(false)
	lab.restart()
	lab.r.Client = lab.multusReadFails(errors.New("the API server is away"))

	for try := 1; try <= 3; try++ {
		_, err := lab.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "k4all"}})
		if err == nil || !strings.Contains(err.Error(), "cannot tell whether Multus is installed") {
			t.Fatalf("try %d: Reconcile returned %v, want the error of the read", try, err)
		}
		if now := lab.multus(); now == nil || now.UID != ds.UID || now.DeletionTimestamp != nil {
			t.Fatalf("try %d: Multus's DaemonSet was touched: %+v", try, now)
		}
		if err := lab.c.Get(context.Background(), client.ObjectKeyFromObject(componentObject("ovs-cni")), componentObject("ovs-cni")); err != nil {
			t.Fatalf("try %d: OVS CNI's object: %v", try, err)
		}
		for _, name := range []string{multusComponent, "ovs-cni"} {
			if st := componentStatus(t, lab.c, name); st.State != k4allv1alpha1.ComponentStateInstalled {
				t.Errorf("try %d: %s is %s (%s), want Installed", try, name, st.State, st.Message)
			}
		}
		rm := &k4allv1alpha1.ReleaseManifest{}
		if err := lab.c.Get(context.Background(), types.NamespacedName{Name: "k4all"}, rm); err != nil {
			t.Fatal(err)
		}
		if cond := meta.FindStatusCondition(rm.Status.Conditions, "Ready"); cond == nil || cond.Status != metav1.ConditionFalse ||
			!strings.Contains(cond.Message, "cannot tell whether Multus is installed") {
			t.Errorf("try %d: the release's Ready is %+v, want False with the error of the read", try, cond)
		}
	}

	// The read works again: the edit is refused, as if nothing had happened.
	lab.restart()
	lab.reconcile()
	lab.wantInstalled("once the read works again", ds.UID)
	if got := lab.refusal(); got != secondaryRefusal(heldByPod) {
		t.Errorf("condition %q, want %q", got, secondaryRefusal(heldByPod))
	}
}

// Whether Multus is installed is read from the API server, not from a cache
// that has not seen the DaemonSet yet: an operator that has just started
// would otherwise uninstall Multus on what its cache does not have.
func TestOVSCNI_MultusIsReadPastTheCache(t *testing.T) {
	lab := newSecondaryLab(t, true)
	lab.reconcile()
	ds := lab.multus()
	if ds == nil {
		t.Fatal("the feature did not install Multus")
	}
	lab.attached()
	lab.set(false)
	lab.restart()
	lab.r.APIReader = lab.c
	lab.r.Client = lab.multusReadFails(apierrors.NewNotFound(appsv1.Resource("daemonsets"), multusDaemonSet))

	lab.reconcile()

	lab.wantInstalled("with a cache that has no DaemonSet", ds.UID)
	if got := lab.refusal(); got != secondaryRefusal(heldByPod) {
		t.Errorf("condition %q, want %q", got, secondaryRefusal(heldByPod))
	}
}
