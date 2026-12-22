package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// networkView is what one reconcile found and decided: the statuses of the
// bridges and of the networks are read off it.
type networkView struct {
	world       *networkWorld
	plan        networkPlan
	decision    rolloutDecision
	attachments map[string]attachmentsOf
	// held are the networks on each bridge.
	held map[string][]string
}

// noNmstate is what a node's status says on a cluster without nmstate.
const noNmstate = "nmstate is not installed on the cluster: it comes with features.ovsCni or features.ovsBridge of the ClusterConfig"

// piecePhase is the phase on a node of a bridge or of a network interface
// that is in the node's NNCP. same: nmstate applied that very piece
// already, so the node has it whatever the rollout does now. moving: the
// rollout has not ended for it.
func (v networkView) piecePhase(node string, same bool) (phase, message string, moving bool) {
	if same {
		return k4allv1alpha1.NetworkPhaseReady, "", false
	}
	step := v.decision.nodes[node]
	switch step.step {
	case rolloutDone:
		return k4allv1alpha1.NetworkPhaseReady, "", false
	case rolloutApplying:
		return k4allv1alpha1.NetworkPhaseApplying, "", true
	case rolloutFailed:
		return failedPhase(step.message), step.message, false
	}
	return k4allv1alpha1.NetworkPhasePending, step.message, !step.ended
}

// waitingMessage is why a node without a plan waits.
func (v networkView) waitingMessage(message string) string {
	if !v.world.nmstate {
		return noNmstate
	}
	return message
}

// pendingOn is the message of something that waits on a node, and whether
// it is still moving: not on a node the rollout passed by (not ready, or
// never reported by nmstate), whose objects can settle without it.
func (v networkView) pendingOn(node, message string) (string, bool) {
	if step := v.decision.nodes[node]; step.step == rolloutAbsent {
		return step.message, false
	}
	return v.waitingMessage(message), true
}

// bridgeOn is the status of a bridge of the plan on a node.
func (v networkView) bridgeOn(bridge, node string) (entry k4allv1alpha1.BridgeNodeStatus, moving bool) {
	p := v.plan.nodes[node]
	on := p.bridges[bridge]
	entry = k4allv1alpha1.BridgeNodeStatus{Name: node, Phase: on.phase, Message: on.message,
		Uplink: on.uplink, Bond: on.bond, CarriesNodeAddress: on.carries}
	switch {
	case on.phase == k4allv1alpha1.NetworkPhaseSkipped && v.remembered(node, ifaceKey(nmstateOVSBridge, bridge)):
		// The node left the nodeSelector, and still has the bridge.
		entry, moving = v.bridgeRemoval(bridge, node)
		entry.Message = "outside the nodeSelector: " + entry.Message
		return entry, moving
	case on.phase == k4allv1alpha1.NetworkPhasePending:
		entry.Message, moving = v.pendingOn(node, on.message)
		return entry, moving
	case on.phase != "":
		return entry, false
	}
	same := false
	if nncp, intent := v.world.nncps[node], p.intent.bridge(bridge); nncp != nil && intent != nil {
		same = nncp.applied.hasBridge(*intent)
	}
	entry.Phase, entry.Message, moving = v.piecePhase(node, same)
	return entry, moving
}

// remembered tells whether a node still has an interface k4all made:
// its plan, or without one its NNCP, remembers it.
func (v networkView) remembered(node, key string) bool {
	if p := v.plan.nodes[node]; p != nil && p.waiting == "" {
		return slices.Contains(p.made, key)
	}
	nncp := v.world.nncps[node]
	// Without nmstate nothing can remove it: the object is let go.
	return nncp != nil && v.world.nmstate && slices.Contains(nncp.made, key)
}

// kept tells whether some node keeps what it has of a bridge or a network
// whose plan failed.
func (v networkView) kept(of func(p *nodePlan) bool) bool {
	for _, p := range v.plan.nodes {
		if of(p) {
			return true
		}
	}
	return false
}

