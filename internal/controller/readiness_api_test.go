package controller

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// The API of the upgrade readiness (gpillon/k4all-operator#57): every new
// field is optional with no CRD default, so objects of the release before
// read back unchanged; the examples of the tickets are the API.
var (
	v061ClusterUpgrade       = filepath.Join("testdata", "clusterupgrade", "v0.6.1.yaml")
	v070ReadinessUpgrade     = filepath.Join("testdata", "clusterupgrade", "v0.7.0-readiness.yaml")
	v272ReadinessClusterConf = filepath.Join("testdata", "clusterconfig", "v2.7.2-readiness.yaml")
)

// objectFile reads a manifest.
func objectFile(t *testing.T, path string) *unstructured.Unstructured {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	u := &unstructured.Unstructured{}
	if err := yaml.Unmarshal(data, &u.Object); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return u
}

// createWithStatus creates sent, then writes its status through the status
// subresource, and deletes the object when the test ends.
func createWithStatus(t *testing.T, c client.Client, sent *unstructured.Unstructured) {
	t.Helper()
	ctx := context.Background()
	obj := sent.DeepCopy()
	delete(obj.Object, "status")
	if err := c.Create(ctx, obj); err != nil {
		t.Fatalf("create %s %s: %v", sent.GetKind(), sent.GetName(), err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), obj) })
	if status, ok := sent.Object["status"]; ok {
		obj.Object["status"] = runtimeCopy(status)
		if err := c.Status().Update(ctx, obj); err != nil {
			t.Fatalf("status of %s %s: %v", sent.GetKind(), sent.GetName(), err)
		}
	}
}

func runtimeCopy(v interface{}) interface{} {
	return (&unstructured.Unstructured{Object: map[string]interface{}{"v": v}}).DeepCopy().Object["v"]
}

// readBack reads the object named like sent as the API server stores it.
func readBack(t *testing.T, c client.Client, sent *unstructured.Unstructured) *unstructured.Unstructured {
	t.Helper()
	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(sent.GroupVersionKind())
	if err := c.Get(context.Background(), client.ObjectKey{Name: sent.GetName()}, got); err != nil {
		t.Fatal(err)
	}
	return got
}

// sameFields fails the test when got's field differs from sent's.
func sameFields(t *testing.T, what string, got, sent *unstructured.Unstructured, path ...string) {
	t.Helper()
	g, _, _ := unstructured.NestedFieldNoCopy(got.Object, path...)
	s, _, _ := unstructured.NestedFieldNoCopy(sent.Object, path...)
	if gj, sj := asJSON(t, g), asJSON(t, s); gj != sj {
		t.Errorf("%s: %s read back:\n%s\nwant as sent:\n%s", what, strings.Join(path, "."), asYAML(g), asYAML(s))
	}
}

// A ClusterUpgrade v0.6.1 wrote reads back unchanged, decodes with no new
// field set, and a Go client of v0.7.0 writes it back with no new key.
func TestReadinessAPI_V061ClusterUpgradeGrowsNoNewField(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()
	sent := objectFile(t, v061ClusterUpgrade)
	createWithStatus(t, c, sent)

	got := readBack(t, c, sent)
	sameFields(t, "v0.6.1 ClusterUpgrade", got, sent, "spec")
	sameFields(t, "v0.6.1 ClusterUpgrade", got, sent, "status")

	typed := &k4allv1alpha1.ClusterUpgrade{}
	if err := c.Get(ctx, client.ObjectKey{Name: sent.GetName()}, typed); err != nil {
		t.Fatal(err)
	}
	if typed.Spec.Approvals != nil || typed.Spec.Drain.ConfirmDisruptions {
		t.Errorf("spec approvals %v, confirmDisruptions %v: want none", typed.Spec.Approvals, typed.Spec.Drain.ConfirmDisruptions)
	}
	if typed.Status.Readiness != nil || typed.Status.Remediations != nil {
		t.Errorf("status readiness %v, remediations %v: want none", typed.Status.Readiness, typed.Status.Remediations)
	}
	for _, n := range typed.Status.Nodes {
		if n.Blockers != nil {
			t.Errorf("node %s: blockers %v, want none", n.Name, n.Blockers)
		}
	}

	if err := c.Update(ctx, typed); err != nil {
		t.Fatal(err)
	}
	if err := c.Status().Update(ctx, typed); err != nil {
		t.Fatal(err)
	}
	got = readBack(t, c, sent)
	sameFields(t, "after a Go client update", got, sent, "spec")
	sameFields(t, "after a Go client update", got, sent, "status")
}

