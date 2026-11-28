package hooks

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// Rook's pods tolerate no taint by default: a node whose taints keep pods
// away cannot hold a mon or an OSD. A node that is only not ready, or
// cordoned for an upgrade, still counts: the plan is for the cluster's
// lifetime, not for this minute.
func TestCephNodes(t *testing.T) {
	node := func(taints ...corev1.Taint) corev1.Node {
		return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n"}, Spec: corev1.NodeSpec{Taints: taints}}
	}
	for _, tc := range []struct {
		name  string
		nodes []corev1.Node
		want  int
	}{
		{name: "untainted control plane and workers", nodes: []corev1.Node{node(), node(), node()}, want: 3},
		{name: "tainted control plane", want: 2, nodes: []corev1.Node{
			node(corev1.Taint{Key: "node-role.kubernetes.io/control-plane", Effect: corev1.TaintEffectNoSchedule}),
			node(), node(),
		}},
		{name: "NoExecute taint", want: 1, nodes: []corev1.Node{
			node(corev1.Taint{Key: "dedicated", Value: "gpu", Effect: corev1.TaintEffectNoExecute}), node(),
		}},
		{name: "PreferNoSchedule taint", want: 1, nodes: []corev1.Node{
			node(corev1.Taint{Key: "dedicated", Effect: corev1.TaintEffectPreferNoSchedule}),
		}},
		{name: "not ready, unreachable or cordoned", want: 3, nodes: []corev1.Node{
			node(corev1.Taint{Key: "node.kubernetes.io/not-ready", Effect: corev1.TaintEffectNoExecute}),
			node(corev1.Taint{Key: "node.kubernetes.io/unreachable", Effect: corev1.TaintEffectNoSchedule}),
			node(corev1.Taint{Key: "node.kubernetes.io/unschedulable", Effect: corev1.TaintEffectNoSchedule}),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := cephNodes(tc.nodes); got != tc.want {
				t.Errorf("cephNodes = %d, want %d", got, tc.want)
			}
		})
	}
}

