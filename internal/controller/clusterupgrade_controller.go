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
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
	"github.com/gpillon/k4all-operator/internal/drain"
	"github.com/gpillon/k4all-operator/internal/external"
	"github.com/gpillon/k4all-operator/internal/readiness"
	"github.com/gpillon/k4all-operator/internal/remediation"
	"github.com/gpillon/k4all-operator/internal/upgradegraph"
	"github.com/gpillon/k4all-operator/internal/version"
)

// GraphSource returns the upgrade graph published at a URL: Get the one it
// keeps (upgradegraph.Fetcher, read again every 10 minutes), Reread one read
// again now (at most once a minute).
type GraphSource interface {
	Get(ctx context.Context, url string) (*upgradegraph.Graph, error)
	Reread(ctx context.Context, url string) (*upgradegraph.Graph, error)
}

// ClusterUpgradeReconciler runs the ClusterUpgrade named k4all: it decides the
// next step with clusterupgrade.Decide and applies it to the Nodes. It is
// separate from the ReleaseReconciler, which pauses while a node runs a hop.
type ClusterUpgradeReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// APIReader reads past the cache: the ClusterUpgrade, so that each
	// reconcile starts from the last status written, the Nodes, and the pods
	// of a node without caching every pod.
	APIReader client.Reader
	Graphs    GraphSource
	// Self is the operator's own pod: the drain never counts it, so the
	// drain of the node it runs on cannot stop it. That node goes last among
	// the nodes of its type, and once it is drained the operator evicts its
	// own pod, so the leader moves before the reboot (k4all#97).
	Self types.NamespacedName
	// Lock is shared with the node-settings rollout: one node at a time.
	Lock *NodeLock
	// Recorder writes the Events of the drain blockers (events.k8s.io/v1),
	// on the ClusterUpgrade and on each blocker's object; none when nil.
	Recorder events.EventRecorder
	// Now is time.Now unless a test sets it.
	Now func() time.Time

	// selfEvictTried is the node whose drain evicted the operator's pod once.
	selfEvictTried string
	// restoreStarted is when each record being restored was put back: its
	// restoredWhen is awaited from then (after a restart, from the first
	// reconcile that sees it).
	restoreStarted map[string]metav1.Time
	// droppedWarned is the last upgradegraph.Graph.Dropped that was logged:
	// the warning is written once per change, not at every reconcile.
	droppedWarned string
}

// offers tells whether target is "" or a release of g that is not blocked:
// one the plan can reach, if a path leads there.
func offers(g *upgradegraph.Graph, target string) bool {
	if target == "" {
		return true
	}
	r, ok := g.Find(target)
	return ok && !r.Blocked
}

// operatorTryLook is how often it is asked whether the next try of the
// operator's own update starts.
const operatorTryLook = 30 * time.Second

// leavingRequeue is how soon a leader that evicted its own pod looks again,
// should its pod not be stopped.
const leavingRequeue = 10 * time.Second

// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=clusterupgrades,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=clusterupgrades/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=clusterupgrades/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods/eviction,verbs=create
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=releasemanifests,verbs=get;list;watch
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=networkbridges;clusternetworks,verbs=get;list;watch
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=nodejoinrequests,verbs=get;list;watch

