package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/external"
	"github.com/gpillon/k4all-operator/internal/nodesettings"
)

const (
	// networkFinalizer keeps a bridge or a network until the nodes are rid
	// of it.
	networkFinalizer = "network.k4all.magesgate.com/finalizer"
	// networkHashAnnotation on a node's NNCP names what it was written for
	// (nodeIntent.hash).
	networkHashAnnotation = "network.k4all.magesgate.com/hash"
	// networkMadeAnnotation on a node's NNCP lists the interfaces k4all made
	// on the node (ifaceKeys, JSON): what it may remove later.
	networkMadeAnnotation = "network.k4all.magesgate.com/made"
	// networkAppliedAnnotation on a node's NNCP is the nodeIntent nmstate
	// last applied there (JSON): what the node really has when a later
	// change fails, in nmstate or in the plan.
	networkAppliedAnnotation = "network.k4all.magesgate.com/applied"
	// networkIntentAnnotation on a node's NNCP is the nodeIntent it was
	// written for (JSON): once nmstate applied it, it is the applied one.
	networkIntentAnnotation = "network.k4all.magesgate.com/intent"
	// networkAnchoringAnnotation on a node's NNCP lists the bridges the
	// NNCP only gives a port of their own name (nodePlan.anchoring): the
	// rest of their change follows with the next NNCP. An NNCP without it
	// is whole.
	networkAnchoringAnnotation = "network.k4all.magesgate.com/anchoring"
	// networkWrittenAtAnnotation on a node's NNCP is when the operator last
	// wrote it (RFC 3339): how long nmstate has been at it.
	networkWrittenAtAnnotation = "network.k4all.magesgate.com/written-at"
	// networkInFlightAnnotation is on a node's NNCP from the moment k4all
	// writes it until k4all sees that nmstate applied it (recordApplied):
	// the node's network is being changed by k4all's own write. Without it
	// an NNCP that nmstate works on is one nmstate runs again by itself
	// (when its handler starts), which asks for what the node has. An NNCP
	// of an operator before this annotation never has it.
	networkInFlightAnnotation = "network.k4all.magesgate.com/in-flight"
	// networkUnconfirmedAnnotation on a node's NNCP names the bridges and the
	// network interfaces that it changes with a change nobody had confirmed
	// (JSON), each with the hash of the last confirmed spec of then
	// (confirmedBase). It is written with the change, so the operator still
	// knows of it when it stops before it writes the object's status.
	networkUnconfirmedAnnotation = "network.k4all.magesgate.com/unconfirmed"
	// networkParkedKey in the nodeSelector of a node's NNCP matches no node:
	// the NNCP is parked (nncpParked).
	networkParkedKey = "network.k4all.magesgate.com/parked"
	// networkNameLabel on a NetworkAttachmentDefinition names its
	// ClusterNetwork.
	networkNameLabel = "network.k4all.magesgate.com/network"
	// nadResourceAnnotation is how ovs-cni's device plugin finds the bridge
	// of an attachment.
	nadResourceAnnotation = "k8s.v1.cni.cncf.io/resourceName"

	networkEventAction = "ConfigureNetwork"
	// networkApplyingPoll is how soon a rollout in progress is looked at
	// again, should a watch miss nmstate's answer.
	networkApplyingPoll = 15 * time.Second
	// ciliumAgentPoll is how soon a node whose Cilium agent restarts is looked
	// at again.
	ciliumAgentPoll = 5 * time.Second
)

var (
	nnceGVK = schema.GroupVersionKind{Group: "nmstate.io", Version: "v1beta1", Kind: "NodeNetworkConfigurationEnactment"}
	nadGVK  = schema.GroupVersionKind{Group: "k8s.cni.cncf.io", Version: "v1", Kind: "NetworkAttachmentDefinition"}
)

// networkRequest is the one request of the network reconciler: a node's
// NNCP is made of every bridge and every network, so they are reconciled
// together.
var networkRequest = reconcile.Request{NamespacedName: types.NamespacedName{Name: "network"}}

// networkNNCPName is the name of a node's NNCP for bridges and networks.
func networkNNCPName(node string) string { return "k4all-network-" + node }

// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=networkbridges;clusternetworks,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=networkbridges/status;clusternetworks/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=networkbridges/finalizers;clusternetworks/finalizers,verbs=update
// +kubebuilder:rbac:groups=nmstate.io,resources=nodenetworkconfigurationenactments,verbs=get;list;watch
// +kubebuilder:rbac:groups=k8s.cni.cncf.io,resources=network-attachment-definitions,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=pods/log,verbs=get
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get
// The Cilium agents: their DaemonSet is read, one pod at a time is deleted
// (pods, above), which is recorded on cilium-config.
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=apps,resources=daemonsets,verbs=get
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=clusterconfigs;releasemanifests,verbs=get;list

// NetworkReconciler turns the NetworkBridges and the ClusterNetworks into
// one nmstate NodeNetworkConfigurationPolicy per node, applied one node at
// a time (decideRollout), and into NetworkAttachmentDefinitions. It undoes
// a change nobody confirmed (decideConfirmation). nmstate and Multus may
// come after the operator, or never: their kinds are watched once served.
type NetworkReconciler struct {
	client.Client
	// APIReader reads past the cache: a reconcile acts on what it wrote in
	// the one before.
	APIReader client.Reader
	// Recorder writes the Events of the rollout and of the confirmation;
	// none when nil.
	Recorder events.EventRecorder
	// Runner runs the host's own tool on a control plane whose address
	// moves (network_vip.go).
	Runner *NodeRunner
	// Now is time.Now unless a test sets it.
	Now func() time.Time

	// late watches the kinds of nmstate and of Multus.
	late lateWatch
	// portlessSince is since when each node's reports leave out the ports of
	// a bridge (nodePlan.portless), as far as this operator saw.
	portlessSince map[string]time.Time
	// refusals are the writes the API server refused, by what was written
	// (refusalWords).
	refusals map[string]refusal
}

func (r *NetworkReconciler) now() time.Time { return clockNow(r.Now) }

func (r *NetworkReconciler) reader() client.Reader { return uncached(r.APIReader, r.Client) }

// SetupWithManager watches bridges, networks and nodes; the kinds of
// nmstate and of Multus are watched while the cluster serves them.
func (r *NetworkReconciler) SetupWithManager(mgr ctrl.Manager) error {
	start := make(chan event.GenericEvent, 1)
	start <- event.GenericEvent{Object: &k4allv1alpha1.NetworkBridge{}}
	all := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{networkRequest}
	})
	configMaps := &metav1.PartialObjectMetadata{}
	configMaps.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("ConfigMap"))
	c, err := ctrl.NewControllerManagedBy(mgr).
		Named("network").
		WatchesRawSource(source.Channel(start, all)).
		WatchesRawSource(source.Kind(mgr.GetCache(), client.Object(&k4allv1alpha1.NetworkBridge{}), all)).
		WatchesRawSource(source.Kind(mgr.GetCache(), client.Object(&k4allv1alpha1.ClusterNetwork{}), all)).
		// A Node's status changes all the time: its labels, its annotations
		// and whether it is ready are what the rollout reads.
		WatchesRawSource(source.Kind(mgr.GetCache(), client.Object(&corev1.Node{}), all,
			predicate.Or(predicate.LabelChangedPredicate{}, predicate.AnnotationChangedPredicate{}, nodeReadyChanged))).
		// A bridge that is to take a node's addresses waits for the node's
		// Cilium agent to restart on a configuration that names it, and to be
		// ready.
		WatchesRawSource(source.Kind(mgr.GetCache(), client.Object(&corev1.Pod{}), all,
			predicate.Or(hooks.CiliumAgentChange, hooks.CiliumAgentReady))).
		// cilium-config, once the release reconciler recorded a change of it:
		// a bridge is among the devices, or left them. Only the metadata of
		// the ConfigMaps is kept: the record is in the annotations.
		WatchesRawSource(source.Kind(mgr.GetCache(), client.Object(configMaps), all, hooks.CiliumConfigRecorded)).
		Build(r)
	if err != nil {
		return err
	}
	return r.late.set(c, mgr.GetCache(), mgr.GetRESTMapper(), func(context.Context) []reconcile.Request {
		return []reconcile.Request{networkRequest}
	})
}

// nodeReadyChanged passes the Node updates that change whether the node is
// ready.
var nodeReadyChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		was, ok1 := e.ObjectOld.(*corev1.Node)
		is, ok2 := e.ObjectNew.(*corev1.Node)
		return ok1 && ok2 && nodeReady(was) != nodeReady(is)
	},
	CreateFunc:  func(event.CreateEvent) bool { return false },
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
}

// watchLate watches the kinds of nmstate and of Multus that the cluster
// serves now, ends the watches of those it does not serve any more, and tells
// whether all of them are watched.
func (r *NetworkReconciler) watchLate(ctx context.Context) bool {
	if !r.late.running() {
		return true
	}
	all, err := r.late.start(ctx, func(c cache.Cache, gvk schema.GroupVersionKind) []source.Source {
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(gvk)
		return []source.Source{source.Kind(c, obj,
			handler.TypedEnqueueRequestsFromMapFunc(func(context.Context, *unstructured.Unstructured) []reconcile.Request {
				return []reconcile.Request{networkRequest}
			}))}
	}, nncpGVK, nnceGVK, nnsGVK, nadGVK)
	if err != nil {
		logf.FromContext(ctx).Error(err, "watch for the node network")
	}
	return all
}

// nodeNNCP is a node's NNCP of k4all, as the reconcile reads it.
type nodeNNCP struct {
	obj *unstructured.Unstructured
	// state is one of the nncp* states;
	// message is nmstate's when it failed.
	state, message string
	// retries: a try of nmstate's failed, and nmstate goes on trying. state
	// is nncpProgressing meanwhile, and message is nmstate's between two
	// tries, "" during one.
	retries bool
	// tries is how many tries failed, as nmstate counts them.
	tries int64
	hash  string
	made  []string
	// applied is what nmstate last applied on the node.
	applied nodeIntent
	// mtus are the MTUs the NICs had, as the NNCP remembers them; nil when it
	// does not say (an NNCP of an older operator).
	mtus nicMTUs
	// vip is the move of the node's address that the API VIP has still to
	// follow; nil when there is none.
	vip *vipMove
	// written is what the NNCP was written for; nil when it does not say
	// (an NNCP of an older operator).
	written *nodeIntent
	// writtenAt is when the operator last wrote it; its creation when it
	// does not say.
	writtenAt time.Time
	// anchoring are the bridges it only gives a port of their own name
	// (networkAnchoringAnnotation).
	anchoring []string
	// endedAt is the last change of its enactment's conditions: when nmstate
	// ended, once state says that it did.
	endedAt time.Time
	// inFlight: k4all wrote it, and has not seen nmstate apply it since
	// (networkInFlightAnnotation).
	inFlight bool
	// unconfirmed is networkUnconfirmedAnnotation.
	unconfirmed map[string]string
}

