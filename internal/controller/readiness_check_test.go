package controller

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

func verdictAt(at time.Time, blocks int32, first ...string) k4allv1alpha1.DrainReadiness {
	return k4allv1alpha1.DrainReadiness{V: 1, At: metav1.NewTime(at), Release: "v2.8.0", Blocks: blocks, First: first}
}

// A node held before its cordon is checked every 30 s: its annotation is
// written when the verdict changes, or when it is 10 minutes old, not at
// every check (k4all-upgrade takes it as fresh for 35 minutes).
func TestDrainReadinessValue_WritesOnChangeOrEveryTenMinutes(t *testing.T) {
	start := time.Date(2026, 11, 28, 1, 0, 0, 0, time.UTC)
	held := "BarePod default/debug-x: declares no controller"

	value, write, err := drainReadinessValue(verdictAt(start, 1, held), "", false)
	if err != nil || !write {
		t.Fatalf("first check: write=%v err=%v, want it written", write, err)
	}
	existing, writes := value, 1
	for at := start.Add(30 * time.Second); !at.After(start.Add(10 * time.Minute)); at = at.Add(30 * time.Second) {
		value, write, err := drainReadinessValue(verdictAt(at, 1, held), existing, true)
		if err != nil {
			t.Fatal(err)
		}
		if write {
			writes++
			if got := at.Sub(start); got != 10*time.Minute {
				t.Errorf("written again after %v with the same verdict, want after 10m", got)
			}
			existing = value
		}
	}
	if writes != 2 {
		t.Errorf("%d writes in 10 minutes of checks every 30 s, want 2 (the first, then at 10m)", writes)
	}
	if d, err := k4allv1alpha1.DecodeDrainReadiness(existing); err != nil || !d.At.Time.Equal(start.Add(10*time.Minute)) {
		t.Errorf("annotation %s (%v), want at 10m", existing, err)
	}

	// The verdict changes 30 s later: written at once.
	at := start.Add(10*time.Minute + 30*time.Second)
	for name, d := range map[string]k4allv1alpha1.DrainReadiness{
		"cleared":         verdictAt(at, 0),
		"another blocker": verdictAt(at, 1, "BarePod default/debug-y: declares no controller"),
		"more disrupts":   func() k4allv1alpha1.DrainReadiness { d := verdictAt(at, 1, held); d.Disrupts = 2; return d }(),
		"another release": func() k4allv1alpha1.DrainReadiness { d := verdictAt(at, 1, held); d.Release = "v2.8.1"; return d }(),
	} {
		if _, write, err := drainReadinessValue(d, existing, true); err != nil || !write {
			t.Errorf("%s: write=%v err=%v, want it written at once", name, write, err)
		}
	}
	if _, write, _ := drainReadinessValue(verdictAt(at, 1, held), existing, true); write {
		t.Error("the same verdict 30 s after a write: written again")
	}
}

// What the operator cannot read, or that claims a check ahead of this one,
// is always written over.
func TestDrainReadinessValue_RewritesWhatItCannotTrust(t *testing.T) {
	at := time.Date(2026, 11, 28, 1, 0, 0, 0, time.UTC)
	d := verdictAt(at, 0)
	for name, existing := range map[string]string{
		"malformed":     "not json",
		"other version": `{"v":2,"at":"2026-11-28T01:00:00Z","release":"v2.8.0","blocks":0,"disrupts":0,"first":[]}`,
		"field missing": `{"v":1,"at":"2026-11-28T00:59:30Z","release":"v2.8.0","blocks":0,"disrupts":0}`,
		"ahead":         `{"v":1,"at":"2026-11-28T01:05:00Z","release":"v2.8.0","blocks":0,"disrupts":0,"first":[]}`,
		"empty":         "",
	} {
		value, write, err := drainReadinessValue(d, existing, true)
		if err != nil || !write {
			t.Errorf("%s: write=%v err=%v, want it rewritten", name, write, err)
		}
		if back, err := k4allv1alpha1.DecodeDrainReadiness(value); err != nil || !back.At.Time.Equal(at) {
			t.Errorf("%s: value %s (%v)", name, value, err)
		}
	}
	if _, _, err := drainReadinessValue(k4allv1alpha1.DrainReadiness{}, "", false); err == nil {
		t.Error("a verdict without at encoded")
	}
}
