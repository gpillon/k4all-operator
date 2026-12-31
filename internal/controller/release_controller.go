/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	goerrors "errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/egress"
	"github.com/gpillon/k4all-operator/internal/engine"
	"github.com/gpillon/k4all-operator/internal/migrations"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// ReleaseReconciler watches ReleaseManifest and ClusterConfig CRs
// and reconciles the cluster to match the desired state.
type ReleaseReconciler struct {
	client.Client
	Scheme     *runtime.Scheme
	RestConfig *rest.Config
	ToolsImage string
	Log        logr.Logger
	// APIReader reads the ClusterConfig past the cache before its status is
	// written; the Client when nil.
	APIReader client.Reader
	// Recorder writes the ReleaseManifest's Events (events.k8s.io/v1); none
	// when nil.
	Recorder events.EventRecorder
	// Runner runs the scripts that take Multus's CNI configuration off the
	// nodes (multus_removal.go). Without one Multus is not removed.
	Runner *NodeRunner
	// Self is the operator's own pod, and Version the release this binary is
	// of ("" when it is of none): the update of the operator itself goes back
	// to them (operator_back.go).
	Self    types.NamespacedName
	Version string
	// AskPod gets what a pod answers at an address; an HTTP request when nil.
	AskPod func(ctx context.Context, url string) string

	engine  *engine.Engine
	hookReg *hooks.Registry
	// swept are the Removed components whose hook's SweepRemoved has run
	// since the operator started (sweepRemoved).
	swept map[string]bool
	// tries are the last tries of the Failed components (retryNotDue).
	tries map[string]failedTry
	// texts is when the text of a failure last changed (keepFailureTexts).
	texts map[string]time.Time
	// announced are the last tries (inputs and version) of the components
	// that are Failed or Pending: another try of the same is not written as
	// work of its own (passStatus.starts).
	announced map[string]string
	// late are the components of the release whose rollout went late since
	// the operator started, and has not ended (rolloutLate).
	late map[string]bool
	// imagesSpent is how long the nodes loaded images for the release
	// (imagesFirst), and imagesLook the time between two looks at them
	// (engine.ImageLoader.Every).
	imagesSpent imagesTime
	imagesLook  time.Duration
	// imageLoadsRemoved: no pod that loads images is left (removeImageLoads).
	imageLoadsRemoved bool
	// leftoversAsked is when leftovers last looked, by component.
	leftoversAsked map[string]time.Time
	// veleroLocations are the storage locations VeleroReady was last
	// computed from while it waits on them; nil when it does not.
	veleroLocations atomic.Pointer[veleroLocationsSeen]
	// veleroPoll asks for a reconcile when they changed
	// (pollVeleroLocations).
	veleroPoll chan event.GenericEvent
}

// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=releasemanifests,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=releasemanifests/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=releasemanifests/finalizers,verbs=update
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=clusterconfigs,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=clusterconfigs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=nodeconfigs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=nodeconfigs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create
// +kubebuilder:rbac:groups="",resources=configmaps;secrets;serviceaccounts;services;pods,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments;daemonsets;statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=controllerrevisions,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=replicasets,verbs=get
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles;clusterrolebindings;roles;rolebindings,verbs=get;list;watch;create;update;patch;delete;bind;escalate
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=mutatingwebhookconfigurations;validatingwebhookconfigurations,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=ingresses;ingressclasses;networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses;csidrivers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

const ForceResyncAnnotation = "k4all.magesgate.com/force-resync"

// forceResyncAll is the value of ForceResyncAnnotation for every component.
const forceResyncAll = "all"

// AllowDowngradeAnnotation on the ReleaseManifest names the downgrades a
// person allows, as "component=version" entries separated by commas.
// Without one the operator never applies a version lower than the one a
// component has installed, or reports to run (k4all ADR-0010): the entry
// allows exactly that version, so a stale annotation allows nothing else.
const AllowDowngradeAnnotation = "k4all.magesgate.com/allow-downgrade"

// UpgradeInProgressAnnotation is set by the host tool k4all-upgrade on its own
// Node while an OS/Kubernetes hop is running (value "<from>-><to>"). While any
// Node carries it, components are not reconciled: no installs, no upgrades, no
// operator self-update and no re-resolution of "latest" versions.
const UpgradeInProgressAnnotation = "k4all.magesgate.com/upgrade-in-progress"

// upgradeStepInterval is how soon the next upgradePath step is applied.
const upgradeStepInterval = 10 * time.Second

// upgradePollInterval is how often a paused reconcile checks whether the hop is over.
const upgradePollInterval = 30 * time.Second

// componentsFailedReason is the Ready condition's reason while a component
// is Failed, or could not be reconciled.
const componentsFailedReason = "ComponentsFailed"

// The Ready condition's reasons while components are on their upgrade path or
// roll out, and while they are being uninstalled.
const (
	componentsUpgradingReason    = "ComponentsUpgrading"
	componentsUninstallingReason = "ComponentsUninstalling"
)

// pausedReason is the reason of the ReleaseManifest's Ready condition while
// a node upgrade pauses the reconcile.
const pausedReason = "UpgradeInProgress"

// uninstallPollInterval is how soon a reconcile comes back while an
// operator uninstalls what it created (an Uninstalling component).
const uninstallPollInterval = 15 * time.Second

// anyUninstalling tells whether a component is Uninstalling, or queued to
// be once another is gone.
func anyUninstalling(rm *k4allv1alpha1.ReleaseManifest) bool {
	for _, st := range rm.Status.Components {
		if st.State == k4allv1alpha1.ComponentStateUninstalling || strings.HasPrefix(st.Message, uninstallQueuedPrefix) {
			return true
		}
	}
	return false
}

// uninstallRefusedPollInterval is how soon a reconcile comes back while a
// component's uninstall is refused, to start it soon after the user deleted
// the last VM or DataVolume: nothing watches those. Each reconcile then lists
// every VM, VMI, DataVolume and PVC of the cluster from the API server, so a
// minute: short next to deleting VMs by hand, light on the API server.
const uninstallRefusedPollInterval = time.Minute

// anyUninstallRefused tells whether a component's uninstall is refused.
func anyUninstallRefused(rm *k4allv1alpha1.ReleaseManifest) bool {
	for _, st := range rm.Status.Components {
		// A component left as it is for the CNI waits on a person too, who
		// deletes by hand what nothing watches.
		if strings.HasPrefix(st.Message, uninstallRefusedPrefix) || strings.HasPrefix(st.Message, cniHeldPrefix) {
			return true
		}
	}
	return false
}

// resyncInterval is how soon a reconcile comes back when nothing asks for sooner.
const resyncInterval = 5 * time.Minute

// hookFailedPrefix starts the message of an installed component whose
// PostInstall or Sync failed.
const hookFailedPrefix = "installed but hook failed: "

// hookWaitingPrefix starts the message of an installed component whose
// PostInstall or Sync waits on the cluster (hooks.Waiting), not on a fault.
const hookWaitingPrefix = "waiting: "

// hookMessage is the message of an installed component whose hook returned
// err: waiting, or failed.
func hookMessage(err error) string {
	var waiting hooks.Waiting
	if goerrors.As(err, &waiting) {
		return hookWaitingPrefix + waiting.Reason
	}
	return hookFailedPrefix + err.Error()
}

// hookUnfinished tells whether an installed component's message says that
// its hook failed or waits: the hook's PostInstall runs again.
func hookUnfinished(message string) bool {
	return strings.HasPrefix(message, hookFailedPrefix) || strings.HasPrefix(message, hookWaitingPrefix)
}