// asked is what nmstate was asked for, while the node's state may be from the
// middle of its apply: until it is done, and a moment longer, as nmstate
// reports the node after it says so. nil otherwise.
func (n *nodeNNCP) asked(now time.Time) *nodeIntent {
	if n.state == nncpProgressing || (n.state == nncpAvailable && now.Sub(n.writtenAt) < networkApplyTimeout) {
		return n.written
	}
	return nil
}

// over tells whether nmstate has ended with the NNCP, well or not.
func (n *nodeNNCP) over() bool { return n.state == nncpAvailable || n.state == nncpFailing }

const (
	// networkSettleTime is how long after nmstate ended an apply
	// NetworkManager may still be at work on what it gave back to the node.
	networkSettleTime = 5 * time.Second
	// networkReportTime is how long after that the node's report is surely of
	// a later moment, whatever time it has: nmstate reads the node about every
	// minute, and writes the report, with its time, only when something is
	// different (kubernetes-nmstate v0.87.3).
	networkReportTime = 150 * time.Second
)

// settled tells whether a node's report of reportedAt is from after nmstate
// ended with the NNCP.
func (n *nodeNNCP) settled(reportedAt, now time.Time) bool {
	return n.over() && !n.endedAt.IsZero() && (n.reportedSince(reportedAt) || now.Sub(n.endedAt) > networkReportTime)
}

// reportedSince tells whether a node's report of reportedAt has a time from
// after nmstate's end.
func (n *nodeNNCP) reportedSince(reportedAt time.Time) bool {
	return reportedAt.After(n.endedAt.Add(networkSettleTime))
}

// mayReturn tells whether a node may have an interface that k4all made there
// though its report does not list it. nmstate takes an interface off the node
// in each try, and puts it back when the try fails: a report from that moment
// is no proof that it went (k4all-operator#280). It went when nmstate says that
// it applied its removal, which it checks itself, or when the report is from
// after nmstate's end. An NNCP that nmstate runs again by itself, as after a
// reboot, removed it the first time (inFlight).
//
// What the NNCP was the first to make is not on the node after a try that
// failed. A node that is away writes no report: when nmstate ended there and the
// last report is from before that, the node is waited for until it is back, and
// has had the time to report. One that is away before nmstate ended is not
// waited for longer than an apply may take, and one that was away while its NNCP
// was parked has to report itself first.
func (n *nodeNNCP) mayReturn(key string, node *corev1.Node, reportedAt, now time.Time) bool {
	_, name := splitIfaceKey(key)
	removes := n.writesAbsent(key)
	ended := n.over() || (n.retries && n.message != "")
	switch {
	case removes && (n.state == nncpAvailable || !n.inFlight),
		!removes && ended && n.written != nil && len(n.anchoring) == 0 && !n.applied.names(name):
		return false
	case n.over():
		// (Without an end nmstate never had it in work.)
		return !n.endedAt.IsZero() && !n.reportedSince(reportedAt) &&
			(!nodeReady(node) || !n.settled(reportedAt, now) || now.Sub(readySince(node)) <= networkReportTime)
	case !nodeReady(node):
		return now.Sub(n.writtenAt) <= applyTimeout(n.retries)
	case n.state == nncpParked:
		back := readySince(node)
		return !reportedAt.After(back) && now.Sub(back) <= networkReportTime
	}
	return true
}

// betweenTwo tells whether a node's NNCP only gave a bridge a port of its
// own name: the NNCP that follows waits for the node's report.
func (w *networkWorld) betweenTwo() bool {
	for _, nncp := range w.nncps {
		if len(nncp.anchoring) > 0 {
			return true
		}
	}
	return false
}

// appliedKnown tells whether applied is all that nmstate may give back to the
// node: nmstate has ended with the NNCP, which says what it was written for.
// Not for one that only gives a bridge a port of its own name, as what else it
// applied is recorded with the next (recordApplied), and not for a removal
// that failed, as what it removed was there before it.
func (n *nodeNNCP) appliedKnown() bool {
	if !n.over() || n.written == nil || len(n.anchoring) > 0 {
		return false
	}
	return n.state == nncpAvailable || !n.removesInternals()
}

// removesInternals tells whether the NNCP writes an OVS internal interface
// absent.
func (n *nodeNNCP) removesInternals() bool {
	if n.obj == nil {
		return false
	}
	ifaces, _, _ := unstructured.NestedSlice(n.obj.Object, "spec", "desiredState", "interfaces")
	return slices.ContainsFunc(ifaces, func(i interface{}) bool {
		iface, _ := i.(map[string]interface{})
		return str(iface, "type") == nmstateOVSInterface && str(iface, "state") == nmstateAbsent
	})
}

// settlesIn is when the first NNCP stops counting as asked for the clock's
// sake (asked): until then a node's state may be read from the middle of its
// apply, and the status says what the NNCP asks for. Nothing else brings a
// reconcile at that moment, so the statuses would keep what was said in
// flight. The same goes for the moment its report counts as settled
// (settled), also on a node that was away (mayReturn). Zero when every NNCP is
// older.
func (w *networkWorld) settlesIn(now time.Time) time.Duration {
	var next time.Duration
	for _, nncp := range w.nncps {
		for _, timeout := range []time.Duration{networkApplyTimeout, applyTimeout(nncp.retries)} {
			if left := timeout - now.Sub(nncp.writtenAt); left > 0 {
				next = sooner(next, left+time.Second)
			}
		}
		if left := networkReportTime - now.Sub(nncp.endedAt); nncp.over() && left > 0 {
			next = sooner(next, left+time.Second)
		}
	}
	for i := range w.nodes {
		node := &w.nodes[i]
		nncp, back := w.nncps[node.Name], readySince(node)
		if nncp == nil || !nncp.over() || nncp.endedAt.IsZero() || !nodeReady(node) || !back.After(nncp.endedAt) || nncp.reportedSince(w.reportedAt[node.Name]) {
			continue
		}
		if left := networkReportTime - now.Sub(back); left > 0 {
			next = sooner(next, left+time.Second)
		}
	}
	return next
}

// undoes tells whether the NNCP, applied again, would take from the node an
// interface the plan keeps: it removes one that the plan counts as k4all's
// and does not remove. Such an NNCP is wrong though its hash is the plan's
// (k4all before v0.8.0 removed the own-name port of a bridge without an
// uplink, hasOwnPort), and an nmstate before v0.87.1 applies a stored NNCP
// again, at the latest when its handler starts.
//
// One that nmstate failed is wrong too when it writes absent what the plan
// does not: a leftover, or what the plan removes with its bridge's port list
// (renderRemovals). nmstate may fail it each time for that alone, and the
// plan's hash does not tell what goes. So is one that removes several
// interfaces of which some have gone since, by a person's hand: the rest gets
// tries of its own, which nmstate gives to a new NNCP only.
//
// And so is one that writes the port list of a bridge without a bond that Open
// vSwitch makes of its NICs, which the node has and the plan writes (k4all before
// v0.8.2 left it out): it would take the uplink off the bridge, and the hash does
// not tell the port list.
func (n *nodeNNCP) undoes(p *nodePlan, state *networkState) bool {
	if n.obj == nil || p == nil || state == nil {
		return false
	}
	ifaces, _, _ := unstructured.NestedSlice(n.obj.Object, "spec", "desiredState", "interfaces")
	for _, i := range ifaces {
		iface, _ := i.(map[string]interface{})
		key := ifaceKey(str(iface, "type"), str(iface, "name"))
		if str(iface, "type") == nmstateOVSBridge && str(iface, "state") != nmstateAbsent && p.addsOVSBond(iface) {
			return true
		}
		if str(iface, "state") != nmstateAbsent || state.iface(str(iface, "name"), str(iface, "type")) == nil {
			if n.state == nncpFailing && str(iface, "state") == nmstateAbsent && len(p.removing) > 0 && !slices.Contains(p.made, key) {
				return true
			}
			// Nothing removed, or nothing the node has: the plan may want
			// it made, and that is no reason to write the NNCP again.
			continue
		}
		if n.state == nncpFailing && !p.writesAbsent(key) && (slices.Contains(p.removing, key) ||
			state.leftover(state.iface(str(iface, "name"), str(iface, "type")))) {
			return true
		}
		if !slices.Contains(p.made, key) || slices.Contains(p.removing, key) {
			continue
		}
		if bridge := p.held[key]; bridge != "" && slices.Contains(n.ownPorts(), bridge) {
			// The plan keeps it only until nmstate has applied the own
			// port of its bridge (nodePlan.held), and this NNCP names that
			// port: it is the removal the plan comes to, which nmstate
			// failed. Written again it would fail again, for ever.
			continue
		}
		return true
	}
	return false
}

// addsOVSBond tells whether the plan's desiredState has a bond of Open vSwitch
// in the port list of a bridge that written, the same bridge in an NNCP, does
// not list.
func (p *nodePlan) addsOVSBond(written map[string]interface{}) bool {
	list, _ := p.desired["interfaces"].([]interface{})
	return slices.ContainsFunc(list, func(i interface{}) bool {
		iface, _ := i.(map[string]interface{})
		return str(iface, "type") == nmstateOVSBridge && str(iface, "name") == str(written, "name") &&
			slices.ContainsFunc(ovsBonds(iface), func(bond map[string]interface{}) bool {
				return !slices.Contains(bridgePorts(written), str(bond, "name"))
			})
	})
}

// writesAbsent tells whether the plan's desiredState has the interface
// absent.
func (p *nodePlan) writesAbsent(key string) bool { return absentIface(p.desired, key) }

// writesAbsent tells whether the NNCP has the interface absent.
func (n *nodeNNCP) writesAbsent(key string) bool {
	if n.obj == nil {
		return false
	}
	desired, _, _ := unstructured.NestedMap(n.obj.Object, "spec", "desiredState")
	return absentIface(desired, key)
}

func absentIface(desired map[string]interface{}, key string) bool {
	list, _ := desired["interfaces"].([]interface{})
	return slices.ContainsFunc(list, func(i interface{}) bool {
		iface, _ := i.(map[string]interface{})
		return str(iface, "state") == nmstateAbsent && ifaceKey(str(iface, "type"), str(iface, "name")) == key
	})
}

// followsUp tells whether the NNCP that comes after this one is due though
// its hash is the plan's: this one only gave a bridge a port of its own
// name (anchoring), nmstate applied it, and the plan now writes that bridge
// whole because the node reports the bridge with that port. It is so once:
// the NNCP written then has no such bridge. It is also due when this one
// only names that port and the node turns out not to have it (the report it
// was written on was old): the plan, which still writes the bridge so,
// then writes the port itself, once.
//
// It is not due while the plan writes one of those bridges whole for
// another reason (unsettled): on such a report the whole plan would make
// the bridge's own port and take its last port in one NNCP.
func (n *nodeNNCP) followsUp(p *nodePlan) bool {
	if n.obj == nil || p == nil || len(n.unsettled(p)) > 0 {
		return false
	}
	for _, bridge := range n.anchoring {
		if !slices.Contains(p.anchoring, bridge) {
			return true
		}
		if !n.writes(bridge, nmstateOVSInterface) && p.writes(bridge, nmstateOVSInterface) {
			return true
		}
	}
	return false
}

