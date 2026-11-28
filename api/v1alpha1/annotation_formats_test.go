package v1alpha1

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var checkedAt = metav1.NewTime(time.Date(2026, 11, 24, 1, 12, 25, 0, time.UTC))

// The value is the one k4all-upgrade reads (K-05): the field names, the
// format version, RFC 3339 in UTC, first always present.
func TestDrainReadiness_EncodesTheDocumentedValue(t *testing.T) {
	cases := []struct {
		name string
		d    DrainReadiness
		want string
	}{
		{
			name: "a node with a blocker",
			d: DrainReadiness{
				At: metav1.NewTime(time.Date(2026, 11, 24, 2, 12, 25, 0, time.FixedZone("CET", 3600))), Release: "v2.8.0",
				Blocks: 1, Disrupts: 12,
				First: []string{"CNPGSingleInstance db/app-pg: PDB app-pg-primary allows no disruption -> app-pg-1 stays"},
			},
			want: `{"v":1,"at":"2026-11-24T01:12:25Z","release":"v2.8.0","blocks":1,"disrupts":12,` +
				`"first":["CNPGSingleInstance db/app-pg: PDB app-pg-primary allows no disruption -> app-pg-1 stays"]}`,
		},
		{
			name: "a node with nothing to say",
			d:    DrainReadiness{At: checkedAt, Release: "v2.8.0"},
			want: `{"v":1,"at":"2026-11-24T01:12:25Z","release":"v2.8.0","blocks":0,"disrupts":0,"first":[]}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.d.Encode()
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("Encode() = %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestDrainReadiness_RoundTrips(t *testing.T) {
	sent := DrainReadiness{
		At: checkedAt, Release: "v2.8.0-rc.1", Blocks: 2, Disrupts: 3,
		First: []string{
			"CNPGSingleInstance db/app-pg: single-instance primary app-pg-1",
			"CephNotHealthy rook-ceph/rook-ceph: HEALTH_WARN \"OSD_DOWN\"",
			"VMShutdown vms/gpu-01: evictionStrategy None: shuts down",
		},
	}
	value, err := sent.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeDrainReadiness(value)
	if err != nil {
		t.Fatal(err)
	}
	want := sent
	want.V = DrainReadinessFormat
	if !equality.Semantic.DeepEqual(got, want) {
		t.Errorf("decoded %+v\nwant %+v", got, want)
	}
}

// Three long messages, and more than three: the value stays within 2 KiB,
// keeps three messages, each shortened at a rune boundary and marked.
func TestDrainReadiness_LongMessagesFit(t *testing.T) {
	long := func(prefix string) string {
		return prefix + strings.Repeat("ü \"quoted\" ", 200) // 2-byte runes, JSON escapes
	}
	d := DrainReadiness{
		At: checkedAt, Release: "v2.8.0", Blocks: 3, Disrupts: 40,
		First: []string{long("PDBNeverAllows shop/api: "), long("CNPGSingleInstance db/app-pg: "),
			long("VMShutdown vms/gpu-01: \x01\xff\u2028<&>\t"), long("VMShutdown vms/web-01: ")},
	}
	value, err := d.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if len(value) > DrainReadinessMaxBytes || len(value) < DrainReadinessMaxBytes-64 {
		t.Errorf("value of %d bytes, want at most %d and not much less", len(value), DrainReadinessMaxBytes)
	}
	got, err := DecodeDrainReadiness(value)
	if err != nil {
		t.Fatal(err)
	}
	if got.Blocks != 3 || got.Disrupts != 40 || got.Release != "v2.8.0" {
		t.Errorf("decoded %+v: the counts and the release must stay", got)
	}
	if len(got.First) != DrainReadinessMaxMessages {
		t.Fatalf("%d messages, want %d", len(got.First), DrainReadinessMaxMessages)
	}
	for i, m := range got.First {
		if !utf8.ValidString(m) || !strings.HasSuffix(m, ellipsis) || !strings.HasPrefix(m, d.First[i][:10]) {
			t.Errorf("message %d = %q: want the start of %q, valid UTF-8, ending with %q", i, m, d.First[i][:30], ellipsis)
		}
	}
	if len(d.First) != 4 || strings.HasSuffix(d.First[0], ellipsis) {
		t.Errorf("Encode changed the caller's messages: %q", d.First)
	}
}

// A short message stays whole while the long ones share the cut.
func TestDrainReadiness_LongMessagesShareTheCut(t *testing.T) {
	short := "BarePod default/debug: no controller"
	d := DrainReadiness{At: checkedAt, Release: "v2.8.0", First: []string{
		strings.Repeat("a", 1500), short, strings.Repeat("b", 1200),
	}}
	value, err := d.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeDrainReadiness(value)
	if err != nil {
		t.Fatal(err)
	}
	if len(value) > DrainReadinessMaxBytes {
		t.Errorf("value of %d bytes, want at most %d", len(value), DrainReadinessMaxBytes)
	}
	if got.First[1] != short {
		t.Errorf("the short message became %q", got.First[1])
	}
	if a, b := len(got.First[0]), len(got.First[2]); a-b > 1 || b-a > 1 {
		t.Errorf("long messages shortened to %d and %d bytes, want about the same", a, b)
	}
}

func TestDrainReadiness_ShortMessagesStayWhole(t *testing.T) {
	d := DrainReadiness{At: checkedAt, Release: "v2.8.0", First: []string{
		strings.Repeat("a", 600), strings.Repeat("b", 600), strings.Repeat("c", 600),
	}}
	value, err := d.Encode()
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeDrainReadiness(value)
	if err != nil {
		t.Fatal(err)
	}
	for i := range d.First {
		if got.First[i] != d.First[i] {
			t.Errorf("message %d shortened to %d bytes in a value of %d", i, len(got.First[i]), len(value))
		}
	}
}

func TestDrainReadiness_Refuses(t *testing.T) {
	if _, err := (DrainReadiness{Release: "v2.8.0"}).Encode(); err == nil {
		t.Error("Encode without at: no error")
	}
	if _, err := (DrainReadiness{At: checkedAt, Release: strings.Repeat("v", 3000)}).Encode(); err == nil {
		t.Error("Encode of a value that cannot fit: no error")
	}
	for _, value := range []string{
		`{"v":2,"at":"2026-11-24T01:12:25Z","release":"v2.8.0","blocks":0,"disrupts":0,"first":[]}`,
		`{"at":"2026-11-24T01:12:25Z","release":"v2.8.0"}`,
		`not json`,
	} {
		if _, err := DecodeDrainReadiness(value); err == nil {
			t.Errorf("DecodeDrainReadiness(%s): no error", value)
		}
	}
}

func TestDrainReadinessLine(t *testing.T) {
	cases := []struct {
		f    Finding
		want string
	}{
		{
			Finding{Kind: "CNPGSingleInstance", Message: "single-instance primary app-pg-1",
				Object: ObjectRef{Group: "postgresql.cnpg.io", Kind: "Cluster", Namespace: "db", Name: "app-pg"}},
			"CNPGSingleInstance db/app-pg: single-instance primary app-pg-1",
		},
		{
			Finding{Kind: "NodeNotReady", Message: "kubelet stopped posting status",
				Object: ObjectRef{Kind: "Node", Name: "worker-2"}},
			"NodeNotReady worker-2: kubelet stopped posting status",
		},
		{
			Finding{Kind: "BarePod", Object: ObjectRef{Kind: "Pod", Namespace: "default", Name: "debug"}},
			"BarePod default/debug",
		},
	}
	for _, tc := range cases {
		if got := DrainReadinessLine(tc.f); got != tc.want {
			t.Errorf("DrainReadinessLine(%+v) = %q, want %q", tc.f, got, tc.want)
		}
	}
}

// The value the ticket documents decodes, numbers as int64 like an
// unstructured object's, and encodes back to the same value.
func TestRemediationRecords_RoundTrip(t *testing.T) {
	documented := `[{"v":1,"id":"rm-4c1f9a","remediation":"cnpg-maintenance-window","node":"worker-1",` +
		`"hop":"v2.8.0","at":"2026-11-24T01:20:00Z",` +
		`"saved":{"spec":{"nodeMaintenanceWindow":{"inProgress":false,"reusePVC":true}}},` +
		`"set":{"spec":{"nodeMaintenanceWindow":{"inProgress":true,"reusePVC":true}}}},` +
		`{"v":1,"id":"rm-77d0e2","remediation":"pdb-scale-up","node":"worker-2","hop":"nodes-3f9c0a1b2c3d4e5f",` +
		`"at":"2026-11-24T02:00:00Z","saved":{"spec":{"replicas":1}},"set":{"spec":{"replicas":2}}}]`
	got, err := DecodeRemediationRecords(documented)
	if err != nil {
		t.Fatal(err)
	}
	want := []RemediationRecord{
		{
			V: 1, ID: "rm-4c1f9a", Remediation: "cnpg-maintenance-window", Node: "worker-1", Hop: "v2.8.0",
			At: metav1.NewTime(time.Date(2026, 11, 24, 1, 20, 0, 0, time.UTC)),
			Saved: map[string]interface{}{"spec": map[string]interface{}{
				"nodeMaintenanceWindow": map[string]interface{}{"inProgress": false, "reusePVC": true}}},
			Set: map[string]interface{}{"spec": map[string]interface{}{
				"nodeMaintenanceWindow": map[string]interface{}{"inProgress": true, "reusePVC": true}}},
		},
		{
			V: 1, ID: "rm-77d0e2", Remediation: "pdb-scale-up", Node: "worker-2", Hop: "nodes-3f9c0a1b2c3d4e5f",
			At:    metav1.NewTime(time.Date(2026, 11, 24, 2, 0, 0, 0, time.UTC)),
			Saved: map[string]interface{}{"spec": map[string]interface{}{"replicas": int64(1)}},
			Set:   map[string]interface{}{"spec": map[string]interface{}{"replicas": int64(2)}},
		},
	}
	if !equality.Semantic.DeepEqual(got, want) {
		t.Errorf("decoded %#v\nwant %#v", got, want)
	}
	again, err := EncodeRemediationRecords(got)
	if err != nil {
		t.Fatal(err)
	}
	if again != documented {
		t.Errorf("encoded back:\n%s\nwant:\n%s", again, documented)
	}
}

// A record written without a version, or without saved (nothing was there),
// is written in format version 1 with saved {}.
func TestRemediationRecords_EncodeFillsTheFormat(t *testing.T) {
	value, err := EncodeRemediationRecords([]RemediationRecord{{
		ID: "rm-1", Remediation: "vm-stop-start", Node: "worker-1", Hop: "v2.8.0", At: checkedAt,
		Set: map[string]interface{}{"spec": map[string]interface{}{"runStrategy": "Halted"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"v":1,"id":"rm-1","remediation":"vm-stop-start","node":"worker-1","hop":"v2.8.0",` +
		`"at":"2026-11-24T01:12:25Z","saved":{},"set":{"spec":{"runStrategy":"Halted"}}}]`
	if value != want {
		t.Errorf("encoded %s\nwant %s", value, want)
	}
}

// by is optional: a record without it (as the approved example) reads back
// with no trigger, and one with it keeps it.
func TestRemediationRecords_ByIsOptional(t *testing.T) {
	value := `[{"v":1,"id":"rm-1","remediation":"vm-stop-start","node":"worker-1","hop":"v2.8.0",` +
		`"at":"2026-11-24T01:12:25Z","saved":{},"set":{}},` +
		`{"v":1,"id":"rm-2","remediation":"cnpg-disable-pdb","node":"worker-1","hop":"v2.8.0",` +
		`"at":"2026-11-24T01:12:25Z","by":"auto","saved":{},"set":{}}]`
	got, err := DecodeRemediationRecords(value)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].By != "" || got[1].By != RemediationByAuto {
		t.Errorf("by = %q, %q; want none, auto", got[0].By, got[1].By)
	}
	again, err := EncodeRemediationRecords(got)
	if err != nil {
		t.Fatal(err)
	}
	if again != value {
		t.Errorf("encoded back:\n%s\nwant:\n%s", again, value)
	}
}

func TestRemediationRecords_RefusesAnotherFormat(t *testing.T) {
	for _, value := range []string{
		`[{"v":1,"id":"rm-1","at":"2026-11-24T01:12:25Z","saved":{},"set":{}},{"v":2,"id":"rm-2"}]`,
		`[{"id":"rm-1"}]`,
		`{"v":1}`,
	} {
		if _, err := DecodeRemediationRecords(value); err == nil {
			t.Errorf("DecodeRemediationRecords(%s): no error", value)
		}
	}
}

// The API server sets no default on decision: the operator reads an approval
// without one as Apply.
func TestApprovals_NoDecisionIsApply(t *testing.T) {
	cases := []struct {
		decision ApprovalDecision
		want     ApprovalDecision
	}{
		{"", ApprovalApply},
		{ApprovalApply, ApprovalApply},
		{ApprovalAccept, ApprovalAccept},
	}
	for _, tc := range cases {
		if got := (RemediationApproval{Decision: tc.decision}).EffectiveDecision(); got != tc.want {
			t.Errorf("ClusterUpgrade approval with decision %q: %q, want %q", tc.decision, got, tc.want)
		}
		if got := (NodeRolloutApproval{Decision: tc.decision}).EffectiveDecision(); got != tc.want {
			t.Errorf("rollout approval with decision %q: %q, want %q", tc.decision, got, tc.want)
		}
	}
}