func (r *ReleaseReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := r.Log.WithValues("releasemanifest", req.Name)
	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := r.Get(ctx, req.NamespacedName, rm); err != nil {
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	config, err := r.getClusterConfig(ctx)
	if err != nil {
		log.Error(err, "failed to get ClusterConfig")
		engine.SetReadyCondition(rm, metav1.ConditionFalse, "ClusterConfigNotFound", err.Error())
		_ = r.patchStatus(ctx, rm)
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	// What the cluster was installed with, noted before anything can stop
	// the reconcile: an edit of features.ovsBridge is a change from here on.
	bridge, err := r.noteOVSBridge(ctx, log, config)
	if err != nil {
		log.Error(err, "cannot tell whether the cluster has the OVS bridge")
		engine.SetReadyCondition(rm, metav1.ConditionFalse, "OVSBridgeUnknown", err.Error())
		_ = r.patchStatus(ctx, rm)
		return ctrl.Result{}, err
	}

	upgrading, err := r.nodesUpgrading(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	if upgrading != "" {
		log.Info("component reconcile paused", "upgrading", upgrading)
		r.removeImageLoads(ctx, log)
		engine.SetReadyCondition(rm, metav1.ConditionFalse, pausedReason,
			"node upgrade in progress: "+upgrading)
		if err := r.patchStatus(ctx, rm); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: upgradePollInterval}, nil
	}
	// The time limit of a rollout does not run while nobody looks.
	restartRolloutsAfterPause(rm, time.Now())

	if r.engine == nil {
		r.engine = engine.New(r.Client, r.RestConfig, r.Log.WithName("engine"), r.ToolsImage,
			engine.Through(hooks.DownloadSource(r.Client)))
	}
	if r.hookReg == nil {
		r.hookReg = hooks.NewRegistry(r.Client, r.Log, hooks.WithRestConfig(r.RestConfig),
			hooks.WithEventRecorder(r.Recorder), hooks.WithToolsImage(r.ToolsImage), hooks.WithAPIReader(r.APIReader))
		r.registerMultusHooks()
	}

	// The release may need the ClusterConfig in a new shape before its
	// components are applied from it.
	env := migrations.Env{Client: r.Client, RestConfig: r.RestConfig, Log: log.WithName("migrations")}
	migrated, err := migrations.RunWith(ctx, env, rm, config)
	// The ClusterConfig status before the reconcile changes it: what it
	// changes must be its own (reportUnlistedConditions).
	statusRead := config.Status.DeepCopy()
	var ahead *migrations.AheadError
	if goerrors.As(err, &ahead) {
		// An older operator after a newer one: no component until a person
		// looks. They may need what the unknown migrations did.
		log.Error(err, "component reconcile stopped")
		setMigrationsAhead(&rm.Status.Conditions, rm.Generation, err.Error())
		engine.SetReadyCondition(rm, metav1.ConditionFalse, migrationsAheadCondition, err.Error())
		if err := r.patchStatus(ctx, rm); err != nil {
			return ctrl.Result{}, err
		}
		setMigrationsAhead(&config.Status.Conditions, config.Generation, err.Error())
		r.patchClusterConfigStatus(ctx, config)
		reportUnlistedConditions(log, statusRead.Conditions, config.Status.Conditions)
		return ctrl.Result{RequeueAfter: resyncInterval}, nil
	}
	meta.RemoveStatusCondition(&rm.Status.Conditions, migrationsAheadCondition)
	meta.RemoveStatusCondition(&config.Status.Conditions, migrationsAheadCondition)
	if err != nil {
		log.Error(err, "ClusterConfig migration failed")
		engine.SetReadyCondition(rm, metav1.ConditionFalse, "MigrationFailed", err.Error())
		_ = r.patchStatus(ctx, rm)
		return ctrl.Result{}, err
	} else if migrated {
		log.Info("ClusterConfig migrated", "migrations", config.Annotations[migrations.AppliedAnnotation])
	}

	// Handle force-resync annotation.
	// Value = component name to resync, or "all" to resync everything.
	if resyncTarget, ok := rm.GetAnnotations()[ForceResyncAnnotation]; ok {
		return r.handleForceResync(ctx, log, rm, resyncTarget)
	}

	// The components of the release for the CNI the cluster runs and the
	// OVS bridge of its install, whatever the spec asks for (cni_change.go,
	// ovs_bridge_change.go).
	active, cni, err := r.activeForCluster(ctx, rm, config, bridge)
	if err != nil {
		log.Error(err, "component reconcile stopped")
		engine.SetReadyCondition(rm, metav1.ConditionFalse, "CNIUnknown", err.Error())
		_ = r.patchStatus(ctx, rm)
		return ctrl.Result{}, err
	}
	removed := engine.FilterRemovedComponents(rm.Spec.Components)

	graph := engine.NewDependencyGraph(active)
	order, err := graph.TopologicalSort()
	if err != nil {
		log.Error(err, "dependency resolution failed")
		engine.SetReadyCondition(rm, metav1.ConditionFalse, "DependencyCycle", err.Error())
		_ = r.patchStatus(ctx, rm)
		return ctrl.Result{}, err
	}

	if rm.Status.Components == nil {
		rm.Status.Components = make(map[string]k4allv1alpha1.ComponentStatus)
	}

	markUnmanagedComponents(rm)
	// From here the status is written while the components are worked on
	// (pass_status.go), and as a whole at the end.
	pass := r.beginPass(ctx, log, rm)
	// Removals first: a replacement can then take over what the removed
	// component held (traefik: the node's ports and the "nginx" IngressClass).
	removedOK := r.reconcileRemovedComponents(ctx, log, rm, removed, config.Spec, pass)
	inactiveOK := r.reconcileInactiveComponents(ctx, log, rm, active, config.Spec, cni.held, pass,
		func(name string) { r.veleroUninstallStarts(ctx, config, name) })
	held := heldFeatures(rm, active)
	activeOK, stepsLeft, hookRequeue := r.reconcileActiveComponents(ctx, log, rm, order, active, config.Spec, held, pass,
		func(name string, state k4allv1alpha1.ComponentState) { r.veleroInstallStarts(ctx, config, name, state) })
	r.removeImageLoads(ctx, log)
	dropUnreadRollouts(rm, active)
	hookRequeue = sooner(hookRequeue, r.keepFailureTexts(pass.before, rm))
	r.noteFailedTries(rm)
	maps.DeleteFunc(r.late, func(name string, _ bool) bool { _, isActive := active[name]; return !isActive })
	keepFailedSince(pass.before, rm)
	pass.over()
	ownUpdate{r, log, rm, config.Spec}.note()
	setDowngradeRefused(rm, active)
	setValuesDropRefused(rm, active)
	setReadySummary(rm, inactiveOK && activeOK && removedOK, len(active))

	if err := pass.end(ctx); err != nil {
		log.Error(err, "failed to update ReleaseManifest status")
		return ctrl.Result{}, err
	}

	// Update ClusterConfig status
	r.updateClusterConfigStatus(ctx, config, rm, cni, bridge)
	reportUnlistedConditions(log, statusRead.Conditions, config.Status.Conditions)

	requeue := resyncInterval
	if stepsLeft {
		requeue = upgradeStepInterval
	}
	if anyUninstalling(rm) {
		requeue = sooner(requeue, uninstallPollInterval)
	}
	if anyUninstallRefused(rm) || cni.secondary.refused != "" {
		requeue = sooner(requeue, uninstallRefusedPollInterval)
	}
	if rookComingUp(config.Status.Conditions) {
		requeue = sooner(requeue, rookReadyPollInterval)
	}
	if veleroComingUp(config.Status.Conditions) {
		requeue = sooner(requeue, veleroReadyPollInterval)
	}
	requeue = sooner(requeue, r.failedRetry(rm, time.Now()))
	return ctrl.Result{RequeueAfter: sooner(requeue, hookRequeue)}, nil
}

// handleForceResync resets the matching components that are Installed, or
// applied and waiting for their rollout, to Pending so the next reconcile
// reinstalls them, then removes the force-resync annotation. So it does with
// a static pod whose manifest on the node was not the operator's: nothing
// else looks at that node again.
func (r *ReleaseReconciler) handleForceResync(
	ctx context.Context, log logr.Logger, rm *k4allv1alpha1.ReleaseManifest, resyncTarget string,
) (ctrl.Result, error) {
	log.Info("force-resync annotation detected", "target", resyncTarget)

	if rm.Status.Components == nil {
		rm.Status.Components = make(map[string]k4allv1alpha1.ComponentStatus)
	}

	if resyncTarget == forceResyncAll {
		clear(r.tries)
	} else {
		delete(r.tries, resyncTarget) // a Failed one is tried at once
	}
	r.engine.ForgetDownloads()
	resetCount := 0
	for name, st := range rm.Status.Components {
		// A component whose rollout does not end is applied again too: only
		// its workloads are looked at otherwise.
		foreign := st.State == k4allv1alpha1.ComponentStateUnmanaged &&
			rm.Spec.Components[name].Type == k4allv1alpha1.ComponentTypeStaticPod
		if st.State != k4allv1alpha1.ComponentStateInstalled && !workloadsPending(st) && !foreign {
			continue
		}
		if resyncTarget != forceResyncAll && name != resyncTarget {
			continue
		}
		// One that the release does not list any more would stay Pending.
		spec, exists := rm.Spec.Components[name]
		if !exists || spec.Management == k4allv1alpha1.ComponentManagementRemoved ||
			spec.Management == k4allv1alpha1.ComponentManagementUnmanaged {
			continue
		}
		pending := k4allv1alpha1.ComponentStatus{
			State:              k4allv1alpha1.ComponentStatePending,
			Message:            "force resync requested",
			InstalledVersion:   st.InstalledVersion,
			LastTransitionTime: metav1.Now(),
		}
		// At a step that was not seen rolled out: that step again.
		if keepsRollout(spec, st) {
			pending.Rollout = st.Rollout
		} else if betweenSteps(st) {
			pending.AppliedHash = nextStepHash
		}
		rm.Status.Components[name] = pending
		resetCount++
	}

	if resetCount > 0 {
		engine.SetReadyCondition(rm, metav1.ConditionFalse, "ForceResync",
			fmt.Sprintf("force resync in progress (%d components)", resetCount))
	} else if resyncTarget != forceResyncAll {
		log.Info("force-resync target not found or not in Installed state", "target", resyncTarget)
	}

	if err := r.patchStatus(ctx, rm); err != nil {
		log.Error(err, "failed to update status during force-resync")
		return ctrl.Result{}, err
	}

	// Remove the annotation via merge-patch to avoid resourceVersion conflicts.
	patch := client.RawPatch(types.MergePatchType,
		[]byte(fmt.Sprintf(`{"metadata":{"annotations":{%q:null}}}`, ForceResyncAnnotation)))
	if err := r.Patch(ctx, rm, patch); err != nil {
		log.Error(err, "failed to remove force-resync annotation")
		return ctrl.Result{}, err
	}

	return ctrl.Result{RequeueAfter: time.Second}, nil
}

// markUnmanagedComponents records the Unmanaged state for every component
// whose lifecycle is not handled by the operator. A component already marked
// keeps its status as it is, so a reconcile that changes nothing writes
// nothing.
func markUnmanagedComponents(rm *k4allv1alpha1.ReleaseManifest) {
	const message = "lifecycle not managed by operator"
	for name, spec := range rm.Spec.Components {
		if spec.Management != k4allv1alpha1.ComponentManagementUnmanaged {
			continue
		}
		if st := rm.Status.Components[name]; st.State == k4allv1alpha1.ComponentStateUnmanaged && st.Message == message {
			continue
		}
		rm.Status.Components[name] = k4allv1alpha1.ComponentStatus{
			State:              k4allv1alpha1.ComponentStateUnmanaged,
			Message:            message,
			LastTransitionTime: metav1.Now(),
		}
	}
}

// reconcileInactiveComponents handles components disabled by feature gates or
// a CNI switch (but still Managed): if they were previously installed they are
// uninstalled first, then marked Skipped. They go as removalPlan says: the
// components of one feature gate as one, all kept while one refuses, and in
// reverse dependency order. A held component (cniDecision.held) is neither
// uninstalled nor marked Skipped: it keeps what it has, with why in its
// message. It returns false if any uninstall failed or was refused.
func (r *ReleaseReconciler) reconcileInactiveComponents(
	ctx context.Context, log logr.Logger, rm *k4allv1alpha1.ReleaseManifest,
	active map[string]k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
	held map[string]heldComponent, pass *passStatus, uninstalling func(name string),
) bool {
	inactive := make(map[string]k4allv1alpha1.ComponentSpec)
	for name, spec := range rm.Spec.Components {
		mgmt := spec.Management
		if mgmt == k4allv1alpha1.ComponentManagementUnmanaged || mgmt == k4allv1alpha1.ComponentManagementRemoved {
			continue
		}
		if hold, isHeld := held[name]; isHeld {
			rm.Status.Components[name] = heldStatus(rm.Status.Components[name], hold)
			continue
		}
		if _, isActive := active[name]; !isActive {
			inactive[name] = spec
		}
	}
	installed := make(map[string]bool, len(inactive))
	var starting []string
	for name := range inactive {
		prevStatus := rm.Status.Components[name]
		installed[name] = inCluster(prevStatus) || uninstallUnfinished(prevStatus)
		if installed[name] && !uninstallSaid(prevStatus) {
			starting = append(starting, name)
		}
	}
	pass.uninstalls(ctx, starting)
	plan := planRemoval(inactive)
	refused := r.uninstallRefusals(ctx, log, rm, plan, installed)

	allOK := true
	gone := make(map[string]bool, len(inactive))
	var readBy time.Time // for all of them (leftovers)
	for _, name := range plan.order {
		spec := inactive[name]
		prevStatus := rm.Status.Components[name]
		message := skippedMessage
		if installed[name] {
			if !uninstallStarted(prevStatus) {
				if reason, ok := refused[name]; ok {
					rm.Status.Components[name] = refusedUninstall(prevStatus, reason)
					allOK = false
					continue
				}
				if first := plan.waitsFor(name, gone); first != "" {
					rm.Status.Components[name] = queuedUninstall(prevStatus, first)
					continue
				}
			}
			if st := r.prepareUninstall(ctx, log, name, prevStatus); st != nil {
				rm.Status.Components[name] = *st
				allOK = allOK && st.State != k4allv1alpha1.ComponentStateFailed
				continue
			}
			log.Info("uninstalling component disabled by feature gate or CNI switch", "name", name)
			uninstalling(name)
			uninstallErrs := r.uninstallWithCleanup(ctx, log, name, spec, prevStatus.InstalledVersion, config)
			if len(uninstallErrs) > 0 {
				rm.Status.Components[name] = k4allv1alpha1.ComponentStatus{
					State:              k4allv1alpha1.ComponentStateFailed,
					Message:            uninstallFailedPrefix + " (feature gate disabled): " + strings.Join(uninstallErrs, "; "),
					InstalledVersion:   prevStatus.InstalledVersion,
					LastTransitionTime: metav1.Now(),
				}
				allOK = false
				continue
			}
		}
		gone[name] = true

		if prevStatus.State == k4allv1alpha1.ComponentStateSkipped && strings.HasPrefix(prevStatus.Message, skippedMessage) &&
			(prevStatus.Message == skippedMessage || time.Since(r.leftoversAsked[name]) < leftoversAgain) {
			continue
		}
		if !installed[name] {
			if readBy.IsZero() {
				readBy = time.Now().Add(manifestsReadWait)
			}
			message += r.leftovers(ctx, log, rm, name, spec, readBy)
		}
		rm.Status.Components[name] = k4allv1alpha1.ComponentStatus{
			State:              k4allv1alpha1.ComponentStateSkipped,
			Message:            message,
			LastTransitionTime: metav1.Now(),
		}
	}
	return allOK
}

// leftovers says what the first install of a component left in the cluster when
// it failed half way, "" when nothing is known of any (k4all-operator#252). It
// is asked as its feature goes off, and every leftoversAgain while there is
// something to say. Nothing of it is deleted: an object of that name can be a
// person's, and the operator's mark on it does not say who made it
// (Engine.LeftBehind).
func (r *ReleaseReconciler) leftovers(
	ctx context.Context, log logr.Logger, rm *k4allv1alpha1.ReleaseManifest, name string,
	spec k4allv1alpha1.ComponentSpec, readBy time.Time,
) string {
	if r.leftoversAsked == nil {
		r.leftoversAsked = map[string]time.Time{}
	}
	r.leftoversAsked[name] = time.Now()
	was := rm.Status.Components[name]
	switch was.State {
	case k4allv1alpha1.ComponentStateFailed, k4allv1alpha1.ComponentStatePending,
		k4allv1alpha1.ComponentStateInstalling, k4allv1alpha1.ComponentStateUpgrading:
	default:
		if _, said := strings.CutPrefix(was.Message, skippedMessage+"; "); !said {
			return "" // never applied, or uninstalled since
		}
	}
	left, unknown := r.engine.LeftBehind(ctx, name, spec, readBy)
	if len(left) == 0 && unknown == nil {
		return ""
	}
	log.Info("a component that was never installed whole is turned off", "name", name, "left", left, "unknown", unknown)
	if len(left) == 0 {
		return fmt.Sprintf("; it was never installed whole, and whether a part of it is in the cluster is not known: %v", unknown)
	}
	found := strings.Join(left[:min(len(left), leftoversNamed)], ", ")
	if more := len(left) - leftoversNamed; more > 0 {
		found += fmt.Sprintf(" and %d more", more)
	}
	if unknown != nil {
		found += fmt.Sprintf(" (there can be more: %v)", unknown)
	}
	message := "; its install had failed half way, and this stays in the cluster: " + found +
		". k4all-operator does not delete it, as some of it can be yours: turn the feature on again, or delete by hand what nothing uses"
	if !strings.HasSuffix(was.Message, message) {
		r.event(rm, corev1.EventTypeWarning, leftoversReason, removeComponentAction, name,
			fmt.Sprintf("%s is turned off, and its install had failed half way: %s stay in the cluster", name, found))
	}
	return message
}

const (
	// leftoversReason is the reason of the Event of a component that is turned
	// off with a part of it in the cluster.
	leftoversReason = "LeftInCluster"
	// leftoversNamed is how many objects leftovers names.
	leftoversNamed = 5
	// leftoversAgain is how soon leftovers looks again: a person may have
	// deleted them, or a source that did not answer does now.
	leftoversAgain = time.Hour
)

// skippedMessage is the message of a component its feature gate or the CNI
// leaves out.
const skippedMessage = "disabled by ClusterConfig feature gate"

// heldFeatures are the feature gates of the managed components out of the
// release that are still installed once reconcileInactiveComponents has
// run: their uninstall refused, queued, under way or failed. Every other
// one is Skipped by then. Read by the components applied after (Headlamp
// keeps the console of a held feature).
func heldFeatures(rm *k4allv1alpha1.ReleaseManifest, active map[string]k4allv1alpha1.ComponentSpec) hooks.HeldFeatures {
	gates := map[string]bool{}
	for name, spec := range rm.Spec.Components {
		if _, isActive := active[name]; isActive || spec.FeatureGate == "" ||
			spec.Management == k4allv1alpha1.ComponentManagementUnmanaged ||
			spec.Management == k4allv1alpha1.ComponentManagementRemoved {
			continue
		}
		if st, ok := rm.Status.Components[name]; ok && st.State != k4allv1alpha1.ComponentStateSkipped {
			gates[spec.FeatureGate] = true
		}
	}
	held := make(hooks.HeldFeatures, 0, len(gates))
	for gate := range gates {
		held = append(held, gate)
	}
	sort.Strings(held)
	return held
}

// leftAlone tells whether the component is a static pod whose manifest the
// operator did not write: it stays so until the component's spec changes or a
// resync is asked for. One whose removal was refused is not to be removed any
// more, and says so.
func leftAlone(name string, st *k4allv1alpha1.ComponentStatus, hash string) bool {
	if st.State != k4allv1alpha1.ComponentStateUnmanaged || st.AppliedHash != hash {
		return false
	}
	if uninstallWasRefused(st.Message) {
		st.Message = engine.ForeignManifestMessage(name)
	}
	return true
}

// reconcileActiveComponents installs or upgrades the active components in
// dependency order, running the PreInstall/PostInstall hooks around each one.
// A component with an upgradePath moves by one step per call. A component
// whose apply wrote workloads is Installed only once they are rolled out: it
// is not waited for here, the next calls look at them
// (component_workloads.go). held are the features off whose components are
// still installed (heldFeatures). applying is called before a component's
// values are prepared and it is applied, with its name and its state until
// then; pass writes the ReleaseManifest's status at that moment, and when a
// component failed. It returns false if any component failed, stepsLeft when
// some component is mid-path or waits for its rollout, and hookRequeue when a
// hook's Sync asked to run again that soon, or a late rollout is to be looked
// at (0: none asked).
func (r *ReleaseReconciler) reconcileActiveComponents(
	ctx context.Context, log logr.Logger, rm *k4allv1alpha1.ReleaseManifest, order []string,
	active map[string]k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec, held hooks.HeldFeatures,
	pass *passStatus, applying func(name string, state k4allv1alpha1.ComponentState),
) (allOK, stepsLeft bool, hookRequeue time.Duration) {
	allOK = true
	config = appliedConfig(config, rm.Spec.Components)
	own := ownUpdate{r, log, rm, config}
	for _, name := range order {
		pass.ended(ctx) // the one before
		spec := active[name]
		currentStatus := rm.Status.Components[name]
		hash, older, inputsErr := r.appliedHashWithInputs(ctx, name, spec, config, held)
		if inputsErr != nil {
			// The values cannot be told from the cluster now: nothing is
			// applied, and the reconcile comes back soon.
			log.Error(inputsErr, "reading what the component's values follow failed", "name", name)
			stepsLeft = true
			continue
		}
		adoptOlderHash(&currentStatus, hash, older)

		if err := r.adoptWholeConfigHash(ctx, name, spec, config, held, &currentStatus, hash); err != nil {
			log.Error(err, "reading what the component's values follow failed", "name", name)
			stepsLeft = true
			continue
		}
		if name == operatorComponent && own.stays(ctx, spec, hash, &currentStatus) {
			rm.Status.Components[name] = currentStatus
			allOK = allOK && currentStatus.State != k4allv1alpha1.ComponentStateFailed
			continue
		}
		if leftAlone(name, &currentStatus, hash) {
			rm.Status.Components[name] = currentStatus
			continue
		}
		// Back in the release while its operator uninstalls it (KubeVirt,
		// CDI): the install waits until that is over, then starts afresh.
		// Applied to the CR being deleted, it would be Installed once the
		// operator is done, with nothing running. A hook that can take it back
		// has the install at once (Multus).
		if uninstallStarted(currentStatus) {
			if st := r.finishUninstall(ctx, log, name, currentStatus); st != nil {
				rm.Status.Components[name] = *st
				allOK = allOK && st.State != k4allv1alpha1.ComponentStateFailed
				continue
			}
			currentStatus = k4allv1alpha1.ComponentStatus{}
		}
		// Applied from these inputs, its workloads not seen rolled out since:
		// nothing is applied again, only the workloads are looked at
		// (component_workloads.go). Other inputs are applied below, whatever
		// the rollout of the ones before does, and so is a component one of
		// whose workloads is gone (again).
		wereOK := allOK
		flags := reconcileFlags{allOK: allOK, stepsLeft: stepsLeft, hookRequeue: hookRequeue}
		wasRefused := uninstallWasRefused(currentStatus.Message)
		waits, again := r.awaitWorkloads(ctx, log, rm, name, spec, config, hash, &currentStatus, &flags)
		allOK, stepsLeft, hookRequeue = flags.allOK, flags.stepsLeft, flags.hookRequeue
		if waits {
			rm.Status.Components[name] = currentStatus
			if name == operatorComponent && own.goesBack(ctx, spec, hash, &currentStatus) {
				rm.Status.Components[name] = currentStatus
				allOK = wereOK && currentStatus.State != k4allv1alpha1.ComponentStateFailed
			}
			continue
		}
		if r.engine.IsInstalled(ctx, name, spec, &currentStatus) &&
			(currentStatus.AppliedHash == hash || currentStatus.AppliedHash == "") {
			// No hash: installed by an operator that did not record hashes.
			// Adopt it instead of reinstalling every component on operator upgrade.
			currentStatus.AppliedHash = hash
			// Back in the release after a refused or queued uninstall, or
			// after it was left as it is for the CNI: nothing is being
			// uninstalled or held now.
			if keptOutOfRelease(currentStatus.Message) {
				currentStatus.Message = engine.InstalledMessage
			}
			// A PostInstall that failed or waited runs again until it is done,
			// and once after a refused uninstall.
			postInstall := wasRefused || hookUnfinished(currentStatus.Message)
			hookRequeue = sooner(hookRequeue, r.runHooks(ctx, log, name, spec, config, &currentStatus, postInstall))
			rm.Status.Components[name] = currentStatus
			continue
		}

		if refuseDowngrade(rm, name, spec, currentStatus) {
			allOK = false
			continue
		}

		toApply, intermediate, ok, found := r.nextStep(ctx, log, rm, name, spec, config, currentStatus, &allOK, &stepsLeft)
		// After nextStep: a step that a hook refuses is asked at every
		// reconcile. A workload that is gone has a pause of its own (again).
		if !ok || r.retryNotDue(rm, name, hash+proxyInputs(config.Proxy), currentStatus, again != nil, &allOK) {
			continue
		}
		log.Info("reconciling component", "name", name, "type", spec.Type, "version", toApply.Version,
			"target", spec.Version)
		pass.starts(ctx, name, currentStatus, toApply, spec.Version)
		applying(name, currentStatus.State)

		extraValues, valuesErr := r.componentValues(ctx, name, toApply, config, held)
		var valuesWait hooks.Waiting
		if goerrors.As(valuesErr, &valuesWait) {
			// The hook waits on the cluster before the component can be
			// applied (ceph-csi-drivers: a node's CPU level): come back soon.
			log.Info("the component's values wait", "name", name, "reason", valuesWait.Reason)
			stepsLeft = true
			if currentStatus.State != k4allv1alpha1.ComponentStatePending {
				currentStatus.State = k4allv1alpha1.ComponentStatePending
				currentStatus.LastTransitionTime = metav1.Now()
			}
			currentStatus.Message = valuesErr.Error()
			rm.Status.Components[name] = currentStatus
			continue
		}
		if valuesErr != nil {
			log.Error(valuesErr, "preparing component values failed", "name", name)
			rm.Status.Components[name] = valuesFailed(currentStatus, valuesErr)
			allOK = false
			continue
		}

		notLoaded, otherCRDs := "", ""
		opts := []engine.ReconcileOption{
			engine.BeforeApply(r.imagesFirst(log, rm, pass, name, &notLoaded)),
			engine.CRDsLeftAlone(r.crdsLeftAlone(rm, name, &otherCRDs)),
			engine.MutateObjects(hooks.ObjectMutator(r.hookReg.Get(name), config)),
			engine.OnlyObjects(hooks.ChosenObjects(r.hookReg.Get(name), config, held)),
			engine.AllowValuesDrop(func(revision int) bool {
				return valuesDropAllowed(rm.GetAnnotations()[AllowValuesDropAnnotation], name, revision)
			}),
		}
		if intermediate {
			opts = append(opts, engine.WaitUntilReady())
		}
		st, err := r.engine.ReconcileComponent(ctx, name, toApply, extraValues, opts...)
		var dropped *engine.ValuesDropError
		if goerrors.As(err, &dropped) {
			nameSettings(dropped, r.hookReg.Get(name))
			// Nothing was applied: the release runs as it was, until a
			// person carries its values or accepts the drop.
			log.Info("not taking over a helm release written by another manager", "name", name,
				"revision", dropped.Revision, "writtenBy", dropped.WrittenBy, "dropped", dropped.Paths)
			allOK = false
			rm.Status.Components[name] = refusedTakeover(currentStatus, name, dropped)
			continue
		}
		if applyWaits(err) {
			// A helm operation that may still run (a previous leader
			// finishing it), or a node upgrade that began before the apply:
			// come back soon, as on an upgrade step.
			stepsLeft = true
			if currentStatus.State != k4allv1alpha1.ComponentStatePending {
				currentStatus.State = k4allv1alpha1.ComponentStatePending
				currentStatus.LastTransitionTime = metav1.Now()
			}
			currentStatus.Message = err.Error()
			rm.Status.Components[name] = currentStatus
			continue
		}
		if err != nil {
			log.Error(err, "component reconciliation failed", "name", name)
			allOK = false
			// Keep the version still running: the next attempt resumes the path from it.
			st.InstalledVersion = currentStatus.InstalledVersion
			// A step that was not seen rolled out is tried again, not left.
			if keepsRollout(spec, currentStatus) {
				st.Rollout = currentStatus.Rollout
			}
			if intermediate {
				st.Message = fmt.Sprintf("upgrade step %s (towards %s): %s", toApply.Version, spec.Version, st.Message)
			}
			rm.Status.Components[name] = *st
			continue
		}
		st.AppliedHash = hash
		// Its workloads are looked at now, and its hooks run as they always
		// did (component_workloads.go).
		after, rolledOut := r.afterApply(ctx, log, rm, name, spec, config, st, toApply.Version, intermediate, again)
		hookRequeue = sooner(hookRequeue, after)
		stepsLeft = stepsLeft || intermediate || !rolledOut
		if !rolledOut {
			sayFound(st, notLoaded)
			sayFound(st, otherCRDs)
			sayFound(st, found)
		}
		rm.Status.Components[name] = *st
	}
	return allOK, stepsLeft, hookRequeue
}

// runHooks runs the component's hook after an apply, or on an installed
// component that is up to date: its PostInstall when postInstall is set, then
// its Sync, when the hook is a Syncer. It returns how soon Sync wants to run
// again (0: at the periodic reconcile). The first failure, or wait
// (hooks.Waiting), goes into st's message; when neither fails nor waits, an
// installed component's earlier hook failure or wait is cleared, and a Noter
// has its say.
func (r *ReleaseReconciler) runHooks(
	ctx context.Context, log logr.Logger, name string, spec k4allv1alpha1.ComponentSpec,
	config k4allv1alpha1.ClusterConfigSpec, st *k4allv1alpha1.ComponentStatus, postInstall bool,
) time.Duration {
	hook := r.hookReg.Get(name)
	if hook == nil {
		return 0
	}
	var unfinished error
	note := func(step string, err error) {
		if err == nil {
			return
		}
		var waiting hooks.Waiting
		if goerrors.As(err, &waiting) {
			log.Info("hook waits", "name", name, "step", step, "reason", waiting.Reason)
		} else {
			log.Error(err, "hook failed", "name", name, "step", step)
		}
		if unfinished == nil {
			unfinished = err
		}
	}
	if postInstall {
		note("PostInstall", hook.PostInstall(ctx, spec, config))
	}
	var after time.Duration
	if syncer, ok := hook.(hooks.Syncer); ok {
		var err error
		after, err = syncer.Sync(ctx, spec, config)
		note("Sync", err)
	}
	switch {
	case unfinished != nil:
		st.Message = hookMessage(unfinished)
	case st.State == k4allv1alpha1.ComponentStateInstalled &&
		(hookUnfinished(st.Message) || strings.HasPrefix(st.Message, engine.InstalledMessage)):
		st.Message = engine.InstalledMessage
		if noter, ok := hook.(hooks.Noter); ok {
			if note := noter.Note(ctx); note != "" {
				st.Message += ". " + note
			}
		}
	}
	return after
}

// sooner is the shorter of two positive durations, 0 standing for none.
func sooner(a, b time.Duration) time.Duration {
	if a <= 0 || (b > 0 && b < a) {
		return b
	}
	return a
}

// waitForStep says a component's upgrade path cannot go on yet: nothing is
// applied, and the reconcile comes back soon.
type waitForStep struct{ reason string }

func (w waitForStep) Error() string { return w.reason }

// upgradePathStart is the version a component's upgrade path goes on from:
// the recorded installedVersion, or what runs when the status records none
// (a component switched from Unmanaged to Managed) or a step is in progress.
// Only Helm steps wait for their resources: a manifest step is applied, and
// the component rolls it out on its own, so a waitForStep error says it does
// not run a ready version to go on from yet. Running past the recorded step
// is fine: the status write after a step can be lost. Any other error means
// nothing may be applied: what runs cannot be read, or it is newer than the
// release (no downgrades, unless mayGoDown). A CR whose operator has not reported a version yet
// is waited on too: on a fresh install the first apply can fail after the CR
// is in, and its operator is then still starting (gpillon/k4all#81).
func (r *ReleaseReconciler) upgradePathStart(
	ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, st k4allv1alpha1.ComponentStatus, mayGoDown bool,
) (string, error) {
	switchedToManaged := st.InstalledVersion == ""
	if len(spec.UpgradePath) == 0 ||
		(!switchedToManaged && st.State != k4allv1alpha1.ComponentStateUpgrading && !betweenSteps(st)) {
		return st.InstalledVersion, nil
	}
	reporter := r.versionReporter(name, spec)
	if reporter == nil {
		return st.InstalledVersion, nil
	}
	running, ready, err := reporter.RunningVersion(ctx)
	switch {
	case err != nil && switchedToManaged && goerrors.Is(err, engine.ErrNoVersionYet):
		return "", waitForStep{fmt.Sprintf("%v; waiting for it before going on towards %s", err, spec.Version)}
	case err != nil && switchedToManaged:
		return "", fmt.Errorf("cannot tell which version of %s runs: %w", name, err)
	case err != nil:
		return "", waitForStep{fmt.Sprintf("upgrade step %s applied, waiting for it to run: %v", st.InstalledVersion, err)}
	case switchedToManaged && running == "":
		return "", nil // nothing runs: a fresh install
	case !mayGoDown && newerVersion(running, spec.Version):
		return "", goerrors.New(newerThanRelease(name, running, spec.Version))
	case switchedToManaged && !ready:
		return "", waitForStep{fmt.Sprintf("%s runs %s but is not ready: waiting before upgrading it towards %s",
			name, running, spec.Version)}
	case !switchedToManaged && (!ready || !atLeastVersion(running, st.InstalledVersion)):
		return "", waitForStep{fmt.Sprintf("upgrade step %s applied, waiting for it to run (runs %q, ready %t) before going on towards %s",
			st.InstalledVersion, running, ready, spec.Version)}
	}
	return running, nil
}

// versionReporter returns what reports the version a component runs: its
// hook for KubeVirt and CDI, its Helm release for Helm components, nil
// otherwise.
func (r *ReleaseReconciler) versionReporter(name string, spec k4allv1alpha1.ComponentSpec) engine.VersionReporter {
	if reporter, ok := r.hookReg.Get(name).(engine.VersionReporter); ok {
		return reporter
	}
	return r.engine.HelmReleaseReporter(name, spec)
}

// downgradeRefused says why the operator does not move a component from the
// version it has installed down to the release's, or "" when it may go: the
// release pins nothing lower, or AllowDowngradeAnnotation names this
// downgrade. Versions compare as semver; a pin that is not semver ("latest")
// is never refused.
func downgradeRefused(rm *k4allv1alpha1.ReleaseManifest, name string, spec k4allv1alpha1.ComponentSpec,
	st k4allv1alpha1.ComponentStatus) string {
	if st.InstalledVersion == "" || !newerVersion(st.InstalledVersion, spec.Version) ||
		downgradeAllowed(rm.GetAnnotations()[AllowDowngradeAnnotation], name, spec.Version) {
		return ""
	}
	return fmt.Sprintf("%sthe release pins %s, older than the installed %s "+
		"(to allow it, annotate the ReleaseManifest with %s: %s=%s)",
		downgradeRefusedPrefix, spec.Version, st.InstalledVersion, AllowDowngradeAnnotation, name, spec.Version)
}

// refuseDowngrade records in rm that the component is left at the version it
// has installed, when downgradeRefused says why, and tells whether it did.
// Back at the release that it was on, the component goes on from the step it
// was at (nextStepHash, keepsRollout).
func refuseDowngrade(rm *k4allv1alpha1.ReleaseManifest, name string, spec k4allv1alpha1.ComponentSpec,
	st k4allv1alpha1.ComponentStatus) bool {
	why := downgradeRefused(rm, name, spec, st)
	if why == "" {
		return false
	}
	if betweenSteps(st) {
		st.AppliedHash = nextStepHash
	}
	if st.State != k4allv1alpha1.ComponentStateFailed {
		st.State = k4allv1alpha1.ComponentStateFailed
		st.LastTransitionTime = metav1.Now()
	}
	st.Message = why
	rm.Status.Components[name] = st
	return true
}

// downgradeAllowed tells whether the AllowDowngradeAnnotation value has the
// entry name=version (semver equality, else the same text).
func downgradeAllowed(value, name, version string) bool {
	for _, entry := range strings.Split(value, ",") {
		n, v, ok := strings.Cut(entry, "=")
		if !ok || strings.TrimSpace(n) != name {
			continue
		}
		v = strings.TrimSpace(v)
		if c, ok := engine.CompareVersions(v, version); (ok && c == 0) || v == version {
			return true
		}
	}
	return false
}

// downgradeRefusedCondition lists, on the ReleaseManifest, the components
// left at a version newer than the release pins (downgradeRefused).
const downgradeRefusedCondition = "DowngradeRefused"

// downgradeRefusedPrefix starts the message of a component the reconcile
// did not downgrade.
const downgradeRefusedPrefix = "not downgrading: "

// setDowngradeRefused sets downgradeRefusedCondition from what this
// reconcile did: a component that waits for its operator's uninstall, say,
// was not refused, whatever its installedVersion.
func setDowngradeRefused(rm *k4allv1alpha1.ReleaseManifest, active map[string]k4allv1alpha1.ComponentSpec) {
	var refused []string
	for name := range active {
		if strings.HasPrefix(rm.Status.Components[name].Message, downgradeRefusedPrefix) {
			refused = append(refused, name)
		}
	}
	if len(refused) == 0 {
		meta.RemoveStatusCondition(&rm.Status.Conditions, downgradeRefusedCondition)
		return
	}
	sort.Strings(refused)
	meta.SetStatusCondition(&rm.Status.Conditions, metav1.Condition{
		Type:               downgradeRefusedCondition,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: rm.Generation,
		Reason:             downgradeRefusedCondition,
		Message: "the release pins these components lower than they are installed, and " +
			AllowDowngradeAnnotation + " does not allow it: " + strings.Join(refused, ", "),
	})
}

// AllowValuesDropAnnotation on the ReleaseManifest names the Helm releases
// whose values a person lets the operator drop when it takes them over, as
// "component=revision" entries separated by commas: the revision is the
// last one of the release, written outside k4all-operator
// (engine.ValuesDropError). An entry allows exactly that revision, so a
// stale annotation allows nothing else.
const AllowValuesDropAnnotation = "k4all.magesgate.com/allow-values-drop"

// valuesDropRefusedCondition lists, on the ReleaseManifest, the components
// whose Helm release the operator does not take over: it was written last
// outside k4all-operator, and k4all's values would drop some of its values.
const valuesDropRefusedCondition = "ValuesDropRefused"

// valuesDropRefusedPrefix starts the message of a component whose Helm
// release the reconcile did not take over.
const valuesDropRefusedPrefix = "not taking over: "

// refusedTakeover is the status of a component whose Helm release was left
// as it runs (engine.ValuesDropError): Failed, at the version it had, with
// what would go and the two ways on.
func refusedTakeover(prev k4allv1alpha1.ComponentStatus, name string, dropped *engine.ValuesDropError) k4allv1alpha1.ComponentStatus {
	st := prev
	if st.State != k4allv1alpha1.ComponentStateFailed {
		st.State = k4allv1alpha1.ComponentStateFailed
		st.LastTransitionTime = metav1.Now()
	}
	keep := fmt.Sprintf("carry them in the ClusterConfig's componentOverrides.%s values", name)
	switch named := dropped.SettingsNamed(); {
	case named > 0 && named == len(dropped.Paths):
		keep = "set the ClusterConfig's fields named"
	case named > 0:
		keep = fmt.Sprintf("set the ClusterConfig's fields named, and carry the others in its "+
			"componentOverrides.%s values", name)
	}
	st.Message = fmt.Sprintf("%s%s (to keep them, %s; to drop them, annotate the ReleaseManifest with %s: %s=%d)",
		valuesDropRefusedPrefix, dropped.Error(), keep, AllowValuesDropAnnotation, name, dropped.Revision)
	return st
}

// nameSettings fills dropped.Settings from hook, when it is a
// hooks.ValuesSettings: the ClusterConfig field k4all sets each dropped
// value from, if any.
func nameSettings(dropped *engine.ValuesDropError, hook hooks.Hook) {
	namer, ok := hook.(hooks.ValuesSettings)
	if !ok {
		return
	}
	for _, path := range dropped.Paths {
		if field := namer.ValuesSetting(path); field != "" {
			if dropped.Settings == nil {
				dropped.Settings = map[string]string{}
			}
			dropped.Settings[path] = field
		}
	}
}

// valuesDropAllowed tells whether the AllowValuesDropAnnotation value has the
// entry name=revision.
func valuesDropAllowed(value, name string, revision int) bool {
	for _, entry := range strings.Split(value, ",") {
		n, v, ok := strings.Cut(entry, "=")
		if ok && strings.TrimSpace(n) == name && strings.TrimSpace(v) == strconv.Itoa(revision) {
			return true
		}
	}
	return false
}

// setValuesDropRefused sets valuesDropRefusedCondition from what this
// reconcile did, as setDowngradeRefused.
func setValuesDropRefused(rm *k4allv1alpha1.ReleaseManifest, active map[string]k4allv1alpha1.ComponentSpec) {
	var refused []string
	for name := range active {
		if strings.HasPrefix(rm.Status.Components[name].Message, valuesDropRefusedPrefix) {
			refused = append(refused, name)
		}
	}
	if len(refused) == 0 {
		meta.RemoveStatusCondition(&rm.Status.Conditions, valuesDropRefusedCondition)
		return
	}
	sort.Strings(refused)
	meta.SetStatusCondition(&rm.Status.Conditions, metav1.Condition{
		Type:               valuesDropRefusedCondition,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: rm.Generation,
		Reason:             valuesDropRefusedCondition,
		Message: "the Helm releases of these components were written last outside k4all-operator, and k4all's " +
			"values would drop some of theirs, which componentOverrides does not carry and " +
			AllowValuesDropAnnotation + " does not allow (see their status): " + strings.Join(refused, ", "),
	})
}

// newerVersion tells whether a is a later semver than b.
func newerVersion(a, b string) bool {
	c, ok := engine.CompareVersions(a, b)
	return ok && c > 0
}

// atLeastVersion tells whether a is b or later: by semver, or the same string
// when either is not semver.
func atLeastVersion(a, b string) bool {
	if c, ok := engine.CompareVersions(a, b); ok {
		return c >= 0
	}
	return a == b
}

// reconcileRemovedComponents uninstalls components explicitly set to
// management=Removed and marks them Removed. A component the operator does
// not manage (Unmanaged in its status) it refuses to remove
// (refusedRemoval). It returns false if any removal failed or was refused.
func (r *ReleaseReconciler) reconcileRemovedComponents(
	ctx context.Context, log logr.Logger, rm *k4allv1alpha1.ReleaseManifest,
	removed map[string]k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec, pass *passStatus,
) bool {
	var starting []string
	for name := range removed {
		st := rm.Status.Components[name]
		if st.State != k4allv1alpha1.ComponentStateUnmanaged && inCluster(st) && !uninstallSaid(st) {
			starting = append(starting, name)
		}
	}
	pass.uninstalls(ctx, starting)

	allOK := true
	for name, spec := range removed {
		prevStatus, hasPrev := rm.Status.Components[name]
		if hasPrev && prevStatus.State == k4allv1alpha1.ComponentStateUnmanaged {
			st := refusedRemoval(prevStatus, spec)
			if st.Message != prevStatus.Message {
				log.Info("removal refused: the operator does not manage the component", "name", name)
				r.event(rm, corev1.EventTypeWarning, removalRefusedReason, removeComponentAction, name,
					fmt.Sprintf("%s is not removed: %s", name, strings.TrimPrefix(st.Message, uninstallRefusedPrefix)))
			}
			rm.Status.Components[name] = st
			allOK = false
			continue
		}
		if hasPrev && (inCluster(prevStatus) || prevStatus.State == k4allv1alpha1.ComponentStateFailed ||
			prevStatus.State == k4allv1alpha1.ComponentStateUninstalling) {
			if !uninstallStarted(prevStatus) {
				if reason := r.uninstallRefusal(ctx, name, spec, prevStatus); reason != "" {
					log.Info("removal refused", "name", name, "reason", reason)
					rm.Status.Components[name] = refusedUninstall(prevStatus, reason)
					allOK = false
					continue
				}
			}
			if st := r.prepareUninstall(ctx, log, name, prevStatus); st != nil {
				rm.Status.Components[name] = *st
				allOK = allOK && st.State != k4allv1alpha1.ComponentStateFailed
				continue
			}
			log.Info("removing component (management=Removed)", "name", name)
			rm.Status.Components[name] = k4allv1alpha1.ComponentStatus{
				State:              k4allv1alpha1.ComponentStateUninstalling,
				Message:            "uninstalling component",
				InstalledVersion:   prevStatus.InstalledVersion,
				LastTransitionTime: metav1.Now(),
			}
			removedLog := log.WithValues("management", k4allv1alpha1.ComponentManagementRemoved)
			uninstallErrs := r.uninstallWithCleanup(ctx, removedLog, name, spec, prevStatus.InstalledVersion, config)
			if len(uninstallErrs) > 0 {
				rm.Status.Components[name] = k4allv1alpha1.ComponentStatus{
					State:              k4allv1alpha1.ComponentStateFailed,
					Message:            removalFailedPrefix + strings.Join(uninstallErrs, "; "),
					InstalledVersion:   prevStatus.InstalledVersion,
					LastTransitionTime: metav1.Now(),
				}
				allOK = false
				continue
			}
			r.markSwept(name) // Remove did what a sweep would do
		} else if hasPrev && prevStatus.State == k4allv1alpha1.ComponentStateRemoved {
			r.sweepRemoved(ctx, rm, name)
		}
		// Already Removed: it keeps the time it has (keepUnchangedSince).
		rm.Status.Components[name] = k4allv1alpha1.ComponentStatus{
			State:              k4allv1alpha1.ComponentStateRemoved,
			Message:            "removed by management policy",
			LastTransitionTime: metav1.Now(),
		}
	}
	return allOK
}

// sweepRemoved runs the SweepRemoved of the hook of name, a component
// already Removed, if it is a RemovedSweeper, once per operator start: what
// an earlier operator's removal left (#45) goes after the operator upgrade.
// Each CRD it deletes gets an Event on rm (removedCRDDeletedReason).
func (r *ReleaseReconciler) sweepRemoved(ctx context.Context, rm *k4allv1alpha1.ReleaseManifest, name string) {
	sweeper, ok := r.hookReg.Get(name).(hooks.RemovedSweeper)
	if !ok || r.swept[name] {
		return
	}
	r.markSwept(name)
	for _, crd := range sweeper.SweepRemoved(ctx) {
		r.event(rm, corev1.EventTypeNormal, removedCRDDeletedReason, removeComponentAction, crd.Name,
			fmt.Sprintf("%s is Removed: its CRD %s is deleted, %s", name, crd.Name, crd.Reason))
	}
}

const (
	// removedCRDDeletedReason is the reason of the Event of a CRD a Removed
	// component left, deleted by its sweep.
	removedCRDDeletedReason = "RemovedCRDDeleted"
	// removeComponentAction is the action of the Events about a component's
	// removal.
	removeComponentAction = "RemoveComponent"
)

// event records an Event on rm about subject, its note cut to what the API
// server takes; nothing without a Recorder. The subject is part of the
// Event's action: Events with the same object, reason and action are joined
// into one, with the note of one of them (k4all-operator#202).
func (r *ReleaseReconciler) event(rm *k4allv1alpha1.ReleaseManifest, eventType, reason, action, subject, note string) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(rm, nil, eventType, reason, action+"/"+subject, "%s", eventNote(note))
}

func (r *ReleaseReconciler) markSwept(name string) {
	if r.swept == nil {
		r.swept = map[string]bool{}
	}
	r.swept[name] = true
}

// uninstallRefusedPrefix starts the message of a component whose hook
// refuses its uninstall, or whose removal the operator refuses
// (refusedRemoval).
const uninstallRefusedPrefix = "uninstall refused: "

// uninstallWasRefused tells, from the message of a component that is in the
// release, that its uninstall was refused until now. It is not applied again
// when its inputs are the ones it was applied from, so its PostInstall runs
// once more: a person who cleaned up to let the uninstall go on may have
// deleted what it writes (MetalLB: k4all's own address pool). The other
// components with an UninstallGuard have no PostInstall, and a Sync runs at
// every reconcile anyway. Not for a component that was queued or held for the
// CNI (keptOutOfRelease): Calico's PostInstall would wait minutes for the CRDs
// of a Calico that is gone, or write an Installation that no operator reads.
func uninstallWasRefused(message string) bool {
	return strings.HasPrefix(message, uninstallRefusedPrefix)
}

// uninstallRefusedReason is the Ready condition's reason while components
// are kept, their uninstall or removal refused.
const uninstallRefusedReason = "UninstallRefused"

// componentsHeldReason is the reason of the ReleaseManifest's Ready
// condition, False, while components are left as they are for the CNI
// (cniHeldPrefix): the cluster has objects of two CNIs, or a CNI that is
// half removed. They are neither upgraded nor uninstalled until a person
// acts, so the release is not settled, and nothing that waits for it (a hop
// of k4all-upgrade) should read it as reconciled.
const componentsHeldReason = "ComponentsHeld"

// uninstallRefusal is why the component is not uninstalled now; empty when
// it may be. Its hook refuses, when it is an UninstallGuard, or the operator
// cannot know what to delete (manifestsUnread). A hook that cannot tell
// refuses. spec is the component in the release, for a SpecUninstallGuard,
// and prev its status.
func (r *ReleaseReconciler) uninstallRefusal(
	ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, prev k4allv1alpha1.ComponentStatus,
) string {
	if reason := r.guardRefusal(ctx, name, spec); reason != "" {
		return reason
	}
	return r.manifestsUnread(ctx, name, spec, prev)
}

// manifestsUnread is why a manifest component that is installed whole cannot
// be uninstalled: a manifest that says what to delete cannot be read, for now
// or for good (its URL is gone). Such a component is kept as it is, before
// its hook or the engine deletes a part of it, and says so. It is not Failed:
// only a person can end that, and neither an upgrade nor the components of
// another feature should wait for it (k4all-operator#251). An uninstall that
// has begun is not asked.
func (r *ReleaseReconciler) manifestsUnread(
	ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, prev k4allv1alpha1.ComponentStatus,
) string {
	hook := r.hookReg.Get(name)
	_, own := hook.(hooks.Remover)
	_, reads := hook.(hooks.ManifestRemover)
	if own && !reads || !inCluster(prev) || uninstallUnfinished(prev) ||
		strings.HasPrefix(prev.Message, removalFailedPrefix) {
		return ""
	}
	// Asked at every reconcile: a place that does not answer must not hold
	// the other components for long.
	ctx, cancel := context.WithTimeout(ctx, manifestsReadWait)
	defer cancel()
	err := r.engine.CanUninstall(ctx, name, spec, prev.InstalledVersion)
	if err == nil {
		return ""
	}
	return fmt.Sprintf("a manifest that says what to delete cannot be read: %v (asked again soon; when it does not come back, "+
		"delete the objects of %s by hand, or keep them, and set %s Unmanaged)", err, name, name)
}

// manifestsReadWait is how long the manifests of a component that is to be
// uninstalled may take to be read.
const manifestsReadWait = 30 * time.Second

// guardRefusal is what the component's UninstallGuard says.
func (r *ReleaseReconciler) guardRefusal(ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec) string {
	guard, ok := r.hookReg.Get(name).(hooks.UninstallGuard)
	if !ok {
		return ""
	}
	var reason string
	var err error
	if specGuard, withSpec := guard.(hooks.SpecUninstallGuard); withSpec {
		reason, err = specGuard.UninstallBlockedFor(ctx, name, spec)
	} else {
		reason, err = guard.UninstallBlocked(ctx, name)
	}
	if err != nil {
		return fmt.Sprintf("cannot tell whether %s may be uninstalled: %v (asked again soon; to keep it, set %s Unmanaged)",
			name, err, name)
	}
	return reason
}

// removalRefusedReason is the reason of the Event of a removal refused
// because the operator does not manage the component (refusedRemoval).
const removalRefusedReason = "RemovalRefused"

// refusedRemoval is the status of a component set to management Removed
// while the operator does not manage it (#104): Unmanaged in its status,
// most often a component restored from 1.x that started Unmanaged. The
// operator uninstalls nothing it did not install: the component stays
// Unmanaged, with "uninstall refused: " and the way on in its message (the
// Ready condition, k4all-upgrade and the addon read that prefix), and the
// next reconcile refuses again until the management changes. It never
// reads Removed while the component's objects run. A static pod whose
// manifest the operator did not write (staticPodResult) is Unmanaged under
// management Managed: its manifest is the host's to delete.
func refusedRemoval(prev k4allv1alpha1.ComponentStatus, spec k4allv1alpha1.ComponentSpec) k4allv1alpha1.ComponentStatus {
	why := "k4all-operator does not manage it (Unmanaged) and uninstalls nothing it does not manage: " +
		"switch it to Managed first, then to Removed"
	if spec.Type == k4allv1alpha1.ComponentTypeStaticPod {
		why = "k4all-operator did not write its static pod manifest and removes only what it wrote: " +
			"delete the manifest on the nodes, then set management Unmanaged"
	}
	st := prev
	st.Message = uninstallRefusedPrefix + why
	return st
}

// refusedUninstall is the status of a component kept installed because its
// hook refuses the uninstall: still Installed at its version, so the next
// reconcile asks the hook again, with the reason in its message.
func refusedUninstall(prev k4allv1alpha1.ComponentStatus, reason string) k4allv1alpha1.ComponentStatus {
	st := keptInstalled(prev)
	st.Message = uninstallRefusedPrefix + reason
	return st
}

// inCluster tells whether a component was applied and not uninstalled since,
// whatever it waits for or failed at now: only an apply writes an
// installedVersion, and the end of an uninstall drops it. Out of the release
// such a component is uninstalled, or kept with the reason. One that was
// Pending, Failed or between two steps was Skipped, or Removed, with all of it
// still running (k4all-operator#207).
func inCluster(st k4allv1alpha1.ComponentStatus) bool {
	return st.State == k4allv1alpha1.ComponentStateInstalled || st.InstalledVersion != ""
}

// applyAgainHash is the appliedHash of a component that is to be applied when
// it is back in the release, whatever its inputs are then. An empty one says
// that an operator which wrote none installed it: it is adopted as it is.
const applyAgainHash = "to be applied again"

// nextStepHash is the appliedHash of a component that was between two steps
// of its upgradePath and is not Upgrading any more: the step was applied, and
// nobody has seen it run. The path goes on from what runs (upgradePathStart),
// not from the installedVersion, or a step would be jumped.
const nextStepHash = "to be applied again, from the version that runs"

// betweenSteps tells whether a component was applied at a step of its path
// whose workloads are rolled out, and what runs was not seen at it yet.
func betweenSteps(st k4allv1alpha1.ComponentStatus) bool {
	return st.State == k4allv1alpha1.ComponentStateUpgrading && st.Rollout == nil || st.AppliedHash == nextStepHash
}

// keptInstalled is prev, Installed: a component kept at the version it runs
// though it is out of the release.
func keptInstalled(prev k4allv1alpha1.ComponentStatus) k4allv1alpha1.ComponentStatus {
	st := prev
	if st.State != k4allv1alpha1.ComponentStateInstalled {
		if betweenSteps(st) {
			st.AppliedHash = nextStepHash
		} else if st.AppliedHash == "" {
			st.AppliedHash = applyAgainHash
		}
		st.State = k4allv1alpha1.ComponentStateInstalled
		st.LastTransitionTime = metav1.Now()
	}
	return st
}

// How long an operator may take to uninstall what it created (KubeVirt, CDI)
// before its component is Failed, and where to read how to recover.
const (
	uninstallWait        = 15 * time.Minute
	uninstallRecovery    = "https://github.com/gpillon/k4all/issues/94"
	uninstallStuckPrefix = "uninstall stuck: "
	// uninstallFailedPrefix starts the message of a component whose
	// uninstall failed; the next reconcile tries it again.
	uninstallFailedPrefix = "uninstall failed"
)

// uninstallStarted tells whether the component's operator is uninstalling
// what it created (its hook deleted its CR): the uninstall goes on, and the
// UninstallGuard is not asked again, it can no longer stop it.
func uninstallStarted(st k4allv1alpha1.ComponentStatus) bool {
	return st.State == k4allv1alpha1.ComponentStateUninstalling ||
		(st.State == k4allv1alpha1.ComponentStateFailed && strings.HasPrefix(st.Message, uninstallStuckPrefix))
}

// uninstallUnfinished tells whether the component's uninstall started and
// is not over: under way, stuck, or failed (tried again).
func uninstallUnfinished(st k4allv1alpha1.ComponentStatus) bool {
	return uninstallStarted(st) ||
		(st.State == k4allv1alpha1.ComponentStateFailed && strings.HasPrefix(st.Message, uninstallFailedPrefix))
}

// prepareUninstall asks the component's hook, when it is an
// UninstallPreparer, whether its operator has uninstalled what it created.
// It returns the status to record while it has not: Uninstalling, or Failed
// once that took longer than uninstallWait (from the time the component
// went Uninstalling) or the hook failed; the operator is kept either way.
// Nil when the engine's uninstall may go on.
func (r *ReleaseReconciler) prepareUninstall(
	ctx context.Context, log logr.Logger, name string, prev k4allv1alpha1.ComponentStatus,
) *k4allv1alpha1.ComponentStatus {
	preparer, ok := r.hookReg.Get(name).(hooks.UninstallPreparer)
	if !ok {
		return nil
	}
	pending, err := preparer.PrepareUninstall(ctx, name)
	if err != nil {
		log.Error(err, "the operator's uninstall cannot go on", "name", name)
		return &k4allv1alpha1.ComponentStatus{
			State:              k4allv1alpha1.ComponentStateFailed,
			Message:            fmt.Sprintf("%s: %v", uninstallFailedPrefix, err),
			InstalledVersion:   prev.InstalledVersion,
			LastTransitionTime: metav1.Now(),
		}
	}
	if pending == "" {
		return nil
	}
	st := prev
	switch {
	case uninstallStarted(prev) && prev.State == k4allv1alpha1.ComponentStateFailed:
		// stuck already: stays Failed, since the same time
	case prev.State == k4allv1alpha1.ComponentStateUninstalling && time.Since(prev.LastTransitionTime.Time) > uninstallWait:
		st.State = k4allv1alpha1.ComponentStateFailed
		st.LastTransitionTime = metav1.Now()
	case prev.State != k4allv1alpha1.ComponentStateUninstalling:
		st.State = k4allv1alpha1.ComponentStateUninstalling
		st.LastTransitionTime = metav1.Now()
	}
	st.Message = pending
	if st.State == k4allv1alpha1.ComponentStateFailed {
		log.Info("the operator's uninstall is stuck", "name", name, "pending", pending)
		kept, recovery := "the operator", uninstallRecovery
		if name == multusComponent || name == ovsCNIComponent {
			kept, recovery = "what is left of "+name, cniDocs
		}
		st.Message = fmt.Sprintf("%s%s, for more than %d minutes: k4all-operator keeps %s "+
			"until it is done; to recover see %s", uninstallStuckPrefix, pending, int(uninstallWait.Minutes()), kept, recovery)
	}
	return &st
}

// finishUninstall is prepareUninstall for a component that is wanted again
// while it is uninstalled: nil when it may be applied, at once when its hook can
// take the uninstall back (hooks.UninstallCanceler).
func (r *ReleaseReconciler) finishUninstall(
	ctx context.Context, log logr.Logger, name string, prev k4allv1alpha1.ComponentStatus,
) *k4allv1alpha1.ComponentStatus {
	if _, cancels := r.hookReg.Get(name).(hooks.UninstallCanceler); cancels {
		return nil
	}
	return r.prepareUninstall(ctx, log, name, prev)
}

// uninstallWithCleanup uninstalls a component and runs its Cleanup hook (if any),
// returning the collected error messages. Both steps run, but when the engine
// deleted nothing for want of the manifests: a Cleanup deletes what the
// component needs to run (nmstate's CRDs). A hook that is a Remover uninstalls
// the component in place of the engine.
func (r *ReleaseReconciler) uninstallWithCleanup(
	ctx context.Context, log logr.Logger, name string, spec k4allv1alpha1.ComponentSpec,
	installedVersion string, config k4allv1alpha1.ClusterConfigSpec,
) []string {
	var uninstallErrs []string
	hook := r.hookReg.Get(name)
	var err error
	if remover, ok := hook.(hooks.Remover); ok {
		if installedVersion != "" {
			spec.Version = installedVersion // what runs, not what the release asks for
		}
		err = remover.Remove(ctx, spec, config)
	} else {
		err = r.engine.UninstallComponent(ctx, name, spec, installedVersion)
	}
	if err != nil {
		log.Error(err, "uninstall failed", "name", name)
		uninstallErrs = append(uninstallErrs, fmt.Sprintf("uninstall: %v", err))
	}
	if goerrors.Is(err, engine.ErrManifestsUnread) {
		return append(uninstallErrs, fmt.Sprintf("tried again; to leave what %s has in the cluster, set it Unmanaged", name))
	}
	if hook != nil {
		if err := hook.Cleanup(ctx, name, config); err != nil {
			log.Error(err, "cleanup hook failed", "name", name)
			uninstallErrs = append(uninstallErrs, fmt.Sprintf("cleanup hook: %v", err))
		}
	}
	return uninstallErrs
}

// setReadySummary sets the Ready condition from the outcome of a full reconcile.
// Components still on their upgrade path (Upgrading, or Pending on a step),
// applied and waiting for their workloads to roll out (Installing), being
// uninstalled (Uninstalling: their operator removes what it created; or
// queued behind another) or kept installed by a refused uninstall keep it
// False. A hook that waits (hooks.Waiting) does not: its component is
// installed as asked.
//
// The components that wait for their rollout have the reason of those on
// their upgrade path, ComponentsUpgrading: k4all-upgrade and the
// ClusterUpgrade know that reason as "the reconcile ended, components still
// change" (clusterupgrade.ManifestUnsettled), and take one they do not know
// as no answer.
func setReadySummary(rm *k4allv1alpha1.ReleaseManifest, allOK bool, activeCount int) {
	if held := heldForCNI(rm); len(held) > 0 {
		// Before anything else: a held component is not at the release's
		// version and will not get there by itself, whatever else is true.
		engine.SetReadyCondition(rm, metav1.ConditionFalse, componentsHeldReason, heldMessage(held))
		return
	}
	installed, failed := 0, false
	var waiting, rollingOut, uninstalling, queued, refused []string
	for name, st := range rm.Status.Components {
		if st.State == k4allv1alpha1.ComponentStateInstalled {
			installed++
		}
		switch {
		case strings.HasPrefix(st.Message, uninstallRefusedPrefix):
			refused = append(refused, name)
		case st.State == k4allv1alpha1.ComponentStateFailed:
			failed = true
		case st.State == k4allv1alpha1.ComponentStateUninstalling:
			uninstalling = append(uninstalling, name)
		case strings.HasPrefix(st.Message, uninstallQueuedPrefix):
			queued = append(queued, name)
		case st.State == k4allv1alpha1.ComponentStateInstalling:
			rollingOut = append(rollingOut, name)
		case st.State == k4allv1alpha1.ComponentStateUpgrading, st.State == k4allv1alpha1.ComponentStatePending:
			waiting = append(waiting, name)
		}
	}
	sort.Strings(refused)
	if len(uninstalling) > 0 || len(refused) == 0 {
		// Behind a refusal alone, nothing is in work.
		uninstalling = append(uninstalling, queued...)
	}
	sort.Strings(uninstalling)
	sort.Strings(waiting)
	sort.Strings(rollingOut)
	var changing []string
	if len(waiting) > 0 {
		changing = append(changing, "components on their upgrade path (see their status): "+strings.Join(waiting, ", "))
	}
	if len(rollingOut) > 0 {
		changing = append(changing, "components applied, their workloads not rolled out yet (see their status): "+
			strings.Join(rollingOut, ", "))
	}
	var kept []string
	if len(refused) > 0 {
		kept = append(kept, "components kept installed, their uninstall refused (see their status): "+strings.Join(refused, ", "))
	}
	// What is in work comes before a refusal, which can last for months and
	// holds no upgrade.
	switch {
	case !allOK && (failed || len(refused) == 0):
		engine.SetReadyCondition(rm, metav1.ConditionFalse, componentsFailedReason,
			"one or more components failed to reconcile")
	case len(uninstalling) > 0:
		engine.SetReadyCondition(rm, metav1.ConditionFalse, componentsUninstallingReason, strings.Join(append([]string{
			"components being uninstalled (see their status): " + strings.Join(uninstalling, ", ")}, kept...), "; "))
	case len(changing) > 0:
		engine.SetReadyCondition(rm, metav1.ConditionFalse, componentsUpgradingReason, strings.Join(append(changing, kept...), "; "))
	case len(refused) > 0:
		engine.SetReadyCondition(rm, metav1.ConditionFalse, uninstallRefusedReason, kept[0])
	default:
		engine.SetReadyCondition(rm, metav1.ConditionTrue, "AllComponentsReconciled",
			fmt.Sprintf("%d/%d components installed", installed, activeCount))
	}
}

// heldMessage is the Ready condition's message while the components held are
// left as they are for the CNI.
func heldMessage(held []string) string {
	return "components left as they are for the CNI, until a person acts (see their status, and the ClusterConfig's " +
		k4allv1alpha1.ConditionCNISwitch + " condition): " + strings.Join(held, ", ")
}

// updateClusterConfigStatus writes the ClusterConfig's status after a
// reconcile. config.Spec is the spec as the cluster has it (Reconcile); cni
// and bridge say what the spec asked for that it does not have.
func (r *ReleaseReconciler) updateClusterConfigStatus(
	ctx context.Context, config *k4allv1alpha1.ClusterConfig, rm *k4allv1alpha1.ReleaseManifest,
	cni cniDecision, bridge ovsBridgeDecision,
) {
	config.Status.ObservedGeneration = config.Generation
	// What runs, read from the cluster: never a copy of the spec.
	config.Status.ActiveCNI = r.activeCNIAfter(ctx, rm, cni, config.Status.ActiveCNI)
	config.Status.LastReconcileTime = metav1.Now()
	if cond, ok := cni.condition(config.Generation); ok {
		meta.SetStatusCondition(&config.Status.Conditions, cond)
	} else {
		meta.RemoveStatusCondition(&config.Status.Conditions, k4allv1alpha1.ConditionCNISwitch)
	}
	if cond, ok := bridge.condition(config.Generation); ok {
		meta.SetStatusCondition(&config.Status.Conditions, cond)
	} else {
		meta.RemoveStatusCondition(&config.Status.Conditions, k4allv1alpha1.ConditionMainBridge)
	}
	cni.secondary.removing = multusRemoving(rm, config.Spec.Features.OVSCNI.Enabled)
	if cond, ok := cni.secondary.condition(config.Generation); ok {
		meta.SetStatusCondition(&config.Status.Conditions, cond)
	} else {
		meta.RemoveStatusCondition(&config.Status.Conditions, k4allv1alpha1.ConditionSecondaryNetworks)
	}

	previousNFS := config.Status.Features.NFS
	config.Status.Features = k4allv1alpha1.FeaturesStatus{}
	if nfs, err := hooks.ReadNFSStatus(ctx, r.Client, config.Spec, previousNFS); err != nil {
		r.Log.Error(err, "cannot read the NFS classes: status.features.nfs kept as it was")
		config.Status.Features.NFS = previousNFS
	} else {
		config.Status.Features.NFS = nfs
	}
	if ingress, err := hooks.ReadIngressStatus(ctx, r.Client, config.Spec); err != nil {
		r.Log.Error(err, "cannot read the ingress IP: status.ingress kept as it was")
	} else {
		config.Status.Ingress = ingress
	}
	if config.Spec.Features.Virt.Enabled {
		config.Status.Features.VirtReady = isComponentInstalled(rm, "kubevirt")
	}
	if config.Spec.Features.ArgoCD.Enabled {
		config.Status.Features.ArgoCDReady = isComponentInstalled(rm, "argocd")
	}
	if config.Spec.Features.OVSCNI.Enabled {
		config.Status.Features.OVSCNIReady = isComponentInstalled(rm, "ovs-cni")
	}

	meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
		Type:               "Reconciled",
		Status:             metav1.ConditionTrue,
		ObservedGeneration: config.Generation,
		Reason:             "Synced",
		// The CNI the reconcile worked with (config.Spec is the spec as the
		// cluster has it).
		Message: fmt.Sprintf("CNI=%s, reconciled at %s", config.Spec.Networking.CNI.Type,
			config.Status.LastReconcileTime.Format(time.RFC3339)),
	})

	if config.Spec.Networking.CNI.Type == ciliumCNI {
		meta.SetStatusCondition(&config.Status.Conditions, r.podNetworkOverlap(ctx, config, rm))
	} else {
		meta.RemoveStatusCondition(&config.Status.Conditions, k4allv1alpha1.ConditionPodNetworkOverlap)
	}
	if cond, ok := r.rookReadyCondition(ctx, config, rm); ok {
		meta.SetStatusCondition(&config.Status.Conditions, cond)
	} else {
		meta.RemoveStatusCondition(&config.Status.Conditions, k4allv1alpha1.ConditionRookReady)
	}
	if cond, ok := r.rookCSIImageCondition(ctx, config, rm); ok {
		meta.SetStatusCondition(&config.Status.Conditions, cond)
	} else {
		meta.RemoveStatusCondition(&config.Status.Conditions, k4allv1alpha1.ConditionRookCSIImage)
	}
	if cond, ok := r.rookMonitoringCondition(ctx, config); ok {
		meta.SetStatusCondition(&config.Status.Conditions, cond)
	} else {
		meta.RemoveStatusCondition(&config.Status.Conditions, k4allv1alpha1.ConditionRookMonitoring)
	}
	r.setKubeVirtSettings(ctx, config)
	setUnknownRemediation(config)
	setUnsupportedHA(config)
	if cond, ok := metadataServiceCondition(config, rm); ok {
		meta.SetStatusCondition(&config.Status.Conditions, cond)
	} else {
		meta.RemoveStatusCondition(&config.Status.Conditions, k4allv1alpha1.ConditionMetadataService)
	}
	if cond, ok := r.veleroReadyCondition(ctx, config, rm); ok {
		meta.SetStatusCondition(&config.Status.Conditions, cond)
	} else {
		meta.RemoveStatusCondition(&config.Status.Conditions, k4allv1alpha1.ConditionVeleroReady)
	}
	if cond, ok := cloisterBootServerCondition(config, rm); ok {
		meta.SetStatusCondition(&config.Status.Conditions, cond)
	} else {
		meta.RemoveStatusCondition(&config.Status.Conditions, k4allv1alpha1.ConditionCloisterBootServerReady)
	}

	r.patchClusterConfigStatus(ctx, config)
}

