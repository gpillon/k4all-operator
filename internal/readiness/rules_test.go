package readiness

import (
	"strings"
	"testing"
	"testing/fstest"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

func TestBuiltinRulesLoadAndCompile(t *testing.T) {
	rs, err := Builtin()
	if err != nil {
		t.Fatalf("the embedded rules do not load: %v", err)
	}
	if len(rs.Problems) > 0 {
		t.Fatalf("embedded rules that do not compile: %v", rs.Problems)
	}
	ids := make([]string, 0, len(rs.Rules))
	for _, r := range rs.Rules {
		ids = append(ids, r.ID)
	}
	want := []string{"CNPGSingleInstance", "CNPGSwitchover", "VMLiveMigrates", "CephDaemonsHere", "RookOSDBudget", "RookMonBudget"}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Errorf("rules %v, want %v", ids, want)
	}
	allow := strings.Join(rs.CephHealthAllowlist, ",")
	if allow != "RECENT_CRASH,RECENT_MGR_MODULE_CRASH,BLUESTORE_SLOW_OP_ALERT,POOL_NO_REDUNDANCY,TOO_FEW_OSDS" {
		t.Errorf("Ceph allowlist %s", allow)
	}
}

const header = "apiVersion: drain-rules.k4all.magesgate.com/v1\n"

