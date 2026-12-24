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
	// networksOn are the networks on each bridge.
	networksOn map[string][]string
}

// noNmstate is what a node's status says on a cluster without nmstate.
const noNmstate = "nmstate is not installed on the cluster: it comes with features.ovsCni or features.ovsBridge of the ClusterConfig"

// nodeView is what a status says of a node: its phase, its message and
// its reason.
type nodeView struct{ phase, message, reason string }

// piecePhase is the phase on a node of a bridge or of a network interface
// that is in the node's NNCP. same: nmstate applied that very piece
// already, so the node has it whatever the rollout does now. moving: the
// rollout has not ended for it.
func (v networkView) piecePhase(node string, same bool) (nodeView, bool) {
	if same {
		return nodeView{phase: k4allv1alpha1.NetworkPhaseReady}, false
	}
	return stepView(v.decision.nodes[node])
}

// stepView is a step of the rollout as a status says it; moving as
// piecePhase's.
func stepView(step rolloutStep) (nodeView, bool) {
	switch step.step {
	case rolloutDone:
		return nodeView{phase: k4allv1alpha1.NetworkPhaseReady}, false
	case rolloutApplying:
		return nodeView{phase: k4allv1alpha1.NetworkPhaseApplying, message: step.message, reason: step.reason}, true
	case rolloutFailed:
		return nodeView{phase: failedPhase(step.message), message: step.message, reason: step.reason}, false
	}
	return nodeView{phase: k4allv1alpha1.NetworkPhasePending, message: step.message, reason: step.reason}, !step.ended
}

// waitingMessage is why a node without a plan waits, and its reason.
func (v networkView) waitingMessage(message, reason string) (string, string) {
	if !v.world.nmstate {
		return noNmstate, k4allv1alpha1.NetworkReasonNoNmstate
	}
	return message, reason
}

// pendingOn is the message and the reason of something that waits on a
// node, and whether it is still moving: not on a node the rollout passed by
// (not ready, or never reported by nmstate), whose objects can settle
// without it.
func (v networkView) pendingOn(node, message, reason string) (string, string, bool) {
	if step := v.decision.nodes[node]; step.step == rolloutAbsent {
		return step.message, step.reason, false
	}
	message, reason = v.waitingMessage(message, reason)
	return message, reason, true
}

// bridgeOn is the status of a bridge of the plan on a node.
func (v networkView) bridgeOn(bridge, node string) (entry k4allv1alpha1.BridgeNodeStatus, moving bool) {
	entry, moving = v.bridgeOnPlan(bridge, node)
	// Whether the bridge carries the node's address is, beyond what the
	// plan makes of the spec, what the node has: Cilium's devices follow it,
	// and a bridge that leaves them under a node's address stops the agent
	// there at its next start. A plan that fails, a node outside the
	// bridge's nodeSelector that still has the bridge of an older k4all, and
	// a node nmstate does not report say nothing of it by themselves.
	switch state := v.world.states[node]; {
	case entry.CarriesNodeAddress:
	case state == nil:
		entry.CarriesNodeAddress = v.carried(bridge, node) ||
			(bridge == k4allv1alpha1.MainBridgeName && v.world.hasLegacyBridge(node))
	default:
		entry.CarriesNodeAddress = state.iface(bridge, nmstateOVSBridge) != nil && addressed(state.iface(bridge, nmstateOVSInterface))
	}
	if entry.Reason == k4allv1alpha1.NetworkReasonApplyFailed && bridge == k4allv1alpha1.MainBridgeName &&
		takenOverBy(v.world.nncps[node]) && v.world.legacy[node] != nil {
		entry.Message += takeOverFailedNote(node)
	}
	return entry, moving
}

// takeOverFailedNote says, of a node where nmstate failed to apply the
// take-over of the main bridge, how to go on.
func takeOverFailedNote(node string) string {
	return fmt.Sprintf(". nmstate put the node back as it was: it keeps the bridge, with the policy of the older k4all, and works. "+
		"The nodes after it are not taken over. To try again, delete the policy %s: k4all writes it again "+
		"(on the node that holds the API VIP, move the VIP to another node first)", networkNNCPName(node))
}

