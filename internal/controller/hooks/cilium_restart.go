package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The restart of a node's Cilium agent: before a bridge takes the node's
// address there, and after a bridge left the devices.
//
// Where k4all manages Cilium it adds the bridge to cilium-config's devices,
// and an agent reads them at its start only. The network rollout restarts the
// agent of a node at the node's own turn, one at a time, and moves the
// address once the new agent is ready. An agent that starts takes all of
// cilium-config, so k4all restarts one only when all it has not read is the
// bridges k4all itself put there (ciliumBridgeKey), and cni-exclusive turned
// off, which is k4all's own on every cluster (withoutExclusiveOff): any other
// change is activated by who made it, and the bridge waits meanwhile. Nor does it
// restart an agent that is not ready, that is of a DaemonSet being rolled
// out, or of a node that is registered with a pod address: one that could
// not come back.
//
// cilium-operator is not restarted: it registers the CRDs that settings need
// (k4all-operator#97), and the devices need none. The agent restarted has
// run with every other setting already, so their CRDs are there.
//
// When a bridge goes, the address goes back to a NIC, which the running
// agents find by themselves (force-device-detection), and the name of a
// bridge that is gone does nothing: no agent has to restart for its node to
// work. For that reason k4all restarted none, and that left every agent on a
// list cilium-config no longer had until something else restarted it, and
// the Cilium component waiting for that restart whenever the change was not
// recorded as k4all's own (k4all#312, trap 5: the bridge of
// features.ovsBridge). So k4all restarts them now, and only when it is
// safe: cilium-config loses a bridge once no node has it any more (the
// NetworkBridge's status says which nodes carry their address on it, until
// the last one gave it back), and an agent that starts on a node whose
// address is still on a bridge the devices do not name finds no device and
// stops. After that the network rollout restarts the agents that have not
// read it, one node at a time, when nothing else changes a node, under the
// rules above (RemovalWait). An agent of a node whose default route still
// goes through an OVS bridge that cilium-config does not name is not
// restarted.
//
// What k4all restarted is recorded on cilium-config before the pod is
// deleted, so an operator that starts goes on with it.

const (
	// ciliumAgentRestartsAnnotation on cilium-config is the last restart of
	// each node's agent by k4all (agentRestart by node, JSON).
	ciliumAgentRestartsAnnotation = "k4all.magesgate.com/agent-restarts"
	ciliumDaemonSet               = "cilium"
	// ciliumPoolKey is the key of cilium-config of the pod network.
	ciliumPoolKey = "cluster-pool-ipv4-cidr"

	// CiliumAgentTimeout is how long an agent k4all restarted may take to be
	// ready.
	CiliumAgentTimeout = 5 * time.Minute
)

// agentRestart is the restart of an agent by k4all.
type agentRestart struct {
	// UID is of the pod that was deleted.
	UID types.UID `json:"uid"`
	At  time.Time `json:"at"`
	// Hash is of the cilium-config the agent was restarted for, ChangedAt
	// when that came: the same data may come, go and come back.
	Hash      string `json:"hash"`
	ChangedAt string `json:"changedAt"`
}

// forThis tells whether an agent was restarted for cilium-config as it is.
func (a *CiliumAgents) forThis(r agentRestart) bool {
	return a.config != nil && r.Hash == a.recorded && r.ChangedAt == a.config.Annotations[ciliumConfigChangedAtAnnotation]
}

func restartsOf(cm *corev1.ConfigMap) map[string]agentRestart {
	out := map[string]agentRestart{}
	if json.Unmarshal([]byte(cm.Annotations[ciliumAgentRestartsAnnotation]), &out) != nil || out == nil {
		return map[string]agentRestart{}
	}
	return out
}

// CiliumStep is where a bridge that is to take a node's addresses is with the
// node's Cilium agent.
type CiliumStep string

