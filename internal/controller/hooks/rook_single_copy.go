package hooks

import (
	"context"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Rook's OSD updates on pools of one copy (gpillon/k4all-operator#125).
// Before it updates the Deployment of an OSD, Rook asks Ceph whether the OSD
// is ok-to-stop: from 3 OSDs, for every OSD at every reconcile of the
// CephCluster. On pools of one copy no OSD ever is, since each holds the
// only copy of its PGs: Rook never updates the OSDs, and the CephCluster
// stays Progressing. continueUpgradeAfterChecksEvenIfNotHealthy lets Rook go
// on. It still restarts an OSD only when its Deployment changes (a Rook or a
// Ceph upgrade), one at a time, as a reboot of the node would; and it no
// longer stops at a failed ok-to-stop of a mgr or an MDS, or at an
// unhealthy filesystem.

// continueUpdatesField is the CephCluster's spec field that lets Rook update
// a daemon that is not ok-to-stop.
const continueUpdatesField = "continueUpgradeAfterChecksEvenIfNotHealthy"

// singleCopy tells whether every pool of the Ceph cluster keeps one copy:
// the CephBlockPools of its namespace and the pools of its CephFilesystems,
// as they are now. A pool erasure-coded, or of more copies, has copies
// Rook's ok-to-stop protects. k4all's pools all get the plan's size, 1 on a
// single node (features.rook.smallCluster Allow), and are create-only: a
// pool of more copies is an admin's. No pool: false.
func (h *RookHook) singleCopy(ctx context.Context) (bool, error) {
	pools := 0
	for _, kind := range []string{cephBlockPoolKind, cephFilesystemKind} {
		list := &unstructured.UnstructuredList{}
		list.SetAPIVersion(cephAPIVersion)
		list.SetKind(kind + "List")
		if err := h.client.List(ctx, list, client.InNamespace(rookNamespace)); err != nil {
			if kindNotServed(err) {
				continue
			}
			return false, fmt.Errorf("list the %ss of %s: %w", kind, rookNamespace, err)
		}
		for i := range list.Items {
			for _, pool := range poolSpecs(kind, &list.Items[i]) {
				if size, _, _ := unstructured.NestedInt64(pool, "replicated", "size"); size != 1 {
					return false, nil
				}
				pools++
			}
		}
	}
	return pools > 0, nil
}

// poolSpecs are the pools of obj, a CephBlockPool (its spec) or a
// CephFilesystem (its metadata pool and data pools).
func poolSpecs(kind string, obj *unstructured.Unstructured) []map[string]interface{} {
	if kind == cephBlockPoolKind {
		spec, _, _ := unstructured.NestedMap(obj.Object, "spec")
		return []map[string]interface{}{spec}
	}
	data, _, _ := unstructured.NestedSlice(obj.Object, "spec", "dataPools")
	pools := make([]map[string]interface{}, 0, len(data)+1)
	if metadataPool, found, _ := unstructured.NestedMap(obj.Object, "spec", "metadataPool"); found {
		pools = append(pools, metadataPool)
	}
	for _, d := range data {
		if pool, ok := d.(map[string]interface{}); ok {
			pools = append(pools, pool)
		}
	}
	return pools
}