// bridgeOnPlan is the status of a bridge on a node as the plan and the
// rollout say it.
func (v networkView) bridgeOnPlan(bridge, node string) (entry k4allv1alpha1.BridgeNodeStatus, moving bool) {
	p := v.plan.nodes[node]
	on := p.bridges[bridge]
	entry = k4allv1alpha1.BridgeNodeStatus{Name: node, Phase: on.phase, Message: on.message, Reason: on.reason,
		Uplink: on.uplink, Bond: on.bond, CarriesNodeAddress: on.carries}
	switch {
	case on.phase == k4allv1alpha1.NetworkPhaseSkipped && v.remembered(node, ifaceKey(nmstateOVSBridge, bridge)):
		// The node left the nodeSelector, and still has the bridge.
		entry, moving = v.bridgeRemoval(bridge, node, k4allv1alpha1.NetworkReasonOutsideSelector)
		entry.Message = "outside the nodeSelector: " + entry.Message
		return entry, moving
	case on.phase == k4allv1alpha1.NetworkPhasePending:
		if step, waits := v.decision.cilium[node]; waits && on.reason == k4allv1alpha1.NetworkReasonWaitsForCilium {
			view, moving := stepView(step)
			entry.Phase, entry.Message, entry.Reason = view.phase, view.message, view.reason
			return entry, moving
		}
		entry.Message, entry.Reason, moving = v.pendingOn(node, on.message, on.reason)
		return entry, moving
	case on.phase == k4allv1alpha1.NetworkPhaseAdopted:
		if waits := v.world.waitsForConfirmation(bridge, node); waits != "" {
			entry.Reason, entry.Message = k4allv1alpha1.NetworkReasonWaitsForTakeOver, waits
		}
		return entry, false
	case on.phase != "":
		return entry, false
	}
	same := false
	if nncp, intent := v.world.nncps[node], p.intent.bridge(bridge); nncp != nil && intent != nil {
		// nmstate moved the address: the bridge is done when the API VIP is.
		same = nncp.applied.hasBridge(*intent) && (nncp.vip == nil || nncp.vip.To != bridge)
	}
	view, moving := v.piecePhase(node, same)
	if on.takenOver && view.phase == k4allv1alpha1.NetworkPhasePending {
		// The bridge of an older k4all, before its take-over: the node has
		// it and it works, so it is Adopted and nothing waits for it.
		entry.Phase, entry.Reason = k4allv1alpha1.NetworkPhaseAdopted, k4allv1alpha1.NetworkReasonWaitsForTakeOver
		entry.Message = "the node has this bridge from an older k4all: the NetworkBridge takes it over when the node's turn comes, " +
			"and nothing moves on the node"
		if view.message != "" {
			entry.Message += " (" + view.message + ")"
		}
		return entry, false
	}
	entry.Phase, entry.Message, entry.Reason = view.phase, view.message, view.reason
	return entry, moving
}

