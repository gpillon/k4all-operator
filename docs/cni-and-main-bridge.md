# The CNI and the main bridge on a running cluster

Two fields of the ClusterConfig say what a cluster is installed with: `spec.networking.cni.type` and
`spec.features.ovsBridge.enabled`. From v0.8.0 the operator refuses an edit of either on a running cluster, because
it has no safe way to carry the change out: an earlier operator acted on the edit at once and left the cluster
without a pod network, or moved every node's address at the same moment.

From v0.8.0 it also refuses to turn `spec.features.ovsCni.enabled` off on a cluster that has Multus, because an
earlier operator removed Multus and left the nodes unable to start a pod.

This page says what the operator reads, what it writes when it refuses, and what to do in each state.

## The CNI

### What the operator reads

The operator reads from the API server which CNI the cluster has. It does not read the nodes.

| CNI | Objects that count |
|---|---|
| Calico | the Installation `default`, the namespace `calico-system`, the namespace `tigera-operator` |
| Cilium | in Cilium's namespace (`kube-system`): the DaemonSet `cilium`, the ConfigMap `cilium-config`, the Helm release `cilium` |

- One object is enough: a namespace alone counts as "the cluster has this CNI".
- An object that is being deleted still counts. A CNI is gone only when none of its objects is left.
- CRDs and their objects (CiliumNode, Calico's IPPool) do not count.

`status.activeCNI` of the ClusterConfig is the result: `calico`, `cilium`, `none` (no object of either) or `mixed`
(objects of both). It is never a copy of the spec.

### A switch that is refused

The spec names one CNI and the cluster runs the other, whole.

- The ClusterConfig has the condition `CNISwitch`, status `False`, reason `Refused`. Its message names the objects
  the operator found.
- Nothing is uninstalled. The other CNI is not installed: its components are `Skipped` with a message that starts
  with `CNI switch refused:`.
- The CNI that runs, MetalLB and every other component are reconciled and upgraded as usual. The ReleaseManifest
  stays Ready, so an upgrade does not wait on the refusal.
- One exception: an edit that asks for the other CNI and takes MetalLB out of the release in the same change
  (Cilium runs with a dedicated ingress address; the edit asks for Calico and removes the address). MetalLB is then
  left as it is, and the ReleaseManifest is not Ready, with the reason `ComponentsHeld` and `metallb` in its
  message, until the type is put back.

What to do: set `spec.networking.cni.type` back to the CNI that runs. The condition goes at the next reconcile.

### A CNI that is half removed

One CNI, and at least one of its objects is being deleted. This is what an operator before v0.8.0 left when the
type was changed: an Installation that waits on its finalizers, with the tigera operator already gone.

- The condition `CNISwitch` says that the CNI is half removed and names the objects.
- The operator applies nothing of that CNI again, installs no other CNI, and neither installs, upgrades nor
  uninstalls MetalLB. Their status message starts with `left as it is:`.
- The ReleaseManifest is not Ready, with the reason `ComponentsHeld`. While components are held this is the reason
  also when another component failed: the components' own states still say which.

An object that is being deleted cannot be kept, so the only way on is to finish the removal by hand:

1. Decide which CNI the cluster will run, and set `spec.networking.cni.type` to it.
2. Remove what is left of the old CNI. For Calico:

   ```sh
   kubectl get installation default -o jsonpath='{.metadata.finalizers}'
   kubectl patch installation default --type=merge -p '{"metadata":{"finalizers":null}}'
   kubectl delete namespace calico-system tigera-operator
   ```

   Both namespaces must go: `tigera-operator` alone still counts as Calico. For Cilium: `helm uninstall cilium -n
   kube-system`, then check that the DaemonSet `cilium` and the ConfigMap `cilium-config` are gone.
3. On every node, remove what the old CNI left (its file in `/etc/cni/net.d`, its interfaces and rules) and reboot
   the node. A node that keeps the old CNI's file gives its new pods no network, whatever the operator installs.
4. When no object of the old CNI is left, the operator installs the CNI the spec names, as on a new cluster. It
   looks again within a minute.
5. One case needs one more command: the spec names the CNI that was removed, and its component still says
   `Installed` in the ReleaseManifest (a person deleted its objects, or the type was put back). The operator
   applied that component already and does not apply it again: `status.activeCNI` says `none` and the
   ReleaseManifest says Ready. Ask for the component again (`calico`, or `cilium`):

   ```sh
   kubectl annotate releasemanifest k4all k4all.magesgate.com/force-resync=calico
   ```

Before step 2, when the new CNI is Cilium: MetalLB is in the release with Calico, and with Cilium only while the
ingress has a dedicated address. Without one the operator uninstalls MetalLB with Calico, and MetalLB's CRDs go
with every pool and advertisement of the cluster. Save your own first:

```sh
kubectl get ipaddresspools,l2advertisements,bgppeers,bgpadvertisements -A -o yaml > metallb-objects.yaml
```

### Two CNIs (`mixed`)

The cluster has objects of both CNIs: a switch was begun and not finished, or something of the other CNI was left
behind.

- `status.activeCNI` is `mixed`, and the condition `CNISwitch` names the objects of each CNI.
- The operator installs, upgrades and uninstalls no component of either CNI, and leaves MetalLB as it is.
- The ReleaseManifest is not Ready, with the reason `ComponentsHeld`. An upgrade that moves the version of a held
  component waits for it and then stops: clean up before an upgrade.

What to do: keep `spec.networking.cni.type` on the CNI the pods run on, and delete every object of the other one
(the table above; an Installation that does not go needs its finalizers removed, as in step 2). The operator goes
on within a minute of the last object going.

### Only a namespace is left

The Installation was deleted by hand and `tigera-operator` is still there. The operator counts the cluster as
running Calico. With the type on `calico` it reports `calico` as `Installed` and does not write the Installation
again, because it applied that component already. To have it applied again:

```sh
kubectl annotate releasemanifest k4all k4all.magesgate.com/force-resync=calico
```

To leave Calico for good, delete the namespace too.

## MetalLB next to Cilium

On Cilium, k4all runs MetalLB only for the ingress's dedicated address (`spec.ingress.traefik.dedicatedIP`).
Cilium has an address allocator of its own, LB IPAM, which starts with the first CiliumLoadBalancerIPPool. Both take
the LoadBalancer Services without a `loadBalancerClass`, and then rewrite their status without end (k4all#176). So:

- **While k4all runs MetalLB, Services without a class are MetalLB's.** The operator gives Cilium the Helm value
  `defaultLBServiceIPAM: none`. Cilium's LB IPAM then serves only the Services with one of Cilium's classes:
  `io.cilium/l2-announcer`, with `networking.cni.cilium.l2announcements` on, or `io.cilium/bgp-control-plane`, with
  Cilium's BGP control plane on.
- **Without MetalLB the value is Cilium's default again** (`lbipam`): its LB IPAM serves both. While a MetalLB that is
  no longer wanted is still there (its uninstall failed, or is held), the value stays `none`.
- `defaultLBServiceIPAM` in `componentOverrides.cilium` wins over both. Where Cilium is `Unmanaged`, set it by hand
  and restart cilium-operator.
- **With a dedicated address and no MetalLB**, nobody serves the Services without a class. This is a cluster whose
  ReleaseManifest has `metallb` as `Removed`, or as `Unmanaged` with MetalLB deleted by hand: the operator reads
  only the ClusterConfig for this, and Cilium still gets `none`. Set `defaultLBServiceIPAM: lbipam` in
  `componentOverrides.cilium`.

Only cilium-operator allocates addresses, and it reads the value when it starts. The operator restarts its pods once
when the value changes, and records that in the annotation `k4all.magesgate.com/operator-lb-ipam` of `cilium-config`.
The operator does not restart the agents, and nobody has to restart them for this.

A k4all hop does restart one agent. When the sync of the release changed `cilium-config`, `k4all-upgrade` restarts
the Cilium agent of the node that does the sync, then Multus there. So a cluster with a dedicated address sees that
restart on that node in the hop to v2.8.0, because this value changes.

After a rollback of the operator to v0.7.5 and a return to v0.8.0, the annotation can already say `none` while
cilium-operator still runs with `lbipam`, and the operator does not restart it. If addresses still come and go then,
delete its pods by hand: `kubectl -n kube-system delete pods -l io.cilium/app=operator`.

A Service without a class that has its address from a Cilium pool gets none from Cilium any more. Give it Cilium's
class (the field cannot be changed on a LoadBalancer Service: create the Service again), or make a MetalLB
IPAddressPool, with its L2Advertisement, for it.

## Secondary networks (`features.ovsCni`)

### Turned on over a running Cilium

`spec.features.ovsCni.enabled` installs Multus and OVS CNI. On Cilium it also gives Cilium the Helm value
`cni.exclusive: false`, which is `cni-exclusive: "false"` in `cilium-config`. The operator does not restart the Cilium
agents, and an agent reads `cilium-config` only when it starts. On a cluster installed with the feature on, the
agents start with the value and nothing more is needed. Turned on later, this happens:

- An agent from before still runs with `cni-exclusive` on. It watches `/etc/cni/net.d` and renames every CNI
  configuration that is not its own: Multus's `00-multus.conflist` becomes `00-multus.conflist.cilium_bak` a moment
  after Multus wrote it.
- Multus writes that file once, when its pod starts.
- The agents that restart later no longer rename anything, and nothing writes the file again.

Every component then says `Installed`, and a pod that asks for a secondary network runs with its first interface
only, without the annotation `k8s.v1.cni.cncf.io/network-status`. Seen with v0.7.5 and with v0.8.0-rc.1.

What to do: restart cilium-operator, then the agents, then Multus. From v0.8.0 the message of the `cilium` component,
which waits for the agents' restart, gives the whole command when `cni-exclusive` turned off is among what the agents
have not read:

```sh
kubectl -n kube-system rollout restart deploy/cilium-operator && \
  kubectl -n kube-system rollout status deploy/cilium-operator && \
  kubectl -n kube-system rollout restart ds/cilium && \
  kubectl -n kube-system rollout status ds/cilium && \
  kubectl -n kube-system rollout restart ds/kube-multus-ds && \
  kubectl -n kube-system rollout status ds/kube-multus-ds
```

Until Multus has restarted after the agents (the last two commands), pods and VMs get no secondary network; those
that asked for one before then must be made again. For a VM that means a stop and a start.

What the operator does not do:

- **It does not restart Multus.** The command does.
- **It does not see whether Multus restarted.** Once the agents have restarted, the message is gone and the component
  is `Installed` as before, with or without Multus's restart. After a restart of the agents alone, run the last two
  commands. On a node, `ls /etc/cni/net.d` tells: `00-multus.conflist.cilium_bak` without `00-multus.conflist` means
  Multus has still to restart there.
- **It names Multus only when it knows that `cni-exclusive` changed.** The annotation
  `k4all.magesgate.com/config-changed-keys` of `cilium-config` says what it recorded. When it could not see what an
  apply changed, the annotation says `unknown` and the command stops at the agents: restart Multus after them all the
  same, if the feature was turned on since the agents started.

A NetworkBridge that waits for the same restart of the agents gives the same command in its status.

### Turned off: refused

From v0.8.0 the operator refuses to turn `features.ovsCni` off on a cluster where Multus is installed. Multus and
OVS CNI stay installed and managed, the ClusterConfig gets the condition `SecondaryNetworks` with reason `Refused`,
and setting the field back to `true` clears it. An earlier operator removed Multus and left its CNI configuration on
every node, where no new pod could start afterwards.

Why the removal is not safe yet:

- Multus's pod writes `/etc/cni/net.d/00-multus.conflist` on its node, first in the directory, and a token for the
  API server beside it (`multus.d/multus.kubeconfig`). From then on every pod start on the node goes through Multus,
  also for a pod that asks for no secondary network.
- The uninstall deleted the DaemonSet and Multus's ServiceAccount and left both files. The API server then refuses
  that token, and every new pod stays in `ContainerCreating` with `error waiting for pod: Unauthorized`. The pods
  that run go on, the node is `Ready` and every component says `Skipped`, so nothing shows before the next pod start.
- The operator cannot clean a node's directory yet.

While the edit is refused:

| What | State |
|---|---|
| ClusterConfig condition `SecondaryNetworks` | `False`, reason `Refused`, with the message below |
| `multus-cni`, `ovs-cni` in the ReleaseManifest | `Installed`, upgraded with the release as before |
| `status.features.ovsCniReady` | as before the edit |
| Cilium's `cni.exclusive` | stays `false` |
| ReleaseManifest `Ready` | `True` |

The message: "features.ovsCni.enabled cannot be turned off on a running cluster yet: Multus is installed, and removing
it would leave its CNI configuration on every node, where no new pod could start. Multus and OVS CNI stay installed
and managed. The removal comes in a later release. Set the field back to true."

What counts as "Multus is installed": the DaemonSet `kube-system/kube-multus-ds` is there, and it is k4all's (the
ReleaseManifest says `multus-cni` is `Installed`, or k4all applied the DaemonSet). So:

- Turning the feature **on** is never refused.
- A cluster whose feature is off and that has no such DaemonSet is left as it is. The operator never installs Multus
  there, whatever the ReleaseManifest's status says.
- A Multus that somebody else installed, or a `multus-cni` that the release marks `Unmanaged`, is not held.

Not covered: `management: Removed` set by hand on `multus-cni` in the ReleaseManifest still uninstalls it, with the
same result on the nodes.

### A cluster an earlier operator left without Multus

A cluster where the feature was turned off under an operator before v0.8.0 has no Multus any more, and its nodes
still have Multus's file. The operator cannot tell: `multus-cni` is `Skipped`, as on a cluster that never had the
feature, and the file is on the nodes. It says nothing there and installs nothing.

The signs: new pods stay in `ContainerCreating`, and their events say
`plugin type="multus" failed (add) ... error waiting for pod: Unauthorized`. A reboot in that state takes the cluster
down: on a lab node 29 of 39 pods did not start afterwards, CoreDNS, Traefik and the operator among them, with the
node still `Ready`.

Two repairs, both seen on a lab node (k4all v2.7.8, Calico):

- **On each node, delete the file:** `sudo rm /etc/cni/net.d/00-multus.conflist`. All pods ran 26 seconds later. A
  pod that had a secondary network comes back with its first interface only and an old `network-status` annotation.
- **Turn the feature on again, before any reboot.** Multus comes back and writes its file and its token again; the
  pods that were stuck ran 12 seconds later. After a reboot the operator's own pod is among those that do not start,
  so delete the file then.

## The main bridge

### The note

`spec.features.ovsBridge.enabled` says what the install started with: an OVS bridge on the main interface of every
node, or none. At its first reconcile the operator writes that down once, in an annotation of the ClusterConfig:

```
k4all.magesgate.com/ovs-bridge-installed: "true" | "false"
```

- `"true"` when the field is on, or when a node has a policy `ovs-bridge-<node>` that k4all wrote (the field was
  turned off under an operator that removed nothing).
- `"false"` otherwise.

The operator works with the note, not with the field, until it has made the bridge a NetworkBridge (below):

- Cilium's `devices` name `ovs-bridge` when the note is `"true"`.
- The policies the nodes have stay, whatever the field says.
- No node gets a policy `ovs-bridge-<node>` any more: the bridge of a node is made by the NetworkBridge
  `ovs-bridge`.

### The NetworkBridge `ovs-bridge`

The bridge on the main interface is a NetworkBridge like any other, named `ovs-bridge`, with
`uplink.defaultRoute: true`. On a cluster installed with the bridge the operator creates that object once, and
then writes down that it decided, in a second annotation of the ClusterConfig:

```
network.k4all.magesgate.com/main-bridge-seeded: "true" | "false"
```

- `"true"`: the cluster has the object (or had it: an admin who deletes it gets no new one).
- `"false"`: the cluster was installed without the bridge, and nothing was made.
- The object is made for every node when the note is `"true"` and the field is on. With the field off and a bridge
  on some nodes, it is made with a `nodeSelector` that names those nodes: a node that joins gets none.
- The annotation is written only after the object exists and its status has an entry for every node.

From then on that annotation is what the operator works with, in place of the note: the refusal of an edit of the
field compares the field with it, and Cilium's `devices` come from the NetworkBridges that carry a node's address.
The bridge itself is changed and removed as a NetworkBridge (the Network page, or `kubectl`), with no edit of the
field and no refusal.

Removing the bridge, or adding it again, moves each node's address between the bridge and the NIC, one node at a
time. On control planes with kube-vip the API address can be away for up to about 25 s at a control plane's turn;
each node's own API server, etcd and the workloads go on. A pod or a VM attached to the bridge holds the removal
(the object's condition `InUse`).

### A cluster that comes from an older k4all

A cluster installed before v0.8.0 has a policy `ovs-bridge-<node>` on each node, which the node settings wrote
once. The upgrade changes nothing there. The operator makes the NetworkBridge `ovs-bridge` (or keeps the one an
admin made), and leaves every node as it is:

```sh
kubectl get networkbridge ovs-bridge -o jsonpath='{range .status.nodes[*]}{.name}{" "}{.phase}{" "}{.reason}{"\n"}{end}'
kubectl get networkbridge ovs-bridge -o jsonpath='{.status.conditions[?(@.type=="WaitsForTakeOver")].message}'
```

Each such node says `Adopted` with the reason `WaitsForTakeOver`, the object is `Ready`, and its condition
`WaitsForTakeOver` (status `True`, reason `OnDemand`) says how many nodes that is and what to do. Nothing waits for
it: upgrades, node settings and CNI switches go on, and so does everything on the bridge:

| On `ovs-bridge`, on a node that was not taken over | |
|---|---|
| A ClusterNetwork without `nodeAccess` (a VLAN for VMs and pods), existing or new | Works. Nothing of it is on a node: its attachments are made, changed and removed as on any bridge. |
| A ClusterNetwork with `nodeAccess`, existing, new, changed or deleted | Works as before v0.8.0. The node's interface is written into the node's policy `k4all-network-<node>`, next to the old policy `ovs-bridge-<node>`, which stays. |
| Hand-made attachments, pods and VMs on the bridge | Work, and hold a delete of the bridge (`InUse`) as on any bridge. |
| Another NetworkBridge, on another NIC | Is rolled out; the policy `ovs-bridge-<node>` stays. |
| A node that joins | Gets its bridge from the NetworkBridge, as on a fresh install. It needs no take-over, and a node whose take-over failed does not hold it. |
| The bridge itself: its uplink, its MTU, its removal | Needs the take-over. |

The take-over makes the node's own policy `k4all-network-<node>` name the bridge and deletes the old policy.
**It changes nothing on the node.** It is asked for in one of three ways:

- The annotation, on the object: `kubectl annotate networkbridge ovs-bridge network.k4all.magesgate.com/take-over=true`
- A change of the object's spec (an uplink, an MTU, a `nodeSelector`): the spec is what the nodes are to have, and
  the operator makes it so only on a bridge it took over. It counts changes from the generation it found the object
  at (the annotation `network.k4all.magesgate.com/as-found-generation`). A spec changed in the moments before the
  new operator's first look is not seen as one, and a spec the operator put back because nobody confirmed a change
  is none: use the annotation then.
- A delete of the object, once nothing uses the bridge: it first takes every node over, then removes the bridge.
  While a network, a pod, a hand-made attachment or a VM holds the delete (`InUse`), no node changes.

A network on the bridge does not ask for it.

Then the nodes are taken over one at a time, in the order of a network rollout (workers, control planes by name,
the bootstrap node last), and not during an upgrade hop, a node-settings step or a CNI switch:

- `Adopted` with the reason `WaitsForTakeOver`: the node waits for its turn. Nothing moves on it.
- `Applying`, then `Ready`: the node's own policy names the bridge, and the old policy is deleted once nmstate
  applied the new one and the node is ready. On the control plane that holds the API address, that address can be
  away for a second or two and comes back by itself.
- `Failed` with the reason `KeepsCurrent`: **the take-over of this node was refused, and nothing was written.** The
  spec does not describe the bridge the node has, and the take-over changes nothing. The message names what
  differs:
  - another MTU (`spec.mtu` of an object made before v0.8.0 was never applied to this bridge): take `spec.mtu`
    out, let the node be taken over, and change the MTU after, as a second step, with a confirm timeout like any
    change. That `spec.mtu` did reach one thing: the node interfaces of the ClusterNetworks on the bridge that set
    no MTU of their own. Give each such network the same `spec.mtu` first (nothing is written then: it is what its
    interfaces have), or its interfaces are written again without an MTU when the bridge's goes;
  - another uplink: give the object `uplink.defaultRoute: true`, or the uplink the bridge has;
  - a port on the bridge that k4all did not make (an internal interface added by hand): remove it from the node. A
    ClusterNetwork with `nodeAccess` makes such an interface as k4all's.

  For the first two the message carries the `kubectl patch` command, ready to paste. The take-over of that node goes on by itself once the spec and the node agree. Or leave the node as it is: its
  bridge works. Such a node holds no other node. Deleting the object is no way out: the delete first takes the
  node over, with the same spec. The spec can still be changed while the object is being deleted.
- `Failed` with the reason `ApplyFailed`: nmstate could not apply the node's policy, and put the node back as it
  was, with its bridge and its old policy. The nodes after it are not taken over (a node that joins still gets its
  bridge). To try again, delete the policy `k4all-network-<node>`: the operator writes it again. On the control
  plane that holds the API address, move the address to another control plane first (on that node, move kube-vip's
  manifest out of `/etc/kubernetes/manifests`, wait until the address answers from another control plane, and move
  it back), then delete the policy.

Removing the annotation after the take-over started does not undo it: the nodes that were taken over stay so, the
node whose policy is written is finished, and the others wait again.

Do not remove the object's finalizer by hand to end a delete that waits: the nodes would keep their bridges with no
NetworkBridge.

Cilium's `devices` name `ovs-bridge`, on a cluster installed with it, for as long as the NetworkBridge exists or a
node has a policy `ovs-bridge-<node>`, whatever the object's status says of a node. Only a removal that is over
takes it out; the operator then restarts the agents one node at a time.

On a cluster installed with static node addresses and an API VIP, the old policy of the node that was installed
first can name the VIP among the bridge's own addresses (it copied the NIC's addresses while kube-vip had the VIP
there). That node then keeps the VIP on its bridge whoever holds it. The take-over ends that, and it is the one
thing it takes off a node: the node's own policy names the node's address alone, and the VIP leaves that bridge at
the node's turn. If the node holds the VIP at that moment, kube-vip puts it back within a second or two. Without
the take-over, remove the VIP from the old policy by hand (`kubectl edit nncp ovs-bridge-<node>`, the address under
the interface `ovs-bridge`).

### An edit that is refused

When the field differs from the note, the ClusterConfig has the condition `MainBridge`, status `False`, reason
`Refused`, and nothing changes on any node. Set the field back to the value the message names. To change the
bridge of the main interface, use the Network page of the console.

Setting the field back to `true` is not always without effect: every node that has no policy then gets its bridge
at once, and its address moves onto it. If some nodes must stay without a bridge, leave the field off and keep the
condition, or correct the note.

### Correcting the note

Nothing rewrites the note. It can be wrong in two cases: the field was edited in the moments before the operator
that writes it started, or a policy of a node that no longer exists made it `"true"` on a cluster whose nodes have
no bridge. To correct it:

```sh
kubectl annotate clusterconfig k4all-cluster-config k4all.magesgate.com/ovs-bridge-installed=false --overwrite
```

Check the nodes first (`kubectl get nncp`, and `ovs-vsctl show` on a node). With the note `"false"` Cilium's
`devices` lose `ovs-bridge` at the next reconcile: on a node whose address is on the bridge, the agent then finds
no device and stops.

Once the annotation `main-bridge-seeded` is there the note is no longer read: correct the NetworkBridge instead.
