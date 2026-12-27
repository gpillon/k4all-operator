package readiness

import (
	"fmt"
	"sort"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// RookContinueField is the CephCluster's spec field that lets Rook update a
// daemon that Ceph does not call ok-to-stop.
const RookContinueField = "continueUpgradeAfterChecksEvenIfNotHealthy"

// rookAsksFrom is the number of OSDs from which Rook asks Ceph whether an OSD
// is ok-to-stop before it updates it.
const rookAsksFrom = 3

// CephPoolSpecs are the pool specs of a Rook object: a CephBlockPool's spec, a
// CephFilesystem's metadata pool and data pools, a CephObjectStore's or
// CephObjectZone's metadata pool and data pool.
func CephPoolSpecs(obj *unstructured.Unstructured) []map[string]any {
	pools := make([]map[string]any, 0, 2)
	field := func(path ...string) {
		if pool, found, _ := unstructured.NestedMap(obj.Object, path...); found {
			pools = append(pools, pool)
		}
	}
	switch obj.GetKind() {
	case CephBlockPoolGVK.Kind:
		field("spec")
	case CephFilesystemGVK.Kind:
		field("spec", "metadataPool")
		data, _, _ := unstructured.NestedSlice(obj.Object, "spec", "dataPools")
		for _, d := range data {
			if pool, ok := d.(map[string]any); ok {
				pools = append(pools, pool)
			}
		}
	case CephObjectStoreGVK.Kind, CephObjectZoneGVK.Kind:
		field("spec", "metadataPool")
		field("spec", "dataPool")
	}
	return pools
}

// KeepsOneCopy tells whether a pool spec keeps one copy (a replicated size
// of 1), and whether it makes a pool at all: one with neither a replicated
// size nor erasure-coded chunks makes none (an object store on shared
// pools, which are CephBlockPools).
func KeepsOneCopy(pool map[string]any) (one, isPool bool) {
	size, _, _ := unstructured.NestedInt64(pool, "replicated", "size")
	data, _, _ := unstructured.NestedInt64(pool, "erasureCoded", "dataChunks")
	coding, _, _ := unstructured.NestedInt64(pool, "erasureCoded", "codingChunks")
	erasureCoded := data > 0 || coding > 0
	return size == 1 && !erasureCoded, size > 0 || erasureCoded
}

// rookStalls are the CephClusters whose next OSD update does not end (#130): a
// pool keeps one copy, so that no OSD with data of it is ever ok-to-stop, and
// nothing lets Rook go on. k4all lets it on a CephCluster it created whose pools
// all keep one copy; beside pools of more copies, and on a CephCluster it found,
// a person decides. Info: no workload stops for it, and it holds nothing. Pools
// made with the ceph CLI are not seen.
func rookStalls(s *Snapshot) []Finding {
	var out []Finding
	for i := range s.CephClusters {
		c := &s.CephClusters[i]
		if rookGoesOn(c) || osdsOf(s, c.GetNamespace()) < rookAsksFrom {
			continue
		}
		var single []string
		for _, list := range [][]unstructured.Unstructured{s.CephBlockPools, s.CephPoolOwners} {
			for j := range list {
				if list[j].GetNamespace() == c.GetNamespace() && hasOneCopy(&list[j]) {
					single = append(single, list[j].GetKind()+" "+list[j].GetName())
				}
			}
		}
		if len(single) == 0 {
			continue
		}
		sort.Strings(single)
		who := single[0]
		if more := len(single) - 1; more > 0 {
			who += fmt.Sprintf(" (and %d more)", more)
		}
		// The remedy comes first: a long message is cut at its end.
		msg := fmt.Sprintf("Rook will not update the OSDs until spec.%s is true: %s keeps one copy, so no OSD is ok-to-stop (docs/rook.md)",
			RookContinueField, who)
		if phase, _, _ := unstructured.NestedString(c.Object, "status", "phase"); phase == "Progressing" {
			msg += ". It is Progressing now, maybe for this"
		}
		out = append(out, finding(k4allv1alpha1.FindingInfo, KindRookUpdateStalls,
			k4allv1alpha1.ObjectRef{Group: CephClusterGVK.Group, Kind: CephClusterGVK.Kind, Namespace: c.GetNamespace(), Name: c.GetName()}, msg))
	}
	return out
}

// rookGoesOn tells whether the CephCluster lets Rook update an OSD that is not
// ok-to-stop: it does not wait for the answer, or does not ask.
func rookGoesOn(c *unstructured.Unstructured) bool {
	goOn, _, _ := unstructured.NestedBool(c.Object, "spec", RookContinueField)
	skip, _, _ := unstructured.NestedBool(c.Object, "spec", "skipUpgradeChecks")
	return goOn || skip
}

func hasOneCopy(obj *unstructured.Unstructured) bool {
	for _, pool := range CephPoolSpecs(obj) {
		if one, _ := KeepsOneCopy(pool); one {
			return true
		}
	}
	return false
}

// osdsOf counts the OSDs of the Ceph cluster in namespace: their pods.
func osdsOf(s *Snapshot, namespace string) int {
	osds := map[string]bool{}
	for i := range s.Pods {
		if p := &s.Pods[i]; p.Namespace == namespace && p.Labels["app"] == "rook-ceph-osd" {
			osds[p.Labels["ceph-osd-id"]] = true
		}
	}
	return len(osds)
}