// Reconcile moves the ClusterUpgrade one step on. Before each node's cordon
// it checks that node's readiness, with dry-run evictions, and refreshes the
// report; a finding that blocks holds the node, not cordoned, unless an
// answer lets it go or a remediation is applied for it (Decide). The
// remediation records are read back from their targets at every reconcile.
func (r *ClusterUpgradeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Name != k4allv1alpha1.ClusterUpgradeName {
		return ctrl.Result{}, nil
	}
	cu, err := r.clusterUpgrade(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	in := clusterupgrade.Input{
		Spec:       cu.Spec,
		Previous:   cu.Status,
		Pods:       map[string][]clusterupgrade.Pod{},
		GraphURL:   cu.Spec.GraphURL,
		Generation: cu.Generation,
		ApprovedAt: fieldChangedAt(cu, "spec", "approvals"),
	}
	if in.GraphURL == "" {
		in.GraphURL = k4allv1alpha1.DefaultUpgradeGraphURL
	}
	_, in.Retry = cu.Annotations[k4allv1alpha1.ClusterUpgradeRetryAnnotation]
	retryRecords, askedRetryRecords := cu.Annotations[k4allv1alpha1.ClusterUpgradeRetryRemediationAnnotation]
	in.RetryRecords = recordIDs(retryRecords)
	in.Graph, in.GraphErr = r.Graphs.Get(ctx, in.GraphURL)
	if in.Graph != nil && !offers(in.Graph, cu.Spec.TargetRelease) {
		// Published since the last read, maybe: read the graph again
		// before the plan fails with NoPath (k4all-operator#114).
		in.Graph, in.GraphErr = r.Graphs.Reread(ctx, in.GraphURL)
	}
	r.warnDropped(ctx, in.GraphURL, in.Graph)

	unlock := r.Lock.lock()
	defer unlock()
	if r.Lock.left() {
		return ctrl.Result{RequeueAfter: leavingRequeue}, nil
	}
	in.Now = r.now()
	nodeList := &corev1.NodeList{}
	if err := r.liveReader().List(ctx, nodeList); err != nil {
		return ctrl.Result{}, fmt.Errorf("list nodes: %w", err)
	}
	d := r.drainer()
	inFlight := ""
	for i := range nodeList.Items {
		n := &nodeList.Items[i]
		in.Nodes = append(in.Nodes, decideNode(n))
		if n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != "" {
			inFlight = n.Name
			pods, err := d.pods(ctx, n.Name)
			if err != nil {
				return ctrl.Result{}, err
			}
			in.Pods[n.Name] = pods
		}
	}
	if in.Self = d.self(ctx); in.Self != nil {
		in.SelfNode = in.Self.Node
	}
	if r.selfEvictTried != inFlight {
		r.selfEvictTried = ""
	}
	in.SelfEvictTried = inFlight != "" && r.selfEvictTried == inFlight

	if err := r.clusterState(ctx, d, nodeList.Items, &in); err != nil {
		return ctrl.Result{}, err
	}

	// The remediation records, from their targets: what an earlier leader
	// applied is put back by this one.
	if rules, err := readiness.Builtin(); err == nil {
		in.Catalog = rules
	}
	m := r.remediator(in)
	var rollout []remediation.Found
	if in.Records, rollout, err = m.read(ctx, cu.Status.Remediations,
		remediation.UpgradeApprovals(cu.Spec.Approvals, cu.Spec.TargetRelease), remediation.UpgradeHop); err != nil {
		return ctrl.Result{}, err
	}
	// The node-settings rollout's records are its own; while one is on its
	// target no node starts: the two never run together.
	in.RolloutBusy = othersBusy(rollout)
	restoreAsk, askedRestore := cu.Annotations[k4allv1alpha1.ClusterUpgradeRestoreAnnotation]
	in.Restore = restoreAsk

	_, wantCheck := cu.Annotations[k4allv1alpha1.ClusterUpgradeCheckReadinessAnnotation]
	plan := clusterupgrade.PlanReadiness(in)
	report, err := r.readinessCheck(ctx, d, in, plan, wantCheck, m.needFacts(in.Records))
	if err != nil {
		return ctrl.Result{}, err
	}
	if report != nil {
		in.Readiness, in.CheckAsked = report.res, wantCheck
	}
	if err := m.observe(ctx, in.Records, report); err != nil {
		return ctrl.Result{}, err
	}

	status, actions := clusterupgrade.Decide(in)
	// Actions first: the status must never claim a step the Nodes do not show.
	more, err := r.runActions(ctx, d, m, in, nodeList.Items, plan, report, &status, actions)
	if err != nil {
		return ctrl.Result{}, err
	}
	checks := append([]*readinessCheck{report}, more...)

	base := cu.DeepCopy()
	status.ObservedGeneration = cu.Generation
	cu.Status = status
	if err := r.Status().Patch(ctx, cu, client.MergeFrom(base)); err != nil {
		return ctrl.Result{}, fmt.Errorf("patch ClusterUpgrade status: %w", err)
	}
	announceBlockers(r.Recorder, cu, upgradeBlockers(base.Status), upgradeBlockers(cu.Status), checks)
	r.announceNotInstalled(in, cu, base.Status)
	announceRemediations(ctx, r.Recorder, m.act, cu, base.Status.Remediations, cu.Status.Remediations)
	recordUpgradeMetrics(cu.Status)
	if report != nil {
		sync, _, _ := clusterupgrade.SyncNode(in.Nodes)
		if err := writeDrainReadiness(ctx, r.Client, report.res, nodeList.Items, sync); err != nil {
			return ctrl.Result{}, err
		}
	}
	if err := r.consumeAsks(ctx, cu, asks{retry: in.Retry, retryRecords: askedRetryRecords, check: wantCheck,
		restore: askedRestore}); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: nextLook(in, plan, base.Status, status)}, nil
}

// clusterUpgrade is the ClusterUpgrade named k4all, which is created when there
// is none.
//
// It is read past the cache, as the Nodes: the status is Decide's Previous. A
// cached copy from before the reconcile that finished a node (its Finish queues
// the next one at once) would write that node back without completedAt, and the
// Node no longer tells when it finished (k4all-operator#120).
func (r *ClusterUpgradeReconciler) clusterUpgrade(ctx context.Context) (*k4allv1alpha1.ClusterUpgrade, error) {
	cu := &k4allv1alpha1.ClusterUpgrade{}
	err := r.liveReader().Get(ctx, types.NamespacedName{Name: k4allv1alpha1.ClusterUpgradeName}, cu)
	if !apierrors.IsNotFound(err) {
		return cu, err
	}
	cu = &k4allv1alpha1.ClusterUpgrade{ObjectMeta: metav1.ObjectMeta{Name: k4allv1alpha1.ClusterUpgradeName}}
	if err := r.Create(ctx, cu); err != nil {
		return nil, fmt.Errorf("create ClusterUpgrade %s: %w", cu.Name, err)
	}
	return cu, nil
}

// nextLook is how soon to look again after a reconcile that changed the status
// from before to status: as soon as the upgrade itself needs it (requeueAfter),
// a record that is put back, the next try of the operator's own update, or the
// next periodic readiness check of plan.
func nextLook(in clusterupgrade.Input, plan clusterupgrade.ReadinessPlan, before, status k4allv1alpha1.ClusterUpgradeStatus) time.Duration {
	after := putBackSoon(requeueAfter(status), before.Remediations, status.Remediations)
	if clusterupgrade.OperatorTryAhead(in) {
		after = min(after, operatorTryLook)
	}
	if plan.Periodic && status.Readiness != nil {
		if next := clusterupgrade.NextCheck(status.Readiness).Sub(in.Now); next < after {
			after = max(next, time.Second)
		}
	}
	return after
}

