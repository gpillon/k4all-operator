package readiness

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

func cephCluster(health string, checks ...string) unstructured.Unstructured {
	details := map[string]any{}
	for _, c := range checks {
		details[c] = map[string]any{"message": "x", "severity": health}
	}
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "ceph.rook.io/v1", "kind": "CephCluster",
		"metadata": map[string]any{"namespace": "rook-ceph", "name": "rook-ceph"},
		"status":   map[string]any{"ceph": map[string]any{"health": health, "details": details}},
	}}
}

func smallCluster(s *Snapshot, created bool) {
	how := "found 2026-11-01T00:00:00Z"
	if created {
		how = "created 2026-11-01T00:00:00Z"
	}
	s.RookSeeds = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph", Name: "k4all-rook-seeds"},
		Data: map[string]string{"cephcluster.rook-ceph": how}}
	s.ClusterConfig = &k4allv1alpha1.ClusterConfig{Spec: k4allv1alpha1.ClusterConfigSpec{Features: k4allv1alpha1.FeaturesConfig{
		Rook: &k4allv1alpha1.RookConfig{Enabled: true, SmallCluster: k4allv1alpha1.RookSmallClusterAllow}}}}
}

func TestCephGate(t *testing.T) {
	for name, tc := range map[string]struct {
		cluster unstructured.Unstructured
		small   *bool
		holds   bool
	}{
		"HEALTH_OK":                      {cluster: cephCluster("HEALTH_OK")},
		"RECENT_CRASH alone passes":      {cluster: cephCluster("HEALTH_WARN", "RECENT_CRASH")},
		"both crash checks pass":         {cluster: cephCluster("HEALTH_WARN", "RECENT_CRASH", "RECENT_MGR_MODULE_CRASH")},
		"OSD_DOWN holds":                 {cluster: cephCluster("HEALTH_WARN", "OSD_DOWN"), holds: true},
		"RECENT_CRASH and OSD_DOWN":      {cluster: cephCluster("HEALTH_WARN", "RECENT_CRASH", "OSD_DOWN"), holds: true},
		"PG_DEGRADED holds":              {cluster: cephCluster("HEALTH_WARN", "PG_DEGRADED"), holds: true},
		"HEALTH_ERR holds":               {cluster: cephCluster("HEALTH_ERR", "RECENT_CRASH"), holds: true},
		"no health yet holds":            {cluster: cephCluster(""), holds: true},
		"POOL_NO_REDUNDANCY, no record":  {cluster: cephCluster("HEALTH_WARN", "POOL_NO_REDUNDANCY"), holds: true},
		"BLUESTORE_SLOW_OP_ALERT passes": {cluster: cephCluster("HEALTH_WARN", "BLUESTORE_SLOW_OP_ALERT")},
		"SLOW_OPS holds":                 {cluster: cephCluster("HEALTH_WARN", "SLOW_OPS"), holds: true},
		"BLUESTORE_SLOW_OP_ALERT and SLOW_OPS": {cluster: cephCluster("HEALTH_WARN", "BLUESTORE_SLOW_OP_ALERT", "SLOW_OPS"),
			holds: true},
		"POOL_NO_REDUNDANCY on a small cluster k4all created": {cluster: cephCluster("HEALTH_WARN", "POOL_NO_REDUNDANCY", "TOO_FEW_OSDS"),
			small: ptrTo(true)},
		"POOL_NO_REDUNDANCY on a small cluster k4all found": {cluster: cephCluster("HEALTH_WARN", "POOL_NO_REDUNDANCY"),
			small: ptrTo(false), holds: true},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Snapshot{Nodes: three(), CephClusters: []unstructured.Unstructured{tc.cluster}}
			if tc.small != nil {
				smallCluster(s, *tc.small)
			}
			res := evaluate(t, s, Options{})
			var gate *Finding
			for i := range res.Cluster {
				if strings.HasPrefix(res.Cluster[i].Kind, "Ceph") {
					gate = &res.Cluster[i]
				}
			}
			if gate == nil {
				t.Fatal("no Ceph finding")
			}
			if holds := gate.Kind == KindCephNotHealthy && gate.Severity == k4allv1alpha1.FindingBlocks; holds != tc.holds {
				t.Errorf("%s %s: %s", gate.Severity, gate.Kind, gate.Message)
			}
			if tc.holds && len(res.Holding("w1", false)) != 1 {
				t.Errorf("CephNotHealthy does not hold every node")
			}
		})
	}
}