// removalOn is the status on a node of something being removed there.
func (v networkView) removalOn(node string) (phase, message string) {
	step := v.decision.nodes[node]
	if step.step == rolloutFailed {
		return failedPhase(step.message), step.message
	}
	if step.message != "" {
		return k4allv1alpha1.NetworkPhaseApplying, "being removed: " + step.message
	}
	return k4allv1alpha1.NetworkPhaseApplying, "being removed"
}

// bridgeRemoval is the status on a node of a bridge being removed there:
// it is deleted, or the node left its nodeSelector. moving: the removal
// goes on.
func (v networkView) bridgeRemoval(bridge, node string) (entry k4allv1alpha1.BridgeNodeStatus, moving bool) {
	entry = k4allv1alpha1.BridgeNodeStatus{Name: node}
	entry.Phase, entry.Message = v.removalOn(node)
	// Until it is gone it may carry the node's addresses still: Cilium
	// keeps it among its devices meanwhile.
	if state := v.world.states[node]; state != nil {
		entry.CarriesNodeAddress = addressed(state.iface(bridge, nmstateOVSInterface))
	}
	if p := v.plan.nodes[node]; p != nil && slices.Contains(p.stuck, bridge) {
		entry.Phase = k4allv1alpha1.NetworkPhaseFailed
		entry.Message = "the bridge carries the node's addresses and has no single uplink to give them back to: " +
			"it stays on the node until the addresses are moved by hand"
		return entry, false
	}
	return entry, entry.Phase == k4allv1alpha1.NetworkPhaseApplying && !v.decision.nodes[node].ended
}

// portRemoval is the status on a node of a network's interface being
// removed there while the network stays: why says why the node no longer
// gets it. moving: the removal goes on.
func (v networkView) portRemoval(node, why string) (phase, message string, moving bool) {
	phase, message = v.removalOn(node)
	if phase != k4allv1alpha1.NetworkPhaseApplying {
		return phase, why + "; the removal of its interface failed: " + message, false
	}
	return phase, why + "; its interface is " + message, !v.decision.nodes[node].ended
}

// summary is the message of a bridge or of a network from its nodes': the
// first node that is not well, or how many are.
func summary(phase string, names, phases, messages []string) string {
	ready, concerned := 0, 0
	for i := range names {
		switch phases[i] {
		case k4allv1alpha1.NetworkPhaseSkipped:
		case k4allv1alpha1.NetworkPhaseReady, k4allv1alpha1.NetworkPhaseAdopted:
			ready++
			concerned++
		default:
			concerned++
		}
	}
	for i := range names {
		if phases[i] == phase && phase != k4allv1alpha1.NetworkPhaseReady {
			text := fmt.Sprintf("%d of %d nodes ready; node %s: %s", ready, concerned, names[i], strings.ToLower(phases[i]))
			if messages[i] != "" {
				text = fmt.Sprintf("%d of %d nodes ready; node %s: %s", ready, concerned, names[i], messages[i])
			}
			return text
		}
	}
	if concerned == 0 {
		return "no node is concerned"
	}
	return fmt.Sprintf("ready on %d of %d nodes", ready, concerned)
}

// networkReadyCondition is the Ready condition of a phase.
func networkReadyCondition(phase, message string, generation int64) metav1.Condition {
	c := metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: phase, Message: message, ObservedGeneration: generation}
	if phase == k4allv1alpha1.NetworkPhaseReady {
		c.Status = metav1.ConditionTrue
	}
	return c
}

