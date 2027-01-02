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
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/external"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// +kubebuilder:rbac:groups=nmstate.io,resources=nodenetworkstates,verbs=get;list;watch
// +kubebuilder:rbac:groups=nmstate.io,resources=nodenetworkconfigurationpolicies,verbs=get;list;watch;create;update;patch;delete

// NodeConfigReconciler watches Node objects and ensures a matching
// NodeConfig CR exists for each node, populated with observed state.
// When the OVS bridge feature flag is enabled it also creates per-node
// NodeNetworkConfigurationPolicy (NNCP) resources via nmstate.
type NodeConfigReconciler struct {
	client.Client
	Scheme    *runtime.Scheme
	Log       logr.Logger
	APIReader client.Reader

	// The NodeNetworkStates are watched while nmstate serves them: the
	// operator may install nmstate after it starts, or never.
	late lateWatch
}

func (r *NodeConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := r.Log.WithValues("node", req.Name)

	node := &corev1.Node{}
	if err := r.Get(ctx, req.NamespacedName, node); err != nil {
		if errors.IsNotFound(err) {
			return r.handleNodeDeletion(ctx, req.Name)
		}
		return ctrl.Result{}, err
	}

	nc := &k4allv1alpha1.NodeConfig{}
	err := r.Get(ctx, types.NamespacedName{Name: node.Name}, nc)
	if errors.IsNotFound(err) {
		nc = &k4allv1alpha1.NodeConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name: node.Name,
				Labels: map[string]string{
					managedByLabel:             managedByK4all,
					"k4all.magesgate.com/node": node.Name,
				},
			},
		}
		if createErr := r.Create(ctx, nc); createErr != nil {
			return ctrl.Result{}, createErr
		}
		log.Info("created NodeConfig for node", "node", node.Name)
	} else if err != nil {
		return ctrl.Result{}, err
	}

	ovs, err := r.reconcileOVSBridge(ctx, log, node)
	if err != nil {
		log.Error(err, "OVS bridge reconciliation failed")
	}

	before := nc.Status.DeepCopy()
	nc.Status.NodeName = node.Name
	nc.Status.NodeType = resolveNodeType(node)
	nc.Status.AvailableInterfaces = extractInterfaces(node)
	nc.Status.NetworkInterface = k4allv1alpha1.NetworkInterfaceStatus{
		State:          networkInterfaceReady,
		LastUpdateTime: metav1.Now(),
	}
	if ovs.phase != "" {
		nc.Status.NetworkInterface.State = ovs.state
		nc.Status.NetworkInterface.Phase = ovs.phase
		nc.Status.NetworkInterface.Message = ovs.message
	}
	if inventory, invErr := r.inventory(ctx, node); invErr != nil {
		// The inventory the status has stays: this read failed, the node's
		// network did not change.
		log.Error(invErr, "node network inventory not read")
	} else {
		keepObservedAt(before.Network, inventory, metav1.Now())
		nc.Status.Network = inventory
	}

	// nmstate reports a node's network every few seconds: the status is
	// written when something other than a timestamp changed.
	if nodeConfigStatusChanged(before, &nc.Status) {
		if err := r.Status().Update(ctx, nc); err != nil {
			log.Error(err, "failed to update NodeConfig status")
			return ctrl.Result{}, err
		}
	}

	switch {
	case ovs.waiting || err != nil:
		// The Node may not change for minutes: come back for the bridge.
		return ctrl.Result{RequeueAfter: ovsBridgeRetry}, nil
	case ovs.retry > 0:
		return ctrl.Result{RequeueAfter: ovs.retry}, nil
	case r.late.running() && !r.watchNodeNetworkStates(ctx):
		// nmstate is not installed (yet): ask again, there is no watch to
		// tell.
		return ctrl.Result{RequeueAfter: nmstatePoll}, nil
	}
	return ctrl.Result{}, nil
}

// nmstatePoll is how often the operator asks whether a kind of nmstate, or
// of Multus, is served yet, while it is not.
const nmstatePoll = time.Minute