// The hop of a single node waits for no health, so its report does not say
// that Ceph will stop the upgrade (k4all-operator#266). The sync of a cluster
// patch waits for it there too.
func TestCephGate_InformsOnASingleNode(t *testing.T) {
	for _, ceph := range []unstructured.Unstructured{cephCluster("HEALTH_WARN", "MON_DISK_LOW"), cephCluster("HEALTH_ERR", "OSD_FULL"), cephCluster("")} {
		s := &Snapshot{Nodes: three()[:1], CephClusters: []unstructured.Unstructured{ceph}}
		for _, clusterOnly := range []bool{false, true} {
			res := evaluate(t, s, Options{ClusterOnly: clusterOnly})
			want, headline := k4allv1alpha1.FindingInfo, "nothing will stop the upgrade"
			if clusterOnly {
				want, headline = k4allv1alpha1.FindingBlocks, "1 thing will stop the upgrade"
			}
			f := res.Cluster[0]
			if f.Kind != KindCephNotHealthy || f.Severity != want || !strings.HasPrefix(res.Report.Message, headline) {
				t.Errorf("cluster patch alone %t: %s %s, report %q; want %s, %q", clusterOnly, f.Severity, f.Kind, res.Report.Message, want, headline)
			}
			if !clusterOnly && (len(f.Remediations) > 0 || !strings.Contains(f.Message, "a single node does not wait for HEALTH_OK")) {
				t.Errorf("%q offers %v, want no offer and that nothing waits", f.Message, f.Remediations)
			}
		}
	}
}

func TestNoCephNoFinding(t *testing.T) {
	res := evaluate(t, &Snapshot{Nodes: three()}, Options{})
	if len(res.Cluster) != 0 {
		t.Errorf("cluster findings %v", res.Cluster)
	}
}

func TestCephPools(t *testing.T) {
	pool := func(name string, size int64) unstructured.Unstructured {
		return unstructured.Unstructured{Object: map[string]any{"apiVersion": "ceph.rook.io/v1", "kind": "CephBlockPool",
			"metadata": map[string]any{"namespace": "rook-ceph", "name": name},
			"spec":     map[string]any{"replicated": map[string]any{"size": size}}}}
	}
	s := &Snapshot{Nodes: three(), CephClusters: []unstructured.Unstructured{cephCluster("HEALTH_OK")},
		CephBlockPools: []unstructured.Unstructured{pool("single", 1), pool("vm-pool", 3), pool("two", 2)}}
	for i, n := range []string{"boot", "w1"} {
		s.Pods = append(s.Pods, pod("rook-ceph-osd-"+string(rune('0'+i)), n, ownedBy("apps/v1", "ReplicaSet", "osd"),
			withLabels("app", "rook-ceph-osd", "ceph-osd-id", string(rune('0'+i)))))
	}
	res := evaluate(t, s, Options{})
	var got []string
	for _, f := range res.Cluster {
		if f.Kind != KindCephHealthy {
			got = append(got, f.Kind+"/"+f.Object.Name)
		}
	}
	// Two OSD hosts: vm-pool (min_size 2) has one left while a node reboots.
	if strings.Join(got, ",") != "CephBelowMinSize/vm-pool,CephNoRedundancy/single" {
		t.Errorf("pools %v", got)
	}
	boot := res.Node("boot")
	if f := findingOf(boot, "CephDaemonsHere"); f == nil || !strings.Contains(f.Message, "osd.0") {
		t.Errorf("CephDaemonsHere %+v", boot.Findings)
	}
}

