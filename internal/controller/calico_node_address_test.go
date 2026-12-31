package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

// gpillon/k4all-operator#209: k4all named no way for Calico to find a node's
// address, and Calico's own default takes the newest interface that has one:
// the node port of a new ClusterNetwork, and the pods' traffic between nodes
// went there. These tests run the release reconcile, with Calico's own hook,
// on a real API server (envtest) that has the Installation's rule: one
// method only. The test plays the tigera operator and the admin.

const nodeAddressAnnotation = "k4all.magesgate.com/node-address-autodetection"

// method is a value of spec.calicoNetwork.nodeAddressAutodetectionV4.
type method = map[string]interface{}

var byInternalIP = method{"kubernetes": "NodeInternalIP"}

// newCalicoLab is a cluster that asks for Calico, not installed yet.
func newCalicoLab(t *testing.T) *cniLab {
	t.Helper()
	serveCRDs(t, "calico-apiserver.yaml")
	lab := newCNILab(t, calicoCNI)
	t.Cleanup(func() {
		apiServer := &unstructured.Unstructured{}
		apiServer.SetAPIVersion("operator.tigera.io/v1")
		apiServer.SetKind("APIServer")
		apiServer.SetName("default")
		_ = lab.c.Delete(context.Background(), apiServer)
	})
	return lab
}

// operator starts an operator on the lab with hook for Calico.
func (l *cniLab) operator(hook hooks.Hook) {
	l.restart()
	l.r.hookReg.Register(calicoCNI, hook)
}

// hookV081 is Calico's hook as operator v0.8.1 had it: PostInstall only,
// which wrote k4all's one pool over the list that was there.
type hookV081 struct {
	hooks.BaseHook
	c    client.Client
	hook *hooks.CalicoHook
}

func (h hookV081) PostInstall(ctx context.Context, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) error {
	if err := h.hook.PostInstall(ctx, spec, config); err != nil {
		return err
	}
	network := config.Cluster.PodNetwork
	if network == "" {
		network = releasePodNetwork
	}
	installation := &unstructured.Unstructured{}
	installation.SetGroupVersionKind(calicoInstallationGVK)
	installation.SetName("default")
	return h.c.Patch(ctx, installation, client.RawPatch(types.MergePatchType, []byte(`{"spec":{
		"flexVolumePath":"/opt/libexec/kubernetes/kubelet-plugins/volume/exec/",
		"calicoNetwork":{"ipPools":[{"blockSize":22,"cidr":"`+network+`","encapsulation":"VXLANCrossSubnet",
			"natOutgoing":"Enabled","nodeSelector":"all()"}]}}}`)))
}

func (l *cniLab) calicoHookV081() hooks.Hook { return hookV081{c: l.c, hook: l.calicoHook()} }

func (l *cniLab) calicoHook() *hooks.CalicoHook { return hooks.NewCalicoHook(l.c, logr.Discard()) }

// recordApplies returns the objects the operator's engine applies from now
// on, as JSON. It is for an operator that has not reconciled yet.
func (l *cniLab) recordApplies() *[]string {
	l.t.Helper()
	watching, err := client.NewWithWatch(envtestConfig(l.t), client.Options{Scheme: l.c.Scheme()})
	if err != nil {
		l.t.Fatal(err)
	}
	var applied []string
	l.r.Client = interceptor.NewClient(watching, interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			raw, _ := json.Marshal(obj)
			applied = append(applied, string(raw))
			return c.Apply(ctx, obj, opts...)
		},
	})
	return &applied
}

// readInstallation is the Installation in the cluster.
func (l *cniLab) readInstallation() *unstructured.Unstructured {
	l.t.Helper()
	installation := l.installation()
	if err := l.c.Get(context.Background(), client.ObjectKeyFromObject(installation), installation); err != nil {
		l.t.Fatal(err)
	}
	return installation
}