// The v2.7.0 example ClusterConfig, and the status.nodes v0.6.1 writes, read
// back unchanged with the new CRD, also after a Go client of v0.7.0 writes
// them back: no new field, no default.
func TestReadinessAPI_V270ClusterConfigGrowsNoNewField(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()
	sent := clusterConfigFile(t, v270Example, "readiness-api-v270")
	sent.Object["status"] = map[string]interface{}{"nodes": map[string]interface{}{
		"settingsHash": "3f9c0a1b2c3d4e5f",
		"rollout":      map[string]interface{}{"phase": "Blocked", "currentNode": "worker-1", "message": "worker-1: drain blocked"},
		"perNode": []interface{}{
			map[string]interface{}{"name": "worker-1", "appliedHash": "0011223344556677", "phase": "Draining", "message": "drain blocked"},
		},
	}}
	createWithStatus(t, c, sent)

	got := readBack(t, c, sent)
	sameFields(t, "v2.7.0 ClusterConfig", got, sent, "spec")
	sameFields(t, "v0.6.1 rollout status", got, sent, "status", "nodes")

	typed := &k4allv1alpha1.ClusterConfig{}
	if err := c.Get(ctx, client.ObjectKey{Name: sent.GetName()}, typed); err != nil {
		t.Fatal(err)
	}
	if typed.Spec.Upgrades != nil || typed.Spec.Nodes.Rollout.Approvals != nil {
		t.Errorf("spec upgrades %v, rollout approvals %v: want none", typed.Spec.Upgrades, typed.Spec.Nodes.Rollout.Approvals)
	}
	if typed.Status.Nodes.Remediations != nil || typed.Status.Nodes.PerNode[0].Blockers != nil {
		t.Errorf("status.nodes remediations %v, blockers %v: want none",
			typed.Status.Nodes.Remediations, typed.Status.Nodes.PerNode[0].Blockers)
	}

	if err := c.Update(ctx, typed); err != nil {
		t.Fatal(err)
	}
	if err := c.Status().Update(ctx, typed); err != nil {
		t.Fatal(err)
	}
	// The Go types write back what v0.6.1's did (TestClusterConfigAPI_V26*),
	// and none of the new fields.
	got = readBack(t, c, sent)
	for _, path := range [][]string{{"spec", "upgrades"}, {"spec", "nodes", "rollout", "approvals"}} {
		if v, found, _ := unstructured.NestedFieldNoCopy(got.Object, path...); found {
			t.Errorf("a Go client update wrote %s: %v", strings.Join(path, "."), v)
		}
	}
	sameFields(t, "after a Go client update", got, sent, "status", "nodes")
}

var (
	cnpgAppPG = k4allv1alpha1.ObjectRef{Group: "postgresql.cnpg.io", Kind: "Cluster", Namespace: "db", Name: "app-pg"}
	shopAPI   = k4allv1alpha1.ObjectRef{Group: "apps", Kind: "Deployment", Namespace: "shop", Name: "api"}
)

func at(hour, minute, second int) metav1.Time {
	return metav1.NewTime(time.Date(2026, 11, 24, hour, minute, second, 0, time.UTC))
}

