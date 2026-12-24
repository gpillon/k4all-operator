package hooks

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/operatorscheme"
)

// Cilium's devices: the legacy bridge and additionalDevices as they always
// were, then the NetworkBridges that carry a node's address; the
// auto-detection stays on whenever a bridge is named. Once the cluster
// decided about the NetworkBridge of the main interface (seeded),
// features.ovsBridge names nothing: ovs-bridge is a device while its
// NetworkBridge carries a node's address, and no longer.
func TestCiliumDevices(t *testing.T) {
	tests := []struct {
		name       string
		ovsBridge  bool
		seeded     bool
		additional []string
		bridges    []string
		want       []string
		force      bool
	}{
		{name: "seeded, the main bridge carries the addresses", ovsBridge: true, seeded: true, bridges: []string{"ovs-bridge"},
			want: []string{"ovs-bridge"}, force: true},
		{name: "seeded, the main bridge was removed: the flag names nothing", ovsBridge: true, seeded: true},
		{name: "seeded, the main bridge was removed: more devices are the whole list again", ovsBridge: true, seeded: true,
			additional: []string{"eth1"}, want: []string{"eth1"}},
		{name: "seeded, another bridge carries the addresses", ovsBridge: true, seeded: true, bridges: []string{"br0"},
			want: []string{"br0"}, force: true},
		{name: "seeded without the flag", seeded: true, bridges: []string{"br0"}, want: []string{"br0"}, force: true},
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
			got, force := ciliumDevices(config, tt.bridges, tt.seeded)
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

// The hook reads the seed's mark on the ClusterConfig: before it,
// features.ovsBridge names ovs-bridge (a cluster of an older k4all, whose
// bridge no NetworkBridge has yet); with it, "true" or "false", the devices
// are the NetworkBridges that carry a node's address. Cilium is applied again
// when the mark comes.
//
// On a cluster installed with the bridge (the mark says true) ovs-bridge
// stays among the devices while its NetworkBridge exists or a node has the
// policy of an older k4all, whatever the object's status says of its nodes:
// an agent whose devices lost the bridge under the node's address does not
// start again. Only a removal that is over takes it out.
func TestCiliumHook_TheFlagNamesTheMainBridgeUntilTheSeed(t *testing.T) {
	ctx := context.Background()
	flagOn := ciliumConfig(false, false)
	flagOn.Features.OVSBridge.Enabled = true
	cluster := func(mark string, bridges ...client.Object) *CiliumHook {
		cc := &k4allv1alpha1.ClusterConfig{ObjectMeta: metav1.ObjectMeta{Name: "k4all-cluster-config"}}
		if mark != "" {
			cc.Annotations = map[string]string{k4allv1alpha1.MainBridgeSeededAnnotation: mark}
		}
		return NewCiliumHook(fake.NewClientBuilder().WithScheme(operatorscheme.New()).
			WithObjects(append(bridges, cc, kubeProxyDaemonSet())...).Build(), logr.Discard())
	}
	for _, tc := range []struct {
		name    string
		hook    *CiliumHook
		devices interface{}
		inputs  string
	}{
		{"not seeded: the flag", cluster(""), []string{"ovs-bridge"}, ""},
		{"not seeded, the NetworkBridge is there already", cluster("", carrying("ovs-bridge", true)), []string{"ovs-bridge"},
			"bridge-devices=ovs-bridge"},
		{"seeded, the NetworkBridge carries", cluster("true", carrying("ovs-bridge", true, true)), []string{"ovs-bridge"},
			"bridge-devices=ovs-bridge;main-bridge-seeded"},
		{"seeded, the NetworkBridge is gone and no node has a policy of an older k4all: the removal is over",
			cluster("true", oldPolicy("ovs-bridge-n1", nil), oldPolicy("k4all-network-n1", k4allPolicy), oldPolicy("brdata-n1", k4allPolicy)),
			nil, "main-bridge-seeded"},
		{"seeded, the status of the NetworkBridge says of no node that it carries (a plan that fails, nodes not reported)",
			cluster("true", carrying("ovs-bridge", false)), []string{"ovs-bridge"}, "bridge-devices=ovs-bridge;main-bridge-seeded"},
		{"seeded, the NetworkBridge has no status yet", cluster("true", carrying("ovs-bridge")), []string{"ovs-bridge"},
			"bridge-devices=ovs-bridge;main-bridge-seeded"},
		{"seeded, the NetworkBridge is gone, a node still has the policy of an older k4all",
			cluster("true", oldPolicy("ovs-bridge-n1", k4allPolicy)), []string{"ovs-bridge"}, "bridge-devices=ovs-bridge;main-bridge-seeded"},
		{"seeded, another bridge carries and the main one's status says none", cluster("true", carrying("br0", true), carrying("ovs-bridge", false)),
			[]string{"br0", "ovs-bridge"}, "bridge-devices=br0,ovs-bridge;main-bridge-seeded"},
		{"seeded with none", cluster("false"), nil, "main-bridge-seeded"},
		{"seeded with none, a NetworkBridge of that name made later is a bridge as any other",
			cluster("false", carrying("ovs-bridge", false), oldPolicy("ovs-bridge-n1", k4allPolicy)), nil, "main-bridge-seeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values, err := tc.hook.PreInstall(ctx, "cilium", ciliumComponent, flagOn, map[string]interface{}{})
			if err != nil {
				t.Fatal(err)
			}
			if tc.devices == nil {
				if _, has := values["devices"]; has || values["forceDeviceDetection"] != nil {
					t.Errorf("devices = %v, forceDeviceDetection = %v; want none", values["devices"], values["forceDeviceDetection"])
				}
			} else if !reflect.DeepEqual(values["devices"], tc.devices) || values["forceDeviceDetection"] != true {
				t.Errorf("devices = %v, forceDeviceDetection = %v; want %v, true", values["devices"], values["forceDeviceDetection"], tc.devices)
			}
			if inputs, err := tc.hook.ClusterInputs(ctx, ciliumComponent, flagOn); err != nil || inputs != tc.inputs {
				t.Errorf("ClusterInputs = %q, %v; want %q", inputs, err, tc.inputs)
			}
		})
	}
	// A cluster without the flag never had the device from it: the mark
	// changes nothing of Cilium there.
	if inputs, err := cluster("false").ClusterInputs(ctx, ciliumComponent, ciliumConfig(false, false)); err != nil || inputs != "" {
		t.Errorf("without the flag, ClusterInputs = %q, %v", inputs, err)
	}
}

// k4allPolicy are the labels of a policy the node settings of an older k4all
// made.
var k4allPolicy = map[string]string{"app.kubernetes.io/managed-by": "k4all-operator"}

// oldPolicy is a NodeNetworkConfigurationPolicy.
func oldPolicy(name string, labels map[string]string) client.Object {
	p := &unstructured.Unstructured{}
	p.SetGroupVersionKind(schema.GroupVersionKind{Group: "nmstate.io", Version: "v1", Kind: "NodeNetworkConfigurationPolicy"})
	p.SetName(name)
	p.SetLabels(labels)
	return p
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

	// The bridge of the main interface: Ready or not is the ClusterConfig's
	// status.features.ovsBridgeReady.
	phase := func(name, phase string) *k4allv1alpha1.NetworkBridge {
		b := carrying(name, true)
		b.Status.Phase = phase
		return b
	}
	if !update(phase("ovs-bridge", "Applying"), phase("ovs-bridge", "Ready")) || !update(phase("ovs-bridge", "Ready"), phase("ovs-bridge", "Failed")) {
		t.Error("the main bridge becoming Ready, or no longer being it, is not seen")
	}
	if update(phase("ovs-bridge", "Pending"), phase("ovs-bridge", "Applying")) || update(phase("br0", "Applying"), phase("br0", "Ready")) {
		t.Error("a phase that is not the main bridge's readiness applies the release again")
	}
	gone := phase("ovs-bridge", "Ready")
	gone.Status.Nodes = nil
	if !CarryingBridgesChange.Delete(event.DeleteEvent{Object: gone}) || !CarryingBridgesChange.Create(event.CreateEvent{Object: gone}) {
		t.Error("the main bridge created Ready, or deleted, is not seen")
	}
}

// Where k4all does not manage Cilium (now, or never did), a bridge takes a
// node's addresses once cilium-config names it among its
// devices and the node's agent started after cilium-config last changed, and
// is ready: also when the admin says that Cilium knows the bridge.
func TestCiliumAgents_BridgeWaitUnmanaged(t *testing.T) {
	changed := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	config := func(devices string) *corev1.ConfigMap {
		data := map[string]string{"devices": devices}
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cilium-config", Namespace: "kube-system",
			Annotations: map[string]string{ciliumConfigChangedAtAnnotation: changed.Format(time.RFC3339),
				ciliumConfigHashAnnotation: configHash(data)}},
			Data: data}
	}
	// The apply wrote the data, and k4all has not recorded it yet: the
	// change time is the one before.
	unrecorded := config("ovs-bridge brlab")
	unrecorded.Annotations[ciliumConfigHashAnnotation] = configHash(map[string]string{"devices": "ovs-bridge"})
	unmanaged := config("ovs-bridge brlab")
	delete(unmanaged.Annotations, ciliumConfigHashAnnotation)
	unnamed, prefixed := config("eth1"), config("eth1 brl+")
	delete(unnamed.Annotations, ciliumConfigHashAnnotation)
	delete(prefixed.Annotations, ciliumConfigHashAnnotation)
	// Somebody wrote its data at a time, as the API server records it.
	written := func(cm *corev1.ConfigMap, at time.Time) *corev1.ConfigMap {
		cm, when := cm.DeepCopy(), metav1.NewTime(at)
		cm.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "helm", Operation: metav1.ManagedFieldsOperationUpdate, APIVersion: "v1",
			Time: &when, FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1(`{"f:data":{"f:devices":{}}}`)}}
		return cm
	}
	agent := func(node string, started time.Time) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "cilium-" + node, Namespace: "kube-system",
			Labels: map[string]string{ciliumAgentLabel: "cilium"}}, Spec: corev1.PodSpec{NodeName: node},
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
				ContainerStatuses: []corev1.ContainerStatus{{Name: ciliumAgentContainer,
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(started)}}}}}}
	}
	starting := agent("n1", changed.Add(time.Minute))
	starting.Status.Conditions[0].Status = corev1.ConditionFalse
	initializing := starting.DeepCopy()
	initializing.Status.ContainerStatuses = nil
	daemonSet := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "cilium", Namespace: "kube-system"}}
	const notReady = "the agent on this node (pod kube-system/cilium-n1) is not ready"
	tests := []struct {
		name string
		objs []client.Object
		node string
		// declared: the admin says that Cilium knows the bridge.
		declared bool
		want     string
	}{
		{name: "no cilium-config", node: "n1", want: "does not name the bridge among its devices yet"},
		{name: "cilium-config without the bridge", objs: []client.Object{config("ovs-bridge eth1")}, node: "n1",
			want: "does not name the bridge among its devices yet"},
		{name: "the agent started before the change", objs: []client.Object{config("ovs-bridge brlab"), agent("n1", changed.Add(-time.Hour))},
			node: "n1", want: "the agent on this node started before kube-system/cilium-config named the bridge"},
		{name: "the agent started after the change", objs: []client.Object{config("ovs-bridge brlab"), agent("n1", changed.Add(time.Minute))},
			node: "n1"},
		{name: "another node's agent is stale", objs: []client.Object{config("brlab"), agent("n1", changed.Add(time.Minute)), agent("n2", changed.Add(-time.Hour))},
			node: "n1"},
		{name: "the agent started after the change, and is not ready", objs: []client.Object{config("brlab"), starting}, node: "n1", want: notReady},
		{name: "the agent's pod is new", objs: []client.Object{config("brlab"), initializing}, node: "n1", want: notReady},
		{name: "the agent's pod is not there yet", objs: []client.Object{config("brlab"), agent("n2", changed.Add(time.Minute))}, node: "n1",
			want: "no Cilium agent runs on this node"},
		{name: "devices joined by commas", objs: []client.Object{config("eth1,brlab")}, node: "n1"},
		{name: "k4all has not recorded the change yet", objs: []client.Object{unrecorded, agent("n1", changed.Add(time.Minute))},
			node: "n1", want: "k4all has not recorded the last change of kube-system/cilium-config yet"},
		{name: "Cilium that k4all does not manage", objs: []client.Object{unmanaged, agent("n1", changed.Add(time.Minute))},
			node: "n1", want: "k4all cannot tell whether the agents run a configuration that names the bridge"},
		{name: "it says which annotation to set", objs: []client.Object{unmanaged}, node: "n1",
			want: "set the annotation network.k4all.magesgate.com/cilium-device-added=true on the NetworkBridge"},
		{name: "it says to keep the detection of the others", objs: []client.Object{unmanaged}, node: "n1",
			want: `force-device-detection: "true"`},
		{name: "the steps without the bridge", objs: []client.Object{unnamed}, node: "n1",
			want: "add the bridge to Cilium's `devices`, keeping the ones it has, keep the automatic detection of the other devices " +
				"(the Helm value `forceDeviceDetection: true`"},
		{name: "declared", objs: []client.Object{written(unmanaged, changed), agent("n1", changed.Add(time.Minute))}, node: "n1", declared: true},
		{name: "declared, after k4all managed Cilium once", objs: []client.Object{written(unrecorded, changed), agent("n1", changed.Add(time.Minute))},
			node: "n1", declared: true},
		{name: "declared, by a prefix", objs: []client.Object{prefixed}, node: "n1", declared: true},
		{name: "declared, and no cilium-config to read", node: "n1", declared: true},
		{name: "declared, and cilium-config does not name it", objs: []client.Object{unnamed}, node: "n1", declared: true,
			want: "the `devices` of kube-system/cilium-config do not name it"},
		{name: "declared, and the agent did not restart", objs: []client.Object{written(unmanaged, changed), agent("n1", changed.Add(-time.Minute))},
			node: "n1", declared: true, want: "the agent on this node started before the last change of kube-system/cilium-config"},
		{name: "declared, and the agent is not ready", objs: []client.Object{written(unmanaged, changed), starting}, node: "n1", declared: true, want: notReady},
		{name: "declared, and the agent is starting", objs: []client.Object{written(unmanaged, changed), initializing}, node: "n1", declared: true, want: notReady},
		{name: "declared, and the only agent's pod is not there yet", objs: []client.Object{written(unmanaged, changed), daemonSet}, node: "n1", declared: true,
			want: "no Cilium agent runs on this node"},
		{name: "declared, no cilium-config to read, and the agent is not ready", objs: []client.Object{starting}, node: "n1", declared: true, want: notReady},
		{name: "declared where k4all recorded the last change", objs: []client.Object{config("ovs-bridge brlab"), agent("n1", changed.Add(-time.Hour))},
			node: "n1", declared: true, want: "the agent on this node started before kube-system/cilium-config named the bridge"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(operatorscheme.New()).WithReturnManagedFields().WithObjects(tt.objs...).Build()
			agents, err := ReadCiliumAgents(context.Background(), c, "", false, changed)
			if err != nil {
				t.Fatal(err)
			}
			got := agents.BridgeWait("brlab", tt.node, tt.declared).Message
			if (tt.want == "") != (got == "") || !strings.Contains(got, tt.want) {
				t.Errorf("BridgeWait = %q, want %q", got, tt.want)
			}
		})
	}
}