// migrationsAheadCondition is set, on the ClusterConfig and the
// ReleaseManifest, while the ClusterConfig counts more migrations than this
// operator knows (migrations.AheadError); components are not reconciled.
const migrationsAheadCondition = "MigrationsAhead"

func setMigrationsAhead(conditions *[]metav1.Condition, generation int64, message string) {
	meta.SetStatusCondition(conditions, metav1.Condition{
		Type:               migrationsAheadCondition,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: generation,
		Reason:             migrationsAheadCondition,
		Message:            message,
	})
}

// patchClusterConfigStatus writes what the ReleaseReconciler owns of
// config's status (copyReleaseStatus) onto the ClusterConfig as the API
// server has it now, under an optimistic lock, and reads it again on a
// conflict. config was read at the start of the reconcile: patching its
// whole status, conditions list and all, overwrote what another controller
// (node settings) wrote in between.
func (r *ReleaseReconciler) patchClusterConfigStatus(ctx context.Context, config *k4allv1alpha1.ClusterConfig) {
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		latest := &k4allv1alpha1.ClusterConfig{}
		if err := r.reader().Get(ctx, client.ObjectKeyFromObject(config), latest); err != nil {
			return err
		}
		base := latest.DeepCopy()
		copyReleaseStatus(config.Status, &latest.Status)
		if equality.Semantic.DeepEqual(base.Status, latest.Status) {
			return nil
		}
		return r.Status().Patch(ctx, latest, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
	})
	if err != nil {
		r.Log.Error(err, "failed to update ClusterConfig status")
	}
}

