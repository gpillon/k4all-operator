package controller

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

// The hook's PostInstall also runs without an apply before it: after a Sync
// that failed, a PostInstall that failed, an uninstall that was refused. It
// wrote k4all's one pool over the Installation's list then, and the tigera
// operator deletes a pool that leaves the list, with the pods in it
// (gpillon/k4all-operator#214). Since the hook has a Sync (#209), one read
// that failed was enough. These tests run the release reconcile on a real
// API server (envtest).

var errAPIServer = errors.New("etcdserver: leader changed")

// calicoHookOn is Calico's hook on a client with funcs in between.
func (l *cniLab) calicoHookOn(funcs interceptor.Funcs) *hooks.CalicoHook {
	l.t.Helper()
	watching, err := client.NewWithWatch(envtestConfig(l.t), client.Options{Scheme: l.c.Scheme()})
	if err != nil {
		l.t.Fatal(err)
	}
	return hooks.NewCalicoHook(interceptor.NewClient(watching, funcs), logr.Discard())
}

func (l *cniLab) apiServer() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("operator.tigera.io/v1")
	u.SetKind("APIServer")
	u.SetName("default")
	return u
}

// setSpec writes obj, Calico's Installation or APIServer, with spec, as an
// admin.
func (l *cniLab) setSpec(obj *unstructured.Unstructured, spec map[string]interface{}) {
	l.t.Helper()
	ctx := context.Background()
	err := l.c.Get(ctx, client.ObjectKeyFromObject(obj), obj)
	if client.IgnoreNotFound(err) != nil {
		l.t.Fatal(err)
	}
	obj.Object["spec"] = spec
	if err != nil {
		err = l.c.Create(ctx, obj, client.FieldOwner("kubectl"))
	} else {
		err = l.c.Update(ctx, obj, client.FieldOwner("kubectl"))
	}
	if err != nil {
		l.t.Fatal(err)
	}
}

// spec is obj's in the cluster, without the address method that Sync sets.
func (l *cniLab) spec(obj *unstructured.Unstructured) map[string]interface{} {
	l.t.Helper()
	if err := l.c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj); err != nil {
		l.t.Fatal(err)
	}
	unstructured.RemoveNestedField(obj.Object, "spec", "calicoNetwork", "nodeAddressAutodetectionV4")
	spec, _, _ := unstructured.NestedMap(obj.Object, "spec")
	return spec
}

func ipPool(cidr string) map[string]interface{} {
	return map[string]interface{}{
		"blockSize": int64(22), "cidr": cidr, "disableBGPExport": false, "encapsulation": "VXLANCrossSubnet",
		"natOutgoing": "Enabled", "nodeSelector": "all()",
	}
}

func installationSpec(flexVolumePath string, pools ...interface{}) map[string]interface{} {
	return map[string]interface{}{
		"flexVolumePath": flexVolumePath,
		"calicoNetwork":  map[string]interface{}{"ipPools": append([]interface{}{}, pools...)}, // never null
	}
}

const k4allFlexVolumePath = "/opt/libexec/kubernetes/kubelet-plugins/volume/exec/"

// The specs of a Calico that an admin changed: a second pool, no FlexVolume,
// and a label on the API server's pods.
func adminsInstallation() map[string]interface{} {
	return installationSpec("None", ipPool(releasePodNetwork), ipPool(ownPodNetwork))
}

func adminsAPIServer() map[string]interface{} {
	return map[string]interface{}{"apiServerDeployment": map[string]interface{}{
		"spec": map[string]interface{}{"template": map[string]interface{}{"metadata": map[string]interface{}{
			"labels": map[string]interface{}{"own": "yes"}}}}}}
}