// remembered tells whether a node still has an interface k4all made:
// its plan, or without one its NNCP, remembers it.
func (v networkView) remembered(node, key string) bool {
	if nncp := v.world.nncps[node]; nncp != nil && nncp.vip != nil && key == ifaceKey(nmstateOVSBridge, nncp.vip.From) {
		// It gave the node's address back, and the API VIP has not followed:
		// its removal is not over.
		return true
	}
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
// it is deleted (reason Removing), or the node left its nodeSelector
// (OutsideSelector). moving: the removal goes on.
func (v networkView) bridgeRemoval(bridge, node, reason string) (entry k4allv1alpha1.BridgeNodeStatus, moving bool) {
	entry = k4allv1alpha1.BridgeNodeStatus{Name: node, Reason: reason}
	entry.Phase, entry.Message = v.removalOn(node)
	// Until it is gone it may carry the node's addresses still: Cilium
	// keeps it among its devices meanwhile.
	// A node nmstate does not report keeps what the status said of it: the
	// bridge leaves the devices only once no node is known to have it.
	if state := v.world.states[node]; state != nil {
		entry.CarriesNodeAddress = addressed(state.iface(bridge, nmstateOVSInterface))
	} else {
		entry.CarriesNodeAddress = v.carried(bridge, node)
	}
	if p := v.plan.nodes[node]; p != nil && slices.Contains(p.stuck, bridge) {
		entry.Phase, entry.Reason = k4allv1alpha1.NetworkPhaseFailed, k4allv1alpha1.NetworkReasonStuck
		entry.Message = "the bridge carries the node's addresses and has no single uplink to give them back to: " +
			"it stays on the node until the addresses are moved by hand"
		return entry, false
	}
	return entry, entry.Phase == k4allv1alpha1.NetworkPhaseApplying && !v.decision.nodes[node].ended
}

// carried is what the status of a bridge said last of a node: whether the
// bridge carries the node's addresses there.
func (v networkView) carried(bridge, node string) bool {
	for i := range v.world.bridges {
		if v.world.bridges[i].Name != bridge {
			continue
		}
		for _, n := range v.world.bridges[i].Status.Nodes {
			if n.Name == node {
				return n.CarriesNodeAddress
			}
		}
	}
	return false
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

// phaseReadyCondition is the Ready condition of a bridge, a network or a
// firewall rule: true when it is ready, its phase as the reason.
func phaseReadyCondition(ready bool, phase, message string, generation int64) metav1.Condition {
	c := metav1.Condition{Type: "Ready", Status: metav1.ConditionFalse, Reason: phase, Message: message, ObservedGeneration: generation}
	if ready {
		c.Status = metav1.ConditionTrue
	}
	return c
}

// bridgeStatus is a bridge's status but its confirmation. settled: its
// rollout has ended; gone: it is being deleted and no node has it. A bridge
// that is being deleted while something uses it stays as it is, and its
// condition InUse says what uses it.
func (v networkView) bridgeStatus(b *k4allv1alpha1.NetworkBridge) (status k4allv1alpha1.NetworkBridgeStatus, settled, gone bool) {
	status = *b.Status.DeepCopy()
	status.ObservedGeneration = b.Generation
	status.Nodes = nil
	deleting, networks := !b.DeletionTimestamp.IsZero(), v.networksOn[b.Name]
	// held: it is being deleted, and stays while something uses it.
	held := ""
	if deleting {
		held = inUseMessage(networks, v.world.inUse[b.Name])
		if c := b.Status.Confirmation; held != "" && c != nil && c.State == confirmationReverting {
			held += heldRevertNote
		}
	}
	// A main bridge that is being deleted first takes over the nodes that
	// have it from an older k4all.
	finishing := v.world.finishesTakeOver(b)
	settled = true
	var names, phases, messages []string
	left := 0
	for _, node := range v.world.nodes {
		var entry k4allv1alpha1.BridgeNodeStatus
		if deleting && held == "" && finishing == "" {
			if !v.remembered(node.Name, ifaceKey(nmstateOVSBridge, b.Name)) {
				continue
			}
			left++
			entry, _ = v.bridgeRemoval(b.Name, node.Name, k4allv1alpha1.NetworkReasonRemoving)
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
	// Nodes that have the main bridge from an older k4all, while nobody
	// asked for the take-over.
	waits := ""
	if b.Name == k4allv1alpha1.MainBridgeName && bridgeConfirmed(b) && !v.world.takeOverAsked(b) {
		adopted := 0
		for _, entry := range status.Nodes {
			if entry.Phase == k4allv1alpha1.NetworkPhaseAdopted && entry.Reason == k4allv1alpha1.NetworkReasonWaitsForTakeOver {
				adopted++
			}
		}
		if adopted > 0 {
			waits = fmt.Sprintf("%d of %d nodes have this bridge from an install before v0.8.0, and k4all leaves it as it is there: "+
				"what is on it works as before. k4all takes it over, one node at a time and without moving a node's address, when this "+
				"NetworkBridge is changed or deleted, or when asked: %s", adopted, len(status.Nodes), takeOverCommand)
		}
	}
	switch {
	case held != "":
		status.Message = held
	case finishing != "":
		status.Message = finishing + takeOverRetryNote
	case waits != "" && status.Phase == k4allv1alpha1.NetworkPhaseReady:
		status.Message = waits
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
	meta.SetStatusCondition(&status.Conditions, phaseReadyCondition(status.Phase == k4allv1alpha1.NetworkPhaseReady, status.Phase, status.Message, b.Generation))
	if held != "" {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: bridgeInUseCondition, Status: metav1.ConditionTrue,
			Reason: bridgeInUseReason, Message: held, ObservedGeneration: b.Generation})
	} else {
		meta.RemoveStatusCondition(&status.Conditions, bridgeInUseCondition)
	}
	setWaitsForTakeOver(&status.Conditions, waits, b.Generation)
	return status, settled, gone
}

// takeOverRetryNote ends the message of a main bridge whose delete first
// finishes the take-over: what to do when a node does not get there.
const takeOverRetryNote = ". A node whose take-over failed says in its entry why, and how to go on; " +
	"the spec of this object can still be changed while it is being deleted"

// setWaitsForTakeOver sets or removes the condition of an object that waits
// for the take-over of the main bridge to be asked for.
func setWaitsForTakeOver(conditions *[]metav1.Condition, message string, generation int64) {
	if message == "" {
		meta.RemoveStatusCondition(conditions, k4allv1alpha1.NetworkConditionWaitsForTakeOver)
		return
	}
	meta.SetStatusCondition(conditions, metav1.Condition{Type: k4allv1alpha1.NetworkConditionWaitsForTakeOver, Status: metav1.ConditionTrue,
		Reason: k4allv1alpha1.NetworkTakeOverOnDemandReason, Message: message, ObservedGeneration: generation})
}

// networkStatus is a network's status but its confirmation; settled and
// gone as bridgeStatus's.
func (v networkView) networkStatus(n *k4allv1alpha1.ClusterNetwork) (status k4allv1alpha1.ClusterNetworkStatus, settled, gone bool) {
	status = *n.Status.DeepCopy()
	status.ObservedGeneration = n.Generation
	status.Nodes, status.Attachments, status.InterfaceName = nil, nil, ""
	if n.Spec.NodeAccess != nil {
		status.InterfaceName = networkInterfaceName(n.Name)
	}
	// A network that is being deleted while pods are on it is as one that
	// is not, and says what holds it.
	deleting := v.world.networkGoes(n)
	held := ""
	if !n.DeletionTimestamp.IsZero() {
		held = networkInUseMessage(v.world.networkUse[n.Name])
		if c := n.Status.Confirmation; held != "" && c != nil && c.State == confirmationReverting {
			held += heldNetworkRevertNote
		}
	}
	attachments := v.attachments[n.Name]
	settled = true
	if why := v.plan.networkErrors[n.Name]; why != "" && !deleting {
		status.Phase, status.Message = k4allv1alpha1.NetworkPhaseFailed, why
		if v.kept(func(p *nodePlan) bool { return p.networks[n.Name].kept }) {
			status.Message += keepsSeparator + nodesKeepNote
		}
		// Its attachments stay as they are too (reconcileAttachments).
		if status.Attachments = attachments.refs; len(status.Attachments) > 0 {
			status.Message += keepsSeparator + "its attachments stay as they are"
		}
	} else {
		var left int
		left, settled = v.networkNodes(n, &status, deleting)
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
			if attachments.waiting == "" {
				break
			}
			// The nodes' side still works; VMs and pods wait.
			if status.Phase == k4allv1alpha1.NetworkPhaseReady {
				status.Phase, status.Message = k4allv1alpha1.NetworkPhasePending, attachments.waiting
			} else {
				status.Message += "; " + attachments.waiting
			}
		}
	}
	if held != "" {
		status.Message = held
	}
	meta.SetStatusCondition(&status.Conditions, phaseReadyCondition(status.Phase == k4allv1alpha1.NetworkPhaseReady, status.Phase, status.Message, n.Generation))
	if held != "" {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: networkInUseCondition, Status: metav1.ConditionTrue,
			Reason: networkInUseReason, Message: held, ObservedGeneration: n.Generation})
	} else {
		meta.RemoveStatusCondition(&status.Conditions, networkInUseCondition)
	}
	return status, settled, gone
}