// runActions runs Decide's actions on the Nodes and notes in status the
// evictions refused. It returns the checks it ran to read the refusals.
//
// Before a cordon, before it asks a node for a release (a cluster patch
// cordons none) and before a try of the operator's own update, it reads the
// network once more: the readiness check took its time since the last look, and
// a change may have begun (NetworkReconciler.announce). Decide then answers
// again, with that. A change that waits to be confirmed holds the sync on the
// node, and the request holds the change on the other nodes: asked for then,
// neither would end.
func (r *ClusterUpgradeReconciler) runActions(ctx context.Context, d drainer, m remediator, in clusterupgrade.Input, nodes []corev1.Node,
	plan clusterupgrade.ReadinessPlan, report *readinessCheck, status *k4allv1alpha1.ClusterUpgradeStatus,
	actions []clusterupgrade.Action) ([]*readinessCheck, error) {
	// Before a node is asked for a cluster patch: its k4all-upgrade looks for
	// the release on every Node.
	if err := r.markExternal(ctx, nodes, status.NodeRelease); err != nil {
		return nil, err
	}
	log := logf.FromContext(ctx)
	if slices.ContainsFunc(actions, func(a clusterupgrade.Action) bool {
		return a.Kind == clusterupgrade.Cordon || a.Kind == clusterupgrade.SetTarget || a.Kind == clusterupgrade.TryOperator
	}) {
		var err error
		if in.NetworkBusy, err = r.networkBusy(ctx); err != nil {
			return nil, err
		}
		if in.NetworkBusy != "" {
			*status, actions = clusterupgrade.Decide(in)
		}
	}
	var checks []*readinessCheck
	for _, a := range actions {
		log.Info("cluster upgrade step", "action", a.Kind, "node", a.Node, "release", a.Release)
		switch a.Kind {
		case clusterupgrade.ApplyRemediation, clusterupgrade.RestoreRemediation:
			live := report
			if a.Kind == clusterupgrade.ApplyRemediation && (live == nil || live.res.Node(a.Node) == nil) {
				// An answer given while the node drains: its facts (the
				// budget's pods there, for PDBRelax) from a check of it.
				var err error
				if live, err = d.check(ctx, nil, readiness.Options{Release: plan.Release, Hops: plan.Hops,
					Order: []string{a.Node}, Now: in.Now}); err != nil {
					return checks, err
				}
				checks = append(checks, live)
				report = live
			}
			m.run(ctx, live, *a.Record, a.Kind == clusterupgrade.ApplyRemediation, upgradeNotes{in: in, status: status}, in.Records)
		case clusterupgrade.Evict:
			refused, err := d.evictions(ctx, a.Pods, in.Pods[a.Node])
			if err != nil {
				return checks, fmt.Errorf("%s %s: %w", a.Kind, a.Node, err)
			}
			var blockers []k4allv1alpha1.Finding
			if len(refused) > 0 {
				// The rules again on the cordoned node, to read the
				// refusals: a denial a rule expects is no blocker.
				live := report
				if live == nil || live.res.Node(a.Node) == nil {
					if live, err = d.check(ctx, nil, readiness.Options{Release: plan.Release, Hops: plan.Hops,
						Order: []string{a.Node}, Now: in.Now}); err != nil {
						return checks, err
					}
					checks = append(checks, live)
				}
				blockers = live.res.EvictionRefused(a.Node, refused, live.rules)
			}
			clusterupgrade.NoteRefusedEvictions(in, status, a.Node, drain.Causes(refused), blockers)
		case clusterupgrade.EvictSelf:
			r.selfEvictTried = a.Node
			if evictSelf(ctx, d, a.Pods) {
				r.Lock.leave()
			}
		default:
			if err := r.run(ctx, a, in.Spec.TargetRelease); err != nil {
				return checks, fmt.Errorf("%s %s: %w", a.Kind, a.Node, err)
			}
		}
	}
	return checks, nil
}

// asks are the admin's asks a reconcile read on the ClusterUpgrade.
type asks struct {
	retry, retryRecords, check, restore bool
}

// recordIDs are the record ids of the retry-remediation annotation:
// separated by commas, blanks ignored.
func recordIDs(value string) []string {
	var out []string
	for _, id := range strings.Split(value, ",") {
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// consumeAsks removes the admin's asks this reconcile answered: the retry,
// retry-remediation, check-readiness and restore annotations.
func (r *ClusterUpgradeReconciler) consumeAsks(ctx context.Context, cu *k4allv1alpha1.ClusterUpgrade, a asks) error {
	var consumed []string
	if a.retry {
		consumed = append(consumed, k4allv1alpha1.ClusterUpgradeRetryAnnotation)
	}
	if a.retryRecords {
		consumed = append(consumed, k4allv1alpha1.ClusterUpgradeRetryRemediationAnnotation)
	}
	if a.check {
		consumed = append(consumed, k4allv1alpha1.ClusterUpgradeCheckReadinessAnnotation)
	}
	if a.restore {
		consumed = append(consumed, k4allv1alpha1.ClusterUpgradeRestoreAnnotation)
	}
	return removeAnnotations(ctx, r.Client, cu, consumed)
}

// removeAnnotations removes the annotations names of obj, an admin's asks
// that were answered.
func removeAnnotations(ctx context.Context, c client.Client, obj client.Object, names []string) error {
	if len(names) == 0 {
		return nil
	}
	consumed := map[string]interface{}{}
	for _, name := range names {
		consumed[name] = nil
	}
	patch, err := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{"annotations": consumed}})
	if err != nil {
		return err
	}
	if err := c.Patch(ctx, obj, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("remove the annotations %s: %w", strings.Join(names, ", "), err)
	}
	return nil
}

