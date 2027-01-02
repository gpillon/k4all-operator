package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/engine"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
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
// waits for in its message. It is still only looked at, once a minute:
// when the workload becomes ready the component is Installed, with no new
// apply. Only a workload that is gone makes the operator apply the
// component again (applyAgainDue).
//
// A component never leaves a step of its upgradePath whose workloads were
// not seen rolled out (awaitedStep).
//
// The status carries all of it, so an operator that restarts goes on where
// the one before stopped. An Installed component has no Rollout and is never
// looked at this way: a pod that restarts later (a node reboot, a drain)
// does not take it out of Installed.

// workloadsWait is how long the workloads of an apply may take to roll out
// before their component is Failed: the time Helm waits for the resources of
// an upgradePath step. A component whose operator makes the workloads can
// have a longer limit (rolloutLimit).
const workloadsWait = 10 * time.Minute

// workloadsSettle is how long the workloads must stay rolled out, with no
// container restart, before their component is Installed: the time between
// two looks.
const workloadsSettle = upgradeStepInterval

// workloadsLateLook is how often a rollout that is late is looked at: not
// every ten seconds as one that waits, it can be late for hours.
const workloadsLateLook = time.Minute

// workloadsSettling is what a rollout waits for when its workloads are
// rolled out and the second look is still to come.
const workloadsSettling = "the workloads are rolled out, looking again that no container restarts"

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
// Installed component never is, whatever its status carries, and neither is
// one that is Failed for another reason (a downgrade that was refused): the
// rollout it carries is dropped (dropUnreadRollouts), and it is applied
// again when its turn comes.
func workloadsPending(st k4allv1alpha1.ComponentStatus) bool {
	if st.Rollout == nil {
		return false
	}
	switch st.State {
	case k4allv1alpha1.ComponentStateInstalling, k4allv1alpha1.ComponentStateUpgrading:
		return true
	case k4allv1alpha1.ComponentStateFailed:
		return strings.Contains(st.Message, workloadsLatePrefix)
	}
	return false
}

// dropUnreadRollouts removes the rollout from every active component that
// is in a state which does not read it: Failed for a refused downgrade or
// upgrade, Pending. Left there, it would be read again when the component
// comes back to the inputs it was applied from, with the state and the
// message of the refusal. Without it the component is applied again then,
// and looked at as after any apply.
//
// A component that is out of the release keeps its rollout: one kept
// Installed because its uninstall was refused is looked at again when it is
// back (keptWhileAwaited). So does one that keepsRollout names.
func dropUnreadRollouts(rm *k4allv1alpha1.ReleaseManifest, active map[string]k4allv1alpha1.ComponentSpec) {
	for name, spec := range active {
		st, ok := rm.Status.Components[name]
		if !ok || st.Rollout == nil || workloadsPending(st) {
			continue
		}
		if keepsRollout(spec, st) {
			continue
		}
		st.Rollout = nil
		rm.Status.Components[name] = st
	}
}

// awaitedStep returns the step of spec's upgradePath that the component was
// applied at and whose workloads were not seen rolled out since, and
// whether it is at one. A component never leaves such a step: whatever
// makes the operator apply it again (a workload that is gone, other inputs,
// a force-resync, an apply that failed) applies this step again, not the
// next one. The path is there so that no step is jumped, and a step whose
// workloads never ran was not taken.
func awaitedStep(spec k4allv1alpha1.ComponentSpec, st k4allv1alpha1.ComponentStatus) (k4allv1alpha1.ComponentSpec, bool) {
	if st.Rollout == nil {
		return spec, false
	}
	return engine.StepAt(spec, st.InstalledVersion)
}

// keepsRollout tells whether the component's rollout is kept in a state that
// does not read it, because it says that a step is still to be seen rolled
// out: at a step of spec's upgradePath (awaitedStep), and at a version newer
// than spec's, whose downgrade is refused. The release it was on may come
// back, or a later one, and its version be a step there; the release of now
// does not tell.
func keepsRollout(spec k4allv1alpha1.ComponentSpec, st k4allv1alpha1.ComponentStatus) bool {
	_, atStep := awaitedStep(spec, st)
	return atStep || (st.Rollout != nil && newerVersion(st.InstalledVersion, spec.Version))
}

