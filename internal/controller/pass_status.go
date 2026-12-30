package controller

import (
	"context"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
	"github.com/gpillon/k4all-operator/internal/engine"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// A reconcile (a pass) works on the components one after the other, and one
// download that gets no answer holds it for minutes. So the
// ReleaseManifest's status is written during the pass too
// (gpillon/k4all-operator#270):
//
//   - when the work on a component starts: it is Installing (Upgrading
//     between two steps of its path), its message says what is downloaded or
//     applied, or which node loads its images before that (images_first.go),
//     and Ready is False with componentsInWorkReason;
//   - when it failed, before the next component. One that went well is
//     written with the start of the next one. In between, a status with no
//     component in work would read as the end of the pass: k4all-upgrade ends
//     a sync when every component is Installed at its version;
//   - when the uninstall of components starts, once for all of them: to read
//     what is to be deleted takes a download too. Until they are gone, or the
//     reason why they stay is known, they keep their status;
//   - when the pass begins and Ready is True for an older spec.
//
// The end of the pass writes the status as a whole, as it always did
// (patchStatus), and what these writes said is gone.
//
// A component that is tried again from the same inputs stays as it is, Failed
// or Pending, and nothing is written: it is not Ready already, its text says
// why, and a status that went from Failed to Installing at every retry would
// hide that text, and let an upgrade wait for a rollout that never comes. A
// pass that works on nothing writes nothing.

// componentsInWorkReason is the Ready condition's reason during a pass. It is
// a reason of its own: k4all-upgrade takes the reasons of setReadySummary as
// "the operator looked at every component".
const componentsInWorkReason = clusterupgrade.ManifestInWorkReason

// inWorkPrefix starts the message of a component that a pass works on, and
// is in the Ready condition's message while that pass runs (duringPass).
const inWorkPrefix = "in work: "

// passWriteWait bounds one write during a pass: an API server that does not
// answer must not hold the components.
const passWriteWait = 10 * time.Second

// inWork tells whether a pass works on the component, or was stopped while it
// did.
func inWork(st k4allv1alpha1.ComponentStatus) bool {
	return strings.HasPrefix(st.Message, inWorkPrefix)
}

// duringPass tells whether the status of rm was written during a pass, not at
// its end.
func duringPass(rm *k4allv1alpha1.ReleaseManifest) bool {
	ready := meta.FindStatusCondition(rm.Status.Conditions, "Ready")
	return ready != nil && ready.Status == metav1.ConditionFalse && strings.Contains(ready.Message, inWorkPrefix)
}

// notDuringPass leaves out the updates of a ReleaseManifest that a pass wrote
// before its end: they would start the next pass as soon as it is over.
var notDuringPass = predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
	after, ok := e.ObjectNew.(*k4allv1alpha1.ReleaseManifest)
	return !ok || !duringPass(after) || e.ObjectOld.GetGeneration() != after.Generation ||
		!maps.Equal(e.ObjectOld.GetAnnotations(), after.Annotations) || !maps.Equal(e.ObjectOld.GetLabels(), after.Labels)
}}

// passStatus writes the status of a ReleaseManifest during one pass.
type passStatus struct {
	r   *ReleaseReconciler
	log logr.Logger
	// rm is the pass's own: its components have what the pass found so far.
	rm *k4allv1alpha1.ReleaseManifest
	// before are the components when the pass began.
	before map[string]k4allv1alpha1.ComponentStatus
	// edited: no pass ended since the spec changed.
	edited bool
	// paused: this is the first pass after a node upgrade.
	paused bool
	// said are the components that this pass called in work, last the one it
	// worked on last, said or not.
	said map[string]bool
	last string
	// work is the status of the component in work, as starts wrote it.
	work k4allv1alpha1.ComponentStatus
	// wrote: a write was tried, so the cache can be behind the status.
	wrote bool
}

