package hooks

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// The Cilium chart runs two replicas of cilium-operator and keeps them on
// different nodes (a required pod anti-affinity, and host ports). On a
// cluster of one node the second replica is Pending for good, and a change
// of the pod template never rolls out: the Deployment may lack one replica
// and already does, so its controller does not remove the old pod, and the
// new pods find no place next to it. The old cilium-operator then runs on
// until a person deletes its pod (gpillon/k4all-operator#176).
//
// The chart's own answer is one replica: with operator.replicas 1 it
// renders a rolling update that may lack that one replica (maxUnavailable
// 100%), so the old pod goes first. The hook sets it while one node can run
// cilium-operator, and leaves the chart's two otherwise. The count is among
// the component's cluster inputs, so Cilium is applied again when a second
// node joins, or when the cluster is back to one.

const (
	// ciliumOperatorValues is the chart's values key of cilium-operator.
	ciliumOperatorValues = "operator"
	// ciliumOneOperatorInput is in Cilium's cluster inputs while it is
	// applied with one cilium-operator replica.
	ciliumOneOperatorInput = "operator-replicas=1"
)

// oneOperatorNode tells whether exactly one node of the cluster can run
// cilium-operator.
func (h *CiliumHook) oneOperatorNode(ctx context.Context) (bool, error) {
	if h.client == nil {
		return false, nil // a hook without a cluster: nothing to read
	}
	nodes := &corev1.NodeList{}
	if err := h.client.List(ctx, nodes); err != nil {
		return false, fmt.Errorf("list nodes: %w", err)
	}
	count := 0
	for i := range nodes.Items {
		if runsCiliumOperator(&nodes.Items[i]) {
			count++
		}
	}
	return count == 1, nil
}

// runsCiliumOperator tells a node that can run cilium-operator: a Linux
// node that keeps its pods away with no taint the chart's Deployment does
// not tolerate. A node counts whether it is Ready or not, cordoned or not:
// the taints of a node's condition (node.kubernetes.io/...) come and go, and
// the answer must not change while a node restarts or is drained.
func runsCiliumOperator(node *corev1.Node) bool {
	if os, ok := node.Labels[corev1.LabelOSStable]; ok && os != "linux" {
		return false
	}
	for _, taint := range node.Spec.Taints {
		if taint.Effect != corev1.TaintEffectNoSchedule && taint.Effect != corev1.TaintEffectNoExecute {
			continue
		}
		switch {
		case passingTaint(taint.Key):
		case taint.Key == "node-role.kubernetes.io/control-plane", taint.Key == "node-role.kubernetes.io/master":
		default:
			return false
		}
	}
	return true
}

// passingTaint tells a taint that comes and goes with the state of a node, and
// says nothing of what the node is for.
func passingTaint(key string) bool {
	return strings.HasPrefix(key, "node.kubernetes.io/") ||
		key == "node.cloudprovider.kubernetes.io/uninitialized" || key == ciliumAgentNotReadyTaint
}