// writeMethod writes nodeAddressAutodetectionV4 as manager: it becomes m and
// nothing else.
func (l *cniLab) writeMethod(manager string, m method) {
	l.t.Helper()
	installation := l.readInstallation()
	if err := unstructured.SetNestedMap(installation.Object, m, "spec", "calicoNetwork", "nodeAddressAutodetectionV4"); err != nil {
		l.t.Fatal(err)
	}
	if err := l.c.Update(context.Background(), installation, client.FieldOwner(manager)); err != nil {
		l.t.Fatal(err)
	}
}

// tigeraDefaults is the tigera operator writing its defaults into the
// Installation: firstFound where there is no method.
func (l *cniLab) tigeraDefaults() {
	l.t.Helper()
	if _, set := l.method(); !set {
		l.writeMethod("operator", method{"firstFound": true})
	}
}

func (l *cniLab) method() (method, bool) {
	l.t.Helper()
	m, set, err := unstructured.NestedMap(l.readInstallation().Object, "spec", "calicoNetwork", "nodeAddressAutodetectionV4")
	if err != nil {
		l.t.Fatal(err)
	}
	return m, set
}

func (l *cniLab) wantMethod(when string, want method) {
	l.t.Helper()
	if got, _ := l.method(); !reflect.DeepEqual(got, want) {
		l.t.Errorf("%s: nodeAddressAutodetectionV4 = %v, want %v", when, got, want)
	}
}

// wantCalicoInstalled checks that Calico is Installed and no hook complains.
func (l *cniLab) wantCalicoInstalled(when string) {
	l.t.Helper()
	if st := l.status(calicoCNI); st.State != k4allv1alpha1.ComponentStateInstalled || st.Message != "installed successfully" {
		l.t.Errorf("%s: calico is %s (%q), want Installed", when, st.State, st.Message)
	}
}

// wantCalicoTakenOver checks that Calico's status is as operator v0.8.1 left
// it, but for the hash: that one hashed the whole ClusterConfig.
func (l *cniLab) wantCalicoTakenOver(when string, before k4allv1alpha1.ComponentStatus) {
	l.t.Helper()
	after := l.status(calicoCNI)
	if after.AppliedHash == before.AppliedHash {
		l.t.Errorf("%s: calico still has the hash of operator v0.8.1", when)
	}
	after.AppliedHash = before.AppliedHash
	if !reflect.DeepEqual(after, before) {
		l.t.Errorf("%s: calico's status changed: %+v, before %+v", when, after, before)
	}
}

// wantNoWrite reconciles twice and checks that nothing writes the
// Installation: calico-node would roll again.
func (l *cniLab) wantNoWrite(when string) {
	l.t.Helper()
	before := l.readInstallation().GetResourceVersion()
	for range 2 {
		l.reconcile()
	}
	if after := l.readInstallation().GetResourceVersion(); after != before {
		l.t.Errorf("%s: the Installation was written again (resourceVersion %s, then %s)", when, before, after)
	}
}

// calicoRunningSince081 is a cluster where operator v0.8.1 installed Calico
// and the tigera operator wrote its defaults, or an admin m in their place.
func calicoRunningSince081(t *testing.T, m method) *cniLab {
	t.Helper()
	lab := newCalicoLab(t)
	lab.operator(lab.calicoHookV081())
	lab.reconcile()
	lab.tigeraDefaults()
	if m != nil {
		lab.writeMethod("kubectl-patch", m)
	}
	lab.reconcile()
	lab.wantCalicoInstalled("with operator v0.8.1")
	return lab
}

func TestCalicoNodeAddress_ANewClusterTakesTheInternalIP(t *testing.T) {
	lab := newCalicoLab(t)
	lab.operator(lab.calicoHook())

	lab.reconcile()
	lab.wantMethod("after the install", byInternalIP)
	lab.wantCalicoInstalled("after the install")

	// The tigera operator starts after that: it finds a method.
	lab.tigeraDefaults()
	lab.wantMethod("after the tigera operator's defaults", byInternalIP)
	lab.wantNoWrite("after the install")
}

