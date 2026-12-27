package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/event"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// veleroReadyPollInterval is how soon a reconcile comes back while Velero
// comes up (veleroComingUp): nothing watches its Deployment, DaemonSet or
// storage locations, so VeleroReady would otherwise lag behind them until
// the periodic resync.
const veleroReadyPollInterval = 30 * time.Second

// veleroLocationsPollInterval is how often, between reconciles, the
// operator lists Velero's storage locations while VeleroReady waits on them
// (veleroWaitsOnLocations): nothing watches them, since Velero's CRDs may
// be absent and come and go with its chart, and a location Cellar added,
// or one that turned Available or not, would otherwise show at the resync
// only. Each tick is one List of BackupStorageLocations; a reconcile
// follows only when they changed (pollVeleroLocations).
const veleroLocationsPollInterval = time.Minute

// veleroLocationsSeen are the storage locations VeleroReady was last
// computed from, while it waits on them: Velero's namespace, and their
// veleroLocationsKey.
type veleroLocationsSeen struct {
	namespace string
	key       string
}

// veleroWaitsOnLocations tells whether VeleroReady's reason waits on the
// storage locations: none yet, none Available, some not Available. Those
// may last for good (a location left broken), so they are followed by the
// locations poll, not by a reconcile every 30s.
func veleroWaitsOnLocations(reason string) bool {
	switch reason {
	case k4allv1alpha1.ReasonVeleroNoStorageLocation, k4allv1alpha1.ReasonVeleroStorageLocationsUnavailable,
		k4allv1alpha1.ReasonVeleroSomeStorageLocationsUnavailable:
		return true
	}
	return false
}

// veleroLocationsKey is what of the storage locations decides VeleroReady's
// reason and counts: each one's name, phase, and whether it is the
// default. Not Velero's message on one, which may change at each
// validation (an S3 error's request ID): the resync brings that.
func veleroLocationsKey(locations []unstructured.Unstructured) string {
	lines := make([]string, 0, len(locations))
	for i := range locations {
		phase, _, _ := unstructured.NestedString(locations[i].Object, "status", "phase")
		isDefault, _, _ := unstructured.NestedBool(locations[i].Object, "spec", "default")
		lines = append(lines, fmt.Sprintf("%s %s %t", locations[i].GetName(), phase, isDefault))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// pollVeleroLocations lists Velero's storage locations every interval
// while VeleroReady waits on them, and starts a reconcile (veleroPoll) when
// they changed since it was computed. It runs while the operator leads,
// until ctx ends.
func (r *ReleaseReconciler) pollVeleroLocations(ctx context.Context, every time.Duration) error {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		if !r.veleroLocationsMoved(ctx) {
			continue
		}
		select {
		case r.veleroPoll <- event.GenericEvent{Object: &k4allv1alpha1.ReleaseManifest{}}:
		default: // a reconcile is asked already
		}
	}
}

// veleroLocationsMoved tells whether Velero's storage locations differ from
// those VeleroReady was computed from, while it waits on them: one List.
// Not while it does not wait on them, nor when the List fails (logged).
func (r *ReleaseReconciler) veleroLocationsMoved(ctx context.Context) bool {
	seen := r.veleroLocations.Load()
	if seen == nil {
		return false
	}
	locations, err := hooks.ReadVeleroLocations(ctx, r.Client, seen.namespace)
	if err != nil {
		r.Log.Error(err, "cannot read Velero's storage locations: VeleroReady waits for the next reconcile")
		return false
	}
	return veleroLocationsKey(locations) != seen.key
}

// veleroComingUp tells whether conditions have VeleroReady not True for a
// reason the cluster moves past on its own: Velero installing, its server
// or node agents starting, a failed check. Not while it waits on a person
// (no storage location, none Available: their poll follows them; velero
// not managed), nor while its install failed or its uninstall is refused,
// queued or failed: the reconcile comes back for those already
// (failedRetry with its growing wait, uninstallRefusedPollInterval).
func veleroComingUp(conditions []metav1.Condition) bool {
	cond := meta.FindStatusCondition(conditions, k4allv1alpha1.ConditionVeleroReady)
	if cond == nil || cond.Status == metav1.ConditionTrue {
		return false
	}
	switch cond.Reason {
	case k4allv1alpha1.ReasonVeleroNotInRelease, k4allv1alpha1.ReasonVeleroNotManaged,
		k4allv1alpha1.ReasonVeleroInstallFailed, k4allv1alpha1.ReasonVeleroNoStorageLocation,
		k4allv1alpha1.ReasonVeleroStorageLocationsUnavailable, k4allv1alpha1.ReasonVeleroUninstallRefused,
		k4allv1alpha1.ReasonVeleroUninstalling:
		return false
	}
	return true
}

// veleroInstallStarts writes VeleroReady VeleroInstalling on the
// ClusterConfig before the reconciler applies velero while it is not
// installed (its first install, or again after a failure); name is the
// component about to be applied, in state until then, for any other
// nothing happens. The status is otherwise written at the end of the
// reconcile, once Helm is done (seconds, or minutes while the chart's
// upgradeCRDs Job pulls its image): a Velero turned on had no VeleroReady
// until then. An upgrade of an installed velero keeps the condition as it
// is.
func (r *ReleaseReconciler) veleroInstallStarts(
	ctx context.Context, config *k4allv1alpha1.ClusterConfig, name string, state k4allv1alpha1.ComponentState,
) {
	if name != hooks.VeleroComponent || state == k4allv1alpha1.ComponentStateInstalled ||
		!engine.FeatureEnabled(engine.FeatureVelero, config.Spec) {
		return
	}
	meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
		Type:               k4allv1alpha1.ConditionVeleroReady,
		Status:             metav1.ConditionFalse,
		Reason:             k4allv1alpha1.ReasonVeleroInstalling,
		Message:            fmt.Sprintf("%s is %s", hooks.VeleroComponent, k4allv1alpha1.ComponentStateInstalling),
		ObservedGeneration: config.Generation,
	})
	r.patchClusterConfigStatus(ctx, config)
}

