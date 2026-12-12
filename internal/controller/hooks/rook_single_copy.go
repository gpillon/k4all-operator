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
// longer stops at a failed ok-to-stop of a mgr, an MDS or an RGW, or at an
// unhealthy filesystem.

// continueUpdatesField is the CephCluster's spec field that lets Rook update
// a daemon that is not ok-to-stop.
const continueUpdatesField = "continueUpgradeAfterChecksEvenIfNotHealthy"

// The Rook kinds that make pools, besides CephBlockPool and CephFilesystem.
const (
	cephObjectStoreKind = "CephObjectStore"
	cephObjectZoneKind  = "CephObjectZone"
)

// singleCopy tells whether every pool of the Ceph cluster keeps one copy:
// the pools of the Rook objects of its namespace (poolSpecs), as they are
// now. A pool erasure-coded, or of more copies, has copies Rook's ok-to-stop
// protects, and k4all does not skip it: beside pools of one copy, the OSDs of
// those still stall, until an admin sets the field. k4all's pools all get
// the plan's size, 1 on a single node (features.rook.smallCluster Allow),
// and are create-only: a pool of more copies is an admin's. No pool: false.
// Pools made with the ceph CLI are not seen.
func (h *RookHook) singleCopy(ctx context.Context) (bool, error) {
	pools := 0
	for _, kind := range []string{cephBlockPoolKind, cephFilesystemKind, cephObjectStoreKind, cephObjectZoneKind} {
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
				one, isPool := keepsOneCopy(pool)
				if isPool && !one {
					return false, nil
				}
				if isPool {
					pools++
				}
			}
		}
	}
	return pools > 0, nil
}

// poolSpecs are the pool specs of obj, of kind: a CephBlockPool's spec, a
// CephFilesystem's metadata pool and data pools, a CephObjectStore's or
// CephObjectZone's metadata pool and data pool.
func poolSpecs(kind string, obj *unstructured.Unstructured) []map[string]interface{} {
	pools := make([]map[string]interface{}, 0, 2)
	field := func(path ...string) {
		if pool, found, _ := unstructured.NestedMap(obj.Object, path...); found {
			pools = append(pools, pool)
		}
	}
	switch kind {
	case cephBlockPoolKind:
		field("spec")
	case cephFilesystemKind:
		field("spec", "metadataPool")
		data, _, _ := unstructured.NestedSlice(obj.Object, "spec", "dataPools")
		for _, d := range data {
			if pool, ok := d.(map[string]interface{}); ok {
				pools = append(pools, pool)
			}
		}
	case cephObjectStoreKind, cephObjectZoneKind:
		field("spec", "metadataPool")
		field("spec", "dataPool")
	}
	return pools
}

// keepsOneCopy tells whether a pool spec keeps one copy (a replicated size
// of 1), and whether it makes a pool at all: one with neither a replicated
// size nor erasure-coded chunks makes none (an object store on shared
// pools, which are CephBlockPools).
func keepsOneCopy(pool map[string]interface{}) (one, isPool bool) {
	size, _, _ := unstructured.NestedInt64(pool, "replicated", "size")
	data, _, _ := unstructured.NestedInt64(pool, "erasureCoded", "dataChunks")
	coding, _, _ := unstructured.NestedInt64(pool, "erasureCoded", "codingChunks")
	erasureCoded := data > 0 || coding > 0
	return size == 1 && !erasureCoded, size > 0 || erasureCoded
}