// unsettled are the bridges the NNCP only gave a port of their own name
// that the plan writes whole though nothing says that port is there:
// nmstate has not applied this NNCP, or the node's report has no such port
// (the plan writes its interface). The node's report does not list the
// bridge, then: it is from a moment when the bridge was away, or older than
// the bridge, and nothing of the bridge is decided on it.
func (n *nodeNNCP) unsettled(p *nodePlan) []string {
	var out []string
	for _, bridge := range n.anchoring {
		if p.intent.bridge(bridge) == nil || slices.Contains(p.anchoring, bridge) {
			// The bridge goes, or is still written so.
			continue
		}
		if n.state != nncpAvailable || p.writes(bridge, nmstateOVSInterface) {
			out = append(out, bridge)
		}
	}
	return out
}

// waitsForOwnPort are the bridges the NNCP only gave a port of their own
// name, when nmstate applied it and the node has not reported the bridge
// with that port: the plan still writes them so, or the report does not
// list them (unsettled). "" when none.
func (n *nodeNNCP) waitsForOwnPort(p *nodePlan) string {
	if n.obj == nil || p == nil || n.state != nncpAvailable {
		return ""
	}
	unsettled := n.unsettled(p)
	var waits []string
	for _, bridge := range n.anchoring {
		if slices.Contains(p.anchoring, bridge) || slices.Contains(unsettled, bridge) {
			waits = append(waits, bridge)
		}
	}
	return strings.Join(waits, ", ")
}

// writes tells whether the NNCP has an entry for an interface.
func (n *nodeNNCP) writes(name, kind string) bool {
	desired, _, _ := unstructured.NestedMap(n.obj.Object, "spec", "desiredState")
	return writesIface(desired, name, kind)
}

// writes tells whether the plan's desiredState has an entry for an
// interface.
func (p *nodePlan) writes(name, kind string) bool { return writesIface(p.desired, name, kind) }

func writesIface(desired map[string]interface{}, name, kind string) bool {
	ifaces, _, _ := unstructured.NestedSlice(desired, "interfaces")
	return slices.ContainsFunc(ifaces, func(i interface{}) bool {
		iface, _ := i.(map[string]interface{})
		return str(iface, "name") == name && str(iface, "type") == kind
	})
}

// anchored are the bridges whose port of their own name nmstate has applied
// with the NNCP: the NNCP names the port in the bridge's list, and it is
// Available. nmstate checks a port list at the end of its apply, and says
// Available after it has kept the change: no rollback takes that port away
// later. The node's report alone does not say as much: nmstate writes it on
// its own clock, so it may be older than the last apply, or from the middle
// of an apply that was then rolled back.
//
// One that nmstate failed because it still finds an interface that went
// (leftoverFound) says as much of the ports that were there before it, all
// but those it was the first to give (anchoring): the rollback leaves them.
func (n *nodeNNCP) anchored() []string {
	switch {
	case n.state == nncpAvailable:
		return n.ownPorts()
	case n.state == nncpFailing && leftoverFound(n.message):
		return slices.DeleteFunc(n.ownPorts(), func(bridge string) bool { return slices.Contains(n.anchoring, bridge) })
	}
	return nil
}

// ownPorts are the bridges whose port of their own name the NNCP names in
// the bridge's list.
func (n *nodeNNCP) ownPorts() []string {
	if n.obj == nil {
		return nil
	}
	var out []string
	ifaces, _, _ := unstructured.NestedSlice(n.obj.Object, "spec", "desiredState", "interfaces")
	for _, i := range ifaces {
		iface, _ := i.(map[string]interface{})
		if name := str(iface, "name"); str(iface, "type") == nmstateOVSBridge && slices.Contains(bridgePorts(iface), name) {
			out = append(out, name)
		}
	}
	return out
}

// internals are the OVS internal interfaces the NNCP writes (ovsInternals).
func (n *nodeNNCP) internals() []string {
	if n.obj == nil {
		return nil
	}
	desired, _, _ := unstructured.NestedMap(n.obj.Object, "spec", "desiredState")
	return ovsInternals(desired)
}

// networkWorld is the cluster as one reconcile reads it.
type networkWorld struct {
	bridges  []k4allv1alpha1.NetworkBridge
	networks []k4allv1alpha1.ClusterNetwork
	nodes    []corev1.Node
	// nmstate: the cluster serves nmstate's kinds.
	nmstate bool
	states  map[string]*networkState
	// reportedAt is when nmstate took each node's state.
	reportedAt map[string]time.Time
	nncps      map[string]*nodeNNCP
	// undoPasses: an undo goes past what keeps the nodes busy now.
	undoPasses bool
	// stands: the rollout stands still behind what keeps the nodes busy, and
	// that is no cluster patch in work, nor a hop still to start (hopToStart).
	stands, hopToStart bool
	// refused are the nodes whose NNCP the API server refused, in this pass or
	// when it was last tried: nothing is at work there.
	refused []string
	// external are the nodes whose operating system is not k4all's: nothing
	// is planned or written for them. nodes has the others.
	external []corev1.Node
	// orphans are the NNCPs of nodes that left the cluster, and of external
	// nodes: a node keeps the network it has when its NNCP goes.
	orphans []*unstructured.Unstructured
	// cilium is what the Cilium agents run with, when Cilium is the CNI: a
	// bridge takes a node's addresses once its agent knows it.
	cilium *hooks.CiliumAgents
	// vip is the API VIP of an HA cluster, nil without one; vipPods are the
	// pods that follow it, by node.
	vip     *apiVIP
	vipPods map[string]*corev1.Pod
	// inUse is what uses each bridge that is being deleted, besides the
	// ClusterNetworks on it (network_inuse.go).
	inUse map[string]bridgeUse
	// networkUse are the pods attached through the attachments of each
	// network that is being deleted.
	networkUse map[string][]string
}

// ciliumWait is what a bridge waits for with the Cilium agent of a node,
// before it takes the node's addresses there.
func (w *networkWorld) ciliumWait(bridge, node string) hooks.CiliumWait {
	if w.cilium == nil {
		return hooks.CiliumWait{}
	}
	// declared: the admin says that a Cilium of his own knows the bridge.
	declared := slices.ContainsFunc(w.bridges, func(b k4allv1alpha1.NetworkBridge) bool {
		return b.Name == bridge && b.Annotations[k4allv1alpha1.NetworkCiliumDeviceAddedAnnotation] == labelTrue
	})
	return w.cilium.BridgeWait(bridge, node, declared)
}

// removalWait is where the Cilium agent of a node is with the bridges that
// left Cilium's devices (hooks.CiliumAgents.RemovalWait). No agent is
// restarted for that on a node whose default route still goes through an OVS
// bridge the devices do not name, or whose network nmstate has not reported:
// it would find no device, and stop.
func (w *networkWorld) removalWait(node string) hooks.CiliumWait {
	wait := w.cilium.RemovalWait(node)
	if wait.Step != hooks.CiliumToRestart {
		return wait
	}
	state := w.states[node]
	if state == nil {
		return hooks.CiliumWait{Step: hooks.CiliumWaits, Message: "waits for Cilium: nmstate has not reported this node's network, " +
			"so k4all cannot tell that no bridge carries its address"}
	}
	if route := state.defaultRouteInterface(); route != "" && state.iface(route, nmstateOVSInterface) != nil && !w.cilium.Names(route) {
		return hooks.CiliumWait{Step: hooks.CiliumWaits, Message: fmt.Sprintf("waits for Cilium: the node's default route goes through "+
			"the OVS bridge %s, which Cilium's devices do not name: an agent that starts would find no device", route)}
	}
	return wait
}

// ciliumWaitOf is what the bridges that wait on a node wait for, by its plan:
// the agent is restarted when that is all any of them needs.
func (w *networkWorld) ciliumWaitOf(p *nodePlan, node string) hooks.CiliumWait {
	out := hooks.CiliumWait{}
	order := []hooks.CiliumStep{hooks.CiliumKnows, hooks.CiliumToRestart, hooks.CiliumWaits, hooks.CiliumRestarting, hooks.CiliumFailed}
	for _, name := range sortedKeys(p.bridges) {
		if p.bridges[name].reason != k4allv1alpha1.NetworkReasonWaitsForCilium {
			continue
		}
		if wait := w.ciliumWait(name, node); slices.Index(order, wait.Step) > slices.Index(order, out.Step) {
			out = wait
		}
	}
	return out
}

