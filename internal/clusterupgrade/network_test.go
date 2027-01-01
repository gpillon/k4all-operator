package clusterupgrade

import (
	"strings"
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The node settings wait for what an upgrade waits for, but for a rollout that
// another object's failure stopped: only a person ends that, and the object
// that failed holds nothing (k4all-operator#211).
func TestNetworkBusyForSettings(t *testing.T) {
	const pending, ready, stopped = k4allv1alpha1.NetworkPhasePending, k4allv1alpha1.NetworkPhaseReady, k4allv1alpha1.NetworkReasonStoppedByFailure
	behindAFailure := func() NetworkObject {
		return NetworkObject{Kind: "NetworkBridge", Name: "br-two", Phase: pending, Nodes: []NetworkObjectNode{
			{Name: "a", Phase: ready}, {Name: "c", Phase: pending, Reason: stopped, Message: "the rollout stopped at node b"}}}
	}
	for name, tc := range map[string]struct {
		change func(o *NetworkObject)
		want   string
	}{
		"behind another's failure": {change: func(*NetworkObject) {}},
		"and a node waits for more than that": {want: "in the middle of its rollout", change: func(o *NetworkObject) {
			o.Nodes = append(o.Nodes, NetworkObjectNode{Name: "d", Phase: pending, Reason: k4allv1alpha1.NetworkReasonWaitsForTurn})
		}},
		"and its own change is being taken back": {want: "is being taken back to its last confirmed configuration (confirmation Reverting): " +
			"the node settings wait until the network change is over. It says: the pod default/vm is attached to it",
			change: func(o *NetworkObject) {
				o.Confirmation, o.ConfirmationMessage = confirmationReverting, "the pod default/vm is attached to it"
			}},
		"and its change waits to be confirmed": {want: "(confirmation Waiting)", change: func(o *NetworkObject) { o.Confirmation = confirmationWaiting }},
		"and its undo failed": {want: "(confirmation RevertFailed): the node settings wait until the network change is over: repair the node",
			change: func(o *NetworkObject) { o.Confirmation = confirmationRevertFailed }},
		"and it was changed again": {want: "has a change that k4all has not looked at yet", change: func(o *NetworkObject) { o.Behind = true }},
		"it is being applied":      {want: "phase Applying", change: func(o *NetworkObject) { o.Phase = k4allv1alpha1.NetworkPhaseApplying }},
	} {
		t.Run(name, func(t *testing.T) {
			o := behindAFailure()
			tc.change(&o)
			failed := NetworkObject{Kind: "NetworkBridge", Name: "br-one", Phase: k4allv1alpha1.NetworkPhaseFailed}
			got := NetworkBusyForSettings([]NetworkObject{failed, o})
			if (got == "") != (tc.want == "") || !strings.Contains(got, tc.want) {
				t.Errorf("NetworkBusyForSettings = %q, want %q", got, tc.want)
			}
			if NetworkBusy([]NetworkObject{failed, o}) == "" {
				t.Error("an upgrade does not wait")
			}
		})
	}
}

// Which network state holds a hop and the cluster step (k4all#300, "One
// large thing at a time"): an object that is Applying, one whose
// confirmation is Waiting, Reverting or RevertFailed (until a person accepts
// that), and one that is Pending in the middle of its rollout. Not an object that is Pending because it waits for
// the upgrade (every pending node says NodesBusy): the two would wait for
// each other.
func TestNetworkBusy(t *testing.T) {
	nn := func(name, phase, reason string) NetworkObjectNode {
		return NetworkObjectNode{Name: name, Phase: phase, Reason: reason}
	}
	const (
		pending  = k4allv1alpha1.NetworkPhasePending
		applying = k4allv1alpha1.NetworkPhaseApplying
		ready    = k4allv1alpha1.NetworkPhaseReady
		busy     = k4allv1alpha1.NetworkReasonNodesBusy
	)
	bridge := func(phase, confirmation string, nodes ...NetworkObjectNode) NetworkObject {
		return NetworkObject{Kind: "NetworkBridge", Name: "br-vm", Phase: phase, Confirmation: confirmation, Nodes: nodes}
	}
	undoFailed := func(accepted bool) NetworkObject {
		o := bridge(k4allv1alpha1.NetworkPhaseFailed, "RevertFailed", nn("a", k4allv1alpha1.NetworkPhaseFailed, k4allv1alpha1.NetworkReasonApplyFailed), nn("b", ready, ""))
		o.Generation, o.Accepted, o.ConfirmationMessage = 4, accepted, "node a"
		return o
	}
	for name, tc := range map[string]struct {
		objects []NetworkObject
		// "" when nothing holds; else what the answer names.
		want string
	}{
		"no object": {},
		"Ready":     {objects: []NetworkObject{bridge(ready, "Confirmed", nn("a", ready, ""), nn("b", ready, ""))}},
		"Failed, RolledBack and Reverted hold nothing": {objects: []NetworkObject{
			bridge(k4allv1alpha1.NetworkPhaseFailed, "", nn("a", k4allv1alpha1.NetworkPhaseFailed, k4allv1alpha1.NetworkReasonApplyFailed)),
			{Kind: "ClusterNetwork", Name: "storage", Phase: k4allv1alpha1.NetworkPhaseRolledBack, Confirmation: "Reverted"}}},
		"Applying": {objects: []NetworkObject{bridge(applying, "", nn("a", applying, k4allv1alpha1.NetworkReasonApplying), nn("b", pending, k4allv1alpha1.NetworkReasonWaitsForTurn))},
			want: "the NetworkBridge br-vm is being applied to the nodes (phase Applying)"},
		"Applying, and a node says what goes wrong": {
			objects: []NetworkObject{bridge(applying, "", nn("a", pending, "WaitsForTurn"),
				NetworkObjectNode{Name: "b", Phase: applying, Reason: "Applying", Message: "2 of 5 tries failed. After the last one"})},
			want: "the NetworkBridge br-vm is being applied to the nodes (phase Applying; node b: 2 of 5 tries failed): an upgrade waits"},
		"Applying, also when the nodes left say NodesBusy": {objects: []NetworkObject{bridge(applying, "", nn("a", applying, ""), nn("b", pending, busy))},
			want: "phase Applying"},
		"the confirmation is Waiting": {objects: []NetworkObject{bridge(ready, "Waiting", nn("a", ready, ""))},
			want: "the NetworkBridge br-vm waits for its change to be confirmed (confirmation Waiting)"},
		"the confirmation is Reverting": {objects: []NetworkObject{bridge(pending, "Reverting", nn("a", pending, busy))},
			want: "is being taken back to its last confirmed configuration (confirmation Reverting)"},
		"the undo failed": {objects: []NetworkObject{undoFailed(false)},
			want: "the NetworkBridge br-vm was not taken back (confirmation RevertFailed): an upgrade waits until the network change is over: " +
				"repair the node, or accept it as it is with the annotation network.k4all.magesgate.com/confirmed-generation=4. It says: node a"},
		"the undo failed, and a person accepted it": {objects: []NetworkObject{undoFailed(true)}},
		"Pending, no node has changed: it has not started": {objects: []NetworkObject{
			bridge(pending, "", nn("a", pending, k4allv1alpha1.NetworkReasonWaitsForCilium), nn("b", pending, k4allv1alpha1.NetworkReasonWaitsForTurn))}},
		"Pending with no node yet": {objects: []NetworkObject{bridge(pending, "")}},
		"Pending in the middle: a node has the change, another waits its turn": {objects: []NetworkObject{
			bridge(pending, "", nn("b", pending, k4allv1alpha1.NetworkReasonWaitsForTurn), nn("a", ready, ""), nn("c", k4allv1alpha1.NetworkPhaseSkipped, ""))},
			want: "the NetworkBridge br-vm is in the middle of its rollout (phase Pending; changed on a; not yet on b)"},
		// A node the rollout passed by holds too, with no timer: the answer
		// names the object, the node and the two ways out.
		"Pending in the middle: a node has the change, another is not Ready": {objects: []NetworkObject{
			bridge(pending, "", nn("a", ready, ""), nn("b", pending, k4allv1alpha1.NetworkReasonNotReady))},
			want: "the NetworkBridge br-vm is in the middle of its rollout (phase Pending; changed on a; passed by b, not ready or not " +
				"reported by nmstate): an upgrade waits until the network change is over; bring b back, or remove its Node object if it " +
				"is gone for good"},
		"Pending in the middle: nmstate never reported a node, and the others wait for the upgrade": {objects: []NetworkObject{
			bridge(pending, "", nn("a", ready, ""), nn("b", pending, busy), nn("c", pending, k4allv1alpha1.NetworkReasonUnreported))},
			want: "changed on a; passed by c, not ready or not reported by nmstate): an upgrade waits until the network change is over; " +
				"bring c back, or remove its Node object if it is gone for good"},
		"Pending in the middle: a node waits its turn, two were passed by": {objects: []NetworkObject{
			bridge(pending, "", nn("a", ready, ""), nn("d", pending, k4allv1alpha1.NetworkReasonNotReady),
				nn("b", pending, k4allv1alpha1.NetworkReasonWaitsForTurn), nn("c", pending, k4allv1alpha1.NetworkReasonUnreported))},
			want: "changed on a; not yet on b; passed by c, d, not ready or not reported by nmstate): an upgrade waits until the network " +
				"change is over; bring c, d back, or remove its Node object if it is gone for good"},
		// "Changed" is a node that has the change (Ready), as k4all-upgrade
		// reads it: not one where it failed or was rolled back.
		"Pending, a node failed and none has the change": {objects: []NetworkObject{
			bridge(pending, "", nn("a", k4allv1alpha1.NetworkPhaseFailed, k4allv1alpha1.NetworkReasonApplyFailed),
				nn("b", k4allv1alpha1.NetworkPhaseRolledBack, ""), nn("c", pending, k4allv1alpha1.NetworkReasonWaitsForTurn))}},
		"Pending, a node passed by and no node changed: it has not started": {objects: []NetworkObject{
			bridge(pending, "", nn("a", pending, k4allv1alpha1.NetworkReasonWaitsForTurn), nn("b", pending, k4allv1alpha1.NetworkReasonNotReady))}},
		"Pending in the middle, every pending node waits for the upgrade": {objects: []NetworkObject{
			bridge(pending, "", nn("a", ready, ""), nn("b", pending, busy), nn("c", pending, busy))}},
		"Pending in the middle, one pending node waits for something else": {objects: []NetworkObject{
			bridge(pending, "", nn("a", ready, ""), nn("b", pending, busy), nn("c", pending, k4allv1alpha1.NetworkReasonWaitsForCilium))},
			want: "changed on a; not yet on c"},
		"an adopted bridge is no change": {objects: []NetworkObject{
			bridge(pending, "", nn("a", k4allv1alpha1.NetworkPhaseAdopted, k4allv1alpha1.NetworkReasonAdopted), nn("b", pending, k4allv1alpha1.NetworkReasonWaitsForTurn))}},
		"a ClusterNetwork counts as a bridge does": {objects: []NetworkObject{
			{Kind: "ClusterNetwork", Name: "storage", Phase: applying}},
			want: "the ClusterNetwork storage is being applied to the nodes (phase Applying)"},
		"the bridge is named before the network that waits for it": {objects: []NetworkObject{
			{Kind: "ClusterNetwork", Name: "a-net", Phase: applying}, bridge(applying, "")},
			want: "the NetworkBridge br-vm"},
		// The status is of the spec from before the change, or there is none:
		// what it says is not of the change.
		"Ready, of the spec before a change": {objects: []NetworkObject{{Kind: "NetworkBridge", Name: "br-vm", Phase: ready, Behind: true,
			Nodes: []NetworkObjectNode{nn("a", ready, "")}}},
			want: "the NetworkBridge br-vm has a change that k4all has not looked at yet"},
		"Failed, and then corrected": {objects: []NetworkObject{{Kind: "ClusterNetwork", Name: "storage",
			Phase: k4allv1alpha1.NetworkPhaseFailed, Behind: true}},
			want: "the ClusterNetwork storage has a change that k4all has not looked at yet"},
		"no status yet": {objects: []NetworkObject{{Kind: "NetworkBridge", Name: "br-vm", Behind: true}},
			want: "the NetworkBridge br-vm has a change that k4all has not looked at yet"},
		"Applying, of the spec before a change": {objects: []NetworkObject{{Kind: "NetworkBridge", Name: "br-vm", Phase: applying, Behind: true}},
			want: "phase Applying"},
	} {
		t.Run(name, func(t *testing.T) {
			got := NetworkBusy(tc.objects)
			if (got == "") != (tc.want == "") || !strings.Contains(got, tc.want) {
				t.Errorf("NetworkBusy = %q, want %q", got, tc.want)
			}
			if got != "" && !strings.Contains(got, ": an upgrade waits until the network change is over") {
				t.Errorf("NetworkBusy = %q: it does not say what waits", got)
			}
			if strings.Contains(got, "passed by") != strings.Contains(got, "remove its Node object") {
				t.Errorf("NetworkBusy = %q: the ways out go with a node passed by, and only with one", got)
			}
		})
	}
}
