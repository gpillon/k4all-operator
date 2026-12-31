package clusterupgrade

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/readiness"
	"github.com/gpillon/k4all-operator/internal/remediation"
	"github.com/gpillon/k4all-operator/internal/upgradegraph"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The live check of the next node (readiness, OP-05): every finding that
// blocks holds it before its cordon, as v0.5.8 and later did for budgets
// that never allow a disruption (k4all#87) and bare pods (k4all#99).

// lastRelease is the newest release of graph.
const lastRelease = "v2.7.0"

// checked is a readiness check of threeNodes: nodes' findings by node, and
// the cluster's.
func checked(nodes map[string][]readiness.Finding, cluster ...readiness.Finding) *readiness.Result {
	r := &readiness.Result{Cluster: cluster, Report: k4allv1alpha1.ReadinessReport{
		CheckedAt: metav1.NewTime(now), Release: lastRelease, Hops: 3, DryRun: true}}
	for _, name := range []string{"cp-0", "cp-1", "w-0"} {
		fs := nodes[name]
		for i := range fs {
			fs[i].Node = name
		}
		r.Nodes = append(r.Nodes, readiness.NodeResult{Name: name, Findings: fs})
	}
	return r
}

func found(sev k4allv1alpha1.FindingSeverity, kind string, object k4allv1alpha1.ObjectRef, msg string, pods ...string) readiness.Finding {
	return readiness.Finding{Finding: k4allv1alpha1.Finding{Severity: sev, Kind: kind, Object: object, Message: msg}, Pods: pods}
}

func ref(group, kind, namespace, name string) k4allv1alpha1.ObjectRef {
	return k4allv1alpha1.ObjectRef{Group: group, Kind: kind, Namespace: namespace, Name: name}
}

// The findings of each kind that blocks, as the engine words them.
var (
	pdbNeverAllows = found(k4allv1alpha1.FindingBlocks, readiness.KindPDBNeverAllows,
		ref("policy", "PodDisruptionBudget", "db", "app-pg-primary"),
		"allows no disruption of pod db/app-pg-1 (1 of 1 pods healthy, 1 needed): its drain would wait for ever",
		"db/app-pg-1")
	cnpgSingle = found(k4allv1alpha1.FindingBlocks, readiness.KindCNPGSingleInstance,
		ref("postgresql.cnpg.io", "Cluster", "db", "app-pg"),
		"single-instance CloudNativePG primary app-pg-1: PDB app-pg-primary allows no disruption",
		"db/app-pg-1")
	pdbExhausted = found(k4allv1alpha1.FindingBlocks, readiness.KindPDBExhausted,
		ref("policy", "PodDisruptionBudget", "web", "web"),
		"3 of its pods are on cp-0 and it allows 1 at a time; 2 of them can only come back on this node, "+
			"so after the first evictions the rest would wait for ever", "web/web-0", "web/web-1", "web/web-2")
	vmNotMigratable = found(k4allv1alpha1.FindingBlocks, readiness.KindVMNotMigratable,
		ref("kubevirt.io", "VirtualMachine", "vms", "gpu-01"),
		"eviction strategy LiveMigrate, but it cannot migrate live: LiveMigratable is False (HostDeviceNotLiveMigratable); "+
			"KubeVirt refuses its eviction for ever", "vms/virt-launcher-gpu-01-abcde")
	barePod = found(k4allv1alpha1.FindingBlocks, readiness.KindBarePod, ref("", "Pod", "default", "debug-x"),
		"declares no controller: a drain would delete it for good, and nothing recreates it; delete it, or recreate it under a controller",
		"default/debug-x")
	cephNotHealthy = found(k4allv1alpha1.FindingBlocks, readiness.KindCephNotHealthy,
		ref("ceph.rook.io", "CephCluster", "rook-ceph", "rook-ceph"), "HEALTH_WARN: OSD_DOWN (1 osds down)")
	vmShutdown = found(k4allv1alpha1.FindingDisrupts, readiness.KindVMShutdown, ref("kubevirt.io", "VirtualMachine", "vms", "web-01"),
		"the drain shuts the VM down; it starts again at once on w-0", "vms/virt-launcher-web-01-fghij")
	allReplicasHere = found(k4allv1alpha1.FindingInfo, readiness.KindAllReplicasHere, ref("", "Node", "", "cp-0"),
		"1 workload has every replica here and no budget, down while it restarts elsewhere: default/app")
	operatorHere = found(k4allv1alpha1.FindingInfo, readiness.KindOperatorHere, ref("", "Pod", "k4all-system", "k4all-operator-x"),
		"the operator's own pod: it drains this node last and moves itself last", "k4all-system/k4all-operator-x")
)

