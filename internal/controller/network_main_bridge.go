package controller

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

// The bridge on the nodes' main interface has one place: the NetworkBridge
// ovs-bridge (gpillon/k4all#312).
//
// Until v0.8.0 the NodeConfig reconcile gave every node a bridge of that
// name with a policy of its own (ovs-bridge-<node>), all nodes at once, when
// features.ovsBridge was on, and nothing ever removed it. Now:
//
//   - the seed. Once per cluster the operator decides whether it starts with
//     the NetworkBridge, makes sure it exists, and notes on the ClusterConfig
//     that it decided (MainBridgeSeededAnnotation). The object has no confirm
//     timeout, so it is born confirmed: the undo of a new object nobody
//     confirmed, which removes the bridge from the nodes, cannot fire on it.
//     A fresh install gets its bridge the same way, through the rollout;
//   - the take-over. A node that has the bridge from the older k4all (its
//     policy is there) is taken over at its turn in the rollout: the plan
//     counts the bridge as the NetworkBridge's (claimMarked), and the node's
//     own policy k4all-network-<node> is written, which marks the bridge on
//     the node. That is one apply of nmstate per node, and it moves nothing:
//     the bridge, its uplink and the node's addresses stay as they are. Once
//     nmstate applied it and the node is ready, the old policy is deleted,
//     which changes nothing on a node;
//   - the invariant. The old policy of a node is deleted before the machinery
//     writes any later change there, a removal included, and a NetworkBridge
//     ovs-bridge that is being deleted first finishes the take-over: no old
//     policy stays "Available" for a bridge that is gone, and two policies
//     name the same bridge only between the take-over's write and its end.
//
// A node that has the bridge and no policy of the older k4all (made by hand,
// restored) stays Adopted, as before: k4all leaves it as it is.

// mainBridgeSeedPoll is how soon the seed is looked at again while it waits
// for the NetworkBridge it made to say every node.
const mainBridgeSeedPoll = 2 * time.Second

const mainBridgeDescription = "The bridge on the nodes' main interface (features.ovsBridge of the install)"

// legacyPolicyNode is the node of a policy the older k4all made for the main
// bridge, "" for any other policy: ovs-bridge-<node>, labelled as k4all's,
// and not one of the network rollout's.
func legacyPolicyNode(policy *unstructured.Unstructured) string {
	if !managedByOperator(policy) || policy.GetLabels()[k4allv1alpha1.NetworkManagedByLabel] == labelTrue {
		return ""
	}
	node, ok := strings.CutPrefix(policy.GetName(), nncpName(""))
	if !ok {
		return ""
	}
	return node
}

// readLegacyPolicies reads the policies of the older k4all for the main
// bridge, by node; none on a cluster without nmstate.
func (r *NetworkReconciler) readLegacyPolicies(ctx context.Context, w *networkWorld) error {
	w.legacy = map[string]*unstructured.Unstructured{}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(nncpGVK.GroupVersion().WithKind(nncpGVK.Kind + "List"))
	if err := r.reader().List(ctx, list, client.MatchingLabels{managedByLabel: managedByK4all}); err != nil {
		if isNoMatchError(err) || apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("list the NodeNetworkConfigurationPolicies of the main bridge: %w", err)
	}
	for i := range list.Items {
		if node := legacyPolicyNode(&list.Items[i]); node != "" {
			w.legacy[node] = &list.Items[i]
		}
	}
	return nil
}

// mainBridgeSeeded reads the seed's mark: what it decided, and whether it
// did.
func mainBridgeSeeded(config *k4allv1alpha1.ClusterConfig) (seeded, decided bool) {
	if config == nil {
		return false, false
	}
	switch config.Annotations[k4allv1alpha1.MainBridgeSeededAnnotation] {
	case strconv.FormatBool(true):
		return true, true
	case strconv.FormatBool(false):
		return false, true
	}
	return false, false
}

// bridgeConfirmed tells whether the spec of a bridge is confirmed: it asks
// for no confirmation, or it got it for this generation.
func bridgeConfirmed(b *k4allv1alpha1.NetworkBridge) bool {
	_, asked := b.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation]
	return !asked || b.Annotations[k4allv1alpha1.NetworkConfirmedGenerationAnnotation] == strconv.FormatInt(b.Generation, 10)
}

// mainBridge is the NetworkBridge of the nodes' main interface, nil when the
// cluster has none.
func (w *networkWorld) mainBridge() *k4allv1alpha1.NetworkBridge {
	for i := range w.bridges {
		if w.bridges[i].Name == k4allv1alpha1.MainBridgeName {
			return &w.bridges[i]
		}
	}
	return nil
}

