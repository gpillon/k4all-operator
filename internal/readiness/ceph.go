package readiness

import (
	"fmt"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// Ceph's overall health values.
const (
	cephHealthOK   = "HEALTH_OK"
	cephHealthWarn = "HEALTH_WARN"
)

// smallClusterChecks are the allowlisted checks that pass only on a
// CephCluster k4all created with features.rook.smallCluster: Allow, where
// they are expected (fewer than 3 hosts).
var smallClusterChecks = map[string]bool{"POOL_NO_REDUNDANCY": true, "TOO_FEW_OSDS": true}

// cephGate is the Ceph health of the cluster: CephNotHealthy (Blocks) when a
// CephCluster's health is not HEALTH_OK, unless it is HEALTH_WARN and every
// check is on the allowlist; else CephHealthy (Info). No CephCluster, no
// finding. A HEALTH_WARN outside the allowlist gets warnOffers (nil: none):
// an Accept of one, for one node, lets that node go on. HEALTH_ERR, or no
// health yet, gets none: it is never accepted. The hop of a single node
// drains nothing and waits for no health, so there it informs (Info, no offer).
func cephGate(s *Snapshot, allowlist []string, warnOffers func(k4allv1alpha1.ObjectRef) []k4allv1alpha1.RemediationOption,
	sync, single bool) []Finding {
	// What waits for HEALTH_OK: every node's drain, or for a cluster patch
	// alone (sync) the manifest sync.
	severity, waits := k4allv1alpha1.FindingBlocks, ": no node is drained until it is HEALTH_OK"
	switch {
	case sync:
		waits = ": the cluster patch is not synced until it is HEALTH_OK"
	case single:
		severity, warnOffers = k4allv1alpha1.FindingInfo, nil
		waits = ": a single node does not wait for HEALTH_OK, it reboots with Ceph as it is"
	}
	allowed := map[string]bool{}
	for _, c := range allowlist {
		allowed[c] = true
	}
	var out []Finding
	for i := range s.CephClusters {
		c := &s.CephClusters[i]
		ref := k4allv1alpha1.ObjectRef{Group: CephClusterGVK.Group, Kind: CephClusterGVK.Kind, Namespace: c.GetNamespace(), Name: c.GetName()}
		health, _, _ := unstructured.NestedString(c.Object, "status", "ceph", "health")
		checks := cephChecks(c)
		small := createdSmall(s, c)
		var held []string
		for _, check := range checks {
			if !allowed[check] || (smallClusterChecks[check] && !small) {
				held = append(held, check)
			}
		}
		switch {
		case health == cephHealthOK:
			out = append(out, finding(k4allv1alpha1.FindingInfo, KindCephHealthy, ref, "Ceph is HEALTH_OK"))
		case health == cephHealthWarn && len(held) == 0:
			out = append(out, finding(k4allv1alpha1.FindingInfo, KindCephHealthy, ref,
				"Ceph is HEALTH_WARN with allowlisted checks only: "+strings.Join(checks, ", ")))
		case health == "":
			out = append(out, finding(severity, KindCephNotHealthy, ref, "Ceph reports no health yet"+waits))
		case health == cephHealthWarn:
			f := finding(severity, KindCephNotHealthy, ref,
				"Ceph is HEALTH_WARN ("+strings.Join(held, ", ")+")"+waits)
			if warnOffers != nil {
				f.Remediations = warnOffers(ref)
			}
			out = append(out, f)
		default:
			msg := "Ceph is " + health
			if len(checks) > 0 {
				msg += " (" + strings.Join(checks, ", ") + ")"
			}
			out = append(out, finding(severity, KindCephNotHealthy, ref, msg+waits))
		}
	}
	return out
}

// cephChecks are the names of the health checks Rook reports, sorted.
func cephChecks(c *unstructured.Unstructured) []string {
	details, _, _ := unstructured.NestedMap(c.Object, "status", "ceph", "details")
	out := make([]string, 0, len(details))
	for k := range details {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// createdSmall tells whether k4all created the CephCluster (its Rook seed
// record says "created") and features.rook.smallCluster is Allow.
func createdSmall(s *Snapshot, c *unstructured.Unstructured) bool {
	if s.RookSeeds == nil || s.ClusterConfig == nil || s.ClusterConfig.Spec.Features.Rook == nil ||
		s.ClusterConfig.Spec.Features.Rook.SmallCluster != k4allv1alpha1.RookSmallClusterAllow ||
		c.GetNamespace() != RookSeedRecord.Namespace {
		return false
	}
	return strings.HasPrefix(s.RookSeeds.Data["cephcluster."+c.GetName()], "created")
}

// cephPools are the pools that stop their I/O while one OSD host reboots: a
// pool of size 1 (CephNoRedundancy), or one whose min_size is more than the
// OSD hosts left (CephBelowMinSize). osdHosts is the number of nodes with an
// OSD; 0 when unknown, which checks only the size. For a cluster patch
// alone (sync) no node reboots: the sync can restart Ceph's daemons, and the
// same pools stop while an OSD is away.
func cephPools(s *Snapshot, osdHosts int, sync bool) []Finding {
	if len(s.CephClusters) == 0 {
		return nil
	}
	var out []Finding
	for i := range s.CephBlockPools {
		p := &s.CephBlockPools[i]
		ref := k4allv1alpha1.ObjectRef{Group: CephBlockPoolGVK.Group, Kind: CephBlockPoolGVK.Kind, Namespace: p.GetNamespace(), Name: p.GetName()}
		size, ok, _ := unstructured.NestedInt64(p.Object, "spec", "replicated", "size")
		if !ok || size < 1 {
			continue
		}
		minSize := size - size/2
		if v, ok, _ := unstructured.NestedString(p.Object, "spec", "parameters", "min_size"); ok {
			if _, err := fmt.Sscan(v, &minSize); err != nil {
				minSize = size - size/2
			}
		}
		switch {
		case size == 1 && sync:
			out = append(out, finding(k4allv1alpha1.FindingDisrupts, KindCephNoRedundancy, ref,
				fmt.Sprintf("pool %s keeps one copy: if the sync of the cluster patch restarts a Ceph OSD, "+
					"the volumes with data on it stop until it is back", p.GetName())))
		case size == 1:
			out = append(out, finding(k4allv1alpha1.FindingDisrupts, KindCephNoRedundancy, ref,
				fmt.Sprintf("pool %s keeps one copy: the volumes with data on a rebooting node stop until it is back", p.GetName())))
		case osdHosts > 0 && int64(osdHosts-1) < minSize && sync:
			out = append(out, finding(k4allv1alpha1.FindingDisrupts, KindCephBelowMinSize, ref,
				fmt.Sprintf("pool %s needs %d copies to serve I/O (min_size), and with the OSDs of one host away %d OSD hosts are left: "+
					"if the sync of the cluster patch restarts Ceph's OSDs, its volumes stop meanwhile",
					p.GetName(), minSize, osdHosts-1)))
		case osdHosts > 0 && int64(osdHosts-1) < minSize:
			out = append(out, finding(k4allv1alpha1.FindingDisrupts, KindCephBelowMinSize, ref,
				fmt.Sprintf("pool %s needs %d copies to serve I/O (min_size), and while a node reboots %d OSD hosts are left: its volumes stop for each reboot",
					p.GetName(), minSize, osdHosts-1)))
		}
	}
	return out
}
