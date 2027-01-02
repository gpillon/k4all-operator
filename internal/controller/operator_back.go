package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	appsv1ac "k8s.io/client-go/applyconfigurations/apps/v1"
	corev1ac "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
	"github.com/gpillon/k4all-operator/internal/engine"
	"github.com/gpillon/k4all-operator/internal/version"
)

// The way back of the operator's own update, and its tries (k4all ADR-0029).
//
// The operator updates itself as any component: it applies the manifest that
// its entry of the ReleaseManifest names. Its Deployment is a rolling update
// of one replica, so the old pod stays, and leads, until the new one is Ready
// (internal/canlead). When the new one is not Ready at the Deployment's
// deadline, the old operator goes back:
//
//  1. it notes why, in status.operator.wentBack;
//  2. it applies the pod template of its own ReplicaSet;
//  3. it puts its old entry back into the ReleaseManifest;
//  4. it waits until the Deployment is complete on that template.
//
// An operator that stops in between goes on from the note. The CRDs and the
// rights of the newer version stay: the new operator never led, and to take a
// field away from a CRD deletes what is stored in it.
//
// Then the same entry is tried again, three times in all. When the next try
// starts is the ClusterUpgrade's to say (clusterupgrade.operatorTry): it knows
// the pause, the graph and what else holds an upgrade. It says so with
// RetryOperatorAnnotation, and the try begins here:
//
//  1. it is counted in the note, before it changes anything;
//  2. the entry that failed is written into the ReleaseManifest again;
//  3. it is applied and awaited as any version is.
//
// The count is in the ReleaseManifest's status, next to what it counts, and
// this controller is its only writer. An update that k4all-upgrade starts on a
// node has no step in the ClusterUpgrade that could have it.
//
// Outside of a try that entry is not applied: whoever writes it again (a sync
// of k4all-upgrade that goes on after an interruption, a GitOps tool) gets a
// Failed component that says why, and adds no try. Another entry is applied as
// always.
//
// Once the new operator leads there is no way back: nobody is left to do it.

// operatorComponent is the operator's own entry in the ReleaseManifest.
const operatorComponent = "k4all-operator"

// RetryOperatorAnnotation on the ReleaseManifest allows a try of the version of
// k4all-operator that did not get Ready. A person sets it to that version: the
// count starts at zero, and the entry that failed is applied as soon as it is
// there. The ClusterUpgrade controller does the same for a new request, and adds
// a number for its own word (retryOperator). So a stale annotation allows
// nothing. The operator removes it when it has read it.
const RetryOperatorAnnotation = "k4all.magesgate.com/retry-operator"

// retryOperator is the value of RetryOperatorAnnotation with which the
// ClusterUpgrade controller allows the try number try of the version failed
// ("v0.10.1 2"). With 0, a person's retry there, the count starts at zero and no
// try begins: the first one comes with its number too, once nothing holds it.
func retryOperator(failed string, try int32) string {
	return fmt.Sprintf("%s %d", failed, try)
}

// releaseFieldManager is the field manager of the entry that is put back:
// k4all-upgrade's, which wrote the one that failed (ADR-0029: the tool and the
// operator are one writer of the release).
const releaseFieldManager = "k4all-upgrade"

const (
	// operatorNotReadyReason is the reason of the condition OperatorWentBack.
	operatorNotReadyReason = "NotReadyInTime"
	// operatorWentBackAction is the action of its Event.
	operatorWentBackAction = "Update"
	// operatorRefusedPrefix starts the component's message while the entry
	// asks for the version that failed, and no try runs.
	operatorRefusedPrefix = "not applied now: "
	// askPodWait bounds the question to a pod why it is not Ready.
	askPodWait = 3 * time.Second
	// askPodLimit is how much of its answer is kept.
	askPodLimit = 500
)

