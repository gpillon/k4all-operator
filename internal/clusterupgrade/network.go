package clusterupgrade

import (
	"fmt"
	"sort"
	"strings"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The states of a NetworkConfirmation that hold an upgrade: the change waits
// to be confirmed, is being taken back, or could not be taken back from a node
// and nobody accepted that (NetworkObject.Accepted).
const (
	confirmationWaiting      = "Waiting"
	confirmationReverting    = "Reverting"
	confirmationRevertFailed = "RevertFailed"
)

// NetworkObject is the status of a NetworkBridge or a ClusterNetwork, as far
// as an upgrade reads it: status.phase, status.confirmation.state, and of
// each entry of status.nodes its name, phase and reason. Behind: the status is
// of an older spec (status.observedGeneration), or there is none yet.
type NetworkObject struct {
	Kind, Name   string
	Phase        string
	Confirmation string
	// ConfirmationMessage is what the confirmation says: what keeps a change
	// from being taken back.
	ConfirmationMessage string
	// Generation is the object's; Accepted: the annotation
	// confirmed-generation names it.
	Generation int64
	Accepted   bool
	Behind     bool
	Nodes      []NetworkObjectNode
}

// NetworkObjectNode is one entry of status.nodes.
type NetworkObjectNode struct {
	Name, Phase, Reason string
	// Message is what the node waits for, or what goes wrong on it.
	Message string
}

// NetworkBusy names the first NetworkBridge or ClusterNetwork that is in the
// middle of a change, "" when none is. While it names one, no node starts a
// hop and the cluster step does not start (k4all#300, "One large thing at a
// time"). An object holds them when:
//
//   - its phase is Applying; or
//   - its confirmation is Waiting or Reverting; or
//   - its confirmation is RevertFailed, and nobody accepted the nodes as they
//     are: a node may have a change that nobody confirmed, and may not be
//     reached any more once it reboots. k4all-upgrade does not wait for that:
//     it is a person's to end, and a node drained for its hop would wait too;
//     or
//   - its phase is Pending and one of its nodes has already changed: that
//     node's phase is Ready. k4all-upgrade reads the same fields on the
//     nodes, with the same rule, up to here; or
//   - its status is behind its spec: k4all has not looked at the change yet,
//     and may write a node's network as soon as it does. It always looks,
//     also while an upgrade holds the network, so that ends by itself.
//
// It does not hold them when it is Pending and every node that is Pending
// has the reason NodesBusy: that object waits for the upgrade, and the two
// would wait for each other. A Pending object none of whose nodes has
// changed has not started, and holds nothing either.
//
// A node the rollout passed by (Pending with the reason NotReady or
// Unreported) holds like any other node the change has not reached, and no
// timer ends that: the message names the object, the node and the two ways
// out. The node a hop is working on is never such a node for its own hop:
// the answer is read only before a node starts, never for the node in
// flight, which is not Ready while it reboots.
func NetworkBusy(objects []NetworkObject) string {
	return networkInWork(objects, "an upgrade waits")
}

// NetworkBusyForSettings is NetworkBusy for the node settings, with one
// difference: a rollout that stopped at a node where another object failed
// (StoppedByFailure) holds nothing. Nothing is in work there until a person
// repairs that object, which holds nothing either once it is Failed.
func NetworkBusyForSettings(objects []NetworkObject) string {
	moving := make([]NetworkObject, 0, len(objects))
	for _, o := range objects {
		if !stoppedByAnother(o) {
			moving = append(moving, o)
		}
	}
	return networkInWork(moving, "the node settings wait")
}

// stoppedByAnother tells whether o is Pending for another object's failure
// alone. Its change can still be waiting for a confirmation, or be behind.
func stoppedByAnother(o NetworkObject) bool {
	stopped := false
	for _, n := range o.Nodes {
		if n.Phase != k4allv1alpha1.NetworkPhasePending {
			continue
		}
		if n.Reason != k4allv1alpha1.NetworkReasonStoppedByFailure {
			return false
		}
		stopped = true
	}
	return stopped && o.Phase == k4allv1alpha1.NetworkPhasePending && !o.Behind &&
		o.Confirmation != confirmationWaiting && o.Confirmation != confirmationReverting && !revertFailed(o)
}

// revertFailed tells whether a change could not be taken back from a node, and
// nobody accepted that.
func revertFailed(o NetworkObject) bool {
	return o.Confirmation == confirmationRevertFailed && !o.Accepted
}

// networkInWork names the first object that holds whoever takes nodes: waits
// is who does, as the message says it ("an upgrade waits").
func networkInWork(objects []NetworkObject, waits string) string {
	sorted := append([]NetworkObject(nil), objects...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Kind != sorted[j].Kind {
			return sorted[i].Kind > sorted[j].Kind // NetworkBridge first: a network waits for its bridge
		}
		return sorted[i].Name < sorted[j].Name
	})
	for _, o := range sorted {
		if why, away := networkHolds(o); why != "" {
			msg := fmt.Sprintf("the %s %s %s: %s until the network change is over", o.Kind, o.Name, why, waits)
			if len(away) > 0 {
				msg += fmt.Sprintf("; bring %s back, or remove its Node object if it is gone for good", strings.Join(away, ", "))
			}
			if revertFailed(o) && o.Phase != k4allv1alpha1.NetworkPhaseApplying {
				msg += fmt.Sprintf(": repair the node, or accept it as it is with the annotation %s=%d",
					k4allv1alpha1.NetworkConfirmedGenerationAnnotation, o.Generation)
			}
			if (o.Confirmation == confirmationReverting || revertFailed(o)) && o.ConfirmationMessage != "" {
				// A pod that still uses the bridge keeps it for ever.
				msg += ". It says: " + o.ConfirmationMessage
			}
			return msg
		}
	}
	return ""
}