// bridgeStatus is a bridge's status but its confirmation. settled: its
// rollout has ended; gone: it is being deleted and no node has it.
func (v networkView) bridgeStatus(b *k4allv1alpha1.NetworkBridge) (status k4allv1alpha1.NetworkBridgeStatus, settled, gone bool) {
	status = *b.Status.DeepCopy()
	status.ObservedGeneration = b.Generation
	status.Nodes = nil
	deleting, networks := !b.DeletionTimestamp.IsZero(), v.held[b.Name]
	settled = true
	var names, phases, messages []string
	left := 0
	for _, node := range v.world.nodes {
		var entry k4allv1alpha1.BridgeNodeStatus
		if deleting && len(networks) == 0 {
			if !v.remembered(node.Name, ifaceKey(nmstateOVSBridge, b.Name)) {
				continue
			}
			left++
			entry, _ = v.bridgeRemoval(b.Name, node.Name)
		} else {
			moving := false
			entry, moving = v.bridgeOn(b.Name, node.Name)
			settled = settled && !moving
		}
		status.Nodes = append(status.Nodes, entry)
		names, phases, messages = append(names, entry.Name), append(phases, entry.Phase), append(messages, entry.Message)
	}
	status.Phase = networkPhaseOf(phases)
	status.Message = summary(status.Phase, names, phases, messages)
	switch {
	case deleting && len(networks) > 0:
		status.Message = fmt.Sprintf("the bridge is not removed: it has the networks %s on it; delete them first",
			strings.Join(networks, ", "))
	case deleting && left == 0:
		gone = true
		status.Message = "removed from every node"
	case deleting:
		if status.Phase == k4allv1alpha1.NetworkPhaseReady {
			status.Phase = k4allv1alpha1.NetworkPhaseApplying
		}
	case v.plan.bridgeErrors[b.Name] != "":
		status.Phase, status.Message = k4allv1alpha1.NetworkPhaseFailed, v.plan.bridgeErrors[b.Name]
		if v.kept(func(p *nodePlan) bool { return p.bridges[b.Name].kept }) {
			status.Message += keepsSeparator + nodesKeepNote
		}
	}
	meta.SetStatusCondition(&status.Conditions, networkReadyCondition(status.Phase, status.Message, b.Generation))
	return status, settled, gone
}