func TestRookOSDBudgetsNeverBlock(t *testing.T) {
	s := &Snapshot{Nodes: three()}
	for i := range 2 {
		p := pod("rook-ceph-osd-"+string(rune('0'+i)), "boot", ownedBy("apps/v1", "ReplicaSet", "osd-"+string(rune('0'+i))),
			withLabels("app", "rook-ceph-osd", "ceph-osd-id", string(rune('0'+i))), nodeSelector(corev1.LabelHostname, "boot"))
		s.Pods = append(s.Pods, p)
	}
	s.PDBs = append(s.PDBs, pdb("rook-ceph-osd", "rook-ceph-osd", 1, 2, 2, 1))
	res := evaluate(t, s, Options{})
	got := kinds(res.Node("boot"))
	if got["Blocks/"+KindPDBExhausted] > 0 || got["Disrupts/"+KindPinnedToNode] > 0 {
		t.Errorf("Rook's OSD budget or pinned OSDs counted: %v", got)
	}
	if got["Info/RookOSDBudget"] == 0 || got["Info/CephDaemonsHere"] == 0 {
		t.Errorf("findings %v", got)
	}
}

func ptrTo[T any](v T) *T { return &v }

// Ceph keeps BLUESTORE_SLOW_OP_ALERT for a day after slow operations on a
// disk (bluestore_slow_ops_warn_lifetime): Info, like the other allowlisted
// warnings. SLOW_OPS, operations slow right now, still holds, with the wait
// for health to accept per node.
func TestBlueStoreSlowOpAlertIsInfo(t *testing.T) {
	gate := func(checks ...string) *Finding {
		t.Helper()
		res := evaluate(t, &Snapshot{Nodes: three(), CephClusters: []unstructured.Unstructured{cephCluster("HEALTH_WARN", checks...)}},
			Options{})
		if len(res.Cluster) != 1 {
			t.Fatalf("cluster findings %v", res.Cluster)
		}
		return &res.Cluster[0]
	}
	f := gate("BLUESTORE_SLOW_OP_ALERT")
	if f.Severity != k4allv1alpha1.FindingInfo || f.Kind != KindCephHealthy || len(f.Remediations) > 0 ||
		f.Message != "Ceph is HEALTH_WARN with allowlisted checks only: BLUESTORE_SLOW_OP_ALERT" {
		t.Errorf("%s %s %q %v", f.Severity, f.Kind, f.Message, options(f))
	}
	f = gate("BLUESTORE_SLOW_OP_ALERT", "SLOW_OPS")
	if f.Severity != k4allv1alpha1.FindingBlocks || f.Kind != KindCephNotHealthy || strings.Join(options(f), ",") != CephWaitHealthID ||
		f.Message != "Ceph is HEALTH_WARN (SLOW_OPS): no node is drained until it is HEALTH_OK" {
		t.Errorf("%s %s %q %v", f.Severity, f.Kind, f.Message, options(f))
	}
}