// applyingNote is what the node that is being applied says, "" when it says
// nothing: a change that nmstate goes on trying holds an upgrade for a
// quarter of an hour, and nothing else tells why. The first sentence only:
// the message of a node of the upgrade has little room (cut).
func applyingNote(nodes []NetworkObjectNode) string {
	for _, n := range nodes {
		if n.Phase == k4allv1alpha1.NetworkPhaseApplying && n.Message != "" {
			first, _, _ := strings.Cut(n.Message, ". ")
			return "; node " + n.Name + ": " + cut(first)
		}
	}
	return ""
}

// networkHolds says why o holds an upgrade, "" when it does not, and the
// nodes its rollout passed by, for the ways out.
func networkHolds(o NetworkObject) (why string, away []string) {
	switch {
	case o.Phase == k4allv1alpha1.NetworkPhaseApplying:
		return "is being applied to the nodes (phase Applying" + applyingNote(o.Nodes) + ")", nil
	case o.Confirmation == confirmationWaiting:
		return "waits for its change to be confirmed (confirmation Waiting)", nil
	case o.Confirmation == confirmationReverting:
		return "is being taken back to its last confirmed configuration (confirmation Reverting)", nil
	case revertFailed(o):
		return "was not taken back (confirmation RevertFailed)", nil
	case o.Behind:
		return "has a change that k4all has not looked at yet", nil
	case o.Phase != k4allv1alpha1.NetworkPhasePending:
		return "", nil
	}
	var changed, pending, waiting []string
	for _, n := range o.Nodes {
		switch n.Phase {
		case k4allv1alpha1.NetworkPhaseReady:
			changed = append(changed, n.Name)
		case k4allv1alpha1.NetworkPhasePending:
			pending = append(pending, n.Name)
			switch n.Reason {
			case k4allv1alpha1.NetworkReasonNodesBusy:
			case k4allv1alpha1.NetworkReasonNotReady, k4allv1alpha1.NetworkReasonUnreported:
				away = append(away, n.Name)
			default:
				waiting = append(waiting, n.Name)
			}
		}
	}
	if len(changed) == 0 || (len(pending) > 0 && len(waiting)+len(away) == 0) {
		return "", nil
	}
	sort.Strings(changed)
	sort.Strings(waiting)
	sort.Strings(away)
	why = "is in the middle of its rollout (phase Pending; changed on " + strings.Join(changed, ", ")
	if len(waiting) > 0 {
		why += "; not yet on " + strings.Join(waiting, ", ")
	}
	if len(away) > 0 {
		why += "; passed by " + strings.Join(away, ", ") + ", not ready or not reported by nmstate"
	}
	return why + ")", away
}