// The node messages, whose start the k4all addon parses (v0.6.1's words).
const (
	budgetMessage = "cannot be drained: PDB db/app-pg-primary allows no disruption of pod db/app-pg-1 " +
		"(a single-instance CloudNativePG cluster? see docs/upgrades.md, Drains that never end); the node is not cordoned"
	barePodMessage = "runs pods that declare no controller: default/debug-x (a drain would delete them, " +
		"and nothing recreates them: delete them, recreate them under a controller, or accept that each is lost: approve acknowledge for it with decision Accept, after the pod was made; see docs/upgrades.md, " +
		"Pods that declare no controller); the node is not cordoned"
)

// bootstrap is cp-0's status, the node threeNodes upgrade first.
func bootstrap(t *testing.T, status k4allv1alpha1.ClusterUpgradeStatus) k4allv1alpha1.NodeUpgradeStatus {
	t.Helper()
	for _, n := range status.Nodes {
		if n.Name == bootstrapNode {
			return n
		}
	}
	t.Fatal("no node cp-0 in the status")
	return k4allv1alpha1.NodeUpgradeStatus{}
}

func apiFindings(fs ...readiness.Finding) []k4allv1alpha1.Finding {
	out := make([]k4allv1alpha1.Finding, 0, len(fs))
	for _, f := range fs {
		out = append(out, f.Finding)
	}
	return out
}

func TestDecide_HoldsTheNextNodeOnEachFindingThatBlocks(t *testing.T) {
	for _, tc := range []struct {
		name    string
		check   *readiness.Result
		message string
		reason  string // of the condition Blocked
	}{
		{"a budget that never allows", checked(map[string][]readiness.Finding{"cp-0": {pdbNeverAllows}}),
			budgetMessage, "DrainBlocked"},
		{"a single-instance CloudNativePG cluster, in the budget's words", checked(map[string][]readiness.Finding{"cp-0": {cnpgSingle}}),
			budgetMessage, "DrainBlocked"},
		{"a budget exhausted", checked(map[string][]readiness.Finding{"cp-0": {pdbExhausted}}),
			"PDBExhausted web/web: " + pdbExhausted.Message + "; the node is not cordoned", "DrainBlocked"},
		{"a VM that cannot migrate", checked(map[string][]readiness.Finding{"cp-0": {vmNotMigratable}}),
			"VMNotMigratable vms/gpu-01: " + vmNotMigratable.Message + "; the node is not cordoned", "DrainBlocked"},
		{"a bare pod", checked(map[string][]readiness.Finding{"cp-0": {barePod}}),
			barePodMessage, "DrainBlocked"},
		{"Ceph not healthy", checked(nil, cephNotHealthy),
			"CephNotHealthy rook-ceph/rook-ceph: HEALTH_WARN: OSD_DOWN (1 osds down); the node is not cordoned", "CephNotHealthy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := Input{Spec: target(lastRelease), Nodes: threeNodes("v2.5.0"), Graph: graph(t), Now: now, Readiness: tc.check}
			status, actions := Decide(in)

			expectActions(t, actions)
			cp0 := bootstrap(t, status)
			if cp0.Phase != k4allv1alpha1.NodeUpgradePending || cp0.Reason != k4allv1alpha1.NodeReasonDrainBlocked {
				t.Errorf("cp-0 = %s/%s, want Pending/DrainBlocked", cp0.Phase, cp0.Reason)
			}
			if cp0.Message != tc.message {
				t.Errorf("cp-0 message\n got %q\nwant %q", cp0.Message, tc.message)
			}
			if len(cp0.Blockers) != 1 || cp0.Blockers[0].Kind != tc.check.Holding("cp-0", false)[0].Kind {
				t.Errorf("cp-0 blockers = %+v", cp0.Blockers)
			}
			if status.Phase != k4allv1alpha1.ClusterUpgradeProgressing || !strings.HasPrefix(status.Message, "v2.6.0: cp-0 ") {
				t.Errorf("upgrade = %s %q, want Progressing, naming cp-0", status.Phase, status.Message)
			}
			if c := condition(status, k4allv1alpha1.ConditionBlocked); c == nil || c.Status != metav1.ConditionTrue ||
				c.Reason != tc.reason || c.Message != status.Message {
				t.Errorf("Blocked = %+v, want True/%s with the message", c, tc.reason)
			}
		})
	}
}

