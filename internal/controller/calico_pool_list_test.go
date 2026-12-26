package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The Installation's list of pools is k4all's only until Calico is there.
// After that no apply of Calico writes another one: the tigera operator
// deletes a pool that leaves the list, with the pods in it
// (gpillon/k4all-operator#214). calico_keep_pools_test.go has the other half,
// the hook without an apply.

func (l *cniLab) setPools(pools ...interface{}) {
	l.t.Helper()
	installation := l.readInstallation()
	if err := unstructured.SetNestedSlice(installation.Object, append([]interface{}{}, pools...),
		"spec", "calicoNetwork", "ipPools"); err != nil {
		l.t.Fatal(err)
	}
	if err := l.c.Update(context.Background(), installation, client.FieldOwner("kubectl")); err != nil {
		l.t.Fatal(err)
	}
}

func (l *cniLab) wantPools(when string, want ...interface{}) {
	l.t.Helper()
	got, found, err := unstructured.NestedSlice(l.readInstallation().Object, "spec", "calicoNetwork", "ipPools")
	if err != nil || !found {
		l.t.Fatalf("%s: the Installation has no list of pools (%v)", when, err)
	}
	if !reflect.DeepEqual(got, append([]interface{}{}, want...)) {
		l.t.Errorf("%s: ipPools = %v, want %v", when, got, want)
	}
}

func (l *cniLab) resyncCalico() {
	l.t.Helper()
	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: "k4all"}, rm); err != nil {
		l.t.Fatal(err)
	}
	rm.Annotations = map[string]string{ForceResyncAnnotation: calicoCNI}
	if err := l.c.Update(context.Background(), rm); err != nil {
		l.t.Fatal(err)
	}
	l.reconcile() // it takes the annotation; the next one applies
}

func TestCalicoPoolList_AnApplyLeavesItAsItIs(t *testing.T) {
	own := ipPool("10.44.0.0/16")
	own["blockSize"], own["natOutgoing"] = int64(26), "Disabled"
	for _, list := range []struct {
		name  string
		pools []interface{}
	}{
		{"a second pool", []interface{}{ipPool(releasePodNetwork), own}},
		{"a move to another pool", []interface{}{own}},
		{"no pool: they are made by hand", nil},
	} {
		t.Run(list.name, func(t *testing.T) {
			lab := newPodNetworkLab(t, calicoCNI, "", releaseInstallation, releaseAPIServer)
			lab.operator(lab.calicoHook())
			applied := lab.recordApplies()
			lab.reconcile()
			lab.wantCalicoInstalled("after the install")
			lab.setPools(list.pools...)

			for _, tc := range []struct {
				name string
				do   func()
			}{
				{"a feature turned on", func() {
					lab.editConfig(func(spec *k4allv1alpha1.ClusterConfigSpec) { spec.Features.Virt.Enabled = true })
				}},
				{"a new version in the release", func() { lab.release("v2", calicoCNI) }},
				{"a forced resync", lab.resyncCalico},
				{"another podNetwork", func() {
					lab.editConfig(func(spec *k4allv1alpha1.ClusterConfigSpec) { spec.Cluster.PodNetwork = ownPodNetwork })
				}},
				{"Unmanaged, and Managed again", func() {
					lab.editCalico(func(spec *k4allv1alpha1.ComponentSpec) { spec.Management = k4allv1alpha1.ComponentManagementUnmanaged })
					lab.reconcile()
					lab.editCalico(func(spec *k4allv1alpha1.ComponentSpec) { spec.Management = k4allv1alpha1.ComponentManagementManaged })
				}},
			} {
				*applied = nil
				tc.do()
				lab.reconcile()
				if !slices.ContainsFunc(*applied, func(obj string) bool { return strings.Contains(obj, `"kind":"Installation"`) }) {
					t.Errorf("%s: the Installation was not applied, the test needs an apply", tc.name)
				}
				lab.wantPools(tc.name, list.pools...)
				lab.wantCalicoInstalled(tc.name)
			}
		})
	}
}

// An admin's pool that comes between the read and the apply stays too.
func TestCalicoPoolList_AWriteBetweenTheReadAndTheApply(t *testing.T) {
	lab := newPodNetworkLab(t, calicoCNI, "", releaseInstallation, releaseAPIServer)
	lab.operator(lab.calicoHook())
	installed, written := false, false
	both := []interface{}{ipPool(releasePodNetwork), ipPool(ownPodNetwork)}
	watching, err := client.NewWithWatch(envtestConfig(t), client.Options{Scheme: lab.c.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	lab.r.Client = interceptor.NewClient(watching, interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			raw, _ := json.Marshal(obj)
			if installed && !written && strings.Contains(string(raw), `"kind":"Installation"`) {
				written = true
				lab.setPools(both...)
			}
			return c.Apply(ctx, obj, opts...)
		},
	})
	lab.reconcile()
	lab.wantCalicoInstalled("after the install")
	installed = true

	lab.resyncCalico()
	lab.reconcile()

	if !written {
		t.Fatal("no apply of the Installation: the test needs one")
	}
	lab.wantPools("after the apply", both...)
	lab.wantCalicoInstalled("after the apply")
}

// An Installation that lost its list gets the cluster's pool, as a new one.
func TestCalicoPoolList_AnInstallationWithoutOneGetsTheClusters(t *testing.T) {
	lab := newPodNetworkLab(t, calicoCNI, ownPodNetwork, releaseInstallation, releaseAPIServer)
	lab.setSpec(lab.installation(), map[string]interface{}{"variant": "Calico"})
	lab.operator(lab.calicoHook())

	lab.reconcile()

	lab.wantPools("after the install", ipPool(ownPodNetwork))
	lab.wantCalicoInstalled("after the install")
}
