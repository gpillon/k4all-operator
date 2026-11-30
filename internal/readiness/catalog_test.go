package readiness

import (
	"strings"
	"testing"

	autoscalingv2 "k8s.io/api/autoscaling/v2"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The seed catalog (OP-06): which finding offers what, in which order and
// mode, and the conditions of each entry on the facts.

// options are a finding's options, by id, in order.
func options(f *Finding) []string {
	if f == nil {
		return nil
	}
	out := make([]string, 0, len(f.Remediations))
	for _, o := range f.Remediations {
		out = append(out, o.Remediation)
	}
	return out
}

func option(f *Finding, id string) *k4allv1alpha1.RemediationOption {
	for i := range f.Remediations {
		if f.Remediations[i].Remediation == id {
			return &f.Remediations[i]
		}
	}
	return nil
}

func withModes(s *Snapshot, modes map[string]k4allv1alpha1.RemediationMode) {
	s.ClusterConfig = &k4allv1alpha1.ClusterConfig{ObjectMeta: metav1.ObjectMeta{Name: "k4all"},
		Spec: k4allv1alpha1.ClusterConfigSpec{Upgrades: &k4allv1alpha1.UpgradesConfig{Remediations: modes}}}
}

func TestSeedCatalogLoads(t *testing.T) {
	rs, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id, action, target string
		risk               k4allv1alpha1.RemediationRisk
		auto               bool
	}{
		{"cnpg-disable-pdb", "MergePatch", factOwner, k4allv1alpha1.RemediationRiskDowntime, true},
		{"cnpg-maintenance-window", "MergePatch", factOwner, k4allv1alpha1.RemediationRiskDowntime, true},
		{"cnpg-add-replica", "MergePatch", factOwner, k4allv1alpha1.RemediationRiskNone, false},
		{"vm-migrate-first", "VMMigrate", factVM, k4allv1alpha1.RemediationRiskNone, true},
		{"vm-stop-start", "VMStop", factVM, k4allv1alpha1.RemediationRiskDowntime, true},
		{"pdb-scale-up", "Scale", factOwner, k4allv1alpha1.RemediationRiskNone, false},
		{"pdb-relax-for-node", "PDBRelax", factObject, k4allv1alpha1.RemediationRiskDowntime, false},
		{"ceph-wait-health", "WaitFor", factObject, k4allv1alpha1.RemediationRiskNone, false},
		{"acknowledge", "Acknowledge", factObject, k4allv1alpha1.RemediationRiskDowntime, false},
	} {
		r := rs.Remediation(tc.id)
		if r == nil {
			t.Errorf("no catalog entry %s", tc.id)
			continue
		}
		if r.Action.Type != tc.action || r.Target != tc.target || r.Risk != tc.risk || r.AutoAllowed != tc.auto ||
			r.DefaultMode != k4allv1alpha1.RemediationModeAsk {
			t.Errorf("%s = %s on %s, risk %s, auto %v, default %s", tc.id, r.Action.Type, r.Target, r.Risk, r.AutoAllowed, r.DefaultMode)
		}
		if r.Changes() != (tc.action != "WaitFor" && tc.action != "Acknowledge") {
			t.Errorf("%s: Changes() = %v", tc.id, r.Changes())
		}
	}
	if len(rs.Remediations) != 9 {
		t.Errorf("%d entries, want the 9 of the seed catalog", len(rs.Remediations))
	}
}

