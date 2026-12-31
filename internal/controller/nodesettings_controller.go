package controller

import (
	"context"
	"encoding/json"
	"fmt"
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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/drain"
	"github.com/gpillon/k4all-operator/internal/nodesettings"
	"github.com/gpillon/k4all-operator/internal/readiness"
	"github.com/gpillon/k4all-operator/internal/remediation"
)

// kube-system/kubelet-config, kubeadm's KubeletConfiguration for every node:
// the joining ones get it, `kubeadm upgrade` keeps it.
const (
	kubeletConfigNamespace = "kube-system"
	kubeletConfigName      = "kubelet-config"
	kubeletConfigKey       = "kubelet"
)

// calicoCNI is spec.networking.cni.type with Calico.
const calicoCNI = "calico"

// k4allFieldManager is the field manager of everything k4all owns (spec §4 R3).
const k4allFieldManager = "k4all-operator"

// NodeSettingsReconciler rolls spec.nodes of the ClusterConfig out (k4all#60):
// it writes the kubelet fields k4all owns into kube-system/kubelet-config and
// takes the nodes one at a time (nodesettings.Decide), sharing NodeLock with
// the ClusterUpgrade: neither starts a node while the other has one. Each
// node's k4all-upgrade agent applies the settings (ADR-0006).
type NodeSettingsReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// APIReader reads the Nodes, kubelet-config and the pods of a node past
	// the cache.
	APIReader client.Reader
	// Self is the operator's own pod (k4all#97): its node goes last, and its
	// drain ends with the operator evicting itself.
	Self types.NamespacedName
	// Lock is shared with the ClusterUpgrade.
	Lock *NodeLock
	// Recorder writes the Events of the rollout's drain blockers and
	// remediations (events.k8s.io/v1), on the ClusterConfig and on each
	// object; none when nil.
	Recorder events.EventRecorder
	// Now is time.Now unless a test sets it.
	Now func() time.Time

	// selfEvictTried is the node whose drain evicted the operator's pod once.
	selfEvictTried string
	// restoreStarted is when each record being restored was put back: its
	// restoredWhen is awaited from then (after a restart, from the first
	// reconcile that sees it).
	restoreStarted map[string]metav1.Time
}

// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=clusterconfigs,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=clusterconfigs/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=clusterupgrades,verbs=get;list;watch
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=networkbridges;clusternetworks,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods/eviction,verbs=create
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

// Reconcile moves the node-settings rollout one step on. Before the step of
// a node that drains it checks that node's readiness, with dry-run
// evictions; a finding that blocks holds the node, not cordoned, unless an
// answer lets it go or a remediation is applied for it (Decide). The
// rollout's remediation records are read back from their targets at every
// reconcile, and put back once the node has its settings. The retry and
// retry-remediation annotations on the ClusterConfig try its failed fixes
// again; they go once a reconcile that read them wrote its status.
func (r *NodeSettingsReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	config, err := r.clusterConfig(ctx)
	if err != nil || config == nil || config.Name != req.Name {
		return ctrl.Result{}, err
	}

	unlock := r.Lock.lock()
	defer unlock()
	if r.Lock.left() {
		return ctrl.Result{RequeueAfter: leavingRequeue}, nil
	}
	in, cm, err := r.input(ctx, config)
	if err != nil {
		return ctrl.Result{}, err
	}
	d := r.drainer()
	m := r.remediator(in)
	plan, check, err := r.readinessAndRecords(ctx, d, m, config, &in)
	if err != nil {
		return ctrl.Result{}, err
	}
	result := nodesettings.Decide(in)
	checks, conflict, err := r.runActions(ctx, d, m, cm, in, plan, check, &result)
	if err != nil {
		return ctrl.Result{}, err
	}
	if conflict { // kubeadm or someone wrote kubelet-config meanwhile, or a network change began
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	if err := r.writeStatus(ctx, config.Name, result); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, fmt.Errorf("patch ClusterConfig status: %w", err)
	}
	previous := config.Status.Nodes
	if previous == nil {
		previous = &k4allv1alpha1.NodesStatus{}
	}
	current := result.Status
	if current == nil {
		current = &k4allv1alpha1.NodesStatus{}
	}
	announceBlockers(r.Recorder, config, rolloutBlockers(previous), rolloutBlockers(current), checks)
	announceRemediations(ctx, r.Recorder, m.act, config, previous.Remediations, current.Remediations)
	recordActiveRemediations(rolloutOperation, current.Remediations)
	var asked []string
	for _, name := range []string{k4allv1alpha1.ClusterUpgradeRetryAnnotation, k4allv1alpha1.ClusterUpgradeRetryRemediationAnnotation} {
		if _, ok := config.Annotations[name]; ok {
			asked = append(asked, name)
		}
	}
	if err := removeAnnotations(ctx, r.Client, config, asked); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: putBackSoon(settingsRequeue(result.Status), previous.Remediations, current.Remediations)}, nil
}