// takeOverCommand is what an admin runs to ask for the take-over.
const takeOverCommand = "kubectl annotate networkbridge " + k4allv1alpha1.MainBridgeName + " " +
	k4allv1alpha1.MainBridgeTakeOverAnnotation + "=true"

// takeOverAsked tells whether the take-over of the main bridge b was asked
// for. k4all does not start it by itself: an upgrade would then write the
// policy of every node's main interface with nobody asking. It is asked for
// by the annotation, by a change of the spec since k4all found the object
// (asFound), or by a delete, which first takes the nodes over and then
// removes the bridge. A delete that waits for what uses the bridge (inUse)
// asks for nothing yet: nothing changes on a node while it waits. Nor does a
// spec the operator put back because nobody confirmed a change of it: that
// is the spec of before.
func (w *networkWorld) takeOverAsked(b *k4allv1alpha1.NetworkBridge) bool {
	if b == nil || b.Name != k4allv1alpha1.MainBridgeName {
		return false
	}
	if b.Annotations[k4allv1alpha1.MainBridgeTakeOverAnnotation] == strconv.FormatBool(true) {
		return true
	}
	if !b.DeletionTimestamp.IsZero() {
		return !w.bridgeUsed(b.Name)
	}
	found, err := strconv.ParseInt(b.Annotations[k4allv1alpha1.MainBridgeAsFoundAnnotation], 10, 64)
	return err == nil && b.Generation > found && !putBack(b)
}

// putBack tells whether the spec of a bridge is the one the operator put
// back after a change nobody confirmed: the write that did it made the
// generation after the change's.
func putBack(b *k4allv1alpha1.NetworkBridge) bool {
	c := b.Status.Confirmation
	return c != nil && (c.State == confirmationReverting || c.State == confirmationReverted) && b.Generation == c.Generation+1
}

// bridgeUsed tells whether something uses a bridge: a network that stays, or
// what holds a bridge that is being deleted (readBridgeUse).
func (w *networkWorld) bridgeUsed(bridge string) bool {
	if w.inUse[bridge].any() {
		return true
	}
	for i := range w.networks {
		if n := &w.networks[i]; n.Spec.Bridge == bridge && !w.networkGoes(n) {
			return true
		}
	}
	return false
}

// takesOver tells whether the main bridge of a node is to be taken over: the
// node has the policy of the older k4all, the take-over was asked for, and
// the NetworkBridge is confirmed. One that waits for its confirmation takes
// nothing over: its undo, which deletes a new object nobody confirmed, would
// then remove the bridge from the nodes instead of leaving them as they were.
func (w *networkWorld) takesOver(node string) bool {
	b := w.mainBridge()
	return b != nil && w.hasLegacyBridge(node) && bridgeConfirmed(b) && w.takeOverAsked(b)
}

// waitsForConfirmation says, of a node the main bridge adopts, that its
// bridge is the older k4all's and waits for the NetworkBridge's confirmation
// to be taken over; "" for a bridge made by hand.
func (w *networkWorld) waitsForConfirmation(bridge, node string) string {
	if bridge != k4allv1alpha1.MainBridgeName || !w.hasLegacyBridge(node) {
		return ""
	}
	if b := w.mainBridge(); b != nil && bridgeConfirmed(b) && !w.takeOverAsked(b) {
		return takeOverOnDemandNote
	}
	return "the node has this bridge from an older k4all: the NetworkBridge takes it over once its spec is confirmed, " +
		"and nothing moves on the node"
}

// takeOverOnDemandNote is said of a node that has the main bridge from an
// older k4all while nobody asked for the take-over.
const takeOverOnDemandNote = "the node has this bridge from an install before v0.8.0, and k4all leaves it as it is. " +
	"k4all takes it over, one node at a time and changing nothing on the node, when the NetworkBridge is changed or deleted, " +
	"or when asked: " + takeOverCommand

// The commands that make the spec of the main bridge say what a node has:
// what the message of a refused take-over gives, ready to paste. A bridge an
// older k4all made is on the interface of the node's default route, and has
// the MTU nobody set.
const (
	takeOverUplinkCommand = `kubectl patch networkbridge ovs-bridge --type merge -p '{"spec":{"uplink":{"defaultRoute":true,"interfaces":null,"bond":null}}}'`
	takeOverMTUCommand    = `kubectl patch networkbridge ovs-bridge --type merge -p '{"spec":{"mtu":null}}'`
)

