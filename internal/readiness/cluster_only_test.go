package readiness

import (
	"sort"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// syncSnapshot is a cluster with everything a hop's check finds: a node not
// Ready, Ceph in HEALTH_WARN with an OSD down and two pools that stop with
// one OSD host away, a budget short of healthy pods, and on boot the
// blockers of heldSnapshot.
func syncSnapshot() *Snapshot {
	pool := func(name string, size int64) unstructured.Unstructured {
		return unstructured.Unstructured{Object: map[string]any{"apiVersion": "ceph.rook.io/v1", "kind": "CephBlockPool",
			"metadata": map[string]any{"namespace": "rook-ceph", "name": name},
			"spec":     map[string]any{"replicated": map[string]any{"size": size}}}}
	}
	s := heldSnapshot()
	s.Nodes = append(s.Nodes, node("w3", "worker", notReady))
	s.CephClusters = []unstructured.Unstructured{cephCluster("HEALTH_WARN", "OSD_DOWN")}
	s.CephBlockPools = []unstructured.Unstructured{pool("single", 1), pool("vm-pool", 3)}
	for i, n := range []string{"boot", "w1"} {
		s.Pods = append(s.Pods, pod("rook-ceph-osd-"+string(rune('0'+i)), n, ownedBy("apps/v1", "ReplicaSet", "osd"),
			withLabels("app", "rook-ceph-osd", "ceph-osd-id", string(rune('0'+i)))))
	}
	deployment(s, "web", "w1", "w2")
	s.PDBs = append(s.PDBs, pdb("web", "web", 0, 1, 2, 2))
	return s
}

// syncPatch is the cluster patch the checks here are for.
const syncPatch = "v2.8.1"

func clusterKinds(res *Result) []string {
	out := make([]string, 0, len(res.Cluster))
	for _, f := range res.Cluster {
		out = append(out, string(f.Severity)+"/"+f.Kind)
	}
	sort.Strings(out)
	return out
}

func clusterFinding(t *testing.T, res *Result, kind string) Finding {
	t.Helper()
	for _, f := range res.Cluster {
		if f.Kind == kind {
			return f
		}
	}
	t.Fatalf("no %s among the cluster findings %v", kind, clusterKinds(res))
	return Finding{}
}

// The check for a cluster patch alone (k4all#300, "Checks: the same as an
// upgrade, without the drain"): the cluster findings only, with hops: 0.
// Nothing of one node's drain or reboot is in it, nor a budget short of
// healthy pods; Ceph's findings say what a sync does.
func TestClusterOnly_TheClusterFindingsAndNoNode(t *testing.T) {
	at := time.Date(2027, 1, 16, 1, 2, 3, 0, time.UTC)
	res := evaluate(t, syncSnapshot(), Options{Release: syncPatch, Hops: 3, ClusterOnly: true, Now: at})

	if len(res.Nodes) != 0 || len(res.Report.Nodes) != 0 {
		t.Errorf("%d nodes checked, %d in the report; want none: a sync drains no node", len(res.Nodes), len(res.Report.Nodes))
	}
	if res.Report.Hops != 0 || res.Report.Release != syncPatch || !res.ClusterOnly {
		t.Errorf("report: release %s, hops %d, cluster only %v; want v2.8.1 with hops 0", res.Report.Release, res.Report.Hops, res.ClusterOnly)
	}
	want := []string{"Blocks/CephNotHealthy", "Blocks/NodeNotReady", "Disrupts/CephBelowMinSize", "Disrupts/CephNoRedundancy"}
	if got := clusterKinds(res); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("cluster findings %v, want %v", got, want)
	}
	if s := res.Report.Summary; s.Blocks != 2 || s.Disrupts != 2 || s.Info != 0 || s.VMShutdowns != 0 {
		t.Errorf("summary = %+v, want 2 Blocks and 2 Disrupts", s)
	}
	for kind, words := range map[string]string{
		KindCephNotHealthy:   "the cluster patch is not synced until it is HEALTH_OK",
		KindCephNoRedundancy: "if the sync of the cluster patch restarts a Ceph OSD",
		KindCephBelowMinSize: "if the sync of the cluster patch restarts Ceph's OSDs",
	} {
		f := clusterFinding(t, res, kind)
		if !strings.Contains(f.Message, words) {
			t.Errorf("%s: %q, want it to say %q", kind, f.Message, words)
		}
		if strings.Contains(f.Message, "reboot") || strings.Contains(f.Message, "drained") {
			t.Errorf("%s: %q speaks of a reboot or a drain: a sync has neither", kind, f.Message)
		}
	}

	// The same cluster for a hop: the nodes, the budget, and the words of a
	// reboot.
	hop := evaluate(t, syncSnapshot(), Options{Release: "v2.8.3", Now: at})
	if len(hop.Nodes) != 4 || hop.Report.Hops != 1 || hop.ClusterOnly {
		t.Errorf("a hop's check: %d nodes, hops %d, cluster only %v", len(hop.Nodes), hop.Report.Hops, hop.ClusterOnly)
	}
	if got := clusterKinds(hop); !strings.Contains(strings.Join(got, ","), "Info/"+KindPDBShort) {
		t.Errorf("a hop's cluster findings %v, want the budget short of healthy pods among them", got)
	}
	if f := clusterFinding(t, hop, KindCephNotHealthy); !strings.Contains(f.Message, "no node is drained until it is HEALTH_OK") {
		t.Errorf("a hop's CephNotHealthy: %q", f.Message)
	}
	if f := clusterFinding(t, hop, KindCephNoRedundancy); !strings.Contains(f.Message, "rebooting node") {
		t.Errorf("a hop's CephNoRedundancy: %q", f.Message)
	}
}

