package controller

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

// drainingLabel is on a Node from its cordon to its uncordon: the operator's
// pod tolerates the cordon and prefers the nodes without it (k4all#86).
// k4all-upgrade sets the same label when it drains a node itself.
const drainingLabel, drainingOn = "k4all.magesgate.com/draining", "true"

var cnpgPrimaryLabels = map[string]string{"cnpg.io/cluster": "pg", "cnpg.io/instanceRole": "primary"}

func TestClusterUpgrade_LabelsTheNodeItDrainsUntilTheUncordon(t *testing.T) {
	b := newUpgradeTestbed(t,
		upgradeNode("cu-cp", "bootstrap", "v2.5.0"),
		upgradeNode("cu-w", "worker", "v2.5.0"))
	b.reconcile()
	b.targetNextRelease()

	b.reconcile() // cordon
	if n := b.node("cu-cp"); !n.Spec.Unschedulable || n.Labels[drainingLabel] != drainingOn {
		t.Fatalf("cu-cp unschedulable=%v labels=%v, want cordoned with %s=true", n.Spec.Unschedulable, n.Labels, drainingLabel)
	}
	if _, ok := b.node("cu-w").Labels[drainingLabel]; ok {
		t.Errorf("cu-w, not drained, has the %s label", drainingLabel)
	}

	b.reconcile() // nothing to evict: upgrade-target
	n := b.node("cu-cp")
	if n.Labels[drainingLabel] != drainingOn {
		t.Errorf("labels = %v during the hop, want %s=true until the uncordon", n.Labels, drainingLabel)
	}
	n.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation] = "SYNC" // past the reboot
	if err := b.c.Update(context.Background(), n); err != nil {
		t.Fatal(err)
	}

	b.reconcile() // uncordon
	n = b.node("cu-cp")
	if n.Spec.Unschedulable {
		t.Fatalf("cu-cp still cordoned in SYNC")
	}
	if v, ok := n.Labels[drainingLabel]; ok {
		t.Errorf("%s=%q left after the uncordon", drainingLabel, v)
	}
}

// The label goes at the end of the hop also when the cordon was the admin's,
// which stays.
func TestClusterUpgrade_FinishRemovesTheLabelAndKeepsAnAdminCordon(t *testing.T) {
	cp := upgradeNode("cu-cp", "bootstrap", "v2.5.0")
	cp.Spec.Unschedulable = true
	b := newUpgradeTestbed(t, cp, upgradeNode("cu-w", "worker", "v2.5.0"))
	b.reconcile()
	b.targetNextRelease()

	b.reconcile() // cordon: already
	n := b.node("cu-cp")
	if n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != k4allv1alpha1.NodeCordonedAlready || n.Labels[drainingLabel] != drainingOn {
		t.Fatalf("cu-cp cordoned=%q labels=%v, want already with %s=true",
			n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation], n.Labels, drainingLabel)
	}
	b.reconcile() // upgrade-target
	n = b.node("cu-cp")
	n.Annotations[k4allv1alpha1.NodeReleaseAnnotation] = nextRelease
	n.Annotations[k4allv1alpha1.NodeUpgradeDoneAnnotation] = nextRelease
	if err := b.c.Update(context.Background(), n); err != nil {
		t.Fatal(err)
	}

	b.reconcile() // finish
	n = b.node("cu-cp")
	if _, ok := n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation]; ok {
		t.Fatalf("cu-cp not finished: annotations %v", n.Annotations)
	}
	if !n.Spec.Unschedulable {
		t.Errorf("the operator uncordoned a node the admin had cordoned")
	}
	if v, ok := n.Labels[drainingLabel]; ok {
		t.Errorf("%s=%q left after the hop", drainingLabel, v)
	}
}

// runningPod makes p Running and Ready, as a kubelet would.
func (b *upgradeTestbed) runningPod(p *corev1.Pod, labels map[string]string) {
	b.t.Helper()
	p.Labels = labels
	if err := b.c.Update(context.Background(), p); err != nil {
		b.t.Fatal(err)
	}
	p.Status = corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{
		{Type: corev1.PodReady, Status: corev1.ConditionTrue},
	}}
	if err := b.c.Status().Update(context.Background(), p); err != nil {
		b.t.Fatal(err)
	}
}