// The ticket's ClusterUpgrade is stored as sent (no field pruned, none
// added) and reaches Go code in the fields it names.
func TestReadinessAPI_ClusterUpgradeExampleDecodes(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()
	sent := objectFile(t, v070ReadinessUpgrade)
	createWithStatus(t, c, sent)

	got := readBack(t, c, sent)
	sameFields(t, "readiness ClusterUpgrade", got, sent, "spec")
	sameFields(t, "readiness ClusterUpgrade", got, sent, "status")

	typed := &k4allv1alpha1.ClusterUpgrade{}
	if err := c.Get(ctx, client.ObjectKey{Name: sent.GetName()}, typed); err != nil {
		t.Fatal(err)
	}
	gpu01 := k4allv1alpha1.ObjectRef{Group: "kubevirt.io", Kind: "VirtualMachine", Namespace: "vms", Name: "gpu-01"}
	wantSpec := k4allv1alpha1.ClusterUpgradeSpec{
		TargetRelease: "v2.8.0",
		Drain:         k4allv1alpha1.DrainSpec{TimeoutMinutes: 30, SettleMinutes: ptr.To[int32](10), ConfirmDisruptions: true},
		Approvals: []k4allv1alpha1.RemediationApproval{
			{Remediation: "cnpg-maintenance-window", Target: cnpgAppPG, Decision: k4allv1alpha1.ApprovalApply, Release: "v2.8.0"},
			{Remediation: "vm-stop-start", Target: gpu01, Release: "v2.8.0"},
			{
				Remediation: "vm-stop-start", Node: "worker-1.example.lan", Decision: k4allv1alpha1.ApprovalAccept, Release: "v2.8.0",
				Target: k4allv1alpha1.ObjectRef{Group: "kubevirt.io", Kind: "VirtualMachine", Namespace: "vms", Name: "web-01"},
			},
		},
	}
	if !equality.Semantic.DeepEqual(typed.Spec, wantSpec) {
		t.Errorf("spec decoded:\n%s\nwant:\n%s", asYAML(typed.Spec), asYAML(wantSpec))
	}
	// No CRD default on decision: left out, it stays empty and reads as Apply.
	if a := typed.Spec.Approvals[1]; a.Decision != "" || a.EffectiveDecision() != k4allv1alpha1.ApprovalApply {
		t.Errorf("approval without decision: decision %q, effective %q; want empty, Apply", a.Decision, a.EffectiveDecision())
	}

	blocker := k4allv1alpha1.Finding{
		Severity: k4allv1alpha1.FindingBlocks, Kind: "CNPGSingleInstance", Object: cnpgAppPG,
		Message: "single-instance primary app-pg-1: PDB app-pg-primary allows no disruption",
		Remediations: []k4allv1alpha1.RemediationOption{{
			Remediation: "cnpg-maintenance-window", Target: cnpgAppPG,
			Mode: k4allv1alpha1.RemediationModeAsk, Risk: k4allv1alpha1.RemediationRiskDowntime,
		}},
	}
	reported := blocker
	reported.Remediations = []k4allv1alpha1.RemediationOption{
		{
			Remediation: "cnpg-maintenance-window", Target: cnpgAppPG, Mode: k4allv1alpha1.RemediationModeAsk,
			Risk: k4allv1alpha1.RemediationRiskDowntime, Summary: "the database is down until the node is back",
		},
		{Remediation: "cnpg-add-replica", Target: cnpgAppPG, Mode: k4allv1alpha1.RemediationModeAsk, Risk: k4allv1alpha1.RemediationRiskNone},
	}
	wantReadiness := &k4allv1alpha1.ReadinessReport{
		CheckedAt: at(1, 12, 25), Release: "v2.8.0", Hops: 1, DryRun: true,
		Summary: k4allv1alpha1.ReadinessSummary{Blocks: 1, Disrupts: 18, Info: 14, VMShutdowns: 10, VMsDownUntilNodeBack: 7},
		Message: "1 thing will stop the upgrade; 10 VMs will shut down, 7 of them until their node is back",
		Cluster: []k4allv1alpha1.Finding{{
			Severity: k4allv1alpha1.FindingInfo, Kind: "CephHealthy", Message: "HEALTH_OK",
			Object: k4allv1alpha1.ObjectRef{Group: "ceph.rook.io", Kind: "CephCluster", Namespace: "rook-ceph", Name: "rook-ceph"},
		}},
		Nodes: []k4allv1alpha1.NodeReadiness{
			{
				Name:    "bootstrap.example.lan",
				Summary: k4allv1alpha1.ReadinessSummary{Blocks: 1, Disrupts: 12, Info: 5, VMShutdowns: 7, VMsDownUntilNodeBack: 5},
				Findings: []k4allv1alpha1.Finding{
					reported,
					{Severity: k4allv1alpha1.FindingInfo, Kind: "PodRestarts", Object: shopAPI, Count: 14},
				},
				Truncated: 2,
			},
			{Name: "worker-1.example.lan"},
		},
	}
	if !equality.Semantic.DeepEqual(typed.Status.Readiness, wantReadiness) {
		t.Errorf("status.readiness decoded:\n%s\nwant:\n%s", asYAML(typed.Status.Readiness), asYAML(wantReadiness))
	}
	wantNodes := []k4allv1alpha1.NodeUpgradeStatus{{
		Name: "bootstrap.example.lan", Phase: k4allv1alpha1.NodeUpgradePending,
		Reason:   k4allv1alpha1.NodeReasonWaitingForApproval,
		Message:  "waiting for an answer to cnpg-maintenance-window for db/app-pg",
		Blockers: []k4allv1alpha1.Finding{blocker},
	}}
	if !equality.Semantic.DeepEqual(typed.Status.Nodes, wantNodes) {
		t.Errorf("status.nodes decoded:\n%s\nwant:\n%s", asYAML(typed.Status.Nodes), asYAML(wantNodes))
	}
	applied := at(1, 20, 0)
	wantRecords := []k4allv1alpha1.RemediationRecordStatus{
		{
			ID: "rm-4c1f9a", Remediation: "cnpg-maintenance-window", Target: cnpgAppPG,
			Node: "bootstrap.example.lan", Hop: "v2.8.0",
			By: k4allv1alpha1.RemediationByApproval, Phase: k4allv1alpha1.RemediationApplied, AppliedAt: &applied,
			Message: "set spec.nodeMaintenanceWindow {inProgress: true, reusePVC: true}",
		},
		{
			ID: "rm-0b7e21", Remediation: "vm-migrate-first", Node: "bootstrap.example.lan", Hop: "v2.8.0",
			Target: k4allv1alpha1.ObjectRef{Group: "kubevirt.io", Kind: "VirtualMachine", Namespace: "vms", Name: "db-01"},
			By:     k4allv1alpha1.RemediationByAuto, Phase: k4allv1alpha1.RemediationRestored,
		},
	}
	if !equality.Semantic.DeepEqual(typed.Status.Remediations, wantRecords) {
		t.Errorf("status.remediations decoded:\n%s\nwant:\n%s", asYAML(typed.Status.Remediations), asYAML(wantRecords))
	}
	if cond := typed.Status.Conditions[0]; cond.Type != k4allv1alpha1.ConditionBlocked ||
		cond.Reason != string(k4allv1alpha1.NodeReasonWaitingForApproval) {
		t.Errorf("condition %s/%s, want %s/%s", cond.Type, cond.Reason,
			k4allv1alpha1.ConditionBlocked, k4allv1alpha1.NodeReasonWaitingForApproval)
	}
}