// networkStatus is a network's status but its confirmation; settled and
// gone as bridgeStatus's.
//
//nolint:gocyclo // one decision table, read top to bottom
func (v networkView) networkStatus(n *k4allv1alpha1.ClusterNetwork) (status k4allv1alpha1.ClusterNetworkStatus, settled, gone bool) {
	status = *n.Status.DeepCopy()
	status.ObservedGeneration = n.Generation
	status.Nodes, status.Attachments, status.InterfaceName = nil, nil, ""
	name := networkInterfaceName(n.Name)
	if n.Spec.NodeAccess != nil {
		status.InterfaceName = name
	}
	deleting := !n.DeletionTimestamp.IsZero()
	attachments := v.attachments[n.Name]
	settled = true
	finish := func() (k4allv1alpha1.ClusterNetworkStatus, bool, bool) {
		meta.SetStatusCondition(&status.Conditions, networkReadyCondition(status.Phase, status.Message, n.Generation))
		return status, settled, gone
	}
	if why := v.plan.networkErrors[n.Name]; why != "" && !deleting {
		status.Phase, status.Message = k4allv1alpha1.NetworkPhaseFailed, why
		if v.kept(func(p *nodePlan) bool { return p.networks[n.Name].kept }) {
			status.Message += keepsSeparator + nodesKeepNote
		}
		// Its attachments stay as they are too (reconcileAttachments).
		if status.Attachments = attachments.refs; len(status.Attachments) > 0 {
			status.Message += keepsSeparator + "its attachments stay as they are"
		}
		return finish()
	}

	var names, phases, messages []string
	left := 0
	for _, node := range v.world.nodes {
		entry := k4allv1alpha1.NetworkNodeStatus{Name: node.Name}
		p := v.plan.nodes[node.Name]
		on := p.networks[n.Name]
		switch {
		case deleting:
			if !v.remembered(node.Name, ifaceKey(nmstateOVSInterface, name)) {
				continue
			}
			left++
			entry.Phase, entry.Message = v.removalOn(node.Name)
		case on.phase == k4allv1alpha1.NetworkPhasePending:
			// It waits for its bridge there, or for nmstate.
			entry.Phase, entry.Message = on.phase, v.waitingMessage(on.message)
			if bridge := p.bridges[n.Spec.Bridge]; p.waiting != "" || bridge.phase == k4allv1alpha1.NetworkPhasePending {
				moving := false
				entry.Message, moving = v.pendingOn(node.Name, on.message)
				settled = settled && !moving
			}
		case on.phase == k4allv1alpha1.NetworkPhaseSkipped && v.remembered(node.Name, ifaceKey(nmstateOVSInterface, name)):
			// The node no longer gets the network's interface (it left the
			// bridge's nodeSelector, or lost its address), and has it still.
			moving := false
			entry.Phase, entry.Message, moving = v.portRemoval(node.Name, on.message)
			settled = settled && !moving
		case on.phase != "":
			entry.Phase, entry.Message = on.phase, on.message
		case on.port:
			same := false
			if nncp, intent := v.world.nncps[node.Name], p.intent.port(name); nncp != nil && intent != nil {
				same = nncp.applied.hasPort(*intent)
			}
			moving := false
			entry.Phase, entry.Message, moving = v.piecePhase(node.Name, same)
			settled = settled && !moving
		default:
			// Nothing of the network is on the node itself: it is there
			// when its bridge is.
			bridge, moving := v.bridgeOn(n.Spec.Bridge, node.Name)
			entry.Phase = k4allv1alpha1.NetworkPhaseReady
			if bridge.Phase != k4allv1alpha1.NetworkPhaseReady && bridge.Phase != k4allv1alpha1.NetworkPhaseAdopted {
				entry.Phase = k4allv1alpha1.NetworkPhasePending
				entry.Message = fmt.Sprintf("waits for the bridge %s on this node", n.Spec.Bridge)
			}
			settled = settled && !moving
		}
		if state := v.world.states[node.Name]; state != nil && on.port && !deleting {
			if list := addresses(state.iface(name, nmstateOVSInterface)); len(list) > 0 {
				entry.Address = list[0]
			}
		}
		status.Nodes = append(status.Nodes, entry)
		names, phases, messages = append(names, entry.Name), append(phases, entry.Phase), append(messages, entry.Message)
	}
	status.Phase = networkPhaseOf(phases)
	status.Message = summary(status.Phase, names, phases, messages)
	switch {
	case deleting && left == 0 && attachments.left == 0:
		gone = true
		status.Message = "removed from every node"
	case deleting:
		if status.Phase == k4allv1alpha1.NetworkPhaseReady {
			status.Phase = k4allv1alpha1.NetworkPhaseApplying
		}
	default:
		status.Attachments = attachments.refs
		if attachments.waiting != "" {
			// The nodes' side still works; VMs and pods wait.
			if status.Phase == k4allv1alpha1.NetworkPhaseReady {
				status.Phase = k4allv1alpha1.NetworkPhasePending
				status.Message = attachments.waiting
			} else {
				status.Message += "; " + attachments.waiting
			}
		}
	}
	return finish()
}

// sameSpec tells whether spec is the one of a last-confirmed-spec
// annotation.
func sameSpec[S any](last string, spec *S) bool {
	var confirmed S
	return last != "" && json.Unmarshal([]byte(last), &confirmed) == nil && equality.Semantic.DeepEqual(&confirmed, spec)
}

// confirmAnnotations writes a confirmation's decision into an object's
// annotations, and tells whether they changed.
func confirmAnnotations(obj client.Object, d confirmDecision, spec interface{}) bool {
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	changed := false
	if d.record {
		raw, _ := json.Marshal(spec)
		if annotations[k4allv1alpha1.NetworkLastConfirmedSpecAnnotation] != string(raw) {
			annotations[k4allv1alpha1.NetworkLastConfirmedSpecAnnotation] = string(raw)
			changed = true
		}
	}
	// A revert drops the timeout with the write that puts the spec back.
	if _, has := annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation]; has && d.dropTimeout && !d.revert && !d.remove {
		delete(annotations, k4allv1alpha1.NetworkConfirmTimeoutAnnotation)
		changed = true
	}
	if changed {
		obj.SetAnnotations(annotations)
	}
	return changed
}