func (l *cniLab) wantAdminsCalico(when string) {
	l.t.Helper()
	if got := l.spec(l.installation()); !reflect.DeepEqual(got, adminsInstallation()) {
		l.t.Errorf("%s: the Installation's spec is %v, want the admin's %v", when, got, adminsInstallation())
	}
	if got := l.spec(l.apiServer()); !reflect.DeepEqual(got, adminsAPIServer()) {
		l.t.Errorf("%s: the APIServer's spec is %v, want the admin's %v", when, got, adminsAPIServer())
	}
}

// One short fault of the API server, in Sync: PostInstall runs at the next
// reconcile, and changes nothing that an admin set.
func TestCalicoKeepsPools_AfterASyncThatFailedOnce(t *testing.T) {
	for _, tc := range []struct {
		name      string
		methodSet bool
		failGet   bool
		failPatch bool
	}{
		{name: "the read, the method set long ago", methodSet: true, failGet: true},
		{name: "the read, at the first reconcile", failGet: true},
		{name: "the patch of the method", failPatch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lab := newPodNetworkLab(t, calicoCNI, "", releaseInstallation, releaseAPIServer)
			lab.operator(lab.calicoHookV081())
			lab.reconcile()
			lab.tigeraDefaults()
			if tc.methodSet {
				lab.operator(lab.calicoHook())
				lab.reconcile()
				lab.wantMethod("before the fault", byInternalIP)
			}
			method, _ := lab.method()
			spec := adminsInstallation()
			if err := unstructured.SetNestedMap(spec, method, "calicoNetwork", "nodeAddressAutodetectionV4"); err != nil {
				t.Fatal(err)
			}
			lab.setSpec(lab.installation(), spec)
			lab.setSpec(lab.apiServer(), adminsAPIServer())

			failGet, failPatch := tc.failGet, tc.failPatch
			lab.operator(lab.calicoHookOn(interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if failGet {
						failGet = false
						return errAPIServer
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if failPatch {
						failPatch = false
						return errAPIServer
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}))

			lab.reconcile()
			if st := lab.status(calicoCNI); !strings.HasPrefix(st.Message, hookFailedPrefix) {
				t.Fatalf("calico is %s (%q): the test needs a Sync that failed", st.State, st.Message)
			}
			lab.wantAdminsCalico("after the fault")

			lab.reconcile()
			lab.wantAdminsCalico("at the reconcile after the fault")
			lab.wantMethod("at the reconcile after the fault", byInternalIP)
			lab.wantCalicoInstalled("at the reconcile after the fault")
			lab.wantNoWrite("after that")
		})
	}
}

// failedPostInstall is a hook of Calico whose PostInstall fails.
type failedPostInstall struct{ hooks.BaseHook }

func (failedPostInstall) PostInstall(context.Context, k4allv1alpha1.ComponentSpec, k4allv1alpha1.ClusterConfigSpec) error {
	return errors.New("ensure Calico APIServer: timed out creating APIServer")
}

// A PostInstall that failed runs again, also in the operator that comes
// after: it writes what is missing, the APIServer, and leaves the rest.
func TestCalicoKeepsPools_AfterAPostInstallThatFailed(t *testing.T) {
	lab := newPodNetworkLab(t, calicoCNI, "", releaseInstallation, releaseAPIServer)
	lab.operator(failedPostInstall{})
	lab.reconcile()
	if st := lab.status(calicoCNI); !strings.HasPrefix(st.Message, hookFailedPrefix+"ensure Calico APIServer") {
		t.Fatalf("calico is %s (%q): the test needs a PostInstall that failed", st.State, st.Message)
	}
	lab.setSpec(lab.installation(), adminsInstallation())
	if err := lab.c.Delete(context.Background(), lab.apiServer()); err != nil {
		t.Fatal(err)
	}

	lab.operator(lab.calicoHook())
	lab.reconcile()

	if got := lab.spec(lab.installation()); !reflect.DeepEqual(got, adminsInstallation()) {
		t.Errorf("the Installation's spec is %v, want the admin's %v", got, adminsInstallation())
	}
	if !lab.has(lab.apiServer()) {
		t.Error("the APIServer that was missing is not there")
	}
	lab.wantCalicoInstalled("after the PostInstall that runs again")
}