// ownUpdate is what a reconcile knows of the operator's own update.
type ownUpdate struct {
	*ReleaseReconciler
	log logr.Logger
	rm  *k4allv1alpha1.ReleaseManifest
	// config is the ClusterConfig's spec: the operator's override is in it.
	config k4allv1alpha1.ClusterConfigSpec
}

// leftAlone tells whether nothing is applied for the component name, whatever
// its workloads do: leftAlone, and for the operator itself what stays says.
// allOK is false for an entry of the operator that is refused.
func (r ownUpdate) leftAlone(ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, hash string,
	st *k4allv1alpha1.ComponentStatus, allOK *bool) bool {
	if name != operatorComponent || !r.stays(ctx, spec, hash, st) {
		return leftAlone(name, st, hash)
	}
	*allOK = *allOK && st.State != k4allv1alpha1.ComponentStateFailed
	return true
}

// awaitWorkloads is ReleaseReconciler.awaitWorkloads, after which the
// operator's own rollout may go back.
func (r ownUpdate) awaitWorkloads(ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, hash string,
	st *k4allv1alpha1.ComponentStatus, flags *reconcileFlags) (waits bool, again *goneRollout) {
	wereOK := flags.allOK
	waits, again = r.ReleaseReconciler.awaitWorkloads(ctx, r.log, r.rm, name, spec, r.config, hash, st, flags)
	if waits && name == operatorComponent {
		// Written on the way, before anything is changed.
		r.rm.Status.Components[name] = *st
		if r.goesBack(ctx, spec, hash, st) {
			flags.allOK = wereOK && st.State != k4allv1alpha1.ComponentStateFailed
		}
	}
	return waits, again
}

// stays tells whether there is nothing to apply for the operator's own entry
// (spec, with the applied hash hash) because of a way back: one that is not
// over yet goes on here, a try that begins writes its entry, and an entry that
// asks again for the version that failed is not applied outside of a try. st is
// then what the component is.
func (r ownUpdate) stays(
	ctx context.Context, spec k4allv1alpha1.ComponentSpec, hash string, st *k4allv1alpha1.ComponentStatus,
) bool {
	rm, log := r.rm, r.log
	if wentBack(rm) == nil {
		return false
	}
	if failed := wentBack(rm).Version; r.Version != "" && version.Same(r.Version, failed) {
		// The new operator leads: it got Ready, in this try or while the old
		// one gave it up, or a person applied its install.yaml.
		log.Info("this operator is the version that an older one gave up: there is no way back any more", "version", r.Version)
		forgetWayBack(rm)
		return false
	}
	if r.readRetry(ctx, spec, hash) {
		r.stands(st, false)
		return true
	}
	back := wentBack(rm)
	switch {
	case back.Trying() && hash == back.Hash:
		return false
	case back.Trying() && r.isOldEntry(spec) && st.AppliedHash == hash:
		if asked := operatorEntry(back.Asked); asked == nil {
			log.Info("the entry of the version to try is not known: whoever asks for it writes it", "version", back.Version)
		} else if err := r.putEntry(ctx, spec.Version, *asked); err != nil {
			log.Error(err, "the try of the operator's version has not begun: its entry is not written", "version", back.Version)
		}
		return true
	case back.Trying() && r.isOldEntry(spec):
		// Somebody took the entry back in the middle of the try, which ends it:
		// as a release of an older version, it would be refused.
		failed := failedTryOf(back, spec.Version, "its entry was taken back in the middle of the try")
		if !r.write(ctx, rm.Status.Operator.Entry, failed) {
			return true
		}
		return r.finish(ctx, hash, st)
	case back.Trying():
		// Somebody asked for another version in the middle of the try.
		forgetWayBack(rm)
		return false
	case back.DoneAt == nil:
		return r.finish(ctx, hash, st)
	case hash != back.Hash:
		// The entry of what runs, or another one, which is applied.
		if r.isOldEntry(spec) && st.AppliedHash == hash {
			r.stands(st, false)
		}
		return false
	case back.Tries == 0 && !back.WaitsForUpgrade:
		// A person said so, and the entry is there: the first try.
		first := back.DeepCopy()
		first.Tries = 1
		return !r.write(ctx, rm.Status.Operator.Entry, first)
	}
	r.stands(st, true)
	return true
}

