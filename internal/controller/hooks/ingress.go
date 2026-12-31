package hooks

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sort"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// Settings shared by the ingress controller hooks (ingress-nginx, traefik).
const (
	haTypeKubeVIP           = "kubevip"
	kubeVIPLoadBalancer     = "kube-vip.io/kube-vip-class"
	serviceTypeLoadBalancer = string(corev1.ServiceTypeLoadBalancer)
)

// ControlPlaneLabel marks the control-plane nodes: the k4all Traefik
// DaemonSet runs there (its nodeSelector in the release), so only their own
// ports answer for the ingress controller.
const ControlPlaneLabel = "node-role.kubernetes.io/control-plane"

// errNoIngressNode: no node the ingress controller runs on has an
// InternalIP.
var errNoIngressNode = errors.New("no control-plane node with an InternalIP found")

// ingressNodes is where the ingress controller answers when it has no
// dedicated IP.
type ingressNodes struct {
	// ip is the address it is published on; "" when none.
	ip string
	// name is the node that has ip.
	name string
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
// k4all.magesgate.com/node-type), then by name. The cache lists the nodes in
// no set order and the choice must not follow it: the first node listed may
// be a worker, where nothing answers, and another node at the next reconcile
// (#103). A node being deleted is left out; readiness and cordons are not looked at, so a reboot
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
		_, control := n.Labels[ControlPlaneLabel]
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
			out.ip, out.name = c.ip, c.name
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

// ingressDomainInputs is what a hook's work takes from the cluster when the
// admin chose the ingress domain (ClusterInputs): that domain, whatever the
// ingress IP is, so that the component is applied again when the admin
// changes the domain (hookedConfig leaves it out), and not when the IP moves.
// "" while there is no ingress IP: nothing is published then.
func ingressDomainInputs(ctx context.Context, c client.Reader, config k4allv1alpha1.ClusterConfigSpec) (string, error) {
	ep, err := readIngressEndpoint(ctx, c, config)
	switch {
	case errors.Is(err, errNoIngressNode):
		return "", nil
	case err != nil:
		return "", err
	}
	return "ingress-domain=" + ep.domain(), nil
}

const (
	// traefikController is the controller of Traefik's IngressClass.
	traefikController = "traefik.io/ingress-controller"
	// traefikClassName is the IngressClass the k4all Traefik chart creates.
	traefikClassName = "traefik"
	// nginxClass is k4all's IngressClass before Traefik.
	nginxClass = "nginx"
)

// traefikClass is the IngressClass Traefik serves: one whose controller is
// Traefik's, traefik first, else the first by name; "" when the cluster has
// none. It decides from the cluster, not from the ReleaseManifest: a cluster
// restored from 1.x lists Traefik in its release while the 1.x controller
// still serves, and has no such IngressClass. An Ingress of class traefik
// would be served by nobody there (#65).
func traefikClass(ctx context.Context, c client.Reader) (string, error) {
	classes := &networkingv1.IngressClassList{}
	if err := c.List(ctx, classes); err != nil {
		return "", fmt.Errorf("list IngressClasses: %w", err)
	}
	var names []string
	for _, ic := range classes.Items {
		if ic.Spec.Controller == traefikController && ic.DeletionTimestamp == nil {
			names = append(names, ic.Name)
		}
	}
	if len(names) == 0 {
		return "", nil
	}
	if slices.Contains(names, traefikClassName) {
		return traefikClassName, nil
	}
	sort.Strings(names)
	return names[0], nil
}

// ingressEndpoint is where k4all's ingress controller answers, and how
// routes on it are named (k4all ADR-0013).
type ingressEndpoint struct {
	// ip is the ingress IP.
	ip string
	// chosenDomain is the admin's ingress domain (spec.ingress.domain); ""
	// when they chose none.
	chosenDomain string
	// className is k4all's IngressClass: Traefik's when the cluster has one
	// (onTraefik), else nginx.
	className string
	// onTraefik: the cluster has Traefik's IngressClass, so Traefik's
	// settings apply.
	onTraefik bool
	// elsewhere are the InternalIPs of the nodes the controller does not
	// run on (ingressNodes), when it has no dedicated IP.
	elsewhere []string
}

// errIngressIP wraps why the ingress IP is not known when the controller has
// no dedicated IP: no node to choose (errNoIngressNode), or the nodes could
// not be listed.
var errIngressIP = errors.New("cannot detect the ingress IP")

// domain is the ingress domain: the admin's, else the ingress IP's
// (nipDomain).
func (e ingressEndpoint) domain() string {
	if e.chosenDomain != "" {
		return e.chosenDomain
	}
	return nipDomain(e.ip)
}

// nipDomain is the ingress domain of ip, <ip>.nip.io: nip.io resolves every
// name under it to ip.
func nipDomain(ip string) string {
	return ip + ".nip.io"
}

// ingressDedicatedIP is the ingress controller's dedicated IP, where it
// answers when it has one: Traefik's, once the cluster has Traefik's
// IngressClass (onTraefik). "" without one, and before that class: the
// ClusterConfig has no setting for the address of an ingress-nginx that still
// serves (a cluster restored from 1.x).
func ingressDedicatedIP(config k4allv1alpha1.ClusterConfigSpec, onTraefik bool) string {
	if onTraefik {
		return traefikConfig(config.Ingress).DedicatedIP
	}
	return ""
}

// ingressIPUnknown: err is readIngressEndpoint's for an ingress IP it could
// not find (errIngressIP).
func ingressIPUnknown(err error) bool {
	return errors.Is(err, errIngressIP)
}

// readIngressEndpoint is where k4all's ingress controller answers: Traefik
// once the cluster has Traefik's IngressClass (traefikClass), NGINX before;
// on the controller's dedicated IP, else on the node chooseIngressNode
// picks. The error wraps errIngressIP when the ingress IP is not known, and
// errNoIngressNode too when there is no node to choose.
func readIngressEndpoint(ctx context.Context, c client.Reader, config k4allv1alpha1.ClusterConfigSpec) (ingressEndpoint, error) {
	class, err := traefikClass(ctx, c)
	if err != nil {
		return ingressEndpoint{}, err
	}
	ep := ingressEndpoint{className: class, onTraefik: class != "", chosenDomain: config.Ingress.Domain}
	if !ep.onTraefik {
		ep.className = nginxClass
	}
	if ep.ip = ingressDedicatedIP(config, ep.onTraefik); ep.ip != "" {
		return ep, nil
	}
	nodes, err := readIngressNodes(ctx, c)
	if err != nil {
		return ingressEndpoint{}, fmt.Errorf("%w: %w", errIngressIP, err)
	}
	ep.ip, ep.elsewhere = nodes.ip, nodes.elsewhere
	return ep, nil
}

// ReadIngressStatus is the ClusterConfig's status.ingress (k4all ADR-0013):
// the ingress IP, the ingress domain and k4all's IngressClass, computed as
// the dashboard host is (dashboard.<domain>). Nil when there is no ingress
// IP: no dedicated IP, and no node to choose. That holds with a domain of the
// admin's too: nothing answers under it, and consoles know an absent
// status.ingress.
func ReadIngressStatus(ctx context.Context, c client.Reader, config k4allv1alpha1.ClusterConfigSpec) (*k4allv1alpha1.IngressStatus, error) {
	ep, err := readIngressEndpoint(ctx, c, config)
	switch {
	case errors.Is(err, errNoIngressNode):
		return nil, nil
	case err != nil:
		return nil, err
	}
	return &k4allv1alpha1.IngressStatus{IP: ep.ip, Domain: ep.domain(), ClassName: ep.className}, nil
}
