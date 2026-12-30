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

## Status

| Phase | Meaning | What is in the cluster |
|---|---|---|
| `Pending` | The code is not there yet. The message says what the request waits for | no token |
| `Ready` | The join is open until `expiresAt` | the token, the Secret with the code and the volume |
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
- One request for a control plane is open at a time. The next one stays `Pending` until it ends.
- The new node needs the certificates of the cluster. The operator makes a key for this request, and a pod on the first
  Ready control plane runs `kubeadm init phase upload-certs` with it. This takes the place of an upload by
  `generate_join.sh control`, whose code then no longer works. The pod gets the key as a file from the Secret of the
  code.
- The uploaded certificates (`kube-system/kubeadm-certs`) are deleted when the join is closed. The operator deletes only
  an upload that the request's key opens. The key is in the Secret of the code: when somebody deletes that Secret by hand, the
  uploaded certificates stay until kubeadm's own end, two hours after the upload.

## Who may do it

A request opens the cluster, so only cluster admins have rights on this kind. The operator ships no role for it, and
none is added to the roles `edit` and `admin`. A user who may only create requests gets nothing from it: to read the code,
one needs the right to read Secrets in the namespace of the operator. Whoever has that right gets every code while its
join is open.

## Before an older operator is installed

Close the open requests first: delete them. An operator without this kind does not take the finalizer
`k4all.magesgate.com/node-join` off. The token ends by itself at its time in any case.
