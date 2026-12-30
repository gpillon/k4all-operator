# CRDs of a component's chart

Helm creates the CRDs in the `crds/` directory of a chart at the first installation of a release, and leaves them alone
at every upgrade. The operator applies them itself, before each installation and upgrade of a component's chart, so a
cluster has the CRDs of the chart that it runs, whichever version it was installed with.

## What it applies

| Where a component's CRDs come from | Who updates them |
|---|---|
| `crds/` of its Helm chart (Traefik) | the operator, as described here |
| the templates of its Helm chart (cert-manager, TopoLVM, Rook, Argo CD) | Helm, with the chart |
| its own operator, when it starts (Cilium) | that operator |
| its manifests (`gateway-api`, KubeVirt, ...) | the operator, with the component |
| `crds/` of a chart with a Job for them, on with the value `upgradeCRDs` (Velero) | that Job; `crds/` is Helm's |

Each CRD from a `crds/` directory has the annotation `k4all.magesgate.com/crd-of-chart`, the component and the version of
its chart (`traefik/43.3.1`), and the field manager `k4all-operator-chart-crds`. A CRD that has the version of the chart
is not written again.

The order is: the CRDs, until the API server serves them (at most a minute), then the images of the new pods, then the
chart. When a CRD cannot be applied the component is `Failed`, its chart is not touched, and the other components go on.

## What it never does

- It deletes no CRD, also when the component is turned off or a newer chart has fewer.
- It puts no older CRD in the place of a newer one: a chart that goes back leaves the CRDs of the newer chart.
- It takes away no version that objects may still be stored in (`status.storedVersions` of the CRD). The component is
  `Failed`, nothing is applied, and the message says what to do: write every object once more in a version that both CRDs
  have, then take the old version out of `status.storedVersions`.
- It does nothing for a component whose `management` is `Unmanaged`.

## CRDs that somebody else owns

Who wrote `spec.versions` of a CRD, where its schemas are, owns it.

| The CRD in the cluster | What the operator does |
|---|---|
| Helm's, from the first installation, or the operator's | applies the chart's |
| written with `kubectl`, and the chart's has all that it has | applies the chart's |
| written with `kubectl`, with something that the chart's does not have | leaves it alone |
| of another Helm release, of a GitOps tool, of any other program | leaves it alone |
| in the manifests of another component, or from another component's chart | leaves it alone: that component updates it |

The Gateway API's CRDs are an example of the last row: they belong to the component `gateway-api`, in the version that
Cilium needs, also when another chart brings a copy.

The chart is installed or upgraded also when a CRD is left alone. An Event `CRDsLeftAlone` on the ReleaseManifest names
the CRDs and their owners, and so does the component's message until its rollout is over.

To see who wrote a CRD, and to give it to the operator, when nothing else goes on writing it:

```sh
kubectl get crd middlewares.traefik.io --show-managed-fields -o yaml
kubectl patch crd middlewares.traefik.io --type=json \
  -p '[{"op":"replace","path":"/metadata/managedFields","value":[{}]}]'
```

The operator takes it when it applies the component again: at the next version of the chart, or when its settings change.
