package controller

import (
	"strings"
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
	"github.com/gpillon/k4all-operator/internal/readiness"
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
	const (
		back    = ". nmstate rolled the node back to the network it had"
		notBack = ". nmstate could not roll the node back: look at the node's network"
		show    = "failed retrieving current state: , : failed to execute nmstatectl show: exit status 1"
	)

	for name, c := range map[string]struct {
		message, want string
		phase         string
	}{
		"DNS": {message: probes + "failed runnig probe 'dns'" + state, phase: k4allv1alpha1.NetworkPhaseRolledBack,
			want: "after the change the node could not resolve names (DNS) (nmstate's probe " + `"dns")` + back},
		"the gateway": {message: probes + "failed runnig probe 'ping'" + state, phase: k4allv1alpha1.NetworkPhaseRolledBack,
			want: "after the change the node did not reach its default gateway (nmstate's probe " + `"ping")` + back},
		"the API server": {message: probes + "failed runnig probe 'api-server'" + state, phase: k4allv1alpha1.NetworkPhaseRolledBack,
			want: "after the change the node did not reach the API server (nmstate's probe " + `"api-server")` + back},
		"the node": {message: probes + "failed runnig probe 'node-readiness'" + state, phase: k4allv1alpha1.NetworkPhaseRolledBack,
			want: "after the change the node did not get Ready (nmstate's probe " + `"node-readiness")` + back},
		"a probe of a later nmstate": {message: probes + "failed running probe 'mtu'" + state, phase: k4allv1alpha1.NetworkPhaseRolledBack,
			want: "after the change a check of the node failed (nmstate's probe " + `"mtu")` + back},
		"a probe fails after the rollback too": {
			message: probes + "failed runnig probe 'ping'" + state + ": failed running probes after rollback: failed runnig probe 'dns'" + state,
			phase:   k4allv1alpha1.NetworkPhaseRolledBack,
			want: `after the change the node did not reach its default gateway (nmstate's probe "ping")` + back +
				". A probe failed after that too: look at the node's network"},
		"the rollback fails": {
			message: probes + "failed runnig probe 'ping'" + state + ": failed calling nmstatectl rollback: , : failed to execute nmstatectl rollback: exit status 1",
			phase:   k4allv1alpha1.NetworkPhaseFailed,
			want:    `after the change the node did not reach its default gateway (nmstate's probe "ping")` + notBack},
		"the probe could not read the network": {
			message: probes + "failed runnig probe 'ping'" + state + ": " + show, phase: k4allv1alpha1.NetworkPhaseRolledBack,
			want: `after the change a check of the node could not be made (nmstate's probe "ping")` + back},
		"the API server did not answer the probe that asks for the node": {
			message: probes + "failed runnig probe 'node-readiness'" + state[:200] + ": failed retrieving pod's node b3: connection refused", phase: k4allv1alpha1.NetworkPhaseRolledBack,
			want: `after the change a check of the node could not be made (nmstate's probe "node-readiness")` + back},
		"no probe could run, and one fails after the rollback": {
			message: probes + "failed to retrieve currentState at runProbes: " + show + ": failed running probes after rollback: failed runnig probe 'dns'" + state,
			phase:   k4allv1alpha1.NetworkPhaseRolledBack,
			want:    "after the change nmstate could not read the node's network" + back + ". A probe failed after that too: look at the node's network"},
		"nothing was applied": {
			message: "failure generating desiredState and capturedStates: failed calling nmstatectl rollback: , NmstateError: InvalidArgument: Invalid property : interfaces[0].mtu\n" +
				": failed to execute nmstatectl policy --json /tmp/policy3: exit status 1",
			phase: k4allv1alpha1.NetworkPhaseFailed,
			want:  "nmstate could not use the change: InvalidArgument: Invalid property : interfaces[0].mtu. Nothing was changed on the node"},
		"nmstate did not see the end of its rollback": {
			message: log + "[2026-12-25T20:32:36Z WARN  nmstate::nm::checkpoint] Timeout: Timeout on waiting rollback\n" + restored + mismatch + "br.interface desire '1', current '2'" + command,
			phase:   k4allv1alpha1.NetworkPhaseFailed,
			want: "the node did not take br.interface: it should be 1, and it is 2. " +
				"nmstate began to roll the node back, and did not see the end of it: look at the node's network"},
		"no probe could run": {
			message: probes + "failed to retrieve currentState at runProbes: " + show, phase: k4allv1alpha1.NetworkPhaseRolledBack,
			want: "after the change nmstate could not read the node's network" + back},
		"nmstate's own rollback fails": {
			message: log + "[2026-12-25T20:32:36Z ERROR nmstate::nm::checkpoint] nm_checkpoint_rollback() failed: NmstateError: Bug: no checkpoint\n" + restored +
				mismatch + "br.interface desire '1', current '2'" + command,
			phase: k4allv1alpha1.NetworkPhaseFailed, want: "the node did not take br.interface: it should be 1, and it is 2" + notBack},
		"the change cannot be kept": {
			message: head + ", NmstateError: PluginFailure: no checkpoint\n: failed to execute nmstatectl commit: exit status 1",
			phase:   k4allv1alpha1.NetworkPhaseFailed, want: "nmstate could not keep the change: PluginFailure: no checkpoint"},
		"a quote in a value": {
			message: log + mismatch + `br.description desire '"it' s"', current '"it' s not"'` + command, phase: k4allv1alpha1.NetworkPhaseFailed,
			want: `the node did not take br.description: it should be "it' s", and it is "it' s not"`},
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

	middle := "error reconciling\n" + strings.Repeat("log\n", 500) + "rolling back\n" + strings.Repeat("log\n", 500) + "the end"
	if got := nmstateFailure(middle); failedPhase(got) != k4allv1alpha1.NetworkPhaseRolledBack || strings.Contains(got, "rolling back") {
		t.Errorf("a rollback in the part that is cut out: %q", got)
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
		if !strings.Contains(busy, "node w1: 2 of 5 tries of nmstate failed, and it tries again by itself)") ||
			!strings.HasSuffix(busy, "an upgrade waits until the network change is over") || len(busy) > readiness.MaxMessage-50 {
			t.Errorf("the upgrade says %q", busy)
		}
	}
}