// reader reads past the manager's cache when the reconciler has an
// APIReader: a write under an optimistic lock needs the latest version.
func (r *ReleaseReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func isComponentInstalled(rm *k4allv1alpha1.ReleaseManifest, name string) bool {
	if rm.Status.Components == nil {
		return false
	}
	st, ok := rm.Status.Components[name]
	return ok && st.State == k4allv1alpha1.ComponentStateInstalled
}

// patchStatus writes the ReleaseManifest status via a merge-patch, avoiding
// resourceVersion conflicts that happen when the spec/metadata was modified
// while the reconcile loop was running. The patch is computed against the
// stored status, so fields rm.Status no longer sets are cleared, not kept.
// A component whose status is the stored one keeps the lastTransitionTime it
// has there (keepUnchangedSince): a reconcile that changes nothing writes
// nothing, and so does not start the next one.
func (r *ReleaseReconciler) patchStatus(ctx context.Context, rm *k4allv1alpha1.ReleaseManifest) error {
	return r.patchStatusFrom(ctx, r.Client, rm)
}

// patchStatusFrom is patchStatus with the stored status read from reader.
func (r *ReleaseReconciler) patchStatusFrom(ctx context.Context, reader client.Reader, rm *k4allv1alpha1.ReleaseManifest) error {
	stored := &k4allv1alpha1.ReleaseManifest{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(rm), stored); err != nil {
		return fmt.Errorf("read status to patch: %w", err)
	}
	keepUnchangedSince(stored.Status.Components, rm)
	base := rm.DeepCopy()
	base.Status = stored.Status
	return r.Status().Patch(ctx, rm, client.MergeFrom(base))
}

// nodesUpgrading lists the Nodes carrying UpgradeInProgressAnnotation as
// "node (hop), ...", sorted by name; empty when no upgrade is running.
func (r *ReleaseReconciler) nodesUpgrading(ctx context.Context) (string, error) {
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return "", fmt.Errorf("list nodes: %w", err)
	}
	var upgrading []string
	for _, n := range nodes.Items {
		if hop, ok := n.Annotations[UpgradeInProgressAnnotation]; ok {
			upgrading = append(upgrading, fmt.Sprintf("%s (%s)", n.Name, hop))
		}
	}
	sort.Strings(upgrading)
	return strings.Join(upgrading, ", "), nil
}