// readRetry does what RetryOperatorAnnotation says, and removes it: a start at
// zero, or the next try. A number that is not the next one is of a try that was
// counted already. The entry (spec, hash) has to be of what runs or of the
// version that failed: a try does not take the place of another version.
//
// A retry of the ClusterUpgrade (0) also puts the old entry back, where somebody
// wrote the one that failed again: the first try then begins as every other one
// does. putBack tells that. When it does not go well, or no old entry is known,
// the one that failed stays refused until that try.
func (r ownUpdate) readRetry(ctx context.Context, spec k4allv1alpha1.ComponentSpec, hash string) (putBack bool) {
	rm, back := r.rm, wentBack(r.rm).DeepCopy()
	of, try, numbered := strings.Cut(rm.Annotations[RetryOperatorAnnotation], " ")
	if of == "" || !version.Same(of, back.Version) {
		return false
	}
	changed, retried := true, try == "0"
	switch {
	case !numbered || retried:
		r.log.Info("a person starts the operator's version that did not get Ready again", "version", back.Version)
		// A try that runs is then the first.
		back.Tries, back.Reasons, back.Message = back.Tries-int32(len(back.Reasons)), nil, ""
		back.WaitsForUpgrade = retried && back.Tries == 0
	case !back.Trying() && back.DoneAt != nil && back.Tries < clusterupgrade.OperatorTries &&
		try == strconv.Itoa(int(back.Tries)+1) && (hash == back.Hash || r.isOldEntry(spec)):
		back.Tries++
		back.WaitsForUpgrade = false
		r.log.Info("the operator's version that did not get Ready is tried again", "version", back.Version, "try", back.Tries)
	default:
		changed = false
	}
	if changed && !r.write(ctx, rm.Status.Operator.Entry, back) {
		return false
	}
	if old := notedEntry(rm); retried && back.WaitsForUpgrade && back.DoneAt != nil && hash == back.Hash && old != nil {
		if err := r.putEntry(ctx, back.Version, *old); err != nil {
			r.log.Error(err, "the operator's entry of before is not put back: the one that failed waits for its try", "version", back.Version)
		} else {
			putBack = true
		}
	}
	if err := removeAnnotations(ctx, r.Client, rm.DeepCopy(), []string{RetryOperatorAnnotation}); err != nil {
		r.log.Error(err, "the annotation that allowed a try is not removed")
		return putBack
	}
	delete(rm.Annotations, RetryOperatorAnnotation)
	return putBack
}

// write stores back in the status, with the operator's entry that works and the
// condition that says it, before anything else is changed. It tells whether
// that went well; if not, rm is as it was.
func (r ownUpdate) write(ctx context.Context, entry *apiextensionsv1.JSON, back *k4allv1alpha1.OperatorWentBack) bool {
	rm := r.rm
	operator, conditions := rm.Status.Operator, slices.Clone(rm.Status.Conditions)
	rm.Status.Operator = &k4allv1alpha1.OperatorStatus{Entry: entry, WentBack: back}
	if len(back.Reasons) == 0 {
		meta.RemoveStatusCondition(&rm.Status.Conditions, k4allv1alpha1.ConditionOperatorWentBack)
	} else {
		meta.SetStatusCondition(&rm.Status.Conditions, metav1.Condition{
			Type: k4allv1alpha1.ConditionOperatorWentBack, Status: metav1.ConditionTrue, ObservedGeneration: rm.Generation,
			Reason: operatorNotReadyReason, Message: r.says()})
	}
	if err := r.patchStatus(ctx, rm); err != nil {
		r.log.Error(err, "the operator's update cannot be noted: nothing is changed yet", "version", back.Version, "try", back.Tries)
		rm.Status.Operator, rm.Status.Conditions = operator, conditions
		return false
	}
	return true
}

