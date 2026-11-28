package readiness

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/operatorscheme"
)

var errWrite = errors.New("the readiness check wrote")

// readOnly fails every write.
var readOnly = interceptor.Funcs{
	Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error { return errWrite },
	Update: func(context.Context, client.WithWatch, client.Object, ...client.UpdateOption) error { return errWrite },
	Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
		return errWrite
	},
	Apply: func(context.Context, client.WithWatch, runtime.ApplyConfiguration, ...client.ApplyOption) error {
		return errWrite
	},
	Delete: func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error { return errWrite },
	DeleteAllOf: func(context.Context, client.WithWatch, client.Object, ...client.DeleteAllOfOption) error {
		return errWrite
	},
	SubResourceCreate: func(context.Context, client.Client, string, client.Object, client.Object, ...client.SubResourceCreateOption) error {
		return errWrite
	},
	SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
		return errWrite
	},
	SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
		return errWrite
	},
}

func objectsOf(s *Snapshot) []client.Object {
	var out []client.Object
	for i := range s.Nodes {
		out = append(out, &s.Nodes[i])
	}
	for i := range s.Pods {
		out = append(out, &s.Pods[i])
	}
	for i := range s.PDBs {
		out = append(out, &s.PDBs[i])
	}
	for i := range s.PVCs {
		out = append(out, &s.PVCs[i])
	}
	for i := range s.PVs {
		out = append(out, &s.PVs[i])
	}
	for i := range s.ReplicaSets {
		out = append(out, &s.ReplicaSets[i])
	}
	for i := range s.Deployments {
		out = append(out, &s.Deployments[i])
	}
	for _, list := range [][]unstructured.Unstructured{s.VMIs, s.VMs, s.CNPGClusters, s.CephClusters} {
		for i := range list {
			out = append(out, &list[i])
		}
	}
	return out
}

func TestCollectNeverWrites(t *testing.T) {
	s := &Snapshot{Nodes: kvNodes()}
	cnpgSingleInstance(s, "boot")
	vm(s, "web", "boot", strategy("None"))
	deployment(s, "api", "boot", "w1")
	s.CephClusters = append(s.CephClusters, cephCluster("HEALTH_WARN", "RECENT_CRASH"))
	seeds := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph", Name: "k4all-rook-seeds"},
		Data: map[string]string{"cephcluster.rook-ceph": "created 2026-11-01T00:00:00Z"}}
	config := &k4allv1alpha1.ClusterConfig{ObjectMeta: metav1.ObjectMeta{Name: "k4all"}}

	scheme := operatorscheme.New()
	mapper := meta.NewDefaultRESTMapper(nil)
	for gvk := range scheme.AllKnownTypes() {
		mapper.Add(gvk, meta.RESTScopeNamespace)
	}
	for _, gvk := range []schema.GroupVersionKind{VirtualMachineInstanceGVK, VirtualMachineGVK, CNPGClusterGVK, CephClusterGVK} {
		mapper.Add(gvk, meta.RESTScopeNamespace)
	}
	for _, kind := range []string{"Node", "PersistentVolume"} {
		mapper.Add(corev1.SchemeGroupVersion.WithKind(kind), meta.RESTScopeRoot)
	}
	mapper.Add(k4allv1alpha1.GroupVersion.WithKind("ClusterConfig"), meta.RESTScopeRoot)
	base := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).
		WithObjects(objectsOf(s)...).WithObjects(seeds, config).Build()
	c := interceptor.NewClient(base, readOnly)

	got, err := Collect(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Pods) != len(s.Pods) || len(got.VMIs) != 1 || len(got.CNPGClusters) != 1 || got.RookSeeds == nil ||
		got.ClusterConfig == nil || len(got.CephClusters) != 1 || len(got.KubeVirts) != 0 {
		t.Fatalf("collected %d pods, %d VMIs, %d CNPG clusters, seeds %v, config %v, %d KubeVirts",
			len(got.Pods), len(got.VMIs), len(got.CNPGClusters), got.RookSeeds != nil, got.ClusterConfig != nil, len(got.KubeVirts))
	}
	res := evaluate(t, got, Options{})
	k := kinds(res.Node("boot"))
	if k["Blocks/CNPGSingleInstance"] != 1 || k["Disrupts/"+KindVMShutdown] != 1 {
		t.Errorf("findings on the collected snapshot %v", k)
	}
	if c.Create(context.Background(), &corev1.ConfigMap{}) != errWrite {
		t.Error("the client lets writes through")
	}
}