const (
	// CiliumKnows: the agent knows the bridge.
	CiliumKnows CiliumStep = ""
	// CiliumToRestart: k4all restarts the agent when the node's turn comes.
	CiliumToRestart CiliumStep = "ToRestart"
	// CiliumWaits: something else must happen first.
	CiliumWaits CiliumStep = "Waits"
	// CiliumRestarting: k4all restarted the agent, which is not ready yet.
	CiliumRestarting CiliumStep = "Restarting"
	// CiliumFailed: the agent k4all restarted was not ready in time.
	CiliumFailed CiliumStep = "Failed"
)

// CiliumWait is what a bridge waits for before it takes a node's addresses.
type CiliumWait struct {
	Step    CiliumStep
	Message string
}

func waitsForCilium(why string) CiliumWait {
	if why == "" {
		return CiliumWait{}
	}
	return CiliumWait{Step: CiliumWaits, Message: why}
}

// CiliumRestartingMessage is said of a node whose agent k4all restarts.
const CiliumRestartingMessage = "k4all restarts the Cilium agent of this node, which then knows the bridge; " +
	"the node's address has not moved, and does once the agent is ready"

// managedWait is BridgeWait where k4all manages Cilium.
func (a *CiliumAgents) managedWait(bridge, node string) CiliumWait {
	pod := a.pods[node]
	if a.RestartGoesOn(node) {
		return CiliumWait{Step: CiliumRestarting, Message: CiliumRestartingMessage}
	}
	name := a.namespace + "/" + ciliumConfigName
	switch {
	case a.config == nil || !slices.Contains(a.devices, bridge):
		return waitsForCilium(fmt.Sprintf("waits for Cilium: k4all adds the bridge to the devices of %s first (`devices` in "+
			"componentOverrides.cilium of the ClusterConfig replaces k4all's list: then name the bridge there)", name))
	case !a.current:
		return waitsForCilium(fmt.Sprintf("waits for Cilium: k4all has not recorded the last change of %s yet, and restarts no agent "+
			"on a change that is not its own: undo one made by hand", name))
	}
	replaced := a.replaced(node) && a.forThis(a.restarts[node])
	switch {
	case replaced && agentReady(pod):
		// The clock of the node does not matter: this agent came after.
		return CiliumWait{}
	case replaced:
		return CiliumWait{Step: CiliumFailed, Message: fmt.Sprintf("the Cilium agent of this node, which k4all restarted at %s, is not ready "+
			"after %s: the rollout stopped here, and goes on once it is ready. The node's address has not moved; new pods may get no "+
			"network there. The agent: %s", a.restarts[node].At.UTC().Format(time.RFC3339), CiliumAgentTimeout, whyNotReady(a.namespace, pod))}
	case pod == nil:
		return waitsForCilium("waits for Cilium: no Cilium agent runs on this node")
	case !agentReady(pod):
		return waitsForCilium(fmt.Sprintf("waits for Cilium: the agent on this node (pod %s/%s) is not ready; k4all does not restart it, "+
			"and goes on once it is ready", a.namespace, pod.Name))
	}
	bridges, others := a.changes.notReadBy(a.started[node])
	others, _ = withoutExclusiveOff(a.config, others)
	switch {
	case len(others) > 0:
		return waitsForCilium(fmt.Sprintf("waits for Cilium: the agent on this node has not read other changes of %s either (%s), which a "+
			"restart would activate: k4all does not do that by itself. Restart Cilium when these changes may take effect: `%s`. %s",
			name, keysText(others), CiliumRestartCommand(a.namespace), CiliumRestartRetryNote))
	case !bridges:
		return CiliumWait{}
	case a.podAddress(pod) != "":
		return waitsForCilium(fmt.Sprintf("waits for Cilium: the node is registered with the address %s of the pod network, and its agent would "+
			"not start again: give the kubelet the node's own address (--node-ip) first", a.podAddress(pod)))
	case a.rolling != "":
		return waitsForCilium("waits for Cilium: " + a.rolling)
	}
	return CiliumWait{Step: CiliumToRestart, Message: "k4all restarts the Cilium agent of this node when the node's turn comes, then moves the address"}
}

