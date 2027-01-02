package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/external"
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
// already, so the node has it whatever the rollout does now, unless the
// node is owed its NNCP (owed). moving: the rollout has not ended for it.
func (v networkView) piecePhase(node string, same bool) (nodeView, bool) {
	step := v.decision.nodes[node]
	switch {
	case same && v.owed(node):
		return owedView(step)
	case same:
		return nodeView{phase: k4allv1alpha1.NetworkPhaseReady}, false
	}
	return stepView(step)
}

// owedNote begins the message of a piece that does not change on a node
// that is owed its NNCP: a reader of that bridge or network, which nobody
// changed, finds no change of it to explain what it says.
const owedNote = "nothing of it changes on this node, whose network configuration is still to be applied"

// owedView is what a piece that does not change says of a node that is
// owed its NNCP: the node's step, and that it is the node that is not there
// yet, not a change of the piece.
//
// Behind another node's failure the step is Pending for as long as that
// failure stands. A piece that said Pending would hold an upgrade for that
// long, through an object that has no change and no failed node of its own
// to make it Failed: it says the failure, with the node the rollout stopped
// at, as a network does for a bridge that failed. A failure that stays
// holds no upgrade.
//
// Behind Cilium it is Pending as long, and that may take an admin. Nothing
// failed there: the piece is on the node as its spec says, so it is Ready,
// and the message says what the node waits for. It is Applying before the
// node is written (announce).
func owedView(step rolloutStep) (nodeView, bool) {
	view, moving := stepView(step)
	switch {
	case step.step == rolloutPending && step.reason == k4allv1alpha1.NetworkReasonStoppedByFailure:
		view.phase = k4allv1alpha1.NetworkPhaseFailed
	case step.waitsForCilium():
		view.phase, view.reason = k4allv1alpha1.NetworkPhaseReady, ""
	}
	if view.message == "" {
		view.message = owedNote
	} else {
		view.message = owedNote + ": " + withoutAdvice(view.message)
	}
	return view, moving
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
	p := v.plan.nodes[node]
	on := p.bridges[bridge]
	// (A report without the bridge's ports may leave out its own interface too:
	// it does not take the bridge off Cilium's devices.)
	entry = k4allv1alpha1.BridgeNodeStatus{Name: node, Phase: on.phase, Message: on.message, Reason: on.reason,
		Uplink: on.uplink, Bond: on.bond, CarriesNodeAddress: on.carries || (p.portless != "" && v.carried(bridge, node))}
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
	case on.phase != "":
		return entry, false
	}
	same := false
	if nncp, intent := v.world.nncps[node], p.intent.bridge(bridge); nncp != nil && intent != nil {
		// nmstate moved the address: the bridge is done when the API VIP is.
		same = nncp.applied.hasBridge(*intent) && (nncp.vip == nil || nncp.vip.To != bridge) && !v.failsAsApplied(node)
	}
	view, moving := v.piecePhase(node, same)
	entry.Phase, entry.Message, entry.Reason = view.phase, view.message, view.reason
	return entry, moving
}

// failsAsApplied tells whether nmstate fails the node's NNCP though the NNCP
// asks for what was last applied there. No piece of it is new, so none
// would say that the node's NNCP fails: all of them say it then.
func (v networkView) failsAsApplied(node string) bool {
	nncp := v.world.nncps[node]
	return nncp != nil && nncp.state == nncpFailing && nncp.applied.hash() == nncp.hash
}