func TestCNPGSingleInstanceOffersCNPGsOwnOrder(t *testing.T) {
	s := &Snapshot{Nodes: three()}
	cnpgSingleInstance(s, "boot")
	f := findingOf(evaluate(t, s, Options{}).Node("boot"), "CNPGSingleInstance")
	if got := strings.Join(options(f), ","); got != "cnpg-disable-pdb,cnpg-maintenance-window,cnpg-add-replica" {
		t.Fatalf("options %s", got)
	}
	cluster := k4allv1alpha1.ObjectRef{Group: "postgresql.cnpg.io", Kind: "Cluster", Namespace: testNS, Name: "pg"}
	for _, o := range f.Remediations {
		if o.Target != cluster || o.Mode != k4allv1alpha1.RemediationModeAsk || o.Summary == "" {
			t.Errorf("%+v", o)
		}
	}

	// auto where it is allowed; cnpg-add-replica is not autoAllowed: ask.
	withModes(s, map[string]k4allv1alpha1.RemediationMode{"cnpg-maintenance-window": "auto", "cnpg-add-replica": "auto",
		"cnpg-disable-pdb": "off"})
	f = findingOf(evaluate(t, s, Options{}).Node("boot"), "CNPGSingleInstance")
	if m := option(f, "cnpg-maintenance-window").Mode; m != k4allv1alpha1.RemediationModeAuto {
		t.Errorf("maintenance window %s", m)
	}
	if m := option(f, "cnpg-add-replica").Mode; m != k4allv1alpha1.RemediationModeAsk {
		t.Errorf("add replica %s, want ask (not autoAllowed)", m)
	}
	if m := option(f, "cnpg-disable-pdb").Mode; m != k4allv1alpha1.RemediationModeOff {
		t.Errorf("disable pdb %s", m)
	}
}

// Argo CD's or Flux's sync may revert a change: never auto, and the option
// says what to do.
func TestGitOpsTargetsAreNeverAuto(t *testing.T) {
	s := &Snapshot{Nodes: three()}
	cnpgSingleInstance(s, "boot")
	s.CNPGClusters[0].SetAnnotations(map[string]string{"argocd.argoproj.io/tracking-id": "shop:postgresql.cnpg.io/Cluster:apps/pg"})
	withModes(s, map[string]k4allv1alpha1.RemediationMode{"cnpg-maintenance-window": "auto"})
	o := option(findingOf(evaluate(t, s, Options{}).Node("boot"), "CNPGSingleInstance"), "cnpg-maintenance-window")
	if o.Mode != k4allv1alpha1.RemediationModeAsk || !strings.Contains(o.Summary, "managed by Argo CD app shop: pause its sync or apply the fix in Git") {
		t.Errorf("%+v", o)
	}
}

func TestVMOptions(t *testing.T) {
	for name, tc := range map[string]struct {
		opts []vmOpt
		mod  func(*Snapshot)
		want string
	}{
		"shuts down, could migrate": {opts: []vmOpt{strategy("None")}, want: "vm-migrate-first,vm-stop-start"},
		"shuts down, cannot migrate": {opts: []vmOpt{strategy("None"), notMigratable("HostDeviceNotLiveMigratable")},
			want: "vm-stop-start"},
		"clipboard hook": {opts: []vmOpt{strategy("None"), clipboardHook}, want: "vm-stop-start"},
		"runStrategy Manual starts not by itself": {opts: []vmOpt{strategy("None"), notMigratable("DisksNotLiveMigratable")},
			mod:  func(s *Snapshot) { s.VMs[0].Object["spec"] = map[string]any{"runStrategy": "Manual"} },
			want: "acknowledge"},
		"running true": {opts: []vmOpt{strategy("None"), notMigratable("DisksNotLiveMigratable")},
			mod:  func(s *Snapshot) { s.VMs[0].Object["spec"] = map[string]any{"running": true} },
			want: "vm-stop-start"},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Snapshot{Nodes: kvNodes()}
			vm(s, "web", "boot", tc.opts...)
			if tc.mod != nil {
				tc.mod(s)
			}
			res := evaluate(t, s, Options{})
			if len(res.Problems) > 0 {
				t.Fatalf("problems %v", res.Problems)
			}
			f := findingOf(res.Node("boot"), KindVMShutdown)
			if got := strings.Join(options(f), ","); got != tc.want {
				t.Errorf("options %s, want %s", got, tc.want)
			}
		})
	}

	t.Run("a VM that cannot migrate with LiveMigrate: stop it cleanly", func(t *testing.T) {
		s := &Snapshot{Nodes: kvNodes()}
		vm(s, "gpu", "boot", strategy("LiveMigrate"), notMigratable("HostDeviceNotLiveMigratable"))
		f := findingOf(evaluate(t, s, Options{}).Node("boot"), KindVMNotMigratable)
		if got := strings.Join(options(f), ","); got != "vm-stop-start" {
			t.Errorf("options %s", got)
		}
	})
}