// nodeConfigStatusChanged tells whether a NodeConfig status differs from
// the one before in more than its timestamps.
func nodeConfigStatusChanged(before, after *k4allv1alpha1.NodeConfigStatus) bool {
	was := before.DeepCopy()
	was.NetworkInterface.LastUpdateTime = after.NetworkInterface.LastUpdateTime
	return !equality.Semantic.DeepEqual(was, after)
}

// inventory is the node's status.network, from its NodeNetworkState; nil
// when nmstate has none for it.
func (r *NodeConfigReconciler) inventory(ctx context.Context, node *corev1.Node) (*k4allv1alpha1.NodeNetworkStatus, error) {
	state, err := r.nodeNetworkState(ctx, node.Name)
	if err != nil || state == nil {
		return nil, err
	}
	bridges := &k4allv1alpha1.NetworkBridgeList{}
	if err := r.List(ctx, bridges); err != nil {
		return nil, fmt.Errorf("list NetworkBridges: %w", err)
	}
	networks := &k4allv1alpha1.ClusterNetworkList{}
	if err := r.List(ctx, networks); err != nil {
		return nil, fmt.Errorf("list ClusterNetworks: %w", err)
	}
	return nodeNetworkInventory(state, node, bridges.Items, networks.Items), nil
}

// watchNodeNetworkStates watches the NodeNetworkStates while nmstate serves
// them, and tells whether they are watched: a NodeNetworkState has its node's
// name.
func (r *NodeConfigReconciler) watchNodeNetworkStates(ctx context.Context) bool {
	before := r.late.started(nnsGVK)
	watched, err := r.late.start(ctx, func(c cache.Cache, gvk schema.GroupVersionKind) []source.Source {
		nns := &unstructured.Unstructured{}
		nns.SetGroupVersionKind(gvk)
		return []source.Source{source.Kind(c, nns, &handler.TypedEnqueueRequestForObject[*unstructured.Unstructured]{})}
	}, nnsGVK)
	if err != nil {
		r.Log.Error(err, "watch NodeNetworkStates")
	}
	if watched && !before {
		r.Log.Info("watching NodeNetworkStates for the nodes' network inventory")
	}
	return watched
}

// ovsBridgeRetry is how soon the bridge is tried again while nmstate is not
// ready for it.
const ovsBridgeRetry = 30 * time.Second

// ovsBridgeRecheck is how soon a node whose uplink the bridge cannot take is
// looked at again: its network may have changed.
const ovsBridgeRecheck = 5 * time.Minute

// The NodeConfig's status.networkInterface states (its CRD enum).
const (
	networkInterfaceReady = "Ready"
	networkInterfaceError = "Error"
)

