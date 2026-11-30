package hooks

import (
	"context"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The seeds and owned fields of k4all v2.7.2 (gpillon/k4all#122): the
// crash collector, the .mgr pool, CephFS, monitoring.

// rookConfig is features.rook on, with smallCluster Allow, and its
// filesystem and monitoring as given.
func rookConfig(filesystem *bool, monitoring *k4allv1alpha1.RookMonitoring) k4allv1alpha1.ClusterConfigSpec {
	rook := &k4allv1alpha1.RookConfig{
		Enabled: true, SmallCluster: k4allv1alpha1.RookSmallClusterAllow, Monitoring: monitoring,
	}
	if filesystem != nil {
		rook.Filesystem = &k4allv1alpha1.RookFilesystem{Enabled: filesystem}
	}
	return k4allv1alpha1.ClusterConfigSpec{Features: k4allv1alpha1.FeaturesConfig{Rook: rook}}
}

func syncRookWith(t *testing.T, c client.Client, config k4allv1alpha1.ClusterConfigSpec) {
	t.Helper()
	if _, err := NewRookHook(c, logr.Discard()).Sync(context.Background(), rookSpec, config); err != nil {
		t.Fatalf("Sync: %v", err)
	}
}

// seedRecordData is the seed record, each value without its time.
func seedRecordData(t *testing.T, c client.Client) map[string]string {
	t.Helper()
	record := &corev1.ConfigMap{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: rookNamespace, Name: seedRecordName}, record); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for k, v := range record.Data {
		out[k], _, _ = strings.Cut(v, " ")
	}
	return out
}

// isThere tells whether the cluster has obj.
func isThere(t *testing.T, c client.Client, obj client.Object) bool {
	t.Helper()
	err := c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

// The seed on a fresh single node, smallCluster Allow: the CephCluster with
// the crash collector on, vm-pool and builtin-mgr with one replica, CephFS
// with the CephCluster, each recorded once; the seed record's keys say so.
// On 3 nodes builtin-mgr is not needed, and recorded as skipped.
func TestRookHook_TheSeedRecordKeys(t *testing.T) {
	c := rookEnvtest(t)
	rookNodes(t, c, 1)
	forgetRook(t, c)

	syncRookWith(t, c, rookConfig(nil, nil))

	want := map[string]string{
		"cephcluster.rook-ceph":     seedCreated,
		"cephblockpool.vm-pool":     seedCreated,
		"storageclass.ceph-rbd":     seedCreated,
		"cephblockpool.builtin-mgr": seedCreated,
		"filesystem":                filesystemWithCluster,
		"cephfilesystem.cephfs":     seedCreated,
		"storageclass.ceph-cephfs":  seedCreated,
		"crashCollector":            crashCollectorRelease,
	}
	if got := seedRecordData(t, c); !reflect.DeepEqual(got, want) {
		t.Errorf("seed record %v\nwant %v", got, want)
	}
	cluster := getCephCluster(t, c)
	if crash, _, _ := unstructured.NestedMap(cluster.Object, "spec", "crashCollector"); !reflect.DeepEqual(crash,
		map[string]interface{}{"disable": false, "daysToRetain": int64(30)}) {
		t.Errorf("crashCollector %v, want on, 30 days", crash)
	}
	mgr := getObject(t, c, cephAPIVersion, cephBlockPoolKind, rookNamespace, cephMgrPoolName)
	isSeed(t, mgr)
	for path, want := range map[string]interface{}{
		"spec.name":                              ".mgr",
		"spec.failureDomain":                     "host",
		"spec.replicated.size":                   int64(1),
		"spec.replicated.requireSafeReplicaSize": false,
	} {
		if got := fieldAt(t, mgr.Object, path); got != want {
			t.Errorf("builtin-mgr %s = %#v, want %#v", path, got, want)
		}
	}
	fs := getObject(t, c, cephAPIVersion, cephFilesystemKind, rookNamespace, cephFSName)
	isSeed(t, fs)
	for path, want := range map[string]interface{}{
		"spec.metadataPool.replicated.size":                   int64(1),
		"spec.metadataPool.replicated.requireSafeReplicaSize": false,
		"spec.preserveFilesystemOnDelete":                     true,
		"spec.metadataServer.activeCount":                     int64(1),
		"spec.metadataServer.activeStandby":                   true,
		"spec.metadataServer.priorityClassName":               "system-cluster-critical",
		"spec.metadataServer.resources.limits.memory":         "1Gi",
	} {
		if got := fieldAt(t, fs.Object, path); got != want {
			t.Errorf("CephFilesystem %s = %#v, want %#v", path, got, want)
		}
	}
	// The MDS on two nodes when they can, as Rook's CRD keeps it.
	if got, _, _ := unstructured.NestedMap(fs.Object, "spec", "metadataServer", "placement", "podAntiAffinity"); !reflect.DeepEqual(got,
		mdsAntiAffinity()) {
		t.Errorf("CephFilesystem MDS podAntiAffinity %v\nwant %v", got, mdsAntiAffinity())
	}
	class := &storagev1.StorageClass{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: cephFSStorageClassName}, class); err != nil {
		t.Fatal(err)
	}
	if class.Provisioner != cephFSDriver || class.Parameters["pool"] != "cephfs-data0" || class.Parameters["fsName"] != "cephfs" ||
		class.Parameters["mounter"] != "kernel" || !strings.Contains(class.Annotations["description"], "the same SELinux level") {
		t.Errorf("ceph-cephfs %s %v %v", class.Provisioner, class.Parameters, class.Annotations)
	}

	// Again: nothing new, nothing created twice.
	syncRookWith(t, c, rookConfig(nil, nil))
	if got := seedRecordData(t, c); !reflect.DeepEqual(got, want) {
		t.Errorf("after a second Sync: seed record %v\nwant %v", got, want)
	}
}

func TestRookHook_NoMgrPoolFromThreeReplicas(t *testing.T) {
	c := rookEnvtest(t)
	rookNodes(t, c, 3)
	forgetRook(t, c)

	syncRookWith(t, c, rookConfig(nil, nil))

	if how := seedRecordData(t, c)["cephblockpool.builtin-mgr"]; how != seedSkipped {
		t.Errorf("builtin-mgr recorded %q, want skipped", how)
	}
	if isThere(t, c, newObject(cephAPIVersion, cephBlockPoolKind, rookNamespace, cephMgrPoolName)) {
		t.Error("builtin-mgr created on 3 nodes")
	}
}

// existingCephCluster is a CephCluster k4all created before v2.7.2: the seed
// of then (crash collector off), recorded as created with its pool and
// class, and no entry of v2.7.2.
func existingCephCluster(t *testing.T, c client.Client) {
	t.Helper()
	ctx := context.Background()
	old := cephClusterObject(rookPlan{Mons: 1, Mgrs: 1, PoolSize: 1}, RookSettings{}, rookSpec.Image)
	if err := unstructured.SetNestedField(old.Object, map[string]interface{}{"disable": true}, "spec", "crashCollector"); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, old, client.FieldOwner(seedFieldManager)); err != nil {
		t.Fatal(err)
	}
	record := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: rookNamespace, Name: seedRecordName},
		Data: map[string]string{
			"cephcluster.rook-ceph": "created 2026-11-20T00:00:00Z",
			"cephblockpool.vm-pool": "created 2026-11-20T00:00:00Z",
			"storageclass.ceph-rbd": "created 2026-11-20T00:00:00Z",
		},
	}
	if err := c.Create(ctx, record); err != nil {
		t.Fatal(err)
	}
}