// Reconcile moves the node network one step on.
func (r *NetworkReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	watching := r.watchLate(ctx)
	w, err := r.read(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.readBridgeUse(ctx, w); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.removeOrphans(ctx, w); err != nil {
		return ctrl.Result{}, err
	}
	// Nothing to do without a bridge, a network or an NNCP, but for the
	// Cilium agents that have not read that the last bridge left the devices.
	if len(w.bridges) == 0 && len(w.networks) == 0 && len(w.nncps) == 0 && !w.cilium.RemovalOwed() {
		return ctrl.Result{}, nil
	}
	if err := r.addFinalizers(ctx, w); err != nil {
		return ctrl.Result{}, err
	}
	// What nmstate applied, before the plan: a bridge or a network whose
	// plan fails stays on a node as it was applied there.
	if err := r.recordApplied(ctx, w); err != nil {
		return ctrl.Result{}, err
	}

	plan, _, networksOn := planWorld(w, r.now())
	busy, undoPasses, err := r.nodesBusy(ctx, w.nodes)
	if err != nil {
		return ctrl.Result{}, err
	}
	w.isBusy(busy, undoPasses)
	decision, err := r.decide(ctx, w, plan, busy)
	if err != nil {
		return ctrl.Result{}, err
	}
	view := networkView{world: w, plan: plan, decision: decision, networksOn: networksOn}
	if decision.apply != "" || decision.restart != "" {
		busy, undoPasses, err := r.announce(ctx, view)
		if decision.pastBusy && undoPasses {
			busy = ""
		}
		if apierrors.IsConflict(err) || (err == nil && busy != "") {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		if err != nil {
			return ctrl.Result{}, err
		}
	}
	refused := r.act(ctx, w, plan, decision)
	said, toLog := r.sayRefused(w, plan, decision, refused)
	if refused != nil && !said {
		return ctrl.Result{}, refused
	}

	attachments, err := r.reconcileAttachments(ctx, w, plan)
	if err != nil {
		return ctrl.Result{}, errors.Join(refused, err)
	}
	view.attachments = attachments
	requeue, err := r.writeStatuses(ctx, view)
	if err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, errors.Join(refused, err)
	}
	if refused != nil {
		return afterRefusal(ctx, w, decision.apply, refused, toLog, requeue)
	}

	if !watching {
		requeue = sooner(requeue, nmstatePoll)
	}
	requeue = sooner(requeue, rolloutPoll(decision, plan))
	requeue = sooner(requeue, w.settlesIn(r.now()))
	if w.betweenTwo() {
		// A node's NNCP keeps a port until the node reports another.
		requeue = sooner(requeue, nmstatePoll)
	}
	for _, of := range attachments {
		if of.waiting != "" {
			// Nothing tells when a namespace is made, or its quota raised.
			requeue = sooner(requeue, nmstatePoll)
		}
	}
	log.V(1).Info("node network reconciled", "apply", decision.apply, "requeue", requeue)
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// sayRefused puts why the API server refused the NNCP of the rollout's node into
// the node's step, and names the node (networkWorld.refused): it says Applying,
// and does until the node is written, also why it is not. The rest of the pass
// goes on: the change may be on other nodes, where the time to confirm it runs,
// or its undo. toLog is refusalWords'. An error that is no such refusal is not
// said, and ends the pass. A write that was taken (err is nil) is not refused
// any more.
func (r *NetworkReconciler) sayRefused(w *networkWorld, plan networkPlan, d rolloutDecision, err error) (said, toLog bool) {
	w.refused = d.refused
	step, p := d.nodes[d.apply], plan.nodes[d.apply]
	if p == nil || step.step != rolloutApplying || (err != nil && !refusedByAPI(err)) {
		return false, false
	}
	write := nncpWrite(d.apply, p.hash)
	w.refused = allBut(d.refused, d.apply)
	if err == nil {
		delete(r.refusals, write)
		step.message = ""
	} else {
		step.message, toLog = r.refusalWords(write, err)
		w.refused = append(w.refused, d.apply)
	}
	d.nodes[d.apply] = step
	return err != nil, toLog
}

// allBut is names without name.
func allBut(names []string, name string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(n string) bool { return n == name })
}

// nncpWrite names the write of a node's NNCP, for refusalWords.
func nncpWrite(node, hash string) string { return "NNCP " + node + " " + hash }

// afterRefusal is how soon a write that the API server refused is tried again.
// The pauses between the tries of an error, which is logged at each, grow past
// the time that a change has to be confirmed or repaired (requeue), and past its
// undo: then there is a pause of its own. node is the one that was tried.
func afterRefusal(ctx context.Context, w *networkWorld, node string, refused error, toLog bool, requeue time.Duration) (ctrl.Result, error) {
	if requeue == 0 && len(revertingInterfaces(w)) == 0 {
		return ctrl.Result{}, refused
	}
	if toLog {
		logf.FromContext(ctx).Error(refused, "write a node's network NNCP", "node", node)
	}
	return ctrl.Result{RequeueAfter: sooner(requeue, nmstatePoll)}, nil
}

// decide is the rollout's next step. A node whose address moves with the
// API VIP keeps its turn, and its NNCP is not written, until the node is
// ready to move the VIP (armVIP); one that gives its address to a bridge,
// until every control plane is that is to do the same (checkAllVIPs). So does
// one whose Cilium agent is to be restarted for such a bridge.
func (r *NetworkReconciler) decide(ctx context.Context, w *networkWorld, plan networkPlan, busy string) (rolloutDecision, error) {
	vips, err := r.followVIP(ctx, w, plan)
	if err != nil {
		return rolloutDecision{}, err
	}
	nodes := r.rolloutNodes(w, plan, vips)
	d := decideRollout(nodes, busy)
	if d.removal {
		// No address moves after this restart.
		return d, nil
	}
	if d.restart != "" {
		// The address moves right after: every control plane is asked before.
		ready, err := r.checkAllVIPs(ctx, w, plan, "")
		if err != nil {
			return rolloutDecision{}, err
		}
		if !ready {
			d.cilium[d.restart] = rolloutStep{step: rolloutApplying, message: vipPreparesRestartMessage, reason: k4allv1alpha1.NetworkReasonMovesVIP}
			d.restart = ""
		}
		return d, nil
	}
	p := plan.nodes[d.apply]
	if p == nil {
		return d, nil
	}
	wait := ""
	if p.takes && !slices.ContainsFunc(nodes, func(n rolloutNode) bool { return n.name == d.apply && n.revertOnly }) {
		ready, err := r.checkAllVIPs(ctx, w, plan, d.apply)
		if err != nil {
			return rolloutDecision{}, err
		}
		if !ready {
			wait = vipPreparesAllMessage
		}
	}
	if p.vip != nil {
		_, refused := r.refusals[nncpWrite(d.apply, p.hash)]
		ready, err := r.armVIP(ctx, w, d.apply, p.vip, wait == "" && !refused)
		if err != nil {
			return rolloutDecision{}, err
		}
		if !ready {
			wait = vipPreparesMessage
		}
	}
	if wait != "" {
		d.nodes[d.apply] = rolloutStep{step: rolloutApplying, message: wait, reason: k4allv1alpha1.NetworkReasonMovesVIP}
		d.refused = allBut(d.refused, d.apply)
		d.apply = ""
	}
	return d, nil
}

// rolloutPoll is how soon to look at the rollout again; 0 for not before
// something changes.
func rolloutPoll(d rolloutDecision, plan networkPlan) time.Duration {
	var next time.Duration
	steps := make([]rolloutStep, 0, len(d.nodes)+len(d.cilium))
	for _, of := range []map[string]rolloutStep{d.nodes, d.cilium} {
		for _, step := range of {
			steps = append(steps, step)
		}
	}
	for _, step := range steps {
		switch {
		case step.reason == k4allv1alpha1.NetworkReasonRestartsCilium:
			next = sooner(next, ciliumAgentPoll)
		case step.reason == k4allv1alpha1.NetworkReasonMovesVIP:
			next = sooner(next, vipPoll)
		case step.reason == k4allv1alpha1.NetworkReasonVIPRefused || step.reason == k4allv1alpha1.NetworkReasonVIPNotMoved:
			// The node is checked again, or the VIP may follow still.
			next = sooner(next, nmstatePoll)
		case step.step == rolloutApplying || step.step == rolloutWaiting || step.reason == k4allv1alpha1.NetworkReasonWaitsForCilium ||
			step.reason == k4allv1alpha1.NetworkReasonWaitsForBridge:
			// A node at work, or one nmstate has not reported, or not with
			// the ports of its bridges: their timeouts are watched by the
			// clock. So is cilium-config, for a bridge that waits for Cilium.
			next = sooner(next, networkApplyingPoll)
		}
	}
	// A bridge that waits for Cilium: its agents' restarts are watched,
	// cilium-config by the clock.
	if d.held != "" || plan.waitsForCNI() {
		next = sooner(next, nmstatePoll)
	}
	// An agent restarted after a bridge left the devices: its timeout is
	// watched by the clock.
	if d.removal || d.removalGoesOn {
		next = sooner(next, ciliumAgentPoll)
	}
	return next
}

// keepsNNCP has the node's NNCP stay when the plan has nothing to write but
// interfaces to leave as they are (nodePlan.untouched): the NNCP remembers that
// k4all made them. One that is not the plan's is not written with nothing in it:
// it stays as for a stuck bridge.
func (n *rolloutNode) keepsNNCP(p *nodePlan) {
	if p.untouched && p.desired == nil && len(p.unsure) == 0 {
		n.stuck = n.nncpHash != n.wantHash || n.undoes
		n.wanted = !n.stuck
	}
}

// rolloutNodes are the nodes as the rollout sees them: their plan, their
// NNCP, whether they are ready, and whether nmstate is late with them.
func (r *NetworkReconciler) rolloutNodes(w *networkWorld, plan networkPlan, vips map[string]vipState) []rolloutNode {
	now := r.now()
	reverting := revertingInterfaces(w)
	out := make([]rolloutNode, 0, len(w.nodes))
	var ready []string
	for i := range w.nodes {
		if nodeReady(&w.nodes[i]) {
			ready = append(ready, w.nodes[i].Name)
		}
	}
	removalAway := w.cilium.Away(ready, false)
	since := map[string]time.Time{}
	for i := range w.nodes {
		node := &w.nodes[i]
		p := plan.nodes[node.Name]
		rn := rolloutNode{name: node.Name, kind: resolveNodeType(node), ready: nodeReady(node), waiting: p.waiting != "",
			wantHash: p.hash, wanted: p.desired != nil || len(p.unsure) > 0, unsure: ifaceNames(p.unsure),
			stuck: p.onlyStuck(), takes: p.takes, gives: p.gives,
			cilium: w.ciliumWaitOf(p, node.Name), agentAway: w.cilium.RestartGoesOn(node.Name),
			removal: w.removalWait(node.Name), removalAway: removalAway}
		if rn.waiting {
			rn.overdue = now.Sub(readySince(node)) > networkReportTimeout
		}
		if rn.portless, rn.missedUplink = p.portless, p.missedUplink; rn.portless != "" {
			first, seen := r.portlessSince[node.Name]
			if !seen {
				first = now
			}
			since[node.Name], rn.portlessLong = first, now.Sub(first) > networkReportTimeout
		}
		if was, ok := r.refusals[nncpWrite(node.Name, p.hash)]; ok {
			rn.denied, rn.deniedAt = was.words, was.last
		}
		if nncp := w.nncps[node.Name]; nncp != nil {
			rn.nncpState, rn.nncpHash, rn.message, rn.retries, rn.tries = nncp.state, nncp.hash, nncp.message, nncp.retries, nncp.tries
			rn.betweenTries = nncp.retries && nncp.message != "" && nncp.vip == nil && !p.takes && !p.gives
			rn.undoes = nncp.undoes(p, w.states[node.Name]) || nncp.followsUp(p)
			rn.overdue = rn.overdue || (nncp.state == nncpProgressing && now.Sub(nncp.writtenAt) > applyTimeout(nncp.retries))
			if rn.ownPort = nncp.waitsForOwnPort(p); rn.ownPort != "" {
				// nmstate is done, the node's report is not: the step ends
				// with it, and has the time an apply has.
				rn.nncpState = nncpProgressing
				rn.overdue = rn.overdue || now.Sub(nncp.writtenAt) > networkApplyTimeout
			}
			if nncp.written != nil && p != nil {
				rn.revertOnly = onlyReverting(*nncp.written, p.intent, reverting)
				rn.pastBusy = rn.revertOnly && w.undoPasses
			}
		}
		rn.keepsNNCP(p)
		// An address that goes back does not wait for good.
		rn.agentsAway = w.cilium.Away(ready, rn.cilium.Step != hooks.CiliumToRestart && (!p.takes || rn.revertOnly))
		if vip := vips[node.Name]; vip.pending {
			// nmstate is done, the node is not: its step ends with the VIP.
			rn.nncpState, rn.vipSays, rn.vipTo, rn.kubeVIP = nncpProgressing, vip.says, vip.to, vip.kubeVIP
			rn.overdue = rn.overdue || now.Sub(w.nncps[node.Name].writtenAt) > networkApplyTimeout
		} else if vip.refused != "" {
			if !vip.later {
				rn.refused = vipRefusedPrefix + vip.refused + vipKeepsTrying
			}
			if p.takes || vip.later {
				rn.vipStays = vip.refused
			}
		}
		out = append(out, rn)
	}
	r.portlessSince = since
	return out
}

// revertingInterfaces are the bridges and the network interfaces of the
// objects whose change nobody confirmed, and that go back to the nodes now
// (undoing): one that failed on a node still goes back on the others.
func revertingInterfaces(w *networkWorld) map[string]bool {
	out := map[string]bool{}
	for i := range w.bridges {
		if undoing(w.bridges[i].Status.Confirmation) {
			out[w.bridges[i].Name] = true
		}
	}
	for i := range w.networks {
		if undoing(w.networks[i].Status.Confirmation) {
			out[networkInterfaceName(w.networks[i].Name)] = true
		}
	}
	return out
}

// onlyReverting tells whether all that changes from what a node's NNCP was
// written for to what it should have is the bridges and the interfaces
// that go back: a change nobody confirmed, undone.
func onlyReverting(written, want nodeIntent, reverting map[string]bool) bool {
	changed := false
	for _, name := range differing(written.Bridges, want.Bridges, func(b bridgeIntent) string { return b.Name }) {
		if !reverting[name] {
			return false
		}
		changed = true
	}
	for _, name := range differing(written.Ports, want.Ports, func(p portIntent) string { return p.Name }) {
		if !reverting[name] {
			return false
		}
		changed = true
	}
	return changed
}

// differing are the names of the items that are in one list and not the
// other, or not the same in both.
func differing[T any](a, b []T, name func(T) string) []string {
	byName := func(items []T) map[string]T {
		out := map[string]T{}
		for _, item := range items {
			out[name(item)] = item
		}
		return out
	}
	ma, mb := byName(a), byName(b)
	var out []string
	for n, x := range ma {
		if y, ok := mb[n]; !ok || !equality.Semantic.DeepEqual(x, y) {
			out = append(out, n)
		}
	}
	for n := range mb {
		if _, ok := ma[n]; !ok {
			out = append(out, n)
		}
	}
	return out
}

// planWorld is the plan of the bridges and the networks that are wanted,
// on the nodes as they are; networksOn are the networks on each bridge. A
// network being deleted is gone from the plan at once; a bridge being
// deleted stays while networks that are not are on it, or something else
// uses it (networkWorld.inUse).
// networkGoes tells whether a network is being removed: it is being deleted,
// and no pod is attached through its attachments.
func (w *networkWorld) networkGoes(n *k4allv1alpha1.ClusterNetwork) bool {
	return !n.DeletionTimestamp.IsZero() && len(w.networkUse[n.Name]) == 0
}

func planWorld(w *networkWorld, now time.Time) (plan networkPlan, nodes []planNode, networksOn map[string][]string) {
	var bridges []k4allv1alpha1.NetworkBridge
	var networks []k4allv1alpha1.ClusterNetwork
	networksOn = map[string][]string{}
	for _, n := range w.networks {
		// A network that is being deleted while pods are on it is as one
		// that is not: it stays in the plan, and on its bridge.
		if !w.networkGoes(&n) {
			networksOn[n.Spec.Bridge] = append(networksOn[n.Spec.Bridge], n.Name)
			networks = append(networks, n)
		}
	}
	for _, b := range w.bridges {
		if b.DeletionTimestamp.IsZero() || len(networksOn[b.Name]) > 0 || w.inUse[b.Name].any() {
			bridges = append(bridges, b)
		}
	}
	nodes = make([]planNode, 0, len(w.nodes))
	for _, n := range w.nodes {
		pn := planNode{name: n.Name, labels: n.Labels, kind: resolveNodeType(&n), state: w.states[n.Name], uplinks: map[string][]string{}, settled: true}
		for i := range bridges {
			for _, on := range bridges[i].Status.Nodes {
				if on.Name == n.Name {
					pn.uplinks[bridges[i].Name] = on.Uplink
				}
			}
		}
		if nncp := w.nncps[n.Name]; nncp != nil {
			pn.made, pn.applied, pn.asked = nncp.made, nncp.applied, nncp.asked(now)
			pn.internals, pn.anchored = nncp.internals(), nncp.anchored()
			pn.settled = nncp.settled(w.reportedAt[n.Name], now)
			pn.appliedKnown = nncp.appliedKnown()
			pn.mayReturn = func(key string) bool { return nncp.mayReturn(key, &n, w.reportedAt[n.Name], now) }
			pn.stillFound = nncp.state == nncpFailing && leftoverFound(nncp.message)
			if nncp.state != nncpParked {
				pn.written = nncp.written
			}
			// Of a change that failed, only what the node has counts.
			if nncp.state != nncpFailing {
				pn.mtus, pn.mtusApplied = nncp.mtus, nncp.mtus != nil && nncp.state == nncpAvailable
			}
		}
		if pn.kind != nodeTypeWorker {
			pn.vip = w.vip
		}
		if w.cilium != nil {
			node := n.Name
			pn.addressWait = func(bridge string) string { return w.ciliumWait(bridge, node).Message }
		}
		nodes = append(nodes, pn)
	}
	return planNetwork(bridges, networks, nodes), nodes, networksOn
}

// read reads the bridges, the networks, the nodes and what nmstate says of
// them.
func (r *NetworkReconciler) read(ctx context.Context) (*networkWorld, error) {
	w := &networkWorld{states: map[string]*networkState{}, reportedAt: map[string]time.Time{}, nncps: map[string]*nodeNNCP{}, nmstate: true}
	bridges := &k4allv1alpha1.NetworkBridgeList{}
	if err := r.reader().List(ctx, bridges); err != nil {
		return nil, fmt.Errorf("list NetworkBridges: %w", err)
	}
	networks := &k4allv1alpha1.ClusterNetworkList{}
	if err := r.reader().List(ctx, networks); err != nil {
		return nil, fmt.Errorf("list ClusterNetworks: %w", err)
	}
	nodes := &corev1.NodeList{}
	if err := r.reader().List(ctx, nodes); err != nil {
		return nil, fmt.Errorf("list Nodes: %w", err)
	}
	w.bridges, w.networks = bridges.Items, networks.Items
	w.nodes, w.external = external.Split(nodes.Items)
	sort.Slice(w.nodes, func(a, b int) bool { return w.nodes[a].Name < w.nodes[b].Name })
	config, err := r.readClusterConfig(ctx)
	if err != nil {
		return nil, err
	}
	if w.cilium, err = r.readCilium(ctx, config); err != nil {
		return nil, err
	}
	if w.vip, err = r.readAPIVIP(ctx, config); err != nil {
		return nil, err
	}
	if err := r.readVIPPods(ctx, w); err != nil {
		return nil, err
	}

	list := func(gvk schema.GroupVersionKind, opts ...client.ListOption) ([]unstructured.Unstructured, error) {
		l := &unstructured.UnstructuredList{}
		l.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		err := r.reader().List(ctx, l, opts...)
		if isNoMatchError(err) || apierrors.IsNotFound(err) {
			w.nmstate = false
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", gvk.Kind, err)
		}
		return l.Items, nil
	}
	states, err := list(nnsGVK)
	if err != nil {
		return nil, err
	}
	for i := range states {
		if current, found, _ := unstructured.NestedMap(states[i].Object, "status", "currentState"); found {
			state := &networkState{current: current}
			if at, _, _ := unstructured.NestedString(states[i].Object, "status", "lastSuccessfulUpdateTime"); at != "" {
				w.reportedAt[states[i].GetName()], _ = time.Parse(time.RFC3339, at)
			}
			state.withoutAnnounced(w.vip)
			w.states[states[i].GetName()] = state
		}
	}
	policies, err := list(nncpGVK, client.MatchingLabels{k4allv1alpha1.NetworkManagedByLabel: labelTrue})
	if err != nil {
		return nil, err
	}
	enactments, err := list(nnceGVK)
	if err != nil {
		return nil, err
	}
	for i := range policies {
		policy := &policies[i]
		if strings.HasPrefix(policy.GetName(), networkNNCPName("")) && !slices.ContainsFunc(w.nodes, func(n corev1.Node) bool {
			return policy.GetName() == networkNNCPName(n.Name)
		}) {
			w.orphans = append(w.orphans, policy)
			continue
		}
		for _, node := range w.nodes {
			if policy.GetName() != networkNNCPName(node.Name) {
				continue
			}
			nncp := &nodeNNCP{obj: policy, hash: policy.GetAnnotations()[networkHashAnnotation],
				writtenAt: policy.GetCreationTimestamp().Time, vip: vipMoveOfNNCP(policy),
				inFlight: policy.GetAnnotations()[networkInFlightAnnotation] != ""}
			if at, err := time.Parse(time.RFC3339, policy.GetAnnotations()[networkWrittenAtAnnotation]); err == nil {
				nncp.writtenAt = at
			}
			_ = json.Unmarshal([]byte(policy.GetAnnotations()[networkMadeAnnotation]), &nncp.made)
			_ = json.Unmarshal([]byte(policy.GetAnnotations()[networkAppliedAnnotation]), &nncp.applied)
			_ = json.Unmarshal([]byte(policy.GetAnnotations()[networkMTUAnnotation]), &nncp.mtus)
			_ = json.Unmarshal([]byte(policy.GetAnnotations()[networkAnchoringAnnotation]), &nncp.anchoring)
			_ = json.Unmarshal([]byte(policy.GetAnnotations()[networkUnconfirmedAnnotation]), &nncp.unconfirmed)
			if raw := policy.GetAnnotations()[networkIntentAnnotation]; raw != "" {
				written := nodeIntent{}
				if json.Unmarshal([]byte(raw), &written) == nil {
					nncp.written = &written
				}
			}
			nncp.state, nncp.message, nncp.retries = enactmentState(policy, enactments, node.Name)
			nncp.tries, nncp.endedAt = failedTries(policy, enactments, node.Name), enactmentChangedAt(policy, enactments, node.Name)
			if _, parked, _ := unstructured.NestedString(policy.Object, "spec", "nodeSelector", networkParkedKey); parked {
				nncp.state, nncp.message, nncp.retries = nncpParked, "", false
			}
			w.nncps[node.Name] = nncp
		}
	}
	return w, nil
}

// readClusterConfig is the cluster's ClusterConfig (the first by name, as
// the ReleaseReconciler takes it); nil when it has none.
func (r *NetworkReconciler) readClusterConfig(ctx context.Context) (*k4allv1alpha1.ClusterConfig, error) {
	return liveClusterConfig(ctx, r.reader())
}

func liveClusterConfig(ctx context.Context, live client.Reader) (*k4allv1alpha1.ClusterConfig, error) {
	configs := &k4allv1alpha1.ClusterConfigList{}
	if err := live.List(ctx, configs); err != nil {
		return nil, fmt.Errorf("list ClusterConfigs: %w", err)
	}
	if len(configs.Items) == 0 {
		return nil, nil
	}
	sort.Slice(configs.Items, func(a, b int) bool { return configs.Items[a].Name < configs.Items[b].Name })
	return &configs.Items[0], nil
}

// readCilium is what the Cilium agents run with, when Cilium is the CNI the
// cluster runs (runningCNI: a switch that is refused does not count); nil
// otherwise.
func (r *NetworkReconciler) readCilium(ctx context.Context, config *k4allv1alpha1.ClusterConfig) (*hooks.CiliumAgents, error) {
	return liveCilium(ctx, r.reader(), config, r.now())
}

func liveCilium(ctx context.Context, live client.Reader, config *k4allv1alpha1.ClusterConfig, now time.Time) (*hooks.CiliumAgents, error) {
	if config == nil || runningCNI(config) != ciliumCNI {
		return nil, nil
	}
	releases := &k4allv1alpha1.ReleaseManifestList{}
	if err := live.List(ctx, releases); err != nil {
		return nil, fmt.Errorf("list ReleaseManifests: %w", err)
	}
	namespace, managed := "", false
	if len(releases.Items) > 0 {
		spec, listed := releases.Items[0].Spec.Components[ciliumCNI]
		status := releases.Items[0].Status.Components[ciliumCNI]
		namespace = spec.Namespace
		managed = listed && status.State != k4allv1alpha1.ComponentStateUnmanaged &&
			(spec.Management == "" || spec.Management == k4allv1alpha1.ComponentManagementManaged)
	}
	return hooks.ReadCiliumAgents(ctx, live, namespace, managed, now)
}

// agentRestartHolds says that k4all restarts the Cilium agent of a node, ""
// when it does not: the network rollout does that after the last bridge is gone
// too, when no NetworkBridge says any more that something is in work (#255). No
// other node is taken meanwhile. It ends with the agent, or with the time that
// one may take. waits is who waits, as clusterupgrade.NetworkBusy says it.
func agentRestartHolds(ctx context.Context, live client.Reader, waits string) (string, error) {
	config, err := liveClusterConfig(ctx, live)
	if err != nil {
		return "", err
	}
	agents, err := liveCilium(ctx, live, config, time.Now())
	if err != nil {
		return "", err
	}
	node := agents.Restarting()
	if node == "" {
		return "", nil
	}
	return fmt.Sprintf("k4all restarts the Cilium agent of node %s after a change of the network: %s until it is ready", node, waits), nil
}

// removeOrphans deletes the NNCPs of the nodes that left the cluster: a
// node that joins again with the same name would get one at once, outside
// the rollout's order. Deleting an NNCP changes nothing on a node; a node
// that comes back with what k4all made has its markers (network_marker.go).
func (r *NetworkReconciler) removeOrphans(ctx context.Context, w *networkWorld) error {
	for _, nncp := range w.orphans {
		if err := r.Delete(ctx, nncp); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete the NNCP %s of a node that left the cluster: %w", nncp.GetName(), err)
		}
		logf.FromContext(ctx).Info("deleted the network NNCP of a node that left the cluster", "nncp", nncp.GetName())
	}
	w.orphans = nil
	return nil
}

