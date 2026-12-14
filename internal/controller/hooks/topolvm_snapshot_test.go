package hooks

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// topolvmSeedEnvtest is the package's envtest with the topolvm-system
// namespace, without TopoLVM's VolumeSnapshotClass or the seed record:
// other tests run the TopoLVM hook's Sync on the shared API server, with
// the snapshot API at times. Both are deleted again when the test ends.
func topolvmSeedEnvtest(t *testing.T) client.Client {
	t.Helper()
	c, _ := envtestClient(t)
	ctx := context.Background()
	if err := client.IgnoreAlreadyExists(c.Create(ctx,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: topolvmNamespace}})); err != nil {
		t.Fatal(err)
	}
	forget := func() {
		record := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: topolvmNamespace, Name: topolvmSeedRecord}}
		_ = c.Delete(context.Background(), record)
		_ = c.Delete(context.Background(), newObject(snapshotAPIVersion, snapshotClassKind, "", topolvmSnapshotClassName))
	}
	forget()
	t.Cleanup(forget)
	return c
}

func syncTopolvm(t *testing.T, c client.Client) {
	t.Helper()
	if _, err := NewTopolvmHook(c, logr.Discard()).Sync(context.Background(), k4allv1alpha1.ComponentSpec{},
		k4allv1alpha1.ClusterConfigSpec{}); err != nil {
		t.Fatalf("Sync: %v", err)
	}
}

func topolvmSeedRecordData(t *testing.T, c client.Client) map[string]string {
	t.Helper()
	record := &corev1.ConfigMap{}
	err := c.Get(context.Background(), types.NamespacedName{Namespace: topolvmNamespace, Name: topolvmSeedRecord}, record)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return record.Data
}

// gpillon/k4all#134: without a VolumeSnapshotClass of topolvm.io, volumes
// of k4all's default class cannot be snapshotted, and Velero has none to
// take. Once the snapshot API is served, the hook creates
// topolvm-provisioner-snapshot once, labelled for Velero, as a seed: an
// admin's change stays, and one the admin deleted is not created again.
// Before the API is served nothing is created, or recorded.
func TestTopolvmHook_SeedsTheVolumeSnapshotClassOnce(t *testing.T) {
	c := topolvmSeedEnvtest(t)
	syncTopolvm(t, c)
	if data := topolvmSeedRecordData(t, c); data != nil {
		t.Fatalf("seed record %v without the snapshot API, want none", data)
	}

	withOptionalAPIs(t, c)
	c, _ = envtestClient(t) // maps the snapshot API
	syncTopolvm(t, c)
	vsc := getObject(t, c, snapshotAPIVersion, snapshotClassKind, "", topolvmSnapshotClassName)
	isSeed(t, vsc)
	if driver, _, _ := unstructured.NestedString(vsc.Object, "driver"); driver != topolvmDriver {
		t.Errorf("driver %q, want %s", driver, topolvmDriver)
	}
	if policy, _, _ := unstructured.NestedString(vsc.Object, "deletionPolicy"); policy != reclaimDelete {
		t.Errorf("deletionPolicy %q, want Delete", policy)
	}
	if got := vsc.GetLabels()[veleroSnapshotClassLabel]; got != annotationTrue {
		t.Errorf("label %s=%q, want true: Velero takes the class by it", veleroSnapshotClassLabel, got)
	}
	key := seedKey(snapshotClassKind, topolvmSnapshotClassName)
	if got := topolvmSeedRecordData(t, c)[key]; !strings.HasPrefix(got, seedCreated+" ") {
		t.Errorf("seed record %s = %q, want created", key, got)
	}

	vsc.Object["deletionPolicy"] = reclaimRetain
	if err := c.Update(context.Background(), vsc, client.FieldOwner("kubectl-edit")); err != nil {
		t.Fatal(err)
	}
	syncTopolvm(t, c)
	vsc = getObject(t, c, snapshotAPIVersion, snapshotClassKind, "", topolvmSnapshotClassName)
	if policy, _, _ := unstructured.NestedString(vsc.Object, "deletionPolicy"); policy != reclaimRetain {
		t.Errorf("deletionPolicy %q after Sync, want the admin's Retain", policy)
	}

	deleteObject(t, c, vsc)
	syncTopolvm(t, c)
	isGone(t, c, newObject(snapshotAPIVersion, snapshotClassKind, "", topolvmSnapshotClassName))
}

