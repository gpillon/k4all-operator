package readiness

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// cnpgSingleInstance is a CloudNativePG cluster "pg" with its primary on
// nodeName, its volume local to that node, and the budget CNPG gives it.
func cnpgSingleInstance(s *Snapshot, nodeName string) {
	s.CNPGClusters = append(s.CNPGClusters, unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster",
		"metadata": map[string]any{"namespace": testNS, "name": "pg"},
		"spec":     map[string]any{"instances": int64(1)},
		"status":   map[string]any{"readyInstances": int64(1)},
	}})
	boundClaim(s, "pg-1", "local-path", "rancher.io/local-path", corev1.LabelHostname, nodeName)
	s.Pods = append(s.Pods, pod("pg-1", nodeName, ownedBy("postgresql.cnpg.io/v1", "Cluster", "pg"),
		withLabels("cnpg.io/cluster", "pg", "cnpg.io/instanceRole", "primary"), claim("pg-1"), graceSeconds(1800)))
	s.PDBs = append(s.PDBs, policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "pg-primary", Generation: 1, OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "postgresql.cnpg.io/v1", Kind: "Cluster", Name: "pg", Controller: ptr.To(true)}}},
		Spec: policyv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(1)), Selector: &metav1.LabelSelector{
			MatchLabels: map[string]string{"cnpg.io/cluster": "pg", "cnpg.io/instanceRole": "primary"}}},
		Status: policyv1.PodDisruptionBudgetStatus{ObservedGeneration: 1, DisruptionsAllowed: 0, CurrentHealthy: 1,
			ExpectedPods: 1, DesiredHealthy: 1},
	})
}

func TestCNPGSingleInstance(t *testing.T) {
	s := &Snapshot{Nodes: three()}
	cnpgSingleInstance(s, "boot")
	deployment(s, "console", "boot")
	nodeSelector(corev1.LabelHostname, "boot")(&s.Pods[len(s.Pods)-1])
	res := evaluate(t, s, Options{})
	boot := res.Node("boot")
	got := kinds(boot)
	if got["Blocks/CNPGSingleInstance"] != 1 || got["Blocks/"+KindPDBNeverAllows] != 0 {
		t.Fatalf("findings %v", got)
	}
	if got["Disrupts/"+KindNodeBoundVolume] != 0 {
		t.Errorf("the primary's local volume is not superseded (the message says it): %v", got)
	}
	f := findingOf(boot, "CNPGSingleInstance")
	if f.Object != (k4allv1alpha1.ObjectRef{Group: "postgresql.cnpg.io", Kind: "Cluster", Namespace: testNS, Name: "pg"}) {
		t.Errorf("object %+v", f.Object)
	}
	want := "CNPGSingleInstance apps/pg: single-instance CloudNativePG primary pg-1: PDB pg-primary allows no disruption; its volume is bound to this node"
	if line := k4allv1alpha1.DrainReadinessLine(f.Finding); line != want {
		t.Errorf("line %q", line)
	}
	if h := res.Holding("boot", false); len(h) != 1 || h[0].Kind != "CNPGSingleInstance" {
		t.Errorf("holding %v", h)
	}
	if h := res.Holding("boot", true); len(h) != 2 {
		t.Errorf("holding with confirmDisruptions %v", h)
	}
	if r := res.Node("w1"); len(kinds(r)) != 0 {
		t.Errorf("w1: %v", r.Findings)
	}
}

