package hooks

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// Settings shared by the ingress controller hooks (ingress-nginx, traefik).
const (
	haTypeKubeVIP           = "kubevip"
	kubeVIPLoadBalancer     = "kube-vip.io/kube-vip-class"
	serviceTypeLoadBalancer = string(corev1.ServiceTypeLoadBalancer)
)

// controlPlaneLabel marks the control-plane nodes: the k4all Traefik
// DaemonSet runs there (its nodeSelector in the release), so only their own
// ports answer for the ingress controller.
const controlPlaneLabel = "node-role.kubernetes.io/control-plane"

// errNoIngressNode: no node the ingress controller runs on has an
// InternalIP.
var errNoIngressNode = errors.New("no control-plane node with an InternalIP found")

// ingressNodes is where the ingress controller answers when it has no
// dedicated IP.
type ingressNodes struct {
	// ip is the address it is published on; "" when none.
	ip string
	// elsewhere are the InternalIPs of the nodes it does not run on (the
	// workers): nothing answers for it there.
	elsewhere []string
}

// nodeInternalIP is the address the ingress controller is published on when
// it has no dedicated IP (chooseIngressNode); errNoIngressNode when there is
// none.
func nodeInternalIP(ctx context.Context, c client.Reader) (string, error) {
	nodes, err := readIngressNodes(ctx, c)
	return nodes.ip, err
}

// readIngressNodes lists the nodes and chooses (chooseIngressNode).
func readIngressNodes(ctx context.Context, c client.Reader) (ingressNodes, error) {
	list := &corev1.NodeList{}
	if err := c.List(ctx, list); err != nil {
		return ingressNodes{}, fmt.Errorf("list nodes: %w", err)
	}
	nodes := chooseIngressNode(list.Items)
	if nodes.ip == "" {
		return nodes, errNoIngressNode
	}
	return nodes, nil
}

// chooseIngressNode picks the node whose InternalIP the ingress controller
// is published on: a control-plane node, the bootstrap one first (its
// k4all.magesgate.com/node-type, the node update-routes.sh publishes too),
// then by name. The cache lists the nodes in no set order and the choice
// must not follow it: the first node listed may be a worker, where nothing
// answers, and another node at the next reconcile (#103). A node being
// deleted is left out; readiness and cordons are not looked at, so a reboot
// moves nothing. On a cluster with no control-plane label at all (not set
// up by k4all), every node is a candidate, in the same order.
func chooseIngressNode(nodes []corev1.Node) ingressNodes {
	type candidate struct {
		name, ip      string
		control, boot bool
	}
	var all []candidate
	controlPlanes := false
	for i := range nodes {
		n := &nodes[i]
		if n.DeletionTimestamp != nil {
			continue
		}
		_, control := n.Labels[controlPlaneLabel]
		controlPlanes = controlPlanes || control
		if ip := internalIP(n); ip != "" {
			all = append(all, candidate{name: n.Name, ip: ip, control: control,
				boot: n.Annotations[k4allv1alpha1.NodeTypeAnnotation] == "bootstrap"})
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].boot != all[j].boot {
			return all[i].boot
		}
		return all[i].name < all[j].name
	})
	var out ingressNodes
	for _, c := range all {
		switch {
		case controlPlanes && !c.control:
			out.elsewhere = append(out.elsewhere, c.ip)
		case out.ip == "":
			out.ip = c.ip
		}
	}
	return out
}

// internalIP is the node's first valid InternalIP; "" when it has none.
func internalIP(n *corev1.Node) string {
	for _, addr := range n.Status.Addresses {
		if addr.Type == corev1.NodeInternalIP && net.ParseIP(addr.Address) != nil {
			return addr.Address
		}
	}
	return ""
}

// ingressNodeInputs is what a hook's work takes from the nodes when the
// ingress controller has no dedicated IP (ClusterInputs): the address
// chosen, so that the component is applied again when it changes, and once
// after the upgrade from an operator that chose by list order. "" when
// there is none, as the hooks then leave the address out.
func ingressNodeInputs(ctx context.Context, c client.Reader) (string, error) {
	ip, err := nodeInternalIP(ctx, c)
	switch {
	case errors.Is(err, errNoIngressNode):
		return "", nil
	case err != nil:
		return "", err
	}
	return "ingress-node-ip=" + ip, nil
}