// readinessAndRecords completes in with the rollout's records, read back
// from their targets, and this reconcile's readiness check (nil when none
// is due), with what the records' conditions say on it. The ClusterUpgrade's
// records are its own: while one is on its target no step starts, the two
// never run together.
func (r *NodeSettingsReconciler) readinessAndRecords(ctx context.Context, d drainer, m remediator, config *k4allv1alpha1.ClusterConfig,
	in *nodesettings.Input) (nodesettings.ReadinessPlan, *readinessCheck, error) {
	approvals := remediation.RolloutApprovals(nodeRolloutApprovals(config), nodesettings.FromSpec(config.Spec.Nodes).Hash())
	records, upgrade, err := m.read(ctx, previousRecords(config), approvals, func(hop string) bool { return !remediation.UpgradeHop(hop) })
	if err != nil {
		return nodesettings.ReadinessPlan{}, nil, err
	}
	in.Records = records
	if busy := othersBusy(upgrade); busy != "" && in.UpgradeBusy == "" {
		in.UpgradeBusy = "it has changes to put back (" + busy + "): it does once that node is done with its hop; " +
			"if its restore failed (ClusterUpgrade RestoreFailed), fix the cause, then annotate the ClusterUpgrade with " +
			k4allv1alpha1.ClusterUpgradeRetryAnnotation
	}
	plan := nodesettings.PlanReadiness(*in)
	check, err := r.readinessCheck(ctx, d, *in, plan, m.needFacts(in.Records))
	if err != nil {
		return plan, nil, err
	}
	if check != nil {
		in.Readiness = check.res
	}
	return plan, check, m.observe(ctx, in.Records, check)
}

