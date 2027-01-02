# External nodes

A cluster can have a node that was not installed with k4all: another Linux with its own kubelet, joined with
`kubeadm join`. For k4all it is an **external node**. k4all runs its components there, and leaves its operating system
alone.

## Which nodes are external

A node is external when `status.nodeInfo` says what no k4all node says: an operating system that is not Fedora, or a
container runtime that is not CRI-O. There is nothing to set.

A node that runs Fedora with CRI-O may be a k4all node that has just joined, or one whose `k4all-upgrade` does not run.
It is not taken for external, and an upgrade does not start while it has not reported its release. An annotation decides,
both ways:

    kubectl annotate node NAME k4all.magesgate.com/external=true    # not installed with k4all
    kubectl annotate node NAME k4all.magesgate.com/external=false   # a k4all node, whatever it says

On a node that has `k4all-upgrade` and is set external by hand, stop `k4all-upgrade-agent.timer` and
`k4all-upgrade.timer` too: they report the release of the node, and a cluster patch waits when it is another one.

A node that stops being external is a k4all node like the others. If its release is behind `spec.targetRelease` of the
ClusterUpgrade, it is next: it is cordoned, drained and rebooted at once, and nothing asks first. To choose the moment,
pause the ClusterUpgrade before, and set `paused` to `false` when the node may restart:

    kubectl patch clusterupgrade k4all --type merge -p '{"spec":{"paused":true}}'

`kubectl get nodeconfigs` shows the type `external`, `kubectl get nodes` the Kubernetes version. The status of the
ClusterUpgrade has both.

## What k4all does not do there

| What | On an external node |
| --- | --- |
| An upgrade of the nodes (cordon, drain, reboot) | nothing; it does not count for "every node runs the release" |
| Node settings (`spec.nodes` of the ClusterConfig) | Skipped |
| NetworkBridge, ClusterNetwork, the OVS bridge of the installation | Skipped; what is there stays |
| FirewallRule | Skipped: open the ports by hand |
| Tools and static pods on the host of a control plane | not installed there |
| The certificates for a new control plane (NodeJoinRequest) | uploaded from a control plane of k4all |

Components with pods on every node (the CNI, storage, the load balancer) run there as on the others. A Rook cluster that
uses all nodes takes the empty disks of an external node too.

**With Cilium,** a NetworkBridge that has the address of an external node stays among Cilium's devices, because Cilium
does not find an Open vSwitch bridge by itself. Two cases are for the admin:

- **Before you delete such a NetworkBridge,** give the node's address back to its network card. k4all does not do it on an
  external node, and Cilium no longer knows the bridge once the NetworkBridge is gone.
- **A bridge that k4all did not make** goes in `networking.cni.cilium.additionalDevices` of the ClusterConfig. Without
  `features.ovsBridge` and without a NetworkBridge that has a node's address, Cilium then uses only the devices of this
  list, on every node: name the network card of every other node too.

An external node that is not Ready holds an upgrade, as any node does: `k4all-upgrade` starts nothing while a node is
away. Bring it back, or delete its Node.

A k4all node that became external in the middle of an upgrade can keep two annotations, and nothing removes them there.
They hold the components, the node settings and the next upgrade, and the status names the node. Remove them:

    kubectl annotate node NAME k4all.magesgate.com/upgrade-in-progress- k4all.magesgate.com/upgrade-phase-

The operator writes `k4all.magesgate.com/node-type=external` on the node, and `k4all.magesgate.com/release` with the
release of the k4all nodes, because `k4all-upgrade` syncs a cluster patch only when every Node has it. It is not the
release of the external node, and nothing reads it as that.

## What its admin does

- Keep the kubelet at the minor version of the API server, or up to three minor versions behind. It must never be newer:
  hold the packages of kubelet and kubeadm, so that an update of the system does not bring another minor version.
- Update the kubelet **after** an upgrade of k4all that brings a new Kubernetes: `kubeadm upgrade node`, then the
  packages of kubelet and the container runtime, then a restart of the kubelet. When it is already so old that the new
  Kubernetes does not support it, update it before. The readiness report says both (`ExternalKubelet`).
- Keep the container runtime at a version that supports that Kubernetes.
- `kubeadm upgrade node` writes the cluster's kubelet configuration on the node, with the node settings that the
  ClusterConfig has.

## A cluster of external nodes only

ClusterUpgrade does not support it: `k4all-upgrade` on a control plane fetches and applies a release, and no node has it.
The upgrade fails at once and says so. So does a component that is installed on the host of a control plane, such as a
command line tool: turn it off, or set it `Unmanaged`.