// A release without an Installation: PostInstall makes it, or gives the one
// that a person made what it has not, and nothing else.
func TestCalicoKeepsPools_AReleaseWithoutAnInstallation(t *testing.T) {
	withoutPools := map[string]interface{}{"calicoNetwork": map[string]interface{}{"bgp": "Disabled"}}
	filledIn := installationSpec(k4allFlexVolumePath, ipPool(ownPodNetwork))
	filledIn["calicoNetwork"].(map[string]interface{})["bgp"] = "Disabled"
	for _, tc := range []struct {
		name        string
		there, want map[string]interface{}
	}{
		{"none there", nil, installationSpec(k4allFlexVolumePath, ipPool(ownPodNetwork))},
		{"one without a spec", map[string]interface{}{}, installationSpec(k4allFlexVolumePath, ipPool(ownPodNetwork))},
		{"one without pools", withoutPools, filledIn},
		{"one with an empty list", installationSpec("None"), installationSpec("None")},
		{"one with two pools", adminsInstallation(), adminsInstallation()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lab := newPodNetworkLab(t, calicoCNI, ownPodNetwork, releaseAPIServer)
			if tc.there != nil {
				lab.setSpec(lab.installation(), tc.there)
			}
			lab.operator(lab.calicoHook())

			lab.reconcile()

			if got := lab.spec(lab.installation()); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("the Installation's spec is %v, want %v", got, tc.want)
			}
			lab.wantCalicoInstalled("after the install")
			lab.wantNoWrite("after the install")
		})
	}
}

// The tigera operator gives an Installation without pools its own, from
// kubeadm's pod network. Written between the hook's read and its write, they
// stay: it made the pool by then.
func TestCalicoKeepsPools_TheTigeraOperatorIsFirst(t *testing.T) {
	lab := newPodNetworkLab(t, calicoCNI, ownPodNetwork, releaseAPIServer)
	lab.setSpec(lab.installation(), map[string]interface{}{"calicoNetwork": map[string]interface{}{}})
	tigeras := installationSpec("None", map[string]interface{}{
		"name": "default-ipv4-ippool", "cidr": ownPodNetwork, "blockSize": int64(26), "disableBGPExport": false,
	})
	first := true
	lab.operator(lab.calicoHookOn(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if first {
				first = false
				lab.setSpec(lab.installation(), tigeras)
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}))

	lab.reconcile()

	if first {
		t.Fatal("the hook wrote nothing: the test needs a write to be in front of")
	}
	if got := lab.spec(lab.installation()); !reflect.DeepEqual(got, tigeras) {
		t.Errorf("the Installation's spec is %v, want the tigera operator's %v", got, tigeras)
	}
	lab.wantCalicoInstalled("after the install")
}

// An Installation that is being deleted is left alone.
func TestCalicoKeepsPools_AnInstallationBeingDeleted(t *testing.T) {
	lab := newPodNetworkLab(t, calicoCNI, "", releaseAPIServer)
	lab.setSpec(lab.installation(), map[string]interface{}{})
	lab.setSpec(lab.apiServer(), map[string]interface{}{})
	lab.holdInstallation(true)
	if err := lab.c.Delete(context.Background(), lab.installation()); err != nil {
		t.Fatal(err)
	}
	before := lab.readInstallation().GetResourceVersion()

	if err := lab.calicoHook().PostInstall(context.Background(), k4allv1alpha1.ComponentSpec{}, k4allv1alpha1.ClusterConfigSpec{}); err != nil {
		t.Errorf("PostInstall: %v", err)
	}

	if after := lab.readInstallation().GetResourceVersion(); after != before {
		t.Error("an Installation being deleted was written")
	}
	lab.holdInstallation(false)
}