// takeOverAsItIsNote ends the message of a node whose bridge the
// NetworkBridge's spec does not describe: the take-over is refused there
// before anything is written.
const takeOverAsItIsNote = " k4all changes nothing on a node when it takes its bridge over, and wrote nothing here. " +
	"Make the spec say what the node has, and the take-over goes on; make the change as a second step, " +
	"once the bridge is taken over. Or leave the node as it is: its bridge works"

// hasLegacyBridge tells whether a node has the policy of the older k4all,
// which nmstate did not fail to apply, and, as far as nmstate reports the
// node, the bridge it made. A policy that failed, or whose bridge is gone,
// says nothing of the node's bridge (legacyPolicyOver).
func (w *networkWorld) hasLegacyBridge(node string) bool {
	if w.legacy[node] == nil || nncpFailed(w.legacy[node]) {
		return false
	}
	state := w.states[node]
	return state == nil || state.iface(k4allv1alpha1.MainBridgeName, nmstateOVSBridge) != nil
}

// takeOverLeft are the nodes the main bridge b selects that still have the
// bridge with the policy of the older k4all: a main bridge that is being
// deleted stays in the plan until there is none, so that every node is taken
// over before its bridge goes. A node outside the selection keeps its bridge
// and its policy, and so does every node of an object that was not confirmed
// (takesOver): deleting that one changes no node.
func (w *networkWorld) takeOverLeft(b *k4allv1alpha1.NetworkBridge) []string {
	if b.Name != k4allv1alpha1.MainBridgeName || !bridgeConfirmed(b) || !w.takeOverAsked(b) {
		return nil
	}
	selector, err := nodeSelectorOf(b.Spec.NodeSelector)
	if err != nil {
		return nil
	}
	var out []string
	for i := range w.nodes {
		if n := &w.nodes[i]; w.hasLegacyBridge(n.Name) && selector.Matches(labels.Set(n.Labels)) {
			out = append(out, n.Name)
		}
	}
	return out
}

// finishesTakeOver says, of a main bridge that is being deleted, that it is
// not removed yet because nodes are still to be taken over; "" otherwise.
func (w *networkWorld) finishesTakeOver(b *k4allv1alpha1.NetworkBridge) string {
	if b.DeletionTimestamp.IsZero() {
		return ""
	}
	left := w.takeOverLeft(b)
	if len(left) == 0 {
		return ""
	}
	return fmt.Sprintf("the bridge is not removed yet: k4all first takes it over on the nodes that have it from an older k4all "+
		"(%d left, node %s next), then removes it", len(left), left[0])
}

// seedDecision is what the seed does now.
type seedDecision struct {
	// mark is the value to write as the seed's mark; "" while it waits.
	mark string
	// create is the NetworkBridge to make first; nil when none is.
	create *k4allv1alpha1.NetworkBridge
}

// decideSeed is the seed's step. installed: the cluster was installed with
// the bridge (ovsBridgeInstalled's rule). A cluster that was not gets no
// object. One that was gets the NetworkBridge, for every node when
// features.ovsBridge.enabled is on. With the field off (it was turned off
// under an older k4all, which removed nothing) only the nodes that have the
// bridge are selected: no node gets a bridge nobody asked for, and a node
// that joins gets none. An object that is there already is kept as it is.
// The mark is written once the object's status has every node, so Cilium's
// devices, which follow the status from then on, never lose the bridge in
// between.
func decideSeed(config *k4allv1alpha1.ClusterConfig, installed bool, existing *k4allv1alpha1.NetworkBridge, nodes []corev1.Node, have []string) seedDecision {
	if config == nil {
		return seedDecision{}
	}
	if _, decided := mainBridgeSeeded(config); decided {
		return seedDecision{}
	}
	if !installed {
		return seedDecision{mark: strconv.FormatBool(false)}
	}
	if existing != nil && !bridgeConfirmed(existing) {
		// An object an admin made and has not confirmed may be deleted by
		// its own undo: nothing is decided on it. Were it noted now, the
		// cluster would be left with no object and none made again.
		return seedDecision{}
	}
	if existing != nil && !existing.DeletionTimestamp.IsZero() {
		// The admin removes it already: that is decided, and nothing is made
		// again once it is gone.
		return seedDecision{mark: strconv.FormatBool(true)}
	}
	if existing == nil {
		b := &k4allv1alpha1.NetworkBridge{
			ObjectMeta: metav1.ObjectMeta{Name: k4allv1alpha1.MainBridgeName},
			Spec: k4allv1alpha1.NetworkBridgeSpec{Description: mainBridgeDescription,
				Uplink: &k4allv1alpha1.BridgeUplink{DefaultRoute: true}},
		}
		if !config.Spec.Features.OVSBridge.Enabled {
			if len(have) == 0 {
				// Installed with it once, and no node has it any more.
				return seedDecision{mark: strconv.FormatBool(false)}
			}
			b.Spec.NodeSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
				Key: corev1.LabelHostname, Operator: metav1.LabelSelectorOpIn, Values: have}}}
		}
		return seedDecision{create: b}
	}
	for i := range nodes {
		if !slices.ContainsFunc(existing.Status.Nodes, func(n k4allv1alpha1.BridgeNodeStatus) bool { return n.Name == nodes[i].Name }) {
			return seedDecision{}
		}
	}
	return seedDecision{mark: strconv.FormatBool(true)}
}