// says is what the ReleaseManifest says of the version that did not get Ready.
func (r ownUpdate) says() string {
	back := wentBack(r.rm)
	const of = clusterupgrade.OperatorTries
	switch {
	case back.Trying():
		return fmt.Sprintf("%s. Try %d of %d runs", back.Message, back.Tries, of)
	case back.WaitsForUpgrade:
		return fmt.Sprintf("a person asked to try k4all-operator %s again: the ClusterUpgrade says when that starts, or what holds it", back.Version)
	case back.Tries == 0:
		return fmt.Sprintf("a person asked to try k4all-operator %s again", back.Version)
	case back.Tries < of:
		return fmt.Sprintf("%s. That was try %d of %d: the next one starts %d minutes after the way back, "+
			"and the ClusterUpgrade says when, or what holds it", back.Message, back.Tries, of, int(clusterupgrade.OperatorTryPause.Minutes()))
	}
	return fmt.Sprintf("%s. %s is not tried again by itself; a newer version is. To try it again, once the cause is gone: "+
		"kubectl annotate releasemanifest %s %s=%s", back.Message, back.Version, r.rm.Name, RetryOperatorAnnotation, back.Version)
}

// whyEach is why the tries failed: once when each failed for the same reason,
// whatever its numbers and the names of its pods are.
func whyEach(reasons []string) string {
	kind := func(why string) string { return number.ReplaceAllString(podName.ReplaceAllString(why, "pod: "), "#") }
	out := make([]string, 0, len(reasons))
	same := true
	for i, why := range reasons {
		same = same && kind(why) == kind(reasons[0])
		out = append(out, fmt.Sprintf("try %d: %s", i+1, why))
	}
	if same {
		return reasons[len(reasons)-1]
	}
	return strings.Join(out, "; ")
}

// podName is the name of a pod in the reason of a rollout that is late.
var podName = regexp.MustCompile(`\bpod \S+: `)

// goesBack looks at the operator's own rollout, which is awaited, and goes back
// when it is late, the Deployment gave it up and this operator is the one of
// before. st is then what the component is after it.
func (r ownUpdate) goesBack(
	ctx context.Context, spec k4allv1alpha1.ComponentSpec, hash string, st *k4allv1alpha1.ComponentStatus,
) bool {
	rm, log := r.rm, r.log
	if st.State != k4allv1alpha1.ComponentStateFailed || r.Self.Name == "" {
		return false
	}
	own, deployment, err := r.ownTemplate(ctx)
	if err != nil {
		log.Error(err, "cannot tell whether the operator's update has to go back")
		return false
	}
	if sameTemplate(own.Spec.Template, deployment.Spec.Template) || !deadlineExceeded(deployment) {
		return false
	}
	why := st.Message
	if _, after, ok := strings.Cut(why, workloadsLatePrefix); ok {
		why = "not rolled out after " + after
	}
	if says := r.askNewPod(ctx, own, deployment); says != "" {
		why += "; its pod says: " + says
	}
	old := r.workingEntry(spec)
	runs := r.Version
	if old != nil {
		runs = old.Version
	}
	if runs == "" {
		runs = "a build with no version"
	}
	back := &k4allv1alpha1.OperatorWentBack{Version: spec.Version, Hash: hash, Asked: entryJSON(&spec), Tries: 1}
	if was := wentBack(rm); was != nil && was.Hash == hash && was.Trying() {
		back = was
	}
	if len(back.Reasons) == 0 {
		back.Release = r.asker(ctx)
	}
	back = failedTryOf(back, runs, why)
	log.Info("the operator's new version did not get Ready: going back", "version", spec.Version, "to", runs, "try", back.Tries, "why", why)
	// Before anything is changed: whoever goes on must know that it does.
	if !r.write(ctx, entryJSON(old), back) {
		return false
	}
	r.event(rm, corev1.EventTypeWarning, k4allv1alpha1.ConditionOperatorWentBack, operatorWentBackAction, operatorComponent, r.says())
	r.finish(ctx, hash, st)
	return true
}