// The words of v0.6.1 for a budget and for bare pods stay, byte for byte:
// the k4all addon 0.2.1 parses them. The other findings come first.
func TestDecide_KeepsTheWordsOfV061(t *testing.T) {
	in := Input{Spec: target(lastRelease), Nodes: threeNodes("v2.5.0"), Graph: graph(t), Now: now}

	in.Readiness = checked(map[string][]readiness.Finding{"cp-0": {pdbNeverAllows, barePod}})
	status, _ := Decide(in)
	want := "v2.6.0: cp-0 cannot be drained: PDB db/app-pg-primary allows no disruption " +
		"of pod db/app-pg-1 (a single-instance CloudNativePG cluster? see docs/upgrades.md, " +
		"Drains that never end); runs pods that declare no controller: default/debug-x (a drain would delete " +
		"them, and nothing recreates them: delete them, recreate them under a controller, or accept that each is lost: approve acknowledge for it with decision Accept, after the pod was made; see " +
		"docs/upgrades.md, Pods that declare no controller); the node is not cordoned"
	if status.Message != want {
		t.Errorf("message\n got %q\nwant %q", status.Message, want)
	}

	t.Run("names every budget, up to three", func(t *testing.T) {
		fs := make([]readiness.Finding, 0, 4)
		for _, b := range []struct{ pdb, pod string }{{"p1", "a/x"}, {"p2", "a/y"}, {"p3", "b/z"}, {"p4", "c/w"}} {
			fs = append(fs, found(k4allv1alpha1.FindingBlocks, readiness.KindPDBNeverAllows,
				ref("policy", "PodDisruptionBudget", b.pod[:1], b.pdb), "allows no disruption", b.pod))
		}
		in.Readiness = checked(map[string][]readiness.Finding{"cp-0": fs})
		status, _ := Decide(in)
		for _, part := range []string{"PDB a/p1 allows no disruption of pod a/x; PDB a/p2", "PDB b/p3", "and 1 more"} {
			if !strings.Contains(status.Message, part) {
				t.Errorf("message = %q, want %q in it", status.Message, part)
			}
		}
	})

	t.Run("names three bare pods and counts the rest", func(t *testing.T) {
		fs := make([]readiness.Finding, 0, 4)
		for _, p := range []string{"a/p1", "a/p2", "b/p3", "c/p4"} {
			ns, name, _ := strings.Cut(p, "/")
			fs = append(fs, found(k4allv1alpha1.FindingBlocks, readiness.KindBarePod, ref("", "Pod", ns, name), "declares no controller", p))
		}
		in.Readiness = checked(map[string][]readiness.Finding{"cp-0": fs})
		status, _ := Decide(in)
		if !strings.Contains(status.Message, "declare no controller: a/p1, a/p2, b/p3, and 1 more (") {
			t.Errorf("message = %q, want three pods named and one counted", status.Message)
		}
	})

	t.Run("another kind comes first", func(t *testing.T) {
		in.Readiness = checked(map[string][]readiness.Finding{"cp-0": {vmNotMigratable, cnpgSingle}})
		cp0 := bootstrap(t, mustDecide(in))
		want := "VMNotMigratable vms/gpu-01: " + vmNotMigratable.Message + "; " + budgetMessage
		if cp0.Message != want {
			t.Errorf("cp-0 message\n got %q\nwant %q", cp0.Message, want)
		}
	})
}

func mustDecide(in Input) k4allv1alpha1.ClusterUpgradeStatus {
	status, _ := Decide(in)
	return status
}