// nodeEvents writes the Events of what changed on the nodes between two
// statuses of a bridge or of a network: applied, or failed.
func (r *NetworkReconciler) nodeEvents(obj client.Object, before, after map[string][2]string) {
	for _, node := range sortedKeys(after) {
		was, is := before[node][0], after[node][0]
		if was == is {
			continue
		}
		switch is {
		case k4allv1alpha1.NetworkPhaseReady:
			if was != "" {
				r.event(obj, false, "AppliedOnNode", fmt.Sprintf("applied on node %s", node))
			}
		case k4allv1alpha1.NetworkPhaseFailed, k4allv1alpha1.NetworkPhaseRolledBack:
			note := fmt.Sprintf("failed on node %s: %s", node, after[node][1])
			if is == k4allv1alpha1.NetworkPhaseRolledBack {
				note = fmt.Sprintf("nmstate rolled node %s back: %s", node, after[node][1])
			}
			r.event(obj, true, "FailedOnNode", note)
		}
	}
}

// onEveryNode tells whether every node has a bridge or a network as its
// spec says, from their phases.
func onEveryNode(nodes map[string][2]string) bool {
	for _, n := range nodes {
		switch n[0] {
		case k4allv1alpha1.NetworkPhaseReady, k4allv1alpha1.NetworkPhaseSkipped, k4allv1alpha1.NetworkPhaseAdopted:
		default:
			return false
		}
	}
	return true
}

// removing is the confirmation of an object being deleted: a new object
// nobody confirmed is Reverting while the nodes still have it, and says
// which.
func removing(c *k4allv1alpha1.NetworkConfirmation, nodes string, gone bool) *k4allv1alpha1.NetworkConfirmation {
	if c == nil || c.State != confirmationReverting || gone {
		return c
	}
	base, _, _ := strings.Cut(c.Message, "; ")
	out := c.DeepCopy()
	out.Message = base + "; not removed from every node yet: " + nodes
	return out
}

// invalidTimeoutEvent writes the Event of a confirm timeout that is no
// duration, once: when the object's message comes to say so.
func (r *NetworkReconciler) invalidTimeoutEvent(obj client.Object, before, after string) {
	if why := confirmTimeoutError(obj.GetAnnotations()); why != "" && obj.GetDeletionTimestamp().IsZero() &&
		strings.HasPrefix(after, why) && !strings.HasPrefix(before, why) {
		r.event(obj, true, "InvalidConfirmTimeout", why)
	}
}

func bridgeNodePhases(nodes []k4allv1alpha1.BridgeNodeStatus) map[string][2]string {
	out := map[string][2]string{}
	for _, n := range nodes {
		out[n.Name] = [2]string{n.Phase, n.Message}
	}
	return out
}

func networkNodePhases(nodes []k4allv1alpha1.NetworkNodeStatus) map[string][2]string {
	out := map[string][2]string{}
	for _, n := range nodes {
		out[n.Name] = [2]string{n.Phase, n.Message}
	}
	return out
}

