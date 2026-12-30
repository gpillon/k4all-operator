# The ingress domain

k4all and its consoles name their routes `<name>.<ingress domain>`. The dashboard is `dashboard.<ingress domain>`, and
with Virtualization CDI's upload proxy is `cdi-uploadproxy.<ingress domain>`. The operator publishes the domain in the
ClusterConfig, where the consoles read it:

```console
$ kubectl get clusterconfig k4all-cluster-config -o jsonpath='{.status.ingress}'
{"className":"traefik","domain":"192.0.2.10.nip.io","ip":"192.0.2.10"}
```

Without a choice of yours the domain is `<ingress IP>.nip.io`, which resolves everywhere the internet's DNS does.

## Choose the domain

1. Make a wildcard DNS record that points at the ingress IP (`status.ingress.ip`), e.g. `*.apps.example.com`. k4all
   neither makes the record nor checks it.
2. Type the domain alone in the ClusterConfig:

   ```console
   $ kubectl patch clusterconfig k4all-cluster-config --type merge -p '{"spec":{"ingress":{"domain":"apps.example.com"}}}'
   ```

The field takes a DNS name in small letters, of 189 characters at most: no `*.` in front, no IP address, no `https://`,
no port. An empty value is the same as none, and gives `<ingress IP>.nip.io` back.

## What a change does

- `status.ingress.domain` is the new domain. `status.ingress.ip` stays the ingress IP.
- Headlamp is applied again, and its Ingress moves to `dashboard.<new domain>`: the rule that the annotation
  `k4all.magesgate.com/dashboard-host` names. [The other names](#the-other-names-of-the-dashboard) go on answering. No
  other component is applied again.
- CDI's upload proxy moves with it.
- Routes that you or a console made under the old domain stay as they are.
- Certificates do not change: the ingress controller serves the ones it has.

With a domain of yours, a new ingress IP does not move `dashboard.<domain>`. The DNS record is what has to follow it.

## Without an ingress IP

While the operator finds no ingress IP (no dedicated IP, and no control plane with an InternalIP), `status.ingress` is
absent, with a domain of yours too, and the operator publishes nothing. A console then proposes no host, or takes the
domain from the host that the dashboard had last. The domain shows as soon as there is an IP.

## The other names of the dashboard

The operator keeps more names on the dashboard's Ingress, `headlamp/headlamp`, whatever the domain is:

| Name | Where it comes from |
|---|---|
| `dashboard.<ingress IP>.nip.io` | `status.ingress.ip` |
| `dashboard.<API address>.nip.io` | `spec.cluster.ha.apiControlEndpoint`, with kube-vip and Traefik on the control planes' own ports |
| `dashboard.<name of the node>` | the Node object of the bootstrap node, or without it of the first control plane by name. A k4all node has its full hostname as its name |

All names are in one write, so a change of the domain takes none of them away. The operator looks at them at every
reconcile, every five minutes at the latest: a new address moves the `nip.io` names, and a name that somebody deleted
comes back. An Ingress that you delete stays away until Headlamp is applied again.

When the bootstrap node leaves the cluster, the rule with its name stays: its DNS record can point at the ingress IP.
Rules that you add to the Ingress stay too.

The operator does this while Headlamp is installed and `Managed`.

`k4all-login-info`, the login message of a control plane, shows the names that the Ingress has. Nodes up to k4all v2.8.5
have a timer, `fck8s-update-routes`, that adds the names of the node and of its address when they are missing. The
operator leaves what it adds.