// owed tells whether k4all owes a node its NNCP though nmstate applied
// every bridge and network interface of the plan there as the plan has it,
// so that no piece of it is new: the node's NNCP is of another spec, or
// parked, and is still to be written; or k4all wrote it and nmstate has not
// applied it since; or it is the first of the node's two; or it is to be
// written again as it is. No piece would say it by itself (each is as
// nmstate applied it), every object would say Ready, and an upgrade would
// begin while the node's network is being written: all the pieces say the
// node's step then (owedView). Two ways into it:
//
//   - a spec taken back to what the node has, after its change failed
//     there: the node's NNCP is the failed one;
//   - a removal: the node's NNCP takes something away and adds nothing. The
//     object that goes says so while the node has what goes, and may be
//     gone itself (its finalizer taken off by hand, or the node reported
//     without it before nmstate ended): the pieces that stay say it.
//
// When a piece is new it says the step, and the others on the node are as
// their spec says, whatever the rollout does.
//
// Not owed: what nmstate does by itself. It runs a node's NNCP again when
// its handler starts, as after a reboot, and that NNCP asks for what the
// node has: k4all wrote nothing (networkInFlightAnnotation). It is owed once
// a try of that failed and nmstate goes on trying (retries). Nor a move of
// the API VIP that nmstate's part is over for: the bridge that took the
// address says it.
func (v networkView) owed(node string) bool {
	nncp, p := v.world.nncps[node], v.plan.nodes[node]
	if nncp == nil || p == nil || p.waiting != "" || !nncp.applied.hasAll(p.intent) || v.decision.nodes[node].step == rolloutDone {
		return false
	}
	return nncp.hash != p.hash || nncp.state == nncpParked || nncp.inFlight || nncp.retries || len(nncp.anchoring) > 0 ||
		nncp.undoes(p, v.world.states[node])
}

// heldNote is the message of a network's interface that is being removed
// from a node, when the node's NNCP keeps it for now (nodePlan.held): what
// it waits for. Not when the NNCP that removes it is written already: the
// plan keeps the interface then only because nmstate has not applied, or
// has failed, that very NNCP.
func (v networkView) heldNote(node, name, phase, message string) string {
	p := v.plan.nodes[node]
	bridge := p.held[ifaceKey(nmstateOVSInterface, name)]
	if bridge == "" || phase != k4allv1alpha1.NetworkPhaseApplying {
		return message
	}
	if nncp := v.world.nncps[node]; nncp != nil && nncp.hash == p.hash && !slices.Contains(nncp.anchoring, bridge) &&
		slices.Contains(nncp.ownPorts(), bridge) {
		return message
	}
	return fmt.Sprintf("being removed: waits for the bridge %s to get a port of its own on this node, applied by nmstate, "+
		"which holds the bridge and the ports pods have on it when this interface goes", bridge)
}