// pdb creates a budget on the pods with labels, with the status the
// disruption controller (absent from envtest) would report.
func (b *upgradeTestbed) pdb(name string, labels map[string]string, status policyv1.PodDisruptionBudgetStatus) *policyv1.PodDisruptionBudget {
	b.t.Helper()
	return createPDB(b.t, b.c, name, labels, status)
}

// createPDB creates a budget in default on the pods with labels, with the
// status the disruption controller (absent from envtest) would report.
func createPDB(t *testing.T, c client.Client, name string, labels map[string]string,
	status policyv1.PodDisruptionBudgetStatus) *policyv1.PodDisruptionBudget {
	t.Helper()
	minAvailable := intstr.FromInt32(1)
	p := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable: &minAvailable,
			Selector:     &metav1.LabelSelector{MatchLabels: labels},
		},
	}
	if err := c.Create(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), p) })
	setPDBStatus(t, c, p, status)
	return p
}

// setPDBStatus writes the budget's status, as the disruption controller would.
func setPDBStatus(t *testing.T, c client.Client, p *policyv1.PodDisruptionBudget, status policyv1.PodDisruptionBudgetStatus) {
	t.Helper()
	status.ObservedGeneration = p.Generation
	p.Status = status
	if err := c.Status().Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
}

// A budget whose workload is gone selects no pod (expectedPods 0): it stays
// short of healthy pods for ever and protects none. The next node waits only
// for a budget really short of its pods (#123).
func TestClusterUpgrade_NextNodeDoesNotWaitForABudgetThatSelectsNoPod(t *testing.T) {
	b := newUpgradeTestbed(t,
		upgradeNode("cu-cp", "bootstrap", "v2.5.0"),
		upgradeNode("cu-w", "worker", "v2.5.0"))
	b.reconcile()
	b.targetNextRelease()
	b.reconcile() // cordon
	b.reconcile() // nothing to evict: upgrade-target
	n := b.node("cu-cp")
	n.Annotations[k4allv1alpha1.NodeReleaseAnnotation] = nextRelease
	n.Annotations[k4allv1alpha1.NodeUpgradeDoneAnnotation] = nextRelease
	if err := b.c.Update(context.Background(), n); err != nil {
		t.Fatal(err)
	}
	b.reconcile() // finish
	if b.node("cu-cp").Spec.Unschedulable {
		t.Fatalf("cu-cp not finished")
	}

	// The orphan sorts first: a wait for it would name it.
	b.pdb("a-orphan", map[string]string{"app": "removed"}, policyv1.PodDisruptionBudgetStatus{
		CurrentHealthy: 0, DesiredHealthy: 1, ExpectedPods: 0})
	short := b.pdb("b-short", map[string]string{"app": "moved"}, policyv1.PodDisruptionBudgetStatus{
		CurrentHealthy: 1, DesiredHealthy: 2, ExpectedPods: 2})

	cu := b.reconcile()
	if want := nextRelease + ": waiting for PDB default/b-short: 1/2 healthy"; cu.Status.Message != want {
		t.Errorf("message = %q, want %q", cu.Status.Message, want)
	}
	if b.node("cu-w").Spec.Unschedulable {
		t.Fatalf("cu-w cordoned while default/b-short is short of healthy pods")
	}

	setPDBStatus(t, b.c, short, policyv1.PodDisruptionBudgetStatus{CurrentHealthy: 2, DesiredHealthy: 2, ExpectedPods: 2})
	cu = b.reconcile()
	if !b.node("cu-w").Spec.Unschedulable {
		t.Errorf("cu-w not cordoned once default/b-short is healthy (message %q): it waits for the budget that selects no pod",
			cu.Status.Message)
	}
}