// The ClusterConfig of the tickets (modes, the rollout's approvals,
// blockers, records) is stored as sent and reaches Go code.
func TestReadinessAPI_ClusterConfigExampleDecodes(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()
	sent := clusterConfigFile(t, v272ReadinessClusterConf, "readiness-api-example")
	createWithStatus(t, c, sent)

	got := readBack(t, c, sent)
	sameFields(t, "readiness ClusterConfig", got, sent, "spec")
	sameFields(t, "readiness ClusterConfig", got, sent, "status")

	typed := &k4allv1alpha1.ClusterConfig{}
	if err := c.Get(ctx, client.ObjectKey{Name: sent.GetName()}, typed); err != nil {
		t.Fatal(err)
	}
	wantUpgrades := &k4allv1alpha1.UpgradesConfig{Remediations: map[string]k4allv1alpha1.RemediationMode{
		"cnpg-maintenance-window": k4allv1alpha1.RemediationModeAuto,
		"vm-migrate-first":        k4allv1alpha1.RemediationModeAuto,
		"vm-stop-start":           k4allv1alpha1.RemediationModeAsk,
		"pdb-relax-for-node":      k4allv1alpha1.RemediationModeOff,
	}}
	if !equality.Semantic.DeepEqual(typed.Spec.Upgrades, wantUpgrades) {
		t.Errorf("spec.upgrades decoded:\n%s\nwant:\n%s", asYAML(typed.Spec.Upgrades), asYAML(wantUpgrades))
	}
	wantRollout := &k4allv1alpha1.NodeRollout{Approvals: []k4allv1alpha1.NodeRolloutApproval{
		{Remediation: "pdb-scale-up", Target: shopAPI, Decision: k4allv1alpha1.ApprovalApply, SettingsHash: "3f9c0a1b2c3d4e5f"},
		{
			Remediation: "vm-stop-start", Node: "worker-1.example.lan", SettingsHash: "3f9c0a1b2c3d4e5f",
			Target: k4allv1alpha1.ObjectRef{Group: "kubevirt.io", Kind: "VirtualMachine", Namespace: "vms", Name: "gpu-01"},
		},
	}}
	if !equality.Semantic.DeepEqual(typed.Spec.Nodes.Rollout, wantRollout) {
		t.Errorf("spec.nodes.rollout decoded:\n%s\nwant:\n%s", asYAML(typed.Spec.Nodes.Rollout), asYAML(wantRollout))
	}
	if a := typed.Spec.Nodes.Rollout.Approvals[1]; a.Decision != "" || a.EffectiveDecision() != k4allv1alpha1.ApprovalApply {
		t.Errorf("rollout approval without decision: decision %q, effective %q; want empty, Apply", a.Decision, a.EffectiveDecision())
	}
	pdbAPI := k4allv1alpha1.ObjectRef{Group: "policy", Kind: "PodDisruptionBudget", Namespace: "shop", Name: "api"}
	wantNodes := &k4allv1alpha1.NodesStatus{
		SettingsHash: "3f9c0a1b2c3d4e5f",
		Rollout: k4allv1alpha1.NodeRolloutStatus{
			Phase: k4allv1alpha1.NodeRolloutBlocked, CurrentNode: "worker-1.example.lan",
			Message: "worker-1.example.lan waits for an answer",
		},
		PerNode: []k4allv1alpha1.NodeSettingsStatus{{
			Name: "worker-1.example.lan", AppliedHash: "0011223344556677", Phase: "Pending",
			Blockers: []k4allv1alpha1.Finding{{
				Severity: k4allv1alpha1.FindingBlocks, Kind: "PDBNeverAllows", Object: pdbAPI,
				Message: "PDB api allows no disruption: 1 replica, minAvailable 1",
				Remediations: []k4allv1alpha1.RemediationOption{{
					Remediation: "pdb-scale-up", Target: shopAPI, Mode: k4allv1alpha1.RemediationModeAsk,
					Risk: k4allv1alpha1.RemediationRiskNone, Summary: "replicas 1 -> 2 before the drain, back to 1 after",
				}},
			}},
		}},
		Remediations: []k4allv1alpha1.RemediationRecordStatus{{
			ID: "rm-77d0e2", Remediation: "pdb-scale-up", Target: shopAPI, Node: "worker-1.example.lan",
			Hop: "nodes-3f9c0a1b2c3d4e5f", By: k4allv1alpha1.RemediationByApproval, Phase: k4allv1alpha1.RemediationApplying,
		}},
	}
	if !equality.Semantic.DeepEqual(typed.Status.Nodes, wantNodes) {
		t.Errorf("status.nodes decoded:\n%s\nwant:\n%s", asYAML(typed.Status.Nodes), asYAML(wantNodes))
	}
}