// What PostInstall records is what BridgeWait reads: between the apply
// that names the bridge and the record, the bridge waits; after it, it
// waits for an agent that started before the change, and not for one that
// started after.
func TestCiliumAgents_BridgeWaitsForWhatPostInstallRecords(t *testing.T) {
	ctx := context.Background()
	before := map[string]string{"devices": "ovs-bridge"}
	early, late := ciliumAgent("cilium-early", agentsStart), ciliumAgent("cilium-late", configChange.Add(time.Minute))
	early.Spec.NodeName, late.Spec.NodeName = "n1", "n2"
	late.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	h, c, _ := ciliumConfigHook(ciliumConfigMap(before, map[string]string{ciliumConfigHashAnnotation: configHash(before)}), early, late)
	setData(t, c, map[string]string{"devices": "ovs-bridge brlab"})
	waits := func(node string) string {
		t.Helper()
		agents, err := ReadCiliumAgents(ctx, c, "kube-system", false, configChange)
		if err != nil {
			t.Fatal(err)
		}
		return agents.BridgeWait("brlab", node, false).Message
	}

	if got := waits("n2"); !strings.Contains(got, "k4all has not recorded the last change") {
		t.Errorf("before the record: %q", got)
	}
	if err := h.PostInstall(ctx, ciliumComponent, ciliumConfig(false, false)); err != nil {
		t.Fatal(err)
	}
	if got := waits("n1"); !strings.Contains(got, "must restart before the bridge takes the node's addresses") {
		t.Errorf("an agent from before the change: %q", got)
	}
	if got := waits("n2"); got != "" {
		t.Errorf("an agent from after the change: %q", got)
	}
}
