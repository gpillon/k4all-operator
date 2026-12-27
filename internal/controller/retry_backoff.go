package controller

import (
	"strings"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// retryBackoff are the waits between the tries of a failed component: the
// first 30 s after it failed, then 1, 2 and 4 minutes after the one before,
// then retryBackoffCap. The backoff sets how soon the reconcile comes back
// for it (failedRetry), and holds the apply when a reconcile comes earlier
// for another reason (retryNotDue). It used to wait for the 5-minute resync:
// Calico failing on DNS at first boot left a cluster waiting 13 minutes.
var retryBackoff = []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute}

const retryBackoffCap = 5 * time.Minute

// retryAfter is how soon a component that has failed for failedFor (since
// its Failed lastTransitionTime, or since it was installed for a failed
// hook) is tried again: the tries fall at fixed times from the failure
// (30 s, 1m30, 3m30, 7m30, then every 5 minutes), so nothing but the status
// says where the backoff is, and a reconcile in between does not move them.
func retryAfter(failedFor time.Duration) time.Duration {
	failedFor = max(failedFor, 0)
	var at time.Duration
	for _, wait := range retryBackoff {
		at += wait
		if failedFor < at {
			return at - failedFor
		}
	}
	return retryBackoffCap - (failedFor-at)%retryBackoffCap
}

// retried tells whether a component's status is a failure that the
// reconcile tries again with retryBackoff: Failed, whatever the error (an
// apply, an uninstall, a stuck operator uninstall), or installed with a
// failed hook. A refused downgrade or takeover waits on a person, not on a
// retry.
func retried(st k4allv1alpha1.ComponentStatus) bool {
	if st.State == k4allv1alpha1.ComponentStateFailed {
		return !strings.HasPrefix(st.Message, downgradeRefusedPrefix) &&
			!strings.HasPrefix(st.Message, valuesDropRefusedPrefix)
	}
	return strings.HasPrefix(st.Message, hookFailedPrefix)
}

// failedTry is the last try of a component that ended Failed.
type failedTry struct {
	// hash of what was applied, at when it failed.
	hash string
	at   time.Time
	// installed are the components that were Installed after that reconcile.
	installed map[string]bool
}

// retryNotDue tells whether the apply of a Failed component waits for its
// next slot (retryAfter): a reconcile that comes for another reason, like
// another component's rollout, or the status that a failure with a text of
// its own at each try writes, tried it again each time
// (k4all-operator#197: 33 tries in five minutes, where 3 were due).
//
// It is tried at once when something changed that can help it: other inputs
// (hash), another component that was not Installed at the last try and is
// now, a force-resync, a new operator (tries is not stored). And always when
// atOnce is set. When it waits, allOK becomes false: it is still Failed.
func (r *ReleaseReconciler) retryNotDue(rm *k4allv1alpha1.ReleaseManifest, name, hash string,
	st k4allv1alpha1.ComponentStatus, atOnce bool, allOK *bool) bool {
	last := r.tries[name]
	if !atOnce && last.hash == hash && !last.at.IsZero() && st.State == k4allv1alpha1.ComponentStateFailed && retried(st) &&
		!newlyInstalled(rm, last.installed) &&
		time.Now().Before(last.at.Add(retryAfter(last.at.Sub(st.LastTransitionTime.Time)))) {
		*allOK = false
		return true
	}
	if r.tries == nil {
		r.tries = map[string]failedTry{}
	}
	r.tries[name] = failedTry{hash: hash} // noteFailedTries completes it when it fails
	return false
}

// newlyInstalled tells whether a component is Installed now that is not in
// before.
func newlyInstalled(rm *k4allv1alpha1.ReleaseManifest, before map[string]bool) bool {
	for name := range installedComponents(rm) {
		if !before[name] {
			return true
		}
	}
	return false
}

// noteFailedTries completes the tries of this reconcile that failed, with
// the time their status has (keepFailedSince has not put back the first
// failure's yet), and forgets the others.
func (r *ReleaseReconciler) noteFailedTries(rm *k4allv1alpha1.ReleaseManifest) {
	for name, try := range r.tries {
		st, ok := rm.Status.Components[name]
		if _, inRelease := rm.Spec.Components[name]; !ok || !inRelease || st.State != k4allv1alpha1.ComponentStateFailed {
			delete(r.tries, name)
			continue
		}
		if try.at.IsZero() {
			try.at, try.installed = st.LastTransitionTime.Time, installedComponents(rm)
			r.tries[name] = try
		}
	}
}

// installedComponents are the names of the Installed components.
func installedComponents(rm *k4allv1alpha1.ReleaseManifest) map[string]bool {
	out := map[string]bool{}
	for name, st := range rm.Status.Components {
		if st.State == k4allv1alpha1.ComponentStateInstalled {
			out[name] = true
		}
	}
	return out
}

// failedRetry is how soon the reconcile comes back to try the failed
// components of the release again (retryAfter), 0 when none failed.
func failedRetry(rm *k4allv1alpha1.ReleaseManifest, now time.Time) time.Duration {
	var next time.Duration
	for name, st := range rm.Status.Components {
		if _, inRelease := rm.Spec.Components[name]; !inRelease || !retried(st) {
			continue
		}
		next = sooner(next, retryAfter(now.Sub(st.LastTransitionTime.Time)))
	}
	return next
}

// keepFailedSince gives every component that was Failed before this
// reconcile and still is the lastTransitionTime it had: the time it went
// Failed, which retryAfter counts from. Each try writes a new status, and its
// time would restart the backoff (and, a new status at every try, start the
// next reconcile at once).
func keepFailedSince(before map[string]k4allv1alpha1.ComponentStatus, rm *k4allv1alpha1.ReleaseManifest) {
	for name, st := range rm.Status.Components {
		prev, ok := before[name]
		if !ok || st.State != k4allv1alpha1.ComponentStateFailed || prev.State != k4allv1alpha1.ComponentStateFailed ||
			prev.LastTransitionTime.IsZero() {
			continue
		}
		st.LastTransitionTime = prev.LastTransitionTime
		rm.Status.Components[name] = st
	}
}
