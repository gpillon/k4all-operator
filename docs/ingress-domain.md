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
  `k4all.magesgate.com/dashboard-host` names. Other rules on that Ingress stay. No other component is applied again.
- CDI's upload proxy moves with it.
- Routes that you or a console made under the old domain stay as they are.
- Certificates do not change: the ingress controller serves the ones it has.

With a domain of yours, a new ingress IP does not move the dashboard. The DNS record is what has to follow it.

## Without an ingress IP

While the operator finds no ingress IP (no dedicated IP, and no control plane with an InternalIP), `status.ingress` is
absent, with a domain of yours too, and the operator publishes nothing. A console then proposes no host, or takes the
domain from the host that the dashboard had last. The domain shows as soon as there is an IP.

## On the node

The timer `fck8s-update-routes` on the bootstrap node keeps two more rules on the dashboard's Ingress, whatever the
domain is: `dashboard.<name of the node>` and `dashboard.<ingress IP>.nip.io`. The login message of the node lists
these two, not the name under your domain.