// A single-instance CloudNativePG primary: its budget is healthy (1/1) and
// allows no disruption, so a drain of its node would never end (k4all#87).
// The operator does not cordon that node, and says why.
func TestClusterUpgrade_DoesNotCordonANodeItCouldNeverDrain(t *testing.T) {
	b := newUpgradeTestbed(t,
		upgradeNode("cu-cp", "bootstrap", "v2.5.0"),
		upgradeNode("cu-w", "worker", "v2.5.0"))
	b.reconcile()
	b.runningPod(b.pod("pg-1"), cnpgPrimaryLabels)
	pdb := b.pdb("pg-primary", cnpgPrimaryLabels, policyv1.PodDisruptionBudgetStatus{
		DisruptionsAllowed: 0, CurrentHealthy: 1, DesiredHealthy: 1, ExpectedPods: 1})
	b.targetNextRelease()

	cu := b.reconcile()
	n := b.node("cu-cp")
	if n.Spec.Unschedulable || n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != "" || n.Labels[drainingLabel] != "" {
		t.Fatalf("cu-cp unschedulable=%v cordoned=%q labels=%v, want it left alone",
			n.Spec.Unschedulable, n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation], n.Labels)
	}
	want := "cu-cp cannot be drained: PDB default/pg-primary allows no disruption of pod default/pg-1"
	if !strings.Contains(cu.Status.Message, want) {
		t.Errorf("message = %q, want %q in it", cu.Status.Message, want)
	}
	if cu.Status.Phase != k4allv1alpha1.ClusterUpgradeProgressing {
		t.Errorf("phase = %s, want Progressing (waiting, not Failed)", cu.Status.Phase)
	}

	// The admin lets the database go for the hop: CNPG deletes the budget.
	if err := b.c.Delete(context.Background(), pdb); err != nil {
		t.Fatal(err)
	}
	b.reconcile()
	if n := b.node("cu-cp"); !n.Spec.Unschedulable {
		t.Errorf("cu-cp not cordoned once its budget is gone")
	}
}

// install.yaml is `kustomize build config/default`: the operator keeps
// tolerating the cordon (a single node must run it to uncordon itself) and
// prefers the nodes that are not being drained (k4all#86).
func TestInstallManifest_OperatorToleratesTheCordonAndAvoidsDrainingNodes(t *testing.T) {
	resources, err := krusty.MakeKustomizer(krusty.MakeDefaultOptions()).
		Run(filesys.MakeFsOnDisk(), filepath.Join("..", "..", "config", "default"))
	if err != nil {
		t.Fatalf("kustomize build config/default: %v", err)
	}
	var dep *appsv1.Deployment
	for _, res := range resources.Resources() {
		if res.GetKind() != "Deployment" {
			continue
		}
		data, err := res.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		dep = &appsv1.Deployment{}
		if err := json.Unmarshal(data, dep); err != nil {
			t.Fatal(err)
		}
	}
	if dep == nil || dep.Name != "k4all-operator-controller-manager" {
		t.Fatalf("no k4all-operator-controller-manager Deployment in the build (got %v)", dep)
	}
	spec := dep.Spec.Template.Spec

	tolerates := false
	for _, tol := range spec.Tolerations {
		if tol.Key == corev1.TaintNodeUnschedulable && tol.Operator == corev1.TolerationOpExists && tol.Effect == corev1.TaintEffectNoSchedule {
			tolerates = true
		}
	}
	if !tolerates {
		t.Errorf("tolerations = %+v, want node.kubernetes.io/unschedulable Exists NoSchedule", spec.Tolerations)
	}

	if spec.Affinity == nil || spec.Affinity.NodeAffinity == nil {
		t.Fatalf("affinity = %+v, want a preferred node affinity away from %s", spec.Affinity, drainingLabel)
	}
	na := spec.Affinity.NodeAffinity
	if na.RequiredDuringSchedulingIgnoredDuringExecution != nil {
		t.Errorf("required node affinity %+v: a single node must still fit", na.RequiredDuringSchedulingIgnoredDuringExecution)
	}
	want := corev1.PreferredSchedulingTerm{Weight: 100, Preference: corev1.NodeSelectorTerm{
		MatchExpressions: []corev1.NodeSelectorRequirement{
			{Key: drainingLabel, Operator: corev1.NodeSelectorOpNotIn, Values: []string{"true"}},
		},
	}}
	found := false
	for _, term := range na.PreferredDuringSchedulingIgnoredDuringExecution {
		if reflect.DeepEqual(term, want) {
			found = true
		}
	}
	if !found {
		t.Errorf("preferred node affinity = %+v, want %+v", na.PreferredDuringSchedulingIgnoredDuringExecution, want)
	}
}