// A CephCluster k4all created before v2.7.2, its crash collector as seeded:
// turned on once, by the seed manager (k4all owns no field there). An
// admin's later choice stays.
func TestRookHook_TurnsTheCrashCollectorOnOnce(t *testing.T) {
	c := rookEnvtest(t)
	rookNodes(t, c, 1)
	forgetRook(t, c)
	existingCephCluster(t, c)

	syncRookWith(t, c, rookConfig(nil, nil))

	cluster := getCephCluster(t, c)
	if crash, _, _ := unstructured.NestedMap(cluster.Object, "spec", "crashCollector"); !reflect.DeepEqual(crash,
		map[string]interface{}{"disable": false, "daysToRetain": int64(30)}) {
		t.Errorf("crashCollector %v, want on, 30 days", crash)
	}
	if !onlyManagerOf(cluster, seedFieldManager, "spec", "crashCollector", "disable") {
		t.Errorf("crashCollector.disable owned by %v, want the seed manager alone", managers(cluster))
	}
	if how := seedRecordData(t, c)["crashCollector"]; how != crashCollectorRelease {
		t.Errorf("seed record crashCollector %q, want %s", how, crashCollectorRelease)
	}

	// The admin turns it off again: it stays off.
	off := cluster.DeepCopy()
	if err := unstructured.SetNestedField(off.Object, true, "spec", "crashCollector", "disable"); err != nil {
		t.Fatal(err)
	}
	if err := c.Patch(context.Background(), off, client.MergeFrom(cluster), client.FieldOwner("cairn")); err != nil {
		t.Fatal(err)
	}
	syncRookWith(t, c, rookConfig(nil, nil))
	if disable, _, _ := unstructured.NestedBool(getCephCluster(t, c).Object, "spec", "crashCollector", "disable"); !disable {
		t.Error("the admin's crashCollector.disable true was undone")
	}
}

