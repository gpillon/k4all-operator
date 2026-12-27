package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// managedCilium makes the lab a cluster whose Cilium k4all manages, with a
// cilium-config that names devices and records changes (keys, each with its
// time).
func (l *networkLab) managedCilium(devices string, changes map[string]time.Time) *corev1.ConfigMap {
	l.t.Helper()
	config := &k4allv1alpha1.ClusterConfig{ObjectMeta: metav1.ObjectMeta{Name: "a-network-cilium"},
		Spec: k4allv1alpha1.ClusterConfigSpec{Networking: k4allv1alpha1.NetworkingConfig{CNI: k4allv1alpha1.CNIConfig{Type: ciliumCNI}}}}
	l.create(config)
	l.t.Cleanup(func() { _ = l.c.Delete(context.Background(), config) })
	release := &k4allv1alpha1.ReleaseManifest{ObjectMeta: metav1.ObjectMeta{Name: "a-network-release"},
		Spec: k4allv1alpha1.ReleaseManifestSpec{Components: map[string]k4allv1alpha1.ComponentSpec{
			ciliumCNI: {Type: "helm-oci", Version: "1.20.4", Namespace: "kube-system"}}}}
	l.create(release)
	l.t.Cleanup(func() { _ = l.c.Delete(context.Background(), release) })

	data := map[string]string{"enable-hubble": "true"}
	if devices != "" {
		data["devices"] = devices
	}
	raw, _ := json.Marshal(data)
	sum := sha256.Sum256(raw)
	keys, last := map[string]string{}, time.Time{}
	for key, at := range changes {
		keys[key] = at.UTC().Format(time.RFC3339)
		if at.After(last) {
			last = at
		}
	}
	recorded, _ := json.Marshal(keys)
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cilium-config", Namespace: "kube-system",
		Annotations: map[string]string{"k4all.magesgate.com/config-hash": hex.EncodeToString(sum[:]),
			"k4all.magesgate.com/config-changed-at":   last.UTC().Format(time.RFC3339),
			"k4all.magesgate.com/config-changed-keys": string(recorded)}},
		Data: data}
	l.create(cm)
	l.t.Cleanup(func() { _ = l.c.Delete(context.Background(), cm) })
	return cm
}

// agent makes the Cilium agent of a node, ready, which read cilium-config at
// read.
func (l *networkLab) agent(node, name string, read time.Time) *corev1.Pod {
	l.t.Helper()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "kube-system", Labels: map[string]string{"k8s-app": "cilium"}},
		Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "cilium-agent", Image: "cilium"}}}}
	l.create(pod)
	l.t.Cleanup(func() { _ = l.c.Delete(context.Background(), pod, client.GracePeriodSeconds(0)) })
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "cilium-agent",
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(read)}}}}
	if err := l.c.Status().Update(context.Background(), pod); err != nil {
		l.t.Fatal(err)
	}
	return pod
}

// agentGone tells whether the lab's operator deleted an agent, and makes it
// go at once, as the kubelet would.
func (l *networkLab) agentGone(pod *corev1.Pod) bool {
	l.t.Helper()
	ctx := context.Background()
	got := &corev1.Pod{}
	err := l.c.Get(ctx, client.ObjectKeyFromObject(pod), got)
	if apierrors.IsNotFound(err) {
		return true
	}
	if err != nil {
		l.t.Fatal(err)
	}
	if got.DeletionTimestamp == nil {
		return false
	}
	_ = l.c.Delete(ctx, got, client.GracePeriodSeconds(0))
	return true
}