func (r *ReleaseReconciler) getClusterConfig(ctx context.Context) (*k4allv1alpha1.ClusterConfig, error) {
	list := &k4allv1alpha1.ClusterConfigList{}
	if err := r.List(ctx, list); err != nil {
		return nil, fmt.Errorf("list ClusterConfigs: %w", err)
	}
	if len(list.Items) == 0 {
		return nil, fmt.Errorf("no ClusterConfig found")
	}
	return &list.Items[0], nil
}

// appliedHash identifies what a component is applied from: its spec, its
// componentOverrides and, when it has a hook, the part of the ClusterConfig
// spec the hook reads (componentConfig), and the held features an
// OverrideMerger's values follow. Hooks are not run here: some prepare the
// cluster.
func (r *ReleaseReconciler) appliedHash(
	name string, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec, held hooks.HeldFeatures,
) string {
	return r.hashInputs(name, spec, config, held, componentConfig(r.hookReg.Get(name), config))
}

// hookedConfig is the ClusterConfig spec in a hooked component's
// appliedHash: all of it but what no hook reads. The componentOverrides are
// hashed per component; spec.upgrades says how the drains treat what they
// find, and spec.nodes.rollout drives the node-settings rollout (paused,
// approvals): a remediation mode, an approval or a paused rollout applies
// no component again. spec.proxy says how the operator downloads, not what:
// a proxy leaves it out. CDI, whose object has the proxy, adds it with its
// ClusterInputs. Without a proxy it stays as it is, absent or with its fields
// empty: the hash is then the one that operator v0.8.x wrote.
func hookedConfig(config k4allv1alpha1.ClusterConfigSpec) k4allv1alpha1.ClusterConfigSpec {
	config.ComponentOverrides = nil
	config.Upgrades = nil
	config.Ingress.Domain = "" // it applies Headlamp alone again, whose ClusterInputs have it
	if config.Nodes != nil {
		nodes := *config.Nodes
		nodes.Rollout = nil
		config.Nodes = &nodes
	}
	if egress.IsSet(config.Proxy) {
		config.Proxy = nil
	}
	return config
}