// failedTryOf is back after its try failed because of why, while the version
// runs leads.
func failedTryOf(back *k4allv1alpha1.OperatorWentBack, runs, why string) *k4allv1alpha1.OperatorWentBack {
	back = back.DeepCopy()
	back.Reasons = append(back.Reasons, why)
	back.At, back.DoneAt = metav1.Now(), nil
	back.Message = fmt.Sprintf("k4all-operator %s did not get Ready, and the version before it (%s), which still leads, is back: %s",
		back.Version, runs, whyEach(back.Reasons))
	return back
}

// asker is the release that the ClusterUpgrade asked a node for, and whose sync
// wrote the operator's entry, "" when it asked for none.
func (r ownUpdate) asker(ctx context.Context) string {
	list := &corev1.NodeList{}
	if err := r.reader().List(ctx, list); err != nil {
		r.log.Error(err, "cannot tell which release asked for the operator's version")
		return ""
	}
	nodes := make([]clusterupgrade.Node, 0, len(list.Items))
	for i := range list.Items {
		nodes = append(nodes, decideNode(&list.Items[i]))
	}
	return clusterupgrade.SyncRequest(nodes)
}

// finish puts the operator's pod template back, and then its entry, where they
// are not back yet, and notes when the Deployment is complete on that template:
// before that, the next try would have less than the whole deadline. st is then
// what the component is. It tells whether that is all: an entry that somebody
// wrote meanwhile is still to be applied.
func (r ownUpdate) finish(ctx context.Context, hash string, st *k4allv1alpha1.ComponentStatus) bool {
	rm, log, back := r.rm, r.log, wentBack(r.rm)
	unfinished := func(what string, err error) bool {
		log.Error(err, "the way back of the operator is not over", "step", what)
		if st.State != k4allv1alpha1.ComponentStateFailed {
			st.State, st.LastTransitionTime = k4allv1alpha1.ComponentStateFailed, metav1.Now()
		}
		st.Message = fmt.Sprintf("%s; going back is not over, %s: %v", back.Message, what, err)
		return true
	}
	own, deployment, err := r.ownTemplate(ctx)
	if err != nil {
		return unfinished("reading the operator's Deployment", err)
	}
	complete := rolledBack(deployment)
	if !sameTemplate(own.Spec.Template, deployment.Spec.Template) {
		if err := r.applyTemplate(ctx, own.Spec.Template, deployment); err != nil {
			return unfinished("applying the pod template of before", err)
		}
		complete = false
		log.Info("the operator's pod template of before is back", "replicaset", own.Name)
	}
	asksForFailed := hash == back.Hash
	// Once: whoever writes the entry that failed again, later, is not fought.
	if old := notedEntry(rm); asksForFailed && st.AppliedHash == hash && old != nil {
		switch err := r.putEntry(ctx, back.Version, *old); {
		case errors.IsInvalid(err):
			// Another version was asked for meanwhile, which the next
			// reconcile reads; or the entry is refused, and stays.
			log.Info("the operator's entry is not put back", "error", err.Error())
		case err != nil:
			return unfinished("putting the entry of before into the ReleaseManifest", err)
		default:
			asksForFailed = false
			log.Info("the operator's entry of before is back", "version", old.Version)
		}
	}
	over := asksForFailed || r.isOldEntry(rm.Spec.Components[operatorComponent])
	if complete || !over {
		back.DoneAt = ptr.To(metav1.Now())
	}
	r.stands(st, asksForFailed)
	return over
}

// rolledBack tells whether the Deployment controller has seen the template of
// the Deployment, and every pod is of it and available.
func rolledBack(d *appsv1.Deployment) bool {
	want, st := ptr.Deref(d.Spec.Replicas, 1), d.Status
	return st.ObservedGeneration >= d.Generation && st.UpdatedReplicas == want && st.Replicas == want && st.AvailableReplicas == want
}