// keptWhileAwaited turns st back into a component whose rollout is awaited
// when it was kept Installed in the middle of one: its feature was turned
// off, its hook refused the uninstall (keptInstalled), and it is back in
// the release with the inputs it was applied from. Nobody saw its workloads
// rolled out, so they are looked at now, with the time limit starting again.
func keptWhileAwaited(st *k4allv1alpha1.ComponentStatus, hash string, now time.Time) {
	if st.State != k4allv1alpha1.ComponentStateInstalled || st.Rollout == nil || st.AppliedHash != hash {
		return
	}
	st.State = k4allv1alpha1.ComponentStateInstalling
	st.LastTransitionTime = metav1.NewTime(now)
	if keptOutOfRelease(st.Message) {
		st.Message = ""
	}
	rollout := *st.Rollout
	rollout.Since = metav1.NewTime(now)
	st.Rollout = &rollout
}

// restartRolloutsAfterPause gives every rollout that is awaited and not
// late its whole time limit again, when the reconcile before this one was
// paused for a node upgrade. Nobody looked while the operator was paused: a
// pod that took two minutes to start must not be late because a hop took
// twelve. A rollout that was late before the pause stays late.
func restartRolloutsAfterPause(rm *k4allv1alpha1.ReleaseManifest, now time.Time) {
	ready := meta.FindStatusCondition(rm.Status.Conditions, "Ready")
	if ready == nil || ready.Reason != pausedReason {
		return
	}
	for name, st := range rm.Status.Components {
		if st.Rollout == nil || st.State == k4allv1alpha1.ComponentStateFailed {
			continue
		}
		rollout := *st.Rollout
		rollout.Since = metav1.NewTime(now)
		st.Rollout = &rollout
		if waitsAtStep(st.Message) {
			st.LastTransitionTime = metav1.NewTime(now) // what waitAtStep counts from
		}
		rm.Status.Components[name] = st
	}
}

// workloadsLook is what one look at the workloads of a component saw.
type workloadsLook struct {
	// rolledOut: rolled out now and at the look before, at least
	// workloadsSettle earlier, with no container restart in between.
	rolledOut bool
	// waits says what the rollout waits for, when not rolledOut.
	waits string
	// settling: rolled out now; what is missing is the second look.
	settling bool
	// gone: a workload is no longer in the cluster.
	gone bool
}

// rolloutLimit is how long after its apply the component may take to roll
// out before it is Failed: workloadsWait, or what its hook says
// (hooks.RolloutReporter).
func (r *ReleaseReconciler) rolloutLimit(ctx context.Context, name string) time.Duration {
	if reporter, ok := r.hookReg.Get(name).(hooks.RolloutReporter); ok {
		nodes := &corev1.NodeList{}
		if err := r.reader().List(ctx, nodes); err != nil {
			r.Log.V(1).Info("the nodes cannot be read: the time limit is the one of a small cluster", "component", name, "error", err)
		}
		return reporter.RolloutLimit(len(nodes.Items))
	}
	return workloadsWait
}