// enactmentChangedAt is when a condition of the NNCP's enactment on the node
// last changed; zero when there is none.
func enactmentChangedAt(policy *unstructured.Unstructured, enactments []unstructured.Unstructured, node string) (last time.Time) {
	for i := range enactments {
		if enactments[i].GetName() != node+"."+policy.GetName() {
			continue
		}
		conditions, _, _ := unstructured.NestedSlice(enactments[i].Object, "status", "conditions")
		for _, c := range conditions {
			cond, _ := c.(map[string]interface{})
			if at, err := time.Parse(time.RFC3339, str(cond, "lastTransitionTime")); err == nil && at.After(last) {
				last = at
			}
		}
	}
	return last
}

// enactmentState is how nmstate's apply of a node's NNCP went: its
// enactment on the node, once that is of the NNCP as it is now.
//
// nmstate tries an NNCP that fails again by itself (five times, with pauses
// of up to 30 seconds): between two tries its enactment is Failing and
// Progressing, both True, and after the last one Failing alone. So the
// conditions tell a try that failed from the end, not the words of the
// message. During a try the enactment is Progressing as at the first one,
// and its retryCount says how many failed (kubernetes-nmstate v0.87.3,
// pkg/enactmentstatus).
func enactmentState(policy *unstructured.Unstructured, enactments []unstructured.Unstructured, node string) (state, message string, retries bool) {
	for i := range enactments {
		e := &enactments[i]
		if e.GetName() != node+"."+policy.GetName() {
			continue
		}
		if generation, _, _ := unstructured.NestedInt64(e.Object, "status", "policyGeneration"); generation != policy.GetGeneration() {
			return nncpProgressing, "", false
		}
		conditions, _, _ := unstructured.NestedSlice(e.Object, "status", "conditions")
		tries := slices.ContainsFunc(conditions, func(c interface{}) bool {
			cond, _ := c.(map[string]interface{})
			return str(cond, "type") == nncpProgressing && str(cond, "status") == string(metav1.ConditionTrue)
		})
		for _, kind := range []string{nncpFailing, "Aborted", nncpAvailable} {
			for _, c := range conditions {
				cond, _ := c.(map[string]interface{})
				if str(cond, "type") != kind || str(cond, "status") != string(metav1.ConditionTrue) {
					continue
				}
				switch {
				case kind == nncpAvailable:
					return nncpAvailable, "", false
				case kind == nncpFailing && tries:
					return nncpProgressing, nmstateFailure(str(cond, "message")), true
				}
				return nncpFailing, nmstateFailure(str(cond, "message")), false
			}
		}
		return nncpProgressing, "", tries && failedTries(policy, enactments, node) > 0
	}
	// No enactment: nmstate found no node for the policy, or has not seen
	// it yet.
	conditions, _, _ := unstructured.NestedSlice(policy.Object, "status", "conditions")
	for _, c := range conditions {
		cond, _ := c.(map[string]interface{})
		if str(cond, "status") == string(metav1.ConditionTrue) && strings.Contains(str(cond, "reason"), "NoMatchingNode") {
			return nncpFailing, "nmstate found no node for the policy: the node's kubernetes.io/hostname label is not its name", false
		}
	}
	return nncpProgressing, "", false
}

