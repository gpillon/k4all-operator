package controller

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// A status that is the stored one keeps the stored time; one that changed in
// anything, or has no stored time to keep, has the time its writer gave it.
func TestKeepUnchangedSince(t *testing.T) {
	then := metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	now := metav1.NewTime(time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC))
	stored := k4allv1alpha1.ComponentStatus{
		State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: "v1", AppliedHash: "abc",
		Message: "installed", LastTransitionTime: then,
	}
	written := func(change func(*k4allv1alpha1.ComponentStatus)) k4allv1alpha1.ComponentStatus {
		st := stored
		st.LastTransitionTime = now
		if change != nil {
			change(&st)
		}
		return st
	}
	for name, tc := range map[string]struct {
		stored  *k4allv1alpha1.ComponentStatus
		written k4allv1alpha1.ComponentStatus
		want    metav1.Time
	}{
		"nothing changed": {&stored, written(nil), then},
		"another state": {&stored, written(func(st *k4allv1alpha1.ComponentStatus) {
			st.State = k4allv1alpha1.ComponentStateFailed
		}), now},
		"another message": {&stored, written(func(st *k4allv1alpha1.ComponentStatus) {
			st.Message = hookFailedPrefix + "the webhook does not answer"
		}), now},
		"another version": {&stored, written(func(st *k4allv1alpha1.ComponentStatus) { st.InstalledVersion = "v2" }), now},
		"other inputs":    {&stored, written(func(st *k4allv1alpha1.ComponentStatus) { st.AppliedHash = "def" }), now},
		"not stored":      {nil, written(nil), now},
		"stored with no time": {
			&k4allv1alpha1.ComponentStatus{
				State: stored.State, InstalledVersion: stored.InstalledVersion, AppliedHash: stored.AppliedHash,
				Message: stored.Message,
			},
			written(nil), now,
		},
	} {
		t.Run(name, func(t *testing.T) {
			// "other" did not change: what happens to the probe does not
			// move its time. Go walks a map in another order each time,
			// so the probe comes before it in some rounds and after it
			// in others.
			for range 20 {
				before := map[string]k4allv1alpha1.ComponentStatus{"other": stored}
				if tc.stored != nil {
					before["probe"] = *tc.stored
				}
				rm := &k4allv1alpha1.ReleaseManifest{}
				rm.Status.Components = map[string]k4allv1alpha1.ComponentStatus{"probe": tc.written, "other": written(nil)}

				keepUnchangedSince(before, rm)

				got := rm.Status.Components["probe"]
				if !got.LastTransitionTime.Equal(&tc.want) {
					t.Fatalf("lastTransitionTime %v, want %v", got.LastTransitionTime, tc.want)
				}
				got.LastTransitionTime = tc.written.LastTransitionTime
				if got != tc.written {
					t.Fatalf("the status is now %+v, want only its time touched: %+v", got, tc.written)
				}
				if other := rm.Status.Components["other"]; !other.LastTransitionTime.Equal(&then) {
					t.Fatalf("the unchanged component next to it: lastTransitionTime %v, want %v", other.LastTransitionTime, then)
				}
			}
		})
	}
}
