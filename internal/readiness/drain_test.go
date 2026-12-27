package readiness

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/drain"
)

// heldSnapshot is boot with a single-instance CloudNativePG cluster whose
// budget has a name of its own, a Deployment's budget that never allows,
// and a pod that declares no controller.
func heldSnapshot() *Snapshot {
	s := &Snapshot{Nodes: three()}
	cnpgSingleInstance(s, "boot")
	s.PDBs[len(s.PDBs)-1].Name = "pg-guard"
	deployment(s, "db", "boot")
	s.PDBs = append(s.PDBs, pdb("db", "db", 0, 1, 1, 1))
	s.Pods = append(s.Pods, pod("debug-x", "boot"))
	return s
}

// The budgets and the bare pods are in v0.6.1's words (the k4all addon
// 0.2.1 parses them): the budget of a CloudNativePG primary from its facts.
func TestHold_KeepsTheWordsOfV061(t *testing.T) {
	res := evaluate(t, heldSnapshot(), Options{})

	h := res.Hold("boot", false)
	want := drain.BlockedMessage(
		[]drain.Blocker{{PDB: "apps/db", Pod: "apps/db-5d9c8-0"}, {PDB: "apps/pg-guard", Pod: "apps/pg-1"}},
		[]string{"apps/debug-x"})
	if h.Message != want {
		t.Errorf("message\n got %q\nwant %q", h.Message, want)
	}
	if h.Waiting || h.ClusterOnly || len(h.Blockers) != 3 {
		t.Errorf("hold = %+v", h)
	}
	for _, b := range h.Blockers {
		if b.Severity != k4allv1alpha1.FindingBlocks {
			t.Errorf("blocker %+v", b)
		}
	}
	// Later nodes see where earlier drains sent the pods: the budget's
	// pod holds each of them in turn.
	if h := res.Hold("w2", false); len(h.Blockers) != 1 || h.Blockers[0].Kind != KindPDBNeverAllows {
		t.Errorf("w2: %+v", h)
	}
	if h := res.Hold("nowhere", false); h.Holds() {
		t.Errorf("a node the check left out is held: %+v", h)
	}
	var none *Result
	if h := none.Hold("boot", false); h.Holds() {
		t.Errorf("no check holds: %+v", h)
	}
}

func TestHold_CephHoldsEveryNode(t *testing.T) {
	s := &Snapshot{Nodes: three(), CephClusters: []unstructured.Unstructured{cephCluster("HEALTH_WARN", "OSD_DOWN")}}
	res := evaluate(t, s, Options{})
	for _, n := range []string{"boot", "w1"} {
		h := res.Hold(n, false)
		if !h.ClusterOnly || len(h.Blockers) != 1 || h.Blockers[0].Kind != KindCephNotHealthy ||
			!strings.HasPrefix(h.Message, "CephNotHealthy rook-ceph/rook-ceph: ") || !strings.HasSuffix(h.Message, drain.NotCordoned) {
			t.Errorf("%s: %+v", n, h)
		}
	}
}

func TestHold_SingleNodeIsNotHeld(t *testing.T) {
	s := &Snapshot{Nodes: []corev1.Node{node("boot", "bootstrap")}}
	cnpgSingleInstance(s, "boot")
	s.Pods = append(s.Pods, pod("debug-x", "boot"))
	if h := evaluate(t, s, Options{}).Hold("boot", true); h.Holds() {
		t.Errorf("single node held: %+v", h)
	}
}

func TestHold_ConfirmDisruptionsWaitsOnWhatDisrupts(t *testing.T) {
	s := &Snapshot{Nodes: kvNodes()}
	vm(s, "web-01", "boot", strategy("None"))
	res := evaluate(t, s, Options{})
	if h := res.Hold("boot", false); h.Holds() {
		t.Errorf("held without confirmDisruptions: %+v", h)
	}
	h := res.Hold("boot", true)
	if !h.Waiting || len(h.Blockers) != 1 || h.Blockers[0].Kind != KindVMShutdown ||
		!strings.HasPrefix(h.Message, "VMShutdown apps/web-01: the drain shuts the VM down") {
		t.Errorf("hold = %+v", h)
	}
}