// The snapshot API can go while TopoLVM stays (its CRDs deleted by hand:
// k4all keeps them), and the class goes with it. The record of it is
// dropped then, and the class is created again, as a seed, once the API is
// back: a backup of the default class needs it.
func TestTopolvmHook_SeedsTheClassAgainWhenTheSnapshotAPIComesBack(t *testing.T) {
	c := topolvmSeedEnvtest(t)
	_, cfg := envtestClient(t)
	opts := envtest.CRDInstallOptions{
		Paths:              []string{filepath.Join("testdata", "crds", "snapshot.storage.k8s.io_volumesnapshotclasses.yaml")},
		ErrorIfPathMissing: true,
	}
	install := func() client.Client {
		t.Helper()
		if _, err := envtest.InstallCRDs(cfg, opts); err != nil {
			t.Fatalf("install the VolumeSnapshotClass CRD: %v", err)
		}
		c, _ := envtestClient(t)
		return c
	}
	uninstall := func() client.Client {
		t.Helper()
		if err := envtest.UninstallCRDs(cfg, opts); err != nil {
			t.Fatalf("uninstall the VolumeSnapshotClass CRD: %v", err)
		}
		crd := newObject("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", "volumesnapshotclasses.snapshot.storage.k8s.io")
		err := wait.PollUntilContextTimeout(context.Background(), 100*time.Millisecond, time.Minute, true,
			func(ctx context.Context) (bool, error) {
				return apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(crd), crd)), nil
			})
		if err != nil {
			t.Fatalf("CRD still there: %v", err)
		}
		c, _ := envtestClient(t)
		return c
	}
	t.Cleanup(func() { _ = envtest.UninstallCRDs(cfg, opts) })
	key := seedKey(snapshotClassKind, topolvmSnapshotClassName)

	c = install()
	syncTopolvm(t, c)
	isSeed(t, getObject(t, c, snapshotAPIVersion, snapshotClassKind, "", topolvmSnapshotClassName))

	c = uninstall()
	syncTopolvm(t, c)
	if rec, ok := topolvmSeedRecordData(t, c)[key]; ok {
		t.Fatalf("seed record %s = %q once the snapshot API is gone, want it dropped", key, rec)
	}

	c = install()
	syncTopolvm(t, c)
	isSeed(t, getObject(t, c, snapshotAPIVersion, snapshotClassKind, "", topolvmSnapshotClassName))
	if rec := topolvmSeedRecordData(t, c)[key]; !strings.HasPrefix(rec, seedCreated+" ") {
		t.Errorf("seed record %s = %q, want created again", key, rec)
	}
}

// A class of that name already there (made by hand from TopoLVM's docs) is
// recorded as found and left as it is.
func TestTopolvmHook_LeavesAVolumeSnapshotClassFound(t *testing.T) {
	c := topolvmSeedEnvtest(t)
	withOptionalAPIs(t, c)
	c, _ = envtestClient(t)
	mine := newObject(snapshotAPIVersion, snapshotClassKind, "", topolvmSnapshotClassName)
	mine.Object["driver"] = topolvmDriver
	mine.Object["deletionPolicy"] = reclaimRetain
	if err := c.Create(context.Background(), mine, client.FieldOwner("kubectl-create")); err != nil {
		t.Fatal(err)
	}
	syncTopolvm(t, c)
	got := getObject(t, c, snapshotAPIVersion, snapshotClassKind, "", topolvmSnapshotClassName)
	if policy, _, _ := unstructured.NestedString(got.Object, "deletionPolicy"); policy != reclaimRetain || len(got.GetLabels()) > 0 {
		t.Errorf("the admin's class changed: deletionPolicy %q, labels %v", policy, got.GetLabels())
	}
	key := seedKey(snapshotClassKind, topolvmSnapshotClassName)
	if rec := topolvmSeedRecordData(t, c)[key]; !strings.HasPrefix(rec, seedFound+" ") {
		t.Errorf("seed record %s = %q, want found", key, rec)
	}
}

// The VolumeSnapshotClasses k4all creates for its other classes carry
// Velero's label from the start (D7): ceph-rbd's, CephFS's and nfs's.
func TestSnapshotClasses_CarryVelerosLabel(t *testing.T) {
	for _, vsc := range []*unstructured.Unstructured{cephSnapshotClass(), cephFSSnapshotClass(), topolvmSnapshotClass()} {
		if got := vsc.GetLabels()[veleroSnapshotClassLabel]; got != annotationTrue {
			t.Errorf("%s: label %s=%q, want true", vsc.GetName(), veleroSnapshotClassLabel, got)
		}
	}
}
