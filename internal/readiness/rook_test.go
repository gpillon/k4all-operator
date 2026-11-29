package readiness

import (
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// Rook's own pods and budgets (rook.yaml): its per-node pods are Ceph
// daemons, and its budgets are reported through the Ceph rules, never
// relaxed.

const rookNS = "rook-ceph"

// inRook moves a pod to Rook's namespace.
func inRook(p *corev1.Pod) { p.Namespace = rookNS }

// rookDeploymentPod is a pod of Rook's on node, as Rook makes it: labels
// app and rook_cluster (and kv), pinned to the node, of a Deployment name
// (and its ReplicaSet) whose controller is controller (apiVersion, kind,
// name: the CephCluster for Rook's).
func rookDeploymentPod(s *Snapshot, controller [3]string, app, name, node string, kv ...string) string {
	s.Deployments = append(s.Deployments, appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: rookNS, Name: name,
		OwnerReferences: []metav1.OwnerReference{{APIVersion: controller[0], Kind: controller[1], Name: controller[2],
			Controller: ptr.To(true)}}},
		Spec: appsv1.DeploymentSpec{Replicas: ptr.To(int32(1))}})
	rs := name + "-7c9f8"
	s.ReplicaSets = append(s.ReplicaSets, appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Namespace: rookNS, Name: rs,
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: name, Controller: ptr.To(true)}}}})
	p := pod(rs+"-x2k4p", node, ownedBy("apps/v1", "ReplicaSet", rs), withLabels(append([]string{"app", app, rookClusterLabel, rookNS}, kv...)...),
		nodeSelector(corev1.LabelHostname, node), inRook)
	s.Pods = append(s.Pods, p)
	return p.Namespace + "/" + p.Name
}

var byCephCluster = [3]string{"ceph.rook.io/v1", "CephCluster", "rook-ceph"}

// osdPrepare is a pod of Rook's OSD prepare job for boot, as Rook makes it
// (labels app and rook_cluster, pinned to the node, of a Job).
func osdPrepare(s *Snapshot, suffix string, opts ...podOpt) string {
	job := "rook-ceph-osd-prepare-boot"
	p := pod(job+"-"+suffix, "boot", append([]podOpt{ownedBy("batch/v1", "Job", job),
		withLabels("app", "rook-ceph-osd-prepare", rookClusterLabel, rookNS), nodeSelector(corev1.LabelHostname, "boot"), inRook}, opts...)...)
	s.Pods = append(s.Pods, p)
	return p.Namespace + "/" + p.Name
}

func succeeded(p *corev1.Pod) { p.Status.Phase = corev1.PodSucceeded }

// podFindings are node's findings about pod, as "Severity/Kind".
func podFindings(n *NodeResult, pod string) []string {
	var out []string
	for _, f := range n.Findings {
		if contains(f.Pods, pod) {
			out = append(out, string(f.Severity)+"/"+f.Kind)
		}
	}
	return out
}

// The crash collector and the exporter (a Deployment per node, of the
// CephCluster) and the OSD prepare job's pods are Ceph daemons (Info), not
// PinnedToNode: with confirmDisruptions no node waits for an Accept of them.
// A finished prepare pod is not counted.
func TestRookPerNodePodsAreCephDaemons(t *testing.T) {
	s := &Snapshot{Nodes: three(), CephClusters: []unstructured.Unstructured{cephCluster("HEALTH_OK")}}
	crash := rookDeploymentPod(s, byCephCluster, "rook-ceph-crashcollector", "rook-ceph-crashcollector-boot", "boot", "node_name", "boot")
	exporter := rookDeploymentPod(s, byCephCluster, "rook-ceph-exporter", "rook-ceph-exporter-boot", "boot", "node_name", "boot")
	prepare := osdPrepare(s, "q8v2n")
	done := osdPrepare(s, "h5m7t", succeeded)

	res := evaluate(t, s, Options{})
	if len(res.Problems) > 0 {
		t.Fatalf("problems %v", res.Problems)
	}
	boot := res.Node("boot")
	for pod, want := range map[string]string{
		crash:    "Ceph's crash collector stops until the node is back",
		exporter: "Ceph's exporter stops until the node is back: no Ceph metrics from the node meanwhile",
		prepare:  "Rook's OSD prepare job stops; it runs again when the node is back",
	} {
		if got := podFindings(boot, pod); strings.Join(got, ",") != "Info/CephDaemonsHere" {
			t.Errorf("%s: %v, want Info/CephDaemonsHere alone", pod, got)
			continue
		}
		for _, f := range boot.Findings {
			if contains(f.Pods, pod) && (f.Message != want || len(f.Remediations) > 0) {
				t.Errorf("%s: %q offering %v, want %q and nothing to answer", pod, f.Message, options(&f), want)
			}
		}
	}
	if got := podFindings(boot, done); len(got) > 0 {
		t.Errorf("the finished prepare pod: %v", got)
	}
	if h := res.Holding("boot", true); len(h) > 0 {
		t.Errorf("with confirmDisruptions boot waits for %v", h)
	}
}

