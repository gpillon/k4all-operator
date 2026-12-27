package controller

import (
	"regexp"
	"slices"
	"strings"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// retryBackoff are the waits between the tries of a failed component: the
// first 30 s after it failed, then one a minute until 9m30, then
// retryBackoffCap. The first retry comes before them, at once: the status
// that says Failed starts it. The backoff sets how soon the reconcile comes
// back for the component (failedRetry), and holds the apply when a reconcile
// comes earlier for another reason (retryNotDue), so it is dense while a
// cluster installs: Calico failing on DNS at first boot left one waiting 13
// minutes when only the resync tried again.
var retryBackoff = append([]time.Duration{30 * time.Second}, slices.Repeat([]time.Duration{time.Minute}, 9)...)

const retryBackoffCap = 5 * time.Minute

// retryAfter is how soon a component that has failed for failedFor (since
// its Failed lastTransitionTime, or since it was installed for a failed
// hook) is tried again: the tries fall at fixed times from the failure
// (30 s, 1m30, 2m30 and so on until 9m30, then every 5 minutes), so nothing but the status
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

// removalFailedPrefix starts the message of a component whose removal
// (management Removed) failed, uninstallFailedPrefix that of one that its
// feature gate leaves out.
const removalFailedPrefix = "removal failed: "

// failedTry is the last try of a Failed component.
type failedTry struct {
	// hash of what was applied, and the components that were Installed when
	// it began, with the hash of each.
	hash      string
	installed map[string]string
	// count is how many tries failed with that. restarted: this one was the
	// first after a change, so the failure counts from it (keepFailedSince).
	count     int
	restarted bool
	// at is when its reconcile was over, message what the status said then.
	at      time.Time
	message string
}

// retryNotDue tells whether the apply of a Failed component waits for its
// next slot (retryAfter). Without it a reconcile that came for another
// reason, like another component's rollout or the status of a failure whose
// text differs at each try, tried it again each time (k4all-operator#197: 33
// tries in five minutes).
//
// The second try never waits: what failed can be a CRD that the API server
// did not serve yet. A change that can help starts over, with a try at once:
// other inputs (hash), a component that got Installed or was applied anew
// since the try began. So does a status that says something else since, like
// a refusal that is over, a force-resync, or a new operator (tries is not
// stored). atOnce: it does not wait. When it waits, allOK becomes false: it
// is still Failed.
func (r *ReleaseReconciler) retryNotDue(rm *k4allv1alpha1.ReleaseManifest, name, hash string,
	st k4allv1alpha1.ComponentStatus, atOnce bool, allOK *bool) bool {
	last, tried := r.tries[name]
	try := failedTry{hash: hash, installed: installedComponents(rm), count: last.count}
	if tried && (last.hash != hash || gotInstalled(last.installed, try.installed)) {
		try.count, try.restarted = 0, true
	}
	if !atOnce && try.count > 1 && retried(st) && st.Message == last.message &&
		time.Now().Before(last.at.Add(retryAfter(last.at.Sub(st.LastTransitionTime.Time)))) {
		*allOK = false
		return true
	}
	if r.tries == nil {
		r.tries = map[string]failedTry{}
	}
	r.tries[name] = try // noteFailedTries completes it when it fails
	return false
}

// installedComponents are the Installed components with their applied hash.
func installedComponents(rm *k4allv1alpha1.ReleaseManifest) map[string]string {
	out := map[string]string{}
	for name, st := range rm.Status.Components {
		if st.State == k4allv1alpha1.ComponentStateInstalled {
			out[name] = st.AppliedHash
		}
	}
	return out
}

// gotInstalled tells whether a component of now was not Installed before, or
// from other inputs.
func gotInstalled(before, now map[string]string) bool {
	for name, hash := range now {
		if was, ok := before[name]; !ok || was != hash {
			return true
		}
	}
	return false
}

// noteFailedTries completes the tries of this reconcile that failed, and
// forgets those of a component that is not Failed any more.
func (r *ReleaseReconciler) noteFailedTries(rm *k4allv1alpha1.ReleaseManifest) {
	for name, try := range r.tries {
		st := rm.Status.Components[name]
		if _, inRelease := rm.Spec.Components[name]; !inRelease || st.State != k4allv1alpha1.ComponentStateFailed {
			delete(r.tries, name)
			continue
		}
		if try.at.IsZero() {
			try.count, try.at, try.message = try.count+1, time.Now(), st.Message
			r.tries[name] = try
		}
	}
}

// number is what differs between two texts of one failure: the source port
// of a DNS error, an age.
var number = regexp.MustCompile(`\d+`)

// keepFailureTexts keeps the text that a failed hook or uninstall had, when
// the new one differs by its numbers only, for retryBackoff[0]. Those are
// tried at every reconcile, and a new text is a new status, which starts the
// next reconcile at once: 219 calls of one PostInstall in 8 s. An apply has
// retryNotDue for that.
func (r *ReleaseReconciler) keepFailureTexts(before map[string]k4allv1alpha1.ComponentStatus, rm *k4allv1alpha1.ReleaseManifest) {
	for name, st := range rm.Status.Components {
		prev := before[name]
		ofHookOrUninstall := strings.HasPrefix(st.Message, hookFailedPrefix) ||
			strings.HasPrefix(st.Message, uninstallFailedPrefix) || strings.HasPrefix(st.Message, removalFailedPrefix)
		if !ofHookOrUninstall || prev.State != st.State || prev.Message == st.Message ||
			number.ReplaceAllString(prev.Message, "#") != number.ReplaceAllString(st.Message, "#") {
			continue
		}
		if time.Since(r.texts[name]) < retryBackoff[0] {
			st.Message = prev.Message
			rm.Status.Components[name] = st
			continue
		}
		if r.texts == nil {
			r.texts = map[string]time.Time{}
		}
		r.texts[name] = time.Now()
	}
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
// next reconcile at once). A try after a change that can help is a new
// failure, with a backoff of its own, unless it fails with the same text
// (keepUnchangedSince).
func keepFailedSince(before map[string]k4allv1alpha1.ComponentStatus, rm *k4allv1alpha1.ReleaseManifest, tries map[string]failedTry) {
	for name, st := range rm.Status.Components {
		prev, ok := before[name]
		if !ok || st.State != k4allv1alpha1.ComponentStateFailed || prev.State != k4allv1alpha1.ComponentStateFailed ||
			prev.LastTransitionTime.IsZero() || tries[name].restarted {
			continue
		}
		st.LastTransitionTime = prev.LastTransitionTime
		rm.Status.Components[name] = st
	}
}
