package hooks

import (
	"context"
	goerrors "errors"
	"fmt"
	"net"
	"strconv"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// daemonSetKind is the kind of a DaemonSet.
const daemonSetKind = "DaemonSet"

// MultusComponent is Multus in the release (features.ovsCni).
const MultusComponent = "multus-cni"

// What the kubelet tells every pod about the "kubernetes" Service. Multus's
// pod writes the kubeconfig of its CNI plugin from them.
const (
	serviceHostEnv = "KUBERNETES_SERVICE_HOST"
	servicePortEnv = "KUBERNETES_SERVICE_PORT"
)

// MultusHook gives Multus the API server's own endpoint, the one the Cilium
// agents get (ciliumAPIServer), in the place of the "kubernetes" Service, on a
// cluster with one control plane.
//
// Multus's plugin runs on the node for every new pod, asks the API server for
// the pod and gives up after 2.75 seconds. Its configuration stays on the
// node over a reboot, so after a boot CRI-O calls it at once, before
// kube-proxy or Cilium serves the Service's address: most pods of the node can
// fail then, and the kubelet tries again 10 to 16 seconds later
// (gpillon/k4all#377). The API server's endpoint needs neither. With one
// control plane it is the one the kubelet uses itself: a kubelet that has pods
// to start has reached it.
//
// With several control planes the endpoint is the address they share. When the
// node that holds it loses its API server, nobody answers there for 15 to 20
// seconds, and no node could start a pod in that time. The Service has the
// other API servers, so Multus keeps it.
//
// Multus has an option for this too, a file that it waits for
// (readinessindicatorfile). That file would be Cilium's, and after a change
// of the CNI no pod would start until this operator, itself a pod, had taken
// the option away.
//
// It is the part of the hook of multus-cni that the apply needs. The release
// controller joins it with the part that removes Multus from the nodes.
type MultusHook struct {
	BaseHook
	client client.Client
	log    logr.Logger
}

func NewMultusHook(c client.Client, log logr.Logger) *MultusHook {
	return &MultusHook{client: c, log: log}
}

// ClusterInputs implements ClusterInputs: the endpoint, "" for the Service.
// Multus is applied again when it changes, as with a second control plane, and
// once by the first operator that knows it.
func (h *MultusHook) ClusterInputs(ctx context.Context, _ k4allv1alpha1.ComponentSpec, _ k4allv1alpha1.ClusterConfigSpec) (string, error) {
	ep, err := h.endpoint(ctx)
	if ep == nil || err != nil {
		return "", err
	}
	return "api-server=" + net.JoinHostPort(ep.Host, strconv.Itoa(ep.Port)), nil
}

// endpoint is the API server's, nil when Multus keeps the Service: without
// exactly one control plane, and when the cluster does not tell the endpoint.
// An error is a read that failed. It says nothing of the cluster, so nothing
// is applied for it, and a Multus that runs stays as it is.
func (h *MultusHook) endpoint(ctx context.Context) (*apiServerEndpoint, error) {
	one, err := oneControlPlane(ctx, h.client)
	if !one || err != nil {
		return nil, err
	}
	ep, err := ciliumAPIServer(ctx, h.client)
	if goerrors.Is(err, errNoAPIServerEndpoint) || goerrors.Is(err, errNoEndpoint) {
		h.log.V(1).Info("Multus reaches the API server through the kubernetes Service", "reason", err.Error())
		return nil, nil
	}
	return ep, err
}

// oneControlPlane tells whether exactly one Node has kubeadm's label of a
// control plane. Nothing else of the Node counts: one that is not Ready,
// cordoned, drained or upgraded is a control plane still, until its Node is
// deleted, so the answer does not change while a node restarts. A cluster
// without the label is not known to have one.
func oneControlPlane(ctx context.Context, c client.Reader) (bool, error) {
	nodes := &corev1.NodeList{}
	if err := c.List(ctx, nodes, client.HasLabels{ControlPlaneLabel}); err != nil {
		return false, fmt.Errorf("list the control planes: %w", err)
	}
	return len(nodes.Items) == 1, nil
}

// MutatesManifest implements ManifestMutator: Multus's DaemonSet.
func (h *MultusHook) MutatesManifest(obj *unstructured.Unstructured) bool {
	return obj.GetKind() == daemonSetKind && obj.GetName() == multusDaemonSet
}

// MutateManifest implements ManifestMutator: the endpoint goes into the
// environment of the container that writes the kubeconfig. An address that the
// release gives there stays.
func (h *MultusHook) MutateManifest(ctx context.Context, _ k4allv1alpha1.ComponentSpec, _ k4allv1alpha1.ClusterConfigSpec,
	desired, _ *unstructured.Unstructured) error {
	ep, err := h.endpoint(ctx)
	if ep == nil || err != nil {
		return err
	}
	path := []string{"spec", "template", "spec", "containers"}
	containers, _, err := unstructured.NestedSlice(desired.Object, path...)
	if err != nil {
		return fmt.Errorf("read the containers of Multus's DaemonSet: %w", err)
	}
	for _, c := range containers {
		container, ok := c.(map[string]interface{})
		if !ok || container["name"] != multusContainer {
			continue
		}
		env, _, err := unstructured.NestedSlice(container, "env")
		if err != nil {
			return fmt.Errorf("read the environment of Multus's container: %w", err)
		}
		for _, e := range env {
			if v, ok := e.(map[string]interface{}); ok && v["name"] == serviceHostEnv {
				return nil
			}
		}
		container["env"] = append(env,
			map[string]interface{}{"name": serviceHostEnv, "value": ep.Host},
			map[string]interface{}{"name": servicePortEnv, "value": strconv.Itoa(ep.Port)})
	}
	return unstructured.SetNestedSlice(desired.Object, containers, path...)
}