func TestDecide_DisruptsAndInfoDoNotHold(t *testing.T) {
	in := Input{Spec: target(lastRelease), Nodes: threeNodes("v2.5.0"), Graph: graph(t), Now: now,
		Readiness: checked(map[string][]readiness.Finding{"cp-0": {vmShutdown, allReplicasHere}})}

	status, actions := Decide(in)
	expectActions(t, actions, Action{Kind: Cordon, Node: "cp-0"})
	if cp0 := bootstrap(t, status); len(cp0.Blockers) != 0 || cp0.Reason != "" {
		t.Errorf("cp-0 = %+v, want no blockers", cp0)
	}
	if c := condition(status, k4allv1alpha1.ConditionBlocked); c == nil || c.Status != metav1.ConditionFalse {
		t.Errorf("Blocked = %+v, want False", c)
	}

	// drain.confirmDisruptions: a finding that disrupts waits for an answer
	// (spec.approvals, OP-06); Info still never holds.
	in.Spec.Drain.ConfirmDisruptions = true
	status, actions = Decide(in)
	expectActions(t, actions)
	cp0 := bootstrap(t, status)
	if cp0.Phase != k4allv1alpha1.NodeUpgradePending || cp0.Reason != k4allv1alpha1.NodeReasonWaitingForApproval ||
		!reflect.DeepEqual(cp0.Blockers, apiFindings(vmShutdown)) {
		t.Errorf("cp-0 = %s/%s %+v, want Pending/WaitingForApproval on the VM", cp0.Phase, cp0.Reason, cp0.Blockers)
	}
	if want := "v2.6.0: cp-0 waits for an answer: VMShutdown vms/web-01: " + vmShutdown.Message + "; the node is not cordoned"; status.Message != want {
		t.Errorf("message\n got %q\nwant %q", status.Message, want)
	}
	if c := condition(status, k4allv1alpha1.ConditionBlocked); c == nil || c.Reason != "WaitingForApproval" {
		t.Errorf("Blocked = %+v, want WaitingForApproval", c)
	}

	in.Readiness = checked(map[string][]readiness.Finding{"cp-0": {allReplicasHere}})
	if _, actions := Decide(in); len(actions) != 1 || actions[0].Kind != Cordon {
		t.Errorf("actions = %+v with Info only, want the cordon", actions)
	}
}

// A blocker can go away by itself (the admin scaled the database, Ceph
// healed): the next reconcile's check finds nothing, and the node is
// cordoned as before.
func TestDecide_CordonsOnceTheBlockerIsGone(t *testing.T) {
	in := Input{Spec: target(lastRelease), Nodes: threeNodes("v2.5.0"), Graph: graph(t), Now: now,
		Readiness: checked(map[string][]readiness.Finding{"cp-0": {cnpgSingle}})}
	held, actions := Decide(in)
	expectActions(t, actions)

	in.Previous, in.Now = held, now.Add(30*time.Second)
	in.Readiness = checked(nil)
	status, actions := Decide(in)
	expectActions(t, actions, Action{Kind: Cordon, Node: "cp-0"})
	cp0 := bootstrap(t, status)
	if cp0.Phase != k4allv1alpha1.NodeUpgradeDraining || len(cp0.Blockers) != 0 || cp0.Reason != "" {
		t.Errorf("cp-0 = %s/%s %+v, want Draining without blockers", cp0.Phase, cp0.Reason, cp0.Blockers)
	}
	c := condition(status, k4allv1alpha1.ConditionBlocked)
	if c == nil || c.Status != metav1.ConditionFalse || !c.LastTransitionTime.Time.Equal(in.Now) {
		t.Errorf("Blocked = %+v, want False since now", c)
	}

	t.Run("a blocker on another node waits for its turn", func(t *testing.T) {
		in.Readiness = checked(map[string][]readiness.Finding{"w-0": {cnpgSingle}})
		_, actions := Decide(in)
		expectActions(t, actions, Action{Kind: Cordon, Node: "cp-0"})
	})
}

// A single node is not drained: nothing holds it, and the check sends it no
// dry run.
func TestDecide_SingleNodeIsNeverHeld(t *testing.T) {
	r := &readiness.Result{Cluster: []readiness.Finding{cephNotHealthy}, Nodes: []readiness.NodeResult{
		{Name: "k4all", Single: true, Findings: []readiness.Finding{cnpgSingle, barePod}}}}
	status, actions := Decide(Input{
		Spec:      k4allv1alpha1.ClusterUpgradeSpec{TargetRelease: firstHop, Drain: k4allv1alpha1.DrainSpec{ConfirmDisruptions: true}},
		Nodes:     []Node{node("k4all", "bootstrap", "v2.5.0")},
		Graph:     graph(t),
		Now:       now,
		Readiness: r,
	})

	expectActions(t, actions, Action{Kind: Cordon, Node: "k4all"}, Action{Kind: SetTarget, Node: "k4all", Release: firstHop})
	if c := condition(status, k4allv1alpha1.ConditionBlocked); c == nil || c.Status != metav1.ConditionFalse {
		t.Errorf("Blocked = %+v, want False", c)
	}
}

