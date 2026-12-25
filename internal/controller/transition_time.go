package controller

import (
	"k8s.io/apimachinery/pkg/api/equality"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// keepUnchangedSince gives every component of rm whose status is the stored
// one in all but its lastTransitionTime the time it has there: the time says
// when the component came to its state, and a reconcile that finds it as it
// was does not move it. patchStatus calls it, so every writer of a status
// goes through it.
//
// A writer that sets a new time on a status it does not change (Removed did,
// at every reconcile) makes the status differ from the stored one as soon as
// a reconcile runs into the next second. That write starts the next reconcile
// at once, and a component that fails slowly is tried again back to back,
// with no backoff.
//
// A status that changed in anything else keeps the time its writer gave it:
// a hook that fails after an apply starts its backoff at that apply
// (retryAfter).
func keepUnchangedSince(stored map[string]k4allv1alpha1.ComponentStatus, rm *k4allv1alpha1.ReleaseManifest) {
	for name, st := range rm.Status.Components {
		prev := stored[name]
		if prev.LastTransitionTime.IsZero() {
			// Not stored, or stored with no time: the writer's time stands.
			continue
		}
		st.LastTransitionTime = prev.LastTransitionTime
		if equality.Semantic.DeepEqual(st, prev) {
			rm.Status.Components[name] = st
		}
	}
}