func TestBudgetOptions(t *testing.T) {
	newSnapshot := func() *Snapshot {
		s := &Snapshot{Nodes: three()}
		deployment(s, "web", "boot")
		s.PDBs = append(s.PDBs, pdb("web", "web", 0, 1, 1, 1))
		return s
	}
	s := newSnapshot()
	f := findingOf(evaluate(t, s, Options{}).Node("boot"), KindPDBNeverAllows)
	if got := strings.Join(options(f), ","); got != "pdb-scale-up,pdb-relax-for-node" {
		t.Fatalf("options %s", got)
	}
	if o := option(f, "pdb-scale-up"); o.Target != (k4allv1alpha1.ObjectRef{Group: "apps", Kind: "Deployment", Namespace: testNS, Name: "web"}) {
		t.Errorf("scale up targets %+v", o.Target)
	}
	if o := option(f, "pdb-relax-for-node"); o.Target != f.Object {
		t.Errorf("relax targets %+v, the finding is about %+v", o.Target, f.Object)
	}

	// An HPA owns the count; an operator owns the budget: only an Accept.
	s = newSnapshot()
	s.HPAs = append(s.HPAs, autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "web"},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{
			APIVersion: "apps/v1", Kind: "Deployment", Name: "web"}}})
	s.PDBs[0].OwnerReferences = []metav1.OwnerReference{{APIVersion: "example.com/v1", Kind: "Shop", Name: "shop", Controller: ptr.To(true)}}
	f = findingOf(evaluate(t, s, Options{}).Node("boot"), KindPDBNeverAllows)
	if got := strings.Join(options(f), ","); got != AcknowledgeID {
		t.Errorf("options %s, want acknowledge only", got)
	}
}

// Every finding that blocks or disrupts can be answered: those without an
// option of their own offer acknowledge, on the finding's object.
func TestAcknowledge(t *testing.T) {
	s := &Snapshot{Nodes: three()}
	s.Pods = append(s.Pods, pod("debug", "boot"))
	deployment(s, "console", "boot")
	nodeSelector("kubernetes.io/hostname", "boot")(&s.Pods[len(s.Pods)-1])
	res := evaluate(t, s, Options{})
	boot := res.Node("boot")
	for _, kind := range []string{KindBarePod, KindPinnedToNode} {
		f := findingOf(boot, kind)
		if f == nil {
			t.Fatalf("no %s: %v", kind, boot.Findings)
		}
		if got := strings.Join(options(f), ","); got != AcknowledgeID || f.Remediations[0].Target != f.Object {
			t.Errorf("%s offers %s on %+v", kind, got, f.Remediations)
		}
	}
	for _, f := range boot.Findings {
		if f.Severity == k4allv1alpha1.FindingInfo && len(f.Remediations) > 0 {
			t.Errorf("an Info finding offers %v", options(&f))
		}
	}
}

func TestCephWaitHealthOnAWarningOnly(t *testing.T) {
	for name, tc := range map[string]struct {
		cluster unstructured.Unstructured
		offers  bool
	}{
		"HEALTH_WARN outside the allowlist": {cephCluster("HEALTH_WARN", "OSD_DOWN"), true},
		"HEALTH_ERR is never accepted":      {cephCluster("HEALTH_ERR", "OSD_DOWN"), false},
		"no health yet":                     {cephCluster(""), false},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Snapshot{Nodes: three(), CephClusters: []unstructured.Unstructured{tc.cluster}}
			res := evaluate(t, s, Options{})
			for i := range res.Cluster {
				f := &res.Cluster[i]
				if f.Kind != KindCephNotHealthy {
					continue
				}
				if got := strings.Join(options(f), ","); (got == CephWaitHealthID) != tc.offers {
					t.Errorf("options %q", got)
				}
				return
			}
			t.Fatal("no CephNotHealthy")
		})
	}
}