// networkNodes puts a network's nodes, and the phase and message they make,
// into its status. left: being deleted, how many nodes have it still;
// settled: its rollout has ended.
func (v networkView) networkNodes(n *k4allv1alpha1.ClusterNetwork, status *k4allv1alpha1.ClusterNetworkStatus, deleting bool) (left int, settled bool) {
	settled = true
	name := networkInterfaceName(n.Name)
	var names, phases, messages []string
	for _, node := range v.world.nodes {
		if deleting && !v.remembered(node.Name, ifaceKey(nmstateOVSInterface, name)) {
			continue
		}
		entry, moving := v.networkOn(n, node.Name)
		if deleting {
			left++
		}
		settled = settled && !moving
		status.Nodes = append(status.Nodes, entry)
		names, phases, messages = append(names, entry.Name), append(phases, entry.Phase), append(messages, entry.Message)
	}
	status.Phase = networkPhaseOf(phases)
	status.Message = summary(status.Phase, names, phases, messages)
	return left, settled
}

// networkOn is a network's status on a node. moving: its rollout there has
// not ended.
func (v networkView) networkOn(n *k4allv1alpha1.ClusterNetwork, node string) (entry k4allv1alpha1.NetworkNodeStatus, moving bool) {
	entry.Name = node
	name := networkInterfaceName(n.Name)
	p := v.plan.nodes[node]
	on := p.networks[n.Name]
	switch {
	case v.world.networkGoes(n):
		entry.Phase, entry.Message = v.removalOn(node)
		entry.Reason = k4allv1alpha1.NetworkReasonRemoving
		return entry, false
	case on.phase == k4allv1alpha1.NetworkPhasePending:
		// It waits for its bridge there, or for nmstate.
		entry.Phase = on.phase
		entry.Message, entry.Reason = v.waitingMessage(on.message, on.reason)
		if bridge := p.bridges[n.Spec.Bridge]; p.waiting != "" || bridge.phase == k4allv1alpha1.NetworkPhasePending {
			entry.Message, entry.Reason, moving = v.pendingOn(node, on.message, on.reason)
			if step, waits := v.decision.cilium[node]; waits && bridge.reason == k4allv1alpha1.NetworkReasonWaitsForCilium {
				entry.Message, moving = waitsForBridgeMessage(n.Spec.Bridge, step.message), !step.ended && step.step != rolloutFailed
				entry.Reason = busyReason(entry.Reason, step.reason)
			}
		}
	case on.phase == k4allv1alpha1.NetworkPhaseSkipped && v.remembered(node, ifaceKey(nmstateOVSInterface, name)):
		// The node no longer gets the network's interface (it left the
		// bridge's nodeSelector, or lost its address), and has it still.
		entry.Phase, entry.Message, moving = v.portRemoval(node, on.message)
		entry.Reason = on.reason
	case on.phase != "":
		entry.Phase, entry.Message, entry.Reason = on.phase, on.message, on.reason
	case on.port:
		same := false
		if nncp, intent := v.world.nncps[node], p.intent.port(name); nncp != nil && intent != nil {
			same = nncp.applied.hasPort(*intent)
		}
		var view nodeView
		view, moving = v.piecePhase(node, same)
		entry.Phase, entry.Message, entry.Reason = view.phase, view.message, view.reason
	default:
		// Nothing of the network is on the node itself: it is there when
		// its bridge is.
		var bridge k4allv1alpha1.BridgeNodeStatus
		bridge, moving = v.bridgeOn(n.Spec.Bridge, node)
		entry.Phase = k4allv1alpha1.NetworkPhaseReady
		if bridge.Phase != k4allv1alpha1.NetworkPhaseReady && bridge.Phase != k4allv1alpha1.NetworkPhaseAdopted {
			entry.Phase, entry.Reason = k4allv1alpha1.NetworkPhasePending, k4allv1alpha1.NetworkReasonWaitsForBridge
			entry.Message = fmt.Sprintf("waits for the bridge %s on this node", n.Spec.Bridge)
			if bridge.Phase == k4allv1alpha1.NetworkPhasePending && bridge.Reason == k4allv1alpha1.NetworkReasonNodesBusy {
				entry.Reason, entry.Message = bridge.Reason, waitsForBridgeMessage(n.Spec.Bridge, bridge.Message)
			}
		}
	}
	if state := v.world.states[node]; state != nil && on.port {
		if list := addresses(state.iface(name, nmstateOVSInterface)); len(list) > 0 {
			entry.Address = list[0]
		}
	}
	return entry, moving
}

