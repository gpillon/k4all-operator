package hooks

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// Cilium's devices: the one place where the node network knows the CNI.
//
// Cilium (1.20) skips devices of kind openvswitch in its auto-detection.
// A bridge that has the node's address must be named in `devices`, or an
// agent that starts finds no device and stops ("unable to determine direct
// routing device"). That is the bridge of features.ovsBridge, and every
// NetworkBridge that carries the node's address on some node.
// forceDeviceDetection keeps the auto-detection for every other device: a
// name in the list that a node does not have (yet) is harmless there.
//
// The node interfaces of the ClusterNetworks (storage, migration) are not
// named: they carry plain host traffic, which needs nothing of Cilium's
// datapath. Bridges on NICs of their own, node ports, attachments and
// tests are the same on every CNI.

// ciliumDevices is Cilium's `devices` value and whether the auto-detection
// is forced: ovs-bridge with features.ovsBridge, then additionalDevices,
// in the order they always had, then the NetworkBridges that carry a
// node's address, sorted; no name twice. With neither an OVS bridge nor
// such a NetworkBridge, additionalDevices are the whole list, without
// auto-detection, as before; nil leaves the chart's default.
//
// seeded: the cluster decided about the NetworkBridge of the main interface
// (MainBridgeSeededAnnotation). From then on features.ovsBridge names
// nothing: ovs-bridge is among the devices while its NetworkBridge carries a
// node's address, as any bridge, and leaves them when the admin removes it.
func ciliumDevices(config k4allv1alpha1.ClusterConfigSpec, bridges []string, seeded bool) (devices []string, force bool) {
	add := func(names ...string) {
		for _, name := range names {
			if name != "" && !slices.Contains(devices, name) {
				devices = append(devices, name)
			}
		}
	}
	if config.Features.OVSBridge.Enabled && !seeded {
		add(ovsBridgeDevice)
		force = true
	}
	add(config.Networking.CNI.Cilium.AdditionalDevices...)
	sorted := slices.Clone(bridges)
	sort.Strings(sorted)
	if len(sorted) > 0 {
		add(sorted...)
		force = true
	}
	return devices, force
}