func TestUnknownModes(t *testing.T) {
	rs, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, unknown := rs.UnknownModes(map[string]k4allv1alpha1.RemediationMode{"cnpg-disable-pdb": "auto", "pdb-scale-up": "off"}); unknown {
		t.Error("modes the catalog allows are unknown")
	}
	reason, msg, unknown := rs.UnknownModes(map[string]k4allv1alpha1.RemediationMode{"pdb-scale-up": "auto"})
	if !unknown || reason != k4allv1alpha1.ReasonAutoNotAllowed || !strings.Contains(msg, "pdb-scale-up") {
		t.Errorf("%v %s %q", unknown, reason, msg)
	}
	reason, msg, unknown = rs.UnknownModes(map[string]k4allv1alpha1.RemediationMode{"pdb-scale-up": "auto", "no-such": "ask"})
	if !unknown || reason != k4allv1alpha1.ReasonUnknownRemediationID || !strings.Contains(msg, "no-such") || !strings.Contains(msg, "pdb-scale-up") {
		t.Errorf("%v %s %q", unknown, reason, msg)
	}
}

// The facts of a record's conditions: a pod's when the check has one about
// the target, the object's own otherwise; node.done as asked.
func TestTargetFacts(t *testing.T) {
	rs, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	s := &Snapshot{Nodes: three()}
	cnpgSingleInstance(s, "boot")
	res := evaluate(t, s, Options{})
	cluster := k4allv1alpha1.ObjectRef{Group: "postgresql.cnpg.io", Kind: "Cluster", Namespace: testNS, Name: "pg"}
	f, ok := res.TargetFacts(cluster, "boot", false)
	if !ok {
		t.Fatal("no facts for the CNPG cluster")
	}
	if p, _ := f["pod"].(map[string]any); p["metadata"].(map[string]any)["name"] != "pg-1" {
		t.Errorf("not the primary's facts: %v", f["pod"])
	}
	ready := rs.Remediation("cnpg-maintenance-window").ReadyWhenCond
	if ok, err := ready.Eval(f); err != nil || ok {
		t.Errorf("readyWhen with the budget there = %v, %v", ok, err)
	}
	restore := rs.Remediation("cnpg-maintenance-window").RestoreWhenCond
	if ok, err := restore.Eval(f); err != nil || ok {
		t.Errorf("restoreWhen, node not done = %v, %v", ok, err)
	}
	if f, _ = res.TargetFacts(cluster, "boot", true); f == nil {
		t.Fatal("no facts")
	} else if ok, err := restore.Eval(f); err != nil || !ok {
		t.Errorf("restoreWhen, node done = %v, %v", ok, err)
	}

	// CNPG deleted the budget (enablePDB false): ready.
	s.PDBs = nil
	res = evaluate(t, s, Options{})
	f, _ = res.TargetFacts(cluster, "boot", false)
	if ok, err := ready.Eval(f); err != nil || !ok {
		t.Errorf("readyWhen without the budget = %v, %v", ok, err)
	}

	// The primary is gone from the node (waiting for it): the cluster's own
	// facts, and restoredWhen reads its status.
	s.Pods = nil
	s.CNPGClusters[0].Object["status"] = map[string]any{"readyInstances": int64(0)}
	res = evaluate(t, s, Options{})
	f, ok = res.TargetFacts(cluster, "boot", true)
	if !ok || f["owner"].(map[string]any)["kind"] != "Cluster" {
		t.Fatalf("object facts %v", f)
	}
	restored := rs.Remediation("cnpg-maintenance-window").RestoredWhenCond
	if ok, err := restored.Eval(f); err != nil || ok {
		t.Errorf("restoredWhen, no instance ready = %v, %v", ok, err)
	}
	s.CNPGClusters[0].Object["status"] = map[string]any{"readyInstances": int64(1)}
	f, _ = evaluate(t, s, Options{}).TargetFacts(cluster, "boot", true)
	if ok, err := restored.Eval(f); err != nil || !ok {
		t.Errorf("restoredWhen, ready again = %v, %v", ok, err)
	}

	if _, ok := res.TargetFacts(k4allv1alpha1.ObjectRef{Group: "apps", Kind: "Deployment", Namespace: testNS, Name: "none"}, "boot", false); ok {
		t.Error("facts for an object the check did not read")
	}
}