// olderHookedConfigs are the specs that say the same as hookedConfig's, itself
// among them: a component that was applied from one of them needs no apply.
//   - The proxy in each form: absent, empty, and as it is, which operators up
//     to v0.8.x hashed. So no change from one to the other applies anything.
//   - Each of these with spec.nodes.rollout, when it is set: operators up to
//     v0.6.x hashed it too (and knew no spec.upgrades).
func olderHookedConfigs(config k4allv1alpha1.ClusterConfigSpec) []k4allv1alpha1.ClusterConfigSpec {
	forms := []k4allv1alpha1.ClusterConfigSpec{hookedConfig(config)}
	if config.Nodes != nil && config.Nodes.Rollout != nil {
		withRollout := forms[0]
		withRollout.Nodes = config.Nodes
		forms = append(forms, withRollout)
	}
	older := make([]k4allv1alpha1.ClusterConfigSpec, 0, 3*len(forms))
	for _, form := range forms {
		for _, proxy := range []*k4allv1alpha1.ProxyConfig{nil, {}, config.Proxy} {
			form.Proxy = proxy
			older = append(older, form)
		}
	}
	return older
}

// adoptOlderHash records hash for a component that was applied from the same
// inputs under an older hash (olderHookedConfigs): the same apply, so the
// upgrade from the operator that wrote it applies nothing again, and neither
// does a proxy that is set, changed or removed.
func adoptOlderHash(st *k4allv1alpha1.ComponentStatus, hash string, older []string) {
	if slices.Contains(older, st.AppliedHash) {
		st.AppliedHash = hash
	}
}