// failedTries is how many tries of the NNCP as it is now failed on the node.
func failedTries(policy *unstructured.Unstructured, enactments []unstructured.Unstructured, node string) int64 {
	for i := range enactments {
		if enactments[i].GetName() == node+"."+policy.GetName() {
			failed, _, _ := unstructured.NestedInt64(enactments[i].Object, "status", "retryCount", strconv.FormatInt(policy.GetGeneration(), 10))
			return failed
		}
	}
	return 0
}

// addFinalizers gives every bridge and network that is not being deleted
// the finalizer.
func (r *NetworkReconciler) addFinalizers(ctx context.Context, w *networkWorld) error {
	for i := range w.bridges {
		if b := &w.bridges[i]; b.DeletionTimestamp.IsZero() && controllerutil.AddFinalizer(b, networkFinalizer) {
			if err := r.Update(ctx, b); err != nil {
				return fmt.Errorf("add the finalizer to the NetworkBridge %s: %w", b.Name, err)
			}
		}
	}
	for i := range w.networks {
		if n := &w.networks[i]; n.DeletionTimestamp.IsZero() && controllerutil.AddFinalizer(n, networkFinalizer) {
			if err := r.Update(ctx, n); err != nil {
				return fmt.Errorf("add the finalizer to the ClusterNetwork %s: %w", n.Name, err)
			}
		}
	}
	return nil
}

// nodesBusy says what else changes a node now, "" when nothing (networkBusy),
// and whether the undo of an unconfirmed change goes past it (undoPasses).
// Read past the cache, as the Nodes.
func (r *NetworkReconciler) nodesBusy(ctx context.Context, nodes []corev1.Node) (busy string, undo bool, err error) {
	cu := &k4allv1alpha1.ClusterUpgrade{}
	if err := r.reader().Get(ctx, types.NamespacedName{Name: k4allv1alpha1.ClusterUpgradeName}, cu); apierrors.IsNotFound(err) {
		cu = nil
	} else if err != nil {
		return "", false, fmt.Errorf("read ClusterUpgrade %s: %w", k4allv1alpha1.ClusterUpgradeName, err)
	}
	return networkBusy(cu, nodes), undoPasses(cu, nodes, r.now()), nil
}

// undoPasses tells whether all that keeps the nodes busy is a request for a
// cluster patch that its node has not started (clusterupgrade.NotStarted). The
// request waits for the node without a limit, and the node may wait for the
// undo of the change that cut it off (k4all-operator#188).
func undoPasses(cu *k4allv1alpha1.ClusterUpgrade, nodes []corev1.Node, now time.Time) bool {
	if cu == nil {
		return false
	}
	passes := false
	rest := slices.Clone(nodes)
	for i := range nodes {
		if clusterupgrade.NotStarted(cu.Status, decideNode(&nodes[i]), now) {
			passes = true
			rest[i] = *nodes[i].DeepCopy()
			delete(rest[i].Annotations, k4allv1alpha1.NodeUpgradeTargetAnnotation)
		}
	}
	// The ClusterUpgrade is in progress with that request, and with nothing
	// more than the nodes say.
	return passes && networkBusy(nil, rest) == ""
}

// cniSwitchBusy is said while a CNI switch is in work: the words the upgrade
// tool and the ClusterUpgrade use for the same wait.
const cniSwitchBusy = "a CNI switch is in work (node %s)"

// networkBusy says what else changes a node now, "" when nothing: a CNI
// switch stops the cluster's network, an upgrade hop or a node-settings step
// reboots nodes, and the network of a node changes when nothing else does.
// A CNI switch is in work while any Node carries its mark with a value: the
// value is not read.
func networkBusy(cu *k4allv1alpha1.ClusterUpgrade, nodes []corev1.Node) string {
	for _, n := range nodes {
		if n.Annotations[k4allv1alpha1.NodeCNISwitchAnnotation] != "" {
			return fmt.Sprintf(cniSwitchBusy, n.Name)
		}
	}
	if busy := upgradeBusyForNetwork(cu, nodes); busy != "" {
		return busy
	}
	for _, n := range nodes {
		if _, ok := n.Annotations[nodesettings.StepAnnotation]; ok {
			return fmt.Sprintf("node %s is taking new node settings", n.Name)
		}
	}
	return ""
}