// An admin set the crash collector before v2.7.2 (disable true, written by
// their console): the compare-and-set sees another manager, and leaves it.
func TestRookHook_LeavesACrashCollectorAnAdminSet(t *testing.T) {
	c := rookEnvtest(t)
	rookNodes(t, c, 1)
	forgetRook(t, c)
	existingCephCluster(t, c)
	cluster := getCephCluster(t, c)
	set := cluster.DeepCopy()
	if err := unstructured.SetNestedField(set.Object, int64(7), "spec", "crashCollector", "daysToRetain"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(set.Object, false, "spec", "crashCollector", "disable"); err != nil {
		t.Fatal(err)
	}
	if err := c.Patch(context.Background(), set, client.MergeFrom(cluster), client.FieldOwner("cairn")); err != nil {
		t.Fatal(err)
	}
	cluster = getCephCluster(t, c)
	back := cluster.DeepCopy()
	if err := unstructured.SetNestedField(back.Object, true, "spec", "crashCollector", "disable"); err != nil {
		t.Fatal(err)
	}
	if err := c.Patch(context.Background(), back, client.MergeFrom(cluster), client.FieldOwner("cairn")); err != nil {
		t.Fatal(err)
	}

	syncRookWith(t, c, rookConfig(nil, nil))

	crash, _, _ := unstructured.NestedMap(getCephCluster(t, c).Object, "spec", "crashCollector")
	if !reflect.DeepEqual(crash, map[string]interface{}{"disable": true, "daysToRetain": int64(7)}) {
		t.Errorf("crashCollector %v, want the admin's", crash)
	}
	if how := seedRecordData(t, c)["crashCollector"]; how != crashCollectorRelease {
		t.Errorf("seed record crashCollector %q, want %s: it ran, and changed nothing", how, crashCollectorRelease)
	}
}

// A CephCluster created before v2.7.2: absent filesystem creates no CephFS
// (two MDS and two pools at a patch hop is a change nobody asked for);
// false neither; true creates it now, once. builtin-mgr comes on a small
// cluster all the same: that is what it fixes.
func TestRookHook_CephFSOnACephClusterCreatedBefore(t *testing.T) {
	c := rookEnvtest(t)
	rookNodes(t, c, 1)
	forgetRook(t, c)
	existingCephCluster(t, c)
	fs := newObject(cephAPIVersion, cephFilesystemKind, rookNamespace, cephFSName)

	for _, config := range []k4allv1alpha1.ClusterConfigSpec{rookConfig(nil, nil), rookConfig(ptr.To(false), nil)} {
		syncRookWith(t, c, config)
		if isThere(t, c, fs) || isThere(t, c, &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: cephFSStorageClassName}}) {
			t.Fatal("CephFS created on a CephCluster of before v2.7.2")
		}
	}
	record := seedRecordData(t, c)
	if _, ok := record["cephfilesystem.cephfs"]; ok {
		t.Errorf("CephFS recorded %q while not wanted: it could not be created later", record["cephfilesystem.cephfs"])
	}
	if record["cephblockpool.builtin-mgr"] != seedCreated {
		t.Errorf("builtin-mgr recorded %q on a single node, want created", record["cephblockpool.builtin-mgr"])
	}

	syncRookWith(t, c, rookConfig(ptr.To(true), nil))
	if !isThere(t, c, fs) || seedRecordData(t, c)["cephfilesystem.cephfs"] != seedCreated {
		t.Fatal("filesystem.enabled true: no CephFS")
	}
}