// readinessCheck runs the readiness check this reconcile needs, nil when
// none is due: before the next node's cordon (with a dry-run eviction of each
// of its pods), before the sync node is asked for a cluster patch, when
// asked with the check-readiness annotation (of every node's pods), every
// CheckInterval while a release is available or an upgrade runs, and while a
// remediation record's conditions are awaited (facts; no dry run). A single
// node is not drained: its checks send no dry run.
func (r *ClusterUpgradeReconciler) readinessCheck(ctx context.Context, d drainer, in clusterupgrade.Input,
	plan clusterupgrade.ReadinessPlan, asked, facts bool) (*readinessCheck, error) {
	multi := len(in.Nodes) > 1
	// A cluster patch alone drains no node: no dry run, and the cluster
	// findings only. While a record's conditions are awaited the check
	// reads the nodes, for their facts.
	clusterOnly := plan.ClusterOnly && !facts
	var dryRun []string
	switch {
	case asked && multi && !clusterOnly:
		for _, n := range in.Nodes {
			if !slices.Contains(plan.Done, n.Name) {
				dryRun = append(dryRun, n.Name)
			}
		}
	case plan.Next != "" && multi:
		dryRun = []string{plan.Next}
	case asked, plan.Next != "", plan.Sync != "", plan.Due, facts:
	default:
		return nil, nil
	}
	kubernetes := ""
	if in.Graph != nil {
		if release, ok := in.Graph.Find(plan.Release); ok {
			kubernetes = release.Kubernetes
		}
	}
	return d.check(ctx, dryRun, readiness.Options{Release: plan.Release, Hops: plan.Hops, Done: plan.Done, Now: in.Now,
		ClusterOnly: clusterOnly, Kubernetes: kubernetes})
}

// upgradeBlockers are the blockers of status, by node.
func upgradeBlockers(status k4allv1alpha1.ClusterUpgradeStatus) []nodeBlockers {
	out := make([]nodeBlockers, 0, len(status.Nodes))
	for _, n := range status.Nodes {
		out = append(out, nodeBlockers{node: n.Name, blockers: n.Blockers})
	}
	return out
}

// remediator runs the upgrade's records with this reconciler's clients.
func (r *ClusterUpgradeReconciler) remediator(in clusterupgrade.Input) remediator {
	if r.restoreStarted == nil {
		r.restoreStarted = map[string]metav1.Time{}
	}
	return remediator{act: remediation.Actuator{Client: r.Client, Reader: r.liveReader()}, catalog: in.Catalog, now: in.Now,
		done: func(node, hop string) bool { return clusterupgrade.NodeDone(in.Nodes, node, hop) }, started: r.restoreStarted}
}

// upgradeNotes note in a ClusterUpgrade's status what a record's action did.
type upgradeNotes struct {
	in     clusterupgrade.Input
	status *k4allv1alpha1.ClusterUpgradeStatus
}

func (u upgradeNotes) noteRecord(id string, phase k4allv1alpha1.RemediationPhase, message string) {
	clusterupgrade.NoteRecord(u.status, id, phase, message)
}

func (u upgradeNotes) applyFailed(id, why string) {
	clusterupgrade.NoteRemediationFailed(u.in, u.status, id, why)
}

func (u upgradeNotes) restoreFailed(id, why string) {
	clusterupgrade.NoteRestoreFailed(u.in, u.status, id, why)
}

func (u upgradeNotes) dropRecord(id string) { clusterupgrade.DropRecord(u.status, id) }

// clusterState fills in what Decide needs of the cluster besides its Nodes:
// the PodDisruptionBudgets short of healthy pods, the release and the
// components of the cluster's manifest, the DaemonSet pods that are not back
// on the node that finished last, Rook's work on Ceph, the network change in
// work, and the control plane that joins.
func (r *ClusterUpgradeReconciler) clusterState(ctx context.Context, d drainer, nodes []corev1.Node, in *clusterupgrade.Input) error {
	var err error
	if in.UnhealthyPDBs, err = d.unhealthyPDBs(ctx); err != nil {
		return err
	}
	if err := r.manifestState(ctx, in); err != nil {
		return err
	}
	if in.Agents, err = d.agentsNotReady(ctx, clusterupgrade.LastDone(in.Previous, in.Now)); err != nil {
		return err
	}
	if clusterupgrade.ReadsCeph(*in) {
		if in.Ceph, err = cephRollout(ctx, r.liveReader()); err != nil {
			return err
		}
	}
	if in.NetworkBusy, err = r.networkBusy(ctx); err != nil {
		return err
	}
	in.JoinBusy, err = controlPlaneJoins(ctx, r.liveReader(), r.Self.Namespace, nodes, in.Now)
	return err
}

// networkBusy names the NetworkBridge or ClusterNetwork in the middle of a
// change (clusterupgrade.NetworkBusy), or the node whose Cilium agent k4all
// restarts for one, "" when there is none.
func (r *ClusterUpgradeReconciler) networkBusy(ctx context.Context) (string, error) {
	objects, err := liveNetworkObjects(ctx, r.liveReader())
	if err != nil {
		return "", err
	}
	if busy := clusterupgrade.NetworkBusy(objects); busy != "" {
		return busy, nil
	}
	return agentRestartHolds(ctx, r.liveReader(), "an upgrade waits")
}

// liveNetworkObjects are the bridges and networks of the cluster
// (networkObjects). live reads past the cache, as for the Nodes: no node
// starts on a status the network rollout has moved on from.
func liveNetworkObjects(ctx context.Context, live client.Reader) ([]clusterupgrade.NetworkObject, error) {
	bridges := &k4allv1alpha1.NetworkBridgeList{}
	if err := live.List(ctx, bridges); err != nil {
		return nil, fmt.Errorf("list NetworkBridges: %w", err)
	}
	networks := &k4allv1alpha1.ClusterNetworkList{}
	if err := live.List(ctx, networks); err != nil {
		return nil, fmt.Errorf("list ClusterNetworks: %w", err)
	}
	return networkObjects(bridges.Items, networks.Items), nil
}

