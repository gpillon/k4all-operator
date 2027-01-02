# The CNI and the main bridge on a running cluster

Two fields of the ClusterConfig say what a cluster is installed with: `spec.networking.cni.type` and
`spec.features.ovsBridge.enabled`. From v0.8.0 the operator refuses an edit of either on a running cluster, because
it has no safe way to carry the change out: an earlier operator acted on the edit at once and left the cluster
without a pod network, or moved every node's address at the same moment.

Turning `spec.features.ovsCni.enabled` off is carried out node by node, and waits while something uses the secondary
networks or a node is not `Ready` ([below](#turned-off)).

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

An object that is being deleted cannot be kept, so the only way on is to finish the removal by hand. The steps for
Calico are in k4all's page on networking:
[A CNI change that stopped half way](https://github.com/gpillon/k4all/blob/main/docs/networking.md#a-cni-change-that-stopped-half-way-on-v27x).

- **They were tested on a cluster of one node only.** On a cluster of several nodes do not follow them: open an
  [issue](https://github.com/gpillon/k4all/issues) first.
- **Follow all of them, in their order.** To delete Calico's objects is not enough. A finalizer of Calico keeps the
  namespace `calico-system`. And with no CNI on the node the operator's own pod has no network, so it cannot install
  the next CNI: the steps lend it a bridge first, and clear a taint that Calico leaves.
- They are for a Calico that is half removed. For a half removed Cilium there are no tested steps: open an issue.

What the operator does once the steps are done:

- When no object of the old CNI is left (the table above), it installs the CNI that `spec.networking.cni.type` names,
  as on a new cluster. It looks again within a minute.
- **It does not apply again a component that it has as `Installed`.** This happens when the spec names the CNI that
  was removed: a person deleted its objects, or the type was put back. `status.activeCNI` then says `none`, and the
  ReleaseManifest says Ready. Ask for the component again (`calico`, or `cilium`):

  ```sh
  kubectl annotate releasemanifest k4all k4all.magesgate.com/force-resync=calico
  ```

- **MetalLB leaves the release with Calico** when the new CNI is Cilium and the ingress has no dedicated address. From
  v0.8.2 it stays while you have pools or other objects of its own, and says what to do: see
  [When the dedicated address goes](#when-the-dedicated-address-goes). Cilium is installed all the same. `calico` says
  `uninstall queued:` until MetalLB is settled, so settle it before an upgrade.

An operator before v0.8.2 uninstalls MetalLB there with every pool and advertisement of the cluster. If MetalLB is
still installed, save your own objects before the first step:

```sh
kubectl get ipaddresspools,l2advertisements,bgppeers,bgpadvertisements,bfdprofiles,communities -A -o yaml > metallb-objects.yaml
```

### Two CNIs (`mixed`)

The cluster has objects of both CNIs: a switch was begun and not finished, or something of the other CNI was left
behind.

- `status.activeCNI` is `mixed`, and the condition `CNISwitch` names the objects of each CNI.
- The operator installs, upgrades and uninstalls no component of either CNI, and leaves MetalLB as it is.
- The ReleaseManifest is not Ready, with the reason `ComponentsHeld`. An upgrade that moves the version of a held
  component waits for it and then stops: clean up before an upgrade.

What to do: keep `spec.networking.cni.type` on the CNI the pods run on, and delete every object of the other one (the
table above). An Installation, or the namespace `calico-system`, that does not go is held by finalizers: k4all's page
has the commands, in the step that finishes the removal of Calico. The operator goes on within a minute of the last
object going. If the pods have no network any more, the change stopped half way: see the section before this one.

### Only a namespace is left

The Installation was deleted by hand and `tigera-operator` is still there. The operator counts the cluster as
running Calico. With the type on `calico` it reports `calico` as `Installed` and does not write the Installation
again, because it applied that component already. To have it applied again:

```sh
kubectl annotate releasemanifest k4all k4all.magesgate.com/force-resync=calico
```

To leave Calico for good, delete the namespace too.

### Calico's pools of pod addresses

k4all gives Calico one pool when it installs it: `spec.cluster.podNetwork` of the ClusterConfig, in the list
`spec.calicoNetwork.ipPools` of the Installation. After that the list is yours, and k4all keeps it as it is. A second
pool in it stays, and so does another pool that you moved the pods to.

- **A later change of `podNetwork` moves nothing**, with Calico and with Cilium.
- **Calico deletes a pool that you take out of the list**, also with pods in it. These pods lose their network.
- **k4all does not repair a wrong list either.** Change it by hand: `kubectl edit installation default`. The network of a
  pool cannot be changed, so add the right pool first, move the pods to it, and take the wrong one out last.
- **For no pool in the list set `ipPools: []`.** When the field is missing, k4all writes its own pool.
- **When the Installation was deleted and k4all makes it again,** the list has only k4all's pool. Write yours again, or
  Calico deletes the others.
- A pool that you make as an `IPPool` object of its own, not in the Installation, works too. Calico's operator leaves it
  alone, unless it has the label `app.kubernetes.io/managed-by: tigera-operator`: take that out when you copy a pool.
- To see the pools: `kubectl get ippools.projectcalico.org`.

**Before the first release after v0.8.2** each apply of Calico wrote the list with k4all's pool only, for example after a
change of a feature, and the other pools were deleted. There set `calico` to `Unmanaged` in the ReleaseManifest before
you add a pool, and to `Managed` again only after the update.

### How long a new version of Calico takes

The tigera operator replaces `calico-node` on one node after the other, and the component `calico` is `Installed` when
the last one runs the new version. A node takes 10 seconds to a minute. The component is `Failed` after 30 minutes, and
after one minute more for each node over 20, 45 minutes at most; it is `Installed` by itself when the rollout ends.

`k4all-upgrade` waits 45 minutes for all components of a cluster patch or a hop (`componentsTimeoutMinutes`), and then
stops in HOLD. At a minute for each node that is enough **up to about 40 nodes**, and up to about 20 when the release
has a step for Calico (`upgradePath`), because then every node is replaced twice. On a larger cluster, or with a slow
registry, raise `componentsTimeoutMinutes` on the nodes first.

A node that is down is left out: the component waits for the nodes that are up. But that node is also the one pod that
may be missing, so the others can stop where they are. The message of the component names it. Bring the node back, or
delete its Node when it is gone for good, and the rollout goes on.

### Calico's address of a node

Calico keeps one address for each node, and the pods' traffic between nodes goes there. From v0.8.2 the operator
sets `nodeAddressAutodetectionV4` of the Installation to `kubernetes: NodeInternalIP`: the address is the one
Kubernetes has for the node, whatever interfaces a network adds later. Before, Calico took the address of the newest
interface.

A new Installation has the setting from its first moment. In one that is there the operator sets it once, and only where
no method was set or Calico's default (`firstFound: true`) was. A method of your own stays, also one you set later. If
you remove the method, Calico writes `firstFound: true` back, and the operator leaves it. A Calico that is `Unmanaged`
in the ReleaseManifest never gets the change: set it by hand.

Calico takes one method only. With `firstFound: true` next to another one it starts no `calico-node`, and says `no more
than one node address autodetection method can be specified per-family`. The operator then takes `firstFound` away and
leaves the other: when it starts, and at least every five minutes.

The change restarts `calico-node`, one node after the other. k4all does not show when that is done (#195). To see it:

```sh
kubectl -n calico-system rollout status ds/calico-node
```

If your nodes use another network for the pods' traffic today, and it works, the pods of different nodes can lose each
other while some nodes have the new address and some the old one: until `calico-node` has restarted on every node.

On an older operator, or an `Unmanaged` Calico, set it by hand. Calico allows one method only, so `firstFound` goes in
the same command:

```sh
kubectl patch installation default --type=merge \
  -p '{"spec":{"calicoNetwork":{"nodeAddressAutodetectionV4":{"firstFound":null,"kubernetes":"NodeInternalIP"}}}}'
```

**When Calico has a wrong address and a node is cut off, repair that before an update of k4all.** Up to v0.8.2 the
operator asks CoreDNS for the names of its downloads. When its pod runs on the cut-off node, it cannot download the
new operator, and the update stands still with `lookup github.com: i/o timeout`. Later operators ask the DNS servers
of the node.

**A worker whose address comes from DHCP** needs a reboot when it gets another address. k4all gives the kubelet the
node's address at boot only, so Kubernetes, and Calico with it, keep the old one: the node stays `Ready`, but its pods
do not reach the pods of the other nodes, until you reboot it. A fixed lease in your DHCP server avoids that. It does
not concern a cluster of one node; a control plane must keep its address in any case.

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

### When the dedicated address goes

Without a dedicated address k4all does not need MetalLB on Cilium, so it uninstalls it. That deletes MetalLB's CRDs,
and every object of theirs in the cluster. It also deletes the namespace `metallb-system` with all in it, such as the
Secrets of your BGP peers. From v0.8.2 the operator refuses the uninstall while there is an object of those CRDs that
k4all did not write. (Before, it deleted them all.)

- **What counts:** every IPAddressPool, L2Advertisement, BGPAdvertisement, BGPPeer, BFDProfile and Community, in any
  namespace. k4all's own two do not: the pool `k4all-ingress-pool` and the advertisement `k4all-l2adv` in
  `metallb-system`. When the operator cannot list a kind, it refuses too.
- **MetalLB keeps running**, and your Services keep their addresses. It stays at the version it has: k4all does not
  upgrade it meanwhile. k4all's own pool stays with it, with the old address. It gives that address only to a Service
  that asks for it.
- **What you see:** `metallb` is `Installed`, with a message that starts with `uninstall refused:` and names your
  objects. The ReleaseManifest is not Ready, with the reason `UninstallRefused`. No upgrade and no cluster patch
  waits for that.

There are three ways on. The operator looks again soon, within a minute, and the refusal goes by itself:

- **Set the dedicated address again.** MetalLB is in the release as before, with k4all's own pool.
- **Delete your objects.** MetalLB is then uninstalled.
- **Keep MetalLB without a dedicated address.** It is yours from then on: k4all neither upgrades nor uninstalls it.
  To give the ingress a dedicated address later, set it back to `Managed` first. If you put a MetalLB of your own in
  its place, set `defaultLBServiceIPAM: none` in `componentOverrides.cilium`: without a dedicated address the operator
  sets that value only while the MetalLB that k4all installed is there.

  ```sh
  kubectl patch releasemanifest k4all --type merge -p '{"spec":{"components":{"metallb":{"management":"Unmanaged"}}}}'
  ```

Do the last one also before you go back to an operator older than v0.8.2: while the uninstall is refused, an older one
uninstalls MetalLB at once.

## Secondary networks (`features.ovsCni`)

Turning `spec.features.ovsCni.enabled` on installs Multus and OVS CNI, and applies no other component again, with
Cilium or with Calico. It is the same with every field of the ClusterConfig: an edit applies the components that read
the field, in the order of their dependencies, and the others stay `Installed` as they are.

### After a boot

Multus asks the API server for each new pod, by default at the address of the `kubernetes` Service. That address answers
only once kube-proxy or Cilium runs, and the pods of a node that boots do not wait for that.

- **With one control plane** the operator gives Multus the API server's own endpoint, the one the Cilium agents use: the
  `controlPlaneEndpoint` of `kube-system/kubeadm-config`, or the address of the control plane.
  `KUBERNETES_SERVICE_HOST` on the container `kube-multus` of `ds/kube-multus-ds` shows it.
- **With several control planes** Multus keeps the Service. It reaches every API server, while the address that the
  control planes share answers nobody for 15 to 20 seconds when the node that holds it loses its API server. The first
  pods of a node that boots can fail once then, and the kubelet starts them again.

A control plane is a node with the label `node-role.kubernetes.io/control-plane`, `Ready` or not. When a second one
joins, or the last but one is deleted from the cluster, Multus's pods are replaced once. Multus also keeps the Service
when no node has the label, or when the cluster does not tell the endpoint.

With Cilium, the operator also sets the Helm value `apiRateLimit: endpoint-create=rate-limit:10/s`, which is
`api-rate-limit` in `cilium-config`: the rate at which an agent starts to make the networks of new pods. With Cilium's
own, 0.5 a second, the pods of a node that boots wait for each other, and an agent refuses the ones that would wait more
than 60 seconds (`429 putEndpointIdTooManyRequests`). `componentOverrides.cilium` can set another value. An agent reads
it when it starts, and k4all asks for no restart for it.

### Cilium leaves other CNI configurations alone

Multus works through a CNI configuration of its own, `/etc/cni/net.d/00-multus.conflist`. By default Cilium renames
every configuration in that directory that is not its own to `*.cilium_bak`. The operator gives Cilium the Helm value
`cni.exclusive: false` on every cluster, with `features.ovsCni` or without, which is `cni-exclusive: "false"` in
`cilium-config`. An agent reads it only when it starts. All agents of a cluster installed with operator v0.9.0 or later
have it from the start: there the feature can be turned on at any time, and nothing of Cilium restarts.

On a cluster that comes from an older operator, Cilium is applied once with the value. That changes `cilium-config`
and no pod template, so no agent, no Envoy and no cilium-operator restarts. Each agent takes the value at its next
restart, which an upgrade that restarts the node brings. Without the feature nothing waits for that, and no message
asks for it.

**The feature turned on before all agents have restarted.** An agent from before still renames Multus's file a moment
after Multus wrote it. On its node a pod that asks for a secondary network runs with its first interface only, without
the annotation `k8s.v1.cni.cncf.io/network-status`. The message of the `cilium` component then names these nodes, and
gives the command that restarts cilium-operator and the agents. It is the quick way; restarting the nodes does it too:

```sh
kubectl -n kube-system delete pods -l io.cilium/app=operator --timeout=2m && \
  kubectl -n kube-system wait --for=condition=Available deploy/cilium-operator --timeout=5m && \
  kubectl -n kube-system rollout restart ds/cilium && \
  kubectl -n kube-system rollout status ds/cilium --timeout=30m
```

- **The operator does not restart the agents for this.** While an agent restarts, pods whose network policies have DNS
  rules (`toFQDNs`) can lose DNS, and new pods on the node wait.
- **The operator restarts Multus.** Multus writes its file once, when its pod starts. On each node where the agent
  restarted after Multus, the operator deletes Multus's pod, and the new one writes the file. Running pods and VMs
  notice nothing. It does this once for each change of the value: the annotation
  `k4all.magesgate.com/multus-after-agents` of `cilium-config` says for which one it is done. A Multus that k4all did
  not apply is left alone.
- **Pods and VMs that asked for a secondary network before that must be made again.** For a VM that means a stop and a
  start.

The command is the same on a cluster of one node and on one of several:

- **cilium-operator's pods are deleted, and the command goes on once one of them is available.** The agents need one
  cilium-operator that runs the new configuration: it registers the CRDs they wait for. The wait is a floor, not a
  proof: it can be met before the new pod is ready. An agent waits five minutes for its CRDs, and cilium-operator
  registers them in seconds. A rollout of its Deployment cannot end on one node: the chart runs two replicas and keeps
  them on different nodes, so the new pods find no place next to the old one.
- **Every step that waits has a timeout.** A step that times out ends the command with an error, and the steps after
  it have not run. The whole command is safe to run again: cilium-operator and the agents restart once more.
- **The agents get 30 minutes.** On a cluster where their restart takes longer, the last step times out while the
  agents go on restarting. Do not start again from the top then: wait for them
  (`kubectl -n kube-system rollout status ds/cilium`).

### Another CNI installed by hand

The container runtime uses the first configuration in `/etc/cni/net.d`, by name, and Cilium's is `05-cilium.conflist`.
As Cilium does not rename other files, one that sorts before it (`00-...`, `01-...`) is used for every new pod on the
node. k4all does not look for such files. Whoever installed another CNI or a CNI plugin by hand has to know:

- **Remove what is left of a CNI that is no longer used**, on every node, before the node or its agent restarts:
  `ls /etc/cni/net.d`. A file whose name sorts after `05-cilium.conflist` is not used, and does no harm.
- **A file that an older agent renamed stays renamed** (`*.cilium_bak`), and is not used. A program that writes its file
  again, at its own start or at the node's, is used from then on, if its file comes first.
- **A plugin that is meant to work with Cilium**, such as a Multus of your own, needs exactly this, and no setting.
- **To give Cilium the directory for itself**, set the value back. Your own value always wins over k4all's. Do not do it
  with `features.ovsCni`: no pod gets a secondary network then. The agents take it when they restart, and the message
  of the `cilium` component asks for that.

  ```yaml
  spec:
    componentOverrides:
      cilium:
        values:
          cni:
            exclusive: true
  ```

### Turned off

Multus's pod writes `/etc/cni/net.d/00-multus.conflist` on its node, first in the directory, and a token for the API
server beside it. Every pod start on the node goes through Multus then, also of a pod that asks for no secondary
network, and the token is refused as soon as Multus's pod is deleted. A node with that file and without Multus starts
no new pod, while its running pods go on and it is `Ready`. So with `features.ovsCni.enabled: false` the operator takes
the file off every node first, and removes Multus after that.

**What holds the removal.** While one of these is there, Multus and OVS CNI stay `Installed` and are upgraded with the
release, and the ClusterConfig has the condition `SecondaryNetworks`, `False` with reason `Refused`, which names it.
The operator looks again every minute, and starts by itself when nothing holds any more. The field set back to `true`
clears the condition.

| Holds | Why |
|---|---|
| A pod that has not ended, with an annotation `k8s.v1.cni.cncf.io/networks` or `v1.multus-cni.io/default-network`, or with a resource of OVS CNI | made again, it would not have that network |
| A VirtualMachine with a Multus network, running or not | the same |
| A NetworkAttachmentDefinition that k4all did not make | the removal deletes the kind with every object. Save it and delete it |
| A node that is not `Ready` | its files cannot be reached, and it would come back with Multus's file and without Multus. Start it, or delete the Node when the machine does not come back |

**What does not hold it.** The NetworkAttachmentDefinitions that k4all makes for a ClusterNetwork with
`workloadAccess`, when no pod or VM uses them. They go with Multus; the ClusterNetwork is `Failed` then, with "workload
access waits for the NetworkAttachmentDefinition API", its bridge and addresses work on, and with the feature on again
k4all makes them again. A Deployment or a CronJob that asks for a network and has no pod at that moment is not seen:
its next pod starts without that network.

**The order.** The condition has the reason `Removing` and names the nodes that are not done, and why; the component
in the ReleaseManifest (`ovs-cni`, then `multus-cni`) is `Uninstalling` with the same message.

1. On the first node, with Multus running, a pod of the operator deletes `00-multus.conflist`. It deletes nothing
   when the file is not Multus's, or when the configuration that comes next in the directory is not the one of Calico
   or Cilium. Then an ordinary pod starts on the node, to see that it gets a network without Multus.
2. The same on all the other nodes. A node that cannot be done keeps Multus on the cluster: nothing is broken, and the
   operator tries that node again every minute.
3. OVS CNI is uninstalled, and Multus's DaemonSet deleted.
4. When Multus's pods are gone, each node is looked at once more, for a Multus that started again in the last moment.
5. The rest is deleted: the ServiceAccount, the roles, the NetworkAttachmentDefinition kind. Both components are
   `Skipped`, and the condition is gone.

It takes about two minutes. The pods of the removal are `k4all-multus-*` in the operator's namespace, and are deleted at
the end. An operator that restarts goes on from them.

**Changed your mind.** The field set to `true` at any point brings Multus back at once: the operator restarts Multus's
pod on each node that was done, and it writes its file again. Until then `multus-cni` says on which nodes a new pod gets
no secondary network. The same happens when something of the table above appears before Multus's DaemonSet is deleted. A
node that goes off after that is looked at when it is back, and the removal is over only then.

**What the CNI does.** Calico's `10-calico.conflist` and Cilium's `05-cilium.conflist` are not touched: they are first
in the directory again, and CRI-O takes them without a restart. That is so with Cilium's `cni.exclusive` off, k4all's
setting, and with an override that turns it on: Cilium has then renamed Multus's file to
`00-multus.conflist.cilium_bak`, and that one is deleted.

**What stays.**

- The bridges, OVS on the host, the ClusterNetworks and their addresses: they do not come from this feature.
- `/opt/cni/bin/multus` and OVS CNI's binaries, and `/etc/cni/net.d/multus.d` with a kubeconfig whose token is not valid
  any more. The runtime ends a pod with the plugin it was started with, so the pods from before need them. Once
  those pods are gone nothing uses them.

**`management: Removed` on `multus-cni`** in the ReleaseManifest goes the same way, with the feature on or off. What
holds it is in the component's message, after "uninstall refused: "; the ClusterConfig has the condition while the nodes
are being done.

What counts as Multus here is the DaemonSet `kube-system/kube-multus-ds` when it is k4all's (the ReleaseManifest says
`multus-cni` is `Installed`, or k4all applied the DaemonSet). A Multus that somebody else installed, or one marked
`Unmanaged`, is left alone. A cluster whose feature is off and that has no such DaemonSet never gets Multus from the
operator.

**Before a rollback to an operator older than v0.9.0** set the field to what the cluster has: `true` while Multus is
installed. An operator before v0.8.0 removes Multus at once and leaves its file on the nodes, and v0.8 refuses.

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

The operator works with the note, not with the field:

- Cilium's `devices` name `ovs-bridge` when the note is `"true"`.
- The policies the nodes have stay, and are looked after, whatever the field says.
- A node that has no policy gets one only when the note is `"true"` **and** the field is on. With the field off,
  a node that joined later, or whose bridge was removed by hand, keeps its address on its NIC.

### An edit that is refused

When the field differs from the note, the ClusterConfig has the condition `MainBridge`, status `False`, reason
`Refused`, and nothing changes on any node. Set the field back to the value the message names.

The field only says what the install started with. On a cluster installed with the bridge, the main bridge cannot
be changed or removed in this version. The Network page of the console does not manage it either: a NetworkBridge
made by hand for it is only shown as `Adopted`. On a cluster installed without the bridge, the field does not add
one.

Setting the field back to `true` is not always without effect: every node that has no policy then gets its bridge
at once, and its address moves onto it. If some nodes must stay without a bridge, leave the field off and keep the
condition, or correct the note.

### An uplink changed by hand

A ClusterNetwork can put an interface of the node on an `Adopted` main bridge. The operator then writes the bridge's
port list, which has to name the uplink. It knows an ethernet interface, a bond of the kernel or of Open vSwitch, and
a VLAN. `status.nodes[].uplink` of the NetworkBridge names them, for an Open vSwitch bond its NICs.

When no port of the main bridge is one of these and up (a veth, a team, a patch port), the message of the
NetworkBridge says that k4all does not know its uplink. Nothing is written on the bridge of that node: the
interfaces that networks have there stay as they are, and a network that needs a new or a changed one is `Failed`
there. A veth next to a NIC counts as the port of a pod, and is left out of the list.

A change by hand that gives the bridge a whole port list, as `nmstatectl apply` does, has to name the ports of the
networks too (`status.interfaceName` of each ClusterNetwork with an interface there). One that it leaves out is gone
from the node, and its ClusterNetwork still says `Ready`: the status tells what the operator had applied, not what the
node has now. It comes back when the operator writes the network of that node again.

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