// announce makes every bridge and network that the rollout's step changes say
// Applying before the step is taken. An upgrade reads the phase alone, and
// would start in the time between the write of a node's NNCP and that of the
// statuses (writeStatuses), which comes after it. The upgrade reads the
// phase once more before it cordons a node, and marks the node then. So the
// nodes are read once more here, after the phase is written: busy says what
// has begun to change one, and the step is not taken then; undo is
// undoPasses'.
//
// The world keeps the statuses from before the step, but for the objects'
// versions: writeStatuses says what changed since, and writes the rest.
func (r *NetworkReconciler) announce(ctx context.Context, v networkView) (busy string, undo bool, err error) {
	if err := r.sayApplying(ctx, v); err != nil {
		return "", false, err
	}
	nodes := &corev1.NodeList{}
	if err := r.reader().List(ctx, nodes); err != nil {
		return "", false, fmt.Errorf("list Nodes: %w", err)
	}
	// As read does: a mark that stays on an external node would hold the step
	// for ever, and nothing says so here.
	k4all, _ := external.Split(nodes.Items)
	return r.nodesBusy(ctx, k4all)
}

// sayApplying writes the status of the bridges and networks that say Applying
// now and did not.
func (r *NetworkReconciler) sayApplying(ctx context.Context, v networkView) error {
	news := func(is, was string) bool { return is == k4allv1alpha1.NetworkPhaseApplying && was != is }
	for i := range v.world.bridges {
		b := &v.world.bridges[i]
		status, _, _ := v.bridgeStatus(b)
		if !news(status.Phase, b.Status.Phase) {
			continue
		}
		said := b.DeepCopy()
		said.Status = status
		if err := r.Status().Update(ctx, said); err != nil {
			return err
		}
		b.ResourceVersion = said.ResourceVersion
	}
	for i := range v.world.networks {
		n := &v.world.networks[i]
		status, _, _ := v.networkStatus(n)
		if !news(status.Phase, n.Status.Phase) {
			continue
		}
		said := n.DeepCopy()
		said.Status = status
		said.Status.Attachments = n.Status.Attachments // not looked at yet
		if err := r.Status().Update(ctx, said); err != nil {
			return err
		}
		n.ResourceVersion = said.ResourceVersion
	}
	return nil
}

// refusedByAPI tells whether the API server took a write and refused it (a
// webhook, a quota, a schema): the same write is refused again, until somebody
// changes something, and the reason belongs in a status. So does an internal
// error: it is the answer for a webhook that cannot be called.
func refusedByAPI(err error) bool {
	return apierrors.IsForbidden(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) || apierrors.IsInternalError(err)
}

// refusal is a write the API server refused, for the first time at and the last
// time last: the words that a status has of it, and when each of its reasons was
// logged last.
type refusal struct {
	words  string
	at     time.Time
	last   time.Time
	logged map[metav1.StatusReason]time.Time
}

const (
	// refusalWordsTimeout is how long a status keeps the words of a refusal.
	refusalWordsTimeout = 10 * time.Minute
	// refusalLogPause is the time between two lines of the log on one write
	// that is refused for one reason.
	refusalLogPause = time.Minute
)

// refusalWords are the words of a refused write for a status: those of its
// first refusal, for refusalWordsTimeout, whatever the next ones say, or of the
// first one for another reason. what names the write, with what is written: one
// that the spec changed is another. The words may differ each time (a port, the
// id of a request), or two reasons may take turns (one webhook refuses, another
// cannot be called), and each write of a status starts the next reconcile: said
// as they come, they would be written many times a second, without end. So a
// reason is said once, and one that comes back changes nothing.
//
// toLog tells whether this refusal is due in the log, which is where to read
// what the status does not say: the first one for a reason, and then one in
// refusalLogPause.
func (r *NetworkReconciler) refusalWords(what string, err error) (words string, toLog bool) {
	now, reason := r.now(), apierrors.ReasonForError(err)
	maps.DeleteFunc(r.refusals, func(_ string, was refusal) bool { return now.Sub(was.last) >= refusalWordsTimeout })
	was, refused := r.refusals[what]
	if !refused || now.Sub(was.at) >= refusalWordsTimeout {
		was = refusal{at: now, logged: map[metav1.StatusReason]time.Time{}}
	}
	logged, said := was.logged[reason]
	if !said {
		was.words = err.Error()
	}
	if toLog = !said || now.Sub(logged) >= refusalLogPause; toLog {
		was.logged[reason] = now
	}
	if r.refusals == nil {
		r.refusals = map[string]refusal{}
	}
	was.last = now
	r.refusals[what] = was
	return was.words, toLog
}

// act does what the rollout decided: it removes the NNCPs with nothing
// left to say, parks those of an old spec on nodes that cannot take the
// current one, and writes one node's NNCP, or restarts one node's Cilium
// agent.
func (r *NetworkReconciler) act(ctx context.Context, w *networkWorld, plan networkPlan, d rolloutDecision) error {
	log := logf.FromContext(ctx)
	for _, node := range d.remove {
		nncp := w.nncps[node]
		if err := r.Delete(ctx, nncp.obj); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete the NNCP %s: %w", nncp.obj.GetName(), err)
		}
		log.Info("deleted a node's network NNCP: nothing of k4all is left on the node", "node", node)
		delete(w.nncps, node)
	}
	for _, node := range d.park {
		nncp := w.nncps[node]
		patch, _ := json.Marshal(map[string]interface{}{"spec": map[string]interface{}{
			"nodeSelector": map[string]interface{}{networkParkedKey: labelTrue}}})
		if err := r.Patch(ctx, nncp.obj, client.RawPatch(types.MergePatchType, patch)); err != nil {
			return fmt.Errorf("park the NNCP %s: %w", nncp.obj.GetName(), err)
		}
		log.Info("parked the network NNCP of a node that is away: the node gets the current one in its turn", "node", node)
		nncp.state, nncp.message = nncpParked, ""
	}
	if d.restart != "" {
		if err := w.cilium.RestartAgent(ctx, r.Client, d.restart); err != nil {
			return err
		}
		if d.removal {
			log.Info("restarted a node's Cilium agent: a bridge left Cilium's devices, and no node has it any more", "node", d.restart)
			r.agentRestarted(w, d.restart)
		} else {
			log.Info("restarted a node's Cilium agent: a bridge takes the node's address next", "node", d.restart)
		}
	}
	if d.apply == "" {
		return nil
	}
	p := plan.nodes[d.apply]
	hostname := d.apply
	for _, n := range w.nodes {
		if n.Name == d.apply && n.Labels[corev1.LabelHostname] != "" {
			hostname = n.Labels[corev1.LabelHostname]
		}
	}
	made, _ := json.Marshal(p.made)
	intent, _ := json.Marshal(p.intent)
	mtus, _ := json.Marshal(p.mtus)
	anchoring, _ := json.Marshal(p.anchoring)
	open := w.unconfirmedOn(d.apply, p)
	unconfirmed, _ := json.Marshal(open)
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(nncpGVK)
	obj.SetName(networkNNCPName(d.apply))
	result, err := controllerutil.CreateOrUpdate(ctx, r.Client, obj, func() error {
		labels := obj.GetLabels()
		if labels == nil {
			labels = map[string]string{}
		}
		labels[k4allv1alpha1.NetworkManagedByLabel] = labelTrue
		labels[managedByLabel] = managedByK4all
		obj.SetLabels(labels)
		annotations := obj.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[networkHashAnnotation] = p.hash
		annotations[networkMadeAnnotation] = string(made)
		annotations[networkIntentAnnotation] = string(intent)
		annotations[networkMTUAnnotation] = string(mtus)
		annotations[networkWrittenAtAnnotation] = r.now().UTC().Format(time.RFC3339)
		annotations[networkInFlightAnnotation] = labelTrue
		delete(annotations, networkAnchoringAnnotation)
		if len(p.anchoring) > 0 {
			annotations[networkAnchoringAnnotation] = string(anchoring)
		}
		delete(annotations, networkUnconfirmedAnnotation)
		if len(open) > 0 {
			annotations[networkUnconfirmedAnnotation] = string(unconfirmed)
		}
		// Without a move of its own, one the VIP has not followed yet stays.
		if p.vip != nil {
			move, _ := json.Marshal(p.vip)
			annotations[networkVIPAnnotation] = string(move)
		}
		obj.SetAnnotations(annotations)
		return unstructured.SetNestedMap(obj.Object, map[string]interface{}{
			"nodeSelector": map[string]interface{}{corev1.LabelHostname: hostname},
			"desiredState": p.desired,
		}, "spec")
	})
	if err != nil {
		return fmt.Errorf("write the NNCP %s: %w", obj.GetName(), err)
	}
	log.Info("wrote a node's network NNCP", "node", d.apply, "hash", p.hash, "result", result, "removing", p.removing)
	// The NNCP as written: nmstate has not answered for it yet.
	applied := nodeIntent{}
	if old := w.nncps[d.apply]; old != nil {
		applied = old.applied
	}
	w.nncps[d.apply] = &nodeNNCP{obj: obj, state: nncpProgressing, hash: p.hash, made: p.made, applied: applied, mtus: p.mtus, written: &p.intent,
		writtenAt: r.now(), vip: vipMoveOfNNCP(obj), anchoring: p.anchoring, inFlight: true, unconfirmed: open}
	return nil
}

// agentRestarted writes the Event of a Cilium agent restarted after a bridge
// left Cilium's devices, on its Node: no bridge is left to say it.
func (r *NetworkReconciler) agentRestarted(w *networkWorld, node string) {
	for i := range w.nodes {
		if w.nodes[i].Name == node {
			r.event(&w.nodes[i], false, "CiliumAgentRestarted", hooks.RemovalRestartingMessage+", and no node has that bridge any more")
		}
	}
}

// recordApplied remembers on each node's NNCP what nmstate applied there:
// the intent the NNCP was written for, once nmstate says it is Available.
// It does not depend on the plan: a change made while nmstate works, and
// that the operator cannot plan, still finds the node's bridges in it. And
// that nmstate applied k4all's last write at all: the NNCP is no longer in
// flight (networkInFlightAnnotation).
func (r *NetworkReconciler) recordApplied(ctx context.Context, w *networkWorld) error {
	for _, node := range sortedKeys(w.nncps) {
		nncp := w.nncps[node]
		if nncp.state != nncpAvailable {
			continue
		}
		annotations := map[string]interface{}{}
		if nncp.inFlight {
			annotations[networkInFlightAnnotation] = nil
		}
		// Not for an NNCP that only gives a bridge a port of its own name:
		// what it was written for is applied with the next.
		records := nncp.written != nil && nncp.written.hash() == nncp.hash && nncp.applied.hash() != nncp.hash && len(nncp.anchoring) == 0
		if records {
			raw, _ := json.Marshal(nncp.written)
			annotations[networkAppliedAnnotation] = string(raw)
		}
		if len(annotations) == 0 {
			continue
		}
		patch, _ := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{"annotations": annotations}})
		if err := r.Patch(ctx, nncp.obj, client.RawPatch(types.MergePatchType, patch)); err != nil {
			return fmt.Errorf("record what the NNCP %s applied: %w", nncp.obj.GetName(), err)
		}
		nncp.inFlight = false
		if records {
			nncp.applied = *nncp.written
		}
	}
	return nil
}