// veleroUninstallStarts writes VeleroReady VeleroUninstalling on the
// ClusterConfig before the reconciler uninstalls velero, as
// veleroInstallStarts does for an install: every other component is applied
// again before the status is written, and it said Ready of a Velero that was
// gone for about 30 seconds. The end of the reconcile removes the condition,
// or says why the uninstall failed.
func (r *ReleaseReconciler) veleroUninstallStarts(ctx context.Context, config *k4allv1alpha1.ClusterConfig, name string) {
	if name != hooks.VeleroComponent || meta.FindStatusCondition(config.Status.Conditions, k4allv1alpha1.ConditionVeleroReady) == nil {
		return
	}
	meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
		Type:               k4allv1alpha1.ConditionVeleroReady,
		Status:             metav1.ConditionFalse,
		Reason:             k4allv1alpha1.ReasonVeleroUninstalling,
		Message:            fmt.Sprintf("%s is being uninstalled", hooks.VeleroComponent),
		ObservedGeneration: config.Generation,
	})
	r.patchClusterConfigStatus(ctx, config)
}

// veleroReadyCondition is the VeleroReady condition of the ClusterConfig:
// the Velero of features.velero. false: Velero is off and not installed,
// and the ClusterConfig has no VeleroReady.
//
// The reason is the first of: velero's uninstall refused (UninstallRefused,
// with the refusal: Velero still runs, whatever the feature says), Velero
// off and its uninstall queued or failed (VeleroUninstalling); then, with
// Velero on: no velero in the release (NotInRelease), velero with
// management Unmanaged or Removed (NotManaged), its install or upgrade
// failed (InstallFailed), velero not installed (VeleroInstalling), the
// server Deployment not available (ServerUnavailable), the node agent on
// fewer nodes than it should be (NodeAgentsNotReady, only when wanted), no
// BackupStorageLocation (NoStorageLocation: add one in Cellar), none Available
// (StorageLocationsUnavailable); True with some locations not Available
// (SomeStorageLocationsUnavailable) or all Available (Ready). The message
// says what is missing first, then the server, the node agents and the
// locations, with Velero's own message for each location not Available.
//
// While the reason waits on the storage locations (veleroWaitsOnLocations),
// it records them for the locations poll (veleroLocations); otherwise it
// clears the record.
func (r *ReleaseReconciler) veleroReadyCondition(
	ctx context.Context, config *k4allv1alpha1.ClusterConfig, rm *k4allv1alpha1.ReleaseManifest,
) (metav1.Condition, bool) {
	r.veleroLocations.Store(nil)
	var seen *veleroLocationsSeen // once the locations are read
	cond := metav1.Condition{Type: k4allv1alpha1.ConditionVeleroReady, ObservedGeneration: config.Generation}
	set := func(status metav1.ConditionStatus, reason, message string) (metav1.Condition, bool) {
		cond.Status, cond.Reason, cond.Message = status, reason, message
		if seen != nil && veleroWaitsOnLocations(reason) {
			r.veleroLocations.Store(seen)
		}
		return cond, true
	}
	st := rm.Status.Components[hooks.VeleroComponent]
	switch on := engine.FeatureEnabled(engine.FeatureVelero, config.Spec); {
	case strings.HasPrefix(st.Message, uninstallRefusedPrefix):
		return set(metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroUninstallRefused,
			fmt.Sprintf("%s stays installed: %s", hooks.VeleroComponent, st.Message))
	case !on && (uninstallUnfinished(st) || strings.HasPrefix(st.Message, uninstallQueuedPrefix)):
		return set(metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroUninstalling,
			fmt.Sprintf("%s is being uninstalled: %s", hooks.VeleroComponent, st.Message))
	case !on:
		return metav1.Condition{}, false
	}

	spec, inRelease := rm.Spec.Components[hooks.VeleroComponent]
	if !inRelease {
		return set(metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroNotInRelease, fmt.Sprintf(
			"ReleaseManifest %s has no %s component: this k4all release does not ship Velero", rm.Name, hooks.VeleroComponent))
	}
	about := fmt.Sprintf("%s is %s", hooks.VeleroComponent, orPending(st.State))
	if st.Message != "" {
		about += ": " + st.Message
	}
	switch {
	case spec.Management == k4allv1alpha1.ComponentManagementUnmanaged ||
		spec.Management == k4allv1alpha1.ComponentManagementRemoved:
		return set(metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroNotManaged, fmt.Sprintf(
			"ReleaseManifest %s has %s with management %s: k4all-operator neither installs nor checks it (%s)",
			rm.Name, hooks.VeleroComponent, spec.Management, about))
	case st.State == k4allv1alpha1.ComponentStateFailed:
		return set(metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroInstallFailed, about)
	case st.State != k4allv1alpha1.ComponentStateInstalled:
		return set(metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroInstalling, about)
	}
	ns := hooks.VeleroNamespace(spec.Namespace)
	state, err := hooks.ReadVelero(ctx, r.Client, ns)
	if err != nil {
		return set(metav1.ConditionUnknown, k4allv1alpha1.ReasonVeleroCheckFailed, err.Error())
	}

	server, serverUp := veleroServer(state)
	parts := []string{server}
	agentsUp := true
	if config.Spec.Features.Velero.NodeAgentWanted() {
		var agents string
		agents, agentsUp = veleroNodeAgents(state)
		parts = append(parts, agents)
	}
	seen = &veleroLocationsSeen{namespace: ns, key: veleroLocationsKey(state.StorageLocations)}
	total := len(state.StorageLocations)
	locations, available := veleroLocations(state)
	if total > 0 {
		parts = append(parts, locations)
	}
	details := sentence(strings.Join(parts, "; "))

	switch {
	case !serverUp:
		return set(metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroServerUnavailable, details)
	case !agentsUp:
		return set(metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroNodeAgentsNotReady, details)
	case total == 0:
		return set(metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroNoStorageLocation,
			"No storage location yet: add one in Cellar. "+details)
	case available == 0:
		return set(metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroStorageLocationsUnavailable,
			"No storage location is Available: check their bucket and credentials in Cellar. "+details)
	case available < total:
		return set(metav1.ConditionTrue, k4allv1alpha1.ReasonVeleroSomeStorageLocationsUnavailable, details)
	}
	return set(metav1.ConditionTrue, k4allv1alpha1.ReasonVeleroReady, details)
}

