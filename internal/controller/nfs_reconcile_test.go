package controller

import (
	"context"
	"testing"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

// The nfs-probe annotation brings a reconcile when it is set or changed,
// not when the operator removes it, nor for any other annotation.
func TestNFSProbeAsked(t *testing.T) {
	cc := func(annotations map[string]string) *k4allv1alpha1.ClusterConfig {
		return &k4allv1alpha1.ClusterConfig{ObjectMeta: metav1.ObjectMeta{Name: "c", Annotations: annotations}}
	}
	ask := map[string]string{k4allv1alpha1.NFSProbeAnnotation: "nas"}
	for _, tc := range []struct {
		name     string
		old, new map[string]string
		want     bool
	}{
		{"set", nil, ask, true},
		{"changed", ask, map[string]string{k4allv1alpha1.NFSProbeAnnotation: "nas,nas2"}, true},
		{"set again, the same", map[string]string{k4allv1alpha1.NFSProbeAnnotation: "nas"}, ask, false},
		{"removed by the operator", ask, nil, false},
		{"another annotation", nil, map[string]string{"example.com/x": "y"}, false},
	} {
		got := nfsProbeAsked.Update(event.UpdateEvent{ObjectOld: cc(tc.old), ObjectNew: cc(tc.new)})
		if got != tc.want {
			t.Errorf("%s: reconcile %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TopoLVM's values follow the default class in the cluster (ClusterInputs),
// and with spec.storage absent they add nothing: its hash stays the one
// every cluster has, and nothing is applied at the operator upgrade.
func TestAppliedHash_TopoLVMFollowsTheDefaultClass(t *testing.T) {
	r := &ReleaseReconciler{Log: logr.Discard()}
	r.hookReg = hooks.NewRegistry(nil, logr.Discard())
	if _, ok := r.hookReg.Get("topolvm").(hooks.ClusterInputs); !ok {
		t.Fatal("the TopoLVM hook has no ClusterInputs: its chart value would not follow the default class")
	}
	spec := k4allv1alpha1.ComponentSpec{Type: "helm", Version: "17.3.1"}
	var config k4allv1alpha1.ClusterConfigSpec
	got, _, err := r.appliedHashWithInputs(context.Background(), "topolvm", spec, config, nil)
	if err != nil || got != r.appliedHash("topolvm", spec, config, nil) {
		t.Errorf("hash %s, %v: want the one without spec.storage", got, err)
	}
}