func TestVMStopConditions(t *testing.T) {
	rs, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	entry := rs.Remediation("vm-stop-start")
	s := &Snapshot{Nodes: kvNodes()}
	vm(s, "web", "boot", strategy("None"))
	s.VMs[0].Object["status"] = map[string]any{"created": true, "ready": true}
	target := k4allv1alpha1.ObjectRef{Group: "kubevirt.io", Kind: "VirtualMachine", Namespace: testNS, Name: "web"}
	f, _ := evaluate(t, s, Options{}).TargetFacts(target, "boot", false)
	if ok, err := entry.ReadyWhenCond.Eval(f); err != nil || ok {
		t.Errorf("readyWhen while it runs = %v, %v", ok, err)
	}
	// Stopped: no VMI, no launcher.
	s.Pods, s.VMIs = nil, nil
	s.VMs[0].Object["status"] = map[string]any{"printableStatus": "Stopped"}
	res := evaluate(t, s, Options{})
	f, ok := res.TargetFacts(target, "boot", true)
	if !ok {
		t.Fatal("no facts for the stopped VM")
	}
	if ok, err := entry.ReadyWhenCond.Eval(f); err != nil || !ok {
		t.Errorf("readyWhen once stopped = %v, %v", ok, err)
	}
	if ok, err := entry.RestoredWhenCond.Eval(f); err != nil || ok {
		t.Errorf("restoredWhen while stopped = %v, %v", ok, err)
	}
}

// pdb-scale-up only where one more healthy pod makes the budget allow a
// disruption: never for maxUnavailable 0 (or 0%), or a minAvailable that
// rounds up to every pod again (100%, 90% of 2 pods). Approved there, it
// waited the whole ready timeout and failed.
func TestScaleUpOnlyWhereOneMoreAllows(t *testing.T) {
	minAvailable := func(v intstr.IntOrString) func(*policyv1.PodDisruptionBudgetSpec) {
		return func(s *policyv1.PodDisruptionBudgetSpec) { s.MinAvailable, s.MaxUnavailable = &v, nil }
	}
	maxUnavailable := func(v intstr.IntOrString) func(*policyv1.PodDisruptionBudgetSpec) {
		return func(s *policyv1.PodDisruptionBudgetSpec) { s.MinAvailable, s.MaxUnavailable = nil, &v }
	}
	for name, tc := range map[string]struct {
		spec  func(*policyv1.PodDisruptionBudgetSpec)
		nodes []string
		want  string
	}{
		"minAvailable 1 of 1":    {spec: minAvailable(intstr.FromInt32(1)), want: "pdb-scale-up,pdb-relax-for-node"},
		"minAvailable 50% of 1":  {spec: minAvailable(intstr.FromString("50%")), want: "pdb-scale-up,pdb-relax-for-node"},
		"minAvailable 100%":      {spec: minAvailable(intstr.FromString("100%")), want: "pdb-relax-for-node"},
		"minAvailable 90% of 2":  {spec: minAvailable(intstr.FromString("90%")), nodes: []string{"boot", "w1"}, want: "pdb-relax-for-node"},
		"maxUnavailable 0":       {spec: maxUnavailable(intstr.FromInt32(0)), want: "pdb-relax-for-node"},
		"maxUnavailable 0%":      {spec: maxUnavailable(intstr.FromString("0%")), want: "pdb-relax-for-node"},
		"minAvailable 2 of 2":    {spec: minAvailable(intstr.FromInt32(2)), nodes: []string{"boot", "w1"}, want: "pdb-scale-up,pdb-relax-for-node"},
		"maxUnavailable 0 of 2":  {spec: maxUnavailable(intstr.FromInt32(0)), nodes: []string{"boot", "w1"}, want: "pdb-relax-for-node"},
		"minAvailable 60% of 2":  {spec: minAvailable(intstr.FromString("60%")), nodes: []string{"boot", "w1"}, want: "pdb-scale-up,pdb-relax-for-node"},
		"minAvailable 100% of 2": {spec: minAvailable(intstr.FromString("100%")), nodes: []string{"boot", "w1"}, want: "pdb-relax-for-node"},
	} {
		t.Run(name, func(t *testing.T) {
			nodes := tc.nodes
			if nodes == nil {
				nodes = []string{"boot"}
			}
			s := &Snapshot{Nodes: three()}
			deployment(s, "web", nodes...)
			n := int32(len(nodes))
			b := pdb("web", "web", 0, n, n, n)
			tc.spec(&b.Spec)
			s.PDBs = append(s.PDBs, b)
			res := evaluate(t, s, Options{})
			if len(res.Problems) > 0 {
				t.Fatalf("problems %v", res.Problems)
			}
			f := findingOf(res.Node("boot"), KindPDBNeverAllows)
			if f == nil || f.Severity != k4allv1alpha1.FindingBlocks || !strings.Contains(f.Message, "allows no disruption of pod") {
				t.Fatalf("PDBNeverAllows %+v", f)
			}
			if got := strings.Join(options(f), ","); got != tc.want {
				t.Errorf("options %s, want %s", got, tc.want)
			}
		})
	}
}