// runActions runs Decide's actions, actions first: the status must never
// claim a step the Nodes do not show. It notes in result the evictions
// refused and what the remediations did, and returns the checks it ran, and
// whether kubelet-config changed since it was read (a conflict: the next
// reconcile starts over).
//
// Before it starts a node it reads the network once more, as an upgrade does
// (ClusterUpgradeReconciler.runActions): the readiness check took its time.
// And again at the start itself, when it wrote something before: a change that
// began meanwhile has the next reconcile start over too.
func (r *NodeSettingsReconciler) runActions(ctx context.Context, d drainer, m remediator, cm *corev1.ConfigMap, in nodesettings.Input,
	plan nodesettings.ReadinessPlan, check *readinessCheck, result *nodesettings.Result) ([]*readinessCheck, bool, error) {
	log := logf.FromContext(ctx)
	checks := []*readinessCheck{check}
	if slices.ContainsFunc(result.Actions, func(a nodesettings.Action) bool { return a.Kind == nodesettings.Start }) {
		var err error
		if in.NetworkBusy, in.AgentRestart, err = r.networkBusy(ctx); err != nil {
			return checks, false, err
		}
		if in.NetworkBusy != "" || in.AgentRestart != "" {
			*result = nodesettings.Decide(in)
		}
	}
	// live is a check of node: this reconcile's, or one of it now (no dry
	// run), for the facts of an answer given while it drains (the budget's
	// pods there, for PDBRelax) and to read refused evictions (a denial a
	// rule expects is no blocker).
	live := func(node string) (*readinessCheck, error) {
		if check != nil && check.res.Node(node) != nil {
			return check, nil
		}
		c, err := d.check(ctx, nil, readiness.Options{Order: []string{node}, Done: plan.Done, Now: in.Now, Stay: true})
		if err == nil {
			checks, check = append(checks, c), c
		}
		return c, err
	}
	for i, a := range result.Actions {
		if a.Kind == nodesettings.Start && i > 0 {
			if busy, restart, err := r.networkBusy(ctx); err != nil || busy != "" || restart != "" {
				return checks, err == nil, err
			}
		}
		log.Info("node settings step", "action", a.Kind, "node", a.Node, "hash", a.Hash)
		switch a.Kind {
		case nodesettings.ApplyRemediation:
			c, err := live(a.Node)
			if err != nil {
				return checks, false, err
			}
			m.run(ctx, c, *a.Remediation, true, rolloutNotes{result}, in.Records)
		case nodesettings.RestoreRemediation:
			m.run(ctx, check, *a.Remediation, false, rolloutNotes{result}, in.Records)
		case nodesettings.Evict:
			refused, err := d.evictions(ctx, a.Pods, in.Pods[a.Node])
			if err != nil {
				return checks, false, fmt.Errorf("%s %s: %w", a.Kind, a.Node, err)
			}
			var blockers []k4allv1alpha1.Finding
			if len(refused) > 0 {
				c, err := live(a.Node)
				if err != nil {
					return checks, false, err
				}
				blockers = c.res.EvictionRefused(a.Node, refused, c.rules)
			}
			nodesettings.NoteRefusedEvictions(result, a.Node, drain.Causes(refused), blockers)
		case nodesettings.EvictSelf:
			r.selfEvictTried = a.Node
			if evictSelf(ctx, d, a.Pods) {
				r.Lock.leave()
			}
		case nodesettings.WriteConfig:
			if err := r.writeConfig(ctx, cm, a); err != nil {
				if apierrors.IsConflict(err) {
					return checks, true, nil
				}
				return checks, false, fmt.Errorf("write %s/%s: %w", kubeletConfigNamespace, kubeletConfigName, err)
			}
		default:
			if err := r.patchNode(ctx, a.Node, nodePatch(a)); err != nil {
				return checks, false, fmt.Errorf("%s %s: %w", a.Kind, a.Node, err)
			}
		}
	}
	return checks, false, nil
}

// previousRecords are the rollout's records the ClusterConfig's status has.
func previousRecords(config *k4allv1alpha1.ClusterConfig) []k4allv1alpha1.RemediationRecordStatus {
	if config.Status.Nodes == nil {
		return nil
	}
	return config.Status.Nodes.Remediations
}

// nodeRolloutApprovals are spec.nodes.rollout.approvals.
func nodeRolloutApprovals(config *k4allv1alpha1.ClusterConfig) []k4allv1alpha1.NodeRolloutApproval {
	if config.Spec.Nodes == nil || config.Spec.Nodes.Rollout == nil {
		return nil
	}
	return config.Spec.Nodes.Rollout.Approvals
}

// rolloutBlockers are the blockers of status, by node.
func rolloutBlockers(status *k4allv1alpha1.NodesStatus) []nodeBlockers {
	out := make([]nodeBlockers, 0, len(status.PerNode))
	for _, n := range status.PerNode {
		out = append(out, nodeBlockers{node: n.Name, blockers: n.Blockers})
	}
	return out
}

// readinessCheck runs the readiness check this reconcile needs, nil when
// none is due: before the step of the next node that drains (with a
// dry-run eviction of each of its pods), and while a remediation record's
// conditions are awaited (facts; no dry run). The rollout keeps no report:
// it checks no node but these.
func (r *NodeSettingsReconciler) readinessCheck(ctx context.Context, d drainer, in nodesettings.Input,
	plan nodesettings.ReadinessPlan, facts bool) (*readinessCheck, error) {
	switch {
	case plan.Next != "":
		return d.check(ctx, []string{plan.Next}, readiness.Options{Order: []string{plan.Next}, Done: plan.Done,
			Now: in.Now, NoReboot: plan.NoReboot, Stay: true})
	case facts:
		return d.check(ctx, nil, readiness.Options{Done: plan.Done, Now: in.Now, Stay: true})
	}
	return nil, nil
}

