package controller

import (
	"fmt"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The named OSD devices of features.rook.storage.nodes (gpillon/k4all#120).

// rookOnNamed is rookOn with storage.nodes naming each node of named with
// its devices.
func rookOnNamed(smallCluster string, named map[string][]string, order ...string) k4allv1alpha1.ClusterConfig {
	config := rookOn(smallCluster)
	storage := &k4allv1alpha1.RookStorage{}
	for _, name := range order {
		node := k4allv1alpha1.RookStorageNode{Name: name}
		for _, device := range named[name] {
			node.Devices = append(node.Devices, k4allv1alpha1.RookDevice{Name: device})
		}
		storage.Nodes = append(storage.Nodes, node)
	}
	config.Spec.Features.Rook.Storage = storage
	return config
}

// withStorageNodes gives cluster the spec.storage of named nodes, as k4all
// renders it, each node with devices devices.
func withStorageNodes(cluster *unstructured.Unstructured, devices map[string]int, order ...string) *unstructured.Unstructured {
	nodes := make([]interface{}, 0, len(order))
	for _, name := range order {
		list := make([]interface{}, 0, devices[name])
		for i := range devices[name] {
			list = append(list, map[string]interface{}{"name": fmt.Sprintf("/dev/vg_data/ceph%d", i)})
		}
		nodes = append(nodes, map[string]interface{}{"name": name, "devices": list})
	}
	cluster.Object["spec"] = map[string]interface{}{"storage": map[string]interface{}{
		"useAllNodes": false, "useAllDevices": false, "nodes": nodes,
	}}
	return cluster
}

// osdDeployment is the Deployment Rook runs OSD id with, pinned to the node
// whose hostname label is host.
func osdDeployment(id int, host string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "rook-ceph",
			Name:      fmt.Sprintf("rook-ceph-osd-%d", id),
			Labels:    map[string]string{"app": "rook-ceph-osd", "ceph-osd-id": fmt.Sprint(id)},
		},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			NodeSelector: map[string]string{corev1.LabelHostname: host},
		}}},
	}
}

// hostnameNode is a node whose hostname label differs from its name, as
// Rook pins OSDs by the label.
func hostnameNode(name, host string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{corev1.LabelHostname: host}}}
}

// A named node the cluster does not have, or whose taint keeps Rook's pods
// away: k4all creates nothing, and RookReady says which node and why. It
// waits on a person (or on the node joining): not polled.
func TestRookReady_NamedNodesTheClusterCannotUse(t *testing.T) {
	tainted := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-1"},
		Spec: corev1.NodeSpec{Taints: []corev1.Taint{
			{Key: "dedicated", Value: "gpu", Effect: corev1.TaintEffectNoExecute},
		}},
	}
	config := rookOnNamed(k4allv1alpha1.RookSmallClusterAllow, map[string][]string{
		"node-0": {"/dev/vg_data/ceph0"}, "node-9": {"/dev/sdb"}, "gpu-1": {"/dev/sdc"},
	}, "node-0", "node-9", "gpu-1")
	cond, set := rookReady(t, config, rookCephInstalled(k4allv1alpha1.ComponentStateInstalled, ""),
		append(cephNodeObjects(3), tainted)...)

	expectRookReady(t, cond, set, metav1.ConditionFalse, "StorageNodesUnusable",
		"features.rook.storage.nodes: node node-9 is not in the cluster",
		"node gpu-1 has a taint that keeps Rook's pods away (dedicated=gpu:NoExecute)",
		"k4all creates the CephCluster once every named node can hold its OSDs")
	if rookComingUp([]metav1.Condition{cond}) {
		t.Error("RookReady StorageNodesUnusable is polled; it waits on a person or a node")
	}
}

// Fewer than 3 named nodes with smallCluster Refuse: not enough OSD hosts
// for 3 replicas, whatever the cluster's node count.
func TestRookReady_TooFewNamedNodesWithRefuse(t *testing.T) {
	config := rookOnNamed("", map[string][]string{"node-0": {"/dev/sdb"}, "node-1": {"/dev/sdb"}}, "node-0", "node-1")
	cond, set := rookReady(t, config, rookCephInstalled(k4allv1alpha1.ComponentStateInstalled, ""),
		cephNodeObjects(5)...)

	expectRookReady(t, cond, set, metav1.ConditionFalse, "NotEnoughNodes",
		"Ceph needs 3 OSD hosts", "features.rook.storage.nodes names 2", "smallCluster: Allow")
}