func TestCNPGSwitchesOverToAReplicaElsewhere(t *testing.T) {
	s := &Snapshot{Nodes: three()}
	cnpgSingleInstance(s, "boot")
	s.Pods = append(s.Pods, pod("pg-2", "w1", ownedBy("postgresql.cnpg.io/v1", "Cluster", "pg"),
		withLabels("cnpg.io/cluster", "pg", "cnpg.io/instanceRole", "replica")))
	res := evaluate(t, s, Options{Order: []string{"boot"}})
	got := kinds(res.Node("boot"))
	if got["Blocks/CNPGSingleInstance"] != 0 || got["Blocks/"+KindPDBNeverAllows] != 0 || got["Info/CNPGSwitchover"] != 1 {
		t.Fatalf("findings %v", got)
	}
	if f := findingOf(res.Node("boot"), "CNPGSwitchover"); !strings.Contains(f.Message, "over to pg-2") {
		t.Errorf("%q", f.Message)
	}
	// The replica not ready: no switchover.
	unready(&s.Pods[len(s.Pods)-1])
	if got := kinds(evaluate(t, s, Options{Order: []string{"boot"}}).Node("boot")); got["Blocks/CNPGSingleInstance"] != 1 {
		t.Errorf("findings %v", got)
	}
}

func TestNoRuleSet(t *testing.T) {
	s := &Snapshot{Nodes: three()}
	cnpgSingleInstance(s, "boot")
	res := Evaluate(s, nil, Options{})
	if got := kinds(res.Node("boot")); got["Blocks/"+KindPDBNeverAllows] != 1 {
		t.Errorf("without rules the built-in finding stays: %v", got)
	}
}

func TestEngineReadsOnlyTheSnapshot(t *testing.T) {
	s := &Snapshot{Nodes: three()}
	cnpgSingleInstance(s, "boot")
	deployment(s, "web", "boot", "w1")
	before := len(s.Pods)
	nodeBefore := s.Pods[0].Spec.NodeName
	evaluate(t, s, Options{})
	if len(s.Pods) != before || s.Pods[0].Spec.NodeName != nodeBefore {
		t.Error("the simulation changed the snapshot")
	}
}

// cnpg-add-replica is not offered when the Cluster's affinity pins its
// instances to the node (CloudNativePG gives each instance's pod the
// Cluster's node selector and node affinity): the replica would land on the
// same node and never be ready. A selector that admits another node still
// offers it.
func TestCNPGAddReplicaNotWhenPinnedToTheNode(t *testing.T) {
	hostnameAffinity := func(p *corev1.Pod) {
		p.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchExpressions: []corev1.NodeSelectorRequirement{{Key: corev1.LabelHostname, Operator: corev1.NodeSelectorOpIn,
					Values: []string{"boot"}}}}}}}}
	}
	for name, tc := range map[string]struct {
		nodes []corev1.Node
		pin   func(*corev1.Pod)
		want  string
	}{
		"not pinned":                {nodes: three(), pin: func(*corev1.Pod) {}, want: "cnpg-disable-pdb,cnpg-maintenance-window,cnpg-add-replica"},
		"node selector on the host": {nodes: three(), pin: nodeSelector(corev1.LabelHostname, "boot"), want: "cnpg-disable-pdb,cnpg-maintenance-window"},
		"required node affinity on the host": {nodes: three(), pin: hostnameAffinity,
			want: "cnpg-disable-pdb,cnpg-maintenance-window"},
		"a label only the node has": {nodes: []corev1.Node{node("boot", "bootstrap", withLabel("disk", "nvme")), node("w1", "worker"),
			node("w2", "worker")}, pin: nodeSelector("disk", "nvme"), want: "cnpg-disable-pdb,cnpg-maintenance-window"},
		"a selector other nodes match": {nodes: three(withLabel("disk", "nvme")), pin: nodeSelector("disk", "nvme"),
			want: "cnpg-disable-pdb,cnpg-maintenance-window,cnpg-add-replica"},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Snapshot{Nodes: tc.nodes}
			cnpgSingleInstance(s, "boot")
			tc.pin(&s.Pods[len(s.Pods)-1])
			res := evaluate(t, s, Options{})
			if len(res.Problems) > 0 {
				t.Fatalf("problems %v", res.Problems)
			}
			f := findingOf(res.Node("boot"), "CNPGSingleInstance")
			if f == nil || f.Severity != k4allv1alpha1.FindingBlocks {
				t.Fatalf("CNPGSingleInstance %+v", f)
			}
			if got := strings.Join(options(f), ","); got != tc.want {
				t.Errorf("options %s, want %s", got, tc.want)
			}
		})
	}
}