// A CephCluster the admin deleted is not created again, and neither is a
// pool or filesystem of it: they would never come up.
func TestRookHook_NoNewSeedWithoutTheCephCluster(t *testing.T) {
	c := rookEnvtest(t)
	rookNodes(t, c, 1)
	forgetRook(t, c)
	existingCephCluster(t, c)
	deleteObject(t, c, newObject(cephAPIVersion, cephClusterKind, rookNamespace, cephClusterName))
	isGone(t, c, newObject(cephAPIVersion, cephClusterKind, rookNamespace, cephClusterName))

	syncRookWith(t, c, rookConfig(ptr.To(true), nil))

	for _, obj := range []client.Object{
		newObject(cephAPIVersion, cephBlockPoolKind, rookNamespace, cephMgrPoolName),
		newObject(cephAPIVersion, cephFilesystemKind, rookNamespace, cephFSName),
	} {
		if isThere(t, c, obj) {
			t.Errorf("%s %s created without the CephCluster", obj.GetObjectKind().GroupVersionKind().Kind, obj.GetName())
		}
	}
}

// An existing builtin-mgr (made by hand) is found, and left as it is.
func TestRookHook_FindsTheMgrPoolMadeByHand(t *testing.T) {
	c := rookEnvtest(t)
	rookNodes(t, c, 1)
	forgetRook(t, c)
	existingCephCluster(t, c)
	byHand := cephMgrPoolObject(rookPlan{PoolSize: 1})
	if err := unstructured.SetNestedField(byHand.Object, "osd", "spec", "failureDomain"); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(context.Background(), byHand, client.FieldOwner("kubectl")); err != nil {
		t.Fatal(err)
	}

	syncRookWith(t, c, rookConfig(nil, nil))

	if how := seedRecordData(t, c)["cephblockpool.builtin-mgr"]; how != seedFound {
		t.Errorf("builtin-mgr recorded %q, want found", how)
	}
	mgr := getObject(t, c, cephAPIVersion, cephBlockPoolKind, rookNamespace, cephMgrPoolName)
	if domain := fieldAt(t, mgr.Object, "spec.failureDomain"); domain != "osd" {
		t.Errorf("failureDomain %v, want the admin's osd", domain)
	}
}

// withMonitoringAPIs installs the Prometheus Operator's ServiceMonitor and
// PrometheusRule CRDs for the test, and removes them when it ends.
func withMonitoringAPIs(t *testing.T, c client.Client) {
	t.Helper()
	_, cfg := envtestClient(t)
	opts := envtest.CRDInstallOptions{Paths: []string{
		filepath.Join("testdata", "crds", "monitoring.coreos.com_servicemonitors.yaml"),
		filepath.Join("testdata", "crds", "monitoring.coreos.com_prometheusrules.yaml"),
	}, ErrorIfPathMissing: true}
	if _, err := envtest.InstallCRDs(cfg, opts); err != nil {
		t.Fatalf("install the monitoring CRDs: %v", err)
	}
	t.Cleanup(func() {
		if err := envtest.UninstallCRDs(cfg, opts); err != nil {
			t.Errorf("uninstall the monitoring CRDs: %v", err)
		}
		for _, name := range []string{"servicemonitors.monitoring.coreos.com", "prometheusrules.monitoring.coreos.com"} {
			crd := newObject("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", name)
			err := wait.PollUntilContextTimeout(context.Background(), 100*time.Millisecond, 30*time.Second, true,
				func(ctx context.Context) (bool, error) {
					return apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(crd), crd)), nil
				})
			if err != nil {
				t.Errorf("CRD %s still there: %v", name, err)
			}
		}
	})
}