// Before the sync of a cluster patch a finding that disrupts can be answered,
// as a node's can before its drain: it offers the catalog's acknowledge on
// its pool, in words that speak of no drain. A node that is off cannot be
// accepted. A hop's check offers nothing on the pools, as before.
func TestClusterOnly_ADisruptionCanBeAnswered(t *testing.T) {
	at := time.Date(2027, 1, 16, 1, 2, 3, 0, time.UTC)
	res := evaluate(t, syncSnapshot(), Options{Release: syncPatch, ClusterOnly: true, Now: at})
	for _, f := range res.Cluster {
		offers := len(f.Remediations) == 1 && f.Remediations[0].Remediation == AcknowledgeID && f.Remediations[0].Target == f.Object &&
			f.Remediations[0].Mode == k4allv1alpha1.RemediationModeAsk
		switch {
		case f.Severity == k4allv1alpha1.FindingDisrupts && !offers:
			t.Errorf("%s offers %+v, want acknowledge on %+v", f.Kind, f.Remediations, f.Object)
		case f.Severity == k4allv1alpha1.FindingDisrupts && strings.Contains(f.Remediations[0].Summary, "drain"):
			t.Errorf("%s: its option says %q: a sync drains nothing", f.Kind, f.Remediations[0].Summary)
		case f.Kind == KindNodeNotReady && len(f.Remediations) != 0:
			t.Errorf("%s offers %+v: a node that is off cannot be accepted", f.Kind, f.Remediations)
		}
	}
	hop := evaluate(t, syncSnapshot(), Options{Release: "v2.8.3", Now: at})
	if f := clusterFinding(t, hop, KindCephNoRedundancy); len(f.Remediations) != 0 {
		t.Errorf("a hop's CephNoRedundancy offers %+v, want nothing", f.Remediations)
	}
}

// The verdict for a cluster patch alone, as the sync node's drain-readiness
// annotation says it: the cluster's Blocks and Disrupts, for the cluster
// patch's version. A node has no verdict of its own in that check.
func TestClusterOnly_TheVerdict(t *testing.T) {
	at := time.Date(2027, 1, 16, 1, 2, 3, 0, time.UTC)
	res := evaluate(t, syncSnapshot(), Options{Release: syncPatch, ClusterOnly: true, Now: at})

	d, ok := res.ClusterReadiness()
	if !ok {
		t.Fatal("no verdict for a cluster patch alone")
	}
	if d.V != k4allv1alpha1.DrainReadinessFormat || !d.At.Time.Equal(at) || d.Release != syncPatch || d.Blocks != 2 || d.Disrupts != 2 ||
		len(d.First) != k4allv1alpha1.DrainReadinessMaxMessages {
		t.Errorf("verdict = %+v, want v2.8.1 with 2 Blocks, 2 Disrupts and the first 3 lines", d)
	}
	for i, prefix := range []string{KindCephNotHealthy, KindNodeNotReady} {
		if !strings.HasPrefix(d.First[i], prefix) && !strings.HasPrefix(d.First[1-i], prefix) {
			t.Errorf("first lines %q: the Blocks come first", d.First)
		}
	}
	if !strings.HasPrefix(d.First[2], "Ceph") || strings.HasPrefix(d.First[2], KindCephNotHealthy) {
		t.Errorf("third line %q, want a finding that disrupts", d.First[2])
	}
	value, err := d.Encode()
	if err != nil || len(value) > k4allv1alpha1.DrainReadinessMaxBytes {
		t.Fatalf("encode: %d bytes, %v", len(value), err)
	}
	if back, err := k4allv1alpha1.DecodeDrainReadiness(value); err != nil || back.Blocks != 2 || back.Release != syncPatch {
		t.Errorf("decode = %+v, %v", back, err)
	}
	if _, ok := res.DrainReadiness("boot"); ok {
		t.Error("boot has a verdict of its own: the check looked at no node")
	}

	// Nothing wrong: zero Blocks, an empty list.
	quiet := evaluate(t, &Snapshot{Nodes: three()}, Options{Release: syncPatch, ClusterOnly: true, Now: at})
	if d, ok := quiet.ClusterReadiness(); !ok || d.Blocks != 0 || d.Disrupts != 0 || d.First == nil || len(d.First) != 0 {
		t.Errorf("quiet verdict = %+v (%v), want no finding", d, ok)
	}

	// A hop's check has no cluster verdict: each node gets its own.
	hop := evaluate(t, syncSnapshot(), Options{Release: "v2.8.3", Now: at})
	if _, ok := hop.ClusterReadiness(); ok {
		t.Error("a hop's check gives a cluster verdict")
	}
	var none *Result
	if _, ok := none.ClusterReadiness(); ok {
		t.Error("no check gives a cluster verdict")
	}
}