// attachmentsOf is what became of a network's NetworkAttachmentDefinitions.
type attachmentsOf struct {
	refs []k4allv1alpha1.NetworkAttachmentRef
	// waiting says why some are not there.
	waiting string
	// left: attachments of the network that are still being removed.
	left int
	// held says which attachments the network's spec no longer asks for, and
	// what keeps them (attachmentsHeldMessage).
	held string
}

// reconcileAttachments makes the NetworkAttachmentDefinitions of the
// networks with workload access, and removes those no network wants. An
// attachment is the same with any CNI: Multus and ovs-cni plug the pod or
// the VM into the bridge.
func (r *NetworkReconciler) reconcileAttachments(ctx context.Context, w *networkWorld, plan networkPlan) (map[string]attachmentsOf, error) {
	out := map[string]attachmentsOf{}
	existing := &unstructured.UnstructuredList{}
	existing.SetGroupVersionKind(nadGVK.GroupVersion().WithKind(nadGVK.Kind + "List"))
	err := r.reader().List(ctx, existing, client.MatchingLabels{k4allv1alpha1.NetworkManagedByLabel: labelTrue})
	served := true
	if isNoMatchError(err) || apierrors.IsNotFound(err) {
		served = false
	} else if err != nil {
		return nil, fmt.Errorf("list NetworkAttachmentDefinitions: %w", err)
	}
	mtus := map[string]*int32{}
	for _, b := range w.bridges {
		mtus[b.Name] = b.Spec.MTU
	}
	mtuOf := func(n *k4allv1alpha1.ClusterNetwork) *int32 {
		if n.Spec.MTU != nil {
			return n.Spec.MTU
		}
		return mtus[n.Spec.Bridge]
	}
	wanted := map[string]bool{}
	// A network that fails as a whole keeps its attachments as they are: a
	// spec the operator cannot plan changes nothing, and the VMs and pods
	// on the network keep it. So does a network whose delete waits for its
	// pods.
	failed := map[string]bool{}
	for i := range w.networks {
		n := &w.networks[i]
		access := n.Spec.WorkloadAccess
		// A network that is being deleted keeps its attachments while pods
		// are attached through them (networkGoes), as they are: an edit of
		// its workload access meanwhile would delete one under its pod, and
		// with it what holds the network and its bridge.
		goes := w.networkGoes(n)
		if !goes && (plan.networkErrors[n.Name] != "" || !n.DeletionTimestamp.IsZero()) {
			failed[n.Name] = true
			continue
		}
		if goes || access == nil || !access.Enabled {
			continue
		}
		res := attachmentsOf{}
		if !served {
			res.waiting = "workload access waits for the NetworkAttachmentDefinition API: turn features.ovsCni on in the ClusterConfig"
			out[n.Name] = res
			continue
		}
		namespaces := access.Namespaces
		if len(namespaces) == 0 {
			namespaces = []string{metav1.NamespaceDefault}
		}
		var problems []string
		for _, ns := range namespaces {
			wanted[ns+"/"+n.Name] = true
			why, err := r.ensureAttachment(ctx, n, ns, mtuOf(n))
			switch {
			case err != nil:
				return nil, err
			case why != "":
				problems = append(problems, why)
			default:
				res.refs = append(res.refs, k4allv1alpha1.NetworkAttachmentRef{Namespace: ns, Name: n.Name})
			}
		}
		res.waiting = strings.Join(problems, "; ")
		out[n.Name] = res
	}
	if err := r.heldAttachments(ctx, w, existing.Items, wanted, failed, mtuOf, out); err != nil {
		return nil, err
	}
	for i := range existing.Items {
		nad := &existing.Items[i]
		network := nad.GetLabels()[networkNameLabel]
		if failed[network] {
			res := out[network]
			res.refs = append(res.refs, k4allv1alpha1.NetworkAttachmentRef{Namespace: nad.GetNamespace(), Name: nad.GetName()})
			out[network] = res
			continue
		}
		if wanted[nad.GetNamespace()+"/"+nad.GetName()] {
			continue
		}
		res := out[network]
		res.left++
		out[network] = res
		if err := r.Delete(ctx, nad); err != nil && !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("delete the NetworkAttachmentDefinition %s/%s: %w", nad.GetNamespace(), nad.GetName(), err)
		}
	}
	return out, nil
}

// heldAttachments keeps the attachments that a network stays without by its
// spec (a namespace taken out of workloadAccess, or that turned off) while a
// pod or a VirtualMachine uses them: without one nothing says that it is on
// the network, which could then be deleted under it, and it would not start
// again (k4all-operator#187). They follow the network's spec meanwhile. They
// are added to wanted and to out. What uses them is read only when there is
// such an attachment.
func (r *NetworkReconciler) heldAttachments(
	ctx context.Context, w *networkWorld, nads []unstructured.Unstructured, wanted, failed map[string]bool,
	mtuOf func(*k4allv1alpha1.ClusterNetwork) *int32, out map[string]attachmentsOf,
) error {
	stays := map[string]*k4allv1alpha1.ClusterNetwork{}
	for i := range w.networks {
		if n := &w.networks[i]; !failed[n.Name] && !w.networkGoes(n) {
			stays[n.Name] = n
		}
	}
	var unasked []k4allv1alpha1.NetworkAttachmentRef
	for i := range nads {
		// k4all gives an attachment the name of its network.
		if name := nads[i].GetName(); stays[name] != nil && nads[i].GetLabels()[networkNameLabel] == name && !wanted[nads[i].GetNamespace()+"/"+name] {
			unasked = append(unasked, k4allv1alpha1.NetworkAttachmentRef{Namespace: nads[i].GetNamespace(), Name: name})
		}
	}
	if len(unasked) == 0 {
		return nil
	}
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.UnsafeDisableDeepCopy); err != nil {
		return fmt.Errorf("list Pods: %w", err)
	}
	vms, err := r.listKind(ctx, vmGVK, vmCRDName)
	if err != nil {
		return err
	}
	users := attachmentUsers(pods.Items, vms)
	held := map[string]map[string][]string{}
	for _, ref := range unasked {
		key := ref.Namespace + "/" + ref.Name
		if len(users[key]) == 0 {
			continue
		}
		n := stays[ref.Name]
		// One that cannot be written stays as it is: it is on its way out.
		if _, err := r.ensureAttachment(ctx, n, ref.Namespace, mtuOf(n)); err != nil {
			return err
		}
		if held[n.Name] == nil {
			held[n.Name] = map[string][]string{}
		}
		held[n.Name][ref.Namespace] = users[key]
		wanted[key] = true
		res := out[n.Name]
		res.refs = append(res.refs, ref)
		res.held = attachmentsHeldMessage(held[n.Name])
		out[n.Name] = res
	}
	return nil
}

// attachmentConfig is the CNI configuration of a network's attachment.
func attachmentConfig(n *k4allv1alpha1.ClusterNetwork, mtu *int32) string {
	config := map[string]interface{}{"cniVersion": "0.4.0", "type": "ovs", "bridge": n.Spec.Bridge}
	if n.Spec.VLAN != nil {
		config["vlan"] = *n.Spec.VLAN
	}
	if mtu != nil {
		config["mtu"] = *mtu
	}
	raw, _ := json.Marshal(config) // keys sorted
	return string(raw)
}

// ensureAttachment makes or updates a network's NetworkAttachmentDefinition
// in a namespace; why says what keeps it from being there.
func (r *NetworkReconciler) ensureAttachment(ctx context.Context, n *k4allv1alpha1.ClusterNetwork, namespace string, mtu *int32) (why string, err error) {
	nad := &unstructured.Unstructured{}
	nad.SetGroupVersionKind(nadGVK)
	key := types.NamespacedName{Namespace: namespace, Name: n.Name}
	err = r.reader().Get(ctx, key, nad)
	found := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		return "", fmt.Errorf("read the NetworkAttachmentDefinition %s: %w", key, err)
	}
	if found && nad.GetLabels()[networkNameLabel] != n.Name {
		return fmt.Sprintf("the namespace %s has a NetworkAttachmentDefinition named %s that k4all did not make: it is left as it is",
			namespace, n.Name), nil
	}
	before := nad.DeepCopy()
	nad.SetNamespace(namespace)
	nad.SetName(n.Name)
	labels := nad.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[k4allv1alpha1.NetworkManagedByLabel] = labelTrue
	labels[networkNameLabel] = n.Name
	nad.SetLabels(labels)
	annotations := nad.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[nadResourceAnnotation] = "ovs-cni.network.kubevirt.io/" + n.Spec.Bridge
	nad.SetAnnotations(annotations)
	config := attachmentConfig(n, mtu)
	if err := unstructured.SetNestedField(nad.Object, config, "spec", "config"); err != nil {
		return "", err
	}
	switch {
	case !found:
		err = r.Create(ctx, nad)
		if apierrors.IsNotFound(err) {
			return fmt.Sprintf("the namespace %s does not exist", namespace), nil
		}
	case !equality.Semantic.DeepEqual(before.Object, nad.Object):
		err = r.Update(ctx, nad)
	}
	switch {
	case apierrors.HasStatusCause(err, corev1.NamespaceTerminatingCause):
		return fmt.Sprintf("the namespace %s is being deleted", namespace), nil
	case refusedByAPI(err):
		words, toLog := r.refusalWords(fmt.Sprintf("NetworkAttachmentDefinition %s %s", key, config), err)
		if toLog {
			logf.FromContext(ctx).Info("warning: the API server refuses a NetworkAttachmentDefinition", "attachment", key.String(), "refusal", err.Error())
		}
		return fmt.Sprintf("the NetworkAttachmentDefinition %s cannot be written: %s", key, words), nil
	case err != nil:
		return "", fmt.Errorf("write the NetworkAttachmentDefinition %s: %w", key, err)
	}
	return "", nil
}

// event writes an Event on a bridge or a network.
func (r *NetworkReconciler) event(obj client.Object, warning bool, reason, note string) {
	if r.Recorder == nil || reason == "" {
		return
	}
	kind := corev1.EventTypeNormal
	if warning {
		kind = corev1.EventTypeWarning
	}
	r.Recorder.Eventf(obj, nil, kind, reason, networkEventAction, "%s", eventNote(note))
}