// Monitoring turned on, with a Prometheus Operator: k4all owns the
// CephCluster's spec.monitoring.enabled and spec.labels.monitoring (as a map,
// what Cairn reads as k4all's), the rook-ceph value, and the PrometheusRule
// k4all-ceph-alerts with the labels. Turned off: all of it goes, and k4all
// owns the Ceph image alone again.
func TestRookHook_MonitoringOwnedFields(t *testing.T) {
	c := rookEnvtest(t)
	withMonitoringAPIs(t, c)
	rookNodes(t, c, 3)
	forgetRook(t, c)
	ctx := context.Background()
	on := rookConfig(nil, &k4allv1alpha1.RookMonitoring{Enabled: true, Labels: map[string]string{"release": "kube-prometheus-stack"}})
	h := NewRookHook(c, logr.Discard())

	if _, err := h.Sync(ctx, rookSpec, on); err != nil {
		t.Fatal(err)
	}
	cluster := getCephCluster(t, c)
	if enabled := fieldAt(t, cluster.Object, "spec.monitoring.enabled"); enabled != true {
		t.Errorf("spec.monitoring.enabled %v, want true", enabled)
	}
	if labels, _, _ := unstructured.NestedStringMap(cluster.Object, "spec", "labels", "monitoring"); !reflect.DeepEqual(labels,
		map[string]string{"release": "kube-prometheus-stack"}) {
		t.Errorf("spec.labels.monitoring %v", labels)
	}
	owned := ownedFields(t, cluster, ownedFieldManager)
	sort.Strings(owned)
	if want := []string{"spec.cephVersion.image", "spec.labels.monitoring.release", "spec.monitoring.enabled"}; !reflect.DeepEqual(owned, want) {
		t.Errorf("k4all-operator owns %v, want %v", owned, want)
	}
	rules := getObject(t, c, monitoringAPIVersion, prometheusRuleKind, rookNamespace, cephAlertRulesName)
	if rules.GetLabels()["release"] != "kube-prometheus-stack" {
		t.Errorf("PrometheusRule labels %v, want the ClusterConfig's", rules.GetLabels())
	}
	if groups, _, _ := unstructured.NestedSlice(rules.Object, "spec", "groups"); len(groups) < 10 {
		t.Errorf("PrometheusRule with %d groups, want Rook's", len(groups))
	}
	values, err := h.PreInstall(ctx, "rook-ceph", rookSpec, on, map[string]interface{}{})
	if err != nil || fieldAt(t, values, "monitoring.enabled") != true {
		t.Errorf("rook-ceph values %v, %v; want monitoring.enabled true", values, err)
	}
	if inputs, err := h.ClusterInputs(ctx, rookSpec, on); err != nil || inputs != "prometheus-operator=true" {
		t.Errorf("ClusterInputs %q, %v", inputs, err)
	}

	off := rookConfig(nil, nil)
	if _, err := h.Sync(ctx, rookSpec, off); err != nil {
		t.Fatal(err)
	}
	cluster = getCephCluster(t, c)
	if got := ownedFields(t, cluster, ownedFieldManager); !reflect.DeepEqual(got, []string{"spec.cephVersion.image"}) {
		t.Errorf("off: k4all-operator owns %v, want the image alone", got)
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(cluster.Object, "spec", "monitoring", "enabled"); found {
		t.Error("off: spec.monitoring.enabled is still there")
	}
	if labels, _, _ := unstructured.NestedStringMap(cluster.Object, "spec", "labels", "monitoring"); len(labels) > 0 {
		t.Errorf("off: spec.labels.monitoring %v still there", labels)
	}
	if isThere(t, c, newObject(monitoringAPIVersion, prometheusRuleKind, rookNamespace, cephAlertRulesName)) {
		t.Error("off: the PrometheusRule is still there")
	}
	if values, err := h.PreInstall(ctx, "rook-ceph", rookSpec, off, map[string]interface{}{}); err != nil || len(values) != 0 {
		t.Errorf("off: rook-ceph values %v, %v; want none", values, err)
	}
}

// Monitoring turned on without a Prometheus Operator: nothing is created,
// and the condition says what is missing.
func TestRookMonitoring_WithoutAPrometheusOperator(t *testing.T) {
	c := rookEnvtest(t)
	on := rookConfig(nil, &k4allv1alpha1.RookMonitoring{Enabled: true})
	h := NewRookHook(c, logr.Discard())

	values, err := h.PreInstall(context.Background(), "rook-ceph", rookSpec, on, map[string]interface{}{})
	if err != nil || len(values) != 0 {
		t.Errorf("rook-ceph values %v, %v; want none", values, err)
	}
	if err := h.syncAlertRules(context.Background(), rookMonitoring{enabled: true}); err != nil {
		t.Errorf("syncAlertRules without the API: %v", err)
	}
	m, err := ReadRookMonitoring(context.Background(), c, on)
	if err != nil || m.Running || m.Reason != k4allv1alpha1.ReasonPrometheusOperatorMissing ||
		!strings.Contains(m.Message, "install a Prometheus Operator (k4all ships none)") {
		t.Errorf("RookMonitoring %+v, %v", m, err)
	}
	if m, _ := ReadRookMonitoring(context.Background(), c, rookConfig(nil, nil)); m.Reason != k4allv1alpha1.ReasonRookMonitoringDisabled {
		t.Errorf("off: RookMonitoring %+v", m)
	}
}

// The CephFS driver of ceph-csi-drivers runs while the filesystem is wanted,
// or a volume of it exists: the driver never goes while its volumes live;
// and the uninstall of the drivers waits for those volumes. Its Driver
// takes the image set too.
func TestCephCSIDriversHook_TheCephFSDriver(t *testing.T) {
	now := testNow
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-shared"},
		Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
			CSI: &corev1.CSIPersistentVolumeSource{Driver: cephFSDriver, VolumeHandle: "0001-cephfs"},
		}},
	}
	withCluster := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: rookNamespace, Name: seedRecordName},
		Data:       map[string]string{filesystemKey: filesystemWithCluster + " 2026-11-28T12:00:00Z"},
	}
	node := amd64Node("a", "v3", testNow.Add(-time.Hour), "b")
	for name, tc := range map[string]struct {
		filesystem *bool
		objects    []client.Object
		on         bool
	}{
		"true":                                     {filesystem: ptr.To(true), on: true},
		"absent, with a CephCluster of v2.7.2":     {objects: []client.Object{withCluster}, on: true},
		"absent, on a CephCluster of before":       {},
		"false":                                    {filesystem: ptr.To(false), objects: []client.Object{withCluster}},
		"false, with a CephFS volume":              {filesystem: ptr.To(false), objects: []client.Object{pv}, on: true},
		"absent, a CephCluster of before, volumes": {objects: []client.Object{pv}, on: true},
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := cephCSIHook(t, &now, append(tc.objects, node)...)
			config := rookConfig(tc.filesystem, nil)
			values, err := h.PreInstall(context.Background(), CephCSIDriversComponent, cephCSISpec, config, map[string]interface{}{})
			if err != nil {
				t.Fatal(err)
			}
			drivers := imageSets(renderDrivers(t, rookNamespace, values))
			if _, got := drivers[cephFSDriver]; got != tc.on {
				t.Fatalf("CephFS Driver rendered %t, want %t (values %v)", got, tc.on, values)
			}
			if tc.on {
				if drivers[cephFSDriver] != testStandardSet || fieldAt(t, values, "drivers.cephfs.snapshotPolicy") != "volumeSnapshot" {
					t.Errorf("CephFS Driver image set %q, values %v", drivers[cephFSDriver], values)
				}
			}
			inputs, err := h.ClusterInputs(context.Background(), cephCSISpec, config)
			if err != nil || strings.Contains(inputs, "cephfs=on") != tc.on {
				t.Errorf("ClusterInputs %q, %v; want cephfs=on: %t", inputs, err, tc.on)
			}
		})
	}

	h, _ := cephCSIHook(t, &now, pv)
	if reason, err := h.UninstallBlocked(context.Background(), CephCSIDriversComponent); err != nil ||
		!strings.Contains(reason, "PersistentVolume pvc-shared of the CephFS driver exists") {
		t.Errorf("UninstallBlocked = %q, %v; want refused for the CephFS volume", reason, err)
	}
	h, _ = cephCSIHook(t, &now)
	if reason, err := h.UninstallBlocked(context.Background(), CephCSIDriversComponent); err != nil || reason != "" {
		t.Errorf("UninstallBlocked = %q, %v with no volume and no CephCluster", reason, err)
	}
}

