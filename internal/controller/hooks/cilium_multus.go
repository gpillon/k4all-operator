package hooks

import (
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
)

// Multus after a restart of the Cilium agents, with features.ovsCni turned on
// over a running Cilium.
//
// With features.ovsCni k4all gives Cilium cni.exclusive off
// (BuildCiliumValues), which reaches cilium-config as cni-exclusive, and the
// agents read it at their next start only. An agent from before still runs
// with cni-exclusive on: it watches /etc/cni/net.d and renames every CNI
// configuration but its own, Multus's too, as soon as it is written. Multus
// writes its configuration once, when its pod starts, and then never looks at
// it again. So Multus, installed next to agents from before, loses its
// configuration within a moment; the agents that then restart no longer
// rename anything, and nobody writes the file again: every component says
// Installed, and a pod that asks for a secondary network runs with its first
// interface only (seen on a lab cluster, with v0.7.5 and with v0.8.0-rc.1
// alike). Multus has to restart after the agents, and the pods and VMs that
// asked for a secondary network before that have to be made again.
//
// k4all does not restart Multus by itself here: the command it prints for the
// agents ends with Multus's restart, and the message says why. Once the
// agents have restarted there is no message left, whether Multus was
// restarted or not: the operator does not tell a Multus that still has to
// restart from one that need not.

const (
	// ciliumExclusiveKey is the key of cilium-config that tells an agent to
	// keep /etc/cni/net.d for Cilium alone ("true", the chart's default).
	ciliumExclusiveKey = "cni-exclusive"

	// multusNamespace and multusDaemonSet are Multus's DaemonSet, as its
	// published manifest names it (component multus-cni).
	multusNamespace = "kube-system"
	multusDaemonSet = "kube-multus-ds"

	// MultusAfterAgentsNote says what does not work until Multus has
	// restarted after the Cilium agents, and what must be made again.
	MultusAfterAgentsNote = "Until Multus has restarted after the agents (the last two commands), pods and VMs get no " +
		"secondary network; those that asked for one before then must be made again"
)

// multusAfterAgents tells whether Multus must restart after the agents that
// have not read the keys unread of cilium-config: k4all runs Multus here
// (multus: features.ovsCni), cilium-config turns cni-exclusive off, and that
// is among what they have not read. Not when it is turned back on: Multus
// goes then, and the agents that restart put its configuration aside.
func multusAfterAgents(multus bool, cm *corev1.ConfigMap, unread []string) bool {
	return multus && cm != nil && cm.Data[ciliumExclusiveKey] == "false" && slices.Contains(unread, ciliumExclusiveKey)
}

// MultusRestartCommand restarts Multus, and waits for it, for no longer than
// its timeout.
func MultusRestartCommand() string {
	return fmt.Sprintf("kubectl -n %[1]s rollout restart ds/%[2]s && kubectl -n %[1]s rollout status ds/%[2]s --timeout=10m",
		multusNamespace, multusDaemonSet)
}

// ciliumRestartCommand is CiliumRestartCommand, followed by Multus's restart
// when Multus must restart after the agents (multusAfterAgents).
func ciliumRestartCommand(namespace string, multus bool) string {
	if !multus {
		return CiliumRestartCommand(namespace)
	}
	return CiliumRestartCommand(namespace) + " && " + MultusRestartCommand()
}

// WithMultus says whether k4all runs Multus on the cluster (features.ovsCni,
// also while its removal is refused): the command that restarts the agents
// then ends with Multus's restart where it must (multusAfterAgents).
func (a *CiliumAgents) WithMultus(wanted bool) *CiliumAgents {
	if a != nil {
		a.multus = wanted
	}
	return a
}
