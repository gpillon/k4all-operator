package controller

import (
	"strings"
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
)

// The texts are nmstate's, as nodes in the lab reported them and as
// kubernetes-nmstate v0.87.3 writes them. The cause is somewhere in a long
// log, or before the whole network of the node.
func TestNmstateFailure(t *testing.T) {
	const (
		head     = "error reconciling NodeNetworkConfigurationPolicy on node b3 at desired state apply: \"\",\n "
		probes   = head + "rolling back desired state configuration: failed runnig probes after network changes: "
		command  = "\n: failed to execute nmstatectl apply --no-commit --timeout 480: exit status 1"
		log      = head + ", [2026-12-25T20:32:09Z INFO  nmstatectl] Nmstate version: 2.2.62\n"
		restored = "[2026-12-25T20:32:36Z INFO  nmstate::query_apply::net_state] Rollbacked to checkpoint /org/freedesktop/NetworkManager/Checkpoint/6\n"
		mismatch = "NmstateError: VerificationError: Verification failure: "
	)
	state := " with after network reconfiguration -> currentState: ---\ninterfaces:\n" +
		strings.Repeat("      tx-udp-segmentation: true\n", 400) + ": context deadline exceeded"
	noise := strings.Repeat("[2026-12-25T20:32:34Z INFO  nmstate::query_apply::net_state] Retrying on: VerificationError: "+
		"Verification failure: other.interface desire '1', current '2'\n", 100)
	const back = ", so nmstate rolled the node back to the network it had"

	for name, c := range map[string]struct {
		message, want string
		phase         string
	}{
		"DNS": {message: probes + "failed runnig probe 'dns'" + state, phase: k4allv1alpha1.NetworkPhaseRolledBack,
			want: "after the change the node could not resolve names (DNS)" + back + ` (its probe "dns")`},
		"the gateway": {message: probes + "failed runnig probe 'ping'" + state, phase: k4allv1alpha1.NetworkPhaseRolledBack,
			want: "after the change the node did not reach its default gateway" + back + ` (its probe "ping")`},
		"the API server": {message: probes + "failed runnig probe 'api-server'" + state, phase: k4allv1alpha1.NetworkPhaseRolledBack,
			want: "after the change the node did not reach the API server" + back + ` (its probe "api-server")`},
		"the node": {message: probes + "failed runnig probe 'node-readiness'" + state, phase: k4allv1alpha1.NetworkPhaseRolledBack,
			want: "after the change the node did not get Ready" + back + ` (its probe "node-readiness")`},
		"a probe of a later nmstate": {message: probes + "failed running probe 'mtu'" + state, phase: k4allv1alpha1.NetworkPhaseRolledBack,
			want: "after the change a check of the node failed" + back + ` (its probe "mtu")`},
		"a probe fails after the rollback too": {
			message: probes + "failed runnig probe 'ping'" + state + ": failed running probes after rollback: failed runnig probe 'dns'" + state,
			phase:   k4allv1alpha1.NetworkPhaseRolledBack,
			want: "after the change the node did not reach its default gateway" + back + ` (its probe "ping"). ` +
				"A probe failed after that too: look at the node's network"},
		"the rollback fails": {
			message: probes + "failed runnig probe 'ping'" + state + ": failed to execute nmstatectl rollback: exit status 1",
			phase:   k4allv1alpha1.NetworkPhaseRolledBack,
			want: "after the change the node did not reach its default gateway" + back + ` (its probe "ping"). ` +
				"The rollback gave an error: look at the node's network"},
		"a value the node does not take": {
			message: log + noise + restored + mismatch + `nbad.interface.ipv6.address desire '[{"ip":"ff02::193","prefix-length":64}]', current '[]'` + command,
			phase:   k4allv1alpha1.NetworkPhaseRolledBack,
			want: `the node did not take nbad.interface.ipv6.address: it should be [{"ip":"ff02::193","prefix-length":64}], and it is nothing. ` +
				"nmstate rolled the node back to the network it had"},
		"a long value": {
			message: log + mismatch + "br.interface desire '" + strings.Repeat("x", 500) + "', current 'null'" + command,
			phase:   k4allv1alpha1.NetworkPhaseFailed,
			want:    "the node did not take br.interface: it should be " + strings.Repeat("x", nmstateValueMax) + "..., and it is nothing"},
		"another error of nmstate": {
			message: log + noise + "NmstateError: InvalidArgument: Bridge port eth9 does not exist" + command,
			phase:   k4allv1alpha1.NetworkPhaseFailed,
			want:    "nmstate could not apply the change: InvalidArgument: Bridge port eth9 does not exist"},
		"a short text that says nothing known": {message: " no route \n", want: "no route", phase: k4allv1alpha1.NetworkPhaseFailed},
	} {
		t.Run(name, func(t *testing.T) {
			got := nmstateFailure(c.message)
			if got != c.want {
				t.Errorf("got  %q\nwant %q", got, c.want)
			}
			if phase := failedPhase(got); phase != c.phase {
				t.Errorf("phase %s, want %s", phase, c.phase)
			}
		})
	}

	long := "error reconciling\n" + strings.Repeat("log lìne\n", 500) + "the end"
	if got := nmstateFailure(long); len(got) > nmstateMessageMax || !strings.HasPrefix(got, "error reconciling ... ") ||
		!strings.HasSuffix(got, "the end") || strings.ToValidUTF8(got, "?") != got {
		t.Errorf("a long text of nobody (%d): %q", len(got), got)
	}
}

// An upgrade that waits for a change that nmstate goes on trying says so, for
// a bridge and for a network.
func TestNetworkObjects_ATryThatFailedReachesTheUpgrade(t *testing.T) {
	const phase, reason = k4allv1alpha1.NetworkPhaseApplying, k4allv1alpha1.NetworkReasonApplying
	says := retriesMessage(2)
	bridge := k4allv1alpha1.NetworkBridge{}
	bridge.Name = "br-vm"
	bridge.Status.Phase = phase
	bridge.Status.Nodes = []k4allv1alpha1.BridgeNodeStatus{{Name: "w1", Phase: phase, Reason: reason, Message: says}}
	network := k4allv1alpha1.ClusterNetwork{}
	network.Name = "storage"
	network.Status.Phase = phase
	network.Status.Nodes = []k4allv1alpha1.NetworkNodeStatus{{Name: "w1", Phase: phase, Reason: reason, Message: says}}
	for _, objects := range [][]clusterupgrade.NetworkObject{
		networkObjects([]k4allv1alpha1.NetworkBridge{bridge}, nil), networkObjects(nil, []k4allv1alpha1.ClusterNetwork{network}),
	} {
		busy := clusterupgrade.NetworkBusy(objects)
		if !strings.Contains(busy, "node w1: nmstate could not apply this node's configuration (2 of 5 tries failed) and tries again by itself") ||
			!strings.HasSuffix(busy, "an upgrade waits until the network change is over") {
			t.Errorf("the upgrade says %q", busy)
		}
	}
}
