package hooks

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The CephFS filesystem of the Rook hook's seeds, and the CephFS driver of
// ceph-csi-drivers (gpillon/k4all#122).

// Entries of the seed record besides the objects'.
const (
	// filesystemKey records that k4all created the CephCluster while
	// features.rook.filesystem was absent (k4all v2.7.2 and later): the
	// CephFS filesystem comes with it (filesystemWanted).
	filesystemKey         = "filesystem"
	filesystemWithCluster = "with-cephcluster"
)

// rookFilesystemEnabled is features.rook.filesystem.enabled; nil when
// absent.
func rookFilesystemEnabled(config k4allv1alpha1.ClusterConfigSpec) *bool {
	if rook := config.Features.Rook; rook != nil && rook.Filesystem != nil {
		return rook.Filesystem.Enabled
	}
	return nil
}

// filesystemWanted tells whether k4all creates the CephFS filesystem and
// its classes: features.rook.filesystem.enabled when set (true: now, if
// missing; false: never); absent, only with a CephCluster k4all created
// (from v2.7.2: the record's filesystem entry). Two MDS and two pools
// appearing on a cluster created before is a change nobody asked for.
func filesystemWanted(config k4allv1alpha1.ClusterConfigSpec, record *corev1.ConfigMap) bool {
	if enabled := rookFilesystemEnabled(config); enabled != nil {
		return *enabled
	}
	_, with := record.Data[filesystemKey]
	return with
}

// recordFilesystemWithCluster records, as k4all creates the CephCluster with
// features.rook.filesystem absent, that the CephFS filesystem comes with it:
// a pass that fails after the CephCluster still creates it at the next one.
func (h *RookHook) recordFilesystemWithCluster(ctx context.Context, record *corev1.ConfigMap,
	config k4allv1alpha1.ClusterConfigSpec) error {
	if rookFilesystemEnabled(config) != nil {
		return nil
	}
	return h.recordSeed(ctx, record, filesystemKey, filesystemWithCluster)
}

// cephFSVolumes are the PersistentVolumes of the CephFS driver, by name.
func cephFSVolumes(ctx context.Context, c client.Client) ([]string, error) {
	pvs := &corev1.PersistentVolumeList{}
	if err := c.List(ctx, pvs); err != nil {
		return nil, fmt.Errorf("list PersistentVolumes: %w", err)
	}
	var names []string
	for _, pv := range pvs.Items {
		if pv.Spec.CSI != nil && pv.Spec.CSI.Driver == cephFSDriver {
			names = append(names, pv.Name)
		}
	}
	return names, nil
}

// cephFSDriverWanted tells whether the CephFS CSI driver runs: while the
// filesystem is wanted (features.rook.filesystem.enabled true; absent, once
// k4all created the filesystem or the CephCluster it comes with), or a
// volume of it exists: the driver never goes while its volumes live.
func (h *CephCSIDriversHook) cephFSDriverWanted(ctx context.Context, config k4allv1alpha1.ClusterConfigSpec) (bool, error) {
	enabled := rookFilesystemEnabled(config)
	if enabled != nil && *enabled {
		return true, nil
	}
	if enabled == nil {
		record := &corev1.ConfigMap{}
		err := h.client.Get(ctx, types.NamespacedName{Namespace: rookNamespace, Name: seedRecordName}, record)
		switch {
		case err == nil:
			_, with := record.Data[filesystemKey]
			_, made := record.Data[seedKey(cephFilesystemKind, cephFSName)]
			if with || made {
				return true, nil
			}
		case !apierrors.IsNotFound(err):
			return false, fmt.Errorf("get the seed record %s/%s: %w", rookNamespace, seedRecordName, err)
		}
	}
	volumes, err := cephFSVolumes(ctx, h.client)
	return len(volumes) > 0, err
}

// cephFSDriverValues turn the CephFS driver of ceph-csi-drivers on, with
// the csi-snapshotter sidecar, as the release's RBD driver.
func cephFSDriverValues(values map[string]interface{}) {
	cephfs := nested(values, "drivers", "cephfs")
	cephfs["enabled"] = true
	cephfs["snapshotPolicy"] = "volumeSnapshot"
}
