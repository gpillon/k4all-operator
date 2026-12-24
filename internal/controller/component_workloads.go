package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// A component is Installed only when the workloads of its last apply are
// rolled out (gpillon/k4all-operator#176). An apply that returns without an
// error says only that the API server took the objects: a pod whose image
// cannot be pulled is still to come.
//
// After an apply the engine names the workloads it wrote, in the status
// (ComponentStatus.Rollout). Until they are rolled out the component is
// Installing (Upgrading on a step of its upgradePath) and nothing is applied
// to it again from the same inputs: each reconcile only looks at the
// workloads, and comes back soon. So no reconcile blocks on a rollout, and
// the other components go on meanwhile.
//
// After workloadsWait the component is Failed, with the workload and what it
// waits for in its message. It is still only looked at: when the workload
// becomes ready the component is Installed, with no new apply.
//
// The status carries all of it, so an operator that restarts goes on where
// the one before stopped. An Installed component has no Rollout and is never
// looked at this way: a pod that restarts later (a node reboot, a drain)
// does not take it out of Installed.

// workloadsWait is how long the workloads of an apply may take to roll out
// before their component is Failed: the time Helm waits for the resources of
// an upgradePath step.
const workloadsWait = 10 * time.Minute

// The Events of a rollout on the ReleaseManifest: one when it goes late, one
// when it ends after that.
const (
	rolloutLateReason     = "RolloutLate"
	rolloutCompleteReason = "RolloutComplete"
	rolloutAction         = "Rollout"
)

const (
	// workloadsWaitingPrefix starts the part of a component's message that
	// says which workload its rollout waits for.
	workloadsWaitingPrefix = "applied, rollout not complete: "
	// workloadsLatePrefix starts that part once the rollout took longer than
	// workloadsWait.
	workloadsLatePrefix = "rollout not complete after "
	// workloadsSeparator is between what the message said before (a hook that
	// failed or waits, an upgrade step) and the rollout part.
	workloadsSeparator = "; "
)

// workloadsPending tells whether the component was applied and its workloads
// have not been seen rolled out since: waiting, or Failed for being late. An
// Installed component never is, whatever its status carries.
func workloadsPending(st k4allv1alpha1.ComponentStatus) bool {
	if st.Rollout == nil {
		return false
	}
	switch st.State {
	case k4allv1alpha1.ComponentStateInstalling, k4allv1alpha1.ComponentStateUpgrading, k4allv1alpha1.ComponentStateFailed:
		return true
	}
	return false
}

// workloadsRolledOut tells whether the workloads st waits for are rolled
// out now, and what the first that is not waits for. It reads the API
// server: right after an apply the cache still has them as they were.
func (r *ReleaseReconciler) workloadsRolledOut(ctx context.Context, st *k4allv1alpha1.ComponentStatus) (bool, string) {
	if st.Rollout == nil {
		return true, ""
	}
	return engine.RolloutStatus(ctx, r.reader(), st.Rollout.Workloads)
}

// lookAtWorkloads is the reconcile of a component that was applied from its
// inputs as they are and whose workloads were not seen rolled out since
// (workloadsPending): nothing is applied again, only the workloads are
// looked at.
//
// Not rolled out: it waits. st says for what, Failed when that is late (one
// Warning Event on rm says so then, and a Normal one when it rolls out
// after all), and
// its hooks have run as on an installed component (some finish what the
// pods need to start), after being how soon a Sync wants to run again.
//
// Rolled out: it does not wait, and st is as workloadsDone leaves it: the
// reconcile goes on as for a component that is Installed, or between two
// steps of its upgradePath.
func (r *ReleaseReconciler) lookAtWorkloads(
	ctx context.Context, log logr.Logger, rm *k4allv1alpha1.ReleaseManifest, name string, spec k4allv1alpha1.ComponentSpec,
	config k4allv1alpha1.ClusterConfigSpec, st *k4allv1alpha1.ComponentStatus, now time.Time,
) (waits bool, after time.Duration) {
	// Failed with a rollout: its rollout is late (workloadsWaiting), and the
	// Event that said so is written.
	wasLate := st.State == k4allv1alpha1.ComponentStateFailed
	rolledOut, what := r.workloadsRolledOut(ctx, st)
	if rolledOut {
		log.Info("the component's workloads are rolled out", "name", name, "version", st.InstalledVersion)
		if wasLate {
			r.event(rm, corev1.EventTypeNormal, rolloutCompleteReason, rolloutAction, fmt.Sprintf(
				"%s: its workloads are rolled out, %s after the apply", name, now.Sub(st.Rollout.Since.Time).Round(time.Second)))
		}
		r.workloadsDone(ctx, name, spec, st, now)
		return false, 0
	}
	base := workloadsBase(st.Message)
	postInstall := hookUnfinished(base)
	if postInstall {
		base = "" // the hook says it again, or it is over
	}
	st.Message = base
	after = r.runHooks(ctx, log, name, spec, config, st, postInstall)
	// One Event when the rollout goes late, not one at every look after.
	if workloadsWaiting(st, what, now) && !wasLate {
		r.event(rm, corev1.EventTypeWarning, rolloutLateReason, rolloutAction, name+": "+st.Message)
	}
	return true, after
}