// soon is how soon a reconcile has to come back for a way back that is not
// over, or a try whose entry is not written; 0 when there is none.
func (r ownUpdate) soon() time.Duration {
	back := wentBack(r.rm)
	if back != nil && (back.Trying() && r.isOldEntry(r.rm.Spec.Components[operatorComponent]) || !back.Trying() && back.DoneAt == nil) {
		return upgradeStepInterval
	}
	return 0
}

// stands makes st the status of the operator's component at the version that
// runs: Installed from the old entry, so nothing applies its manifest again,
// which would bring the old CRDs back. refused: the entry asks for the version
// that failed, and it is Failed.
func (r ownUpdate) stands(st *k4allv1alpha1.ComponentStatus, refused bool) {
	now := k4allv1alpha1.ComponentStatus{
		State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: r.Version, Message: r.says(), LastTransitionTime: metav1.Now()}
	if old := notedEntry(r.rm); old != nil {
		now.InstalledVersion, now.AppliedHash = old.Version, r.hash(*old)
	}
	if refused {
		now.State, now.Message = k4allv1alpha1.ComponentStateFailed, operatorRefusedPrefix+now.Message
	}
	if st.State == now.State {
		now.LastTransitionTime = st.LastTransitionTime
	}
	*st = now
}

// hash is the applied hash of an entry of the operator. It has no hook, so the
// entry and its override are all that is in it.
func (r ownUpdate) hash(entry k4allv1alpha1.ComponentSpec) string {
	return r.appliedHash(operatorComponent, entry, r.config, nil)
}

func (r ownUpdate) isOldEntry(spec k4allv1alpha1.ComponentSpec) bool {
	old := notedEntry(r.rm)
	return old != nil && r.hash(*old) == r.hash(spec)
}

// workingEntry is the entry of the version that runs: the one that was noted
// when it was Installed (note). With none, the entry that failed at
// this binary's version, when the version is all that its addresses differ
// in. Nil when that cannot be told either.
func (r ownUpdate) workingEntry(failed k4allv1alpha1.ComponentSpec) *k4allv1alpha1.ComponentSpec {
	if noted := notedEntry(r.rm); noted != nil && noted.Version != "latest" &&
		(r.Version == "" || version.Same(noted.Version, r.Version)) {
		return noted
	}
	sources := failed.Sources
	if len(sources) == 0 {
		sources = []string{failed.Source}
	}
	if r.Version == "" || !slices.ContainsFunc(sources, func(s string) bool { return strings.Contains(s, "{{ version }}") }) {
		return nil
	}
	entry := failed.DeepCopy()
	entry.Version = r.Version
	return entry
}

// note notes the operator's entry when that version is Installed, and ends what
// an earlier way back left once another version is. An operator that is not
// managed (Unmanaged, or in no release) has no note.
func (r ownUpdate) note() {
	rm := r.rm
	spec, inRelease := rm.Spec.Components[operatorComponent]
	if !inRelease || spec.Management == k4allv1alpha1.ComponentManagementUnmanaged ||
		spec.Management == k4allv1alpha1.ComponentManagementRemoved {
		forgetWayBack(rm)
		rm.Status.Operator = nil
		return
	}
	st := rm.Status.Components[operatorComponent]
	if st.State != k4allv1alpha1.ComponentStateInstalled || st.AppliedHash != r.hash(spec) {
		return
	}
	operator := rm.Status.Operator
	if operator == nil {
		operator = &k4allv1alpha1.OperatorStatus{}
		rm.Status.Operator = operator
	}
	noted := notedEntry(rm)
	if !equality.Semantic.DeepEqual(noted, &spec) {
		forgetWayBack(rm)
		operator.Entry = entryJSON(&spec)
	}
}

// notedEntry is status.operator.entry, nil when there is none that can be read.
func notedEntry(rm *k4allv1alpha1.ReleaseManifest) *k4allv1alpha1.ComponentSpec {
	if rm.Status.Operator == nil {
		return nil
	}
	return operatorEntry(rm.Status.Operator.Entry)
}