// approvalItem is an approval of vm-stop-start for VM vms/<name>, with the
// binding key (release or settingsHash) and fields set or, with a nil
// value, left out.
func approvalItem(name string, fields ...interface{}) map[string]interface{} {
	a := map[string]interface{}{
		"remediation": "vm-stop-start",
		"target":      map[string]interface{}{"group": "kubevirt.io", "kind": "VirtualMachine", "namespace": "vms", "name": name},
	}
	for i := 0; i+1 < len(fields); i += 2 {
		if fields[i+1] == nil {
			delete(a, fields[i].(string))
		} else {
			a[fields[i].(string)] = fields[i+1]
		}
	}
	return a
}

// approvalList is n approvals, one per VM, each with fields.
func approvalList(n int, fields ...interface{}) []interface{} {
	list := make([]interface{}, n)
	for i := range list {
		list[i] = approvalItem(fmt.Sprintf("vm-%d", i), fields...)
	}
	return list
}

// apiCase is a value set on an object, and the API server's answer.
type apiCase struct {
	name  string
	field apiField
	// Part of the API server's refusal; empty when the value is valid.
	refused string
}

// checkAPICases creates newObj() with each case's field set.
func checkAPICases(t *testing.T, c client.Client, newObj func() *unstructured.Unstructured, cases []apiCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			obj := newObj()
			if err := unstructured.SetNestedField(obj.Object, tc.field.value, tc.field.path...); err != nil {
				t.Fatal(err)
			}
			err := c.Create(context.Background(), obj)
			if err == nil {
				// Deleted at once: the ClusterUpgrade of the next case has the same name.
				if err := c.Delete(context.Background(), obj); err != nil {
					t.Fatal(err)
				}
			}
			value := asJSON(t, tc.field.value)
			if len(value) > 200 {
				value = value[:200] + "..."
			}
			switch {
			case tc.refused == "" && err != nil:
				t.Errorf("%s = %s: refused (%v), want it accepted", strings.Join(tc.field.path, "."), value, err)
			case tc.refused != "" && (err == nil || !strings.Contains(err.Error(), tc.refused)):
				t.Errorf("%s = %s: err = %v, want refused with %q", strings.Join(tc.field.path, "."), value, err, tc.refused)
			}
		})
	}
}