// networkObjects are the bridges and networks as an upgrade reads them:
// status.phase, status.confirmation.state, name, phase and reason of each
// entry of status.nodes, and whether the status is of the spec as it is.
func networkObjects(bridges []k4allv1alpha1.NetworkBridge, networks []k4allv1alpha1.ClusterNetwork) []clusterupgrade.NetworkObject {
	confirm := func(o *clusterupgrade.NetworkObject, obj *metav1.ObjectMeta, c *k4allv1alpha1.NetworkConfirmation) {
		if c != nil {
			o.Generation, o.Accepted = obj.Generation, acceptsNodes(obj.Annotations, obj.Generation)
			o.Confirmation, o.ConfirmationMessage = c.State, c.Message
		}
	}
	out := make([]clusterupgrade.NetworkObject, 0, len(bridges)+len(networks))
	for i := range bridges {
		b := &bridges[i]
		o := clusterupgrade.NetworkObject{Kind: "NetworkBridge", Name: b.Name, Phase: b.Status.Phase,
			Behind: b.Status.Phase == "" || b.Status.ObservedGeneration < b.Generation}
		confirm(&o, &b.ObjectMeta, b.Status.Confirmation)
		for _, n := range b.Status.Nodes {
			o.Nodes = append(o.Nodes, clusterupgrade.NetworkObjectNode{Name: n.Name, Phase: n.Phase, Reason: n.Reason, Message: n.Message})
		}
		out = append(out, o)
	}
	for i := range networks {
		c := &networks[i]
		o := clusterupgrade.NetworkObject{Kind: "ClusterNetwork", Name: c.Name, Phase: c.Status.Phase,
			Behind: c.Status.Phase == "" || c.Status.ObservedGeneration < c.Generation}
		confirm(&o, &c.ObjectMeta, c.Status.Confirmation)
		for _, n := range c.Status.Nodes {
			o.Nodes = append(o.Nodes, clusterupgrade.NetworkObjectNode{Name: n.Name, Phase: n.Phase, Reason: n.Reason, Message: n.Message})
		}
		out = append(out, o)
	}
	return out
}

// warnDropped logs the entries of the graph's clusterPatches that cannot be
// used (upgradegraph.Graph.Dropped): they are offered to no cluster and are
// no target, and nothing else says so. Once per change of that list, and
// once more when every entry is read again. A graph that cannot be read
// says nothing new.
func (r *ClusterUpgradeReconciler) warnDropped(ctx context.Context, url string, g *upgradegraph.Graph) {
	if g == nil {
		return
	}
	dropped := strings.Join(g.Dropped, "\n")
	if dropped == r.droppedWarned {
		return
	}
	r.droppedWarned = dropped
	log := logf.FromContext(ctx)
	if dropped == "" {
		log.Info("the upgrade graph's cluster patches are all read again", "graph", url)
		return
	}
	log.Info("warning: the upgrade graph has cluster patches that cannot be used: they are dropped, offered to no cluster and no target",
		"graph", url, "dropped", g.Dropped)
}

// upgradeBusyForNetwork is upgradeBusy as the network rollout reads it. A
// ClusterUpgrade that itself waits for a network change (the condition
// WaitingForNetwork) is not read as busy nodes: it waits until the network
// is done, so the network may not wait for it, or the undoing of a change
// that nobody confirmed would never run. What a node says of itself (in its
// hop, asked for a sync) still counts.
//
// Nor does a HOLD alone hold the network (clusterupgrade.HoldPhase): the
// request of a held sync, or the cordon of a held hop, still does, as the
// cordon did in v0.7.5.
func upgradeBusyForNetwork(cu *k4allv1alpha1.ClusterUpgrade, nodes []corev1.Node) string {
	if cu != nil && clusterupgrade.WaitsForNetwork(cu.Status) {
		cu = nil
	}
	seen := make([]corev1.Node, len(nodes))
	for i := range nodes {
		seen[i] = nodes[i]
		if nodes[i].Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation] == clusterupgrade.HoldPhase {
			seen[i] = *nodes[i].DeepCopy()
			delete(seen[i].Annotations, k4allv1alpha1.NodeUpgradePhaseAnnotation)
		}
	}
	return upgradeBusy(cu, seen)
}

// syncInWork says what of a manifest sync is in work on nodes, "" when
// nothing (clusterupgrade.SyncInWork): the request of a cluster step, or a
// node in the phase SYNC or HOLD. The node-settings rollout and the network
// rollout start nothing meanwhile (upgradeBusy).
func syncInWork(nodes []corev1.Node) string {
	in := make([]clusterupgrade.Node, 0, len(nodes))
	for i := range nodes {
		in = append(in, decideNode(&nodes[i]))
	}
	return clusterupgrade.SyncInWork(in)
}

// manifestState fills in what Decide reads of the cluster's ReleaseManifest:
//   - ManifestRelease, its spec.osImage.imageTag: the release whose manifest
//     the cluster last synced. "" when there is no ReleaseManifest or it
//     names none;
//   - ManifestHeld, the message of its Ready condition while the release
//     controller holds components, "" otherwise;
//   - ManifestUnsettled, the reason and message of that condition while a
//     component failed or still changes;
//   - Components, those that are not Installed, and ManifestPaused, when
//     their states are from before a hop;
//   - Operator, its status.operator.wentBack, while that is what it asks for
//     or went back from.
func (r *ClusterUpgradeReconciler) manifestState(ctx context.Context, in *clusterupgrade.Input) error {
	first, err := r.releaseManifest(ctx)
	if first == nil || err != nil {
		return err
	}
	if c := meta.FindStatusCondition(first.Status.Conditions, manifestReady); c != nil && c.Status == metav1.ConditionFalse &&
		c.Reason == clusterupgrade.ManifestHeldReason {
		in.ManifestHeld = c.Message
		if in.ManifestHeld == "" {
			in.ManifestHeld = c.Reason
		}
	} else if c != nil && c.Status == metav1.ConditionFalse && clusterupgrade.ManifestUnsettled(c.Reason) {
		in.ManifestUnsettled = strings.TrimSuffix(c.Reason+": "+c.Message, ": ") + unsettledComponents(first)
	}
	if c := meta.FindStatusCondition(first.Status.Conditions, manifestReady); c != nil {
		in.ManifestPaused = c.Status == metav1.ConditionFalse && c.Reason == clusterupgrade.ManifestPausedReason
	}
	if !asksForAnotherOperator(first) {
		in.Operator = wentBack(first)
	}
	in.ManifestRelease = first.Spec.OSImage.ImageTag
	in.Components = clusterupgrade.Components(first.Status.Components)
	return nil
}