// remediator runs the rollout's records with this reconciler's clients.
func (r *NodeSettingsReconciler) remediator(in nodesettings.Input) remediator {
	if r.restoreStarted == nil {
		r.restoreStarted = map[string]metav1.Time{}
	}
	return remediator{act: remediation.Actuator{Client: r.Client, Reader: r.reader()}, catalog: in.Catalog, now: in.Now,
		done: func(node, hop string) bool { return nodesettings.NodeDone(in.Nodes, node, hop) }, started: r.restoreStarted}
}

// rolloutNotes note in the rollout's result what a record's action did.
type rolloutNotes struct{ result *nodesettings.Result }

func (n rolloutNotes) noteRecord(id string, phase k4allv1alpha1.RemediationPhase, message string) {
	nodesettings.NoteRecord(n.result, id, phase, message)
}

func (n rolloutNotes) applyFailed(id, why string) {
	nodesettings.NoteRemediationFailed(n.result, id, why)
}

func (n rolloutNotes) restoreFailed(id, why string) {
	nodesettings.NoteRestoreFailed(n.result, id, why)
}

func (n rolloutNotes) dropRecord(id string) { nodesettings.DropRecord(n.result, id) }

// clusterConfig is the cluster's ClusterConfig, the first by name as the
// ReleaseReconciler takes it; nil when there is none.
func (r *NodeSettingsReconciler) clusterConfig(ctx context.Context) (*k4allv1alpha1.ClusterConfig, error) {
	list := &k4allv1alpha1.ClusterConfigList{}
	if err := r.List(ctx, list); err != nil {
		return nil, fmt.Errorf("list ClusterConfigs: %w", err)
	}
	if len(list.Items) == 0 {
		return nil, nil
	}
	sort.Slice(list.Items, func(i, j int) bool { return list.Items[i].Name < list.Items[j].Name })
	return &list.Items[0], nil
}