// Usable named nodes: nothing refused, the hook creates the CephCluster.
func TestRookReady_NamedNodesCephClusterNotCreatedYet(t *testing.T) {
	config := rookOnNamed(k4allv1alpha1.RookSmallClusterAllow,
		map[string][]string{"node-0": {"/dev/vg_data/ceph0"}}, "node-0")
	cond, set := rookReady(t, config, rookCephInstalled(k4allv1alpha1.ComponentStateInstalled, ""),
		cephNodeObjects(1)...)

	expectRookReady(t, cond, set, metav1.ConditionFalse, "CephClusterPending", "rook-ceph/rook-ceph")
}

// Once Rook reports the CephCluster Ready, RookReady compares each node of
// its storage.nodes with the OSDs Rook runs there: a named device that gave
// no OSD (Rook's prepare job refused it: no such logical volume, a
// signature on it) is False, with the node and its prepare job, whatever the
// health. Rook pins OSDs and names the job by the node's hostname label.
func TestRookReady_NamedDeviceThatGaveNoOSD(t *testing.T) {
	cluster := withStorageNodes(cephCluster("Ready", "Cluster created successfully", "HEALTH_WARN", map[string]string{
		"TOO_FEW_OSDS": "OSD count 2 < osd_pool_default_size 3",
	}), map[string]int{"kube-a": 1, "kube-b": 2, "kube-c": 1}, "kube-a", "kube-b", "kube-c")
	objects := []client.Object{
		hostnameNode("kube-a", "kube-a"),
		hostnameNode("kube-b", "host-b"),
		hostnameNode("kube-c", "kube-c"),
		seedRecord("created"), cluster,
		osdDeployment(0, "kube-a"),
		osdDeployment(1, "host-b"),
	}
	cond, set := rookReady(t, rookOn(""), rookCephInstalled(k4allv1alpha1.ComponentStateInstalled, ""), objects...)

	expectRookReady(t, cond, set, metav1.ConditionFalse, "NamedDevicesWithoutOSD",
		"node kube-b: 1 of 2 named devices turned into an OSD; see the rook-ceph-osd-prepare-host-b log; "+
			"node kube-c: 0 of 1 named devices turned into an OSD; see the rook-ceph-osd-prepare-kube-c log. "+
			"CephCluster rook-ceph/rook-ceph: Ready, HEALTH_WARN: TOO_FEW_OSDS")
	if rookComingUp([]metav1.Condition{cond}) {
		t.Error("RookReady NamedDevicesWithoutOSD is polled; it waits on a person")
	}
}

// Every named device an OSD: the health decides, as without storage.nodes.
// Before Rook reports Ready its prepare jobs may still be at work: no
// comparison. A CephCluster on every node (useAllNodes) names no device.
func TestRookReady_NamedDevicesAllOSDs(t *testing.T) {
	nodes := []client.Object{hostnameNode("kube-a", "kube-a"), hostnameNode("kube-b", "kube-b")}
	for _, tc := range []struct {
		name    string
		cluster *unstructured.Unstructured
		osds    []client.Object
		status  metav1.ConditionStatus
		reason  string
	}{
		{"one OSD per named device",
			withStorageNodes(cephCluster("Ready", "", "HEALTH_OK", nil), map[string]int{"kube-a": 1, "kube-b": 2}, "kube-a", "kube-b"),
			[]client.Object{osdDeployment(0, "kube-a"), osdDeployment(1, "kube-b"), osdDeployment(2, "kube-b")},
			metav1.ConditionTrue, "CephHealthOK"},
		{"prepare jobs at work",
			withStorageNodes(cephCluster("Progressing", "Configuring Ceph OSDs", "", nil), map[string]int{"kube-a": 1}, "kube-a"),
			nil, metav1.ConditionFalse, "CephClusterProgressing"},
		{"every node, every device", cephCluster("Ready", "", "HEALTH_OK", nil),
			nil, metav1.ConditionTrue, "CephHealthOK"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := append(append([]client.Object{seedRecord("created"), tc.cluster}, nodes...), tc.osds...)
			cond, set := rookReady(t, rookOn(""), rookCephInstalled(k4allv1alpha1.ComponentStateInstalled, ""), objects...)
			expectRookReady(t, cond, set, tc.status, tc.reason)
		})
	}
}