// What a check finds on a node already cordoned never stops its drain: it
// goes on as before, up to its timeout. A refused eviction is a blocker of
// kind EvictionRefused meanwhile.
func TestDecide_RefusedEvictionsAreBlockersWhileTheDrainGoesOn(t *testing.T) {
	in := draining(t, now.Add(-time.Minute), 1)
	in.Readiness = checked(map[string][]readiness.Finding{"cp-0": {pdbNeverAllows, barePod}})
	status, actions := Decide(in)
	expectActions(t, actions, Action{Kind: Evict, Node: "cp-0", Pods: []string{"default/app-0"}})

	refused := found(k4allv1alpha1.FindingBlocks, readiness.KindEvictionRefused, ref("policy", "PodDisruptionBudget", "default", "app"),
		"the eviction of pod default/app-0 is refused: PDB default/app needs 1 healthy pods and has 1 currently (PDBNeverAllows)")
	NoteRefusedEvictions(in, &status, "cp-0", []string{"PDB default/app needs 1 healthy pods and has 1 currently"},
		apiFindings(refused))

	cp0 := bootstrap(t, status)
	if cp0.Phase != k4allv1alpha1.NodeUpgradeDraining || cp0.Reason != k4allv1alpha1.NodeReasonDrainBlocked ||
		!reflect.DeepEqual(cp0.Blockers, apiFindings(refused)) {
		t.Errorf("cp-0 = %s/%s %+v, want Draining/DrainBlocked with the refusal", cp0.Phase, cp0.Reason, cp0.Blockers)
	}
	if want := "1 pods left: default/app-0; PDB default/app needs 1 healthy pods and has 1 currently"; cp0.Message != want {
		t.Errorf("cp-0 message = %q, want the drain's words as before: %q", cp0.Message, want)
	}
	if c := condition(status, k4allv1alpha1.ConditionBlocked); c == nil || c.Status != metav1.ConditionTrue || c.Reason != "DrainBlocked" {
		t.Errorf("Blocked = %+v, want True/DrainBlocked", c)
	}

	t.Run("the drain times out as before", func(t *testing.T) {
		in := draining(t, now.Add(-31*time.Minute), 1)
		in.Previous = status
		in.Previous.Nodes[0].DrainStartedAt = &metav1.Time{Time: now.Add(-31 * time.Minute)}
		status, actions := Decide(in)
		expectActions(t, actions)
		cp0 := bootstrap(t, status)
		if cp0.Phase != k4allv1alpha1.NodeUpgradeFailed || cp0.Reason != k4allv1alpha1.NodeReasonDrainTimeout || len(cp0.Blockers) != 0 {
			t.Errorf("cp-0 = %s/%s %+v, want Failed/DrainTimeout", cp0.Phase, cp0.Reason, cp0.Blockers)
		}
		if c := condition(status, k4allv1alpha1.ConditionBlocked); c == nil || c.Status != metav1.ConditionFalse {
			t.Errorf("Blocked = %+v, want False once the node failed", c)
		}
	})

	t.Run("without a refusal the node is not blocked", func(t *testing.T) {
		status, _ := Decide(in)
		NoteRefusedEvictions(in, &status, "cp-0", nil, nil)
		if cp0 := bootstrap(t, status); cp0.Reason != "" || len(cp0.Blockers) != 0 {
			t.Errorf("cp-0 = %+v", cp0)
		}
	})
}

// The operator's own pod is worth knowing, never a blocker: its node goes
// last of its role, drains, and the operator evicts itself last (k4all#97).
func TestDecide_OperatorHereNeverHolds(t *testing.T) {
	in := Input{Spec: target(lastRelease), Nodes: threeNodes("v2.5.0"), Graph: graph(t), Now: now, SelfNode: "cp-0",
		Readiness: checked(map[string][]readiness.Finding{"cp-0": {operatorHere}})}
	_, actions := Decide(in)
	expectActions(t, actions, Action{Kind: Cordon, Node: "cp-0"})
}