// releaseManifest is the cluster's ReleaseManifest, nil when there is none.
// Read past the cache, as the Nodes: the status must not name a cluster patch
// before the manifest says it. A cluster has one ReleaseManifest; of several,
// the first by name counts.
func (r *ClusterUpgradeReconciler) releaseManifest(ctx context.Context) (*k4allv1alpha1.ReleaseManifest, error) {
	list := &k4allv1alpha1.ReleaseManifestList{}
	if err := r.liveReader().List(ctx, list); err != nil {
		return nil, fmt.Errorf("list ReleaseManifests: %w", err)
	}
	var first *k4allv1alpha1.ReleaseManifest
	for i := range list.Items {
		if first == nil || list.Items[i].Name < first.Name {
			first = &list.Items[i]
		}
	}
	return first, nil
}

// wentBack is the update of the operator itself that was taken back, nil when
// there is none.
func wentBack(rm *k4allv1alpha1.ReleaseManifest) *k4allv1alpha1.OperatorWentBack {
	if rm.Status.Operator == nil {
		return nil
	}
	return rm.Status.Operator.WentBack
}

// announceNotInstalled records an Event when a node was cordoned while
// components are not Installed (clusterupgrade.NotInstalled): one for each
// node, at its cordon. previous is the status before.
func (r *ClusterUpgradeReconciler) announceNotInstalled(
	in clusterupgrade.Input, cu *k4allv1alpha1.ClusterUpgrade, previous k4allv1alpha1.ClusterUpgradeStatus,
) {
	note := clusterupgrade.NotInstalled(in, cu.Status)
	if r.Recorder == nil || note == "" {
		return
	}
	started := map[string]*metav1.Time{}
	for _, n := range previous.Nodes {
		started[n.Name] = n.StartedAt
	}
	for _, n := range cu.Status.Nodes {
		if n.StartedAt != nil && !n.StartedAt.Equal(started[n.Name]) {
			r.Recorder.Eventf(cu, nil, corev1.EventTypeWarning, "ComponentsNotInstalled", drainEventAction, "%s",
				eventNote(fmt.Sprintf("the upgrade goes on with node %s, and there are %s", n.Name, note)))
		}
	}
}

// unsettledComponents names the components of rm that failed and those that
// still change, for the message of a cluster step that waits for them: the
// Ready condition says only that there are some. "" when the status names
// none.
func unsettledComponents(rm *k4allv1alpha1.ReleaseManifest) string {
	var failed, changing []string
	for name, c := range rm.Status.Components {
		switch c.State {
		case k4allv1alpha1.ComponentStateFailed:
			failed = append(failed, name)
		case k4allv1alpha1.ComponentStatePending, k4allv1alpha1.ComponentStateInstalling, k4allv1alpha1.ComponentStateUpgrading,
			k4allv1alpha1.ComponentStateUninstalling:
			changing = append(changing, name)
		}
	}
	sort.Strings(failed)
	sort.Strings(changing)
	var parts []string
	if len(failed) > 0 {
		parts = append(parts, "failed: "+strings.Join(failed, ", "))
	}
	if len(changing) > 0 {
		parts = append(parts, "still changing: "+strings.Join(changing, ", "))
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, "; ") + ")"
}

// manifestReady is the type of a ReleaseManifest's Ready condition
// (engine.SetReadyCondition).
const manifestReady = "Ready"

// requeueAfter is how soon to look again. Node changes trigger a reconcile
// anyway; the drain and the graph need polling.
func requeueAfter(status k4allv1alpha1.ClusterUpgradeStatus) time.Duration {
	for _, n := range status.Nodes {
		if n.Phase == k4allv1alpha1.NodeUpgradeDraining {
			return 10 * time.Second
		}
	}
	if status.Phase == k4allv1alpha1.ClusterUpgradeProgressing {
		return 30 * time.Second
	}
	// A record whose change is awaited, or being put back, is looked at
	// again as often as a node held (paused, or stopped, too).
	for _, rec := range status.Remediations {
		if rec.Phase == k4allv1alpha1.RemediationApplying || rec.Phase == k4allv1alpha1.RemediationRestoring {
			return 30 * time.Second
		}
	}
	return 10 * time.Minute
}

// drainer drains with this reconciler's clients.
func (r *ClusterUpgradeReconciler) drainer() drainer {
	return drainer{Client: r.Client, APIReader: r.liveReader(), Self: r.Self}
}

// liveReader reads past the cache: the ClusterUpgrade, the Nodes
// (NodeLock), the pods of a node and the remediation targets.
func (r *ClusterUpgradeReconciler) liveReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *ClusterUpgradeReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// decideNode is a Node as Decide reads it.
func decideNode(n *corev1.Node) clusterupgrade.Node {
	_, controlPlane := n.Labels["node-role.kubernetes.io/control-plane"]
	isExternal, annotations := external.Is(n), n.Annotations
	if !isExternal && annotations[k4allv1alpha1.NodeTypeAnnotation] == k4allv1alpha1.NodeTypeExternal {
		// It was external until now: the operator wrote these two
		// (markExternal), and the node has reported nothing.
		annotations = maps.Clone(annotations)
		delete(annotations, k4allv1alpha1.NodeTypeAnnotation)
		delete(annotations, k4allv1alpha1.NodeReleaseAnnotation)
	}
	return clusterupgrade.Node{
		External: isExternal,
		Name:     n.Name, Annotations: annotations, Ready: nodeReady(n), Unschedulable: n.Spec.Unschedulable,
		ControlPlane: controlPlane, Deleting: n.DeletionTimestamp != nil,
		KubeletVersion: n.Status.NodeInfo.KubeletVersion,
	}
}