// input reads what Decide needs, but the records and the readiness check,
// and kubelet-config (nil when missing) for the write.
func (r *NodeSettingsReconciler) input(ctx context.Context, config *k4allv1alpha1.ClusterConfig) (nodesettings.Input, *corev1.ConfigMap, error) {
	log := logf.FromContext(ctx)
	in := nodesettings.Input{Spec: config.Spec.Nodes, Now: r.now(), Generation: config.Generation, Pods: map[string][]drain.Pod{},
		Previous: config.Status.Nodes, ApprovedAt: fieldChangedAt(config, "spec", "nodes", "rollout", "approvals")}
	_, in.Retry = config.Annotations[k4allv1alpha1.ClusterUpgradeRetryAnnotation]
	in.RetryRecords = recordIDs(config.Annotations[k4allv1alpha1.ClusterUpgradeRetryRemediationAnnotation])
	if rules, err := readiness.Builtin(); err == nil {
		in.Catalog = rules
	}
	nodeList := &corev1.NodeList{}
	if err := r.reader().List(ctx, nodeList); err != nil {
		return in, nil, fmt.Errorf("list nodes: %w", err)
	}
	d := r.drainer()
	desired := nodesettings.FromSpec(config.Spec.Nodes)
	inStep := ""
	for i := range nodeList.Items {
		n := &nodeList.Items[i]
		node := nodesettings.Node{
			Name: n.Name, Annotations: n.Annotations, Ready: nodeReady(n), Unschedulable: n.Spec.Unschedulable,
			CPUs: n.Status.Capacity.Cpu().Value(), Memory: n.Status.Capacity.Memory().Value(), PodCIDR: n.Spec.PodCIDR,
			Room: roomOf(n),
		}
		// A retry gives a rolled back node its settings again: it is Pending then.
		if in.Retry || nodesettings.Pending(node, desired) {
			pods, err := d.podsOn(ctx, n.Name)
			if err != nil {
				return in, nil, err
			}
			kept, err := d.staying(ctx, nodeList.Items, n.Name, in.Now)
			if err != nil {
				return in, nil, err
			}
			node.Load, node.Stays = loadOf(pods, kept)
			node.Keeps = len(kept) > 0
		}
		in.Nodes = append(in.Nodes, node)
		if _, ok := n.Annotations[nodesettings.StepAnnotation]; ok {
			inStep = n.Name
			pods, err := d.pods(ctx, n.Name)
			if err != nil {
				return in, nil, err
			}
			if err := d.markStaying(ctx, nodeList.Items, n.Name, pods, in.Now); err != nil {
				return in, nil, err
			}
			in.Pods[n.Name] = pods
		}
	}

	cm := &corev1.ConfigMap{}
	err := r.reader().Get(ctx, types.NamespacedName{Namespace: kubeletConfigNamespace, Name: kubeletConfigName}, cm)
	switch {
	case apierrors.IsNotFound(err):
		in.KubeletConfigMissing, cm = true, nil
	case err != nil:
		return in, nil, fmt.Errorf("read %s/%s: %w", kubeletConfigNamespace, kubeletConfigName, err)
	default:
		in.KubeletConfig = cm.Data[kubeletConfigKey]
		if text, ok := cm.Annotations[nodesettings.ConfigMapAnnotation]; ok {
			if in.Record, err = nodesettings.ParseRecord(text); err != nil {
				// What k4all owned, and what was there before it, is lost:
				// a cleared field is left as it is, and every node is taken
				// as having anything (drain-reboot).
				log.Error(err, "kubelet-config annotation unreadable: it is written again")
				in.Record = nil
			}
		}
	}

	cu := &k4allv1alpha1.ClusterUpgrade{}
	if err := r.Get(ctx, types.NamespacedName{Name: k4allv1alpha1.ClusterUpgradeName}, cu); apierrors.IsNotFound(err) {
		cu = nil
	} else if err != nil {
		return in, nil, fmt.Errorf("read ClusterUpgrade %s: %w", k4allv1alpha1.ClusterUpgradeName, err)
	}
	in.UpgradeBusy = upgradeBusy(cu, nodeList.Items)
	if in.NetworkBusy, in.AgentRestart, err = r.networkBusy(ctx); err != nil {
		return in, nil, err
	}
	if in.JoinBusy, err = controlPlaneJoins(ctx, r.reader(), r.Self.Namespace, nodeList.Items, in.Now); err != nil {
		return in, nil, err
	}
	in.Drain = clusterupgrade.DrainSettings(k4allv1alpha1.ClusterUpgradeSpec{})
	if cu != nil {
		in.Drain = clusterupgrade.DrainSettings(cu.Spec)
	}

	if config.Spec.Nodes != nil && config.Spec.Nodes.Kubelet != nil && config.Spec.Nodes.Kubelet.MaxPods != nil {
		if in.PodNetwork, err = r.podNetwork(ctx, config); err != nil {
			return in, nil, err
		}
	}
	if in.UnhealthyPDBs, err = d.unhealthyPDBs(ctx); err != nil {
		return in, nil, err
	}
	if in.Self = d.self(ctx); in.Self != nil && readiness.OnlyControlPlane(nodeList.Items, in.Self.Node) {
		in.Self.Stays = apiHere
	}
	if r.selfEvictTried != inStep {
		r.selfEvictTried = ""
	}
	in.SelfEvictTried = inStep != "" && r.selfEvictTried == inStep
	return in, cm, nil
}

// networkBusy names the NetworkBridge or ClusterNetwork in the middle of a
// change (clusterupgrade.NetworkBusyForSettings), or else the node whose Cilium
// agent k4all restarts for one (restart), "" when there is none.
func (r *NodeSettingsReconciler) networkBusy(ctx context.Context) (busy, restart string, err error) {
	objects, err := liveNetworkObjects(ctx, r.reader())
	if err != nil {
		return "", "", err
	}
	if busy = clusterupgrade.NetworkBusyForSettings(objects); busy != "" {
		return busy, "", nil
	}
	restart, err = agentRestartHolds(ctx, r.reader(), "the node settings wait")
	return "", restart, err
}