// RemovalRestartingMessage is said of a node whose agent k4all restarts after
// a bridge left Cilium's devices.
const RemovalRestartingMessage = "k4all restarts the Cilium agent of this node: a bridge left Cilium's devices"

// RemovalWait says where the agent of a node is with the bridges that left
// Cilium's devices, where k4all manages Cilium: CiliumKnows when it read
// that, or when nothing left; CiliumToRestart when k4all restarts it at the
// node's turn; CiliumRestarting and CiliumFailed for one it restarted;
// CiliumWaits, with why, when something else must happen first. The rules
// are managedWait's: k4all restarts an agent only when all it has not read is
// its own list of bridges.
func (a *CiliumAgents) RemovalWait(node string) CiliumWait {
	if a == nil || !a.managed || a.config == nil {
		return CiliumWait{}
	}
	gone, left := a.changes[ciliumBridgeGoneKey]
	if !left {
		return CiliumWait{}
	}
	if a.RestartGoesOn(node) {
		return CiliumWait{Step: CiliumRestarting, Message: RemovalRestartingMessage}
	}
	name := a.namespace + "/" + ciliumConfigName
	pod := a.pods[node]
	replaced := a.replaced(node) && a.forThis(a.restarts[node])
	read, runs := a.started[node]
	switch {
	case replaced && agentReady(pod):
		// The clock of the node does not matter: this agent came after.
		return CiliumWait{}
	case replaced:
		return CiliumWait{Step: CiliumFailed, Message: fmt.Sprintf("the Cilium agent of this node, which k4all restarted at %s, is not ready "+
			"after %s. The agent: %s", a.restarts[node].At.UTC().Format(time.RFC3339), CiliumAgentTimeout, whyNotReady(a.namespace, pod))}
	case pod == nil || (runs && !read.Before(gone)):
		// No agent to restart, or one that read it.
		return CiliumWait{}
	case !a.current:
		return waitsForCilium(fmt.Sprintf("waits for Cilium: k4all has not recorded the last change of %s yet, and restarts no agent "+
			"on a change that is not its own", name))
	case !agentReady(pod):
		return waitsForCilium(fmt.Sprintf("waits for Cilium: the agent on this node (pod %s/%s) is not ready; k4all does not restart it",
			a.namespace, pod.Name))
	}
	_, others := a.changes.notReadBy(read)
	others, _ = withoutExclusiveOff(a.config, others)
	switch {
	case len(others) > 0:
		return waitsForCilium(fmt.Sprintf("waits for Cilium: the agent on this node has not read other changes of %s either (%s), which a "+
			"restart would activate: k4all does not do that by itself", name, keysText(others)))
	case a.podAddress(pod) != "":
		return waitsForCilium(fmt.Sprintf("waits for Cilium: the node is registered with the address %s of the pod network, and its agent would "+
			"not start again", a.podAddress(pod)))
	case a.rolling != "":
		return waitsForCilium("waits for Cilium: " + a.rolling)
	}
	return CiliumWait{Step: CiliumToRestart, Message: RemovalRestartingMessage}
}

// RemovalOwed tells whether the agent of some node has still to read that a
// bridge left Cilium's devices.
func (a *CiliumAgents) RemovalOwed() bool {
	if a == nil {
		return false
	}
	for node := range a.pods {
		if a.RemovalWait(node).Step != CiliumKnows {
			return true
		}
	}
	return false
}

// Names tells whether cilium-config names an interface among its devices.
func (a *CiliumAgents) Names(device string) bool {
	return a != nil && namesDevice(a.devices, device)
}