// lookOnce looks at the workloads st waits for. It reads the API server:
// right after an apply the cache still has them as they were.
//
// One look sees one instant, and a container that starts and crashes is
// available for a moment. So the workloads count as rolled out only on two
// looks in a row, at least workloadsSettle apart, between which no
// container of their pods restarted: st carries the first of them
// (rolledOutSince, restarts). That proves that the pods ran for that long
// without a restart, not that they will go on.
//
// What the component's own operator still rolls out counts as a workload does
// (hooks.RolloutReporter), and it is asked only when the workloads run: an
// operator that does not run says nothing new.
func (r *ReleaseReconciler) lookOnce(
	ctx context.Context, name string, st *k4allv1alpha1.ComponentStatus, now time.Time,
) workloadsLook {
	if st.Rollout == nil {
		return workloadsLook{rolledOut: true}
	}
	rollout := *st.Rollout
	st.Rollout = &rollout
	seen, restarts := rollout.RolledOutSince, rollout.Restarts
	rollout.RolledOutSince, rollout.Restarts = nil, 0

	done, what, gone := engine.RolloutStatus(ctx, r.reader(), rollout.Workloads)
	if !done {
		return workloadsLook{waits: what, gone: gone}
	}
	if reporter, ok := r.hookReg.Get(name).(hooks.RolloutReporter); ok {
		if waits, gone := reporter.RolloutWaits(ctx, r.reader(), st.InstalledVersion); waits != "" {
			return workloadsLook{waits: waits, gone: gone}
		}
	}
	count, err := engine.ContainerRestarts(ctx, r.reader(), rollout.Workloads)
	if err != nil {
		return workloadsLook{waits: fmt.Sprintf("the restarts of its pods cannot be read: %v", err)}
	}
	switch {
	case seen != nil && count > restarts:
		rollout.RolledOutSince, rollout.Restarts = ptr.To(metav1.NewTime(now)), count
		return workloadsLook{waits: fmt.Sprintf(
			"a container restarted after the workloads were rolled out (%d restarts of their pods' containers, %d at the look before)",
			count, restarts)}
	case seen == nil || count < restarts:
		// The first look of the row. Fewer restarts: a pod was replaced,
		// and the row starts again with the pods as they are.
		rollout.RolledOutSince, rollout.Restarts = ptr.To(metav1.NewTime(now)), count
	case now.Sub(seen.Time) >= workloadsSettle:
		return workloadsLook{rolledOut: true}
	default:
		rollout.RolledOutSince, rollout.Restarts = seen, restarts
	}
	return workloadsLook{settling: true, waits: workloadsSettling}
}

// reconcileFlags is what the reconcile of the active components gathers:
// see reconcileActiveComponents.
type reconcileFlags struct {
	allOK, stepsLeft bool
	hookRequeue      time.Duration
}

// skipRollouts takes out of st's rollout the workloads the component's hook
// does not want waited for (hooks.RolloutSkipper). With none left there is
// no rollout to wait for.
func (r *ReleaseReconciler) skipRollouts(name string, spec k4allv1alpha1.ComponentSpec, st *k4allv1alpha1.ComponentStatus) {
	skipper, ok := r.hookReg.Get(name).(hooks.RolloutSkipper)
	if !ok || st.Rollout == nil {
		return
	}
	rollout := *st.Rollout
	rollout.Workloads = slices.DeleteFunc(slices.Clone(rollout.Workloads), func(w k4allv1alpha1.WorkloadReference) bool {
		return skipper.SkipsRollout(spec, w)
	})
	st.Rollout = &rollout
	if len(rollout.Workloads) == 0 {
		st.Rollout = nil
	}
}

// awaitOtherOperator gives st a rollout with no workloads when the apply
// wrote none to wait for, and the operator of another component makes them
// from it (hooks.OtherOperatorsRollout).
func (r *ReleaseReconciler) awaitOtherOperator(name string, st *k4allv1alpha1.ComponentStatus, now time.Time) {
	if hook, ok := r.hookReg.Get(name).(hooks.OtherOperatorsRollout); ok && hook.AwaitsOtherOperator() && st.Rollout == nil {
		st.Rollout = &k4allv1alpha1.ComponentRollout{Since: metav1.NewTime(now)}
	}
}

// goneRollout is what a component that is applied again, because a workload
// it waited for was gone, keeps of the rollout before: when it started, and
// whether it was late.
type goneRollout struct {
	since metav1.Time
	late  bool
}

// applyAgainDue tells whether a component whose workload is gone is applied
// again at this look. The first time 30 s after the apply, then after twice
// the time the try before took, and every five minutes in the end, as a
// failed component (retryBackoffCap). A workload that something
// deletes again and again, or that the apply never creates, is so not
// applied at every look.
func applyAgainDue(rollout *k4allv1alpha1.ComponentRollout, now time.Time) bool {
	last := rollout.Since.Time
	if rollout.AppliedAgain != nil && rollout.AppliedAgain.After(last) {
		last = rollout.AppliedAgain.Time
	}
	wait := min(max(last.Sub(rollout.Since.Time), retryBackoff[0]), retryBackoffCap)
	return now.Sub(last) >= wait
}