var (
	approvalsPath    = []string{"spec", "approvals"}
	confirmPath      = []string{"spec", "drain", "confirmDisruptions"}
	remediationsPath = []string{"spec", "upgrades", "remediations"}
	rolloutApprovals = []string{"spec", "nodes", "rollout", "approvals"}
)

const releasePattern = "should match '^v[0-9]+\\.[0-9]+\\.[0-9]+(-[0-9A-Za-z.-]+)?$'"

// The API server refuses the approvals the operator could not read, and
// accepts the valid counterpart of each.
func TestReadinessAPI_ClusterUpgradeValidation(t *testing.T) {
	c := envtestClient(t)
	newUpgrade := func() *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "k4all.magesgate.com/v1alpha1",
			"kind":       "ClusterUpgrade",
			"metadata":   map[string]interface{}{"name": k4allv1alpha1.ClusterUpgradeName},
			"spec":       map[string]interface{}{"targetRelease": "v2.8.0"},
		}}
	}
	one := func(fields ...interface{}) apiField {
		return apiField{approvalsPath, []interface{}{approvalItem("gpu-01", fields...)}}
	}
	checkAPICases(t, c, newUpgrade, []apiCase{
		{name: "decision Apply", field: one("release", "v2.8.0", "decision", "Apply")},
		{name: "decision Accept", field: one("release", "v2.8.0", "decision", "Accept")},
		{name: "no decision", field: one("release", "v2.8.0")},
		{name: "decision in lower case", field: one("release", "v2.8.0", "decision", "apply"), refused: `Unsupported value: "apply"`},
		{name: "decision Skip", field: one("release", "v2.8.0", "decision", "Skip"), refused: `Unsupported value: "Skip"`},
		{name: "release v2.8.0-rc.1", field: one("release", "v2.8.0-rc.1")},
		{name: "release without v", field: one("release", "2.8.0"), refused: releasePattern},
		{name: "release without patch", field: one("release", "v2.8"), refused: releasePattern},
		{name: "release latest", field: one("release", "latest"), refused: releasePattern},
		{name: "no release", field: one(), refused: "Required value"},
		{name: "no target", field: one("release", "v2.8.0", "target", nil), refused: "Required value"},
		{
			name:    "a target without a name",
			field:   one("release", "v2.8.0", "target", map[string]interface{}{"kind": "VirtualMachine"}),
			refused: "Required value",
		},
		{name: "an approval for one node", field: one("release", "v2.8.0", "node", "worker-1.example.lan")},
		{name: "256 approvals", field: apiField{approvalsPath, approvalList(256, "release", "v2.8.0")}},
		{
			name:    "257 approvals",
			field:   apiField{approvalsPath, approvalList(257, "release", "v2.8.0")},
			refused: "must have at most 256 items",
		},
		{name: "confirmDisruptions", field: apiField{confirmPath, true}},
	})
}