// Rook's pods by their labels and their owner, not by a name: a pod of
// someone else's Deployment labelled like the crash collector, or a Job
// pod named like the prepare job without Rook's cluster label, is pinned.
func TestRookPerNodePodsByLabelsAndOwner(t *testing.T) {
	s := &Snapshot{Nodes: three(), CephClusters: []unstructured.Unstructured{cephCluster("HEALTH_OK")}}
	mine := rookDeploymentPod(s, [3]string{"example.com/v1", "Collector", "crash"}, "rook-ceph-crashcollector",
		"rook-ceph-crashcollector-boot", "boot")
	job := "rook-ceph-osd-prepare-boot"
	p := pod(job+"-z9w3d", "boot", ownedBy("batch/v1", "Job", job), withLabels("app", "rook-ceph-osd-prepare"),
		nodeSelector(corev1.LabelHostname, "boot"), inRook)
	s.Pods = append(s.Pods, p)
	named := rookNS + "/" + p.Name

	boot := evaluate(t, s, Options{}).Node("boot")
	for _, pod := range []string{mine, named} {
		if got := podFindings(boot, pod); strings.Join(got, ",") != "Disrupts/"+KindPinnedToNode {
			t.Errorf("%s: %v, want Disrupts/PinnedToNode", pod, got)
		}
	}
}

// monPDB is Rook 1.21's rook-ceph-mon-pdb of 3 mons, all healthy: no owner,
// no label, maxUnavailable as given, with the status it makes.
func monPDB(maxUnavailable int32) policyv1.PodDisruptionBudget {
	b := pdb("rook-ceph-mon-pdb", "rook-ceph-mon", maxUnavailable, 3, 3, 3-maxUnavailable)
	b.Namespace = rookNS
	b.Spec.MinAvailable, b.Spec.MaxUnavailable = nil, ptr.To(intstr.FromInt32(maxUnavailable))
	return b
}

// Rook sets its mon budget to 0 while a mon is out of quorum (its pod still
// ready): Ceph is HEALTH_WARN and its health gate holds every node. The
// budget is reported through the Ceph rules (RookMonBudget, Info), never as
// PDBNeverAllows, and no fix relaxes it: a relax then could let a second mon
// go.
func TestRookMonBudgetIsReportedThroughCeph(t *testing.T) {
	s := &Snapshot{Nodes: three(), CephClusters: []unstructured.Unstructured{cephCluster("HEALTH_WARN", "MON_DOWN")}}
	mons := map[string]string{}
	for node, id := range map[string]string{"boot": "a", "w1": "b", "w2": "c"} {
		mons[node] = rookDeploymentPod(s, byCephCluster, "rook-ceph-mon", "rook-ceph-mon-"+id, node, "mon", id)
	}
	s.PDBs = append(s.PDBs, monPDB(0))

	res := evaluate(t, s, Options{})
	if len(res.Problems) > 0 {
		t.Fatalf("problems %v", res.Problems)
	}
	for _, node := range []string{"boot", "w1", "w2"} {
		n := res.Node(node)
		got := podFindings(n, mons[node])
		if strings.Join(got, ",") != "Info/CephDaemonsHere,Info/RookMonBudget" {
			t.Errorf("%s: %v, want CephDaemonsHere and RookMonBudget (Info)", node, got)
		}
		f := findingOf(n, "RookMonBudget")
		if f == nil {
			continue
		}
		if want := "Rook manages mon budget rook-ceph-mon-pdb and lets no mon go now (it does so while a mon is out of quorum): " +
			"the drain waits until Rook lets one go"; f.Message != want {
			t.Errorf("%s: %q", node, f.Message)
		}
		for _, f := range n.Findings {
			if option(&f, "pdb-relax-for-node") != nil {
				t.Errorf("%s: %s offers pdb-relax-for-node", node, f.Kind)
			}
		}
		h := res.Holding(node, true)
		if len(h) != 1 || h[0].Kind != KindCephNotHealthy || h[0].Severity != k4allv1alpha1.FindingBlocks {
			t.Errorf("%s is held by %v, want CephNotHealthy alone", node, h)
		}
	}
}

