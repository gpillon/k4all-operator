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

## Status

| Phase | Meaning | What is in the cluster |
|---|---|---|
| `Pending` | The code is not there yet. The message says what the request waits for | no token |
| `Ready` | The join is open until `expiresAt` | the token, the Secret with the code |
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