// The API server refuses storage.nodes with deviceFilter (CEL), a device
// path that is not one, a node with no device, and more than 64 nodes or 32
// devices of one node; a node named twice is a duplicate of the map list.
func TestClusterConfigAPI_RookStorageNodes(t *testing.T) {
	c := envtestClient(t)
	newConfig := func() *unstructured.Unstructured {
		obj := minimalClusterConfig("")
		obj.SetGenerateName("rook-storage-nodes-")
		return obj
	}
	storage := func(fields map[string]interface{}) apiField {
		return apiField{append(append([]string{}, rookPath...), "storage"), fields}
	}
	node := func(name string, devices ...string) interface{} {
		list := make([]interface{}, 0, len(devices))
		for _, d := range devices {
			list = append(list, map[string]interface{}{"name": d})
		}
		return map[string]interface{}{"name": name, "devices": list}
	}
	nodes := func(n ...interface{}) map[string]interface{} {
		return map[string]interface{}{"nodes": n}
	}
	manyNodes := func(n int) map[string]interface{} {
		list := make([]interface{}, 0, n)
		for i := range n {
			list = append(list, node(fmt.Sprintf("node-%d", i), "/dev/sdb"))
		}
		return nodes(list...)
	}
	manyDevices := func(n int) map[string]interface{} {
		devices := make([]string, 0, n)
		for i := range n {
			devices = append(devices, fmt.Sprintf("/dev/vg_data/ceph%d", i))
		}
		return nodes(node("node-a", devices...))
	}
	checkAPICases(t, c, newConfig, []apiCase{
		{name: "a logical volume", field: storage(nodes(node("kube-a", "/dev/vg_data/ceph0")))},
		{name: "by-id, by-path and a disk", field: storage(nodes(
			node("kube-a", "/dev/disk/by-id/nvme-Samsung_SSD_980_1TB_S64ANS0T", "/dev/disk/by-path/pci-0000:01:00.0-nvme-1"),
			node("kube-b", "/dev/sdb", "/dev/mapper/vg_data-ceph0+x"),
		))},
		{name: "a device filter alone", field: storage(map[string]interface{}{"deviceFilter": "^sdb$"})},
		{
			name:    "deviceFilter and nodes",
			field:   storage(map[string]interface{}{"deviceFilter": "^sdb$", "nodes": nodes(node("kube-a", "/dev/sdb"))["nodes"]}),
			refused: "deviceFilter and nodes are exclusive",
		},
		{name: "a path outside /dev", field: storage(nodes(node("kube-a", "/mnt/ceph0"))), refused: "should match"},
		{name: "a device name without /dev", field: storage(nodes(node("kube-a", "sdb"))), refused: "should match"},
		{name: "a path with a space", field: storage(nodes(node("kube-a", "/dev/vg data/ceph0"))), refused: "should match"},
		{name: "a node with no device", field: storage(nodes(node("kube-a"))), refused: "should have at least 1 items"},
		{name: "a node without its name", field: storage(nodes(map[string]interface{}{
			"devices": []interface{}{map[string]interface{}{"name": "/dev/sdb"}},
		})), refused: "Required value"},
		{name: "a node named twice", field: storage(nodes(node("kube-a", "/dev/sdb"), node("kube-a", "/dev/sdc"))),
			refused: "Duplicate value"},
		{name: "64 nodes", field: storage(manyNodes(64))},
		{name: "65 nodes", field: storage(manyNodes(65)), refused: "must have at most 64 items"},
		{name: "32 devices", field: storage(manyDevices(32))},
		{name: "33 devices", field: storage(manyDevices(33)), refused: "must have at most 32 items"},
	})
}