// afterApply finishes st, the status the engine returned for an apply of
// the component without an error, at version step of its upgradePath when
// intermediate. Its workloads are looked at once: when the apply changed
// none of them they are rolled out already, and the component is Installed
// (or Upgrading, between two steps) as it always was at this point. If not
// it is Installing (or Upgrading) with the rollout it waits for. Its hooks
// run now either way, as they always did. after is how soon a Sync wants to
// run again.
func (r *ReleaseReconciler) afterApply(
	ctx context.Context, log logr.Logger, name string, spec k4allv1alpha1.ComponentSpec,
	config k4allv1alpha1.ClusterConfigSpec, st *k4allv1alpha1.ComponentStatus, step string, intermediate bool,
	now time.Time,
) (after time.Duration, rolledOut bool) {
	rolledOut, what := r.workloadsRolledOut(ctx, st)
	switch {
	case intermediate && rolledOut:
		st.State = k4allv1alpha1.ComponentStateUpgrading
		st.Message = upgradeStepInstalled(step, spec.Version)
	case intermediate:
		st.State = k4allv1alpha1.ComponentStateUpgrading
		st.Message = upgradeStepApplied(step, spec.Version)
	case rolledOut:
		st.State = k4allv1alpha1.ComponentStateInstalled
		st.Message = engine.InstalledMessage
	default:
		st.Message = "" // Installing: a hook's message, then the rollout
	}
	after = r.runHooks(ctx, log, name, spec, config, st, true)
	if rolledOut {
		st.Rollout = nil
		return after, true
	}
	log.Info("the component is applied, its workloads are not rolled out yet", "name", name, "waits", what)
	workloadsWaiting(st, what, now)
	return after, false
}

// workloadsBase is message without its rollout part: what a hook or an
// upgrade step said, "" when the rollout part was all of it.
func workloadsBase(message string) string {
	at := len(message)
	for _, prefix := range []string{workloadsWaitingPrefix, workloadsLatePrefix} {
		if i := strings.Index(message, prefix); i >= 0 && i < at {
			at = i
		}
	}
	return strings.TrimSuffix(message[:at], workloadsSeparator)
}

// workloadsWaiting records in st that its rollout waits for waits. The
// message st has when it is called (a hook that failed or waits, an upgrade
// step, or nothing) stays in front. Past workloadsWait since the apply the
// component is Failed, which is what it returns: the release is then not
// Ready for a failure, not for a change still under way.
func workloadsWaiting(st *k4allv1alpha1.ComponentStatus, waits string, now time.Time) (late bool) {
	part := workloadsWaitingPrefix + waits
	if late = now.Sub(st.Rollout.Since.Time) > workloadsWait; late {
		part = fmt.Sprintf("%s%d minutes: %s", workloadsLatePrefix, int(workloadsWait.Minutes()), waits)
		if st.State != k4allv1alpha1.ComponentStateFailed {
			st.State = k4allv1alpha1.ComponentStateFailed
			st.LastTransitionTime = metav1.NewTime(now)
		}
	}
	if st.Message != "" {
		part = st.Message + workloadsSeparator + part
	}
	st.Message = part
	return late
}

// workloadsDone records in st that the workloads it waited for are rolled
// out. At the release's version the component is Installed; a hook that
// failed or waits keeps its message, so its PostInstall runs again. At
// another version the apply was a step of its upgradePath: the component is
// Upgrading, and the next step may be applied.
func (r *ReleaseReconciler) workloadsDone(
	ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, st *k4allv1alpha1.ComponentStatus, now time.Time,
) {
	base := workloadsBase(st.Message)
	st.Rollout = nil
	atTarget := *st
	atTarget.State = k4allv1alpha1.ComponentStateInstalled
	state := k4allv1alpha1.ComponentStateUpgrading
	st.Message = upgradeStepInstalled(st.InstalledVersion, spec.Version)
	if r.engine.IsInstalled(ctx, name, spec, &atTarget) {
		state = k4allv1alpha1.ComponentStateInstalled
		st.Message = engine.InstalledMessage
		if hookUnfinished(base) {
			st.Message = base
		}
	}
	if st.State != state {
		st.State = state
		st.LastTransitionTime = metav1.NewTime(now)
	}
}

// upgradeStepInstalled is the message of a component between two steps of
// its upgradePath.
func upgradeStepInstalled(step, target string) string {
	return fmt.Sprintf("upgrade step %s installed, upgrading towards %s", step, target)
}

// upgradeStepApplied is the message of a component whose upgradePath step
// is applied and not rolled out yet.
func upgradeStepApplied(step, target string) string {
	return fmt.Sprintf("upgrade step %s applied, upgrading towards %s", step, target)
}