// asksForAnotherOperator tells whether the release asks for neither the version
// that went back nor the one that runs: that one is applied, and no try of the
// one that went back is ahead. false when it cannot be told.
func asksForAnotherOperator(rm *k4allv1alpha1.ReleaseManifest) bool {
	back, old := wentBack(rm), notedEntry(rm)
	if back == nil || old == nil {
		return false
	}
	asked, now := operatorEntry(back.Asked), rm.Spec.Components[operatorComponent]
	return asked != nil && !equality.Semantic.DeepEqual(&now, old) && !equality.Semantic.DeepEqual(&now, asked)
}

func operatorEntry(noted *apiextensionsv1.JSON) *k4allv1alpha1.ComponentSpec {
	if noted == nil {
		return nil
	}
	entry := &k4allv1alpha1.ComponentSpec{}
	if err := json.Unmarshal(noted.Raw, entry); err != nil || entry.Version == "" {
		return nil
	}
	return entry
}

func entryJSON(entry *k4allv1alpha1.ComponentSpec) *apiextensionsv1.JSON {
	if entry == nil {
		return nil
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return nil
	}
	return &apiextensionsv1.JSON{Raw: raw}
}

// forgetWayBack takes back what a way back says.
func forgetWayBack(rm *k4allv1alpha1.ReleaseManifest) {
	if rm.Status.Operator != nil {
		rm.Status.Operator.WentBack = nil
	}
	meta.RemoveStatusCondition(&rm.Status.Conditions, k4allv1alpha1.ConditionOperatorWentBack)
}

// ownTemplate reads the ReplicaSet of the operator's own pod and the
// Deployment that made it.
func (r *ReleaseReconciler) ownTemplate(ctx context.Context) (*appsv1.ReplicaSet, *appsv1.Deployment, error) {
	pod, replicaSet, deployment := &corev1.Pod{}, &appsv1.ReplicaSet{}, &appsv1.Deployment{}
	if err := r.reader().Get(ctx, r.Self, pod); err != nil {
		return nil, nil, fmt.Errorf("read the operator's own pod: %w", err)
	}
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != "ReplicaSet" {
		return nil, nil, fmt.Errorf("the operator's own pod %s is of no ReplicaSet", pod.Name)
	}
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: owner.Name}, replicaSet); err != nil {
		return nil, nil, fmt.Errorf("read the operator's ReplicaSet: %w", err)
	}
	if owner = metav1.GetControllerOf(replicaSet); owner == nil || owner.Kind != "Deployment" {
		return nil, nil, fmt.Errorf("the operator's ReplicaSet %s is of no Deployment", replicaSet.Name)
	}
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: owner.Name}, deployment); err != nil {
		return nil, nil, fmt.Errorf("read the operator's Deployment: %w", err)
	}
	return replicaSet, deployment, nil
}