// proxyInputs is what a failed try depended on besides its hash: with another
// proxy the next one comes at once (retryNotDue). It is kept in memory only.
func proxyInputs(proxy *k4allv1alpha1.ProxyConfig) string {
	if !egress.IsSet(proxy) {
		return ""
	}
	return fmt.Sprintf(" %q", *proxy)
}

// hashInputs is appliedHash with hookConfig as the hooked config.
func (r *ReleaseReconciler) hashInputs(
	name string, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec, held hooks.HeldFeatures,
	hookConfig k4allv1alpha1.ClusterConfigSpec,
) string {
	inputs := struct {
		Spec     k4allv1alpha1.ComponentSpec      `json:"spec"`
		Override *k4allv1alpha1.ComponentOverride `json:"override,omitempty"`
		Config   *k4allv1alpha1.ClusterConfigSpec `json:"config,omitempty"`
		// The hook's values revision: a new one re-applies the component
		// after an operator upgrade. Empty (left out) for most hooks, so
		// their hashes stay the same.
		HookRevision string `json:"hookRevision,omitempty"`
		// The held features the hook's values follow (Headlamp's consoles).
		// None (left out) for every hook while nothing is held.
		Held hooks.HeldFeatures `json:"held,omitempty"`
		// How the operator installs a binary. Empty (left out) for the others.
		BinaryRevision string `json:"binaryRevision,omitempty"`
	}{Spec: spec, BinaryRevision: engine.BinaryRevision(spec)}
	if override, ok := config.ComponentOverrides[name]; ok {
		inputs.Override = &override
	}
	hook := r.hookReg.Get(name)
	if _, uninstallOnly := hook.(hooks.UninstallOnly); hook != nil && !uninstallOnly {
		inputs.Config = &hookConfig
		if rev, ok := hook.(hooks.ValuesRevisioner); ok {
			inputs.HookRevision = rev.ValuesRevision()
		}
		if merger, ok := hook.(hooks.OverrideMerger); ok {
			inputs.Held = merger.HeldFeaturesUsed(held)
		}
	}
	raw, err := json.Marshal(inputs)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// appliedHashWithInputs is appliedHash with, for a hook that is a
// hooks.ClusterInputs, what its values follow in the cluster: a change there
// applies the component again. older are the hashes that stand for the same
// inputs (olderHookedConfigs): a component with one of them adopts hash
// without being applied again. An error: the inputs cannot be read now.
func (r *ReleaseReconciler) appliedHashWithInputs(
	ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
	held hooks.HeldFeatures,
) (hash string, older []string, err error) {
	hash = r.appliedHash(name, spec, config, held)
	if r.hookReg.Get(name) != nil {
		for _, same := range olderHookedConfigs(config) {
			older = append(older, r.hashInputs(name, spec, config, held, same))
		}
	}
	reader, ok := r.hookReg.Get(name).(hooks.ClusterInputs)
	if !ok {
		return hash, older, nil
	}
	inputs, err := reader.ClusterInputs(ctx, spec, config)
	if err != nil || inputs == "" {
		return hash, older, err
	}
	mix := func(h string) string {
		sum := sha256.Sum256([]byte(h + "\n" + inputs))
		return hex.EncodeToString(sum[:])
	}
	for i := range older {
		older[i] = mix(older[i])
	}
	return mix(hash), older, nil
}

// valuesFailed is the status of a component whose values cannot be prepared.
// Nothing was applied: it runs what it ran, at the step it was. Between two
// steps what runs is read again before the next one (upgradePathStart).
func valuesFailed(st k4allv1alpha1.ComponentStatus, err error) k4allv1alpha1.ComponentStatus {
	if betweenSteps(st) {
		st.AppliedHash = nextStepHash
	}
	st.State = k4allv1alpha1.ComponentStateFailed
	st.Message = fmt.Sprintf("preparing values failed: %v", err)
	st.LastTransitionTime = metav1.Now()
	return st
}

// componentValues returns the values the engine layers on top of the
// ReleaseManifest values of one component: the PreInstall hook's values
// first, then the ClusterConfig componentOverrides, so the user always wins.
// The PreInstall hook, if any, may also prepare the cluster. A hook that is
// an OverrideMerger layers the override itself, with the held features.
func (r *ReleaseReconciler) componentValues(
	ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
	held hooks.HeldFeatures,
) (map[string]interface{}, error) {
	values := make(map[string]interface{})
	hook := r.hookReg.Get(name)
	if hook != nil {
		var err error
		if values, err = hook.PreInstall(ctx, name, spec, config, values); err != nil {
			return nil, err
		}
	}
	override, ok := config.ComponentOverrides[name]
	if merger, isMerger := hook.(hooks.OverrideMerger); isMerger {
		return merger.MergeOverride(spec, config, held, values, override)
	}
	if !ok {
		return values, nil
	}
	return engine.ApplyOverride(values, override)
}

// nfsProbeAsked passes a ClusterConfig update that sets the nfs-probe
// annotation, or gives it another value: the NFS hook starts the probes it
// names at the reconcile.
var nfsProbeAsked = predicate.Funcs{
	CreateFunc:  func(event.CreateEvent) bool { return false },
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
	UpdateFunc: func(e event.UpdateEvent) bool {
		asked, ok := e.ObjectNew.GetAnnotations()[k4allv1alpha1.NFSProbeAnnotation]
		return ok && asked != e.ObjectOld.GetAnnotations()[k4allv1alpha1.NFSProbeAnnotation]
	},
}

// SetupWithManager watches the ReleaseManifests and the ClusterConfig's
// spec, and its nfs-probe annotation. Not its status: every reconcile writes
// it (lastReconcileTime), and a reconcile that ran into the next second
// would start the next one at once, trying a failed component again with no
// backoff. A ReleaseManifest's own status does start a reconcile, as every
// change of the object does: a reconcile that changes nothing must write
// nothing (patchStatus). What a reconcile writes before its end does not
// (notDuringPass). It also starts, with the manager, the poll of
// Velero's storage locations (pollVeleroLocations), which asks for a
// reconcile through a channel.
func (r *ReleaseReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.veleroPoll = make(chan event.GenericEvent, 1)
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		return r.pollVeleroLocations(ctx, veleroLocationsPollInterval)
	})); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&k4allv1alpha1.ReleaseManifest{}, builder.WithPredicates(notDuringPass)).
		Watches(&k4allv1alpha1.ClusterConfig{}, handler.EnqueueRequestsFromMapFunc(
			func(ctx context.Context, obj client.Object) []reconcile.Request {
				list := &k4allv1alpha1.ReleaseManifestList{}
				if err := r.List(ctx, list); err != nil {
					return nil
				}
				var requests []reconcile.Request
				for _, rm := range list.Items {
					requests = append(requests, reconcile.Request{
						NamespacedName: client.ObjectKeyFromObject(&rm),
					})
				}
				return requests
			},
		), builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{}, nfsProbeAsked))).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.allReleaseManifests),
			builder.WithPredicates(cephCSINodeChange)).
		// The Cilium agents: the stale-agents wait ends as they restart
		// (gpillon/k4all-operator#97), not at the next resync.
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.allReleaseManifests),
			builder.WithPredicates(hooks.CiliumAgentChange)).
		// A NetworkBridge that takes, or gives back, a node's address:
		// Cilium's devices follow (hooks.CarryingBridgesChange).
		Watches(&k4allv1alpha1.NetworkBridge{}, handler.EnqueueRequestsFromMapFunc(r.allReleaseManifests),
			builder.WithPredicates(hooks.CarryingBridgesChange)).
		// Velero's storage locations, polled while VeleroReady waits on
		// them: their CRDs may be absent, so no watch.
		WatchesRawSource(source.Channel(r.veleroPoll, handler.EnqueueRequestsFromMapFunc(r.allReleaseManifests))).
		Named("release").
		Complete(r)
}

