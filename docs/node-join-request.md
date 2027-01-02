# NodeJoinRequest: open the cluster for one new node

A `NodeJoinRequest` lets one machine join the cluster, for a limited time. The operator makes a bootstrap token and a
code, waits for the node, and deletes both. It does what `generate_join.sh` does on a control plane, without a login
there.

```yaml
apiVersion: k4all.magesgate.com/v1alpha1
kind: NodeJoinRequest
metadata:
  name: new-worker
spec:
  role: worker     # or control
  ttl: 30m         # the default; 5m to 24h, for a control plane at most 2h
```

The spec cannot change. For another role or another time, delete the request and make a new one.

`spec.form` says how the new node gets the join: `command` (the default) gives a code to type, `profile` makes a
[volume for the ISO](#a-node-that-is-installed-and-joined-with-nothing-typed), and `machine` installs a
[machine that waits in Cloister](#a-machine-that-waits-in-cloister).

## Join a node

The code is in one Secret, under the key `code`. `status.secretRef` names the Secret while the phase is `Ready`:

```bash
kubectl get nodejoinrequest new-worker
kubectl -n k4all-operator-system get secret NAME -o jsonpath='{.data.code}' | base64 -d
```

It is the code that `generate_join.sh` prints: the `kubeadm join` command in base64. On the new node, up to k4all v2.8.2
it is the argument of the script, and from v2.8.3 the script also asks for it, which keeps it out of the journal:

```bash
sudo /var/opt/k4all/bin/join_cluster.sh 'CODE'    # every release
sudo /var/opt/k4all/bin/join_cluster.sh           # from v2.8.3: paste the code when it asks
```

**Whoever has the code can put a machine into the cluster while the join is open.** The code of a control plane also opens
the certificates of the cluster: whoever has it can take the cluster over, for good.

## A node that is installed and joined with nothing typed

With `form: profile` the request also has the answers of k4all's installer, and the operator makes a **join volume** of
them: the ISO of k4all, with that volume beside it, installs the machine and joins it. This needs an ISO of k4all v2.8.6
or later.

```yaml
spec:
  role: worker
  ttl: 1h                      # installation and first boot must fit
  form: profile
  profile:
    name: worker-7             # optional
    disk: /dev/disk/by-id/ata-EXAMPLE_1234      # all of it is ERASED
    network:                   # optional: DHCP without it, or without an address
      interface: 52:54:00:12:34:56              # optional: a name or a MAC address
      address: 192.0.2.20/24
      gateway: 192.0.2.1
      dns: [192.0.2.1]
    user:                      # the login core: SSH keys, a password hash, or both
      sshKeys: ["ssh-ed25519 AAAA... admin@example"]
```

| Key of the Secret | What |
|---|---|
| `k4allnode.iso` | The volume: an ISO 9660 image of 64 KiB with the label `K4ALLNODE`. The same bytes work on a USB stick (`dd`), and in a virtual machine as a second CD drive or a second disk |
| `node.json` | The one file in it, for a stick that already has a filesystem with that label |
| `code` | The code, as with the form `command` |

```bash
kubectl -n k4all-operator-system get secret NAME -o jsonpath='{.data.k4allnode\.iso}' | base64 -d > k4allnode.iso
```

The message of the request names the release of the ISO to take: the one that the nodes run. While the nodes run more than
one release, the request is `Pending`, and the message names the nodes of each. A node that is not Ready counts only while
an upgrade is under way, so a dead node on an older release does not stop the machine that takes its place.

The request is `Failed` before a token exists when:

- the profile cannot work, for example with a gateway outside of the network;
- the profile has the name of a node that is Ready: kubeadm refuses it, after the disk was erased;
- the nodes run a release before v2.8.6: its installer does not know the join volume, and an unattended ISO of it erases
  the first disk that it finds.

Whether the disk is there, only the machine knows: its installer stops when it is not, and writes nothing.

The format of `node.json` belongs to k4all:
[docs/join-volume.md](https://github.com/gpillon/k4all/blob/main/docs/join-volume.md) has all fields, how to use the volume
and what is erased. The profile stands in the request, which every cluster admin can read: an SSH key is better there than
a password hash.

## A machine that waits in Cloister

With `form: machine` a machine that started from a boot media of Cloister, and waits there, is installed with k4all and
becomes a worker or a control plane of the cluster that Cloister runs on. Nobody types anything on it. This needs Cloister's boot server, a
Cloister that has the kind `NodeApproval`, and nodes with the OS image of k4all v2.8.6 or later.

**The disk that the request names is erased**, all of it. One thing stays, as with every k4all installer: a volume group
`vg_data` of an earlier k4all on that disk. No other disk is touched.

**The machine needs a direct way to the registry of the OS image.** It gets no proxy, also when the ClusterConfig has one in
`spec.proxy`: that one is for the downloads of the operator. The image of k4all is at `ghcr.io`, which sends the machine to
`pkg-containers.githubusercontent.com` for the layers, both on port 443. The installer asks the registry before it writes to the
disk, and stops when it gets no answer. It does not ask the second host: when a firewall lets through only the first, the
installation fails after the disk was erased.

```yaml
apiVersion: k4all.magesgate.com/v1alpha1
kind: NodeJoinRequest
metadata:
  name: worker-7
spec:
  role: worker                 # or control, see "A control plane from a waiting machine"
  ttl: 3h                      # at least 2h, for a control plane exactly 2h; see below
  form: machine
  machine:
    host: HOST                 # the name of the Host in cloister-system
    start: START               # its status.start
    disk:                      # one of its status.inventory.disks, copied as it is there
      path: /dev/disk/by-id/ata-EXAMPLE_1234     # its byID, or one of its aliases; see below for two equal disks
      serial: EXAMPLE1234      # left out only when the inventory has none
      size: "500107862016"
    name: worker-7             # optional
    network:                   # optional: DHCP without it, or without an address
      interface: eno1          # optional: a name or a MAC address
      address: 192.0.2.20/24
      gateway: 192.0.2.1
      dns: [192.0.2.1]
    user:                      # the login core: SSH keys, a password hash, or both
      sshKeys: ["ssh-ed25519 AAAA... admin@example"]
```

```bash
kubectl -n cloister-system get hosts
kubectl -n cloister-system get host HOST -o json | jq '.status | {start, startedFrom, disks: .inventory.disks, nics: .inventory.nics}'
kubectl get nodejoinrequest worker-7 -w -o wide
```

`start` names one start of the machine, the one that you looked at. When the machine starts again, its disks can be
others, so the request does not count any more.

**Start the machine from a boot media that you made, downloaded and wrote yourself.** The live system on it gets the join data
of this cluster, and whoever had the media in their hands can read them. Cloister refuses a media that was changed since it
was made, one with SSH keys, and one with other kernel arguments than `console=`. A machine that started over the network, or
through its baseboard controller (`startedFrom` of the Host), is refused too: nobody can tell whether somebody on the way
changed what it runs. In a network that you trust, `machine.allowNetworkStart: true` accepts it for a worker, and never for a
control plane.

When two disks of the machine have the same serial number and size, as two namespaces of one NVMe drive, only a `path` under
`/dev/disk/by-path` counts: any other name can lead to the wrong one of the two after the next start.

A fixed address without an `interface` is for the card through which the
machine reached Cloister.

**The time runs from the moment the request is made**, and its last hour and a half is kept for the installation. With
`ttl: 3h` the machine has one hour and a half to begin, and the node three hours to join. After the time to begin nothing
begins, so no disk is erased for a join that ends too early.

### What happens

1. The operator checks the request. When something is wrong the request is `Failed` with the reason, and nothing was made
   or erased.
2. It makes a token, a `NodeApproval` for Cloister, and the kickstart in a Secret beside it. The phase is `Ready`. The
   kickstart has the join data, the OS image of the cluster by its digest, and the one disk.
3. Cloister keeps the machine for this request and gives it the kickstart, once. The operator deletes the Secret then.
   `status.machine` has the phase of Cloister, what the installer says, its progress, and `fetchedAt`: until that time nothing
   was erased. It also has `beginBefore`, the last moment to begin, and the serial number, maker and model of the machine,
   which stay there when the Host is gone.
4. The installer looks whether it reaches the registry of the OS image, and tries for a minute. Then it asks Cloister once more,
   and writes to the disk only after a yes. It stops, with nothing written, when the registry does not answer, when the disk is not
   there or has another size or serial number, and when another disk has a `vg_data` of an earlier k4all.
5. The machine starts from its disk and joins by itself. The phase is `Joined`, and `nodeReady` is true when the node is
   Ready. Cloister is told, and shows the machine as `Joined`.

**The node of the request is the one that used its token**, which is in that kickstart alone. A node that uses the token
under another name than `spec.machine.name`, or before the machine had the kickstart, makes the request `Failed`: somebody
else had the join data, and the message says what to do.

To take a request back, delete it. Nothing begins after that. A machine that has its data already goes on to the end of the
installation, but it cannot join: switch it off to stop it. In the first minutes, while Cloister says that the machine
*starts* the installer, its disk is still as it was: delete the **Host** (`kubectl -n cloister-system delete host HOST`), and
the installer stops before it writes.

A request that is deleted when its node has joined and is not Ready yet stays until the node is Ready, for a quarter of an hour
at most: Cloister learns from it that the machine is a node. When the node takes longer, Cloister shows the machine as installed,
without a node.

### A control plane from a waiting machine

`role: control` with `ttl: 2h`. The machine has half an hour to begin. A control plane gets the certificates of the cluster, so
more has to be right than for a worker, and the operator looks at it before anything is erased:

| What | When it is not so |
|---|---|
| The API has an address that the control planes share | `Failed` at once |
| The machine started from a boot media that somebody downloaded (`startedFrom: Media`) | `Failed` at once, also with `allowNetworkStart: true` |
| No other request for a control plane is open, of any form | `Pending` until it ends |
| No upgrade of the cluster is under way or paused, and no node takes new settings | `Pending` until it is over |
| Each control plane has its member of etcd, and each member is Ready. An etcd outside the cluster is not looked at | `Pending` until it is so |
| etcd has no member besides these: none is [left of a node that is gone](#a-member-that-is-left-in-etcd) | `Pending` until it is so |

`Pending` ends as `Expired` when the machine could not begin any more. The operator looks whether a node is in its hop or its
step, whether the members are Ready, and at the uploaded certificates, until the machine has its kickstart. When one of them is not right any more, it takes the approval back and the
request is `Failed`, with nothing erased.

The number of control planes is not checked. Have one or three: with two, the API stops when one of them is away.

**The key of the certificates** is made when all of this is right, and the certificates are uploaded for it as for every
[control plane](#a-control-plane). It is in a Secret of the operator's namespace and in the kickstart, and in no status, event, log or
approval. The Secret with the kickstart goes when the machine has it. The key and the uploaded certificates go when the node joins,
and when the request ends or is deleted. An operator that was away then does it when it starts.

### When the node goes

The Host of the machine stays in Cloister as long as the node is in the cluster, so that nobody takes the machine for a free
one. Administrators of Cloister cannot delete it. When you delete the Node for good, the operator deletes the Host an hour
later: a Node that comes back within that hour keeps it. After that the machine is as any other: started from a boot media it
waits for a new decision, and until then nothing erases it. The request that made the node can stay in the list.

**Within that hour the machine still counts as installed.** Started from its boot media, it is sent on to its disk, and the node
comes back, without the role `worker`. To use the machine again at once, delete its Host as an administrator of the cluster,
before you start it:

```bash
kubectl -n cloister-system delete host NAME
```

The same is to do when a machine was installed and no node ever joined.

### When it does not go on

| `status.message` says | What to do |
|---|---|
| The cluster has no Cloister, or one that is too old | Turn on its boot server, or update it |
| Cloister has no such machine; it started again; it did not say its start | Look at the list of machines, start the machine from its boot media if needed, and make a new request |
| The machine belongs to, or is approved for, a hosted cluster; it is taken already; another request is for it | A machine has one destination. Take the other approval back, or delete the other request |
| No such disk, another serial number, another size | Copy the disk from the Host again |
| Another disk of the machine has the same serial number and size | Take the name under `/dev/disk/by-path` that the message has |
| The machine started over the network, or through its baseboard controller | Start it from a boot media that you downloaded, or allow a start from the network: `machine.allowNetworkStart` |
| A control plane is taken only when it started from a boot media that you downloaded | Start the machine from one. There is no setting that allows another start |
| Waits for another request to end; one control plane joins at a time; no control plane joins during an upgrade, or while a node takes new settings; a member of etcd is not Ready (`Pending`) | It goes on by itself. A node that is gone for good has to leave etcd, and its Node has to be deleted |
| etcd still has a member, and no control plane has that name; etcd does not tell its members (`Pending`) | See [A member that is left in etcd](#a-member-that-is-left-in-etcd) |
| The cluster cannot take the machine as a control plane any more | The message has the reason. Make a new request when it is over |
| No such network card; a gateway, address or name that cannot work | Correct it in a new request |
| The release has not published the files of its installer, or none for the architecture | Upgrade the nodes to k4all v2.8.6 or later, or install the machine from an ISO |
| The operator cannot read which files the installer has (`Pending`) | It tries every minute until the machine could not begin any more. It reaches GitHub through `spec.proxy` of the ClusterConfig, or without one through `HTTPS_PROXY` of its own Deployment, and with the CA certificates of that Deployment |
| The nodes run more than one release (`Pending`) | It waits until the upgrade is over |
| Cloister does not answer | `kubectl -n cloister-system get pods` |
| Cloister does not give the machine yet | The message has Cloister's reason. Cloister looks again until the time to begin is over |
| The installation failed: this machine cannot reach the registry | Nothing was erased. The message has the answer that the machine got. Give it a [direct way to the registry](#a-machine-that-waits-in-cloister), or correct its gateway or DNS server, start it from its boot media again, and make a new request |
| The installation failed, for another reason | The message has the reason of the installer. The disk can be partly written, and the join data are not valid any more. Start the machine from its boot media, and make a new request |
| The disk was written, and no node has asked to join | The machine does not start from its disk, or cannot reach the API server. Its login prompt says why, and so do `k4all-upgrade status` and `journalctl -u k4all-join` |

The `NodeApproval` of a machine that got its data stays as a record, and goes with the request.

## Status

| Phase | Meaning | What is in the cluster |
|---|---|---|
| `Pending` | The code is not there yet. The message says what the request waits for | no token |
| `Ready` | The join is open until `expiresAt` | the token, and the Secret with the code and the volume; for a machine the `NodeApproval`, and the kickstart until the machine has it; for a control plane also the uploaded certificates and their key |
| `Joined` | The node `nodeName` used the code. `nodeReady` is true once its Node has been Ready, and for a control plane once its etcd and its API server are there | nothing |
| `Expired` | No node used the code in time, or somebody deleted the token | nothing |
| `Failed` | The message says why, and what to do | nothing |

`message` is written for an admin. `tokenID` is the public half of the token. The status, the events and the log have
neither the token nor the code.

A closed request stays as a record and can be deleted at any time. An open one closes when it is deleted.

A request that Velero brings back from a backup is `Failed` and opens nothing: Velero restores it without its status, and
the operator knows it by Velero's label `velero.io/restore-name`. Another backup tool that leaves out the status has no
such mark, and each request it brings back opens the cluster for its `ttl`: delete closed requests, or leave the kind out
of such a backup.

## When the operator closes a join

It looks at the certificates that new nodes ask for (CertificateSigningRequests). The one that a machine asks for with a
request's token has the token's ID as its author and the name of the node in it.

- **The certificate was issued and the Node is there:** `Joined`. A worker gets the label
  `node-role.kubernetes.io/worker`. The operator waits for the Node because the kubelet reads its certificate with the
  token.
- **A Node of that name was there before,** such as the one of a machine that was installed again: `Joined`, two minutes after
  the certificate. kubeadm itself refuses a name whose Node is Ready.
- **The certificate was issued and no Node appears in two minutes:** `Failed`. If the Node appears later, `Joined`.
- **Machines with different names used the code:** `Failed`, with the names in `nodeName` and `otherNodeNames`, also when
  the join was closed already. The Nodes stay in the cluster: an admin decides which of them belongs there.
- **The time is over:** `Expired`. The API server refuses the token then, also when the operator is not running.

The API server remembers a token that it accepted for ten seconds, so a used token can still be accepted that long after it
was deleted. A machine that joins with it in that time is found like any other: the request becomes `Failed`.

Two machines that use the code under the same name look like one. The operator does not see a machine that joined while
it was away for more than an hour: Kubernetes deletes the certificate requests by then, and the join stays open until its
time is over.

## A control plane

- The cluster needs an API address that its control planes share: kube-vip, or a load balancer (kubeadm's
  `controlPlaneEndpoint`). Without one the request is `Failed` at once, and nothing was made.
- One request for a control plane is open at a time, whatever its form. The next one stays `Pending` until it ends and its
  node is a control plane, which comes some seconds after its Node. A join that stopped halfway holds the next one for 15
  minutes, or until its Node is deleted.
- A request also stays `Pending` while an upgrade of the cluster is under way or paused, and while a member of etcd is not
  Ready or a control plane has none: etcd takes a new member only when all of its members are there. An etcd outside the
  cluster is not looked at. The message has the reason, and the request goes on by itself. A node that is gone for good
  has to leave etcd, and its Node has to be deleted. With the forms `command` and `profile` the time of the request begins
  when the code is there, and a join that is open stays open whatever happens then.
- An upgrade and the rollout of node settings wait in turn: see
  [An upgrade while a control plane joins](#an-upgrade-while-a-control-plane-joins).
- The new node needs the certificates of the cluster. The operator makes a key for this request, and a pod on the first
  Ready control plane runs `kubeadm init phase upload-certs` with it. The label `node-role.kubernetes.io/control-plane` tells a
  control plane, and nothing else does: without a Ready node that has it, the request waits. This takes the place of an upload by
  `generate_join.sh control`, whose code then no longer works. The pod gets the key as a file from the Secret of the
  code.
- A machine that waits in Cloister has [more conditions](#a-control-plane-from-a-waiting-machine), and is looked at until it
  has its kickstart.
- The uploaded certificates (`kube-system/kubeadm-certs`) are deleted when the join is closed. The operator deletes only
  an upload that the request's key opens. The key is in the Secret of the code: when somebody deletes that Secret by hand, the
  uploaded certificates stay until kubeadm's own end, two hours after the upload.

### A member that is left in etcd

When a control plane dies and only its Node is deleted, etcd keeps its member, and refuses a new one. Nothing in the API shows that,
so the pod that uploads the certificates asks etcd on its control plane for the members first. When one of them has not the name of a
control plane, or never started, nothing is uploaded, and the request stays `Pending` and looks again every minute. The message names
the member, and has the command that takes it out:

```bash
kubectl -n kube-system exec etcd-<control-plane> -- etcdctl \
  --cacert /etc/kubernetes/pki/etcd/ca.crt --cert /etc/kubernetes/pki/etcd/peer.crt \
  --key /etc/kubernetes/pki/etcd/peer.key member remove <member-id>
```

Do that only when the machine is gone for good. One that still runs, and whose Node was deleted by mistake, gets its Node back when
its kubelet starts again (`systemctl restart kubelet`). A control plane without the label `node-role.kubernetes.io/control-plane`
counts as none: give it the label back. When etcd does not tell its members, the request waits too. `generate_join.sh control` on a
control plane makes a code without this look.

### An upgrade while a control plane joins

etcd takes the new member some minutes after the machine began, and the join stops halfway when another control plane restarts in that
moment. So no node starts its hop, no cluster patch starts and no node starts to take new settings:

- from the moment that a request for a control plane makes its key until it ends, at most until `expiresAt` and two minutes. A code
  or a file that nobody has used yet counts too, because it can be used at any time;
- then until the new node is a control plane, at most 15 minutes.

What waits says so, with the name of the request and the latest time: the ClusterUpgrade in `status.message`, the node settings in the
condition `NodeSettingsRollout` with the reason `ControlPlaneJoining`. A request that is `Pending` for another reason, is over or is
deleted holds nothing, and neither does one for a worker. To let the upgrade go first, delete the request: a machine that began
already is then erased and does not join.

Of an upgrade and a request that begin at the same time one goes first, and the other waits. A node that is in its hop finishes it.
`k4all-upgrade` started by hand on a node does not know of a request: one that has not begun waits for that node, or is `Failed` with
nothing erased, but a machine that is being installed can find a control plane away. Do not start it by hand while a request for a
control plane is open.

## Who may do it

A request opens the cluster, so only cluster admins have rights on this kind. The operator ships no role for it, and
none is added to the roles `edit` and `admin`. A user who may only create requests gets nothing from it: to read the code,
one needs the right to read Secrets in the namespace of the operator. Whoever has that right gets every code while its
join is open.

For a machine that waits in Cloister the same right counts: whoever may create a request may erase one of its disks. No role
of Cloister gives that right, and an administrator of Cloister cannot approve a machine for this cluster. The request does not
say who made it: the audit log of the API server does.

## What the operator may do for this

Its role has `get`, `list` and `delete` on the Hosts of Cloister, and `get`, `list`, `create` and `delete` on `nodeapprovals`, with `patch` on their
status. It reads and writes Secrets in three namespaces for a request: `kube-system` (the token), its own (the code) and
`cloister-system` (the kickstart, by the label of the request).

## Before an older operator is installed

Close the open requests first: delete them. An operator without this kind does not take the finalizer
`k4all.magesgate.com/node-join` off. The token ends by itself at its time in any case.