// A bridge without an uplink never carries a node's address, so its status
// never says so: not while nmstate makes it, and not in the minutes after,
// when the node has the internal interface nmstate gave it. Cilium's devices
// are read from that status: the bridge does not enter them, so it does not
// leave them, and no agent is restarted. A status that says so, left by k4all
// before v0.8.0 during the same minutes, is put right at once.
func TestNetwork_ABridgeWithoutAnUplinkNeverCarriesTheNodesAddress(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	lab.managedCilium("", nil)
	agent := lab.agent("net-w1", "cilium-w1", lab.now.Add(-time.Hour))
	lab.reports("net-w1", plainNode())
	b := testBridge(labBrlab, nil)
	lab.create(&b)
	look := func(step string) {
		t.Helper()
		requeue := lab.reconcile()
		if s := bridgeNode(lab.bridge(labBrlab), "net-w1"); s.CarriesNodeAddress {
			t.Fatalf("%s: the status says the bridge carries the node's address: %+v", step, s)
		}
		if lab.agentGone(agent) || requeue == ciliumAgentPoll {
			t.Fatalf("%s: the node's Cilium agent was restarted (looked at again in %s)", step, requeue)
		}
	}
	look("the bridge is new")
	if lab.nncp("net-w1") == nil {
		t.Fatal("the node has no NNCP")
	}
	look("nmstate applies it")
	lab.enacts("net-w1", "Available", "")
	written := planOne(t, []k4allv1alpha1.NetworkBridge{b}, nil, plainNode())
	lab.reports("net-w1", standaloneNode(t, plainNode(), written, labBrlab))
	look("nmstate applied it")

	older := lab.bridge(labBrlab)
	for i := range older.Status.Nodes {
		older.Status.Nodes[i].CarriesNodeAddress = true
	}
	if err := lab.c.Status().Update(context.Background(), older); err != nil {
		t.Fatal(err)
	}
	for minute := 0; minute <= 12; minute++ {
		look(fmt.Sprintf("%d minutes after nmstate applied it", minute))
		lab.now = lab.now.Add(time.Minute)
	}
	if got := lab.bridge(labBrlab); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("the bridge: %s (%s)", got.Status.Phase, got.Status.Message)
	}
}

// Once the last bridge left Cilium's devices, with no NetworkBridge left at
// all, the agents that have not read it are restarted: the worker first, the
// next one when its agent is ready again, none during a CNI switch, and none
// on a node whose default route still goes through an OVS bridge the devices
// do not name.
func TestNetwork_CiliumAgentsRestartAfterTheBridgeLeft(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-cp1", true), labNode("net-cp2", true))
	rec := events.NewFakeRecorder(100)
	lab.r.Recorder = rec
	left := lab.now.Add(-time.Minute)
	lab.managedCilium("", map[string]time.Time{"bridge-devices": left, "bridge-devices-gone": left})
	before := left.Add(-time.Hour)
	worker := lab.agent("net-w1", "cilium-w1", before)
	cp1 := lab.agent("net-cp1", "cilium-cp1", before)
	cp2 := lab.agent("net-cp2", "cilium-cp2", before)
	lab.reports("net-w1", plainNode())
	lab.reports("net-cp1", plainNode())
	// net-cp2 still has its address on a bridge nothing names any more.
	onBridge := carryingNode()
	lab.reports("net-cp2", onBridge)

	// During a CNI switch nothing is restarted.
	lab.switches("net-w1", "x")
	if requeue := lab.reconcile(); lab.agentGone(worker) || requeue <= 0 || requeue > nmstatePoll {
		t.Fatalf("an agent was restarted during a CNI switch (looked at again in %s)", requeue)
	}
	lab.switches("net-w1", "")

	if requeue := lab.reconcile(); !lab.agentGone(worker) || lab.agentGone(cp1) || lab.agentGone(cp2) || requeue != ciliumAgentPoll {
		t.Fatalf("the worker's agent first, and it alone (looked at again in %s)", requeue)
	}
	if got := recorded(rec); len(got) != 1 || !strings.Contains(got[0], "Normal CiliumAgentRestarted") {
		t.Errorf("the events of the restart: %q", got)
	}
	// Its new agent is not there yet: no other is restarted.
	if requeue := lab.reconcile(); lab.agentGone(cp1) || requeue != ciliumAgentPoll {
		t.Fatalf("a second agent was restarted while the first is away (looked at again in %s)", requeue)
	}
	lab.agent("net-w1", "cilium-w1-new", lab.now)
	lab.reconcile()
	if !lab.agentGone(cp1) || lab.agentGone(cp2) {
		t.Fatal("the next agent in the order is the control plane's whose address is on a NIC")
	}
	lab.agent("net-cp1", "cilium-cp1-new", lab.now)

	// net-cp2 is not restarted while its address is on the bridge.
	if requeue := lab.reconcile(); lab.agentGone(cp2) || requeue == ciliumAgentPoll {
		t.Fatalf("an agent was restarted on a node whose address is on a bridge the devices do not name (looked at again in %s)", requeue)
	}
	// Nor while nmstate does not report the node, also once the rollout
	// passes that node by: nobody knows where its address is.
	lab.unreports("net-cp2")
	if requeue := lab.reconcile(); lab.agentGone(cp2) || requeue == ciliumAgentPoll {
		t.Fatalf("an agent was restarted on a node nmstate does not report (looked at again in %s)", requeue)
	}
	lab.now = lab.now.Add(networkReportTimeout + time.Minute)
	if requeue := lab.reconcile(); lab.agentGone(cp2) || requeue == ciliumAgentPoll {
		t.Fatalf("an agent was restarted on a node nmstate never reported, which the rollout passes by (looked at again in %s)", requeue)
	}
	lab.reports("net-cp2", plainNode())
	lab.reconcile()
	if !lab.agentGone(cp2) {
		t.Fatal("the last agent was not restarted once its node's address is on the NIC")
	}
	lab.agent("net-cp2", "cilium-cp2-new", lab.now)
	if requeue := lab.reconcile(); requeue != 0 {
		t.Errorf("every agent read it: looked at again in %s", requeue)
	}
	if got := recorded(rec); len(got) != 2 {
		t.Errorf("one event for each of the other restarts: %q", got)
	}
}