// markExternal writes on each external node the node-type external and, in
// place of the k4all-upgrade that does not run there, release: the oldest one
// of the k4all nodes, all the time, so it is there when a cluster patch is
// asked for, by the operator or on a node. The two go from a node that is no
// longer taken for external. Decide reads neither (externalAside, decideNode).
func (r *ClusterUpgradeReconciler) markExternal(ctx context.Context, nodes []corev1.Node, release string) error {
	for i := range nodes {
		n, want := &nodes[i], map[string]string{}
		switch {
		case external.Is(n):
			want[k4allv1alpha1.NodeTypeAnnotation] = k4allv1alpha1.NodeTypeExternal
			if release != "" {
				want[k4allv1alpha1.NodeReleaseAnnotation] = release
			}
		case n.Annotations[k4allv1alpha1.NodeTypeAnnotation] == k4allv1alpha1.NodeTypeExternal:
			want[k4allv1alpha1.NodeTypeAnnotation], want[k4allv1alpha1.NodeReleaseAnnotation] = "", ""
		}
		change := map[string]interface{}{}
		for key, value := range want {
			if value == n.Annotations[key] {
				continue
			}
			if change[key] = value; value == "" {
				change[key] = nil // a merge patch removes it
			}
		}
		if len(change) == 0 {
			continue
		}
		if err := r.patchNode(ctx, n.Name, map[string]interface{}{"metadata": map[string]interface{}{"annotations": change}}); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("mark the external node %s: %w", n.Name, err)
		}
	}
	return nil
}

func nodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// run applies one action of Decide to its Node, and TryOperator and ForgetTries
// to the ReleaseManifest. target is the request it was decided for,
// spec.targetRelease.
func (r *ClusterUpgradeReconciler) run(ctx context.Context, a clusterupgrade.Action, target string) error {
	switch a.Kind {
	case clusterupgrade.TryOperator:
		return r.allowTry(ctx, a.Release, retryOperator(a.Release, a.Try))
	case clusterupgrade.ForgetTries:
		return r.allowTry(ctx, a.Release, a.Release)
	case clusterupgrade.Cordon:
		node := &corev1.Node{}
		if err := r.Get(ctx, types.NamespacedName{Name: a.Node}, node); err != nil {
			return err
		}
		// A node the admin had cordoned keeps its cordon after the hop.
		mark := k4allv1alpha1.NodeCordonedByOperator
		if node.Spec.Unschedulable {
			mark = k4allv1alpha1.NodeCordonedAlready
		}
		return r.patchNode(ctx, a.Node, map[string]interface{}{
			"metadata": map[string]interface{}{
				"annotations": map[string]interface{}{k4allv1alpha1.NodeUpgradeCordonedAnnotation: mark},
				"labels":      map[string]interface{}{clusterupgrade.DrainingLabel: "true"},
			},
			"spec": map[string]interface{}{"unschedulable": true},
		})
	case clusterupgrade.AskDownload, clusterupgrade.ForgetDownload:
		var release interface{}
		if a.Kind == clusterupgrade.AskDownload {
			release = a.Release
		}
		return r.patchNode(ctx, a.Node, map[string]interface{}{
			"metadata": map[string]interface{}{"annotations": map[string]interface{}{
				k4allv1alpha1.NodeUpgradeDownloadAnnotation:      release,
				k4allv1alpha1.NodeUpgradeDownloadStateAnnotation: nil, // of an earlier request
			}},
		})
	case clusterupgrade.Evict:
		_, err := r.drainer().evict(ctx, a.Pods, nil)
		return err
	case clusterupgrade.Uncordon:
		// From here a cordon on the node is the admin's: Finish leaves it.
		return r.patchNode(ctx, a.Node, map[string]interface{}{
			"metadata": map[string]interface{}{
				"annotations": map[string]interface{}{k4allv1alpha1.NodeUpgradeCordonedAnnotation: k4allv1alpha1.NodeCordonReleased},
				"labels":      map[string]interface{}{clusterupgrade.DrainingLabel: nil},
			},
			"spec": map[string]interface{}{"unschedulable": false},
		})
	case clusterupgrade.SetTarget:
		return r.patchNode(ctx, a.Node, map[string]interface{}{
			"metadata": map[string]interface{}{"annotations": map[string]interface{}{
				k4allv1alpha1.NodeUpgradeTargetAnnotation: a.Release,
				k4allv1alpha1.NodeUpgradeAskedAnnotation:  clusterupgrade.Asked(a.Release, target),
				// The hop takes over the image that is there.
				k4allv1alpha1.NodeUpgradeDownloadAnnotation:      nil,
				k4allv1alpha1.NodeUpgradeDownloadStateAnnotation: nil,
			}},
		})
	case clusterupgrade.Finish:
		node := &corev1.Node{}
		if err := r.Get(ctx, types.NamespacedName{Name: a.Node}, node); err != nil {
			return err
		}
		annotations := map[string]interface{}{
			k4allv1alpha1.NodeUpgradeCordonedAnnotation: nil,
			k4allv1alpha1.NodeUpgradeTargetAnnotation:   nil,
			k4allv1alpha1.NodeUpgradeDoneAnnotation:     nil,
			// Of a drain that a Stop ended.
			k4allv1alpha1.NodeUpgradeDownloadAnnotation:      nil,
			k4allv1alpha1.NodeUpgradeDownloadStateAnnotation: nil,
		}
		if !a.KeepAsked {
			annotations[k4allv1alpha1.NodeUpgradeAskedAnnotation] = nil
		}
		patch := map[string]interface{}{
			"metadata": map[string]interface{}{
				"annotations": annotations,
				// Also from a cordon that stays (the admin's): the drain is over.
				"labels": map[string]interface{}{clusterupgrade.DrainingLabel: nil},
			},
		}
		if node.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] == k4allv1alpha1.NodeCordonedByOperator {
			patch["spec"] = map[string]interface{}{"unschedulable": false}
		}
		return r.patchNode(ctx, a.Node, patch)
	case clusterupgrade.ClearRequest:
		// The node of a cluster step was not cordoned, marked or labeled:
		// only the request and its answer go.
		return r.patchNode(ctx, a.Node, map[string]interface{}{
			"metadata": map[string]interface{}{"annotations": map[string]interface{}{
				k4allv1alpha1.NodeUpgradeTargetAnnotation: nil,
				k4allv1alpha1.NodeUpgradeDoneAnnotation:   nil,
				k4allv1alpha1.NodeUpgradeAskedAnnotation:  nil,
			}},
		})
	case clusterupgrade.NoteAsked:
		return r.patchNode(ctx, a.Node, map[string]interface{}{
			"metadata": map[string]interface{}{"annotations": map[string]interface{}{
				k4allv1alpha1.NodeUpgradeAskedAnnotation: clusterupgrade.Asked(a.Release, target),
			}},
		})
	case clusterupgrade.ForgetAsked:
		return r.patchNode(ctx, a.Node, map[string]interface{}{
			"metadata": map[string]interface{}{"annotations": map[string]interface{}{k4allv1alpha1.NodeUpgradeAskedAnnotation: nil}},
		})
	}
	return fmt.Errorf("unknown action %q", a.Kind)
}