// allowedWithOneMore follows the disruption controller's arithmetic, with
// percentages rounded up.
func TestAllowedWithOneMore(t *testing.T) {
	for name, tc := range map[string]struct {
		min, max          *intstr.IntOrString
		healthy, expected int32
		want              int64
	}{
		"minAvailable 1 of 1":        {min: ptr.To(intstr.FromInt32(1)), healthy: 1, expected: 1, want: 1},
		"minAvailable 3 of 3":        {min: ptr.To(intstr.FromInt32(3)), healthy: 3, expected: 3, want: 1},
		"minAvailable 50% of 1":      {min: ptr.To(intstr.FromString("50%")), healthy: 1, expected: 1, want: 1},
		"minAvailable 90% of 2":      {min: ptr.To(intstr.FromString("90%")), healthy: 2, expected: 2, want: 0},
		"minAvailable 90% of 9":      {min: ptr.To(intstr.FromString("90%")), healthy: 9, expected: 9, want: 1},
		"minAvailable 100%":          {min: ptr.To(intstr.FromString("100%")), healthy: 4, expected: 4, want: 0},
		"maxUnavailable 0":           {max: ptr.To(intstr.FromInt32(0)), healthy: 2, expected: 2, want: 0},
		"maxUnavailable 0%":          {max: ptr.To(intstr.FromString("0%")), healthy: 2, expected: 2, want: 0},
		"maxUnavailable 1, one down": {max: ptr.To(intstr.FromInt32(1)), healthy: 2, expected: 3, want: 0},
		"maxUnavailable 25% of 4":    {max: ptr.To(intstr.FromString("25%")), healthy: 4, expected: 4, want: 2},
		"neither":                    {healthy: 1, expected: 1, want: 2},
	} {
		t.Run(name, func(t *testing.T) {
			b := &policyv1.PodDisruptionBudget{Spec: policyv1.PodDisruptionBudgetSpec{MinAvailable: tc.min, MaxUnavailable: tc.max},
				Status: policyv1.PodDisruptionBudgetStatus{CurrentHealthy: tc.healthy, ExpectedPods: tc.expected}}
			if got := allowedWithOneMore(b); got != tc.want {
				t.Errorf("allowedWithOneMore = %d, want %d", got, tc.want)
			}
		})
	}
}
