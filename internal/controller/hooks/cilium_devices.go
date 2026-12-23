package hooks

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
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
func ciliumDevices(config k4allv1alpha1.ClusterConfigSpec, bridges []string) (devices []string, force bool) {
	add := func(names ...string) {
		for _, name := range names {
			if name != "" && !slices.Contains(devices, name) {
				devices = append(devices, name)
			}
		}
	}
	if config.Features.OVSBridge.Enabled {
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
// once Cilium on the node knows the bridge (CiliumAgents.BridgeWaits).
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

// bridgeDevices reads the NetworkBridges that carry a node's address;
// none on a cluster that does not serve the kind.
func (h *CiliumHook) bridgeDevices(ctx context.Context) ([]string, error) {
	if h.client == nil {
		return nil, nil // a hook without a cluster: nothing to read
	}
	list := &k4allv1alpha1.NetworkBridgeList{}
	if err := h.client.List(ctx, list); err != nil {
		// A client that does not know the kind stands for such a cluster.
		if kindNotServed(err) || runtime.IsNotRegisteredError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list NetworkBridges: %w", err)
	}
	return carryingBridges(list.Items), nil
}

// setCiliumDevices writes devices and forceDeviceDetection into Cilium's
// values, for the NetworkBridges that carry a node's address.
func setCiliumDevices(values map[string]interface{}, config k4allv1alpha1.ClusterConfigSpec, bridges []string) {
	devices, force := ciliumDevices(config, bridges)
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
// Cilium again. "" with none: a cluster without such a bridge keeps the
// hash it had.
func (h *CiliumHook) ClusterInputs(ctx context.Context, _ k4allv1alpha1.ComponentSpec, _ k4allv1alpha1.ClusterConfigSpec) (string, error) {
	bridges, err := h.bridgeDevices(ctx)
	if err != nil || len(bridges) == 0 {
		return "", err
	}
	return "bridge-devices=" + strings.Join(bridges, ","), nil
}

// CarryingBridgesChange passes the NetworkBridge events that change which
// bridges carry a node's address: Cilium is applied again then, not at
// every status write of a bridge.
var CarryingBridgesChange = predicate.Funcs{
	CreateFunc: func(e event.CreateEvent) bool {
		b, ok := e.Object.(*k4allv1alpha1.NetworkBridge)
		return ok && len(carryingBridges([]k4allv1alpha1.NetworkBridge{*b})) > 0
	},
	UpdateFunc: func(e event.UpdateEvent) bool {
		was, ok1 := e.ObjectOld.(*k4allv1alpha1.NetworkBridge)
		is, ok2 := e.ObjectNew.(*k4allv1alpha1.NetworkBridge)
		return ok1 && ok2 && len(carryingBridges([]k4allv1alpha1.NetworkBridge{*was})) != len(carryingBridges([]k4allv1alpha1.NetworkBridge{*is}))
	},
	DeleteFunc: func(e event.DeleteEvent) bool {
		b, ok := e.Object.(*k4allv1alpha1.NetworkBridge)
		return ok && len(carryingBridges([]k4allv1alpha1.NetworkBridge{*b})) > 0
	},
	GenericFunc: func(event.GenericEvent) bool { return false },
}

// ciliumDevicesKey is the key of cilium-config that lists the devices, as
// the chart renders `devices` (joined by spaces).
const ciliumDevicesKey = "devices"

// CiliumAgents is what the Cilium agents run with, as far as a bridge that
// takes a node's addresses needs it: the devices cilium-config names, when
// it last changed, and when the agent of each node started. An agent reads
// cilium-config at its start only, and k4all does not restart the agents:
// a bridge that takes the node's addresses before its node's agent knows
// it as a device leaves the agent with no device at its next restart.
type CiliumAgents struct {
	namespace string
	// found: cilium-config is there.
	found   bool
	devices []string
	// recorded: the hash k4all recorded of cilium-config after its last
	// apply ("" when k4all never did: it does not manage Cilium here);
	// current: it is the hash of the data cilium-config has, so changedAt
	// is when that data came.
	recorded  string
	current   bool
	changedAt time.Time
	// writtenAt is when anybody last wrote the data of cilium-config, as the
	// API server says; zero when it does not.
	writtenAt time.Time
	// started is when the agent of each node started; a node without a
	// running agent is not in it.
	started map[string]time.Time
}

// ReadCiliumAgents reads <namespace>/cilium-config and the agents.
func ReadCiliumAgents(ctx context.Context, c client.Reader, namespace string) (*CiliumAgents, error) {
	if namespace == "" {
		namespace = ciliumNamespace
	}
	a := &CiliumAgents{namespace: namespace, started: map[string]time.Time{}}
	cm := &corev1.ConfigMap{}
	err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ciliumConfigName}, cm)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return nil, fmt.Errorf("read %s/%s: %w", namespace, ciliumConfigName, err)
	default:
		a.found = true
		a.devices = strings.FieldsFunc(cm.Data[ciliumDevicesKey], func(r rune) bool { return r == ' ' || r == ',' })
		a.recorded = cm.Annotations[ciliumConfigHashAnnotation]
		a.current = a.recorded == configHash(cm.Data)
		if at, err := time.Parse(time.RFC3339, cm.Annotations[ciliumConfigChangedAtAnnotation]); err == nil {
			a.changedAt = at
		}
		a.writtenAt = dataWrittenAt(cm)
	}
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, client.InNamespace(namespace), client.MatchingLabels{ciliumAgentLabel: "cilium"}); err != nil {
		return nil, fmt.Errorf("list the Cilium agents: %w", err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if started := agentStarted(pod); pod.DeletionTimestamp == nil && !started.IsZero() && pod.Spec.NodeName != "" {
			a.started[pod.Spec.NodeName] = started
		}
	}
	return a, nil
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

// BridgeWaits says why bridge cannot take the node's addresses on node yet;
// "" when it can: cilium-config names it among its devices, k4all recorded
// when its data last changed, and the node's agent started after that (or
// runs no more: it reads the configuration with the bridge when it starts).
// Without k4all's record (it does not manage Cilium here) nothing tells
// what the agents run: the bridge waits, until the admin says that they
// know it (declared, NetworkCiliumDeviceAddedAnnotation).
func (a *CiliumAgents) BridgeWaits(bridge, node string, declared bool) string {
	if declared && (a.recorded == "" || !a.current) {
		return a.declaredBridgeWaits(bridge, node)
	}
	unmanaged := fmt.Sprintf("if k4all does not manage Cilium here, %s, %s, restart cilium-operator, then the agents (`%s`), "+
		"then set the annotation %s=true on the NetworkBridge", ciliumAddDevice, ciliumKeepDetection, CiliumRestartCommand(a.namespace),
		k4allv1alpha1.NetworkCiliumDeviceAddedAnnotation)
	switch {
	case !a.found || !slices.Contains(a.devices, bridge):
		return fmt.Sprintf("waits for Cilium: %s/%s does not name the bridge among its devices yet, which it must "+
			"before the bridge takes the node's addresses (k4all adds it when it manages Cilium); %s", a.namespace, ciliumConfigName, unmanaged)
	case a.recorded == "":
		return fmt.Sprintf("waits for Cilium: %s/%s has no %s, so k4all cannot tell whether the agents run a "+
			"configuration that names the bridge (k4all does not manage Cilium here): the bridge does not take the "+
			"node's addresses; %s, restart cilium-operator, then the agents (`%s`), then set the annotation %s=true on the NetworkBridge",
			a.namespace, ciliumConfigName, ciliumConfigHashAnnotation, ciliumKeepDetection, CiliumRestartCommand(a.namespace),
			k4allv1alpha1.NetworkCiliumDeviceAddedAnnotation)
	case !a.current:
		return fmt.Sprintf("waits for Cilium: k4all has not recorded the last change of %s/%s yet; %s", a.namespace, ciliumConfigName, unmanaged)
	}
	if started, runs := a.started[node]; runs && started.Before(a.changedAt) {
		return fmt.Sprintf("waits for Cilium: the agent on this node started before %s/%s named the bridge among its "+
			"devices, and must restart before the bridge takes the node's addresses: `%s`",
			a.namespace, ciliumConfigName, CiliumRestartCommand(a.namespace))
	}
	return ""
}

// declaredBridgeWaits says why bridge waits on node although the admin says
// that Cilium knows it: what cilium-config, when there is one, and the
// node's agent say against it. A wrong word here costs the node its network
// at the agent's next start.
func (a *CiliumAgents) declaredBridgeWaits(bridge, node string) string {
	switch {
	case !a.found:
		// Cilium keeps its configuration elsewhere: the admin's word stands.
		return ""
	case !namesDevice(a.devices, bridge):
		return fmt.Sprintf("waits for Cilium: the annotation %s says that Cilium knows the bridge, and the `devices` of %s/%s "+
			"do not name it: %s, %s, and restart cilium-operator, then the agents (`%s`)", k4allv1alpha1.NetworkCiliumDeviceAddedAnnotation,
			a.namespace, ciliumConfigName, ciliumAddDevice, ciliumKeepDetection, CiliumRestartCommand(a.namespace))
	}
	if started, runs := a.started[node]; runs && started.Before(a.writtenAt) {
		return fmt.Sprintf("waits for Cilium: the agent on this node started before the last change of %s/%s, and must restart "+
			"before the bridge takes the node's addresses: `%s`", a.namespace, ciliumConfigName, CiliumRestartCommand(a.namespace))
	}
	return ""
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