// whyNotReady says which container keeps an agent's pod from being ready, and
// the command that shows why: the logs of that container, or the pod's events
// when it has not started, as there are no logs. It names no state that comes
// and goes between two tries (CrashLoopBackOff): it is part of a status.
func whyNotReady(namespace string, pod *corev1.Pod) string {
	if pod == nil {
		return fmt.Sprintf("its pod is not there: see why with `kubectl -n %s describe ds/%s`", namespace, ciliumDaemonSet)
	}
	describe := fmt.Sprintf("see why with `kubectl -n %s describe pod %s`", namespace, pod.Name)
	for _, list := range []struct {
		what, runs string
		containers []corev1.ContainerStatus
	}{
		{"init container", "has not finished", pod.Status.InitContainerStatuses},
		{"container", "runs and is not ready", pod.Status.ContainerStatuses},
	} {
		for _, c := range list.containers {
			ended := c.State.Terminated
			if c.Ready || (ended != nil && ended.ExitCode == 0 && list.what != "container") {
				continue
			}
			if ended == nil {
				ended = c.LastTerminationState.Terminated
			}
			does := list.runs
			switch {
			case ended != nil:
				does = fmt.Sprintf("fails (exit code %d)", ended.ExitCode)
			case c.State.Running == nil:
				return fmt.Sprintf("its %s %s has not started: %s", list.what, c.Name, describe)
			}
			return fmt.Sprintf("its %s %s %s: see why with `kubectl -n %s logs %s -c %s`", list.what, c.Name, does, namespace, pod.Name, c.Name)
		}
	}
	return "its pod is not ready: " + describe
}

// maxNamesInMessage is how many keys of cilium-config, or nodes, a message
// names.
const maxNamesInMessage = 6

// keysText names the keys an agent has not read.
func keysText(keys []string) string {
	named := make([]string, 0, len(keys))
	for _, key := range keys {
		if key == ciliumUnknownKey {
			key = "some that k4all has no record of"
		}
		named = append(named, key)
	}
	return firstNames(named)
}

// firstNames are the first maxNamesInMessage of names, and how many more.
func firstNames(names []string) string {
	if more := len(names) - maxNamesInMessage; more > 0 {
		names = append(slices.Clone(names[:maxNamesInMessage]), fmt.Sprintf("%d more", more))
	}
	return strings.Join(names, ", ")
}

func agentReady(pod *corev1.Pod) bool {
	return pod != nil && pod.DeletionTimestamp == nil && podReady(pod) && !configRead(pod).IsZero()
}

// replaced tells whether the pod k4all deleted on a node is gone, or going.
func (a *CiliumAgents) replaced(node string) bool {
	r, ok := a.restarts[node]
	pod := a.pods[node]
	return ok && (pod == nil || pod.UID != r.UID || pod.DeletionTimestamp != nil)
}

// RestartGoesOn tells whether k4all restarted the agent of a node, and it is
// neither ready nor late.
func (a *CiliumAgents) RestartGoesOn(node string) bool {
	return a != nil && a.managed && a.replaced(node) && !agentReady(a.pods[node]) && a.now.Sub(a.restarts[node].At) < CiliumAgentTimeout
}

// Restarting is the first node whose agent k4all restarted, and which is neither
// ready nor late (RestartGoesOn), "" when there is none.
func (a *CiliumAgents) Restarting() string {
	if a == nil {
		return ""
	}
	for _, node := range slices.Sorted(maps.Keys(a.restarts)) {
		if a.RestartGoesOn(node) {
			return node
		}
	}
	return ""
}

// Away says why no node's address moves now, and k4all restarts no agent: an
// agent of nodes, the ones that are ready, is not ready, or the DaemonSet is
// being rolled out, whoever restarts them. An agent that starts while an
// address moves, its own or the one it reaches the API server at, may not come
// back. "" when nothing is away, or when k4all sees neither the agents nor
// their DaemonSet.
//
// back: the address goes back, which an agent that does not come back must not
// hold for good: that counts for as long as one of k4all's own may take
// (CiliumAgentTimeout), and a rollout for as long after its last new agent.
func (a *CiliumAgents) Away(nodes []string, back bool) string {
	if a == nil || (len(a.pods) == 0 && !a.daemonSet) {
		return ""
	}
	recent := func(at time.Time) bool { return !back || a.now.Sub(at) < CiliumAgentTimeout }
	var why []string
	for _, node := range nodes {
		if pod := a.pods[node]; !agentReady(pod) && recent(awaySince(pod)) {
			why = append(why, fmt.Sprintf("the agent of node %s is not ready", node))
			break
		}
	}
	if a.rolling != "" {
		var last time.Time
		for _, pod := range a.pods {
			if pod.CreationTimestamp.After(last) {
				last = pod.CreationTimestamp.Time
			}
		}
		if recent(last) {
			why = append(why, a.rolling)
		}
	}
	return strings.Join(why, "; ")
}