// sentence is s with its first letter in capitals.
func sentence(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// veleroLocationMessage is how much of Velero's message on a storage
// location the condition keeps: an S3 error can run to pages.
const veleroLocationMessage = 300

// veleroServer says how the server Deployment is, and whether it is
// available (its Available condition True).
func veleroServer(state hooks.VeleroState) (string, bool) {
	about := fmt.Sprintf("server (Deployment %s/%s)", state.Namespace, hooks.VeleroServerDeployment)
	if state.Server == nil {
		return "no " + about, false
	}
	available, message := deploymentAvailable(state.Server)
	if available {
		return "server available", true
	}
	return joinNonEmpty(about+" not available", clause(message)), false
}

// clause is a message of another controller as a part of the condition's
// message, whose parts are joined by "; ": without its final full stop
// (the Deployment controller's "Deployment does not have minimum
// availability." would read "availability.; node agents ...").
func clause(message string) string {
	return strings.TrimSuffix(strings.TrimSpace(message), ".")
}

// deploymentAvailable is the Available condition of a Deployment: whether it
// is True, and its message.
func deploymentAvailable(d *unstructured.Unstructured) (bool, string) {
	conditions, _, _ := unstructured.NestedSlice(d.Object, "status", "conditions")
	for _, c := range conditions {
		m, _ := c.(map[string]interface{})
		if m["type"] != "Available" {
			continue
		}
		message, _ := m["message"].(string)
		return m["status"] == string(metav1.ConditionTrue), message
	}
	return false, "no Available condition yet"
}

// veleroNodeAgents says on how many of its nodes the node agent is ready,
// and whether it is on all of them (and on one at least).
func veleroNodeAgents(state hooks.VeleroState) (string, bool) {
	if state.NodeAgent == nil {
		return fmt.Sprintf("no node agent (DaemonSet %s/%s)", state.Namespace, hooks.VeleroNodeAgentDaemonSet), false
	}
	desired, _, _ := unstructured.NestedInt64(state.NodeAgent.Object, "status", "desiredNumberScheduled")
	ready, _, _ := unstructured.NestedInt64(state.NodeAgent.Object, "status", "numberReady")
	return fmt.Sprintf("node agents ready on %d of %d nodes", ready, desired), desired > 0 && ready >= desired
}

// veleroLocations says how many storage locations are Available, and why
// each other one is not (Velero's message), by name; and the count
// Available. It says so when none is the default, which a backup that
// names none needs.
func veleroLocations(state hooks.VeleroState) (string, int) {
	total := len(state.StorageLocations)
	if total == 0 {
		return "no storage location", 0
	}
	available := 0
	hasDefault := false
	var problems []string
	locations := append([]unstructured.Unstructured(nil), state.StorageLocations...)
	sort.Slice(locations, func(i, j int) bool { return locations[i].GetName() < locations[j].GetName() })
	for i := range locations {
		bsl := &locations[i]
		if isDefault, _, _ := unstructured.NestedBool(bsl.Object, "spec", "default"); isDefault {
			hasDefault = true
		}
		phase, _, _ := unstructured.NestedString(bsl.Object, "status", "phase")
		if phase == "Available" {
			available++
			continue
		}
		message, _, _ := unstructured.NestedString(bsl.Object, "status", "message")
		message = clause(message)
		if r := []rune(message); len(r) > veleroLocationMessage {
			message = string(r[:veleroLocationMessage]) + "…"
		}
		if phase == "" {
			phase = "not validated yet"
		}
		problems = append(problems, joinNonEmpty(bsl.GetName()+": "+phase, message))
	}
	out := fmt.Sprintf("storage locations Available: %d of %d", available, total)
	if len(problems) > 0 {
		out += " (" + strings.Join(problems, "; ") + ")"
	}
	if !hasDefault {
		out += "; none is the default: a backup must name its location"
	}
	return out, available
}
