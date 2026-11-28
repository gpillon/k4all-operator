package hooks

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The named OSD devices of features.rook.storage.nodes (gpillon/k4all#120).

// namedRookNodes creates untainted nodes of these names, deleted when the
// test ends.
func namedRookNodes(t *testing.T, c client.Client, names ...string) {
	t.Helper()
	for _, name := range names {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if err := c.Create(context.Background(), node); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Delete(context.Background(), node) })
	}
}

// storageNodes is features.rook with smallCluster Allow and storage.nodes
// naming each node with one logical volume.
func storageNodes(names ...string) k4allv1alpha1.ClusterConfigSpec {
	storage := &k4allv1alpha1.RookStorage{}
	for _, name := range names {
		storage.Nodes = append(storage.Nodes, k4allv1alpha1.RookStorageNode{
			Name: name, Devices: []k4allv1alpha1.RookDevice{{Name: "/dev/vg_data/ceph0"}},
		})
	}
	return k4allv1alpha1.ClusterConfigSpec{Features: k4allv1alpha1.FeaturesConfig{Rook: &k4allv1alpha1.RookConfig{
		Enabled: true, SmallCluster: k4allv1alpha1.RookSmallClusterAllow, Storage: storage,
	}}}
}

// Named nodes: the CephCluster takes only their devices, which Rook's own
// schema accepts, and vm-pool one replica per named node (every replica
// needs its own OSD host), while the mons count every node.
func TestRookHook_CreatesTheCephClusterOnTheNamedDevices(t *testing.T) {
	c := rookEnvtest(t)
	namedRookNodes(t, c, "named-a", "named-b", "named-c")
	forgetRook(t, c)

	if _, err := NewRookHook(c, logr.Discard()).Sync(context.Background(), rookSpec,
		storageNodes("named-a", "named-b")); err != nil {
		t.Fatalf("Sync: %v", err)
	}

	cluster := getCephCluster(t, c)
	storage, _, _ := unstructured.NestedMap(cluster.Object, "spec", "storage")
	want := map[string]interface{}{
		"useAllNodes":   false,
		"useAllDevices": false,
		"config":        map[string]interface{}{"osdsPerDevice": "1"},
		"nodes": []interface{}{
			map[string]interface{}{"name": "named-a", "devices": []interface{}{map[string]interface{}{"name": "/dev/vg_data/ceph0"}}},
			map[string]interface{}{"name": "named-b", "devices": []interface{}{map[string]interface{}{"name": "/dev/vg_data/ceph0"}}},
		},
	}
	if !reflect.DeepEqual(storage, want) {
		t.Errorf("spec.storage = %#v\nwant %#v", storage, want)
	}
	if mons := fieldAt(t, cluster.Object, "spec.mon.count"); mons != int64(3) {
		t.Errorf("mon.count %v, want 3: the mons count every node", mons)
	}
	pool := getObject(t, c, cephAPIVersion, cephBlockPoolKind, rookNamespace, cephPoolName)
	if size := fieldAt(t, pool.Object, "spec.replicated.size"); size != int64(2) {
		t.Errorf("vm-pool size %v, want 2: one replica per named node", size)
	}
}

// A named node the cluster does not have: Sync waits and says which, and
// nothing is created until the node joins or the ClusterConfig names
// another.
func TestRookHook_WaitsForTheNamedNodes(t *testing.T) {
	c := rookEnvtest(t)
	namedRookNodes(t, c, "named-d")
	forgetRook(t, c)

	_, err := NewRookHook(c, logr.Discard()).Sync(context.Background(), rookSpec, storageNodes("named-d", "named-gone"))

	var waiting Waiting
	if !errors.As(err, &waiting) || !strings.Contains(waiting.Reason, "node named-gone is not in the cluster") {
		t.Fatalf("Sync = %v, want it waiting for node named-gone", err)
	}
	cluster := newObject(cephAPIVersion, cephClusterKind, rookNamespace, cephClusterName)
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(cluster), cluster); !apierrors.IsNotFound(err) {
		t.Fatalf("get CephCluster = %v, want NotFound", err)
	}
}

// Rook names a node's OSD prepare job after its hostname, and after a hash
// of it when the name would not fit a DNS label (k8sutil.TruncateNodeName:
// the first 16 bytes of its SHA-256, in hex).
func TestOSDPrepareJobName(t *testing.T) {
	long := "kube-bootstrap-ab12c.datacenter-one.example.lan"
	for host, want := range map[string]string{
		"kube-a": "rook-ceph-osd-prepare-kube-a",
		long:     "rook-ceph-osd-prepare-5c4079d5c67b99ccf78487a2e0a35827",
	} {
		if got := osdPrepareJobName(host); got != want {
			t.Errorf("osdPrepareJobName(%q) = %q, want %q", host, got, want)
		}
	}
}
