package hooks

import (
	"context"
	"encoding/json"
	"time"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CiliumHook configures Cilium-specific Helm values that depend on ClusterConfig
// (kube-proxy replacement, spec.networking.cni.cilium options) and on the
// cluster (the pod pool Cilium runs).
type CiliumHook struct {
	BaseHook
	client client.Client
	log    logr.Logger
	// reader reads cilium-config past the cache, which may not have an apply's
	// write yet; client when nil.
	reader client.Reader
	// recorder writes the Event of a cilium-config change; none when nil.
	recorder events.EventRecorder
	// before is cilium-config before the apply under way (PreInstall), nil
	// when unknown: what the apply changed, also at the first apply of an
	// operator that never annotated it.
	before *ciliumConfigBefore
	// bridges are the NetworkBridges the apply under way names among the
	// devices; bridgesRead is false until this process has read them for an
	// apply. PostInstall also runs without one: again after a "waiting"
	// message, by an operator that has just started.
	bridges     []string
	bridgesRead bool
	// staying are the NetworkBridges that keep a node at the apply under way
	// (stays): one of them that leaves the devices is still on its nodes,
	// and no agent is restarted for it (changedKeys).
	staying []string
	// now is the clock; time.Now when nil (tests set it).
	now func() time.Time
}

func NewCiliumHook(c client.Client, log logr.Logger) *CiliumHook {
	return &CiliumHook{client: c, log: log}
}

// ciliumValuesRevision changes whenever PreInstall renders other values for
// the same ClusterConfig. 2: socketLB.hostNamespaceOnly with KubeVirt,
// cni.exclusive off with Multus, devices ovs-bridge with
// forceDeviceDetection with the OVS bridge. 3: ipam, the pool the cluster
// runs (the chart default 10.0.0.0/8 before), spec.cluster.podNetwork on a
// new cluster. 4: k8sServiceHost/k8sServicePort with kubeProxyReplacement,
// also next to kube-proxy (gpillon/k4all-operator#91). 5: with MetalLB,
// defaultLBServiceIPAM none (gpillon/k4all#176). 6: cni.exclusive off on
// every cluster (gpillon/k4all-operator#180). 7: apiRateLimit
// (gpillon/k4all#377).
const ciliumValuesRevision = "7"

// ValuesRevision implements ValuesRevisioner.
func (h *CiliumHook) ValuesRevision() string { return ciliumValuesRevision }

// PreInstall renders BuildCiliumValues, the devices of the NetworkBridges
// that carry a node's address (ciliumDevices), defaultLBServiceIPAM while a
// MetalLB no longer wanted is still there (metalLBLeft), the IPAM: the pool
// Cilium runs, or spec.cluster.podNetwork on a new cluster (ReadCiliumIPAM),
// one cilium-operator replica on a cluster of one node (cilium_operator.go),
// and, with kube-proxy replacement or on a cluster without kube-proxy, the
// API server's endpoint (ciliumAPIServerValues).
func (h *CiliumHook) PreInstall(ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec, values map[string]interface{}) (map[string]interface{}, error) {
	ipam, err := ReadCiliumIPAM(ctx, h.client, spec.Namespace, config)
	if err != nil {
		return nil, err
	}
	extra := BuildCiliumValues(config)
	bridges, staying, err := h.readBridges(ctx)
	if err != nil {
		return nil, err
	}
	setCiliumDevices(extra, config, bridges)
	left, err := h.metalLBLeft(ctx, config)
	if err != nil {
		return nil, err
	}
	if left {
		extra[ciliumLBIPAMValue] = ciliumLBIPAMNone
	}
	extra["ipam"] = ipam.helmValues()
	one, err := h.oneOperatorNode(ctx)
	if err != nil {
		return nil, err
	}
	if one {
		extra[ciliumOperatorValues] = map[string]interface{}{"replicas": 1}
	}
	if err := ciliumAPIServerValues(ctx, h.client, h.log, name, config, extra); err != nil {
		return nil, err
	}
	for k, v := range extra {
		values[k] = v
	}
	h.bridges, h.staying, h.bridgesRead = bridges, staying, true
	h.remember(h.ciliumConfig(ctx, spec))
	return values, nil
}

// Cleanup removes cilium-specific node taints after uninstallation.
func (h *CiliumHook) Cleanup(ctx context.Context, name string, config k4allv1alpha1.ClusterConfigSpec) error {
	h.log.Info("cleaning up cilium artifacts")

	nodes := &corev1.NodeList{}
	if err := h.client.List(ctx, nodes); err != nil {
		return err
	}

	for i := range nodes.Items {
		node := &nodes.Items[i]
		var filtered []corev1.Taint
		changed := false
		for _, t := range node.Spec.Taints {
			if t.Key == ciliumAgentNotReadyTaint {
				changed = true
				continue
			}
			filtered = append(filtered, t)
		}
		if changed {
			h.log.Info("removing cilium taint from node", "node", node.Name)
			patch := map[string]interface{}{
				"spec": map[string]interface{}{
					"taints": filtered,
				},
			}
			patchBytes, _ := json.Marshal(patch)
			if err := h.client.Patch(ctx, node, client.RawPatch(types.MergePatchType, patchBytes)); err != nil {
				h.log.Error(err, "failed to remove cilium taint", "node", node.Name)
			}
		}
	}

	return nil
}

// ciliumAgentNotReadyTaint keeps pods off a node until its Cilium agent runs.
const ciliumAgentNotReadyTaint = "node.cilium.io/agent-not-ready"

// ovsBridgeDevice is the bridge created on every node when features.ovsBridge is enabled.
const ovsBridgeDevice = "ovs-bridge"

// The agent makes the networks of new pods (endpoints) at a limited rate. It
// starts at Cilium's 0.5 a second and follows how long the last ten took,
// against the 2 seconds that Cilium expects. After a boot the first ones take
// 4 to 9 seconds each, because the agent compiles its programs for them, so
// the rate falls to one in 3 to 6 seconds while all pods of the node wait. A
// pod that would have to wait more than 60 seconds is refused (429
// putEndpointIdTooManyRequests), and its next try comes later still
// (gpillon/k4all#377). With 10 a second the slow first ones leave about 3.
// How many the agent makes at the same time, which is what bounds its load,
// stays Cilium's.
//
// ciliumRateLimitKey is the value's key in cilium-config.
const (
	ciliumRateLimitValue = "apiRateLimit"
	ciliumRateLimitKey   = "api-rate-limit"
	ciliumEndpointRate   = "endpoint-create=rate-limit:10/s"
)

// BuildCiliumValues computes Helm values for Cilium based on ClusterConfig.
func BuildCiliumValues(config k4allv1alpha1.ClusterConfigSpec) map[string]interface{} {
	cilium := config.Networking.CNI.Cilium
	values := map[string]interface{}{
		ciliumKPRValue: true,
		"externalIPs": map[string]interface{}{
			"enabled": true,
		},
		// Off on every cluster, with Multus or without: an agent reads it
		// at its start only, and one that runs with it on renames the CNI
		// configuration of a Multus that comes later (cilium_multus.go).
		// Off from the start, features.ovsCni needs no restart of the agents.
		"cni": map[string]interface{}{"exclusive": false},
		// The new pods of a node that boots (ciliumEndpointRate).
		ciliumRateLimitValue: ciliumEndpointRate,
	}

	if cilium.L2Announcements {
		values["l2announcements"] = map[string]interface{}{"enabled": true}
	}

	// devices: the OVS bridge that has the node's address must be named
	// (ciliumDevices). On a new node the agent starts on the NIC before
	// the bridge exists, and the NIC, once a port of the bridge, is
	// skipped. PreInstall adds the NetworkBridges that carry a node's
	// address.
	setCiliumDevices(values, config, nil)

	// KubeVirt: a VM on the pod network sends its packets through
	// virt-launcher's NAT, not from a socket in the pod. With the socket load
	// balancer on in pods, Cilium skips the per-packet translation there, so
	// a VM reaches no ClusterIP, the cluster DNS included. This is Cilium's
	// documented setting for KubeVirt (and Kata).
	if config.Features.Virt.Enabled {
		values["socketLB"] = map[string]interface{}{"hostNamespaceOnly": true}
	}

	// The agents read these values at their next start; the operator does
	// not roll them (rollOutCiliumPods): a node still registered with a
	// pod-network InternalIP, or still without the devices above, would
	// crash-loop. k4all-upgrade restarts the agent of each node once the
	// node runs the release that pins this operator, and the network
	// rollout that of a node whose address a bridge is to take
	// (cilium_restart.go).

	// MetalLB, where k4all runs it, serves the LoadBalancer Services without
	// a class, and Cilium only those with its own (cilium_lb_ipam.go).
	// PreInstall sets it too while a MetalLB no longer wanted is still there.
	if engine.MetalLBWanted(config) {
		values[ciliumLBIPAMValue] = ciliumLBIPAMNone
	}

	if cilium.GatewayAPI {
		values["gatewayAPI"] = map[string]interface{}{"enabled": true}
	}

	if cilium.Hubble {
		values["hubble"] = map[string]interface{}{
			"relay": map[string]interface{}{"enabled": true},
			"ui":    map[string]interface{}{"enabled": true},
		}
	}

	return values
}