// beginPass is the passStatus of a pass on rm, whose components are still as
// they were. A Ready that is True for an older spec ends here.
func (r *ReleaseReconciler) beginPass(ctx context.Context, log logr.Logger, rm *k4allv1alpha1.ReleaseManifest) *passStatus {
	p := &passStatus{r: r, log: log, rm: rm, before: maps.Clone(rm.Status.Components), said: map[string]bool{}}
	ready := meta.FindStatusCondition(rm.Status.Conditions, "Ready")
	if ready == nil {
		p.edited = true
		return p
	}
	p.edited = ready.ObservedGeneration != rm.Generation || duringPass(rm)
	p.paused = ready.Reason == pausedReason
	if p.edited && ready.Status == metav1.ConditionTrue {
		p.write(ctx, "the release changed, and its components are looked at", nil)
	}
	return p
}

// starts writes that the pass works on the component name now: it applies
// toApply, a step towards the version target or that version, where the
// component is as current says.
func (p *passStatus) starts(
	ctx context.Context, name string, current k4allv1alpha1.ComponentStatus, toApply k4allv1alpha1.ComponentSpec, target string,
) {
	p.last = name
	try := p.r.tries[name].hash + " " + toApply.Version // retryNotDue noted it
	last, tried := p.r.announced[name]
	if p.r.announced == nil {
		p.r.announced = map[string]string{}
	}
	p.r.announced[name] = try
	failed := current.State == k4allv1alpha1.ComponentStateFailed
	switch {
	case (failed || current.State == k4allv1alpha1.ComponentStatePending) && tried && last == try:
		return
	case failed && !tried && !p.edited:
		return // a new operator: nothing says that the inputs are others
	}
	p.said[name] = true
	what := workText(toApply, target)
	st := current
	st.Message = inWorkPrefix + what
	if failed {
		st.Message += "; the last try failed: " + current.Message
	}
	// Installing where another state would be read as more than it is:
	// Upgrading makes the path go on from what runs (upgradePathStart).
	if st.State != k4allv1alpha1.ComponentStateUpgrading && st.State != k4allv1alpha1.ComponentStateInstalling {
		st.State = k4allv1alpha1.ComponentStateInstalling
		st.LastTransitionTime = metav1.Now()
	}
	// An operator that stops here leaves the component half applied: the next
	// one applies it, whatever its inputs are then.
	if st.AppliedHash != nextStepHash {
		st.AppliedHash = applyAgainHash
	}
	p.work = st
	p.write(ctx, name+" ("+what+")", func(next map[string]k4allv1alpha1.ComponentStatus) { next[name] = st })
}

// loads writes what the nodes load before the component in work is applied
// (imagesFirst). A try that is not written as work (starts) says nothing here
// either.
func (p *passStatus) loads(ctx context.Context, what string) {
	name := p.last
	if !p.said[name] {
		return
	}
	st := p.work
	st.Message = inWorkPrefix + what
	p.write(ctx, name+" ("+what+")", func(next map[string]k4allv1alpha1.ComponentStatus) { next[name] = st })
}

// uninstallSaid tells whether the status of a component says already that it is
// uninstalled, or why it is not: a pass that tries that again writes nothing.
func uninstallSaid(st k4allv1alpha1.ComponentStatus) bool {
	return uninstallUnfinished(st) || keptOutOfRelease(st.Message) || strings.HasPrefix(st.Message, removalFailedPrefix)
}

// uninstalls writes that the pass uninstalls the components names now.
func (p *passStatus) uninstalls(ctx context.Context, names []string) {
	if len(names) == 0 {
		return
	}
	slices.Sort(names)
	p.write(ctx, "uninstalls "+strings.Join(names, ", "), nil)
}

// ended writes that the component the pass worked on last failed, when it did
// and the status does not say it yet.
func (p *passStatus) ended(ctx context.Context) {
	name := p.last
	p.last = ""
	st := p.rm.Status.Components[name]
	if name == "" || st.State != k4allv1alpha1.ComponentStateFailed || !p.said[name] && sameButNumbers(p.before[name], st) {
		return
	}
	p.write(ctx, "the components after "+name, nil)
}

// over forgets the tries of the components that are not tried again from the
// same inputs, once the pass has worked on all of them.
func (p *passStatus) over() {
	maps.DeleteFunc(p.r.announced, func(name, _ string) bool {
		state := p.rm.Status.Components[name].State
		return state != k4allv1alpha1.ComponentStateFailed && state != k4allv1alpha1.ComponentStatePending
	})
}