// remembered tells whether a node still has an interface k4all made:
// its plan, or without one its NNCP, remembers it.
func (v networkView) remembered(node, key string) bool {
	if nncp := v.world.nncps[node]; nncp != nil && nncp.vip != nil && key == ifaceKey(nmstateOVSBridge, nncp.vip.From) {
		// It gave the node's address back, and the API VIP has not followed:
		// its removal is not over.
		return true
	}
	nncp := v.world.nncps[node]
	if p := v.plan.nodes[node]; p != nil && p.waiting == "" {
		// The node may be reported without what goes before nmstate has
		// ended (its report has a clock of its own): the plan has forgotten
		// the interface then, and the NNCP k4all wrote, which remembers it,
		// is still being applied. The removal is over when nmstate says so;
		// an object that is being deleted stays until then. (What nmstate may
		// give back the plan does not forget, nodePlan.unsure.)
		return slices.Contains(p.made, key) || (nncp != nil && nncp.inFlight && v.decision.nodes[node].step == rolloutApplying &&
			slices.Contains(nncp.made, key))
	}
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

// writes tells whether nmstate is at work on a node that keeps what it has of
// a bridge or of a network whose plan failed: its NNCP is written back to
// that, after one that nmstate failed. No piece of it is new (owed), so the
// object says Applying, with why its plan failed: it may be the only one, and
// an upgrade would begin meanwhile. The node's entry says the failure.
func (v networkView) writes(of func(p *nodePlan) bool) bool {
	for node, p := range v.plan.nodes {
		if of(p) && v.decision.nodes[node].step == rolloutApplying && v.owed(node) {
			return true
		}
	}
	return false
}

// removalOn is the status on a node of something being removed there (key, its
// ifaceKey): its phase, its message, and its reason, which is the caller's but
// while the nodes are busy. moving: the removal goes on.
//
// It is Applying while it goes on, also while the node waits for its turn: an
// upgrade waits for it. Not when it has stopped, or waits for the upgrade:
//
//   - behind another node's failure it says the failure (owedView);
//   - while something else changes a node it is Pending, for that reason. An
//     upgrade's hop waits for a bridge that is Applying, and the removal
//     waits for the hop: neither would end;
//   - behind Cilium it is Pending: that may take an admin.
func (v networkView) removalOn(node, key, why string) (phase, message, reason string, moving bool) {
	step := v.decision.nodes[node]
	switch {
	case step.step == rolloutFailed:
		return failedPhase(step.message), v.stillOn(node, key, step), why, false
	case step.step == rolloutPending && step.reason == k4allv1alpha1.NetworkReasonStoppedByFailure:
		return k4allv1alpha1.NetworkPhaseFailed, step.message, why, false
	}
	phase, message, reason = k4allv1alpha1.NetworkPhaseApplying, "being removed", why
	switch {
	case step.step != rolloutPending:
	case step.reason == k4allv1alpha1.NetworkReasonNodesBusy:
		phase, reason = k4allv1alpha1.NetworkPhasePending, step.reason
	case step.waitsForCilium():
		phase = k4allv1alpha1.NetworkPhasePending
	}
	if step.message != "" {
		message += ": " + withoutAdvice(step.message)
	}
	return phase, message, reason, !step.ended
}

// stillOn is the message of what nmstate gave up removing from a node (key):
// why, that the node still has it, and how a person ends it. nmstate does not
// try an NNCP again that it gave up on, and a node's report does not say when
// the cause is away (a NIC in a bridge is up with and without a link). The
// names are those nmstate gives NetworkManager's connections.
func (v networkView) stillOn(node, key string, step rolloutStep) string {
	message, p, state, nncp := withoutAdvice(step.message), v.plan.nodes[node], v.world.states[node], v.world.nncps[node]
	if step.reason != k4allv1alpha1.NetworkReasonApplyFailed || p == nil || state == nil {
		return message
	}
	kind, name := splitIfaceKey(key)
	what, connections := "the network's interface "+name, []string{name + "-if", name + "-port"}
	if kind == nmstateOVSBridge {
		what, connections = "the bridge "+name, []string{name + "-br", name + "-if", name + "-port"}
		ports := bridgePorts(state.iface(name, kind))
		if nncp != nil {
			// After a reboot the report does not list a NIC that has no link.
			if had := nncp.applied.bridge(name); had != nil {
				ports = append(append(ports, had.nics()...), had.Port)
			}
		}
		for _, port := range ports {
			if port != "" && port != name && !slices.Contains(connections, port+"-port") {
				connections = append(connections, port+"-port")
			}
		}
	}
	switch {
	case state.iface(name, kind) == nil && slices.ContainsFunc(v.world.nodes, func(n corev1.Node) bool { return n.Name == node && !nodeReady(&n) }):
		return message + ". The node is away, and has not reported since whether " + what + " is still on it: " +
			"the object goes on when the node is back, or when its Node object is deleted"
	case nncp != nil && !nncp.endedAt.IsZero() && (!p.settled || slices.Contains(p.unsure, key)):
		// (Nor does an older one that lists it.)
		return message + ". The node's next report, in a few minutes at most, tells whether " + what + " is still on this node"
	case state.iface(name, kind) == nil:
		return message
	case kind == nmstateOVSBridge && len(addresses(state.iface(name, nmstateOVSInterface))) > 0:
		// (With DHCP that gave it none, as without a link, nothing is lost.)
		return message + ". " + strings.ToUpper(what[:1]) + what[1:] + " is still on this node, and nmstate does not try again by itself. " +
			"It has addresses of the node: move them by hand, then remove it, and the object goes"
	}
	return message + ". " + strings.ToUpper(what[:1]) + what[1:] + " is still on this node, and nmstate does not try again by itself. " +
		"Remove it on the node, and the object goes within a few minutes: sudo nmcli connection delete " + strings.Join(connections, " ")
}

// saidFirst is the phase whose node a removal's message names: the one where
// it failed, before those that only wait behind it.
func (v networkView) saidFirst(phase string, names, phases []string) string {
	if phase == k4allv1alpha1.NetworkPhaseFailed {
		for i, name := range names {
			if v.decision.nodes[name].step == rolloutFailed {
				return phases[i]
			}
		}
	}
	return phase
}

// bridgeRemoval is the status on a node of a bridge being removed there:
// it is deleted (reason Removing), or the node left its nodeSelector
// (OutsideSelector). moving: the removal goes on.
func (v networkView) bridgeRemoval(bridge, node, reason string) (entry k4allv1alpha1.BridgeNodeStatus, moving bool) {
	entry = k4allv1alpha1.BridgeNodeStatus{Name: node}
	entry.Phase, entry.Message, entry.Reason, moving = v.removalOn(node, ifaceKey(nmstateOVSBridge, bridge), reason)
	// Until it is gone it may carry the node's addresses still: Cilium
	// keeps it among its devices meanwhile.
	entry.CarriesNodeAddress = v.carriesStill(bridge, node)
	if p := v.plan.nodes[node]; p != nil && slices.Contains(p.stuck, bridge) {
		entry.Phase, entry.Reason = k4allv1alpha1.NetworkPhaseFailed, k4allv1alpha1.NetworkReasonStuck
		entry.Message = "the bridge carries the node's addresses and has no single uplink to give them back to: " +
			"it stays on the node until the addresses are moved by hand"
		return entry, false
	}
	return entry, moving
}

// carriesStill tells whether a bridge that k4all does not make on a node (any
// more) carries the node's addresses there.
// A node nmstate does not report keeps what the status said of it: the
// bridge leaves Cilium's devices only once no node is known to have it.
// Nor does it while its report may be without it for a moment.
func (v networkView) carriesStill(bridge, node string) bool {
	state, p := v.world.states[node], v.plan.nodes[node]
	if state == nil || (p != nil && slices.Contains(p.unsure, ifaceKey(nmstateOVSBridge, bridge))) {
		return v.carried(bridge, node)
	}
	return addressed(state.iface(bridge, nmstateOVSInterface))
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
// gets it. The rest is removalOn's.
func (v networkView) portRemoval(node, name, why, reason string) (phase, message, is string, moving bool) {
	phase, message, is, moving = v.removalOn(node, ifaceKey(nmstateOVSInterface, name), reason)
	if phase != k4allv1alpha1.NetworkPhaseApplying && phase != k4allv1alpha1.NetworkPhasePending {
		return phase, why + "; the removal of its interface failed: " + message, is, false
	}
	return phase, why + "; its interface is " + message, is, moving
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
		if held != "" && undoing(b.Status.Confirmation) {
			held += heldRevertNote
		}
	}
	settled = true
	var names, phases, messages []string
	left := 0
	for _, node := range v.world.nodes {
		var entry k4allv1alpha1.BridgeNodeStatus
		if deleting && held == "" {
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
		if undone(b, b.Status.Confirmation, &b.Spec) {
			entry.Message = v.undoNote(node.Name, b.Name, confirmedBase(b), entry.Phase, entry.Message)
		}
		status.Nodes = append(status.Nodes, entry)
		names, phases, messages = append(names, entry.Name), append(phases, entry.Phase), append(messages, entry.Message)
	}
	for _, node := range v.world.external {
		if !deleting {
			// What is there stays, and may have the node's address: Cilium does
			// not find such a bridge by itself, so it stays among its devices.
			status.Nodes = append(status.Nodes, k4allv1alpha1.BridgeNodeStatus{Name: node.Name, Phase: k4allv1alpha1.NetworkPhaseSkipped,
				Reason: k4allv1alpha1.NetworkReasonOutsideSelector, Message: external.LeftAlone,
				CarriesNodeAddress: v.carriesStill(b.Name, node.Name)})
		}
	}
	status.Phase = networkPhaseOf(phases)
	said := status.Phase
	if deleting {
		said = v.saidFirst(said, names, phases)
	}
	status.Message = summary(said, names, phases, messages)
	if status.Phase == k4allv1alpha1.NetworkPhaseReady {
		// Of the nodes to say it for, the one with the least: what it asks for
		// is right on every node, in one change.
		worst, on := "", bridgeOnNode{}
		for _, name := range names {
			if plan := v.plan.nodes[name].bridges[b.Name]; plan.warning != "" && (worst == "" || plan.uplinkMTU < on.uplinkMTU) {
				worst, on = name, plan
			}
		}
		if worst != "" {
			status.Message += "; node " + worst + ": " + on.warning
		}
	}
	kept := func(p *nodePlan) bool { return p.bridges[b.Name].kept }
	switch {
	case held != "":
		status.Message = held
	case deleting && left == 0:
		gone = true
		status.Message = "removed from every node"
	case deleting:
		if status.Phase == k4allv1alpha1.NetworkPhaseReady {
			status.Phase = k4allv1alpha1.NetworkPhaseApplying
		}
	case v.plan.bridgeErrors[b.Name] != "":
		status.Phase, status.Message = k4allv1alpha1.NetworkPhaseFailed, v.plan.bridgeErrors[b.Name]
		if v.kept(kept) {
			status.Message += keepsSeparator + nodesKeepNote
		}
	}
	if v.writes(kept) {
		status.Phase, settled = k4allv1alpha1.NetworkPhaseApplying, false
	}
	meta.SetStatusCondition(&status.Conditions, phaseReadyCondition(status.Phase == k4allv1alpha1.NetworkPhaseReady, status.Phase, status.Message, b.Generation))
	if held != "" {
		meta.SetStatusCondition(&status.Conditions, metav1.Condition{Type: bridgeInUseCondition, Status: metav1.ConditionTrue,
			Reason: bridgeInUseReason, Message: held, ObservedGeneration: b.Generation})
	} else {
		meta.RemoveStatusCondition(&status.Conditions, bridgeInUseCondition)
	}
	return status, settled, gone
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
		if held != "" && undoing(n.Status.Confirmation) {
			held += heldNetworkRevertNote
		}
	}
	attachments := v.attachments[n.Name]
	settled = true
	kept := func(p *nodePlan) bool { return p.networks[n.Name].kept }
	if why := v.plan.networkErrors[n.Name]; why != "" && !deleting {
		status.Phase, status.Message = k4allv1alpha1.NetworkPhaseFailed, why
		if v.kept(kept) {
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
			// Waiting: the nodes' side still works; VMs and pods wait. That
			// may take an admin (a namespace that does not exist), and nothing
			// of it changes a node: as Pending, with every node Ready, it would
			// hold an upgrade as a network in the middle of its rollout does.
			switch {
			case attachments.waiting == "":
			case status.Phase == k4allv1alpha1.NetworkPhaseReady:
				status.Phase, status.Message = k4allv1alpha1.NetworkPhaseFailed, attachments.waiting
			default:
				status.Message += "; " + attachments.waiting
			}
			if attachments.held != "" {
				status.Message += "; " + attachments.held
			}
		}
	}
	if v.writes(kept) {
		status.Phase, settled = k4allv1alpha1.NetworkPhaseApplying, false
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
		if undone(n, n.Status.Confirmation, &n.Spec) {
			entry.Message = v.undoNote(node.Name, name, confirmedBase(n), entry.Phase, entry.Message)
		}
		status.Nodes = append(status.Nodes, entry)
		names, phases, messages = append(names, entry.Name), append(phases, entry.Phase), append(messages, entry.Message)
	}
	for _, node := range v.world.external {
		if !deleting {
			status.Nodes = append(status.Nodes, k4allv1alpha1.NetworkNodeStatus{Name: node.Name, Phase: k4allv1alpha1.NetworkPhaseSkipped,
				Reason: k4allv1alpha1.NetworkReasonOutsideSelector, Message: external.LeftAlone})
		}
	}
	status.Phase = networkPhaseOf(phases)
	said := status.Phase
	if deleting {
		said = v.saidFirst(said, names, phases)
	}
	status.Message = summary(said, names, phases, messages)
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
		entry.Phase, entry.Message, entry.Reason, _ = v.removalOn(node, ifaceKey(nmstateOVSInterface, name), k4allv1alpha1.NetworkReasonRemoving)
		entry.Message = v.heldNote(node, name, entry.Phase, entry.Message)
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
		entry.Phase, entry.Message, entry.Reason, moving = v.portRemoval(node, name, on.message, on.reason)
		entry.Message = v.heldNote(node, name, entry.Phase, entry.Message)
	case on.phase != "":
		entry.Phase, entry.Message, entry.Reason = on.phase, on.message, on.reason
	case on.port:
		same := false
		if nncp, intent := v.world.nncps[node], p.intent.port(name); nncp != nil && intent != nil {
			same = nncp.applied.hasPort(*intent) && !v.failsAsApplied(node)
		}
		var view nodeView
		view, moving = v.piecePhase(node, same)
		entry.Phase, entry.Message, entry.Reason = view.phase, view.message, view.reason
	case v.remembered(node, ifaceKey(nmstateOVSInterface, name)):
		// The network has no node access any more, and the node has its
		// interface still: the network is not there as asked until that is
		// gone, and says so when its removal fails.
		entry.Phase, entry.Message, entry.Reason, moving = v.portRemoval(node, name, "the network has no interface on the nodes any more",
			k4allv1alpha1.NetworkReasonRemoving)
		entry.Message = v.heldNote(node, name, entry.Phase, entry.Message)
	default:
		// Nothing of the network is on the node itself: it is there when
		// its bridge is.
		var bridge k4allv1alpha1.BridgeNodeStatus
		bridge, moving = v.bridgeOn(n.Spec.Bridge, node)
		entry.Phase = k4allv1alpha1.NetworkPhaseReady
		if bridge.Phase != k4allv1alpha1.NetworkPhaseReady && bridge.Phase != k4allv1alpha1.NetworkPhaseAdopted {
			entry.Phase, entry.Reason = k4allv1alpha1.NetworkPhasePending, k4allv1alpha1.NetworkReasonWaitsForBridge
			entry.Message = fmt.Sprintf("waits for the bridge %s on this node", n.Spec.Bridge)
			switch {
			case bridge.Phase == k4allv1alpha1.NetworkPhasePending &&
				(bridge.Reason == k4allv1alpha1.NetworkReasonNodesBusy || bridge.Reason == k4allv1alpha1.NetworkReasonStoppedByFailure):
				// Whoever takes nodes reads the reason: who waits for the
				// other, and whether anything is in work.
				entry.Reason, entry.Message = bridge.Reason, waitsForBridgeMessage(n.Spec.Bridge, bridge.Message)
			case bridge.Phase == k4allv1alpha1.NetworkPhaseFailed || bridge.Phase == k4allv1alpha1.NetworkPhaseRolledBack:
				// The bridge failed there: the network waits for nothing
				// that is coming, and says the failure. A network that said
				// Pending would hold an upgrade for as long as it fails.
				entry.Phase, entry.Reason = bridge.Phase, bridge.Reason
				entry.Message = fmt.Sprintf("the bridge %s on this node: %s", n.Spec.Bridge, bridge.Message)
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
	// on are the nodes that have it.
	on []string
	// there: every node has it, but the ones the rollout passes by (away).
	there bool
	away  []string
	// stopped says where the rollout of a change that is not there stopped,
	// when it ended or waits.
	stopped string
	// waits: a node waits for Cilium, or for what else keeps the nodes busy,
	// or the API server refuses its write, and none is at work: that may take
	// an admin.
	waits bool
}

// reachOf is how far a change has come, from what the object's status says of
// the nodes; phase is the object's. stands: the rollout stands still behind
// what keeps the nodes busy (networkWorld.stands), as a request that its node
// had the time to read, and has not started (undoPasses). The part of the
// change that is on the nodes may be why. refused are the nodes whose write the
// API server refused: nothing is at work there.
func reachOf(nodes map[string]nodePhase, phase string, stands bool, refused []string) changeReach {
	r := changeReach{}
	if len(nodes) == 0 && phase == k4allv1alpha1.NetworkPhaseFailed {
		// A network that fails as a whole.
		r.stopped = "cannot be made, and is on no node"
		return r
	}
	var failed, pending []string
	waits, working := "", false
	for _, name := range sortedKeys(nodes) {
		n := nodes[name]
		if n.phase == k4allv1alpha1.NetworkPhaseSkipped {
			continue
		}
		r.of++
		switch n.phase {
		case k4allv1alpha1.NetworkPhaseReady, k4allv1alpha1.NetworkPhaseAdopted:
			r.has++
			r.on = append(r.on, name)
		case k4allv1alpha1.NetworkPhaseFailed, k4allv1alpha1.NetworkPhaseRolledBack:
			failed = append(failed, name)
		default:
			pending = append(pending, name)
			if n.reason == k4allv1alpha1.NetworkReasonNotReady || n.reason == k4allv1alpha1.NetworkReasonUnreported {
				r.away = append(r.away, name)
			}
			if waits == "" && (n.reason == k4allv1alpha1.NetworkReasonWaitsForCilium || slices.Contains(refused, name) ||
				stands && n.reason == k4allv1alpha1.NetworkReasonNodesBusy) {
				waits = name
			}
			working = working || (n.phase == k4allv1alpha1.NetworkPhaseApplying && !slices.Contains(refused, name))
		}
	}
	r.there = len(failed) == 0 && len(pending) == len(r.away) && (r.has > 0 || r.of == 0)
	r.waits = waits != "" && !working && len(failed) == 0
	switch {
	case r.waits:
		r.stopped = fmt.Sprintf("is on %d of %d nodes, and the rollout waits (node %s: %.200s)", r.has, r.of, waits, nodes[waits].message)
	case len(failed) > 0:
		r.stopped = fmt.Sprintf("is on %d of %d nodes, and the rollout stopped at node %s", r.has, r.of, strings.Join(failed, ", "))
	case !r.there:
		r.stopped = fmt.Sprintf("is on %d of %d nodes, and the rollout stopped (node %s: %.200s)", r.has, r.of, pending[0], nodes[pending[0]].message)
	}
	return r
}

// removing is the confirmation's step for an object being deleted: a new
// object nobody confirmed is Reverting while the nodes still have it, and says
// which, or RevertFailed.
func removing(in confirmInput, gone bool) confirmDecision {
	d := confirmDecision{status: in.status}
	if !undoing(in.status) || gone {
		return d
	}
	return d.undoState(in, "not removed from every node yet: ")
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
	// busy: something else changes a node now, and no NNCP is written.
	// stands and hopToStart are the networkWorld's; refused are its nodes.
	busy, stands, hopToStart bool
	refused                  []string
	// onNode: a node has the object's change, which nobody confirmed, by its
	// NNCP (networkWorld.carries).
	onNode bool
	// inUse says what keeps a bridge or a network that is being deleted, ""
	// when nothing does; wasInUse is what its status said before, and
	// inUseReason the reason of the Event.
	inUse, wasInUse, inUseReason string
	// held is attachmentsOf.held.
	held string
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
		settled: settled, gone: gone, busy: v.decision.busy != "", stands: v.world.stands, hopToStart: v.world.hopToStart,
		refused: v.world.refused, onNode: v.world.carries(b.Name, b), inUse: inUseOf(status.Conditions),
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
		busy: v.decision.busy != "", stands: v.world.stands, hopToStart: v.world.hopToStart,
		refused: v.world.refused, onNode: v.world.carries(networkInterfaceName(n.Name), n), inUse: inUseOf(status.Conditions),
		wasInUse: inUseOf(before.Conditions), inUseReason: networkInUseReason, held: v.attachments[n.Name].held,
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
	deleted := !o.obj.GetDeletionTimestamp().IsZero()
	in := confirmInput{generation: o.obj.GetGeneration(), annotations: o.obj.GetAnnotations(), status: o.confirmation,
		nodes: o.message, undo: o.undoReach(deleted), now: r.now()}
	var d confirmDecision
	if deleted {
		d = removing(in, o.gone)
	} else {
		reach := reachOf(o.nodes, o.phase, o.stands, o.refused)
		in.everConfirmed, in.sameAsConfirmed = last != "", sameSpec(last, o.spec)
		in.settled, in.reach, in.further = o.settled, reach, furtherNode(o.confirmation, reach, reachOf(o.wasNodes, "", false, nil))
		in.onNodes = o.settled && onEveryNode(o.nodes)
		in.waits = o.busy && o.phase != k4allv1alpha1.NetworkPhaseApplying && (!o.settled || !reach.there) && (!o.onNode || o.hopToStart)
		d = decideConfirmation(in)
		if confirmAnnotations(o.obj, d, *o.spec) {
			if err := r.Update(ctx, o.obj); err != nil {
				return 0, err
			}
		}
	}
	if o.write(d.status) {
		if err := r.Status().Update(ctx, o.obj); err != nil {
			return 0, err
		}
	}
	r.nodeEvents(o.obj, o.wasNodes, o.nodes)
	if o.inUse != "" && o.inUse != o.wasInUse {
		// Once, and again when what uses the bridge or the network changes.
		r.event(o.obj, true, o.inUseReason, o.inUse)
	}
	if o.held != "" && !strings.Contains(o.wasMessage, o.held) {
		r.event(o.obj, true, attachmentInUseReason, o.held)
	}
	r.invalidTimeoutEvent(o.obj, o.wasMessage, o.message)
	r.event(o.obj, d.reason == confirmationReverted || d.reason == rolloutStoppedReason || d.reason == revertFailedReason, d.reason, d.note)
	acted, err := follow(ctx, r, o, d, last)
	if acted && (d.requeue <= 0 || d.requeue > time.Second) {
		return time.Second, err
	}
	if o.inUse != "" || o.held != "" {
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
