package controller

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// joinKeys records what the Events API joins Events by, next to the object:
// two with the same are one Event, with the note of one of them.
type joinKeys []string

func (k *joinKeys) Eventf(_, _ runtime.Object, eventType, reason, action, _ string, _ ...any) {
	*k = append(*k, eventType+" "+reason+" "+action)
}

var _ events.EventRecorder = &joinKeys{}

// k4all-operator#202: two components went late in one reconcile, and the
// Warning of one was not to be read.
func TestRolloutEvents_EachComponentHasItsOwn(t *testing.T) {
	keys := &joinKeys{}
	r, rm := &ReleaseReconciler{Recorder: keys}, &k4allv1alpha1.ReleaseManifest{}
	r.rolloutLate(rm, "metallb", "late")
	r.rolloutLate(rm, "traefik", "late")
	r.rolloutEnded(rm, "traefik", true)
	r.rolloutEnded(rm, "metallb", false) // of other inputs: its status does not say that it was late
	r.rolloutEnded(rm, "metallb", false) // the next rollout, which was in time
	want := &joinKeys{
		"Warning RolloutLate Rollout/metallb", "Warning RolloutLate Rollout/traefik",
		"Normal RolloutComplete Rollout/traefik", "Normal RolloutComplete Rollout/metallb",
	}
	if !reflect.DeepEqual(keys, want) {
		t.Errorf("Events %q\nwant %q", *keys, *want)
	}
}

// A late rollout that a corrected image replaces: its Warning gets its
// answer when the new one is rolled out.
func TestReconcile_ALateRolloutThatOtherInputsHealGetsItsEvent(t *testing.T) {
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": webSpec("registry.example/web:no-such-tag")})
	rec := events.NewFakeRecorder(10)
	r.Recorder = rec
	reconcileRelease(t, r)
	longAgo(t, c)
	reconcileRelease(t, r)
	if got := recordedEvents(rec); len(got) != 1 || !strings.HasPrefix(got[0], "Warning RolloutLate probe: ") {
		t.Fatalf("Events when the rollout goes late: %q, want one Warning", got)
	}
	rm := releaseOf(t, c)
	rm.Spec.Components["probe"] = webSpec("registry.example/web:v1")
	if err := c.Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
	reconcileRelease(t, r)
	if got := recordedEvents(rec); len(got) != 0 {
		t.Errorf("Events when it is applied from other inputs: %q, want none yet", got)
	}
	rollOut(t, c, webKey)
	seenTwice(t, c, r)
	if got := recordedEvents(rec); len(got) != 1 || !strings.HasPrefix(got[0], "Normal RolloutComplete probe: ") {
		t.Errorf("Events when the new rollout ends: %q, want one Normal RolloutComplete", got)
	}
}
