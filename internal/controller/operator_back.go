package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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
	"github.com/gpillon/k4all-operator/internal/engine"
	"github.com/gpillon/k4all-operator/internal/version"
)

// The way back of the operator's own update (k4all ADR-0029).
//
// The operator updates itself as any component: it applies the manifest that
// its entry of the ReleaseManifest names. Its Deployment is a rolling update
// of one replica, so the old pod stays, and leads, until the new one is Ready
// (internal/canlead). When the new one is not Ready at the Deployment's
// deadline, the old operator goes back:
//
//  1. it notes that it does, in status.operator.wentBack;
//  2. it applies the pod template of its own ReplicaSet;
//  3. it puts its old entry back into the ReleaseManifest.
//
// An operator that stops in between goes on from the note. The CRDs and the
// rights of the newer version stay: the new operator never led, and to take a
// field away from a CRD deletes what is stored in it.
//
// The version that failed is not applied again while the entry that asks for
// it is the same: whoever writes that entry again (a sync of k4all-upgrade
// that goes on after an interruption, a GitOps tool) gets a Failed component
// that says why, and no second try. Another entry is applied as always, and so
// is the same one after a person said so (RetryOperatorAnnotation).
//
// Once the new operator leads there is no way back: nobody is left to do it.

// operatorComponent is the operator's own entry in the ReleaseManifest.
const operatorComponent = "k4all-operator"

// RetryOperatorAnnotation on the ReleaseManifest allows one more try of the
// version of k4all-operator that did not get Ready: its value is that version,
// so a stale annotation allows nothing else. The operator removes it when it
// uses it.
const RetryOperatorAnnotation = "k4all.magesgate.com/retry-operator"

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
	// asks again for the version that failed.
	operatorRefusedPrefix = "not applied again: "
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
// over yet goes on here, and an entry that asks again for the version that
// failed is not applied. st is then what the component is.
func (r ownUpdate) stays(
	ctx context.Context, spec k4allv1alpha1.ComponentSpec, hash string, st *k4allv1alpha1.ComponentStatus,
) bool {
	rm, log := r.rm, r.log
	if rm.Status.Operator == nil || rm.Status.Operator.WentBack == nil {
		return false
	}
	back := rm.Status.Operator.WentBack
	if r.Version != "" && version.Same(r.Version, back.Version) {
		// The new operator leads: it got Ready while the old one gave it up,
		// or a person applied its install.yaml.
		log.Info("this operator is the version that an older one gave up: there is no way back any more", "version", r.Version)
		forgetWayBack(rm)
		return false
	}
	if back.DoneAt == nil {
		return r.finish(ctx, hash, st)
	}
	if hash != back.Hash {
		// The old entry again, after another writer had asked once more for
		// the version that failed: that is what runs.
		if strings.HasPrefix(st.Message, operatorRefusedPrefix) && r.isOldEntry(spec) {
			*st = r.asBefore(back.Message)
		}
		return false
	}
	if asked := rm.Annotations[RetryOperatorAnnotation]; asked != "" && version.Same(asked, back.Version) {
		if err := removeAnnotations(ctx, r.Client, rm.DeepCopy(), []string{RetryOperatorAnnotation}); err != nil {
			log.Error(err, "the annotation that allows another try cannot be removed: no try yet")
		} else {
			log.Info("a person allows another try of the operator's version that did not get Ready", "version", back.Version)
			delete(rm.Annotations, RetryOperatorAnnotation)
			forgetWayBack(rm)
			return false
		}
	}
	refused := r.asBefore(operatorRefusedPrefix + back.Message)
	refused.State = k4allv1alpha1.ComponentStateFailed
	if st.State == refused.State {
		refused.LastTransitionTime = st.LastTransitionTime
	}
	*st = refused
	return true
}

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
	message := fmt.Sprintf("k4all-operator %s did not get Ready, and the version before it (%s), which still leads, is back: %s. "+
		"%s is not tried again by itself; a newer version is. To try it again, once the cause is gone: "+
		"kubectl annotate releasemanifest %s %s=%s, and then ask for the release again (k4all-upgrade resume)",
		spec.Version, runs, why, spec.Version, rm.Name, RetryOperatorAnnotation, spec.Version)
	rm.Status.Operator = &k4allv1alpha1.OperatorStatus{Entry: entryJSON(old), WentBack: &k4allv1alpha1.OperatorWentBack{
		Version: spec.Version, Hash: hash, At: metav1.Now(), Message: message}}
	meta.SetStatusCondition(&rm.Status.Conditions, metav1.Condition{
		Type: k4allv1alpha1.ConditionOperatorWentBack, Status: metav1.ConditionTrue, ObservedGeneration: rm.Generation,
		Reason: operatorNotReadyReason, Message: message})
	log.Info("the operator's new version did not get Ready: going back", "version", spec.Version, "to", runs, "why", why)
	// Before anything is changed: whoever goes on must know that it does.
	if err := r.patchStatus(ctx, rm); err != nil {
		log.Error(err, "the way back cannot be noted: nothing is changed yet")
		forgetWayBack(rm)
		return false
	}
	r.event(rm, corev1.EventTypeWarning, k4allv1alpha1.ConditionOperatorWentBack, operatorWentBackAction, operatorComponent, message)
	r.finish(ctx, hash, st)
	return true
}

