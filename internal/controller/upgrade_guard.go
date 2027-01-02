package controller

import (
	"context"
	goerrors "errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// nextStep is what to apply of spec now: the next version of its upgrade path
// (intermediate), or spec itself. Not ok: nothing yet. The path cannot start,
// a newer version than the release's runs, or the component's hook refuses the
// step; rm says why, and the component stays as it runs.
//
// A component at a step whose workloads were not seen rolled out gets that
// step again (awaitedStep), not the next one, unless it reports a later
// version (laterThan): then a person moved it on, or a status write was lost,
// and the path goes on from there (pastStep); found says so. While what it
// runs cannot be read, the step is not applied over it (waitUnread).
func (r *ReleaseReconciler) nextStep(
	ctx context.Context, log logr.Logger, rm *k4allv1alpha1.ReleaseManifest, name string,
	spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
	current k4allv1alpha1.ComponentStatus, allOK, stepsLeft *bool,
) (toApply k4allv1alpha1.ComponentSpec, intermediate, ok bool, found string) {
	mayGoDown := downgradeAllowed(rm.GetAnnotations()[AllowDowngradeAnnotation], name, spec.Version)
	if step, atStep := awaitedStep(spec, current); atStep {
		later, unread := r.laterThan(ctx, name, step)
		switch {
		case !mayGoDown && newerVersion(later, spec.Version):
			r.refuseNewer(rm, name, spec, current, later, allOK)
			return toApply, false, false, ""
		case later != "":
			return r.pastStep(ctx, log, rm, name, spec, config, current, later, allOK, stepsLeft)
		case unread != nil:
			log.Error(unread, "reading what the component runs failed", "name", name)
			r.waitUnread(ctx, rm, name, current, unread, spec.Version, allOK, stepsLeft)
			return toApply, false, false, ""
		}
		refused := r.upgradeRefused(ctx, log, rm, name, step, current.InstalledVersion, config, current, allOK, stepsLeft)
		return step, true, !refused, ""
	}
	if later, _ := r.laterThan(ctx, name, spec); later != "" && !mayGoDown &&
		(betweenSteps(current) || !r.versionPinned(ctx, name)) {
		r.refuseNewer(rm, name, spec, current, later, allOK)
		return toApply, false, false, ""
	}
	start, err := r.upgradePathStart(ctx, name, spec, current, mayGoDown)
	var wait waitForStep
	switch {
	case goerrors.As(err, &wait):
		*stepsLeft = true
		if current.State != k4allv1alpha1.ComponentStateUpgrading &&
			current.State != k4allv1alpha1.ComponentStatePending {
			current.State = k4allv1alpha1.ComponentStatePending
			current.LastTransitionTime = metav1.Now()
		}
		current.Message = wait.reason
		rm.Status.Components[name] = current
		return toApply, false, false, ""
	case err != nil:
		log.Error(err, "the upgrade path cannot start", "name", name)
		*allOK = false
		// The next reconcile reads what runs again.
		failed := k4allv1alpha1.ComponentStatus{
			State:              k4allv1alpha1.ComponentStateFailed,
			Message:            err.Error(),
			LastTransitionTime: metav1.Now(),
		}
		if current.InstalledVersion != "" {
			failed.InstalledVersion, failed.AppliedHash = current.InstalledVersion, nextStepHash
		}
		rm.Status.Components[name] = failed
		return toApply, false, false, ""
	}
	toApply, intermediate = engine.UpgradeStep(spec, start)
	refused := r.upgradeRefused(ctx, log, rm, name, toApply, start, config, current, allOK, stepsLeft)
	return toApply, intermediate, !refused, ""
}

// laterThan is the version that the component reports to run, or to roll out,
// when it is later than spec's; "" when it is not, when nothing says so, or
// when that cannot be told (unread). A component whose operator has reported
// no version yet runs none: that is an answer.
func (r *ReleaseReconciler) laterThan(
	ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec,
) (later string, unread error) {
	reporter := r.versionReporter(name, spec)
	if reporter == nil {
		return "", nil
	}
	isLater := func(version string, err error) bool {
		if err == nil && version != "" {
			if _, comparable := engine.CompareVersions(version, spec.Version); !comparable {
				err = fmt.Errorf("%s reports %q, which cannot be compared with %s", name, version, spec.Version)
			}
		}
		if err != nil {
			if unread == nil && !goerrors.Is(err, engine.ErrNoVersionYet) {
				unread = err
			}
			return false
		}
		return newerVersion(version, spec.Version)
	}
	if targets, ok := reporter.(engine.TargetReporter); ok {
		if target, err := targets.TargetVersion(ctx); isLater(target, err) {
			return target, nil
		}
	}
	if running, _, err := reporter.RunningVersion(ctx); isLater(running, err) {
		return running, nil
	}
	return "", unread
}

// versionPinned tells whether a person pinned the version that the component
// runs (engine.VersionPinner): no apply of the component changes it.
func (r *ReleaseReconciler) versionPinned(ctx context.Context, name string) bool {
	pinner, ok := r.hookReg.Get(name).(engine.VersionPinner)
	return ok && pinner.VersionPinned(ctx)
}

// refuseNewer records in rm that the component runs, or rolls out, a newer
// version than the release's, and is left at it: neither the release nor a
// step of its path is applied over it. AllowDowngradeAnnotation allows it.
func (r *ReleaseReconciler) refuseNewer(
	rm *k4allv1alpha1.ReleaseManifest, name string, spec k4allv1alpha1.ComponentSpec,
	current k4allv1alpha1.ComponentStatus, later string, allOK *bool,
) {
	*allOK = false
	if betweenSteps(current) {
		current.AppliedHash = nextStepHash
	}
	r.notNow(rm, name, current, k4allv1alpha1.ComponentStateFailed, newerThanRelease(name, later, spec.Version))
}

// newerThanRelease is the message of a component that refuseNewer left alone.
func newerThanRelease(name, runs, release string) string {
	return fmt.Sprintf("%s runs %s, newer than the release's %s: not downgrading it "+
		"(to allow it, annotate the ReleaseManifest with %s: %s=%s)",
		name, runs, release, AllowDowngradeAnnotation, name, release)
}

// The messages of a component at a step of its path that gets nothing applied
// for now: pastStepPrefix and pastStepOf are around the version, not of its
// path, that it got past the step to; unreadPrefix is before the step when
// nothing tells what runs.
const (
	pastStepPrefix = "moved on by hand from the step "
	pastStepOf     = ", which is not of the release: "
	unreadPrefix   = "cannot tell what runs, not applying again the step "
)

// waitsAtStep tells whether message is one of these.
func waitsAtStep(message string) bool {
	return strings.HasPrefix(message, pastStepPrefix) || strings.HasPrefix(message, unreadPrefix)
}

// pastStep is nextStep for a component at a step of its path that has gone on
// to the version later. Put back to the step it would be downgraded
// (k4all-operator#201).
//
// When later is the release's version, or another step, that is applied: it
// moves nothing, and writes what an apply that failed has left out. Any other
// version has to run first, for as long as a rollout may take; then the
// component is Failed, and the path still goes on when it runs. A version
// after the release's comes here only when the downgrade is allowed. The
// installedVersion stays the step's until something is applied: the component
// is in the cluster.
func (r *ReleaseReconciler) pastStep(
	ctx context.Context, log logr.Logger, rm *k4allv1alpha1.ReleaseManifest, name string,
	spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
	current k4allv1alpha1.ComponentStatus, later string, allOK, stepsLeft *bool,
) (toApply k4allv1alpha1.ComponentSpec, intermediate, ok bool, found string) {
	toApply, intermediate = engine.StepAt(spec, later)
	if !intermediate && newerVersion(spec.Version, later) {
		running, ready, err := r.versionReporter(name, spec).RunningVersion(ctx)
		if err != nil || !ready || !atLeastVersion(running, later) {
			r.waitPastStep(ctx, rm, name, current, later, spec.Version, allOK, stepsLeft)
			return toApply, false, false, ""
		}
		toApply, intermediate = engine.UpgradeStep(spec, later)
	}
	log.Info("the component has gone past the step of its path", "name", name, "step", current.InstalledVersion,
		"runs", later, "version", toApply.Version)
	refused := r.upgradeRefused(ctx, log, rm, name, toApply, later, config, current, allOK, stepsLeft)
	return toApply, intermediate, !refused,
		fmt.Sprintf("found at %s, past the step %s: going on from there", later, current.InstalledVersion)
}

// sayFound puts what pastStep found in front of the message of a component
// that waits for its rollout; a hook that failed or waits comes first.
func sayFound(st *k4allv1alpha1.ComponentStatus, found string) {
	if found != "" && !hookUnfinished(st.Message) {
		st.Message = found + workloadsSeparator + st.Message
	}
}

// waitPastStep records in rm that the component waits until later runs.
func (r *ReleaseReconciler) waitPastStep(
	ctx context.Context, rm *k4allv1alpha1.ReleaseManifest, name string, current k4allv1alpha1.ComponentStatus, later, release string,
	allOK, stepsLeft *bool,
) {
	r.waitAtStep(ctx, rm, name, current, pastStepPrefix+current.InstalledVersion+" to "+later+pastStepOf,
		"waiting for it to run before going on towards "+release,
		"it does not run after %d minutes. The upgrade to "+release+" goes on when it does", allOK, stepsLeft)
}

// waitUnread records in rm that the component waits until what it runs can be
// read (unread says why not). One that waits for a version it got past the
// step to (waitPastStep) goes on with that wait.
func (r *ReleaseReconciler) waitUnread(
	ctx context.Context, rm *k4allv1alpha1.ReleaseManifest, name string, current k4allv1alpha1.ComponentStatus, unread error, release string,
	allOK, stepsLeft *bool,
) {
	if to, past := strings.CutPrefix(current.Message, pastStepPrefix+current.InstalledVersion+" to "); past {
		later, _, _ := strings.Cut(to, pastStepOf)
		r.waitPastStep(ctx, rm, name, current, later, release, allOK, stepsLeft)
		return
	}
	why := strings.ReplaceAll(unread.Error(), "%", "%%")
	r.waitAtStep(ctx, rm, name, current, unreadPrefix+current.InstalledVersion+": ",
		"waiting for an answer before going on towards "+release+": "+unread.Error(),
		"no answer after %d minutes. The upgrade to "+release+" goes on when there is one: "+why, allOK, stepsLeft)
}

// waitAtStep records in rm that nothing is applied to a component at a step
// of its path, for the reason what: Pending with until, and Failed with late
// (a format, of the minutes) once that took longer than a rollout may. Its
// time counts from the first time that its message starts with what.
func (r *ReleaseReconciler) waitAtStep(
	ctx context.Context, rm *k4allv1alpha1.ReleaseManifest, name string, current k4allv1alpha1.ComponentStatus, what, until, late string,
	allOK, stepsLeft *bool,
) {
	limit := r.rolloutLimit(ctx, name)
	waited := strings.HasPrefix(current.Message, what)
	if waited && (current.State == k4allv1alpha1.ComponentStateFailed || time.Since(current.LastTransitionTime.Time) > limit) {
		*allOK = false
		message := what + fmt.Sprintf(late, int(limit.Minutes()))
		if current.State != k4allv1alpha1.ComponentStateFailed {
			r.rolloutLate(rm, name, message)
		}
		r.notNow(rm, name, current, k4allv1alpha1.ComponentStateFailed, message)
		return
	}
	*stepsLeft = true
	if !waited {
		current.State = "" // its time begins now
	}
	r.notNow(rm, name, current, k4allv1alpha1.ComponentStatePending, what+until)
}

// notNow records in rm why the component stays as it runs.
func (r *ReleaseReconciler) notNow(
	rm *k4allv1alpha1.ReleaseManifest, name string, current k4allv1alpha1.ComponentStatus,
	state k4allv1alpha1.ComponentState, message string,
) {
	if current.State != state {
		current.State = state
		current.LastTransitionTime = metav1.Now()
	}
	current.Message = message
	rm.Status.Components[name] = current
}

// upgradeRefused asks the component's hook (hooks.UpgradeGuard) whether
// toApply may be applied where installed is ("": not known). When it may not,
// the component stays as it runs, and rm says why: Pending while the hook
// prepares the step (stepsLeft), Failed with the reason when it refuses it or
// cannot tell (not allOK).
func (r *ReleaseReconciler) upgradeRefused(
	ctx context.Context, log logr.Logger, rm *k4allv1alpha1.ReleaseManifest, name string,
	toApply k4allv1alpha1.ComponentSpec, installed string, config k4allv1alpha1.ClusterConfigSpec,
	current k4allv1alpha1.ComponentStatus, allOK, stepsLeft *bool,
) bool {
	guard, ok := r.hookReg.Get(name).(hooks.UpgradeGuard)
	if !ok {
		return false
	}
	reason, err := guard.UpgradeBlocked(ctx, toApply, installed, config)
	if reason == "" && err == nil {
		return false
	}
	state := k4allv1alpha1.ComponentStateFailed
	var waiting hooks.Waiting
	switch {
	case goerrors.As(err, &waiting):
		state = k4allv1alpha1.ComponentStatePending
		current.Message = err.Error()
	case err != nil:
		current.Message = fmt.Sprintf("not upgrading to %s: cannot tell whether it is safe: %v", toApply.Version, err)
	case installed == toApply.Version:
		current.Message = fmt.Sprintf("not applying %s: %s", toApply.Version, reason)
	default:
		current.Message = fmt.Sprintf("not upgrading to %s: %s", toApply.Version, reason)
	}
	log.Info("the component is not upgraded now", "name", name, "version", toApply.Version, "reason", current.Message)
	if current.State != state {
		current.State = state
		current.LastTransitionTime = metav1.Now()
	}
	if state == k4allv1alpha1.ComponentStatePending {
		*stepsLeft = true
	} else {
		*allOK = false
	}
	rm.Status.Components[name] = current
	return true
}