// sameTemplate compares two pod templates as the Deployment controller does:
// without the label that it adds to a ReplicaSet's.
func sameTemplate(a, b corev1.PodTemplateSpec) bool {
	x, y := a.DeepCopy(), b.DeepCopy()
	delete(x.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
	delete(y.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
	return equality.Semantic.DeepEqual(x, y)
}

// deadlineExceeded tells whether the Deployment controller gave up the rollout
// of the Deployment's template of now.
func deadlineExceeded(d *appsv1.Deployment) bool {
	return d.Status.ObservedGeneration >= d.Generation && slices.ContainsFunc(d.Status.Conditions, func(c appsv1.DeploymentCondition) bool {
		return c.Type == appsv1.DeploymentProgressing && c.Status == corev1.ConditionFalse && c.Reason == "ProgressDeadlineExceeded"
	})
}

// applyTemplate applies the Deployment as this operator last applied it, with
// template in place of its pod template: a server-side apply, so that the next
// version can still take away a field that comes back here.
func (r *ReleaseReconciler) applyTemplate(ctx context.Context, template corev1.PodTemplateSpec, d *appsv1.Deployment) error {
	desired, err := appsv1ac.ExtractDeployment(d, engine.FieldManager)
	if err != nil {
		return fmt.Errorf("read what k4all-operator applied: %w", err)
	}
	raw, err := json.Marshal(template)
	if err != nil {
		return err
	}
	old := &corev1ac.PodTemplateSpecApplyConfiguration{}
	if err := json.Unmarshal(raw, old); err != nil {
		return err
	}
	if old.ObjectMetaApplyConfiguration != nil {
		delete(old.Labels, appsv1.DefaultDeploymentUniqueLabelKey)
	}
	if desired.Spec == nil {
		desired.Spec = appsv1ac.DeploymentSpec()
	}
	desired.Spec.Template = old
	// Conditional on the Deployment as it was read.
	desired.WithResourceVersion(d.ResourceVersion)
	return r.Apply(ctx, desired, client.FieldOwner(engine.FieldManager), client.ForceOwnership)
}

// putEntry replaces the operator's entry in the ReleaseManifest, and nothing
// else, as k4all-upgrade's first step does. An entry of another version than
// from is left: the API server then answers Invalid.
func (r ownUpdate) putEntry(ctx context.Context, from string, entry k4allv1alpha1.ComponentSpec) error {
	rm := r.rm
	const path = "/spec/components/" + operatorComponent
	patch, err := json.Marshal([]map[string]any{
		{"op": "test", "path": path + "/version", "value": from},
		{"op": "replace", "path": path, "value": entry},
	})
	if err != nil {
		return err
	}
	changed := &k4allv1alpha1.ReleaseManifest{ObjectMeta: metav1.ObjectMeta{Name: rm.Name}}
	if err := r.Patch(ctx, changed, client.RawPatch(types.JSONPatchType, patch), client.FieldOwner(releaseFieldManager)); err != nil {
		return err
	}
	rm.Spec.Components[operatorComponent] = entry
	rm.Generation, rm.ResourceVersion = changed.Generation, changed.ResourceVersion
	return nil
}

// askNewPod is what the new operator's pod answers to its readiness probe, ""
// when there is none that runs, or none that answers.
func (r *ReleaseReconciler) askNewPod(ctx context.Context, own *appsv1.ReplicaSet, d *appsv1.Deployment) string {
	pods := &corev1.PodList{}
	if d.Spec.Selector == nil || r.reader().List(ctx, pods, client.InNamespace(d.Namespace),
		client.MatchingLabels(d.Spec.Selector.MatchLabels)) != nil {
		return ""
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if owner := metav1.GetControllerOf(pod); pod.DeletionTimestamp != nil || pod.Status.PodIP == "" ||
			owner == nil || owner.Name == own.Name {
			continue
		}
		for _, c := range pod.Spec.Containers {
			if c.ReadinessProbe == nil || c.ReadinessProbe.HTTPGet == nil {
				continue
			}
			ask := r.AskPod
			if ask == nil {
				ask = askPod
			}
			probe := c.ReadinessProbe.HTTPGet
			if says := ask(ctx, "http://"+hostPort(pod.Status.PodIP, probe.Port.IntValue())+probe.Path); says != "" {
				return says
			}
		}
	}
	return ""
}

func hostPort(ip string, port int) string {
	if strings.Contains(ip, ":") {
		ip = "[" + ip + "]"
	}
	return ip + ":" + strconv.Itoa(port)
}

// askPod is the answer at url when it is not a good one, on one line.
func askPod(ctx context.Context, url string) string {
	ctx, cancel := context.WithTimeout(ctx, askPodWait)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return ""
	}
	// No proxy: a pod of this cluster.
	resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, askPodLimit))
	if err != nil || resp.StatusCode < http.StatusBadRequest {
		return ""
	}
	return strings.Join(strings.Fields(string(body)), " ")
}