// The change reaches a cluster where Calico is Installed already, once, and
// applies nothing again: no manifest, no pool.
func TestCalicoNodeAddress_AClusterThatRunsGetsItOnce(t *testing.T) {
	lab := calicoRunningSince081(t, nil)
	lab.wantMethod("with operator v0.8.1", method{"firstFound": true})
	before := lab.status(calicoCNI)
	pools, _, _ := unstructured.NestedSlice(lab.readInstallation().Object, "spec", "calicoNetwork", "ipPools")

	lab.operator(lab.calicoHook())
	applied := lab.recordApplies()
	lab.reconcile()

	lab.wantMethod("after the operator's upgrade", byInternalIP)
	lab.wantCalicoInstalled("after the operator's upgrade")
	if len(*applied) != 0 {
		t.Errorf("the operator's upgrade applied components again: %v", *applied)
	}
	lab.wantCalicoTakenOver("after the operator's upgrade", before)
	if now, _, _ := unstructured.NestedSlice(lab.readInstallation().Object, "spec", "calicoNetwork", "ipPools"); len(pools) != 1 ||
		!reflect.DeepEqual(now, pools) {
		t.Errorf("ipPools = %v, before %v", now, pools)
	}
	lab.wantNoWrite("after the operator's upgrade")

	lab.operator(lab.calicoHook())
	lab.wantNoWrite("after a restart of the operator")
}

// A method that somebody set is theirs, also the one of the repair by hand,
// and also "look for no address". Nothing is written, so calico-node does
// not roll.
func TestCalicoNodeAddress_AnAdminsMethodStays(t *testing.T) {
	lab := calicoRunningSince081(t, method{"interface": "ovs-bridge"})
	version := 1
	for _, tc := range []struct {
		name string
		m    method
	}{
		{"interface", method{"interface": "ovs-bridge"}},
		{"interface, firstFound false", method{"interface": "ovs-bridge", "firstFound": false}},
		{"skipInterface", method{"skipInterface": "^store.*"}},
		{"canReach", method{"canReach": "192.168.6.1"}},
		{"cidrs", method{"cidrs": []interface{}{"192.168.6.0/24"}}},
		{"the repair by hand", byInternalIP},
		{"firstFound false", method{"firstFound": false}},
		{"empty", method{}},
	} {
		lab.writeMethod("kubectl-patch", tc.m)
		lab.operator(lab.calicoHook())
		lab.wantNoWrite(tc.name + ", after the operator's upgrade")
		lab.wantMethod(tc.name+", after the operator's upgrade", tc.m)
		lab.wantCalicoInstalled(tc.name + ", after the operator's upgrade")

		// Calico is applied again: a new version in the release.
		version++
		lab.release(fmt.Sprintf("v%d", version), calicoCNI)
		lab.reconcile()
		lab.wantMethod(tc.name+", after an apply", tc.m)
	}
}

// k4all sets the method once. What an admin makes of it later stays,
// Calico's own default included, at every reconcile and every apply.
func TestCalicoNodeAddress_AnAdminMayChangeItLater(t *testing.T) {
	for name, m := range map[string]method{
		"interface":  {"interface": "ovs-bridge"},
		"firstFound": {"firstFound": true},
	} {
		t.Run(name, func(t *testing.T) {
			lab := calicoRunningSince081(t, nil)
			lab.operator(lab.calicoHook())
			lab.reconcile()
			lab.wantMethod("after the operator's upgrade", byInternalIP)

			lab.writeMethod("kubectl-patch", m)
			lab.wantNoWrite("after the admin's change")
			lab.release("v2", calicoCNI)
			lab.reconcile()
			lab.wantMethod("after an apply", m)
		})
	}
}