// The last bridge is gone, and k4all restarts the agents one by one: no
// NetworkBridge says that something is in work any more, and neither an upgrade
// nor the node settings take a node while an agent is away (#255).
func TestNetwork_AnAgentsRestartHoldsWhoeverTakesNodes(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-w2", false))
	lab.now = time.Now() // the upgrade and the node settings look at the clock
	gone := lab.now.Add(-time.Minute)
	lab.managedCilium("", map[string]time.Time{"bridge-devices": gone, "bridge-devices-gone": gone})
	agents := map[string]*corev1.Pod{}
	for _, node := range []string{"net-w1", "net-w2"} {
		agents[node] = lab.agent(node, "cilium-"+node, gone.Add(-time.Hour))
		lab.reports(node, plainNode())
	}
	upgrade := &ClusterUpgradeReconciler{Client: lab.c, APIReader: lab.c}
	settings := &NodeSettingsReconciler{Client: lab.c, APIReader: lab.c}
	holds := func(when, node string) {
		t.Helper()
		for who, busy := range map[string]func(context.Context) (string, error){"an upgrade waits": upgrade.networkBusy, "the node settings wait": func(ctx context.Context) (string, error) {
			busy, restart, err := settings.networkBusy(ctx)
			if busy != "" {
				t.Errorf("%s: the node settings take it for a change of the network: %q", when, busy)
			}
			return restart, err
		}} {
			want := ""
			if node != "" {
				want = "k4all restarts the Cilium agent of node " + node + " after a change of the network: " + who + " until it is ready"
			}
			if got, err := busy(context.Background()); err != nil || got != want {
				t.Errorf("%s: %q, %v; want %q", when, got, err, want)
			}
		}
	}
	holds("before the restarts", "")
	for turn := range 2 {
		lab.reconcile()
		away := ""
		for node, pod := range agents {
			if lab.agentGone(pod) {
				away = node
			}
		}
		if away == "" {
			t.Fatalf("turn %d: no agent was restarted", turn+1)
		}
		holds("the agent of "+away+" is away", away)
		delete(agents, away)
		lab.agent(away, "cilium-new-"+away, lab.now)
		holds("the agent of "+away+" is back", "")
	}
}

