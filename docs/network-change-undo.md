# A network change to confirm, and its undo

A change of a NetworkBridge or a ClusterNetwork that is made with the annotation
`network.k4all.magesgate.com/confirm-timeout` (a duration from `30s` to `30m`) is undone when nobody confirms it in
time. It is confirmed with `network.k4all.magesgate.com/confirmed-generation`, set to the object's
`metadata.generation`. `status.confirmation` says where the change is.

| `state` | What it means | Does an upgrade wait? |
|---|---|---|
| `Waiting` | the change goes to the nodes, or is there and waits to be confirmed before `deadline` | yes |
| `Confirmed` | the change stays | no |
| `Reverting` | the spec is as last confirmed again (a new object is deleted), and the nodes are taken back one at a time; `message` says which are left | yes |
| `Reverted` | every node has the last confirmed configuration again | no |
| `RevertFailed` | a node could not be taken back, and no node is at work | yes, until a person acts |

The node settings wait in the same states.

## When the time runs

The confirm timeout counts from the moment every node has the change. A rollout that stands still with the change on
some of the nodes is left 15 minutes, or the confirm timeout when that is longer, and the change is undone after it. It
stands still when:

- a node failed the change;
- a node waits for Cilium;
- the API server refuses the write of the next node (a policy, a webhook that does not answer, a quota);
- something else changes a node: a CNI switch, an upgrade's hop that has started, a step of the node settings. The undo
  is decided meanwhile, and written once that is over; the message says what it waits for.

A change that is on no node yet waits for an upgrade, and its time does not run.

Which nodes have a change that nobody confirmed is also written on each node's NodeNetworkConfigurationPolicy
(`network.k4all.magesgate.com/unconfirmed`), in the same write as the change. So a restart of the operator, or of the
machine it runs on, at any moment does not leave such a change without its undo.

## `RevertFailed`

nmstate gave up on the configuration of before, its reports leave out the ports of the bridge for 10 minutes, the API
VIP cannot follow the node's address, or the API server refuses the write for 10 minutes. The other nodes are taken
back all the same. `status.confirmation.message`, and the node's entry in `status.nodes`, say:

- which node it is, and why;
- what the node has: the change that nobody confirmed, or the last confirmed configuration, as nmstate last applied it.
  When nmstate has not answered, k4all cannot tell;
- what to do.

An upgrade waits, because a node that has a change nobody confirmed may not be reached any more after a reboot. There are
two ways on:

1. **Repair the node, then change the spec** (another MTU or uplink, not only the description): the nodes are written
   again. nmstate tries a configuration five times and then gives up. It does not try the same one again, not after a
   restart and not when the cause is gone. To have the MTU of before, set another one, wait until the object is `Ready`,
   and set it back. A bridge or a network that is being deleted cannot be changed:
   [remove it from the node](#a-bridge-or-a-network-that-does-not-go), and the object goes.

   A node whose NIC was missing is taken back by itself when the NIC is there again, but only if k4all knew before the
   undo that the NIC was gone: then it did not ask nmstate. If the NIC went away shortly before the undo, nmstate has
   used up its tries. So put the NIC back and wait a few minutes. If the state is still `RevertFailed` then, change the
   spec.
2. **Accept the nodes as they are**, with the generation that the message names:

   ```
   kubectl annotate networkbridge <name> network.k4all.magesgate.com/confirmed-generation=<generation> --overwrite
   ```

   Upgrades and node settings go on. The state stays `RevertFailed`, because the node is still not as the spec says,
   and k4all takes it back when it can.

What the API server refuses, k4all tries again by itself, every minute, one node at a time, once no other node is at
work. The object is `Applying` meanwhile, so an upgrade waits until the write is taken, also when the nodes were
accepted.

`k4all-upgrade` on a control plane waits in the same way, before a node restarts and before a cluster patch, whether its
timer, a ClusterUpgrade or a person started it. It says which network and which node, and goes on once that is repaired
or accepted. So a person who wants the update all the same accepts the nodes first. A worker does not read the networks:
its own timer, or a person who runs `k4all-upgrade` there, does not wait.

The `k4all-upgrade` of k4all v2.8.4 and older does not know `RevertFailed`, and does not wait for it. In the middle of an
update to v2.8.5 that is the tool of the control planes that still have to restart: do not change the network with a
confirm timeout until all of them run v2.8.5.

## A bridge or a network that does not go

A NetworkBridge or a ClusterNetwork that is deleted stays an object until it is off every node. A node is done when
nmstate says that it removed what k4all made there, or when a report of the node from after nmstate's last try does not
list it. A node that is away is waited for until it is back, or its Node object is deleted, when its last report lists the
bridge, or when nmstate had ended there and the report is from before that. While nmstate is still at work on it, and its
report does not list the bridge, it is waited for as long as an apply may take: 10 minutes, 30 after a try that failed.
A node that is there and whose nmstate does not answer is waited for: look at nmstate's handler on it.

nmstate tries a removal five times and then gives up; it puts the bridge back after each try. It cannot remove a bridge
whose NIC has no link and should get an address by DHCP again, for example. The object is `RolledBack` or `Failed` then,
names the node and what it still has, and the nodes after it wait. nmstate does not try again, also not when the cause is
gone: k4all cannot see that in the node's report, where a NIC in a bridge is up with and without a link. Remove the
bridge on the node, as root, with the command that the message has:

```
nmcli connection delete <bridge>-br <bridge>-if <bridge>-port <NIC>-port
```

`unknown connection` for one of them does no harm. The object goes on by itself within a few minutes, with the next node.
The NIC's own connection still names the port that is gone, and keeps the NIC without a network: delete it too (`nmcli
connection show` has its name). Then give the NIC the connection that it should have, or let NetworkManager make one with
DHCP once the NIC has a link, with `nmcli device up <NIC>`; it does not do that by itself.

A bridge that carries the node's addresses cannot be removed this way without cutting the node off: move the addresses to
the NIC first, at the machine's console.