// nodesWithMainBridge are the hostname labels of the nodes that have the
// main bridge: the policy of the older k4all, or the bridge itself as
// nmstate reports it.
func (w *networkWorld) nodesWithMainBridge() []string {
	var out []string
	for i := range w.nodes {
		n := &w.nodes[i]
		has := w.hasLegacyBridge(n.Name)
		if state := w.states[n.Name]; state != nil {
			has = state.iface(k4allv1alpha1.MainBridgeName, nmstateOVSBridge) != nil
		}
		if hostname := n.Labels[corev1.LabelHostname]; has && hostname != "" {
			out = append(out, hostname)
		}
	}
	slices.Sort(out)
	return out
}

// seed makes the cluster's first decision about the main bridge, until it is
// noted on the ClusterConfig (decideSeed). It is tried again at every
// reconcile until then: a migration would count as done when its act failed.
// waits: it is not decided yet, and the reconcile comes back for it.
func (r *NetworkReconciler) seed(ctx context.Context, w *networkWorld) (waits bool, err error) {
	if w.config == nil {
		return false, nil
	}
	if _, decided := mainBridgeSeeded(w.config); decided {
		return false, nil
	}
	// The rule of the release reconciler's note, and its note when it is
	// there: both say what the cluster was installed with.
	installed, noted := ovsBridgeNoted(w.config)
	if !noted {
		installed = w.config.Spec.Features.OVSBridge.Enabled || len(w.legacy) > 0
	}
	d := decideSeed(w.config, installed, w.mainBridge(), w.nodes, w.nodesWithMainBridge())
	log := logf.FromContext(ctx)
	if d.create != nil {
		if err := r.Create(ctx, d.create); err != nil {
			// One that exists is read at the next reconcile.
			return true, client.IgnoreAlreadyExists(fmt.Errorf("create the NetworkBridge %s of the nodes' main interface: %w", d.create.Name, err))
		}
		log.Info("created the NetworkBridge of the nodes' main interface", "bridge", d.create.Name,
			"everyNode", d.create.Spec.NodeSelector == nil)
		w.bridges = append(w.bridges, *d.create)
		return true, nil
	}
	if d.mark == "" {
		return true, nil
	}
	patch := client.MergeFrom(w.config.DeepCopy())
	if w.config.Annotations == nil {
		w.config.Annotations = map[string]string{}
	}
	w.config.Annotations[k4allv1alpha1.MainBridgeSeededAnnotation] = d.mark
	if err := r.Patch(ctx, w.config, patch); err != nil {
		return true, fmt.Errorf("note the main bridge's seed on the ClusterConfig: %w", err)
	}
	log.Info("decided what the cluster starts with on the nodes' main interface", "bridge", d.mark,
		"annotation", k4allv1alpha1.MainBridgeSeededAnnotation)
	return false, nil
}

// noteAsFound writes down, once, the generation the NetworkBridge of the main
// interface has when k4all finds it on a cluster whose nodes have the bridge
// from an older k4all: the one the seed made, or one an admin made before.
// A later generation is a change of its spec, which asks for the take-over
// (takeOverAsked); what an admin changed before, under a k4all that left the
// bridge as it was whatever the spec said, asks for nothing.
func (r *NetworkReconciler) noteAsFound(ctx context.Context, w *networkWorld) error {
	b := w.mainBridge()
	if b == nil || len(w.legacy) == 0 || !b.DeletionTimestamp.IsZero() {
		return nil
	}
	if _, noted := b.Annotations[k4allv1alpha1.MainBridgeAsFoundAnnotation]; noted {
		return nil
	}
	patch := client.MergeFrom(b.DeepCopy())
	if b.Annotations == nil {
		b.Annotations = map[string]string{}
	}
	b.Annotations[k4allv1alpha1.MainBridgeAsFoundAnnotation] = strconv.FormatInt(b.Generation, 10)
	if err := r.Patch(ctx, b, patch); err != nil {
		return fmt.Errorf("note the generation of the NetworkBridge %s as it was found: %w", b.Name, err)
	}
	return nil
}