// allowTry tells the release controller to start a try of the operator's version
// failed, or at zero: value is for RetryOperatorAnnotation. A person's word to
// start at zero that it has not read yet stays: the next try does not take its
// place, and a retry here does not take the place of the word that asks nothing.
func (r *ClusterUpgradeReconciler) allowTry(ctx context.Context, failed, value string) error {
	rm, err := r.releaseManifest(ctx)
	if rm == nil || err != nil {
		return err
	}
	unread := rm.Annotations[RetryOperatorAnnotation]
	if value != failed && (version.Same(unread, failed) || unread == retryOperator(failed, 0)) {
		return nil
	}
	base := rm.DeepCopy()
	metav1.SetMetaDataAnnotation(&rm.ObjectMeta, RetryOperatorAnnotation, value)
	return r.Patch(ctx, rm, client.MergeFrom(base))
}

func (r *ClusterUpgradeReconciler) patchNode(ctx context.Context, name string, patch map[string]interface{}) error {
	data, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	return r.Patch(ctx, node, client.RawPatch(types.MergePatchType, data))
}

// SetupWithManager sets up the controller with the Manager. Every Node
// change reaches the ClusterUpgrade, as k4all-upgrade reports through the
// Node annotations, and so does every change of a ReleaseManifest's spec, and
// of the proxy that the graph is read through.
func (r *ClusterUpgradeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	toUpgrade := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: k4allv1alpha1.ClusterUpgradeName}}}
	})
	// Not the ClusterUpgrade's own status writes (each check changes
	// status.readiness), nor the drain-readiness annotation it writes on
	// the Nodes: either would start the next check at once.
	return ctrl.NewControllerManagedBy(mgr).
		For(&k4allv1alpha1.ClusterUpgrade{}, builder.WithPredicates(
			predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}))).
		Watches(&corev1.Node{}, toUpgrade, builder.WithPredicates(predicate.Funcs{
			UpdateFunc: func(e event.UpdateEvent) bool { return !onlyDrainReadinessChanged(e.ObjectOld, e.ObjectNew) },
		})).
		// The cluster's release is the ReleaseManifest's imageTag: a sync
		// moves it, and the status follows at once. So it does when the
		// operator's own update is taken back.
		Watches(&k4allv1alpha1.ReleaseManifest{}, toUpgrade, builder.WithPredicates(
			predicate.Or(predicate.GenerationChangedPredicate{}, wentBackChange))).
		Watches(&k4allv1alpha1.ClusterConfig{}, toUpgrade, builder.WithPredicates(proxyChange)).
		Named("clusterupgrade").
		Complete(r)
}

// wentBackChange passes a change of what the ReleaseManifest says of a way
// back of the operator's own update, and of its tries.
var wentBackChange = predicate.Funcs{
	CreateFunc:  func(event.CreateEvent) bool { return false },
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
	UpdateFunc: func(e event.UpdateEvent) bool {
		before, okBefore := e.ObjectOld.(*k4allv1alpha1.ReleaseManifest)
		after, okAfter := e.ObjectNew.(*k4allv1alpha1.ReleaseManifest)
		return okBefore && okAfter && !equality.Semantic.DeepEqual(wentBack(before), wentBack(after))
	},
}

// proxyChange passes a change of the ClusterConfig's proxy, and nothing else
// of it: a graph that could not be read is read again at once.
var proxyChange = predicate.Funcs{
	CreateFunc:  func(event.CreateEvent) bool { return false },
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
	UpdateFunc: func(e event.UpdateEvent) bool {
		before, okBefore := e.ObjectOld.(*k4allv1alpha1.ClusterConfig)
		after, okAfter := e.ObjectNew.(*k4allv1alpha1.ClusterConfig)
		return okBefore && okAfter && !equality.Semantic.DeepEqual(before.Spec.Proxy, after.Spec.Proxy)
	},
}