// Agents that have not read that a bridge came, and none left, are not
// restarted on their own: a node gets its restart when a bridge takes its
// address, and the others need none.
func TestNetwork_CiliumAgentsNotRestartedForABridgeThatCame(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	came := lab.now.Add(-time.Minute)
	lab.managedCilium("brlab", map[string]time.Time{"bridge-devices": came})
	agent := lab.agent("net-w1", "cilium-w1", came.Add(-time.Hour))
	lab.reports("net-w1", plainNode())
	if requeue := lab.reconcile(); lab.agentGone(agent) || requeue != 0 {
		t.Errorf("restarted, or looked at again in %s", requeue)
	}
}

// A bridge that carries the nodes' addresses and is deleted goes from one
// node at a time, and its status says it carries an address until the last
// node gave it back: Cilium's devices, which are read from there, lose the
// bridge only when no node has it any more.
func TestNetwork_DeletedBridgeCarriesUntilTheLastNodeGaveTheAddressBack(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-w2", false))
	lab.reports("net-w1", plainNode())
	lab.reports("net-w2", plainNode())
	b := testBridge(labBridge, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})
	lab.create(&b)
	for _, node := range []string{"net-w1", "net-w2"} {
		lab.reconcile()
		lab.enacts(node, "Available", "")
		lab.reports(node, carryingNode())
	}
	lab.reconcile()
	carries := func(node string) bool { return bridgeNode(lab.bridge(labBridge), node).CarriesNodeAddress }
	if got := lab.bridge(labBridge); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady || !carries("net-w1") || !carries("net-w2") {
		t.Fatalf("before: %+v", got.Status)
	}

	if err := lab.c.Delete(context.Background(), lab.bridge(labBridge)); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	if !carries("net-w1") || !carries("net-w2") {
		t.Fatalf("while the first node gives its address back: %+v", lab.bridge(labBridge).Status.Nodes)
	}
	lab.enacts("net-w1", "Available", "")
	lab.reports("net-w1", plainNode())
	lab.reconcile()
	if carries("net-w1") || !carries("net-w2") {
		t.Fatalf("one node gave its address back, the other has not: %+v", lab.bridge(labBridge))
	}
	// nmstate stops reporting the node that still has it: nobody saw the
	// address go back.
	lab.unreports("net-w2")
	lab.reconcile()
	if !carries("net-w2") {
		t.Fatalf("the node that still has the bridge is not reported any more: %+v", lab.bridge(labBridge))
	}
	lab.enacts("net-w2", "Available", "")
	lab.reports("net-w2", plainNode())
	lab.reconcile()
	lab.reconcile()
	left := &k4allv1alpha1.NetworkBridge{}
	if err := lab.c.Get(context.Background(), types.NamespacedName{Name: labBridge}, left); !apierrors.IsNotFound(err) {
		t.Errorf("once no node has it: %+v, %v", left.Status, err)
	}
}

// unreports plays nmstate's handler going from a node: its NodeNetworkState
// is not there any more.
func (l *networkLab) unreports(node string) {
	l.t.Helper()
	nns := &unstructured.Unstructured{}
	nns.SetGroupVersionKind(nnsGVK)
	nns.SetName(node)
	if err := l.c.Delete(context.Background(), nns); err != nil {
		l.t.Fatalf("NodeNetworkState %s: %v", node, err)
	}
}