func (r *NodeConfigReconciler) handleNodeDeletion(ctx context.Context, name string) (ctrl.Result, error) {
	nc := &k4allv1alpha1.NodeConfig{}
	if err := r.Get(ctx, types.NamespacedName{Name: name}, nc); err != nil {
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if err := r.Delete(ctx, nc); err != nil && !errors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	r.Log.Info("deleted NodeConfig for removed node", "node", name)

	nncp := &unstructured.Unstructured{}
	nncp.SetGroupVersionKind(nncpGVK)
	nncp.SetName(nncpName(name))
	if err := r.Delete(ctx, nncp); err != nil && !errors.IsNotFound(err) && !isNoMatchError(err) {
		r.Log.V(1).Info("NNCP delete on node removal (best-effort)", "node", name, "error", err)
	}

	return ctrl.Result{}, nil
}

func nncpName(nodeName string) string {
	return "ovs-bridge-" + nodeName
}

// isNoMatchError returns true when the API server doesn't know the requested
// GVK (e.g. nmstate CRDs not yet installed).  We treat this the same as
// "not found" so the reconciler doesn't error-loop.
func isNoMatchError(err error) bool {
	return meta.IsNoMatchError(err)
}

func (r *NodeConfigReconciler) getClusterConfig(ctx context.Context) (*k4allv1alpha1.ClusterConfig, error) {
	list := &k4allv1alpha1.ClusterConfigList{}
	if err := r.List(ctx, list); err != nil {
		return nil, fmt.Errorf("list ClusterConfigs: %w", err)
	}
	if len(list.Items) == 0 {
		return nil, fmt.Errorf("no ClusterConfig found")
	}
	return &list.Items[0], nil
}

// reconcileOVSBridge gives the node the OVS bridge when the cluster was
// installed with the feature on (ovsBridgeInstalled; k4all#116) and the
// field is still on. With the field turned off since (an edit that is
// refused), the bridges and policies the nodes have stay and are looked
// after, and no node gets a new one: a node that joined meanwhile, or whose
// bridge an admin removed, keeps its address on its NIC.
//   - a node that has the bridge already (a node restored from 1.x, set up
//     by hand) is adopted: no NNCP is written, and the NodeConfig says so;
//   - a k4all NNCP that failed to configure while the bridge is up is
//     deleted: it can never apply, and deleting a policy leaves the node's
//     network as it is;
//   - otherwise it creates the node's NNCP once, on the interface of the
//     default route, taken only when it is a NIC, a bond or a VLAN that is
//     no bridge's port: never an OVS internal interface. The bridge gets the
//     uplink's addressing (static addresses, routes and DNS, or DHCP).
//
// It reports waiting while nmstate is not ready for it yet: no nmstate CRDs,
// or no default route in the node's NodeNetworkState.
func (r *NodeConfigReconciler) reconcileOVSBridge(ctx context.Context, log logr.Logger, node *corev1.Node) (ovsBridgeOutcome, error) {
	if external.Is(node) {
		return ovsBridgeOutcome{state: networkInterfaceReady, phase: "External", message: external.LeftAlone}, nil
	}
	config, err := r.getClusterConfig(ctx)
	if err != nil {
		return ovsBridgeOutcome{}, nil
	}

	// The bridge the cluster was installed with, not the field as it is
	// now: an edit of features.ovsBridge on a running cluster is refused
	// (ovs_bridge_change.go), and changes nothing on a node.
	installed, err := ovsBridgeInstalled(ctx, r.APIReader, config)
	if err != nil {
		return ovsBridgeOutcome{}, err
	}
	if !installed {
		return ovsBridgeOutcome{}, nil
	}
	// A node gets a bridge it does not have only while the field is on too.
	// "Installed with the bridge" can come from one policy an older operator
	// left on another node: it must never move this node's address.
	mayCreate := config.Spec.Features.OVSBridge.Enabled

	name := nncpName(node.Name)
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(nncpGVK)
	switch err := r.APIReader.Get(ctx, types.NamespacedName{Name: name}, existing); {
	case isNoMatchError(err):
		log.V(1).Info("nmstate CRDs not available yet, OVS bridge waits")
		return ovsBridgeOutcome{waiting: true}, nil
	case errors.IsNotFound(err):
		existing = nil
	case err != nil:
		return ovsBridgeOutcome{}, fmt.Errorf("check existing NNCP: %w", err)
	}

	if existing != nil && (!managedByOperator(existing) || !nncpFailed(existing)) {
		return ovsBridgeOutcome{}, nil
	}
	if existing == nil && !mayCreate {
		// Nothing to look after and nothing to make: the node is left alone,
		// as an operator before v0.8.0 left it with the field off.
		return ovsBridgeOutcome{}, nil
	}
	state, err := r.nodeNetworkState(ctx, node.Name)
	if err != nil {
		return ovsBridgeOutcome{}, fmt.Errorf("read the NodeNetworkState of %s: %w", node.Name, err)
	}

	if existing != nil {
		if state == nil || !state.bridgeUp() {
			return ovsBridgeOutcome{}, nil
		}
		uid := existing.GetUID()
		if err := r.Delete(ctx, existing, client.Preconditions{UID: &uid}); err != nil && !errors.IsNotFound(err) {
			return ovsBridgeOutcome{}, fmt.Errorf("delete the failed NNCP %s: %w", name, err)
		}
		log.Info("deleted the failed OVS bridge NNCP: the node has the bridge, up; its network is left as it is",
			"nncp", name, "node", node.Name)
	}

	if state == nil {
		log.Info("no NodeNetworkState yet, OVS bridge waits", "node", node.Name)
		return ovsBridgeOutcome{waiting: true}, nil
	}
	if ports, ok := state.bridge(); ok {
		return ovsBridgeOutcome{
			state: networkInterfaceReady, phase: ovsBridgeAdopted,
			message: fmt.Sprintf("the node has the OVS bridge %s already, with the ports %s: k4all writes no "+
				"NodeNetworkConfigurationPolicy for it", ovsBridgeName, strings.Join(ports, ", ")),
		}, nil
	}

	if !mayCreate {
		return ovsBridgeOutcome{}, nil
	}
	uplink := state.defaultRouteInterface()
	if uplink == "" {
		log.Info("no default route interface found in NodeNetworkState yet, OVS bridge waits", "node", node.Name)
		return ovsBridgeOutcome{waiting: true}, nil
	}
	// What kube-vip puts on the NIC of the control plane that holds it (the
	// API VIP) is not the node's. A policy that copied it with the node's
	// static addresses would keep it on this node's bridge for ever, since
	// the policy is written once: also when another node holds the VIP, and
	// at every boot before kube-vip starts.
	state.withoutAnnounced(apiVIPOf(config.Spec.Cluster.HA))
	nic, why := state.uplink(uplink)
	if why != "" {
		log.Info("no NNCP for the OVS bridge: the default route's interface cannot be its uplink",
			"node", node.Name, "interface", uplink, "reason", why)
		return ovsBridgeOutcome{
			state: networkInterfaceError, phase: ovsBridgeNoUplink, retry: ovsBridgeRecheck,
			message: fmt.Sprintf("no OVS bridge: the default route goes through %s, which %s; k4all takes "+
				"only an ethernet, bond or vlan interface that is no bridge's port as the uplink", uplink, why),
		}, nil
	}

	nncp := buildOVSBridgeNNCP(name, node.Name, nic, state)
	if err := r.Create(ctx, nncp); err != nil {
		return ovsBridgeOutcome{}, fmt.Errorf("create NNCP %s: %w", name, err)
	}
	log.Info("created OVS bridge NNCP", "nncp", name, "nic", nic.name, "node", node.Name)
	return ovsBridgeOutcome{}, nil
}

// ovsBridgeOutcome is what reconcileOVSBridge found, for the reconcile and
// the NodeConfig's status.
type ovsBridgeOutcome struct {
	// waiting: nmstate is not ready for the bridge yet; come back soon.
	waiting bool
	// retry: come back after it, for a node whose network may change.
	retry time.Duration
	// state, phase and message go into status.networkInterface; no phase
	// leaves the status as without the bridge.
	state, phase, message string
}

// The NodeConfig's status.networkInterface phases for the OVS bridge.
const (
	// ovsBridgeAdopted: the node has the bridge already, and k4all writes
	// no NNCP for it.
	ovsBridgeAdopted = "Adopted"
	// ovsBridgeNoUplink: the default route's interface cannot be the
	// bridge's uplink, and k4all writes no NNCP.
	ovsBridgeNoUplink = "NoUplink"
)

var (
	nncpGVK = schema.GroupVersionKind{Group: "nmstate.io", Version: "v1", Kind: "NodeNetworkConfigurationPolicy"}
	nnsGVK  = schema.GroupVersionKind{Group: "nmstate.io", Version: "v1beta1", Kind: "NodeNetworkState"}
)

// nodeNetworkState is the node's NodeNetworkState; nil when nmstate has not
// written it yet, or nmstate is not installed.
func (r *NodeConfigReconciler) nodeNetworkState(ctx context.Context, nodeName string) (*networkState, error) {
	nns := &unstructured.Unstructured{}
	nns.SetGroupVersionKind(nnsGVK)
	if err := r.APIReader.Get(ctx, types.NamespacedName{Name: nodeName}, nns); err != nil {
		if errors.IsNotFound(err) || isNoMatchError(err) {
			return nil, nil
		}
		return nil, err
	}
	current, found, err := unstructured.NestedMap(nns.Object, "status", "currentState")
	if err != nil || !found {
		return nil, nil
	}
	return &networkState{current: current}, nil
}

// managedByOperator tells whether obj is labelled as k4all-operator's.
func managedByOperator(obj *unstructured.Unstructured) bool {
	return obj.GetLabels()[managedByLabel] == managedByK4all
}

// nncpFailed tells whether nmstate failed to apply the NNCP: Degraded, or
// FailedToConfigure.
func nncpFailed(nncp *unstructured.Unstructured) bool {
	conditions, _, _ := unstructured.NestedSlice(nncp.Object, "status", "conditions")
	for _, c := range conditions {
		cond, _ := c.(map[string]interface{})
		status, _ := cond["status"].(string)
		if status != string(metav1.ConditionTrue) {
			continue
		}
		condType, _ := cond["type"].(string)
		reason, _ := cond["reason"].(string)
		if condType == "Degraded" || reason == "FailedToConfigure" {
			return true
		}
	}
	return false
}

// The types of a node (NodeConfig's status.nodeType), with
// k4allv1alpha1.NodeTypeExternal.
const (
	nodeTypeWorker    = "worker"
	nodeTypeControl   = "control"
	nodeTypeBootstrap = "bootstrap"
)

// resolveNodeType is the type of a node, as k4all-upgrade publishes it on the
// Node (NodeTypeAnnotation, from /etc/node-type). The labels stand in for it
// on a node that has none yet (just registered, or a host before v2.2.4), and
// they and the annotation are each enough to make a node a control plane: a
// Node that registered again has lost its labels, and is one still.
func resolveNodeType(node *corev1.Node) string {
	if external.Is(node) {
		return k4allv1alpha1.NodeTypeExternal
	}
	published := node.Annotations[k4allv1alpha1.NodeTypeAnnotation]
	if published == nodeTypeBootstrap || published == nodeTypeControl {
		return published
	}
	if _, ok := node.Labels["node-role.kubernetes.io/control-plane"]; !ok {
		return nodeTypeWorker
	}
	if _, hasWorker := node.Labels["node-role.kubernetes.io/worker"]; hasWorker && published == "" {
		return nodeTypeBootstrap
	}
	return nodeTypeControl
}

func extractInterfaces(node *corev1.Node) []k4allv1alpha1.AvailableInterface {
	var ifaces []k4allv1alpha1.AvailableInterface
	for _, addr := range node.Status.Addresses {
		if addr.Type == corev1.NodeInternalIP {
			ifaces = append(ifaces, k4allv1alpha1.AvailableInterface{
				Name: "primary",
				Mac:  extractMACFromAnnotation(node),
			})
			break
		}
	}
	return ifaces
}

func extractMACFromAnnotation(node *corev1.Node) string {
	if mac, ok := node.Annotations["k4all.magesgate.com/mac-address"]; ok {
		return mac
	}
	if machineID := node.Status.NodeInfo.MachineID; machineID != "" {
		return strings.TrimSpace(machineID[:12])
	}
	return ""
}

func (r *NodeConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// The inventory names the bridge and the network of each interface.
	nodeRequests := func(ctx context.Context) []reconcile.Request {
		nodes := &corev1.NodeList{}
		if err := r.List(ctx, nodes); err != nil {
			return nil
		}
		requests := make([]reconcile.Request, 0, len(nodes.Items))
		for _, n := range nodes.Items {
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: n.Name}})
		}
		return requests
	}
	allNodes := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
		return nodeRequests(ctx)
	})
	c, err := ctrl.NewControllerManagedBy(mgr).
		For(&corev1.Node{}).
		Watches(&k4allv1alpha1.NetworkBridge{}, allNodes, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&k4allv1alpha1.ClusterNetwork{}, allNodes, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&k4allv1alpha1.NodeConfig{}, handler.EnqueueRequestsFromMapFunc(
			func(ctx context.Context, obj client.Object) []reconcile.Request {
				nc := obj.(*k4allv1alpha1.NodeConfig)
				return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: nc.Name}}}
			},
		)).
		Named("nodeconfig").
		Build(r)
	if err != nil {
		return err
	}
	return r.late.set(c, mgr.GetCache(), mgr.GetRESTMapper(), nodeRequests)
}
