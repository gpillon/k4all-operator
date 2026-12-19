package hooks

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/runtime"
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
// it plans the move, before the node's NNCP is written.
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