// finish puts the operator's pod template back, and then its entry, where they
// are not back yet. st is then what the component is. It tells whether that is
// all: an entry that somebody wrote meanwhile is still to be applied.
func (r ownUpdate) finish(ctx context.Context, hash string, st *k4allv1alpha1.ComponentStatus) bool {
	rm, log, operator := r.rm, r.log, r.rm.Status.Operator
	unfinished := func(what string, err error) bool {
		log.Error(err, "the way back of the operator is not over", "step", what)
		if st.State != k4allv1alpha1.ComponentStateFailed {
			st.State, st.LastTransitionTime = k4allv1alpha1.ComponentStateFailed, metav1.Now()
		}
		st.Message = fmt.Sprintf("%s; going back is not over, %s: %v", operator.WentBack.Message, what, err)
		return true
	}
	own, deployment, err := r.ownTemplate(ctx)
	if err != nil {
		return unfinished("reading the operator's Deployment", err)
	}
	if !sameTemplate(own.Spec.Template, deployment.Spec.Template) {
		if err := r.applyTemplate(ctx, own.Spec.Template, deployment); err != nil {
			return unfinished("applying the pod template of before", err)
		}
		log.Info("the operator's pod template of before is back", "replicaset", own.Name)
	}
	asksForFailed := hash == operator.WentBack.Hash
	if old := notedEntry(rm); asksForFailed && old != nil {
		switch err := r.putEntryBack(ctx, *old); {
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
	operator.WentBack.DoneAt = ptr.To(metav1.Now())
	*st = r.asBefore(operator.WentBack.Message)
	if asksForFailed {
		st.State, st.Message = k4allv1alpha1.ComponentStateFailed, operatorRefusedPrefix+st.Message
		return true
	}
	return r.isOldEntry(rm.Spec.Components[operatorComponent])
}

// asBefore is the status of the operator's component at the version
// that runs: Installed from the old entry. So nothing applies its manifest
// again, which would bring the old CRDs back.
func (r ownUpdate) asBefore(message string) k4allv1alpha1.ComponentStatus {
	st := k4allv1alpha1.ComponentStatus{
		State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: r.Version, Message: message, LastTransitionTime: metav1.Now()}
	if old := notedEntry(r.rm); old != nil {
		st.InstalledVersion, st.AppliedHash = old.Version, r.hash(*old)
	}
	return st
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
	if operator.WentBack != nil && (noted == nil || !version.Same(noted.Version, spec.Version)) {
		forgetWayBack(rm)
	}
	if !equality.Semantic.DeepEqual(noted, &spec) {
		operator.Entry = entryJSON(&spec)
	}
}

// notedEntry is status.operator.entry, nil when there is none that can be read.
func notedEntry(rm *k4allv1alpha1.ReleaseManifest) *k4allv1alpha1.ComponentSpec {
	if rm.Status.Operator == nil || rm.Status.Operator.Entry == nil {
		return nil
	}
	entry := &k4allv1alpha1.ComponentSpec{}
	if err := json.Unmarshal(rm.Status.Operator.Entry.Raw, entry); err != nil || entry.Version == "" {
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

// putEntryBack replaces the operator's entry in the ReleaseManifest, and
// nothing else, as k4all-upgrade's first step does. An entry of another version
// than the one that failed is left: the API server then answers Invalid.
func (r ownUpdate) putEntryBack(ctx context.Context, entry k4allv1alpha1.ComponentSpec) error {
	rm := r.rm
	const path = "/spec/components/" + operatorComponent
	patch, err := json.Marshal([]map[string]any{
		{"op": "test", "path": path + "/version", "value": rm.Status.Operator.WentBack.Version},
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