// The API server refuses the modes and the rollout approvals the operator
// could not read, and accepts the valid counterpart of each.
func TestReadinessAPI_ClusterConfigValidation(t *testing.T) {
	c := envtestClient(t)
	newConfig := func() *unstructured.Unstructured {
		obj := minimalClusterConfig("")
		obj.SetGenerateName("readiness-api-")
		return obj
	}
	modes := func(mode interface{}) apiField {
		return apiField{remediationsPath, map[string]interface{}{"vm-stop-start": "ask", "pdb-relax-for-node": mode}}
	}
	one := func(fields ...interface{}) apiField {
		return apiField{rolloutApprovals, []interface{}{approvalItem("gpu-01", fields...)}}
	}
	const hash = "3f9c0a1b2c3d4e5f"
	const hashPattern = "should match '^[0-9a-f]{16}$'"
	checkAPICases(t, c, newConfig, []apiCase{
		{name: "mode auto", field: modes("auto")},
		{name: "mode ask", field: modes("ask")},
		{name: "mode off", field: modes("off")},
		{name: "mode Ask", field: modes("Ask"), refused: `Unsupported value: "Ask"`},
		{name: "mode always", field: modes("always"), refused: `Unsupported value: "always"`},
		// What kubectl sends for an unquoted off in YAML.
		{name: "mode false", field: modes(false), refused: "must be of type string"},
		// The operator names it in condition UnknownRemediation.
		{name: "an id the catalog does not know", field: apiField{remediationsPath, map[string]interface{}{"no-such-remediation": "auto"}}},
		{name: "rollout approval", field: one("settingsHash", hash, "decision", "Apply")},
		{name: "rollout approval Accept for one node", field: one("settingsHash", hash, "decision", "Accept", "node", "worker-1")},
		{name: "rollout approval without decision", field: one("settingsHash", hash)},
		{name: "rollout approval decision Skip", field: one("settingsHash", hash, "decision", "Skip"), refused: `Unsupported value: "Skip"`},
		{name: "rollout approval without settingsHash", field: one(), refused: "Required value"},
		{name: "settingsHash of 15 digits", field: one("settingsHash", hash[:15]), refused: hashPattern},
		{name: "settingsHash in upper case", field: one("settingsHash", strings.ToUpper(hash)), refused: hashPattern},
		{name: "256 rollout approvals", field: apiField{rolloutApprovals, approvalList(256, "settingsHash", hash)}},
		{
			name:    "257 rollout approvals",
			field:   apiField{rolloutApprovals, approvalList(257, "settingsHash", hash)},
			refused: "must have at most 256 items",
		},
	})
}