// legacyPolicyOver says why the policy of the older k4all on a node says
// nothing of the node's bridge, and is deleted; "" when it does, or when
// nmstate does not report the node:
//   - nmstate failed to apply it, and the node has the bridge, up: a node
//     restored with its bridge (k4all#116), whose bridge k4all leaves as it
//     is (Adopted). The older k4all deleted the policy then, too;
//   - nmstate applied it, and the node has no such bridge any more: a bridge
//     removed under the older k4all, which never deleted a policy.
func (w *networkWorld) legacyPolicyOver(node string) string {
	policy, state := w.legacy[node], w.states[node]
	if policy == nil || state == nil {
		return ""
	}
	bridge := state.iface(k4allv1alpha1.MainBridgeName, nmstateOVSBridge)
	switch {
	case nncpFailed(policy):
		if bridge != nil && str(bridge, "state") == "up" {
			return "nmstate failed to apply it, and the node has the bridge, up: its network is left as it is"
		}
	case bridge == nil && nncpAvailableCondition(policy):
		return "the node has no such bridge any more"
	}
	return ""
}

// nncpAvailableCondition tells whether a policy's Available condition is
// true: nmstate applied it.
func nncpAvailableCondition(policy *unstructured.Unstructured) bool {
	conditions, _, _ := unstructured.NestedSlice(policy.Object, "status", "conditions")
	for _, c := range conditions {
		if m, ok := c.(map[string]interface{}); ok && str(m, "type") == nncpAvailable {
			return str(m, "status") == string(metav1.ConditionTrue)
		}
	}
	return false
}

// takenOverBy tells whether a node's own policy already counts the main
// bridge as the NetworkBridge's.
func takenOverBy(nncp *nodeNNCP) bool {
	return nncp != nil && slices.Contains(nncp.made, ifaceKey(nmstateOVSBridge, k4allv1alpha1.MainBridgeName))
}

// endTakeOvers deletes the policy of the older k4all on the nodes whose
// take-over is over: the node's own policy counts the bridge, nmstate
// applied it, and the node is ready. So it does with a policy that says
// nothing of the node's bridge (legacyPolicyOver). Deleting a policy changes
// nothing on a node.
func (r *NetworkReconciler) endTakeOvers(ctx context.Context, w *networkWorld) error {
	for i := range w.nodes {
		node := &w.nodes[i]
		nncp := w.nncps[node.Name]
		why := w.legacyPolicyOver(node.Name)
		if why == "" && takenOverBy(nncp) && nncp.state == nncpAvailable && nodeReady(node) {
			why = "the NetworkBridge has the node's main bridge now"
		}
		if w.legacy[node.Name] == nil || why == "" {
			continue
		}
		if err := r.deleteLegacyPolicy(ctx, w, node.Name, why); err != nil {
			return err
		}
	}
	return nil
}

// deleteLegacyPolicy deletes the policy the older k4all made for a node's
// main bridge.
func (r *NetworkReconciler) deleteLegacyPolicy(ctx context.Context, w *networkWorld, node, why string) error {
	policy := w.legacy[node]
	if policy == nil {
		return nil
	}
	// The policy that was read, not one made since under its name.
	var opts []client.DeleteOption
	if uid := policy.GetUID(); uid != "" {
		opts = append(opts, client.Preconditions{UID: &uid})
	}
	if err := r.Delete(ctx, policy, opts...); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete the policy %s of an older k4all: %w", policy.GetName(), err)
	}
	logf.FromContext(ctx).Info("deleted the policy an older k4all made for the node's main bridge", "node", node,
		"policy", policy.GetName(), "why", why)
	delete(w.legacy, node)
	return nil
}

// mainBridgeReady tells whether the NetworkBridge of the nodes' main
// interface is Ready: status.features.ovsBridgeReady of the ClusterConfig.
func mainBridgeReady(ctx context.Context, c client.Reader) (bool, error) {
	b := &k4allv1alpha1.NetworkBridge{}
	if err := c.Get(ctx, types.NamespacedName{Name: k4allv1alpha1.MainBridgeName}, b); err != nil {
		if apierrors.IsNotFound(err) || isNoMatchError(err) {
			return false, nil
		}
		return false, fmt.Errorf("read the NetworkBridge %s: %w", k4allv1alpha1.MainBridgeName, err)
	}
	return hooks.MainBridgeReady(b), nil
}