// The MDS anti-affinity is preferred, never required: a single node still
// runs the active MDS and its standby-replay. On hostname, for cephfs's MDS.
func TestCephFilesystemMDSAntiAffinityIsPreferred(t *testing.T) {
	anti := mdsAntiAffinity()
	if _, required := anti["requiredDuringSchedulingIgnoredDuringExecution"]; required || len(anti) != 1 {
		t.Fatalf("podAntiAffinity %v, want preferred only", anti)
	}
	terms, _ := anti["preferredDuringSchedulingIgnoredDuringExecution"].([]interface{})
	if len(terms) != 1 {
		t.Fatalf("terms %v", terms)
	}
	term := terms[0].(map[string]interface{})
	affinity := term["podAffinityTerm"].(map[string]interface{})
	selector := affinity["labelSelector"].(map[string]interface{})["matchLabels"]
	if term["weight"] != int64(100) || affinity["topologyKey"] != corev1.LabelHostname ||
		!reflect.DeepEqual(selector, map[string]interface{}{"app": "rook-ceph-mds", "rook_file_system": cephFSName}) {
		t.Errorf("term %v", term)
	}
	placement, _, _ := unstructured.NestedMap(cephFilesystemObject(rookPlan{PoolSize: 1}).Object, "spec", "metadataServer", "placement")
	if !reflect.DeepEqual(placement, map[string]interface{}{"podAntiAffinity": anti}) {
		t.Errorf("placement %v", placement)
	}
}