// With the manager: the network reconciler runs when the release reconciler
// records on cilium-config that a bridge left the devices, with no other
// event (no bridge, no network and no NNCP are left), and restarts the agent
// that has not read it.
func TestNetwork_ReconcilesWhenCiliumConfigRecordsAChange(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	lab.reports("net-w1", plainNode())
	came := time.Now().Add(-time.Hour)
	cm := lab.managedCilium("", map[string]time.Time{"bridge-devices": came})
	agent := lab.agent("net-w1", "cilium-w1", came.Add(-time.Hour))

	mgr, err := ctrl.NewManager(envtestConfig(t), ctrl.Options{
		Scheme: gateScheme(t), Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: ctrlConfigSkipNameValidation(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := (&NetworkReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader()}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("manager: %v", err)
		}
	}()
	// The reconcile of the start finds nothing to restart.
	time.Sleep(2 * time.Second)
	if lab.agentGone(agent) {
		t.Fatal("the agent was restarted before any bridge left the devices")
	}

	patch := client.MergeFrom(cm.DeepCopy())
	keys, _ := json.Marshal(map[string]string{"bridge-devices": time.Now().UTC().Format(time.RFC3339),
		"bridge-devices-gone": time.Now().UTC().Format(time.RFC3339)})
	cm.Annotations["k4all.magesgate.com/config-changed-keys"] = string(keys)
	if err := lab.c.Patch(ctx, cm, patch); err != nil {
		t.Fatal(err)
	}
	err = wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, 30*time.Second, true,
		func(context.Context) (bool, error) { return lab.agentGone(agent), nil })
	if err != nil {
		t.Fatalf("the agent was not restarted after cilium-config recorded that a bridge left: %v", err)
	}
}

// features.ovsCni turned on over a running Cilium, and a bridge that waits
// for the admin's restart of the agents: the command in the bridge's status
// ends with Multus's restart, as the Cilium component's does, and only where
// k4all runs Multus.
func TestNetwork_ABridgeThatWaitsForCNIExclusiveNamesMultus(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	ctx := context.Background()
	came := lab.now.Add(-time.Minute)
	cm := lab.managedCilium("brlab", map[string]time.Time{"bridge-devices": came, "cni-exclusive": came})
	cm.Data["cni-exclusive"] = "false"
	raw, _ := json.Marshal(cm.Data)
	sum := sha256.Sum256(raw)
	cm.Annotations["k4all.magesgate.com/config-hash"] = hex.EncodeToString(sum[:])
	if err := lab.c.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	lab.agent("net-w1", "cilium-w1", came.Add(-time.Hour))
	lab.reports("net-w1", plainNode())
	b := testBridge("brlab", &k4allv1alpha1.BridgeUplink{DefaultRoute: true})
	lab.create(&b)

	const multus = "rollout restart ds/cilium && kubectl -n kube-system rollout status ds/cilium --timeout=30m && " +
		"kubectl -n kube-system rollout restart ds/kube-multus-ds && kubectl -n kube-system rollout status ds/kube-multus-ds --timeout=10m`. " +
		"Until Multus has restarted after the agents"
	lab.reconcile()
	if s := bridgeNode(lab.bridge("brlab"), "net-w1"); !strings.Contains(s.Message, "(cni-exclusive)") ||
		!strings.HasSuffix(s.Message, "rollout status ds/cilium --timeout=30m`. A step that times out stops the command; it is safe to run again") {
		t.Errorf("without features.ovsCni: %+v", s)
	}

	config := &k4allv1alpha1.ClusterConfig{}
	if err := lab.c.Get(ctx, types.NamespacedName{Name: "a-network-cilium"}, config); err != nil {
		t.Fatal(err)
	}
	config.Spec.Features.OVSCNI.Enabled = true
	if err := lab.c.Update(ctx, config); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	if s := bridgeNode(lab.bridge("brlab"), "net-w1"); !strings.Contains(s.Message, "(cni-exclusive)") || !strings.Contains(s.Message, multus) {
		t.Errorf("with features.ovsCni: %+v", s)
	}

	// Turned off and refused: Multus is still there, as the status says.
	config.Spec.Features.OVSCNI.Enabled = false
	if err := lab.c.Update(ctx, config); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	if s := bridgeNode(lab.bridge("brlab"), "net-w1"); strings.Contains(s.Message, "kube-multus-ds") {
		t.Errorf("with the feature off and no Multus reported: %+v", s)
	}
	config.Status.Features.OVSCNIReady = true
	if err := lab.c.Status().Update(ctx, config); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	if s := bridgeNode(lab.bridge("brlab"), "net-w1"); !strings.Contains(s.Message, multus) {
		t.Errorf("with the removal of Multus refused: %+v", s)
	}
	if lab.nncp("net-w1") != nil {
		t.Error("the address moved before the agent restarted")
	}
}