// writeStatuses writes the status of every bridge and network, runs their
// confirmations, and lets go of those that are deleted and gone. It
// returns how soon to look again (a confirmation's deadline).
//
//nolint:gocyclo // one decision table, read top to bottom
func (r *NetworkReconciler) writeStatuses(ctx context.Context, v networkView) (time.Duration, error) {
	var requeue time.Duration
	sooner := func(d time.Duration) {
		if d > 0 && (requeue == 0 || d < requeue) {
			requeue = d
		}
	}
	for i := range v.world.bridges {
		b := &v.world.bridges[i]
		status, settled, gone := v.bridgeStatus(b)
		before := b.Status.DeepCopy()
		last := b.Annotations[k4allv1alpha1.NetworkLastConfirmedSpecAnnotation]
		var d confirmDecision
		if b.DeletionTimestamp.IsZero() {
			d = decideConfirmation(confirmInput{generation: b.Generation, annotations: b.Annotations, everConfirmed: last != "",
				sameAsConfirmed: sameSpec(last, &b.Spec), status: before.Confirmation, settled: settled,
				onNodes: settled && onEveryNode(bridgeNodePhases(status.Nodes)), nodes: status.Message, now: r.now()})
			if confirmAnnotations(b, d, b.Spec) {
				if err := r.Update(ctx, b); err != nil {
					return 0, err
				}
			}
			status.Confirmation = d.status
		} else {
			status.Confirmation = removing(status.Confirmation, status.Message, gone)
		}
		b.Status = status
		if !equality.Semantic.DeepEqual(before, &b.Status) {
			if err := r.Status().Update(ctx, b); err != nil {
				return 0, err
			}
		}
		r.nodeEvents(b, bridgeNodePhases(before.Nodes), bridgeNodePhases(status.Nodes))
		r.invalidTimeoutEvent(b, before.Message, status.Message)
		r.event(b, d.reason == confirmationReverted, d.reason, d.note)
		switch {
		case d.revert:
			var spec k4allv1alpha1.NetworkBridgeSpec
			if err := json.Unmarshal([]byte(last), &spec); err != nil {
				return 0, fmt.Errorf("the last confirmed spec of the NetworkBridge %s: %w", b.Name, err)
			}
			b.Spec = spec
			delete(b.Annotations, k4allv1alpha1.NetworkConfirmTimeoutAnnotation)
			if err := r.Update(ctx, b); err != nil {
				return 0, err
			}
			sooner(time.Second)
		case d.remove:
			if err := r.Delete(ctx, b); err != nil && !apierrors.IsNotFound(err) {
				return 0, err
			}
			sooner(time.Second)
		case gone && controllerutil.RemoveFinalizer(b, networkFinalizer):
			if err := r.Update(ctx, b); err != nil && !apierrors.IsNotFound(err) {
				return 0, err
			}
		}
		sooner(d.requeue)
	}
	for i := range v.world.networks {
		n := &v.world.networks[i]
		status, settled, gone := v.networkStatus(n)
		before := n.Status.DeepCopy()
		last := n.Annotations[k4allv1alpha1.NetworkLastConfirmedSpecAnnotation]
		var d confirmDecision
		if n.DeletionTimestamp.IsZero() {
			d = decideConfirmation(confirmInput{generation: n.Generation, annotations: n.Annotations, everConfirmed: last != "",
				sameAsConfirmed: sameSpec(last, &n.Spec), status: before.Confirmation, settled: settled,
				onNodes: settled && onEveryNode(networkNodePhases(status.Nodes)), nodes: status.Message, now: r.now()})
			if confirmAnnotations(n, d, n.Spec) {
				if err := r.Update(ctx, n); err != nil {
					return 0, err
				}
			}
			status.Confirmation = d.status
		} else {
			status.Confirmation = removing(status.Confirmation, status.Message, gone)
		}
		n.Status = status
		if !equality.Semantic.DeepEqual(before, &n.Status) {
			if err := r.Status().Update(ctx, n); err != nil {
				return 0, err
			}
		}
		r.nodeEvents(n, networkNodePhases(before.Nodes), networkNodePhases(status.Nodes))
		r.invalidTimeoutEvent(n, before.Message, status.Message)
		r.event(n, d.reason == confirmationReverted, d.reason, d.note)
		switch {
		case d.revert:
			var spec k4allv1alpha1.ClusterNetworkSpec
			if err := json.Unmarshal([]byte(last), &spec); err != nil {
				return 0, fmt.Errorf("the last confirmed spec of the ClusterNetwork %s: %w", n.Name, err)
			}
			n.Spec = spec
			delete(n.Annotations, k4allv1alpha1.NetworkConfirmTimeoutAnnotation)
			if err := r.Update(ctx, n); err != nil {
				return 0, err
			}
			sooner(time.Second)
		case d.remove:
			if err := r.Delete(ctx, n); err != nil && !apierrors.IsNotFound(err) {
				return 0, err
			}
			sooner(time.Second)
		case gone && controllerutil.RemoveFinalizer(n, networkFinalizer):
			if err := r.Update(ctx, n); err != nil && !apierrors.IsNotFound(err) {
				return 0, err
			}
		case !n.DeletionTimestamp.IsZero() && v.attachments[n.Name].left > 0:
			sooner(time.Second)
		}
		sooner(d.requeue)
	}
	return requeue, nil
}