// allReleaseManifests are the reconcile requests of every ReleaseManifest.
func (r *ReleaseReconciler) allReleaseManifests(ctx context.Context, _ client.Object) []reconcile.Request {
	list := &k4allv1alpha1.ReleaseManifestList{}
	if err := r.List(ctx, list); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(list.Items))
	for _, rm := range list.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&rm)})
	}
	return requests
}

// cephCSINodeChange passes the Node events the cephcsi image rule follows
// (gpillon/k4all#121): a node added or removed, its x86-64 level, its
// architecture, its Ready condition turning; and a node that becomes a control
// plane, or is none any more: kubeadm labels it after it was added
// (hooks.MultusHook counts them). Not the status updates in between, which come
// every few minutes per node.
var cephCSINodeChange = predicate.Funcs{
	CreateFunc:  func(event.CreateEvent) bool { return true },
	DeleteFunc:  func(event.DeleteEvent) bool { return true },
	GenericFunc: func(event.GenericEvent) bool { return false },
	UpdateFunc: func(e event.UpdateEvent) bool {
		before, okBefore := e.ObjectOld.(*corev1.Node)
		after, okAfter := e.ObjectNew.(*corev1.Node)
		if !okBefore || !okAfter {
			return false
		}
		_, controlBefore := before.Labels[hooks.ControlPlaneLabel]
		_, controlAfter := after.Labels[hooks.ControlPlaneLabel]
		return controlBefore != controlAfter ||
			before.Annotations[k4allv1alpha1.NodeX86LevelAnnotation] != after.Annotations[k4allv1alpha1.NodeX86LevelAnnotation] ||
			before.Labels[corev1.LabelArchStable] != after.Labels[corev1.LabelArchStable] ||
			readyTurn(before) != readyTurn(after)
	},
}

// readyTurn is the status of the node's Ready condition and when it last
// turned.
func readyTurn(node *corev1.Node) string {
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady {
			return string(cond.Status) + " " + cond.LastTransitionTime.UTC().Format(time.RFC3339)
		}
	}
	return ""
}