// Two mons on one node (allowMultiplePerNode) and Rook's budget letting one
// go: the second waits for ever. That still blocks (PDBExhausted), but the
// budget is Rook's: no relax, only an answer.
func TestRookBudgetExhaustedIsNeverRelaxed(t *testing.T) {
	s := &Snapshot{Nodes: three(), CephClusters: []unstructured.Unstructured{cephCluster("HEALTH_OK")}}
	rookDeploymentPod(s, byCephCluster, "rook-ceph-mon", "rook-ceph-mon-a", "boot", "mon", "a")
	rookDeploymentPod(s, byCephCluster, "rook-ceph-mon", "rook-ceph-mon-b", "boot", "mon", "b")
	rookDeploymentPod(s, byCephCluster, "rook-ceph-mon", "rook-ceph-mon-c", "w1", "mon", "c")
	s.PDBs = append(s.PDBs, monPDB(1))

	f := findingOf(evaluate(t, s, Options{}).Node("boot"), KindPDBExhausted)
	if f == nil || f.Severity != k4allv1alpha1.FindingBlocks {
		t.Fatalf("PDBExhausted %+v", f)
	}
	if got := strings.Join(options(f), ","); got != AcknowledgeID {
		t.Errorf("options %s, want acknowledge only", got)
	}
}

// What makes a budget Rook's: an owner reference to a ceph.rook.io object,
// Rook's labels, or else the namespace of a CephCluster.
func TestRookManaged(t *testing.T) {
	ceph := map[string]bool{rookNS: true}
	for name, tc := range map[string]struct {
		ns     string
		owners []metav1.OwnerReference
		labels map[string]string
		want   bool
	}{
		"Rook 1.21's mon budget: its namespace": {ns: rookNS, want: true},
		"the CephCluster as controller (OSDs)": {ns: testNS, owners: []metav1.OwnerReference{{APIVersion: "ceph.rook.io/v1",
			Kind: "CephCluster", Name: "rook-ceph", Controller: ptr.To(true)}}, want: true},
		"another ceph.rook.io owner": {ns: testNS, owners: []metav1.OwnerReference{{APIVersion: "ceph.rook.io/v1",
			Kind: "CephFilesystem", Name: "cephfs"}}, want: true},
		"managed-by Rook":         {ns: testNS, labels: map[string]string{"app.kubernetes.io/managed-by": rookManagedBy}, want: true},
		"Rook's cluster label":    {ns: testNS, labels: map[string]string{rookClusterLabel: rookNS}, want: true},
		"someone else's":          {ns: testNS},
		"another operator's":      {ns: testNS, owners: []metav1.OwnerReference{{APIVersion: "example.com/v1", Kind: "Shop", Name: "shop"}}},
		"no CephCluster anywhere": {ns: "storage"},
	} {
		t.Run(name, func(t *testing.T) {
			b := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Namespace: tc.ns, Name: "b", OwnerReferences: tc.owners,
				Labels: tc.labels}}
			if got := rookManaged(b, ceph); got != tc.want {
				t.Errorf("rookManaged = %v, want %v", got, tc.want)
			}
		})
	}
}

// A budget of someone else's workload in Rook's namespace counts as Rook's
// (the fallback): it gets one replica more, never a relax.
func TestBudgetInRooksNamespaceIsNeverRelaxed(t *testing.T) {
	s := &Snapshot{Nodes: three(), CephClusters: []unstructured.Unstructured{cephCluster("HEALTH_OK")}}
	deployment(s, "tools", "boot")
	inRook(&s.Pods[len(s.Pods)-1])
	s.Deployments[0].Namespace, s.ReplicaSets[0].Namespace = rookNS, rookNS
	b := pdb("tools", "tools", 0, 1, 1, 1)
	b.Namespace = rookNS
	s.PDBs = append(s.PDBs, b)

	f := findingOf(evaluate(t, s, Options{}).Node("boot"), KindPDBNeverAllows)
	if f == nil || f.Severity != k4allv1alpha1.FindingBlocks {
		t.Fatalf("PDBNeverAllows %+v", f)
	}
	if got := strings.Join(options(f), ","); got != "pdb-scale-up" {
		t.Errorf("options %s, want pdb-scale-up alone", got)
	}
}
