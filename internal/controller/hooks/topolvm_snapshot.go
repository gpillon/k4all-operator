package hooks

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The VolumeSnapshotClass of TopoLVM (gpillon/k4all#134), so that volumes
// of k4all's default StorageClass can be snapshotted, by KubeVirt, CDI and
// Velero. TopoLVM snapshots are thin LVM snapshots, in the thin pool of the
// volume (k4all's device class default is thin: thin-pool in vg_data, which
// TopoLVM needs for snapshots), on the node of the volume: they go with that
// node's disk, so they are not a backup by themselves, and a volume made
// from one is made on the same node only (TopoLVM v0.42.1
// docs/limitations.md). A backup copies the snapshot's data out of the
// cluster (Velero's SnapshotAndCopy). TopoLVM's chart runs the
// csi-snapshotter sidecar (snapshot.enabled, true by default).
const (
	topolvmSnapshotClassName = "topolvm-provisioner-snapshot"
	topolvmDriver            = "topolvm.io"

	// topolvmSeedRecord is the ConfigMap, in topolvm-system, that records
	// the objects the TopoLVM hook created or found ("<kind>.<name>" to
	// "created" or "found" and the time), as the Rook hook's. Deleting the
	// entry lets k4all create the object again.
	topolvmSeedRecord = "k4all-topolvm-seeds"

	// veleroSnapshotClassLabel marks the VolumeSnapshotClass Velero takes
	// for a CSI driver, whatever its value (Velero v1.19.0,
	// pkg/util/csi/volume_snapshot.go GetVolumeSnapshotClassForStorageClass).
	// The classes k4all creates carry it from the start; Cellar marks
	// others.
	veleroSnapshotClassLabel = "velero.io/csi-volumesnapshot-class"
)

// veleroSnapshotClassLabels are the labels of a VolumeSnapshotClass k4all
// creates, with extra ones.
func veleroSnapshotClassLabels(extra map[string]string) map[string]interface{} {
	labels := map[string]interface{}{veleroSnapshotClassLabel: annotationTrue}
	for k, v := range extra {
		labels[k] = v
	}
	return labels
}

// topolvmSnapshotClass is TopoLVM's VolumeSnapshotClass: Delete, as Velero's
// data movement needs (a Retain class does not keep the snapshot either).
func topolvmSnapshotClass() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": snapshotAPIVersion,
		"kind":       snapshotClassKind,
		"metadata": map[string]interface{}{
			"name":   topolvmSnapshotClassName,
			"labels": veleroSnapshotClassLabels(nil),
		},
		"driver":         topolvmDriver,
		"deletionPolicy": "Delete",
	}}
}

// seedSnapshotClass creates TopoLVM's VolumeSnapshotClass once, when the
// cluster serves the snapshot API, as the seed manager: from then on it is
// the admins'. One found there is recorded and left alone; one an admin
// deleted is not created again while the API is served. TopoLVM stays when
// the snapshot API goes (its CRDs deleted by hand: k4all keeps them), and
// the class goes with it: the record of it is dropped then, so the class
// is created again when the API comes back.
func (h *TopolvmHook) seedSnapshotClass(ctx context.Context) error {
	record := &corev1.ConfigMap{}
	err := h.client.Get(ctx, types.NamespacedName{Namespace: topolvmNamespace, Name: topolvmSeedRecord}, record)
	switch {
	case apierrors.IsNotFound(err):
		record = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Namespace: topolvmNamespace,
			Name:      topolvmSeedRecord,
			Labels:    map[string]string{"app.kubernetes.io/managed-by": "k4all-operator"},
		}}
	case err != nil:
		return fmt.Errorf("get the seed record %s/%s: %w", topolvmNamespace, topolvmSeedRecord, err)
	}
	key := seedKey(snapshotClassKind, topolvmSnapshotClassName)
	served, err := snapshotClassesServed(ctx, h.client)
	if err != nil {
		return err
	}
	_, done := record.Data[key]
	switch {
	case !served && done:
		patch := client.MergeFrom(record.DeepCopy())
		delete(record.Data, key)
		if err := h.client.Patch(ctx, record, patch); err != nil {
			return fmt.Errorf("drop %s from the seed record: %w", key, err)
		}
		h.log.Info("snapshot API gone, and the VolumeSnapshotClass with it: it is created again when the API is back",
			"name", topolvmSnapshotClassName)
		return nil
	case !served:
		h.log.V(1).Info("snapshot API not served: no VolumeSnapshotClass yet", "name", topolvmSnapshotClassName)
		return nil
	case done:
		return nil
	}
	how := seedCreated
	err = h.client.Create(ctx, topolvmSnapshotClass(), client.FieldOwner(seedFieldManager))
	switch {
	case meta.IsNoMatchError(err):
		return nil // gone since the list
	case apierrors.IsAlreadyExists(err):
		how = seedFound
	case err != nil:
		return fmt.Errorf("create VolumeSnapshotClass %s: %w", topolvmSnapshotClassName, err)
	default:
		h.log.Info("created", "kind", snapshotClassKind, "name", topolvmSnapshotClassName)
	}
	value := how + " " + h.now().UTC().Format(time.RFC3339)
	if record.ResourceVersion == "" {
		record.Data = map[string]string{key: value}
		if err := h.client.Create(ctx, record); err != nil {
			return fmt.Errorf("create the seed record %s/%s: %w", topolvmNamespace, topolvmSeedRecord, err)
		}
		return nil
	}
	patch := client.MergeFrom(record.DeepCopy())
	if record.Data == nil {
		record.Data = map[string]string{}
	}
	record.Data[key] = value
	if err := h.client.Patch(ctx, record, patch); err != nil {
		return fmt.Errorf("record %s in the seed record: %w", key, err)
	}
	return nil
}

// snapshotClassesServed tells whether the cluster serves VolumeSnapshotClasses:
// a List of a kind not served fails (kindNotServed), one served lists, empty
// or not. A Get cannot tell: its 404 is also an object not there.
func snapshotClassesServed(ctx context.Context, c client.Client) (bool, error) {
	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion(snapshotAPIVersion)
	list.SetKind(snapshotClassKind + "List")
	err := c.List(ctx, list, client.Limit(1))
	switch {
	case err == nil:
		return true, nil
	case kindNotServed(err):
		return false, nil
	}
	return false, fmt.Errorf("list VolumeSnapshotClasses: %w", err)
}