func TestDecide_WritesTheReportAndRulesInvalid(t *testing.T) {
	in := Input{Spec: target(lastRelease), Nodes: threeNodes("v2.5.0"), Graph: graph(t), Now: now}
	previous := &k4allv1alpha1.ReadinessReport{Release: "v2.6.0"}
	in.Previous.Readiness = previous
	// The records come from their targets (remediation.Rebuild), with or
	// without a check.
	in.Records = []remediation.Observed{{OnTarget: true, RemediationRecordStatus: k4allv1alpha1.RemediationRecordStatus{
		ID: "rm-1", Node: "cp-0", Hop: "v2.6.0", Phase: k4allv1alpha1.RemediationApplied}}}

	status, _ := Decide(in)
	if status.Readiness != previous || len(status.Remediations) != 1 {
		t.Errorf("readiness %+v, remediations %+v: want the previous report and the records kept without a check", status.Readiness, status.Remediations)
	}
	if c := condition(status, k4allv1alpha1.ConditionRulesInvalid); c != nil {
		t.Errorf("RulesInvalid = %+v without a check", c)
	}

	in.Readiness = checked(nil)
	in.Readiness.Problems = []readiness.Problem{{ID: "CNPGSingleInstance", File: "cnpg.yaml",
		Reason: k4allv1alpha1.ReasonRuleEvaluationError, Message: "no such key"}}
	status, _ = Decide(in)
	if status.Readiness == nil || status.Readiness.Release != lastRelease || !status.Readiness.DryRun {
		t.Errorf("readiness = %+v, want the check's report", status.Readiness)
	}
	if c := condition(status, k4allv1alpha1.ConditionRulesInvalid); c == nil || c.Status != metav1.ConditionTrue ||
		c.Reason != k4allv1alpha1.ReasonRuleEvaluationError || !strings.Contains(c.Message, "CNPGSingleInstance") {
		t.Errorf("RulesInvalid = %+v", c)
	}
	in.Readiness.Problems = nil
	status, _ = Decide(in)
	if c := condition(status, k4allv1alpha1.ConditionRulesInvalid); c == nil || c.Status != metav1.ConditionFalse || c.Reason != "Valid" {
		t.Errorf("RulesInvalid = %+v, want False/Valid", c)
	}
}

// The report of an upgrade that is over goes: it says "nothing will stop the
// upgrade", and none is ahead (#257).
func TestDecide_TheReportGoesWithItsUpgrade(t *testing.T) {
	newest := graph28(t)
	newest.Releases = slices.DeleteFunc(newest.Releases, func(r upgradegraph.Release) bool { return r.Version == newMinor })
	patched := Input{Spec: target(newestPatch), Nodes: threeNodes(nodePatch), ManifestRelease: newestPatch, Graph: newest, Now: now}
	byHand := patched
	byHand.Spec = target("")
	unread := patched
	unread.Graph, unread.GraphErr = nil, errors.New("503")
	running := patched
	running.ManifestRelease = nodePatch
	older := patched
	older.Spec, older.Nodes, older.ManifestRelease = target(""), threeNodes("v2.8.0"), "v2.8.0"
	for name, tc := range map[string]struct {
		in    Input
		of    string // the release of the last report
		stays bool
	}{
		"the cluster patch is synced":              {in: patched, of: newestPatch},
		"the report is of a hop before it":         {in: patched, of: nodePatch},
		"synced by hand":                           {in: byHand, of: nodePatch},
		"asked for since, with a target":           {in: patched, stays: true},
		"asked for since":                          {in: byHand, stays: true},
		"the graph cannot be read":                 {in: unread, of: newestPatch, stays: true},
		"the upgrade goes on":                      {in: running, of: newestPatch, stays: true},
		"another release is ahead":                 {in: older, of: "v2.8.0", stays: true},
		"for a release that the graph lost, ahead": {in: byHand, of: newMinor, stays: true},
	} {
		t.Run(name, func(t *testing.T) {
			tc.in.Previous.Readiness = &k4allv1alpha1.ReadinessReport{Release: tc.of, Hops: 1, CheckedAt: metav1.NewTime(now.Add(-time.Minute))}
			status, _ := Decide(tc.in)
			if stays := status.Readiness != nil; stays != tc.stays {
				t.Errorf("%s %q: the report stays: %v, want %v", status.Phase, status.Message, stays, tc.stays)
			}
		})
	}
	// A check about no release is the status when a person asked for it, and not
	// when it was only for the facts of a remediation put back at the end.
	for _, asked := range []bool{true, false} {
		in := patched
		in.Previous.Readiness = &k4allv1alpha1.ReadinessReport{Release: newestPatch, CheckedAt: metav1.NewTime(now.Add(-time.Minute))}
		in.Readiness, in.CheckAsked = &readiness.Result{Report: k4allv1alpha1.ReadinessReport{CheckedAt: metav1.NewTime(now)}}, asked
		if status, _ := Decide(in); (status.Readiness != nil) != asked {
			t.Errorf("asked by a person: %v; readiness = %+v", asked, status.Readiness)
		}
	}
	// What a person asks for now is about no release, so that it stays.
	for name, in := range map[string]Input{"with a target": patched, "without": byHand} {
		if p := PlanReadiness(in); p.Release != "" || p.Periodic {
			t.Errorf("%s: plan = %+v, want a check for no release", name, p)
		}
	}
	if p := PlanReadiness(unread); p.Release != newestPatch {
		t.Errorf("the graph cannot be read: plan = %+v, want the target", p)
	}
}