// Rook asks from 3 OSDs whether each is ok-to-stop, and with a pool of one copy
// none ever is: the finding names the pool and the field (#130). It holds nothing.
func TestRookStallsOnAPoolOfOneCopy(t *testing.T) {
	object := func(kind, namespace, name string, spec map[string]any) unstructured.Unstructured {
		return unstructured.Unstructured{Object: map[string]any{"apiVersion": "ceph.rook.io/v1", "kind": kind,
			"metadata": map[string]any{"namespace": namespace, "name": name}, "spec": spec}}
	}
	copies := func(size int64) map[string]any { return map[string]any{"replicated": map[string]any{"size": size}} }
	coded := map[string]any{"erasureCoded": map[string]any{"dataChunks": int64(2), "codingChunks": int64(1)}}
	block := func(name string, spec map[string]any) unstructured.Unstructured {
		return object("CephBlockPool", rookNS, name, spec)
	}
	mixed := []unstructured.Unstructured{block("big", copies(3)), block("one", copies(1))}
	for name, tc := range map[string]struct {
		osds   int
		pools  []unstructured.Unstructured
		owners []unstructured.Unstructured
		goOn   string // the spec field that lets Rook go on
		phase  string
		want   []string // "": no finding
	}{
		"beside a pool of 3 copies": {osds: 3, pools: mixed, want: []string{"CephBlockPool one keeps one copy", "until spec.continueUpgradeAfterChecksEvenIfNotHealthy is true"}},
		"beside an erasure-coded":   {osds: 3, pools: []unstructured.Unstructured{block("ec", coded), block("one", copies(1))}, want: []string{"CephBlockPool one"}},
		"every pool, not set":       {osds: 4, pools: mixed[1:], want: []string{"CephBlockPool one"}},
		"Rook is at it":             {osds: 3, pools: mixed, phase: "Progressing", want: []string{"until spec.continueUpgradeAfterChecksEvenIfNotHealthy is true", "keeps one copy, so no OSD is ok-to-stop (docs/rook.md). It is Progressing now, maybe for this"}},
		"a filesystem's data pool":  {osds: 3, pools: mixed[:1], owners: []unstructured.Unstructured{object("CephFilesystem", rookNS, "fs", map[string]any{"metadataPool": copies(3), "dataPools": []any{copies(3), copies(1)}})}, want: []string{"CephFilesystem fs"}},
		"an object store's":         {osds: 3, pools: mixed, owners: []unstructured.Unstructured{object("CephObjectStore", rookNS, "s3", map[string]any{"metadataPool": copies(1), "dataPool": copies(3)})}, want: []string{"CephBlockPool one (and 1 more) keeps one copy"}},
		"Rook may go on":            {osds: 3, pools: mixed, goOn: RookContinueField},
		"Rook does not ask":         {osds: 3, pools: mixed, goOn: "skipUpgradeChecks"},
		"two OSDs: Rook asks none":  {osds: 2, pools: mixed},
		"no pool of one copy":       {osds: 3, pools: mixed[:1]},
		"another cluster's pool":    {osds: 3, pools: mixed[:1], owners: []unstructured.Unstructured{object("CephFilesystem", "other", "fs", map[string]any{"metadataPool": copies(1)})}},
	} {
		t.Run(name, func(t *testing.T) {
			c := cephCluster("HEALTH_OK")
			if tc.goOn != "" {
				c.Object["spec"] = map[string]any{tc.goOn: true}
			}
			if tc.phase != "" {
				_ = unstructured.SetNestedField(c.Object, tc.phase, "status", "phase")
			}
			s := &Snapshot{Nodes: three(), CephClusters: []unstructured.Unstructured{c}, CephBlockPools: tc.pools, CephPoolOwners: tc.owners}
			for i := range tc.osds {
				id := string(rune('0' + i))
				s.Pods = append(s.Pods, pod("rook-ceph-osd-"+id, "boot", ownedBy("apps/v1", "ReplicaSet", "osd"+id),
					withLabels("app", "rook-ceph-osd", "ceph-osd-id", id), inRook))
			}
			for _, o := range []Options{{}, {ClusterOnly: true}} {
				var got []string
				for _, f := range evaluate(t, s, o).Cluster {
					if f.Kind == KindRookUpdateStalls {
						if f.Severity != k4allv1alpha1.FindingInfo || len(f.Remediations) > 0 || f.Object.Kind != "CephCluster" {
							t.Errorf("%s on %+v", f.Severity, f.Object)
						}
						got = append(got, f.Message)
					}
				}
				if (len(got) == 1) != (len(tc.want) > 0) || len(got) > 1 {
					t.Fatalf("findings %q, want %q", got, tc.want)
				}
				for _, want := range tc.want {
					if !strings.Contains(got[0], want) {
						t.Errorf("%q does not say %q", got[0], want)
					}
				}
			}
		})
	}
}
