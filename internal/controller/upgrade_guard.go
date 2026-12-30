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
// or the component's hook refuses the step; rm says why, and the component
// stays as it runs.
//
// A component at a step whose workloads were not seen rolled out gets that
// step again (awaitedStep), not the next one, unless it reports a later
// version (laterThanStep): then a person moved it on, or a status write was
// lost, and the path goes on from there (pastStep).
func (r *ReleaseReconciler) nextStep(
	ctx context.Context, log logr.Logger, rm *k4allv1alpha1.ReleaseManifest, name string,
	spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
	current k4allv1alpha1.ComponentStatus, allOK, stepsLeft *bool,
) (toApply k4allv1alpha1.ComponentSpec, intermediate, ok bool) {
	if step, atStep := awaitedStep(spec, current); atStep {
		later, err := r.laterThanStep(ctx, name, step)
		if later != "" {
			return r.pastStep(ctx, log, rm, name, spec, config, current, later, allOK, stepsLeft)
		}
		if err != nil && strings.HasPrefix(current.Message, pastStepPrefix) {
			// It had gone past the step at the last look: one answer that does
			// not come is no reason to put it back.
			log.Error(err, "reading what the component runs failed", "name", name)
			if current.State == k4allv1alpha1.ComponentStateFailed {
				*allOK = false
			} else {
				*stepsLeft = true
			}
			return toApply, false, false
		}
		refused := r.upgradeRefused(ctx, log, rm, name, step, current.InstalledVersion, config, current, allOK, stepsLeft)
		return step, true, !refused
	}
	start, err := r.upgradePathStart(ctx, name, spec, current)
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
		return toApply, false, false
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
		return toApply, false, false
	}
	toApply, intermediate = engine.UpgradeStep(spec, start)
	refused := r.upgradeRefused(ctx, log, rm, name, toApply, start, config, current, allOK, stepsLeft)
	return toApply, intermediate, !refused
}

// laterThanStep is the version that the component reports to run, or to roll
// out, when it is later than the step's; "" when it is not, when nothing says
// so, or when the answer cannot be read (the error).
func (r *ReleaseReconciler) laterThanStep(
	ctx context.Context, name string, step k4allv1alpha1.ComponentSpec,
) (later string, unread error) {
	reporter := r.versionReporter(name, step)
	if reporter == nil {
		return "", nil
	}
	if targets, ok := reporter.(engine.TargetReporter); ok {
		target, err := targets.TargetVersion(ctx)
		if err == nil && newerVersion(target, step.Version) {
			return target, nil
		}
		unread = err
	}
	running, _, err := reporter.RunningVersion(ctx)
	if err == nil && newerVersion(running, step.Version) {
		return running, nil
	}
	return "", goerrors.Join(unread, err)
}

// pastStepPrefix starts the message of a component that waits for a version
// that is not of its path, which it got past a step.
const pastStepPrefix = "moved on by hand from the step "

// pastStep is nextStep for a component at a step of its path that has gone on
// to the version later. Put back to the step it would be downgraded
// (k4all-operator#201).
//
// When later is the release's version, or another step, that is applied: it
// moves nothing, and writes what an apply that failed has left out. Any other
// version has to run first, for as long as a rollout may take; then the
// component is Failed, and the path still goes on when it runs. A version
// after the release's is left alone. The installedVersion stays the step's
// until something is applied: the component is in the cluster.
func (r *ReleaseReconciler) pastStep(
	ctx context.Context, log logr.Logger, rm *k4allv1alpha1.ReleaseManifest, name string,
	spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
	current k4allv1alpha1.ComponentStatus, later string, allOK, stepsLeft *bool,
) (toApply k4allv1alpha1.ComponentSpec, intermediate, ok bool) {
	toApply, intermediate = engine.StepAt(spec, later)
	if c, valid := engine.CompareVersions(later, spec.Version); !intermediate && (!valid || c != 0) {
		if newerVersion(later, spec.Version) {
			r.notNow(rm, name, current, k4allv1alpha1.ComponentStateFailed,
				fmt.Sprintf("%s runs %s, newer than the release's %s: not downgrading it", name, later, spec.Version))
			*allOK = false
			return toApply, false, false
		}
		running, ready, err := r.versionReporter(name, spec).RunningVersion(ctx)
		if err != nil || !ready || !atLeastVersion(running, later) {
			r.waitPastStep(ctx, rm, name, current, later, spec.Version, allOK, stepsLeft)
			return toApply, false, false
		}
		toApply, intermediate = engine.UpgradeStep(spec, later)
	}
	log.Info("the component has gone past the step of its path", "name", name, "step", current.InstalledVersion,
		"runs", later, "version", toApply.Version)
	refused := r.upgradeRefused(ctx, log, rm, name, toApply, later, config, current, allOK, stepsLeft)
	return toApply, intermediate, !refused
}

// waitPastStep records in rm that the component waits until later runs:
// Pending, and Failed once that took longer than a rollout may.
func (r *ReleaseReconciler) waitPastStep(
	ctx context.Context, rm *k4allv1alpha1.ReleaseManifest, name string, current k4allv1alpha1.ComponentStatus, later, release string,
	allOK, stepsLeft *bool,
) {
	what := fmt.Sprintf("%s%s to %s, which is not of the release: ", pastStepPrefix, current.InstalledVersion, later)
	limit := r.rolloutLimit(ctx, name)
	waited := strings.HasPrefix(current.Message, what)
	if waited && (current.State == k4allv1alpha1.ComponentStateFailed || time.Since(current.LastTransitionTime.Time) > limit) {
		*allOK = false
		message := fmt.Sprintf("%sit does not run after %d minutes. The upgrade to %s goes on when it does", what, int(limit.Minutes()), release)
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
	r.notNow(rm, name, current, k4allv1alpha1.ComponentStatePending, what+"waiting for it to run before going on towards "+release)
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
