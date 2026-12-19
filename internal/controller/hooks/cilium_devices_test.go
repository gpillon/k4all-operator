package hooks

import (
	"context"
	"reflect"
	"testing"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/operatorscheme"
)

// Cilium's devices: the legacy bridge and additionalDevices as they always
// were, then the NetworkBridges that carry a node's address; the
// auto-detection stays on whenever a bridge is named.
func TestCiliumDevices(t *testing.T) {
	tests := []struct {
		name       string
		ovsBridge  bool
		additional []string
		bridges    []string
		want       []string
		force      bool
	}{
		{name: "a plain cluster keeps the chart's default"},
		{name: "the legacy bridge", ovsBridge: true, want: []string{"ovs-bridge"}, force: true},
		{name: "the legacy bridge and more devices, in their order", ovsBridge: true, additional: []string{"eth9", "eth1"},
			want: []string{"ovs-bridge", "eth9", "eth1"}, force: true},
		{name: "more devices alone: the whole list, no detection", additional: []string{"eth1", "eth2"},
			want: []string{"eth1", "eth2"}},
		{name: "a NetworkBridge with the node's address", bridges: []string{"br0"}, want: []string{"br0"}, force: true},
		{name: "all of them, the bridges sorted, no name twice", ovsBridge: true, additional: []string{"eth1", "br0"},
			bridges: []string{"brz", "br0", "ovs-bridge", "bra"}, want: []string{"ovs-bridge", "eth1", "br0", "bra", "brz"}, force: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var config k4allv1alpha1.ClusterConfigSpec
			config.Features.OVSBridge.Enabled = tt.ovsBridge
			config.Networking.CNI.Cilium.AdditionalDevices = tt.additional
			got, force := ciliumDevices(config, tt.bridges)
			if !reflect.DeepEqual(got, tt.want) || force != tt.force {
				t.Errorf("devices = %v, force %v; want %v, %v", got, force, tt.want, tt.force)
			}
		})
	}
}

func carrying(name string, nodes ...bool) *k4allv1alpha1.NetworkBridge {
	b := &k4allv1alpha1.NetworkBridge{ObjectMeta: metav1.ObjectMeta{Name: name}}
	for i, carries := range nodes {
		b.Status.Nodes = append(b.Status.Nodes, k4allv1alpha1.BridgeNodeStatus{Name: string(rune('a' + i)), CarriesNodeAddress: carries})
	}
	return b
}

// The hook reads the bridges that carry a node's address on some node:
// they go into the values, and into what applies Cilium again. A bridge on
// NICs of its own, or a network's node interface, changes nothing of
// Cilium.
func TestCiliumHook_NamesTheBridgesThatCarryANodeAddress(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(operatorscheme.New()).
		WithObjects(carrying("br0", false, true), carrying("brstorage", false, false), carrying("bra", true), kubeProxyDaemonSet()).Build()
	h := NewCiliumHook(c, logr.Discard())
	ctx := context.Background()

	values, err := h.PreInstall(ctx, "cilium", ciliumComponent, ciliumConfig(false, true), map[string]interface{}{})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"br0", "bra"}; !reflect.DeepEqual(values["devices"], want) || values["forceDeviceDetection"] != true {
		t.Errorf("devices = %v, forceDeviceDetection = %v; want %v, true", values["devices"], values["forceDeviceDetection"], want)
	}
	// Multus keeps its CNI configuration next to Cilium's.
	if cni, _ := values["cni"].(map[string]interface{}); cni["exclusive"] != false {
		t.Errorf("cni = %v", values["cni"])
	}
	inputs, err := h.ClusterInputs(ctx, ciliumComponent, ciliumConfig(false, false))
	if err != nil || inputs != "bridge-devices=br0,bra" {
		t.Errorf("ClusterInputs = %q, %v", inputs, err)
	}

	// No such bridge: the values and the applied hash of before.
	plain := NewCiliumHook(fake.NewClientBuilder().WithScheme(operatorscheme.New()).
		WithObjects(carrying("brstorage", false), kubeProxyDaemonSet()).Build(), logr.Discard())
	values, err = plain.PreInstall(ctx, "cilium", ciliumComponent, ciliumConfig(false, false), map[string]interface{}{})
	if err != nil {
		t.Fatal(err)
	}
	if _, has := values["devices"]; has || values["forceDeviceDetection"] != nil {
		t.Errorf("a cluster without a carrying bridge: devices %v, force %v", values["devices"], values["forceDeviceDetection"])
	}
	if inputs, err := plain.ClusterInputs(ctx, ciliumComponent, ciliumConfig(false, false)); err != nil || inputs != "" {
		t.Errorf("ClusterInputs = %q, %v", inputs, err)
	}
}

// Cilium is applied again when a bridge starts or stops carrying a node's
// address, not at every write of a bridge's status.
func TestCarryingBridgesChange(t *testing.T) {
	update := func(was, is client.Object) bool {
		return CarryingBridgesChange.Update(event.UpdateEvent{ObjectOld: was, ObjectNew: is})
	}
	if !update(carrying("br0", false), carrying("br0", true)) || !update(carrying("br0", true), carrying("br0", false)) {
		t.Error("a bridge that takes or gives back a node's address is not seen")
	}
	if update(carrying("br0", true), carrying("br0", true, true)) || update(carrying("br0", false), carrying("br0", false)) {
		t.Error("a status write that changes no device applies Cilium again")
	}
	if !CarryingBridgesChange.Delete(event.DeleteEvent{Object: carrying("br0", true)}) ||
		CarryingBridgesChange.Create(event.CreateEvent{Object: carrying("br0", false)}) {
		t.Error("create and delete")
	}
}