// awaitWorkloads is the reconcile of a component that was applied from its
// inputs as they are (hash) and whose workloads were not seen rolled out
// since (workloadsPending): nothing is applied again, only the workloads
// are looked at.
//
// waits: its rollout is not over. st is written as it is, and the reconcile
// comes back soon. For a rollout that is late it comes back once a minute
// (workloadsLateLook), and at once at ten seconds when the workloads are
// rolled out and their second look is to come. allOK is false for a late
// one.
//
// Not waits, and again nil: there was nothing to wait for, or it is rolled
// out and st is as workloadsDone leaves it. The reconcile goes on as for a
// component that is Installed, or between two steps of its upgradePath.
//
// Not waits, and again set: a workload is gone, and the time to apply the
// component again has come (applyAgainDue). The reconcile goes on to the
// apply, and afterApply takes again. A component at a step of its
// upgradePath gets that step again (awaitedStep).
func (r *ReleaseReconciler) awaitWorkloads(
	ctx context.Context, log logr.Logger, rm *k4allv1alpha1.ReleaseManifest, name string, spec k4allv1alpha1.ComponentSpec,
	config k4allv1alpha1.ClusterConfigSpec, hash string, st *k4allv1alpha1.ComponentStatus, flags *reconcileFlags,
) (waits bool, again *goneRollout) {
	now := time.Now()
	wasRefused := uninstallWasRefused(st.Message)
	keptWhileAwaited(st, hash, now)
	if !workloadsPending(*st) || st.AppliedHash != hash {
		return false, nil
	}
	wasLate := st.State == k4allv1alpha1.ComponentStateFailed
	seen := r.lookOnce(ctx, name, st, now)
	if seen.rolledOut {
		log.Info("the component's workloads are rolled out", "name", name, "version", st.InstalledVersion)
		r.rolloutEnded(rm, name, wasLate)
		r.workloadsDone(ctx, name, spec, st, now)
		return false, nil
	}
	if seen.gone && applyAgainDue(st.Rollout, now) {
		log.Info("a workload of the component is gone: applying it again", "name", name, "waits", seen.waits)
		return false, &goneRollout{since: st.Rollout.Since, late: wasLate}
	}
	base := workloadsBase(st.Message)
	postInstall := wasRefused || hookUnfinished(base)
	if postInstall {
		base = "" // the hook says it again, or it is over
	}
	st.Message = base
	flags.hookRequeue = sooner(flags.hookRequeue, r.runHooks(ctx, log, name, spec, config, st, postInstall))
	// One Event when the rollout goes late, not one at every look after.
	if workloadsWaiting(st, seen, now, r.rolloutLimit(ctx, name)) && !wasLate {
		r.rolloutLate(rm, name, st.Message)
	}
	if st.State == k4allv1alpha1.ComponentStateFailed && !seen.settling {
		flags.hookRequeue = sooner(flags.hookRequeue, workloadsLateLook)
	} else {
		flags.stepsLeft = true
	}
	flags.allOK = flags.allOK && st.State != k4allv1alpha1.ComponentStateFailed
	return true, nil
}