// write stores the status as the pass has it now, with Ready False for what is
// in work; with changes the components before that. A write that fails is
// logged only: the pass goes on, and its end writes all of it.
func (p *passStatus) write(ctx context.Context, what string, with func(map[string]k4allv1alpha1.ComponentStatus)) {
	next := p.rm.DeepCopy()
	for name, st := range next.Status.Components {
		// As the end of the pass has it (keepFailureTexts): the same failure
		// with other numbers is no news.
		if prev, ok := p.before[name]; ok && !p.said[name] && sameButNumbers(prev, st) {
			next.Status.Components[name] = prev
		}
	}
	keepFailedSince(p.before, next)
	if with != nil {
		with(next.Status.Components)
	}
	reason, message := p.ready(next, inWorkPrefix+what)
	engine.SetReadyCondition(next, metav1.ConditionFalse, reason, message)
	// The end of the pass keeps the time at which Ready became False.
	p.rm.Status.Conditions = slices.Clone(next.Status.Conditions)
	p.wrote = true

	ctx, cancel := context.WithTimeout(ctx, passWriteWait)
	defer cancel()
	if err := p.r.patchStatusFrom(ctx, p.r.reader(), next); err != nil {
		p.log.Error(err, "the status is not written during the reconcile, its end writes it", "status", message)
	}
}

// ready is the reason and the message of the Ready condition for what is in
// work. Two reasons stay as they are until the end of the pass, for those who
// wait for that end: k4all-upgrade and the ClusterUpgrade.
func (p *passStatus) ready(rm *k4allv1alpha1.ReleaseManifest, what string) (reason, message string) {
	var failed []string
	for name, st := range rm.Status.Components {
		if st.State == k4allv1alpha1.ComponentStateFailed {
			failed = append(failed, name)
		}
	}
	if len(failed) > 0 {
		slices.Sort(failed)
		what += "; failed (see their status): " + strings.Join(failed, ", ")
	}
	if held := heldForCNI(rm); len(held) > 0 {
		return componentsHeldReason, heldMessage(held) + "; " + what
	}
	if p.paused {
		return pausedReason, "the node upgrade is over; " + what
	}
	return componentsInWorkReason, what
}

// end writes the status at the end of the pass.
func (p *passStatus) end(ctx context.Context) error {
	if !p.wrote {
		return p.r.patchStatus(ctx, p.rm)
	}
	// Past the cache: against a status from before this pass, what is again as
	// it was then would not be in the patch, and "in work" would stay.
	return p.r.patchStatusFrom(ctx, p.r.reader(), p.rm)
}

// sameButNumbers tells whether two statuses of a component say the same, but
// for the numbers of the message (keepFailureTexts), the time and the last look
// at the rollout.
func sameButNumbers(a, b k4allv1alpha1.ComponentStatus) bool {
	for _, st := range []*k4allv1alpha1.ComponentStatus{&a, &b} {
		st.Message = number.ReplaceAllString(st.Message, "#")
		st.LastTransitionTime, st.Rollout = metav1.Time{}, nil
	}
	return equality.Semantic.DeepEqual(a, b)
}

// workText says what the work on a component is: the version, the servers it
// is downloaded from, and the version that this step of its path leads to.
func workText(spec k4allv1alpha1.ComponentSpec, target string) string {
	version := spec.Version
	if version != target {
		version += " (a step towards " + target + ")"
	}
	repo := spec.Repo
	if spec.Type == k4allv1alpha1.ComponentTypeHelmOCI && !strings.Contains(repo, "://") {
		repo = "oci://" + repo
	}
	var hosts []string
	sources := slices.Concat([]string{repo, spec.Source}, spec.Sources)
	if v := strings.TrimSpace(spec.Version); v == "" || v == "latest" {
		sources = slices.Insert(sources, 0, spec.VersionURL) // asked for the version (VersionResolver.Resolve)
	}
	for _, source := range sources {
		// The host alone: a URL can carry a password.
		if u, err := url.Parse(source); err == nil && u.Host != "" && !slices.Contains(hosts, u.Host) {
			hosts = append(hosts, u.Host)
		}
	}
	if len(hosts) == 0 {
		return "applies " + version
	}
	return fmt.Sprintf("downloads %s from %s and applies it", version, strings.Join(hosts, ", "))
}