// The CephCluster and vm-pool defaults k4all creates, by node count. Rook
// places one mon per node (allowMultiplePerNode false) and vm-pool one
// replica per host, so the counts never exceed the nodes.
func TestPlanRook(t *testing.T) {
	refuse := RookSettings{SmallCluster: k4allv1alpha1.RookSmallClusterRefuse}
	allow := RookSettings{SmallCluster: k4allv1alpha1.RookSmallClusterAllow}
	for _, tc := range []struct {
		name     string
		nodes    int
		settings RookSettings
		want     rookPlan
		warns    bool
		refused  bool
	}{
		{name: "1 node, refuse", nodes: 1, settings: refuse, refused: true},
		{name: "2 nodes, refuse", nodes: 2, settings: refuse, refused: true},
		{name: "3 nodes", nodes: 3, settings: refuse, want: rookPlan{Mons: 3, Mgrs: 2, PoolSize: 3}},
		{name: "4 nodes: an even mon count adds no quorum", nodes: 4, settings: refuse, want: rookPlan{Mons: 3, Mgrs: 2, PoolSize: 3}},
		{name: "5 nodes", nodes: 5, settings: refuse, want: rookPlan{Mons: 5, Mgrs: 2, PoolSize: 3}},
		{name: "9 nodes: 5 mons at most", nodes: 9, settings: refuse, want: rookPlan{Mons: 5, Mgrs: 2, PoolSize: 3}},
		{name: "1 node, allowed", nodes: 1, settings: allow, want: rookPlan{Mons: 1, Mgrs: 1, PoolSize: 1}, warns: true},
		{name: "2 nodes, allowed: 2 mons would need both for quorum", nodes: 2, settings: allow,
			want: rookPlan{Mons: 1, Mgrs: 2, PoolSize: 2}, warns: true},
		{name: "3 nodes, allowed", nodes: 3, settings: allow, want: rookPlan{Mons: 3, Mgrs: 2, PoolSize: 3}},
		{name: "pool size override", nodes: 5, settings: RookSettings{SmallCluster: k4allv1alpha1.RookSmallClusterRefuse, PoolSize: 2},
			want: rookPlan{Mons: 5, Mgrs: 2, PoolSize: 2}, warns: true},
		{name: "pool size above the node count", nodes: 3, settings: RookSettings{SmallCluster: k4allv1alpha1.RookSmallClusterRefuse, PoolSize: 4},
			refused: true},
		{name: "no node", nodes: 0, settings: allow, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := planRook(tc.nodes, tc.nodes, tc.settings)
			if tc.refused {
				var refusal rookRefusal
				if !errors.As(err, &refusal) {
					t.Fatalf("planRook = %+v, %v; want a refusal", got, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("planRook: %v", err)
			}
			if (got.Warning != "") != tc.warns {
				t.Errorf("warning %q, want one: %t", got.Warning, tc.warns)
			}
			got.Warning = ""
			if got != tc.want {
				t.Errorf("planRook = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// With storage.nodes the named nodes hold the OSDs: vm-pool counts them, one
// replica per OSD host, and the small-cluster rule counts them too; the mons
// and mgrs still count every node that can run them.
func TestPlanRook_NamedNodes(t *testing.T) {
	named := func(small string, n int) RookSettings {
		s := RookSettings{SmallCluster: small}
		for i := range n {
			s.Nodes = append(s.Nodes, RookNodeDevices{Name: fmt.Sprintf("n%d", i), Devices: []string{"/dev/vg/ceph0"}})
		}
		return s
	}
	refuse, allow := k4allv1alpha1.RookSmallClusterRefuse, k4allv1alpha1.RookSmallClusterAllow
	for _, tc := range []struct {
		name            string
		nodes, osdHosts int
		settings        RookSettings
		want            rookPlan
		refused         string
	}{
		{name: "3 of 5 nodes named", nodes: 5, osdHosts: 3, settings: named(refuse, 3),
			want: rookPlan{Mons: 5, Mgrs: 2, PoolSize: 3}},
		{name: "2 of 5 nodes named, refuse", nodes: 5, osdHosts: 2, settings: named(refuse, 2),
			refused: "Ceph needs 3 OSD hosts for 3 replicas on separate hosts, features.rook.storage.nodes names 2"},
		{name: "2 of 5 nodes named, allowed: 2 replicas, 5 mons", nodes: 5, osdHosts: 2, settings: named(allow, 2),
			want: rookPlan{Mons: 5, Mgrs: 2, PoolSize: 2}},
		{name: "1 of 3 nodes named, allowed: a single copy", nodes: 3, osdHosts: 1, settings: named(allow, 1),
			want: rookPlan{Mons: 3, Mgrs: 2, PoolSize: 1}},
		{name: "a single node named, allowed", nodes: 1, osdHosts: 1, settings: named(allow, 1),
			want: rookPlan{Mons: 1, Mgrs: 1, PoolSize: 1}},
		{name: "4 of 4 nodes named", nodes: 4, osdHosts: 4, settings: named(refuse, 4),
			want: rookPlan{Mons: 3, Mgrs: 2, PoolSize: 3}},
		{name: "pool size above the named hosts", nodes: 5, osdHosts: 2,
			settings: RookSettings{SmallCluster: allow, PoolSize: 3, Nodes: named(allow, 2).Nodes},
			refused:  "vm-pool size 3 needs 3 OSD hosts, one replica per host; features.rook.storage.nodes names 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := planRook(tc.nodes, tc.osdHosts, tc.settings)
			if tc.refused != "" {
				var refusal rookRefusal
				if !errors.As(err, &refusal) || !strings.Contains(refusal.reason, tc.refused) {
					t.Fatalf("planRook = %+v, %v; want a refusal with %q", got, err, tc.refused)
				}
				if refusal.namedNodes {
					t.Error("too few named nodes is a refusal for the node count, not of the named nodes")
				}
				return
			}
			if err != nil {
				t.Fatalf("planRook: %v", err)
			}
			got.Warning = ""
			if got != tc.want {
				t.Errorf("planRook = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// Before it creates the CephCluster, k4all checks what it can see of the
// named nodes: each is in the cluster, and no taint keeps Rook's pods away
// (cephNodes' rule); each device path is one, named once. Otherwise nothing
// is created, and RookReady says what is wrong.
func TestPlanRookFor_NamedNodes(t *testing.T) {
	node := func(name string, taints ...corev1.Taint) corev1.Node {
		return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.NodeSpec{Taints: taints}}
	}
	gpu := corev1.Taint{Key: "dedicated", Value: "gpu", Effect: corev1.TaintEffectNoSchedule}
	cordoned := corev1.Taint{Key: "node.kubernetes.io/unschedulable", Effect: corev1.TaintEffectNoSchedule}
	nodes := []corev1.Node{node("a"), node("b", cordoned), node("c"), node("d"), node("gpu-1", gpu)}
	settings := func(named ...RookNodeDevices) RookSettings {
		return RookSettings{SmallCluster: k4allv1alpha1.RookSmallClusterAllow, Nodes: named}
	}
	lv := func(name string, devices ...string) RookNodeDevices {
		if len(devices) == 0 {
			devices = []string{"/dev/vg_data/ceph0"}
		}
		return RookNodeDevices{Name: name, Devices: devices}
	}
	for _, tc := range []struct {
		name     string
		settings RookSettings
		want     rookPlan
		refused  []string
	}{
		{name: "named nodes that can hold OSDs; a cordoned one still counts", settings: settings(lv("a"), lv("b")),
			want: rookPlan{Mons: 3, Mgrs: 2, PoolSize: 2}},
		{name: "a node the cluster does not have", settings: settings(lv("a"), lv("e")),
			refused: []string{"features.rook.storage.nodes: node e is not in the cluster"}},
		{name: "a node whose taint keeps Rook's pods away", settings: settings(lv("gpu-1")),
			refused: []string{"node gpu-1 has a taint that keeps Rook's pods away (dedicated=gpu:NoSchedule)"}},
		{name: "a device path that is not one", settings: settings(lv("a", "sdb")),
			refused: []string{`device "sdb" of node a is not a /dev path`}},
		{name: "a device named twice", settings: settings(lv("a", "/dev/sdb", "/dev/disk/by-id/wwn-0x5000c5", "/dev/sdb")),
			refused: []string{"device /dev/sdb of node a is named twice"}},
		{name: "every problem at once", settings: settings(lv("e"), lv("gpu-1", "/dev/../sdb x")),
			refused: []string{"node e is not in the cluster; node gpu-1 has a taint", `device "/dev/../sdb x" of node gpu-1`,
				"k4all creates the CephCluster once every named node can hold its OSDs"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := planRookFor(nodes, tc.settings)
			if len(tc.refused) > 0 {
				var refusal rookRefusal
				if !errors.As(err, &refusal) || !refusal.namedNodes {
					t.Fatalf("planRookFor = %+v, %v; want a refusal of the named nodes", got, err)
				}
				for _, f := range tc.refused {
					if !strings.Contains(refusal.reason, f) {
						t.Errorf("refusal %q\nlacks %q", refusal.reason, f)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("planRookFor: %v", err)
			}
			got.Warning = ""
			if got != tc.want {
				t.Errorf("planRookFor = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// The ClusterConfig's creation inputs: storage.deviceFilter or
// storage.nodes, and smallCluster (empty is Refuse, D5). Without
// features.rook, or without the fields, the defaults: every blank device,
// nothing below 3 nodes.
func TestRookSettingsFrom(t *testing.T) {
	rook := func(r *k4allv1alpha1.RookConfig) k4allv1alpha1.ClusterConfigSpec {
		return k4allv1alpha1.ClusterConfigSpec{Features: k4allv1alpha1.FeaturesConfig{Rook: r}}
	}
	refuse := k4allv1alpha1.RookSmallClusterRefuse
	for _, tc := range []struct {
		name   string
		config k4allv1alpha1.ClusterConfigSpec
		want   RookSettings
	}{
		{"no rook field", rook(nil), RookSettings{SmallCluster: refuse}},
		{"enabled only", rook(&k4allv1alpha1.RookConfig{Enabled: true}), RookSettings{SmallCluster: refuse}},
		{"storage without a filter", rook(&k4allv1alpha1.RookConfig{Enabled: true, Storage: &k4allv1alpha1.RookStorage{}}),
			RookSettings{SmallCluster: refuse}},
		{"device filter", rook(&k4allv1alpha1.RookConfig{Enabled: true,
			Storage: &k4allv1alpha1.RookStorage{DeviceFilter: "^nvme[01]n1$"}}),
			RookSettings{DeviceFilter: "^nvme[01]n1$", SmallCluster: refuse}},
		{"Refuse", rook(&k4allv1alpha1.RookConfig{Enabled: true, SmallCluster: refuse}), RookSettings{SmallCluster: refuse}},
		{"Allow", rook(&k4allv1alpha1.RookConfig{Enabled: true, SmallCluster: k4allv1alpha1.RookSmallClusterAllow}),
			RookSettings{SmallCluster: k4allv1alpha1.RookSmallClusterAllow}},
		{"named nodes", rook(&k4allv1alpha1.RookConfig{Enabled: true, Storage: &k4allv1alpha1.RookStorage{
			Nodes: []k4allv1alpha1.RookStorageNode{
				{Name: "kube-a", Devices: []k4allv1alpha1.RookDevice{{Name: "/dev/vg_data/ceph0"}}},
				{Name: "kube-b", Devices: []k4allv1alpha1.RookDevice{{Name: "/dev/sdb"}, {Name: "/dev/disk/by-id/nvme-x"}}},
			},
		}}), RookSettings{SmallCluster: refuse, Nodes: []RookNodeDevices{
			{Name: "kube-a", Devices: []string{"/dev/vg_data/ceph0"}},
			{Name: "kube-b", Devices: []string{"/dev/sdb", "/dev/disk/by-id/nvme-x"}},
		}}},
	} {
		if got := rookSettingsFrom(tc.config); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// The CephCluster k4all creates: the lab's (ai/hangar/lab/06-rook), with the
// counts of the plan, only aes256k cephx keys (CVE-2025-30156), and no mgr
// module list: "rook", the lab's old entry, is disabled by Rook 1.21 on
// Ceph 20 anyway.
func TestCephClusterObject(t *testing.T) {
	plan := rookPlan{Mons: 3, Mgrs: 2, PoolSize: 3}
	cluster := cephClusterObject(plan, RookSettings{}, "quay.io/ceph/ceph:v20.2.4")

	if cluster.GetNamespace() != "rook-ceph" || cluster.GetName() != "rook-ceph" {
		t.Errorf("CephCluster %s/%s, want rook-ceph/rook-ceph", cluster.GetNamespace(), cluster.GetName())
	}
	for path, want := range map[string]interface{}{
		"spec.cephVersion.image":                     "quay.io/ceph/ceph:v20.2.4",
		"spec.dataDirHostPath":                       "/var/lib/rook",
		"spec.mon.count":                             int64(3),
		"spec.mon.allowMultiplePerNode":              false,
		"spec.mgr.count":                             int64(2),
		"spec.storage.useAllNodes":                   true,
		"spec.storage.useAllDevices":                 true,
		"spec.disruptionManagement.managePodBudgets": true,
	} {
		if got := fieldAt(t, cluster.Object, path); got != want {
			t.Errorf("%s = %#v, want %#v", path, got, want)
		}
	}
	ciphers, _, _ := unstructured.NestedStringSlice(cluster.Object, "spec", "security", "cephx", "allowedCiphers")
	if len(ciphers) != 1 || ciphers[0] != "aes256k" {
		t.Errorf("allowedCiphers %v, want [aes256k]", ciphers)
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(cluster.Object, "spec", "mgr", "modules"); found {
		t.Error("spec.mgr.modules is set, want no module list")
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(cluster.Object, "spec", "storage", "deviceFilter"); found {
		t.Error("deviceFilter set without a filter in the settings")
	}

	filtered := cephClusterObject(plan, RookSettings{DeviceFilter: "^sdb$"}, "quay.io/ceph/ceph:v20.2.4")
	for path, want := range map[string]interface{}{
		"spec.storage.useAllDevices": false,
		"spec.storage.deviceFilter":  "^sdb$",
	} {
		if got := fieldAt(t, filtered.Object, path); got != want {
			t.Errorf("with a device filter: %s = %#v, want %#v", path, got, want)
		}
	}
}

// With named nodes the CephCluster takes only their devices, one OSD each:
// Rook's useAllNodes and useAllDevices off, no deviceFilter, and the nodes
// as Rook's storage.nodes.
func TestCephClusterObject_NamedNodes(t *testing.T) {
	settings := RookSettings{Nodes: []RookNodeDevices{
		{Name: "kube-a", Devices: []string{"/dev/vg_data/ceph0"}},
		{Name: "kube-b", Devices: []string{"/dev/sdb", "/dev/disk/by-id/nvme-x"}},
	}}
	cluster := cephClusterObject(rookPlan{Mons: 3, Mgrs: 2, PoolSize: 2}, settings, "quay.io/ceph/ceph:v20.2.4")
	storage, _, _ := unstructured.NestedMap(cluster.Object, "spec", "storage")
	want := map[string]interface{}{
		"useAllNodes":   false,
		"useAllDevices": false,
		"config":        map[string]interface{}{"osdsPerDevice": "1"},
		"nodes": []interface{}{
			map[string]interface{}{"name": "kube-a", "devices": []interface{}{
				map[string]interface{}{"name": "/dev/vg_data/ceph0"},
			}},
			map[string]interface{}{"name": "kube-b", "devices": []interface{}{
				map[string]interface{}{"name": "/dev/sdb"},
				map[string]interface{}{"name": "/dev/disk/by-id/nvme-x"},
			}},
		},
	}
	if !reflect.DeepEqual(storage, want) {
		t.Errorf("spec.storage = %#v\nwant %#v", storage, want)
	}
}

// fieldAt reads a field of an unstructured object by its dotted path.
func fieldAt(t *testing.T, obj map[string]interface{}, path string) interface{} {
	t.Helper()
	v, found, err := unstructured.NestedFieldNoCopy(obj, strings.Split(path, ".")...)
	if err != nil || !found {
		t.Fatalf("%s: found %t, %v", path, found, err)
	}
	return v
}