func TestEvictionRefused(t *testing.T) {
	s := &Snapshot{Nodes: kvNodes()}
	cnpgSingleInstance(s, "boot")
	vm(s, "moves", "boot", strategy("LiveMigrate"))
	vm(s, "stuck", "boot", strategy("LiveMigrate"), notMigratable("HostDeviceNotLiveMigratable"))
	res := evaluate(t, s, Options{Order: []string{"boot"}})
	rs, _ := Builtin()

	budget := drain.Refusal{Pod: "apps/pg-1", Code: 429, PDB: "apps/pg-primary",
		Message: "The disruption budget pg-primary needs 1 healthy pods and has 1 currently",
		Why:     "PDB apps/pg-primary needs 1 healthy pods and has 1 currently"}
	webhook := func(pod, msg string) drain.Refusal {
		m := `admission webhook "virt-launcher-eviction-interceptor.kubevirt.io" denied the request: ` + msg
		return drain.Refusal{Pod: pod, Code: 429, Message: m, Why: m}
	}
	got := res.EvictionRefused("boot", []drain.Refusal{
		budget, budget,
		webhook("apps/virt-launcher-moves-abcde", `Eviction triggered evacuation of VMI "apps/moves"`),
		webhook("apps/virt-launcher-moves-abcde", `Evacuation in progress: Eviction triggered evacuation of VMI "apps/moves"`),
		webhook("apps/virt-launcher-moves-abcde", "Eviction request for target Pod"),
		webhook("apps/virt-launcher-arrives-abcde", "Eviction request for target Pod"),
		webhook("apps/hp-volume-abcde", "cannot evict hotplug pod: hp-volume-abcde associated with running vmi: moves in namespace apps"),
		webhook("apps/virt-launcher-stuck-abcde", `VMI apps/stuck is configured with an eviction strategy but is not live-migratable`),
	}, rs)

	if len(got) != 2 {
		t.Fatalf("findings = %+v, want the budget's and the stuck VM's", got)
	}
	pg, stuck := got[0], got[1]
	if pg.Object.Kind == "Pod" {
		pg, stuck = stuck, pg
	}
	if pg.Severity != k4allv1alpha1.FindingBlocks || pg.Kind != KindEvictionRefused ||
		pg.Object != (k4allv1alpha1.ObjectRef{Group: "policy", Kind: "PodDisruptionBudget", Namespace: testNS, Name: "pg-primary"}) ||
		pg.Message != "the eviction of pod apps/pg-1 is refused: PDB apps/pg-primary needs 1 healthy pods and has 1 currently (CNPGSingleInstance)" {
		t.Errorf("budget's = %+v", pg)
	}
	if stuck.Object != (k4allv1alpha1.ObjectRef{Kind: "Pod", Namespace: testNS, Name: "virt-launcher-stuck-abcde"}) ||
		!strings.Contains(stuck.Message, "not live-migratable") || !strings.HasSuffix(stuck.Message, "("+KindVMNotMigratable+")") {
		t.Errorf("stuck VM's = %+v", stuck)
	}

	// Without a check: the refusal as the API server said it.
	var none *Result
	if got := none.EvictionRefused("boot", []drain.Refusal{budget}, nil); len(got) != 1 || strings.Contains(got[0].Message, "(") {
		t.Errorf("without a check: %+v", got)
	}
}

// The node's part of the check for k4all-upgrade: its Blocks and the
// cluster's, its Disrupts, three messages at most, Blocks first, in 2 KiB.
func TestDrainReadiness(t *testing.T) {
	s := heldSnapshot()
	s.Nodes = append(s.Nodes, node("w3", "worker", notReady))
	for i := 0; i < 5; i++ {
		deployment(s, "pinned-"+string(rune('a'+i)), "boot")
		nodeSelector(corev1.LabelHostname, "boot")(&s.Pods[len(s.Pods)-1])
	}
	at := time.Date(2026, 11, 28, 1, 2, 3, 0, time.UTC)
	res := evaluate(t, s, Options{Release: "v2.8.0", Now: at})

	d, ok := res.DrainReadiness("boot")
	if !ok {
		t.Fatal("boot not checked")
	}
	if d.V != 1 || !d.At.Time.Equal(at) || d.Release != "v2.8.0" || d.Blocks != 4 || d.Disrupts != 5 || len(d.First) != 3 {
		t.Errorf("verdict = %+v, want 3 Blocks of boot and the cluster's NodeNotReady, 5 pinned pods", d)
	}
	for _, line := range d.First {
		if strings.HasPrefix(line, KindPinnedToNode) {
			t.Errorf("a Disrupts line before every Blocks one: %q", d.First)
		}
	}
	value, err := d.Encode()
	if err != nil || len(value) > k4allv1alpha1.DrainReadinessMaxBytes {
		t.Fatalf("encode: %d bytes, %v", len(value), err)
	}
	back, err := k4allv1alpha1.DecodeDrainReadiness(value)
	if err != nil || back.Blocks != 4 {
		t.Errorf("decode = %+v, %v", back, err)
	}

	quiet := evaluate(t, &Snapshot{Nodes: append(three(), node("w3", "worker", notReady))}, Options{Now: at})
	if w2, _ := quiet.DrainReadiness("w2"); w2.Blocks != 1 || w2.Disrupts != 0 || len(w2.First) != 1 ||
		!strings.HasPrefix(w2.First[0], KindNodeNotReady+" w3: ") {
		t.Errorf("w2 = %+v, want the cluster's NodeNotReady only", w2)
	}
	if _, ok := evaluate(t, s, Options{Done: []string{"w1"}, Now: at}).DrainReadiness("w1"); ok {
		t.Error("a node done with the hop has a verdict: it was not checked")
	}
	clear, _ := evaluate(t, &Snapshot{Nodes: three()}, Options{Now: at}).DrainReadiness("w2")
	if value, _ := clear.Encode(); !strings.Contains(value, `"blocks":0,"disrupts":0,"first":[]`) {
		t.Errorf("clear verdict = %s", value)
	}
}
