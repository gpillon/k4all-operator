package clusterupgrade

import (
	"fmt"
	"sort"
	"strings"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The states of a NetworkConfirmation that hold an upgrade: the change waits
// to be confirmed, or is being taken back.
const (
	confirmationWaiting   = "Waiting"
	confirmationReverting = "Reverting"
)

// NetworkObject is the status of a NetworkBridge or a ClusterNetwork, as far
// as an upgrade reads it: status.phase, status.confirmation.state, and of
// each entry of status.nodes its name, phase and reason.
type NetworkObject struct {
	Kind, Name   string
	Phase        string
	Confirmation string
	Nodes        []NetworkObjectNode
}

// NetworkObjectNode is one entry of status.nodes.
type NetworkObjectNode struct {
	Name, Phase, Reason string
}

// NetworkBusy names the first NetworkBridge or ClusterNetwork that is in the
// middle of a change, "" when none is. While it names one, no node starts a
// hop and the cluster step does not start (k4all#300, "One large thing at a
// time"). An object holds them when:
//
//   - its phase is Applying; or
//   - its confirmation is Waiting or Reverting; or
//   - its phase is Pending and one of its nodes has already changed: that
//     node's phase is Ready, Applying, Failed or RolledBack.
//
// It does not hold them when it is Pending and every node that is Pending
// has the reason NodesBusy: that object waits for the upgrade, and the two
// would wait for each other. A Pending object none of whose nodes has
// changed has not started, and holds nothing either.
func NetworkBusy(objects []NetworkObject) string {
	sorted := append([]NetworkObject(nil), objects...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Kind != sorted[j].Kind {
			return sorted[i].Kind > sorted[j].Kind // NetworkBridge first: a network waits for its bridge
		}
		return sorted[i].Name < sorted[j].Name
	})
	for _, o := range sorted {
		if why := networkHolds(o); why != "" {
			return fmt.Sprintf("the %s %s %s: an upgrade waits until the network change is over", o.Kind, o.Name, why)
		}
	}
	return ""
}

// networkHolds says why o holds an upgrade, "" when it does not.
func networkHolds(o NetworkObject) string {
	switch {
	case o.Phase == k4allv1alpha1.NetworkPhaseApplying:
		return "is being applied to the nodes (phase Applying)"
	case o.Confirmation == confirmationWaiting:
		return "waits for its change to be confirmed (confirmation Waiting)"
	case o.Confirmation == confirmationReverting:
		return "is being taken back to its last confirmed configuration (confirmation Reverting)"
	case o.Phase != k4allv1alpha1.NetworkPhasePending:
		return ""
	}
	var changed, pending, waiting []string
	for _, n := range o.Nodes {
		switch n.Phase {
		case k4allv1alpha1.NetworkPhaseReady, k4allv1alpha1.NetworkPhaseApplying, k4allv1alpha1.NetworkPhaseFailed,
			k4allv1alpha1.NetworkPhaseRolledBack:
			changed = append(changed, n.Name)
		case k4allv1alpha1.NetworkPhasePending:
			pending = append(pending, n.Name)
			if n.Reason != k4allv1alpha1.NetworkReasonNodesBusy {
				waiting = append(waiting, n.Name)
			}
		}
	}
	if len(changed) == 0 || (len(pending) > 0 && len(waiting) == 0) {
		return ""
	}
	sort.Strings(changed)
	sort.Strings(waiting)
	why := "is in the middle of its rollout (phase Pending; changed on " + strings.Join(changed, ", ")
	if len(waiting) > 0 {
		why += "; not yet on " + strings.Join(waiting, ", ")
	}
	return why + ")"
}