func TestRuleFileErrorsFailToLoad(t *testing.T) {
	for name, file := range map[string]string{
		"unknown remediation": header + `rules:
  - {id: Foo, severity: Blocks, when: "true", message: "'x'", remediations: [no-such-fix]}`,
		"unknown key":   header + "rules:\n  - {id: Foo, severity: Info, when: 'true', message: \"'x'\", wen: 'true'}",
		"api version":   "apiVersion: v1\nrules: []",
		"severity":      header + "rules:\n  - {id: Foo, severity: Fatal, when: 'true', message: \"'x'\"}",
		"built-in kind": header + "rules:\n  - {id: PDBNeverAllows, severity: Info, when: 'true', message: \"'x'\"}",
		"id":            header + "rules:\n  - {id: foo-bar, severity: Info, when: 'true', message: \"'x'\"}",
		"supersedes":    header + "rules:\n  - {id: Foo, severity: Info, when: 'true', message: \"'x'\", supersedes: [Nothing]}",
		"object":        header + "rules:\n  - {id: Foo, severity: Info, when: 'true', message: \"'x'\", object: node}",
		"duplicate id": header + `rules:
  - {id: Foo, severity: Info, when: "true", message: "'x'"}
  - {id: Foo, severity: Info, when: "true", message: "'y'"}`,
		"auto not allowed": header + `remediations:
  - {id: fix, title: Fix, risk: None, defaultMode: auto, target: pod, action: {type: Acknowledge}}`,
		"action type": header + `remediations:
  - {id: fix, title: Fix, risk: None, defaultMode: ask, target: pod, action: {type: DeleteEverything}}`,
		"merge patch without set": header + `remediations:
  - {id: fix, title: Fix, risk: None, defaultMode: ask, target: owner, action: {type: MergePatch}}`,
		"risk": header + `remediations:
  - {id: fix, title: Fix, risk: DataLoss, defaultMode: ask, target: pod, action: {type: Acknowledge}}`,
		"allowlist": header + "cephHealthAllowlist: [recent crash]",
		"off unquoted": header + `remediations:
  - {id: fix, title: Fix, risk: None, defaultMode: off, target: pod, action: {type: Acknowledge}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(fstest.MapFS{"a.yaml": {Data: []byte(file)}}); err == nil {
				t.Fatal("it loads")
			}
		})
	}
}

func TestDuplicateIDsAcrossFiles(t *testing.T) {
	rule := header + "rules:\n  - {id: Foo, severity: Info, when: 'true', message: \"'x'\"}"
	_, err := Load(fstest.MapFS{"a.yaml": {Data: []byte(rule)}, "b.yaml": {Data: []byte(rule)}})
	if err == nil || !strings.Contains(err.Error(), "taken in a.yaml") {
		t.Fatalf("err %v", err)
	}
}

func TestBrokenRuleIsSkippedAndNamed(t *testing.T) {
	rs, err := Load(fstest.MapFS{"broken.yaml": {Data: []byte(header + `rules:
  - {id: Broken, severity: Blocks, when: "pod.metadata.name ==", message: "'x'"}
  - {id: NotABool, severity: Blocks, when: "'yes'", message: "'x'"}
  - {id: Works, severity: Info, when: "pod.metadata.name.startsWith('web')", message: "'web pod ' + pod.metadata.name"}
`)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rs.Rules) != 1 || rs.Rules[0].ID != "Works" {
		t.Fatalf("rules %v", rs.Rules)
	}
	s := &Snapshot{Nodes: three()}
	s.Pods = append(s.Pods, pod("web-1", "boot", ownedBy("apps/v1", "ReplicaSet", "web")))
	res := Evaluate(s, rs, Options{Release: "v2.7.2"})
	reason, msg, invalid := res.RulesInvalid()
	if !invalid || reason != k4allv1alpha1.ReasonRuleCompileError || !strings.Contains(msg, "Broken") || !strings.Contains(msg, "NotABool") {
		t.Errorf("RulesInvalid %v %s %q", invalid, reason, msg)
	}
	if f := findingOf(res.Node("boot"), "Works"); f == nil || f.Message != "web pod web-1" {
		t.Errorf("the rule that compiles gives %v", f)
	}
}

func TestCatalogEntriesLoadAndAreOffered(t *testing.T) {
	rs, err := Load(fstest.MapFS{"cnpg.yaml": {Data: []byte(header + `rules:
  - id: TestSingle
    severity: Blocks
    when: pdbs.exists(b, b.neverAllows) && pod.metadata.labels.app == 'db'
    supersedes: [PDBNeverAllows]
    object: owner
    message: "'stuck ' + pod.metadata.name"
    remediations: [maintenance-window, add-replica]
remediations:
  - id: maintenance-window
    title: Maintenance window for the hop
    risk: Downtime
    defaultMode: ask
    autoAllowed: true
    target: owner
    action: {type: MergePatch, set: {spec: {nodeMaintenanceWindow: {inProgress: true, reusePVC: true}}}}
    readyWhen: "!pdbs.exists(b, b.neverAllows)"
    restoreWhen: node.done
    restoredWhen: owner.status.readyInstances == owner.spec.instances
    summary: down until the node is back
  - id: add-replica
    title: Add a replica
    risk: None
    defaultMode: ask
    target: owner
    action: {type: MergePatch, set: {spec: {instances: 2}}}
    readyTimeoutMinutes: 20
  - id: relax
    title: Relax the budget
    risk: Downtime
    defaultMode: "off"
    target: pdb
    action: {type: PDBRelax}
    for: [PDBNeverAllows, BarePod]
    offerWhen: "!has(pod.metadata.labels) || pod.metadata.labels[?'pinned'].orValue('') != 'yes'"
`)}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rs.Problems) > 0 {
		t.Fatal(rs.Problems)
	}
	mw := rs.Remediation("maintenance-window")
	if mw == nil || mw.ReadyTimeout() != DefaultReadyTimeoutMinutes || mw.ReadyWhenCond == nil || mw.Action.Type != "MergePatch" {
		t.Fatalf("maintenance-window %+v", mw)
	}
	if rs.Remediation("add-replica").ReadyTimeout() != 20 {
		t.Error("readyTimeoutMinutes")
	}
	if ok, err := mw.RestoreWhenCond.Eval(Facts{"node": map[string]any{"done": true}}); err != nil || !ok {
		t.Errorf("restoreWhen %v %v", ok, err)
	}

	s := &Snapshot{Nodes: three(), ClusterConfig: &k4allv1alpha1.ClusterConfig{Spec: k4allv1alpha1.ClusterConfigSpec{
		Upgrades: &k4allv1alpha1.UpgradesConfig{Remediations: map[string]k4allv1alpha1.RemediationMode{
			"maintenance-window": k4allv1alpha1.RemediationModeAuto,
			"add-replica":        k4allv1alpha1.RemediationModeAuto, // not autoAllowed: read as its default
		}}}}}
	deployment(s, "db", "boot")
	deployment(s, "bare-ish", "w1")
	s.PDBs = append(s.PDBs, pdb("db", "db", 0, 1, 1, 1), pdb("other", "bare-ish", 0, 1, 1, 1))
	res := Evaluate(s, rs, Options{Release: "v2.7.2"})
	f := findingOf(res.Node("boot"), "TestSingle")
	if f == nil {
		t.Fatalf("no finding: %v", res.Node("boot").Findings)
	}
	if findingOf(res.Node("boot"), KindPDBNeverAllows) != nil {
		t.Error("PDBNeverAllows was not superseded")
	}
	got := map[string]k4allv1alpha1.RemediationMode{}
	order := make([]string, 0, len(f.Remediations))
	for _, r := range f.Remediations {
		got[r.Remediation] = r.Mode
		order = append(order, r.Remediation)
		if r.Target.Kind != kindDeployment || r.Target.Name != "db" {
			t.Errorf("%s targets %v", r.Remediation, r.Target)
		}
	}
	if strings.Join(order, ",") != "maintenance-window,add-replica" {
		t.Errorf("offered %v", order)
	}
	if got["maintenance-window"] != k4allv1alpha1.RemediationModeAuto || got["add-replica"] != k4allv1alpha1.RemediationModeAsk {
		t.Errorf("modes %v", got)
	}
	// The catalog's for: offered on the built-in kind, its target the budget.
	g := findingOf(res.Node("w1"), KindPDBNeverAllows)
	if g == nil || len(g.Remediations) != 1 {
		t.Fatalf("PDBNeverAllows on w1: %+v", g)
	}
	if r := g.Remediations[0]; r.Remediation != "relax" || r.Mode != k4allv1alpha1.RemediationModeOff ||
		r.Target.Kind != "PodDisruptionBudget" || r.Target.Name != "other" {
		t.Errorf("relax offered as %+v", r)
	}
}

func TestExpectedDenial(t *testing.T) {
	rs, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	migrates := Facts{"vmi": map[string]any{"migrates": true}}
	if !rs.ExpectedDenial(migrates, `admission webhook "virt-launcher-eviction-interceptor.kubevirt.io" denied the request: Eviction triggered evacuation of VMI "apps/web"`) {
		t.Error("KubeVirt's evacuation denial is not expected")
	}
	if rs.ExpectedDenial(Facts{"vmi": map[string]any{}}, "Eviction triggered evacuation") {
		t.Error("expected for a pod that runs no migrating VM")
	}
	if rs.ExpectedDenial(migrates, "VMI apps/web is configured with an eviction strategy but is not live-migratable") {
		t.Error("another denial is expected")
	}
}