// What k4all set survives an apply of Calico, and the operator before this
// one, which does not know the field.
func TestCalicoNodeAddress_AnApplyKeepsIt(t *testing.T) {
	lab := calicoRunningSince081(t, nil)
	lab.operator(lab.calicoHook())
	lab.reconcile()

	lab.release("v2", calicoCNI)
	lab.reconcile()
	lab.wantMethod("after an apply", byInternalIP)

	lab.operator(lab.calicoHookV081())
	lab.release("v3", calicoCNI)
	lab.reconcile()
	lab.wantMethod("after an apply of operator v0.8.1", byInternalIP)
	if lab.readInstallation().GetAnnotations()[nodeAddressAnnotation] == "" {
		t.Error("the Installation does not say any more that k4all set the method")
	}
}

// A write that the API server refuses is not lost: calico's status says so,
// and the next reconcile tries again.
func TestCalicoNodeAddress_ARefusedWriteIsReportedAndTriedAgain(t *testing.T) {
	lab := calicoRunningSince081(t, nil)
	watching, err := client.NewWithWatch(envtestConfig(t), client.Options{Scheme: lab.c.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	refuse := true
	lab.operator(hooks.NewCalicoHook(interceptor.NewClient(watching, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if refuse {
				return errors.New("a webhook says no")
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}), logr.Discard()))

	for _, when := range []string{"first try", "second try"} {
		lab.reconcile()
		lab.wantMethod(when, method{"firstFound": true})
		st := lab.status(calicoCNI)
		if st.State != k4allv1alpha1.ComponentStateInstalled || !strings.HasPrefix(st.Message, hookFailedPrefix) ||
			!strings.Contains(st.Message, "a webhook says no") {
			t.Errorf("%s: calico is %s (%q), want Installed with the refusal", when, st.State, st.Message)
		}
	}

	refuse = false
	lab.reconcile()
	lab.wantMethod("once the write passes", byInternalIP)
	lab.reconcile()
	lab.wantCalicoInstalled("once the write passes")
}

// An Installation that is gone, or being deleted, is not written, and Calico
// does not complain about it.
func TestCalicoNodeAddress_NoInstallation(t *testing.T) {
	lab := calicoRunningSince081(t, nil)
	hook := lab.calicoHook()
	sync := func(when string) {
		t.Helper()
		if after, err := hook.Sync(context.Background(), k4allv1alpha1.ComponentSpec{}, k4allv1alpha1.ClusterConfigSpec{}); err != nil || after != 0 {
			t.Errorf("%s: Sync = %s, %v; want nothing", when, after, err)
		}
	}

	lab.holdInstallation(true)
	if err := lab.c.Delete(context.Background(), lab.installation()); err != nil {
		t.Fatal(err)
	}
	before := lab.readInstallation().GetResourceVersion()
	sync("being deleted")
	if after := lab.readInstallation().GetResourceVersion(); after != before {
		t.Error("an Installation being deleted was written")
	}

	lab.holdInstallation(false)
	sync("gone")
}

// The API server refuses two methods, as the real CRD does: these tests
// would not see a patch that leaves firstFound there otherwise. And the
// repair by hand of the docs passes.
func TestCalicoNodeAddress_TheRuleAndTheRepairByHand(t *testing.T) {
	lab := calicoRunningSince081(t, nil)
	patch := func(raw string) error {
		return lab.c.Patch(context.Background(), lab.installation(), client.RawPatch(types.MergePatchType, []byte(raw)),
			&client.PatchOptions{Raw: &metav1.PatchOptions{FieldManager: "kubectl-patch"}})
	}
	err := patch(`{"spec":{"calicoNetwork":{"nodeAddressAutodetectionV4":{"kubernetes":"NodeInternalIP"}}}}`)
	if err == nil || !strings.Contains(err.Error(), "no more than one autodetection method") {
		t.Errorf("two methods: %v, want them refused", err)
	}
	if err := patch(`{"spec":{"calicoNetwork":{"nodeAddressAutodetectionV4":{"firstFound":null,"kubernetes":"NodeInternalIP"}}}}`); err != nil {
		t.Errorf("the repair by hand: %v", err)
	}
	lab.wantMethod("after the repair by hand", byInternalIP)
}