// afterApply finishes st, the status the engine returned for an apply of
// the component without an error, at version step of its upgradePath when
// intermediate. With no workload to wait for (the apply wrote none, or the
// hook skips them all, and no other operator makes any) the component is Installed, or Upgrading between two
// steps, as it always was at this point. If not, its workloads are looked
// at for the first time, and it is Installing (or Upgrading) with the
// rollout it waits for: the looks after this one end it (lookOnce). Its
// hooks run now either way, as they always did. after is how soon a Sync
// wants to run again.
//
// One that the engine left alone (a static pod whose manifest the operator
// did not write) stays Unmanaged, with why.
//
// again is set when the component was applied again because a workload it
// waited for was gone: the time limit goes on from the first apply.
func (r *ReleaseReconciler) afterApply(
	ctx context.Context, log logr.Logger, rm *k4allv1alpha1.ReleaseManifest, name string, spec k4allv1alpha1.ComponentSpec,
	config k4allv1alpha1.ClusterConfigSpec, st *k4allv1alpha1.ComponentStatus, step string, intermediate bool,
	again *goneRollout,
) (after time.Duration, rolledOut bool) {
	if st.State == k4allv1alpha1.ComponentStateUnmanaged {
		return r.runHooks(ctx, log, name, spec, config, st, true), true
	}
	now := time.Now()
	r.skipRollouts(name, spec, st)
	r.awaitOtherOperator(name, st, now)
	if again != nil && st.Rollout != nil {
		rollout := *st.Rollout
		rollout.Since, rollout.AppliedAgain = again.since, ptr.To(metav1.NewTime(now))
		st.Rollout = &rollout
	}
	seen := r.lookOnce(ctx, name, st, now)
	switch {
	case intermediate && seen.rolledOut:
		st.State = k4allv1alpha1.ComponentStateUpgrading
		st.Message = upgradeStepInstalled(step, spec.Version)
	case intermediate:
		st.State = k4allv1alpha1.ComponentStateUpgrading
		st.Message = upgradeStepApplied(step, spec.Version)
	case seen.rolledOut:
		st.State = k4allv1alpha1.ComponentStateInstalled
		st.Message = engine.InstalledMessage
	default:
		st.State = k4allv1alpha1.ComponentStateInstalling
		st.Message = "" // a hook's message, then the rollout
	}
	after = r.runHooks(ctx, log, name, spec, config, st, true)
	if seen.rolledOut {
		st.Rollout = nil
		if !intermediate {
			r.rolloutEnded(rm, name, false)
		}
		return after, true
	}
	log.Info("the component is applied, its workloads are not rolled out yet", "name", name, "waits", seen.waits)
	if workloadsWaiting(st, seen, now, r.rolloutLimit(ctx, name)) && (again == nil || !again.late) {
		r.rolloutLate(rm, name, st.Message)
	}
	return after, false
}

// rolloutLate records the Event of a component whose rollout goes late.
func (r *ReleaseReconciler) rolloutLate(rm *k4allv1alpha1.ReleaseManifest, name, message string) {
	r.event(rm, corev1.EventTypeWarning, rolloutLateReason, rolloutAction, name, name+": "+message)
	if r.late == nil {
		r.late = map[string]bool{}
	}
	r.late[name] = true
}

// rolloutEnded records the Event that answers rolloutLate's, if there was
// one: wasLate, or a rollout that went late since the operator started and
// was replaced by the one of other inputs, whose status does not say it.
func (r *ReleaseReconciler) rolloutEnded(rm *k4allv1alpha1.ReleaseManifest, name string, wasLate bool) {
	if wasLate || r.late[name] {
		r.event(rm, corev1.EventTypeNormal, rolloutCompleteReason, rolloutAction, name,
			name+": its workloads are rolled out, after the time limit")
	}
	delete(r.late, name)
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

// workloadsWaiting records in st what its rollout waits for (seen). The
// message st has when it is called (a hook that failed or waits, an upgrade
// step, or nothing) stays in front. Past limit since the apply
// (rolloutLimit) the component is Failed, which is what it returns: the release is then not
// Ready for a failure, not for a change still under way. A rollout that is
// complete and only waits for its second look does not become late; one
// that was late stays so until that look.
func workloadsWaiting(st *k4allv1alpha1.ComponentStatus, seen workloadsLook, now time.Time, limit time.Duration) (late bool) {
	part := workloadsWaitingPrefix + seen.waits
	late = st.State == k4allv1alpha1.ComponentStateFailed ||
		(!seen.settling && now.Sub(st.Rollout.Since.Time) > limit)
	if late {
		part = fmt.Sprintf("%s%d minutes: %s", workloadsLatePrefix, int(limit.Minutes()), seen.waits)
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
