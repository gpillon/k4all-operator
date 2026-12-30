package controller

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// gpillon/k4all-operator#300: k4all wrote the node address method after the
// create, and the tigera operator its default from the object as it had read
// it before. Both stayed in the Installation, Calico took neither, and the
// cluster had no network. The CRD of Calico v3.33 refuses the second write;
// the ones before have no such rule, and the tests here run on those.

// bothMethods is what the two operators left.
var bothMethods = method{"firstFound": true, "kubernetes": "NodeInternalIP"}

// withoutTheRule makes the lab's CRD one of a Calico before v3.33: two
// methods are not refused.
func (l *cniLab) withoutTheRule() *cniLab {
	l.t.Helper()
	ctx := context.Background()
	crd := &apiextensionsv1.CustomResourceDefinition{}
	crd.Name = "installations.operator.tigera.io"
	rule := "/spec/versions/0/schema/openAPIV3Schema/properties/spec/properties/calicoNetwork/properties/" +
		"nodeAddressAutodetectionV4/x-kubernetes-validations"
	if err := l.c.Patch(ctx, crd, client.RawPatch(types.JSONPatchType, []byte(`[{"op":"remove","path":"`+rule+`"}]`))); err != nil {
		l.t.Fatal(err)
	}
	probe := l.installation()
	probe.SetName("probe")
	if err := unstructured.SetNestedMap(probe.Object, bothMethods, "spec", "calicoNetwork", "nodeAddressAutodetectionV4"); err != nil {
		l.t.Fatal(err)
	}
	if err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
		return l.c.Create(ctx, probe.DeepCopy(), client.DryRunAll) == nil, nil
	}); err != nil {
		l.t.Fatalf("the CRD still refuses two methods: %v", err)
	}
	return l
}

// tigeraReads is the tigera operator reading the Installation. The function
// it returns writes the defaults that this reading asks for, as v1.44.1 does:
// a merge patch without a resourceVersion.
func (l *cniLab) tigeraReads() (writeDefaults func()) {
	l.t.Helper()
	read := l.readInstallation()
	withDefaults := read.DeepCopy()
	path := []string{"spec", "calicoNetwork", "nodeAddressAutodetectionV4"}
	if _, set, _ := unstructured.NestedMap(read.Object, path...); !set {
		if err := unstructured.SetNestedMap(withDefaults.Object, method{"firstFound": true}, path...); err != nil {
			l.t.Fatal(err)
		}
	}
	return func() {
		l.t.Helper()
		if err := l.c.Patch(context.Background(), withDefaults, client.MergeFrom(read), client.FieldOwner("operator")); err != nil {
			l.t.Fatal(err)
		}
	}
}

// onceCreated runs f right after the Installation is created, by the
// engine's apply or by the hook.
func (l *cniLab) onceCreated(f func()) {
	l.t.Helper()
	watching, err := client.NewWithWatch(envtestConfig(l.t), client.Options{Scheme: l.c.Scheme()})
	if err != nil {
		l.t.Fatal(err)
	}
	created := func(kind string) {
		if kind == "Installation" && f != nil {
			f()
			f = nil
		}
	}
	funcs := interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			err := c.Apply(ctx, obj, opts...)
			var applied struct{ Kind string }
			if raw, _ := json.Marshal(obj); err == nil && json.Unmarshal(raw, &applied) == nil {
				created(applied.Kind)
			}
			return err
		},
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			err := c.Create(ctx, obj, opts...)
			if err == nil {
				created(obj.GetObjectKind().GroupVersionKind().Kind)
			}
			return err
		},
	}
	l.operator(l.calicoHookOn(funcs))
	l.r.Client = interceptor.NewClient(watching, funcs)
}

func TestCalicoOneAddress_TheDefaultComesAfterTheCreate(t *testing.T) {
	for name, manifests := range map[string][]string{
		"the release has an Installation": {releaseInstallation, releaseAPIServer},
		"PostInstall makes it":            {releaseAPIServer},
	} {
		t.Run(name, func(t *testing.T) {
			lab := newPodNetworkLab(t, calicoCNI, ownPodNetwork, manifests...).withoutTheRule()
			var writeDefaults func()
			lab.onceCreated(func() {
				lab.wantMethod("as it is created", byInternalIP)
				writeDefaults = lab.tigeraReads()
			})

			lab.reconcile()
			if writeDefaults == nil {
				t.Fatal("no Installation was created")
			}
			writeDefaults()

			lab.wantMethod("after the tigera operator's defaults", byInternalIP)
			lab.wantCalicoInstalled("after the install")
			lab.wantNoWrite("after the install")
		})
	}
}

