package controller

import (
	"context"
	goerrors "errors"
	"fmt"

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
// step again (awaitedStep), not the next one, unless it reports that it runs a
// later version (ranPastStep): a person moved it on, the step would be a
// downgrade, and the path goes on from what runs.
func (r *ReleaseReconciler) nextStep(
	ctx context.Context, log logr.Logger, rm *k4allv1alpha1.ReleaseManifest, name string,
	spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
	current k4allv1alpha1.ComponentStatus, allOK, stepsLeft *bool,
) (toApply k4allv1alpha1.ComponentSpec, intermediate, ok bool) {
	step, atStep := awaitedStep(spec, current)
	if atStep && !r.ranPastStep(ctx, name, step) {
		refused := r.upgradeRefused(ctx, log, rm, name, step, current.InstalledVersion, config, current, allOK, stepsLeft)
		return step, true, !refused
	}
	from := current
	if atStep {
		from.State = k4allv1alpha1.ComponentStateUpgrading // whatever it is: what runs counts, not the step
	}
	start, err := r.upgradePathStart(ctx, name, spec, from)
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
		// No installedVersion: the next reconcile reads what runs again.
		rm.Status.Components[name] = k4allv1alpha1.ComponentStatus{
			State:              k4allv1alpha1.ComponentStateFailed,
			Message:            err.Error(),
			LastTransitionTime: metav1.Now(),
		}
		return toApply, false, false
	}
	toApply, intermediate = engine.UpgradeStep(spec, start)
	refused := r.upgradeRefused(ctx, log, rm, name, toApply, start, config, current, allOK, stepsLeft)
	return toApply, intermediate, !refused
}

// ranPastStep tells whether the component reports that it runs, or rolls out,
// a later version than the step's. Nothing that says so, or an answer that
// cannot be read, leaves the step what is to be applied.
func (r *ReleaseReconciler) ranPastStep(ctx context.Context, name string, step k4allv1alpha1.ComponentSpec) bool {
	reporter := r.versionReporter(name, step)
	if reporter == nil {
		return false
	}
	if running, _, err := reporter.RunningVersion(ctx); err == nil && newerVersion(running, step.Version) {
		return true
	}
	targets, ok := reporter.(engine.TargetReporter)
	if !ok {
		return false
	}
	target, err := targets.TargetVersion(ctx)
	return err == nil && newerVersion(target, step.Version)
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