// busyReason is the reason of a network that waits for its bridge on a node:
// NodesBusy when that is what the bridge waits for there. An upgrade does not
// wait for an object whose Pending nodes all say NodesBusy (it waits for the
// upgrade), and a network on such a bridge must say the same, or the two wait
// for each other.
func busyReason(reason, bridge string) string {
	if bridge == k4allv1alpha1.NetworkReasonNodesBusy {
		return bridge
	}
	return reason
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

// nodePhase is what the status of a bridge or of a network says of one
// node.
type nodePhase struct{ phase, message, reason string }

// nodePhases is what a status says of every node, by name.
func nodePhases[N any](nodes []N, of func(N) (string, nodePhase)) map[string]nodePhase {
	out := map[string]nodePhase{}
	for _, n := range nodes {
		name, p := of(n)
		out[name] = p
	}
	return out
}

func bridgeNodePhase(n k4allv1alpha1.BridgeNodeStatus) (string, nodePhase) {
	return n.Name, nodePhase{n.Phase, n.Message, n.Reason}
}

func networkNodePhase(n k4allv1alpha1.NetworkNodeStatus) (string, nodePhase) {
	return n.Name, nodePhase{n.Phase, n.Message, n.Reason}
}

// nodeEvents writes the Events of what changed on the nodes between two
// statuses of a bridge or of a network: applied, or failed.
func (r *NetworkReconciler) nodeEvents(obj client.Object, before, after map[string]nodePhase) {
	for _, node := range sortedKeys(after) {
		was, is := before[node].phase, after[node]
		if was == is.phase {
			continue
		}
		switch is.phase {
		case k4allv1alpha1.NetworkPhaseReady:
			if was != "" {
				r.event(obj, false, "AppliedOnNode", fmt.Sprintf("applied on node %s", node))
			}
		case k4allv1alpha1.NetworkPhaseFailed:
			r.event(obj, true, "FailedOnNode", fmt.Sprintf("failed on node %s: %s", node, is.message))
		case k4allv1alpha1.NetworkPhaseRolledBack:
			r.event(obj, true, "FailedOnNode", fmt.Sprintf("nmstate rolled node %s back: %s", node, is.message))
		}
	}
}

// onEveryNode tells whether every node has a bridge or a network as its
// spec says, from their phases.
func onEveryNode(nodes map[string]nodePhase) bool {
	for _, n := range nodes {
		switch n.phase {
		case k4allv1alpha1.NetworkPhaseReady, k4allv1alpha1.NetworkPhaseSkipped, k4allv1alpha1.NetworkPhaseAdopted:
		default:
			return false
		}
	}
	return true
}

// changeReach is how far a change has come: of the nodes it concerns, has
// have it.
type changeReach struct {
	has, of int
	// there: every node has it, but the ones the rollout passes by (away).
	there bool
	away  []string
	// stopped says where the rollout of a change that is not there stopped,
	// when it ended or waits for Cilium.
	stopped string
	// waits: a node waits for Cilium, and none is at work: that may take an
	// admin.
	waits bool
}

// reachOf is how far a change has come, from what the object's status says of
// the nodes; phase is the object's.
func reachOf(nodes map[string]nodePhase, phase string) changeReach {
	r := changeReach{}
	if len(nodes) == 0 && phase == k4allv1alpha1.NetworkPhaseFailed {
		// A network that fails as a whole.
		r.stopped = "cannot be made, and is on no node"
		return r
	}
	var failed, pending []string
	cilium, working := "", false
	for _, name := range sortedKeys(nodes) {
		n := nodes[name]
		if n.phase == k4allv1alpha1.NetworkPhaseSkipped {
			continue
		}
		r.of++
		switch n.phase {
		case k4allv1alpha1.NetworkPhaseReady, k4allv1alpha1.NetworkPhaseAdopted:
			r.has++
		case k4allv1alpha1.NetworkPhaseFailed, k4allv1alpha1.NetworkPhaseRolledBack:
			failed = append(failed, name)
		default:
			pending = append(pending, name)
			if n.reason == k4allv1alpha1.NetworkReasonNotReady || n.reason == k4allv1alpha1.NetworkReasonUnreported {
				r.away = append(r.away, name)
			}
			if n.reason == k4allv1alpha1.NetworkReasonWaitsForCilium && cilium == "" {
				cilium = name
			}
			working = working || n.phase == k4allv1alpha1.NetworkPhaseApplying
		}
	}
	r.there = len(failed) == 0 && len(pending) == len(r.away) && (r.has > 0 || r.of == 0)
	r.waits = cilium != "" && !working && len(failed) == 0
	switch {
	case r.waits:
		r.stopped = fmt.Sprintf("is on %d of %d nodes, and the rollout waits (node %s: %.200s)", r.has, r.of, cilium, nodes[cilium].message)
	case len(failed) > 0:
		r.stopped = fmt.Sprintf("is on %d of %d nodes, and the rollout stopped at node %s", r.has, r.of, strings.Join(failed, ", "))
	case !r.there:
		r.stopped = fmt.Sprintf("is on %d of %d nodes, and the rollout stopped (node %s: %.200s)", r.has, r.of, pending[0], nodes[pending[0]].message)
	}
	return r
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

// networkObject is a bridge or a network with its new status (but its
// confirmation): writeStatus does the same with both. S is its spec's type.
type networkObject[S any] struct {
	obj  client.Object
	kind string
	// spec is the object's: a revert puts the last confirmed one in it.
	spec *S
	// confirmation is the status's before; message and nodes are what the
	// status said, and says, of the nodes.
	confirmation         *k4allv1alpha1.NetworkConfirmation
	phase                string
	message, wasMessage  string
	nodes, wasNodes      map[string]nodePhase
	settled, gone, holds bool
	// inUse says what keeps a bridge or a network that is being deleted, ""
	// when nothing does; wasInUse is what its status said before, and
	// inUseReason the reason of the Event.
	inUse, wasInUse, inUseReason string
	// write puts the new status, with its confirmation, into obj and tells
	// whether it differs from the one before.
	write func(*k4allv1alpha1.NetworkConfirmation) bool
}

func (v networkView) bridgeObject(b *k4allv1alpha1.NetworkBridge) networkObject[k4allv1alpha1.NetworkBridgeSpec] {
	status, settled, gone := v.bridgeStatus(b)
	before := b.Status.DeepCopy()
	return networkObject[k4allv1alpha1.NetworkBridgeSpec]{obj: b, kind: "NetworkBridge", spec: &b.Spec,
		confirmation: before.Confirmation, message: status.Message, wasMessage: before.Message, phase: status.Phase,
		nodes: nodePhases(status.Nodes, bridgeNodePhase), wasNodes: nodePhases(before.Nodes, bridgeNodePhase),
		settled: settled, gone: gone, inUse: inUseOf(status.Conditions),
		wasInUse: inUseOf(before.Conditions), inUseReason: bridgeInUseReason,
		write: func(c *k4allv1alpha1.NetworkConfirmation) bool {
			status.Confirmation = c
			b.Status = status
			return !equality.Semantic.DeepEqual(before, &b.Status)
		}}
}

// inUseOf is the message of the condition InUse when it is True; "" without
// one. A bridge and a network name that condition the same.
func inUseOf(conditions []metav1.Condition) string {
	if c := meta.FindStatusCondition(conditions, bridgeInUseCondition); c != nil && c.Status == metav1.ConditionTrue {
		return c.Message
	}
	return ""
}

func (v networkView) networkObject(n *k4allv1alpha1.ClusterNetwork) networkObject[k4allv1alpha1.ClusterNetworkSpec] {
	status, settled, gone := v.networkStatus(n)
	before := n.Status.DeepCopy()
	return networkObject[k4allv1alpha1.ClusterNetworkSpec]{obj: n, kind: "ClusterNetwork", spec: &n.Spec,
		confirmation: before.Confirmation, message: status.Message, wasMessage: before.Message, phase: status.Phase,
		nodes: nodePhases(status.Nodes, networkNodePhase), wasNodes: nodePhases(before.Nodes, networkNodePhase),
		settled: settled, gone: gone, holds: !n.DeletionTimestamp.IsZero() && v.attachments[n.Name].left > 0,
		inUse:    inUseOf(status.Conditions),
		wasInUse: inUseOf(before.Conditions), inUseReason: networkInUseReason,
		write: func(c *k4allv1alpha1.NetworkConfirmation) bool {
			status.Confirmation = c
			n.Status = status
			return !equality.Semantic.DeepEqual(before, &n.Status)
		}}
}

// writeStatuses writes the status of every bridge and network, runs their
// confirmations, and lets go of those that are deleted and gone. It
// returns how soon to look again (a confirmation's deadline).
func (r *NetworkReconciler) writeStatuses(ctx context.Context, v networkView) (time.Duration, error) {
	var requeue time.Duration
	sooner := func(d time.Duration) {
		if d > 0 && (requeue == 0 || d < requeue) {
			requeue = d
		}
	}
	for i := range v.world.bridges {
		d, err := writeStatus(ctx, r, v.bridgeObject(&v.world.bridges[i]))
		if err != nil {
			return 0, err
		}
		sooner(d)
	}
	for i := range v.world.networks {
		d, err := writeStatus(ctx, r, v.networkObject(&v.world.networks[i]))
		if err != nil {
			return 0, err
		}
		sooner(d)
	}
	return requeue, nil
}

// writeStatus writes the status of a bridge or of a network, runs its
// confirmation, and lets go of it once it is deleted and gone. It returns
// how soon to look again.
func writeStatus[S any](ctx context.Context, r *NetworkReconciler, o networkObject[S]) (time.Duration, error) {
	last := o.obj.GetAnnotations()[k4allv1alpha1.NetworkLastConfirmedSpecAnnotation]
	var d confirmDecision
	confirmation := removing(o.confirmation, o.message, o.gone)
	if o.obj.GetDeletionTimestamp().IsZero() {
		reach := reachOf(o.nodes, o.phase)
		d = decideConfirmation(confirmInput{generation: o.obj.GetGeneration(), annotations: o.obj.GetAnnotations(),
			everConfirmed: last != "", sameAsConfirmed: sameSpec(last, o.spec), status: o.confirmation,
			settled: o.settled, reach: reach, further: reach.has > reachOf(o.wasNodes, "").has, onNodes: o.settled && onEveryNode(o.nodes), nodes: o.message, now: r.now()})
		if confirmAnnotations(o.obj, d, *o.spec) {
			if err := r.Update(ctx, o.obj); err != nil {
				return 0, err
			}
		}
		confirmation = d.status
	}
	if o.write(confirmation) {
		if err := r.Status().Update(ctx, o.obj); err != nil {
			return 0, err
		}
	}
	r.nodeEvents(o.obj, o.wasNodes, o.nodes)
	if o.inUse != "" && o.inUse != o.wasInUse {
		// Once, and again when what uses the bridge or the network changes.
		r.event(o.obj, true, o.inUseReason, o.inUse)
	}
	r.invalidTimeoutEvent(o.obj, o.wasMessage, o.message)
	r.event(o.obj, d.reason == confirmationReverted || d.reason == rolloutStoppedReason, d.reason, d.note)
	acted, err := follow(ctx, r, o, d, last)
	if acted && (d.requeue <= 0 || d.requeue > time.Second) {
		return time.Second, err
	}
	if o.inUse != "" {
		// Nothing tells when a pod or a VirtualMachine lets go of it.
		return sooner(d.requeue, bridgeInUsePoll), err
	}
	return d.requeue, err
}

// follow does what a confirmation decided (put the last confirmed spec
// back, delete a new object nobody confirmed), or lets go of an object
// deleted and gone. acted: the object is to be looked at again at once.
func follow[S any](ctx context.Context, r *NetworkReconciler, o networkObject[S], d confirmDecision, last string) (acted bool, err error) {
	switch {
	case d.revert:
		var spec S
		if err := json.Unmarshal([]byte(last), &spec); err != nil {
			return false, fmt.Errorf("the last confirmed spec of the %s %s: %w", o.kind, o.obj.GetName(), err)
		}
		*o.spec = spec
		annotations := o.obj.GetAnnotations()
		delete(annotations, k4allv1alpha1.NetworkConfirmTimeoutAnnotation)
		o.obj.SetAnnotations(annotations)
		return true, r.Update(ctx, o.obj)
	case d.remove:
		if err := r.Delete(ctx, o.obj); err != nil && !apierrors.IsNotFound(err) {
			return false, err
		}
		return true, nil
	case o.gone && controllerutil.RemoveFinalizer(o.obj, networkFinalizer):
		if err := r.Update(ctx, o.obj); err != nil && !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	return o.holds, nil
}