// carryingBridges are the NetworkBridges whose status says they carry the
// node's address on some node. The network reconciler says so as soon as
// it plans the move, and moves the addresses (writes the node's NNCP) only
// once Cilium on the node knows the bridge (CiliumAgents.BridgeWait).
func carryingBridges(bridges []k4allv1alpha1.NetworkBridge) []string {
	var out []string
	for _, b := range bridges {
		for _, n := range b.Status.Nodes {
			if n.CarriesNodeAddress {
				out = append(out, b.Name)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// bridgeDevices reads the NetworkBridges that carry a node's address, and
// whether the cluster decided about the one of the main interface (seeded);
// none, and not seeded, on a cluster that does not serve the kinds.
//
// The bridge of the main interface is among them on a cluster installed with
// it (the seed's mark says true) for as long as its NetworkBridge exists, or
// a node has the policy an older k4all made for it: whatever the object's
// status says of a node. An agent whose devices lost the bridge under the
// node's address does not start again, and a status can be wrong for a
// moment (a node nmstate does not report, a plan that fails). Only the
// removal an admin asked for, once it is over on every node and the object is
// gone, takes the bridge out.
func (h *CiliumHook) bridgeDevices(ctx context.Context) (bridges []string, seeded bool, err error) {
	if h.client == nil {
		return nil, false, nil // a hook without a cluster: nothing to read
	}
	list := &k4allv1alpha1.NetworkBridgeList{}
	if err := h.client.List(ctx, list); err != nil {
		// A client that does not know the kind stands for such a cluster.
		if kindNotServed(err) || runtime.IsNotRegisteredError(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("list NetworkBridges: %w", err)
	}
	configs := &k4allv1alpha1.ClusterConfigList{}
	if err := h.client.List(ctx, configs); err != nil {
		if kindNotServed(err) || runtime.IsNotRegisteredError(err) {
			return carryingBridges(list.Items), false, nil
		}
		return nil, false, fmt.Errorf("list ClusterConfigs: %w", err)
	}
	// The ClusterConfig every reconciler works with: the first by name.
	sort.Slice(configs.Items, func(a, b int) bool { return configs.Items[a].Name < configs.Items[b].Name })
	mark := ""
	if len(configs.Items) > 0 {
		mark, seeded = configs.Items[0].Annotations[k4allv1alpha1.MainBridgeSeededAnnotation]
	}
	bridges = carryingBridges(list.Items)
	if mark != strconv.FormatBool(true) || slices.Contains(bridges, k4allv1alpha1.MainBridgeName) {
		return bridges, seeded, nil
	}
	has := slices.ContainsFunc(list.Items, func(b k4allv1alpha1.NetworkBridge) bool { return b.Name == k4allv1alpha1.MainBridgeName })
	if !has {
		if has, err = h.olderMainBridge(ctx); err != nil {
			return nil, false, err
		}
	}
	if has {
		bridges = append(bridges, k4allv1alpha1.MainBridgeName)
		sort.Strings(bridges)
	}
	return bridges, seeded, nil
}

// nncpListGVK is the list of nmstate's policies.
var nncpListGVK = schema.GroupVersionKind{Group: "nmstate.io", Version: "v1", Kind: "NodeNetworkConfigurationPolicyList"}

// olderMainBridge tells whether a node has the policy an older k4all made
// for the bridge of its main interface: ovs-bridge-<node>, labelled as
// k4all's, and not one of the network rollout's. None on a cluster without
// nmstate.
func (h *CiliumHook) olderMainBridge(ctx context.Context) (bool, error) {
	policies := &unstructured.UnstructuredList{}
	policies.SetGroupVersionKind(nncpListGVK)
	if err := h.client.List(ctx, policies, client.MatchingLabels{"app.kubernetes.io/managed-by": "k4all-operator"}); err != nil {
		if kindNotServed(err) || runtime.IsNotRegisteredError(err) {
			return false, nil
		}
		return false, fmt.Errorf("list NodeNetworkConfigurationPolicies: %w", err)
	}
	for i := range policies.Items {
		p := &policies.Items[i]
		if strings.HasPrefix(p.GetName(), ovsBridgeDevice+"-") && p.GetLabels()[k4allv1alpha1.NetworkManagedByLabel] == "" {
			return true, nil
		}
	}
	return false, nil
}

// setCiliumDevices writes devices and forceDeviceDetection into Cilium's
// values, for the NetworkBridges that carry a node's address.
func setCiliumDevices(values map[string]interface{}, config k4allv1alpha1.ClusterConfigSpec, bridges []string, seeded bool) {
	devices, force := ciliumDevices(config, bridges, seeded)
	delete(values, "devices")
	delete(values, "forceDeviceDetection")
	if len(devices) > 0 {
		values["devices"] = devices
	}
	if force {
		values["forceDeviceDetection"] = true
	}
}

// ClusterInputs implements ClusterInputs: Cilium's values follow the
// NetworkBridges that carry a node's address, so a change there applies
// Cilium again; so does a MetalLB that is no longer wanted, once it is gone
// (metalLBLeft). "" with neither: such a cluster keeps the hash it had.
func (h *CiliumHook) ClusterInputs(ctx context.Context, _ k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) (string, error) {
	bridges, seeded, err := h.bridgeDevices(ctx)
	if err != nil {
		return "", err
	}
	left, err := h.metalLBLeft(ctx, config)
	if err != nil {
		return "", err
	}
	var inputs []string
	if len(bridges) > 0 {
		inputs = append(inputs, "bridge-devices="+strings.Join(bridges, ","))
	}
	// Once seeded, features.ovsBridge no longer names ovs-bridge: where it
	// did, the values change with the seed's mark.
	if seeded && config.Features.OVSBridge.Enabled {
		inputs = append(inputs, "main-bridge-seeded")
	}
	if left {
		inputs = append(inputs, "metallb-left")
	}
	return strings.Join(inputs, ";"), nil
}

// MainBridgeReady tells whether b is the NetworkBridge of the nodes' main
// interface, and Ready: status.features.ovsBridgeReady of the ClusterConfig.
func MainBridgeReady(b *k4allv1alpha1.NetworkBridge) bool {
	return b.Name == k4allv1alpha1.MainBridgeName && b.DeletionTimestamp.IsZero() && b.Status.Phase == k4allv1alpha1.NetworkPhaseReady
}

// CarryingBridgesChange passes the NetworkBridge events that change which
// bridges carry a node's address: Cilium is applied again then, not at
// every status write of a bridge. It also passes the bridge of the main
// interface becoming Ready, or no longer being it: the ClusterConfig's
// status.features.ovsBridgeReady follows it.
var CarryingBridgesChange = predicate.Funcs{
	CreateFunc: func(e event.CreateEvent) bool {
		b, ok := e.Object.(*k4allv1alpha1.NetworkBridge)
		return ok && (len(carryingBridges([]k4allv1alpha1.NetworkBridge{*b})) > 0 || b.Name == k4allv1alpha1.MainBridgeName)
	},
	UpdateFunc: func(e event.UpdateEvent) bool {
		was, ok1 := e.ObjectOld.(*k4allv1alpha1.NetworkBridge)
		is, ok2 := e.ObjectNew.(*k4allv1alpha1.NetworkBridge)
		return ok1 && ok2 && (len(carryingBridges([]k4allv1alpha1.NetworkBridge{*was})) != len(carryingBridges([]k4allv1alpha1.NetworkBridge{*is})) ||
			MainBridgeReady(was) != MainBridgeReady(is))
	},
	DeleteFunc: func(e event.DeleteEvent) bool {
		b, ok := e.Object.(*k4allv1alpha1.NetworkBridge)
		return ok && (len(carryingBridges([]k4allv1alpha1.NetworkBridge{*b})) > 0 || b.Name == k4allv1alpha1.MainBridgeName)
	},
	GenericFunc: func(event.GenericEvent) bool { return false },
}

// ciliumDevicesKey is the key of cilium-config that lists the devices, as
// the chart renders `devices` (joined by spaces).
const ciliumDevicesKey = "devices"

// ciliumForceDetectionKey is the key of cilium-config of
// forceDeviceDetection.
const ciliumForceDetectionKey = "force-device-detection"

// CiliumAgents is what the Cilium agents run with, as far as a bridge that
// takes a node's addresses needs it: the devices cilium-config names, when
// it last changed, and the agent of each node. An agent reads cilium-config
// at its start only: a bridge that takes the node's addresses before its
// node's agent knows it as a device leaves the agent with no device at its
// next restart.
type CiliumAgents struct {
	namespace string
	// managed: k4all manages Cilium here, and restarts the agents when their
	// node's turn comes (cilium_restart.go).
	managed bool
	now     time.Time
	// config is cilium-config; nil when it is not there.
	config  *corev1.ConfigMap
	devices []string
	// recorded: the hash k4all recorded of cilium-config after its last
	// apply ("" when k4all never did: it does not manage Cilium here);
	// current: it is the hash of the data cilium-config has, so changes says
	// when that data came.
	recorded string
	current  bool
	changes  ciliumChanges
	// writtenAt is when anybody last wrote the data of cilium-config, as the
	// API server says; zero when it does not.
	writtenAt time.Time
	// started is when the running agent of each node read cilium-config; a
	// node without one is not in it.
	started map[string]time.Time
	// pods are the agents' pods by node, one that is being deleted only when
	// the node has no other.
	pods map[string]*corev1.Pod
	// daemonSet: the agents' DaemonSet is there; rolling says that it is being
	// rolled out.
	daemonSet bool
	rolling   string
	// restarts are the agents k4all restarted, by node.
	restarts map[string]agentRestart
	// multus: k4all runs Multus on the cluster (WithMultus).
	multus bool
}

// ReadCiliumAgents reads <namespace>/cilium-config and the agents. managed:
// k4all manages Cilium on this cluster.
func ReadCiliumAgents(ctx context.Context, c client.Reader, namespace string, managed bool, now time.Time) (*CiliumAgents, error) {
	if namespace == "" {
		namespace = ciliumNamespace
	}
	a := &CiliumAgents{namespace: namespace, managed: managed, now: now, started: map[string]time.Time{}, pods: map[string]*corev1.Pod{},
		restarts: map[string]agentRestart{}}
	cm := &corev1.ConfigMap{}
	err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ciliumConfigName}, cm)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return nil, fmt.Errorf("read %s/%s: %w", namespace, ciliumConfigName, err)
	default:
		a.config = cm
		a.devices = deviceNames(cm.Data)
		a.recorded = cm.Annotations[ciliumConfigHashAnnotation]
		a.current = a.recorded == configHash(cm.Data)
		a.changes = changesOf(cm)
		a.writtenAt = dataWrittenAt(cm)
		a.restarts = restartsOf(cm)
	}
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, client.InNamespace(namespace), client.MatchingLabels{ciliumAgentLabel: "cilium"}); err != nil {
		return nil, fmt.Errorf("list the Cilium agents: %w", err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		node := pod.Spec.NodeName
		if node == "" {
			continue
		}
		if old := a.pods[node]; old == nil || old.DeletionTimestamp != nil {
			a.pods[node] = pod
		}
		if read := configRead(pod); pod.DeletionTimestamp == nil && !read.IsZero() {
			a.started[node] = read
		}
	}
	return a, a.readDaemonSet(ctx, c)
}

// What the admin of a Cilium that k4all does not manage does before a bridge
// takes the node's addresses, as the console words it (networkCilium.ts of
// the plugin): the messages that ask for it name the same steps. Without the
// second one Cilium takes the named devices for all there are.
const (
	ciliumAddDevice     = "add the bridge to Cilium's `devices`, keeping the ones it has"
	ciliumKeepDetection = "keep the automatic detection of the other devices (the Helm value `forceDeviceDetection: true`, " +
		"in cilium-config `force-device-detection: \"true\"`)"
)

// BridgeWait says whether bridge can take the node's addresses on node, and
// what it waits for. Where k4all manages Cilium, managedWait. Elsewhere it
// can once cilium-config names it among its devices, k4all recorded (while it
// managed Cilium) when its data last changed, and the node's agent started
// after that and is ready. Without k4all's record nothing tells what the
// agents run: the bridge waits, until the admin says that they know it
// (declared, NetworkCiliumDeviceAddedAnnotation). Then too, what can be read
// is checked: cilium-config names the bridge, and the node's agent started
// after its data was last written and is ready. Nothing tells whether the
// agent restarted after the annotation was set, and it need not have.
func (a *CiliumAgents) BridgeWait(bridge, node string, declared bool) CiliumWait {
	switch {
	case a.managed:
		return a.managedWait(bridge, node)
	case declared && (a.recorded == "" || !a.current):
		return waitsForCilium(a.declaredBridgeWaits(bridge, node))
	}
	return waitsForCilium(a.unmanagedBridgeWaits(bridge, node))
}

func (a *CiliumAgents) unmanagedBridgeWaits(bridge, node string) string {
	unmanaged := fmt.Sprintf("k4all does not manage Cilium here: %s, %s, restart cilium-operator, then the agents (`%s`), "+
		"then set the annotation %s=true on the NetworkBridge", ciliumAddDevice, ciliumKeepDetection, CiliumRestartCommand(a.namespace),
		k4allv1alpha1.NetworkCiliumDeviceAddedAnnotation)
	switch {
	case a.config == nil || !slices.Contains(a.devices, bridge):
		return fmt.Sprintf("waits for Cilium: %s/%s does not name the bridge among its devices yet, which it must "+
			"before the bridge takes the node's addresses; %s", a.namespace, ciliumConfigName, unmanaged)
	case a.recorded == "":
		return fmt.Sprintf("waits for Cilium: %s/%s has no %s, so k4all cannot tell whether the agents run a "+
			"configuration that names the bridge (k4all does not manage Cilium here): the bridge does not take the "+
			"node's addresses; %s, restart cilium-operator, then the agents (`%s`), then set the annotation %s=true on the NetworkBridge",
			a.namespace, ciliumConfigName, ciliumConfigHashAnnotation, ciliumKeepDetection, CiliumRestartCommand(a.namespace),
			k4allv1alpha1.NetworkCiliumDeviceAddedAnnotation)
	case !a.current:
		return fmt.Sprintf("waits for Cilium: k4all has not recorded the last change of %s/%s yet; %s", a.namespace, ciliumConfigName, unmanaged)
	}
	if started, runs := a.started[node]; runs && started.Before(a.changes.last()) {
		return fmt.Sprintf("waits for Cilium: the agent on this node started before %s/%s named the bridge among its "+
			"devices, and must restart before the bridge takes the node's addresses: `%s`",
			a.namespace, ciliumConfigName, CiliumRestartCommand(a.namespace))
	}
	return a.agentWaits(node)
}

// agentWaits says that the agent of a node is not ready: one that starts may
// not come back, and would do it on an address that moves. "" when it is, or
// when k4all sees neither the agents nor their DaemonSet (a Cilium installed
// under other names): then only the admin can tell.
func (a *CiliumAgents) agentWaits(node string) string {
	pod := a.pods[node]
	switch {
	case agentReady(pod) || (len(a.pods) == 0 && !a.daemonSet):
		return ""
	case pod == nil:
		return "waits for Cilium: no Cilium agent runs on this node"
	}
	return fmt.Sprintf("waits for Cilium: the agent on this node (pod %s/%s) is not ready; the bridge takes the node's addresses once it is",
		a.namespace, pod.Name)
}

// declaredBridgeWaits says why bridge waits on node although the admin says
// that Cilium knows it: what cilium-config, when there is one, and the
// node's agent say against it. A wrong word here costs the node its network
// at the agent's next start.
func (a *CiliumAgents) declaredBridgeWaits(bridge, node string) string {
	switch {
	case a.config == nil:
		// Cilium keeps its configuration elsewhere: the admin's word stands.
		return a.agentWaits(node)
	case !namesDevice(a.devices, bridge):
		return fmt.Sprintf("waits for Cilium: the annotation %s says that Cilium knows the bridge, and the `devices` of %s/%s "+
			"do not name it: %s, %s, and restart cilium-operator, then the agents (`%s`)", k4allv1alpha1.NetworkCiliumDeviceAddedAnnotation,
			a.namespace, ciliumConfigName, ciliumAddDevice, ciliumKeepDetection, CiliumRestartCommand(a.namespace))
	}
	if started, runs := a.started[node]; runs && started.Before(a.writtenAt) {
		return fmt.Sprintf("waits for Cilium: the agent on this node started before the last change of %s/%s, and must restart "+
			"before the bridge takes the node's addresses: `%s`", a.namespace, ciliumConfigName, CiliumRestartCommand(a.namespace))
	}
	return a.agentWaits(node)
}

// namesDevice tells whether Cilium's devices name an interface: by its name,
// or by a prefix with a + after it.
func namesDevice(devices []string, name string) bool {
	return slices.ContainsFunc(devices, func(d string) bool {
		prefix, wildcard := strings.CutSuffix(d, "+")
		return d == name || (wildcard && strings.HasPrefix(name, prefix))
	})
}

// dataWrittenAt is when the data of a ConfigMap was last written, as its
// managedFields say; zero when they do not.
func dataWrittenAt(cm *corev1.ConfigMap) time.Time {
	var last time.Time
	for _, m := range cm.ManagedFields {
		if m.Time != nil && m.FieldsV1 != nil && strings.Contains(m.FieldsV1.GetRawString(), `"f:data"`) && m.Time.After(last) {
			last = m.Time.Time
		}
	}
	return last
}