// upgradeBusy says what of an upgrade keeps a node-settings step from
// starting: a ClusterUpgrade in progress or paused, a node in its hop (also
// one run by hand: the upgrade-in-progress pause gate), or the sync of a
// release manifest in work (syncInWork: a cluster patch, k4all#300). ""
// when nothing.
func upgradeBusy(cu *k4allv1alpha1.ClusterUpgrade, nodes []corev1.Node) string {
	for _, n := range nodes {
		if hop := n.Annotations[UpgradeInProgressAnnotation]; hop != "" {
			return fmt.Sprintf("node %s runs the hop %s", n.Name, hop)
		}
		if n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != "" {
			return fmt.Sprintf("node %s is in its upgrade hop", n.Name)
		}
	}
	if busy := syncInWork(nodes); busy != "" {
		return busy
	}
	if cu != nil && (cu.Status.Phase == k4allv1alpha1.ClusterUpgradeProgressing || cu.Status.Phase == k4allv1alpha1.ClusterUpgradePaused) {
		return fmt.Sprintf("the ClusterUpgrade to %s is %s", cu.Spec.TargetRelease, strings.ToLower(string(cu.Status.Phase)))
	}
	return ""
}

// podNetwork is how the nodes get pod addresses, for the maxPods check:
// Cilium's cluster-pool mask (kube-system/cilium-config), on-demand blocks
// with Calico, or each node's spec.podCIDR.
func (r *NodeSettingsReconciler) podNetwork(ctx context.Context, config *k4allv1alpha1.ClusterConfig) (nodesettings.PodNetwork, error) {
	switch runningCNI(config) {
	case calicoCNI:
		return nodesettings.PodNetwork{Unlimited: true}, nil
	case ciliumCNI:
		ipam, err := hooks.ReadCiliumIPAM(ctx, r.reader(), "", config.Spec)
		if err != nil {
			return nodesettings.PodNetwork{}, err
		}
		if ipam.Mode == "cluster-pool" && ipam.MaskSize > 0 {
			return nodesettings.PodNetwork{MaskSize: ipam.MaskSize, Source: "Cilium's cluster-pool"}, nil
		}
	}
	return nodesettings.PodNetwork{Source: "the node's spec.podCIDR"}, nil
}

// writeConfig patches kubelet-config, as read for this reconcile: a write by
// kubeadm meanwhile is a conflict, and the next reconcile starts over.
func (r *NodeSettingsReconciler) writeConfig(ctx context.Context, cm *corev1.ConfigMap, a nodesettings.Action) error {
	if cm == nil {
		return fmt.Errorf("not found")
	}
	base := cm.DeepCopy()
	if a.KubeletConfig != "" {
		if cm.Data == nil {
			cm.Data = map[string]string{}
		}
		cm.Data[kubeletConfigKey] = a.KubeletConfig
	}
	if a.Record != nil {
		if cm.Annotations == nil {
			cm.Annotations = map[string]string{}
		}
		cm.Annotations[nodesettings.ConfigMapAnnotation] = a.Record.Encode()
	}
	return r.Patch(ctx, cm, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}), client.FieldOwner(k4allFieldManager))
}