// awaySince is when an agent that is not ready last was, or came; zero
// without a pod.
func awaySince(pod *corev1.Pod) time.Time {
	if pod == nil {
		return time.Time{}
	}
	if pod.DeletionTimestamp != nil {
		return pod.DeletionTimestamp.Time
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady && c.LastTransitionTime.After(pod.CreationTimestamp.Time) {
			return c.LastTransitionTime.Time
		}
	}
	return pod.CreationTimestamp.Time
}

// podAddress is the address of the pod network a node is registered with; ""
// for a node with one of its own.
func (a *CiliumAgents) podAddress(pod *corev1.Pod) string {
	addr, err := netip.ParseAddr(pod.Status.HostIP)
	if err != nil || a.config == nil {
		return ""
	}
	for _, text := range strings.FieldsFunc(a.config.Data[ciliumPoolKey], func(r rune) bool { return r == ' ' || r == ',' }) {
		if pool, err := netip.ParsePrefix(text); err == nil && pool.Contains(addr) {
			return addr.String()
		}
	}
	return ""
}

// readDaemonSet reads whether the DaemonSet of the agents is there, and is
// being rolled out: its own controller restarts agents then, and a new agent
// has more that is new than its configuration.
func (a *CiliumAgents) readDaemonSet(ctx context.Context, c client.Reader) error {
	ds := &appsv1.DaemonSet{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: a.namespace, Name: ciliumDaemonSet}, ds); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		return fmt.Errorf("read the DaemonSet %s/%s: %w", a.namespace, ciliumDaemonSet, err)
	}
	a.daemonSet = true
	if ds.Status.ObservedGeneration != ds.Generation || ds.Status.UpdatedNumberScheduled < ds.Status.DesiredNumberScheduled {
		a.rolling = fmt.Sprintf("the DaemonSet %s/%s is being rolled out (%d of %d agents are up to date)", a.namespace, ciliumDaemonSet,
			ds.Status.UpdatedNumberScheduled, ds.Status.DesiredNumberScheduled)
	}
	return nil
}

// RestartAgent restarts the agent of a node: it records it on cilium-config,
// provided that is still as it was read, then deletes the very pod that was
// read. The DaemonSet makes the new one.
func (a *CiliumAgents) RestartAgent(ctx context.Context, c client.Client, node string) error {
	pod := a.pods[node]
	if pod == nil || a.config == nil {
		return fmt.Errorf("restart the Cilium agent of node %s: there is none", node)
	}
	restarts := map[string]agentRestart{node: {UID: pod.UID, At: a.now.UTC().Truncate(time.Second), Hash: a.recorded,
		ChangedAt: a.config.Annotations[ciliumConfigChangedAtAnnotation]}}
	for other, r := range a.restarts {
		if other != node && a.forThis(r) && a.pods[other] != nil {
			restarts[other] = r
		}
	}
	raw, _ := json.Marshal(restarts)
	patch, _ := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{
		"resourceVersion": a.config.ResourceVersion,
		"annotations":     map[string]interface{}{ciliumAgentRestartsAnnotation: string(raw)}}})
	if err := c.Patch(ctx, a.config, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("record the restart of the Cilium agent of node %s: %w", node, err)
	}
	a.restarts = restarts
	if err := c.Delete(ctx, pod, client.Preconditions{UID: &pod.UID}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("restart the Cilium agent %s/%s of node %s: %w", pod.Namespace, pod.Name, node, err)
	}
	return nil
}