func TestPlanReadiness(t *testing.T) {
	in := Input{Spec: target(lastRelease), Nodes: threeNodes("v2.5.0"), Graph: graph(t), Now: now}

	p := PlanReadiness(in)
	if want := (ReadinessPlan{Next: "cp-0", Release: lastRelease, Hops: 3, Periodic: true, Due: true}); !reflect.DeepEqual(p, want) {
		t.Errorf("plan = %+v, want %+v", p, want)
	}

	t.Run("a node in flight: no cordon due, the nodes done with the hop are not checked", func(t *testing.T) {
		nodes := threeNodes("v2.5.0")
		nodes[2].Annotations[k4allv1alpha1.NodeReleaseAnnotation] = firstHop // cp-0 is done
		nodes[1].Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] = "true"
		p := PlanReadiness(Input{Spec: target(lastRelease), Nodes: nodes, Graph: graph(t), Now: now,
			Previous: k4allv1alpha1.ClusterUpgradeStatus{Readiness: &k4allv1alpha1.ReadinessReport{Release: lastRelease, CheckedAt: metav1.NewTime(now.Add(-10 * time.Minute))}}})
		if p.Next != "" || !reflect.DeepEqual(p.Done, []string{"cp-0"}) || p.Due || !p.Periodic {
			t.Errorf("plan = %+v", p)
		}
	})

	t.Run("without a target: the newest release, every CheckInterval", func(t *testing.T) {
		in := Input{Nodes: threeNodes("v2.5.0"), Graph: graph(t), Now: now,
			Previous: k4allv1alpha1.ClusterUpgradeStatus{Readiness: &k4allv1alpha1.ReadinessReport{Release: lastRelease, CheckedAt: metav1.NewTime(now.Add(-CheckInterval))}}}
		p := PlanReadiness(in)
		if p.Next != "" || p.Release != lastRelease || p.Hops != 3 || !p.Due {
			t.Errorf("plan = %+v", p)
		}
		in.Now = now.Add(-time.Second)
		if p := PlanReadiness(in); p.Due {
			t.Errorf("due %v before CheckInterval", p)
		}
		in.Previous.Readiness.Release = firstHop
		if p := PlanReadiness(in); !p.Due {
			t.Errorf("not due %v, and the report is for another release", p)
		}
	})

	t.Run("nothing to upgrade to: no periodic check", func(t *testing.T) {
		p := PlanReadiness(Input{Nodes: threeNodes(lastRelease), Graph: graph(t), Now: now})
		if p.Periodic || p.Due || p.Next != "" {
			t.Errorf("plan = %+v", p)
		}
	})

	t.Run("paused: no cordon due", func(t *testing.T) {
		in := in
		in.Spec.Paused = true
		if p := PlanReadiness(in); p.Next != "" {
			t.Errorf("plan = %+v", p)
		}
	})
}
