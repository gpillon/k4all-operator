package hooks

import (
	"context"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/egress"
)

// DownloadSource tells the proxies of the operator's downloads from
// spec.proxy of the ClusterConfig that c has at each request, so a change of
// it needs no restart. A cluster without a ClusterConfig has none.
func DownloadSource(c client.Reader) *egress.Source {
	return egress.NewSource(func(ctx context.Context) (egress.Settings, error) {
		list := &k4allv1alpha1.ClusterConfigList{}
		if err := c.List(ctx, list); err != nil && !meta.IsNoMatchError(err) {
			return egress.Settings{}, fmt.Errorf("list ClusterConfigs: %w", err)
		}
		if len(list.Items) == 0 {
			return egress.Settings{}, nil
		}
		return downloadSettings(ctx, c, list.Items[0].Spec)
	})
}

// downloadSettings are the proxies of config, with the addresses of the
// cluster in noProxy (clusterAddresses). The zero Settings when it has none:
// nothing is read then.
func downloadSettings(
	ctx context.Context, c client.Reader, config k4allv1alpha1.ClusterConfigSpec,
) (egress.Settings, error) {
	if !egress.IsSet(config.Proxy) {
		return egress.Settings{}, nil
	}
	direct, err := clusterAddresses(ctx, c, config)
	if err != nil {
		return egress.Settings{}, err
	}
	return egress.FromClusterConfig(config.Proxy, direct)
}

// DefaultServiceNetwork is the service network of a ClusterConfig without one.
const DefaultServiceNetwork = "10.96.0.0/16"

// A node's subnet is taken to have these prefixes: the real one is only known
// on the host.
const nodeSubnetBits, nodeSubnetBits6 = 24, 64

// clusterAddresses are the networks of the Services, the pods and the nodes,
// and the API server's endpoint: what no proxy outside of the cluster has to
// carry. The networks of the nodes come in the order of their addresses, and
// a node that joins in one of them changes nothing.
func clusterAddresses(ctx context.Context, c client.Reader, config k4allv1alpha1.ClusterConfigSpec) ([]string, error) {
	services := config.Cluster.ServiceNetwork
	if services == "" {
		services = DefaultServiceNetwork
	}
	var addresses []string
	// Dual stack has two networks in one field. One that does not parse is
	// left out: kubeadm and the hooks report it.
	for _, network := range strings.Split(services+","+podNetwork(config), ",") {
		if prefix, err := netip.ParsePrefix(strings.TrimSpace(network)); err == nil {
			addresses = append(addresses, prefix.Masked().String())
		}
	}

	nodes := &corev1.NodeList{}
	if err := c.List(ctx, nodes); err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	var subnets []netip.Prefix
	for _, node := range nodes.Items {
		for _, addr := range node.Status.Addresses {
			ip, err := netip.ParseAddr(addr.Address)
			if addr.Type != corev1.NodeInternalIP || err != nil {
				continue
			}
			bits := nodeSubnetBits
			if ip.Is6() {
				bits = nodeSubnetBits6
			}
			if subnet := netip.PrefixFrom(ip, bits).Masked(); !slices.Contains(subnets, subnet) {
				subnets = append(subnets, subnet)
			}
		}
	}
	slices.SortFunc(subnets, netip.Prefix.Compare)
	for _, subnet := range subnets {
		addresses = append(addresses, subnet.String())
	}

	endpoint, err := controlPlaneEndpoint(ctx, c)
	if err != nil {
		return nil, err
	}
	if endpoint != nil {
		addresses = append(addresses, endpoint.Host)
	}
	return addresses, nil
}