// What the create wrote stays at the next applies, and so does what an admin
// makes of it, Calico's default too.
func TestCalicoOneAddress_AnApplyKeepsWhatTheCreateWrote(t *testing.T) {
	lab := newCalicoLab(t)
	lab.editCalico(func(spec *k4allv1alpha1.ComponentSpec) {
		spec.InlineManifests = []string{releaseInstallation, releaseAPIServer}
	})
	lab.operator(lab.calicoHook())
	lab.reconcile()

	lab.release("v2", calicoCNI)
	lab.reconcile()
	lab.wantMethod("after an apply", byInternalIP)
	lab.wantNoWrite("after an apply")

	for i, m := range []method{{"firstFound": true}, {"interface": "ovs-bridge"}} {
		lab.writeMethod("kubectl-patch", m)
		lab.wantNoWrite("after the admin's change")
		lab.release([]string{"v3", "v4"}[i], calicoCNI)
		lab.reconcile()
		lab.wantMethod("after the admin's change and an apply", m)
	}
}

// A method in the release's own Installation is the one that is applied.
func TestCalicoOneAddress_TheReleasesOwnMethodStays(t *testing.T) {
	lab := newCalicoLab(t)
	lab.editCalico(func(spec *k4allv1alpha1.ComponentSpec) {
		spec.InlineManifests = []string{releaseInstallation + "    nodeAddressAutodetectionV4:\n      interface: ovs-bridge\n", releaseAPIServer}
	})
	lab.operator(lab.calicoHook())
	lab.reconcile()
	lab.wantMethod("after the install", method{"interface": "ovs-bridge"})
	lab.wantNoWrite("after the install")
}

// An Installation with the default beside a method, left by operator v0.8.2
// or by an admin's patch that met the default: the default goes at the first
// reconcile of an operator that starts, once, and nothing else changes.
func TestCalicoOneAddress_TwoMethodsBecomeOne(t *testing.T) {
	for name, tc := range map[string]struct {
		annotated  bool
		have, want method
		apply      bool
	}{
		"k4all's":                         {true, bothMethods, byInternalIP, false},
		"k4all's, and Calico is applied":  {true, bothMethods, byInternalIP, true},
		"an admin's":                      {false, method{"firstFound": true, "interface": "ovs-bridge"}, method{"interface": "ovs-bridge"}, false},
		"an admin's, after k4all's":       {true, method{"firstFound": true, "cidrs": []interface{}{"192.168.6.0/24"}}, method{"cidrs": []interface{}{"192.168.6.0/24"}}, false},
		"the default and an empty method": {false, method{"firstFound": true, "interface": ""}, method{"interface": "", "kubernetes": "NodeInternalIP"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			lab := calicoRunningSince081(t, nil).withoutTheRule()
			if tc.annotated {
				if err := lab.c.Patch(context.Background(), lab.installation(), client.RawPatch(types.MergePatchType,
					[]byte(`{"metadata":{"annotations":{"`+nodeAddressAnnotation+`":"NodeInternalIP"}}}`))); err != nil {
					t.Fatal(err)
				}
			}
			lab.writeMethod("operator", tc.have)
			if tc.apply {
				lab.release("v2", calicoCNI)
			}

			lab.operator(lab.calicoHook())
			lab.reconcile()

			lab.wantMethod("after the operator's start", tc.want)
			lab.wantCalicoInstalled("after the operator's start")
			lab.wantNoWrite("after the repair")
		})
	}
}

// Somebody names a method between the hook's read and its write: it stays
// alone. The default in between goes.
func TestCalicoOneAddress_AWriteInBetween(t *testing.T) {
	for name, tc := range map[string]struct{ between, want method }{
		"an admin's method": {method{"interface": "ovs-bridge"}, method{"interface": "ovs-bridge"}},
		"the default":       {method{"firstFound": true}, byInternalIP},
	} {
		t.Run(name, func(t *testing.T) {
			lab := calicoRunningSince081(t, nil).withoutTheRule()
			between := tc.between
			lab.operator(lab.calicoHookOn(interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if between != nil {
						lab.writeMethod("somebody", between)
						between = nil
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			}))

			lab.reconcile()

			lab.wantMethod("after the write in between", tc.want)
			lab.wantCalicoInstalled("after the write in between")
			lab.wantNoWrite("after the write in between")
		})
	}
}