// The seed is create-only: a CephFilesystem cephfs that was there before
// (as the v0.7.0 release candidates made it, without the placement) is found
// and left as it is, so its MDS do not restart.
func TestRookHook_LeavesTheMDSPlacementOfAFilesystemThereBefore(t *testing.T) {
	c := rookEnvtest(t)
	rookNodes(t, c, 1)
	forgetRook(t, c)
	existingCephCluster(t, c)
	before := cephFilesystemObject(rookPlan{PoolSize: 1})
	unstructured.RemoveNestedField(before.Object, "spec", "metadataServer", "placement")
	if err := c.Create(context.Background(), before, client.FieldOwner(seedFieldManager)); err != nil {
		t.Fatal(err)
	}
	generation := before.GetGeneration()

	syncRookWith(t, c, rookConfig(ptr.To(true), nil))

	fs := getObject(t, c, cephAPIVersion, cephFilesystemKind, rookNamespace, cephFSName)
	if _, found, _ := unstructured.NestedMap(fs.Object, "spec", "metadataServer", "placement"); found || fs.GetGeneration() != generation {
		t.Errorf("the filesystem there before changed: placement found %v, generation %d -> %d", found, generation, fs.GetGeneration())
	}
	if how := seedRecordData(t, c)["cephfilesystem.cephfs"]; how != seedFound {
		t.Errorf("cephfs recorded %q, want found", how)
	}
}