// nodePatch is the merge patch of a Node action.
func nodePatch(a nodesettings.Action) map[string]interface{} {
	annotations := map[string]interface{}{}
	labels := map[string]interface{}{}
	spec := map[string]interface{}{}
	switch a.Kind {
	case nodesettings.Start, nodesettings.UpdateStep:
		annotations[nodesettings.StepAnnotation] = a.Step.Encode()
		if a.Kind == nodesettings.Start && a.Step.Class.Drains() {
			labels[drain.Label] = "true"
			if a.Step.Cordon == nodesettings.CordonByK4all {
				spec["unschedulable"] = true
			}
		}
	case nodesettings.SetTarget:
		annotations[nodesettings.TargetAnnotation] = a.Hash
	case nodesettings.TryAgain:
		annotations[nodesettings.TargetAnnotation] = nil
		annotations[nodesettings.AppliedAnnotation] = nodesettings.AppliedUnknown
		annotations[nodesettings.MessageAnnotation] = nil
	case nodesettings.Finish, nodesettings.LetGo:
		annotations[nodesettings.StepAnnotation] = nil
		if a.Step.Class.Drains() {
			labels[drain.Label] = nil
		}
		if a.Step.Cordon == nodesettings.CordonByK4all {
			spec["unschedulable"] = false
		}
		if a.Kind == nodesettings.LetGo {
			annotations[nodesettings.MessageAnnotation] = nil
			annotations[nodesettings.TargetAnnotation] = nil
			if a.Target != "" {
				annotations[nodesettings.TargetAnnotation] = a.Target
			}
		}
	}
	patch := map[string]interface{}{"metadata": map[string]interface{}{"annotations": annotations}}
	if len(labels) > 0 {
		patch["metadata"].(map[string]interface{})["labels"] = labels
	}
	if len(spec) > 0 {
		patch["spec"] = spec
	}
	return patch
}

func (r *NodeSettingsReconciler) patchNode(ctx context.Context, name string, patch map[string]interface{}) error {
	data, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	return r.Patch(ctx, node, client.RawPatch(types.MergePatchType, data), client.FieldOwner(k4allFieldManager))
}

// writeStatus sets status.nodes and the NodeSettingsRollout condition on the
// latest ClusterConfig, nothing else: the ReleaseReconciler owns the rest.
func (r *NodeSettingsReconciler) writeStatus(ctx context.Context, name string, result nodesettings.Result) error {
	latest := &k4allv1alpha1.ClusterConfig{}
	if err := r.reader().Get(ctx, types.NamespacedName{Name: name}, latest); err != nil {
		return err
	}
	base := latest.DeepCopy()
	latest.Status.Nodes = result.Status
	if result.Condition != nil {
		meta.SetStatusCondition(&latest.Status.Conditions, *result.Condition)
	} else {
		meta.RemoveStatusCondition(&latest.Status.Conditions, k4allv1alpha1.ConditionNodeSettingsRollout)
	}
	if equality.Semantic.DeepEqual(base.Status, latest.Status) {
		return nil
	}
	return r.Status().Patch(ctx, latest, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// settingsRequeue is how soon to look again. Node changes trigger a
// reconcile anyway; drains, PDBs and a ClusterUpgrade ending need polling.
func settingsRequeue(status *k4allv1alpha1.NodesStatus) time.Duration {
	if status == nil {
		return 10 * time.Minute
	}
	for _, n := range status.PerNode {
		if n.Phase == nodesettings.PhaseDraining {
			return 10 * time.Second
		}
	}
	// A record whose change is awaited, or being put back, is looked at
	// again as often as a node held (paused, or blocked, too).
	for _, rec := range status.Remediations {
		if rec.Phase == k4allv1alpha1.RemediationApplying || rec.Phase == k4allv1alpha1.RemediationRestoring {
			return 30 * time.Second
		}
	}
	switch status.Rollout.Phase {
	case k4allv1alpha1.NodeRolloutRolling:
		return 30 * time.Second
	case k4allv1alpha1.NodeRolloutIdle:
		return 10 * time.Minute
	}
	return 2 * time.Minute
}

func (r *NodeSettingsReconciler) drainer() drainer {
	return drainer{Client: r.Client, APIReader: r.reader(), Self: r.Self}
}

func (r *NodeSettingsReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *NodeSettingsReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// SetupWithManager sets up the controller with the Manager. Node changes
// reach it (the agents report through Node annotations), and ClusterUpgrade
// changes (the rollout waits for one to end).
func (r *NodeSettingsReconciler) SetupWithManager(mgr ctrl.Manager) error {
	toConfig := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
		config, err := r.clusterConfig(ctx)
		if err != nil || config == nil {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: config.Name}}}
	})
	return ctrl.NewControllerManagedBy(mgr).
		For(&k4allv1alpha1.ClusterConfig{}).
		Watches(&corev1.Node{}, toConfig).
		Watches(&k4allv1alpha1.ClusterUpgrade{}, toConfig).
		Named("nodesettings").
		Complete(r)
}
