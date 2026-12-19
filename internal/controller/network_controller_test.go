package controller

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// serveCRDs makes the shared envtest serve the CRDs of a testdata/crds
// file for the test, and takes them away after it: the other tests see a
// cluster without nmstate and without Multus.
func serveCRDs(t *testing.T, file string) {
	t.Helper()
	cfg := envtestConfig(t)
	crds, err := envtest.InstallCRDs(cfg, envtest.CRDInstallOptions{Paths: []string{"testdata/crds/" + file}, ErrorIfPathMissing: true})
	if err != nil {
		t.Fatalf("install %s: %v", file, err)
	}
	t.Cleanup(func() {
		c := envtestClient(t)
		ctx := context.Background()
		for _, crd := range crds {
			if err := c.Delete(ctx, crd); client.IgnoreNotFound(err) != nil {
				t.Errorf("delete CRD %s: %v", crd.Name, err)
			}
		}
		err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 30*time.Second, true, func(ctx context.Context) (bool, error) {
			for _, crd := range crds {
				if err := c.Get(ctx, client.ObjectKeyFromObject(crd), &apiextensionsv1.CustomResourceDefinition{}); !apierrors.IsNotFound(err) {
					return false, client.IgnoreNotFound(err)
				}
			}
			return true, nil
		})
		if err != nil {
			t.Errorf("the CRDs of %s are still there: %v", file, err)
		}
	})
}

// networkLab is a cluster for the node network's tests: the envtest API
// server, nodes the test makes, and nmstate played by the test.
type networkLab struct {
	t   *testing.T
	c   client.Client
	r   *NetworkReconciler
	now time.Time
}

func newNetworkLab(t *testing.T, nmstate bool, nodes ...*corev1.Node) *networkLab {
	t.Helper()
	if nmstate {
		serveCRDs(t, "nmstate.yaml")
	}
	lab := &networkLab{t: t, c: envtestClient(t), now: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)}
	lab.r = &NetworkReconciler{Client: lab.c, APIReader: lab.c, Now: func() time.Time { return lab.now }}
	ctx := context.Background()
	for _, n := range nodes {
		if err := lab.c.Create(ctx, n); err != nil {
			t.Fatalf("create node %s: %v", n.Name, err)
		}
	}
	t.Cleanup(func() {
		lab.wipe(&k4allv1alpha1.ClusterNetworkList{})
		lab.wipe(&k4allv1alpha1.NetworkBridgeList{})
		lab.wipe(&k4allv1alpha1.NetworkTestList{})
		for _, n := range nodes {
			_ = lab.c.Delete(ctx, n)
		}
		for _, gvk := range []schema.GroupVersionKind{nncpGVK, nnceGVK, nnsGVK, nadGVK} {
			list := &unstructured.UnstructuredList{}
			list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
			if err := lab.c.List(ctx, list); err != nil {
				continue
			}
			for i := range list.Items {
				_ = lab.c.Delete(ctx, &list.Items[i])
			}
		}
	})
	return lab
}

// wipe deletes every object of a kind, finalizers first.
func (l *networkLab) wipe(list client.ObjectList) {
	ctx := context.Background()
	if err := l.c.List(ctx, list); err != nil {
		return
	}
	items := metaExtractList(list)
	for _, obj := range items {
		obj.SetFinalizers(nil)
		_ = l.c.Update(ctx, obj)
		_ = l.c.Delete(ctx, obj)
	}
}

func metaExtractList(list client.ObjectList) []client.Object {
	var out []client.Object
	switch l := list.(type) {
	case *k4allv1alpha1.ClusterNetworkList:
		for i := range l.Items {
			out = append(out, &l.Items[i])
		}
	case *k4allv1alpha1.NetworkBridgeList:
		for i := range l.Items {
			out = append(out, &l.Items[i])
		}
	case *k4allv1alpha1.NetworkTestList:
		for i := range l.Items {
			out = append(out, &l.Items[i])
		}
	}
	return out
}

func labNode(name string, controlPlane bool) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{corev1.LabelHostname: name}}}
	if controlPlane {
		n.Labels["node-role.kubernetes.io/control-plane"] = ""
	}
	return n
}

func (l *networkLab) reconcile() time.Duration {
	l.t.Helper()
	res, err := l.r.Reconcile(context.Background(), networkRequest)
	if err != nil {
		l.t.Fatalf("Reconcile: %v", err)
	}
	return res.RequeueAfter
}

// reports plays nmstate's handler on a node: its NodeNetworkState.
func (l *networkLab) reports(node string, state *networkState) {
	l.t.Helper()
	ctx := context.Background()
	nns := &unstructured.Unstructured{}
	nns.SetGroupVersionKind(nnsGVK)
	err := l.c.Get(ctx, types.NamespacedName{Name: node}, nns)
	nns.SetName(node)
	_ = unstructured.SetNestedMap(nns.Object, state.current, "status", "currentState")
	if apierrors.IsNotFound(err) {
		err = l.c.Create(ctx, nns)
	} else if err == nil {
		err = l.c.Update(ctx, nns)
	}
	if err != nil {
		l.t.Fatalf("NodeNetworkState %s: %v", node, err)
	}
}

// nncp is a node's NNCP of k4all; nil when it has none.
func (l *networkLab) nncp(node string) *unstructured.Unstructured {
	l.t.Helper()
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(nncpGVK)
	err := l.c.Get(context.Background(), types.NamespacedName{Name: networkNNCPName(node)}, obj)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		l.t.Fatalf("NNCP of %s: %v", node, err)
	}
	return obj
}

// enacts plays nmstate applying a node's NNCP as it is now: its enactment
// with the condition kind (Available, Failing, Progressing) true.
func (l *networkLab) enacts(node, kind, message string) {
	l.t.Helper()
	ctx := context.Background()
	nncp := l.nncp(node)
	if nncp == nil {
		l.t.Fatalf("node %s has no NNCP to enact", node)
	}
	nnce := &unstructured.Unstructured{}
	nnce.SetGroupVersionKind(nnceGVK)
	name := node + "." + nncp.GetName()
	err := l.c.Get(ctx, types.NamespacedName{Name: name}, nnce)
	nnce.SetName(name)
	_ = unstructured.SetNestedMap(nnce.Object, map[string]interface{}{
		"policyGeneration": nncp.GetGeneration(),
		"conditions": []interface{}{
			map[string]interface{}{"type": kind, "status": "True", "message": message},
		},
	}, "status")
	if apierrors.IsNotFound(err) {
		err = l.c.Create(ctx, nnce)
	} else if err == nil {
		err = l.c.Update(ctx, nnce)
	}
	if err != nil {
		l.t.Fatalf("enactment %s: %v", name, err)
	}
}

func (l *networkLab) bridge(name string) *k4allv1alpha1.NetworkBridge {
	l.t.Helper()
	b := &k4allv1alpha1.NetworkBridge{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: name}, b); err != nil {
		l.t.Fatalf("NetworkBridge %s: %v", name, err)
	}
	return b
}

func (l *networkLab) network(name string) *k4allv1alpha1.ClusterNetwork {
	l.t.Helper()
	n := &k4allv1alpha1.ClusterNetwork{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: name}, n); err != nil {
		l.t.Fatalf("ClusterNetwork %s: %v", name, err)
	}
	return n
}

func (l *networkLab) create(obj client.Object) {
	l.t.Helper()
	if err := l.c.Create(context.Background(), obj); err != nil {
		l.t.Fatalf("create %s: %v", obj.GetName(), err)
	}
}

func bridgeNode(b *k4allv1alpha1.NetworkBridge, node string) k4allv1alpha1.BridgeNodeStatus {
	for _, n := range b.Status.Nodes {
		if n.Name == node {
			return n
		}
	}
	return k4allv1alpha1.BridgeNodeStatus{}
}

// The rollout on a real API server: one node at a time, the worker before
// the control plane; nmstate's failure stops it, shows in the status with
// nmstate's words, and is not tried again until the spec changes.
func TestNetwork_RolloutOneNodeAtATime(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-cp1", true))
	lab.reports("net-w1", plainNode())
	lab.reports("net-cp1", plainNode())
	b := testBridge("brlab", nics("ens19", "ens20"))
	lab.create(&b)

	lab.reconcile()
	if lab.nncp("net-w1") == nil || lab.nncp("net-cp1") != nil {
		t.Fatalf("first step: NNCP of the worker %v, of the control plane %v", lab.nncp("net-w1") != nil, lab.nncp("net-cp1") != nil)
	}
	nncp := lab.nncp("net-w1")
	if nncp.GetLabels()[k4allv1alpha1.NetworkManagedByLabel] != labelTrue {
		t.Errorf("NNCP labels = %v", nncp.GetLabels())
	}
	selector, _, _ := unstructured.NestedStringMap(nncp.Object, "spec", "nodeSelector")
	if selector[corev1.LabelHostname] != "net-w1" {
		t.Errorf("nodeSelector = %v", selector)
	}
	var made []string
	_ = json.Unmarshal([]byte(nncp.GetAnnotations()[networkMadeAnnotation]), &made)
	if len(made) != 2 {
		t.Errorf("the NNCP remembers %v", made)
	}
	got := lab.bridge("brlab")
	if got.Status.Phase != k4allv1alpha1.NetworkPhaseApplying || bridgeNode(got, "net-w1").Phase != k4allv1alpha1.NetworkPhaseApplying ||
		bridgeNode(got, "net-cp1").Phase != k4allv1alpha1.NetworkPhasePending || bridgeNode(got, "net-w1").Bond != "bond-brlab" {
		t.Errorf("status while the worker applies: %+v", got.Status)
	}
	if len(got.Finalizers) != 1 {
		t.Errorf("finalizers = %v", got.Finalizers)
	}

	// nmstate has not answered: nothing moves.
	lab.reconcile()
	if lab.nncp("net-cp1") != nil {
		t.Fatal("the control plane was started while the worker applies")
	}

	lab.enacts("net-w1", "Available", "")
	lab.reconcile()
	if lab.nncp("net-cp1") == nil {
		t.Fatal("the control plane was not started after the worker")
	}
	if got := lab.bridge("brlab"); bridgeNode(got, "net-w1").Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("the worker: %+v", bridgeNode(got, "net-w1"))
	}

	lab.enacts("net-cp1", "Failing", "error reconciling: failed runnig probes after network changes: rolling back desired state configuration")
	lab.reconcile()
	got = lab.bridge("brlab")
	cp := bridgeNode(got, "net-cp1")
	if got.Status.Phase != k4allv1alpha1.NetworkPhaseRolledBack || cp.Phase != k4allv1alpha1.NetworkPhaseRolledBack ||
		!strings.Contains(cp.Message, "failed runnig probes") || !strings.Contains(got.Status.Message, "net-cp1") {
		t.Errorf("status after nmstate rolled the node back: %+v", got.Status)
	}
	generation := lab.nncp("net-cp1").GetGeneration()
	lab.reconcile()
	if lab.nncp("net-cp1").GetGeneration() != generation {
		t.Error("the failed NNCP was written again without a change of the spec")
	}

	// A change of the spec starts over, the worker first.
	mtu := int32(9000)
	got.Spec.MTU = &mtu
	if err := lab.c.Update(context.Background(), got); err != nil {
		t.Fatal(err)
	}
	before := lab.nncp("net-w1").GetGeneration()
	lab.reconcile()
	if lab.nncp("net-w1").GetGeneration() == before || lab.nncp("net-cp1").GetGeneration() != generation {
		t.Error("after the spec changed, the worker is not the node that is taken")
	}
}

// Confirm or revert: a change with a timeout that nobody confirms is
// undone once the deadline passes: a new object goes, a changed one gets
// its last confirmed spec back; a confirmed one stays.
func TestNetwork_ConfirmOrRevert(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	lab.reports("net-w1", plainNode())
	ctx := context.Background()

	// A new bridge, never confirmed: deleted.
	fresh := testBridge("brnew", nics("ens19"))
	fresh.Annotations = map[string]string{k4allv1alpha1.NetworkConfirmTimeoutAnnotation: "2m"}
	lab.create(&fresh)
	lab.reconcile()
	if c := lab.bridge("brnew").Status.Confirmation; c == nil || c.State != confirmationWaiting || c.Deadline != nil {
		t.Fatalf("while the change travels: %+v", c)
	}
	lab.enacts("net-w1", "Available", "")
	if requeue := lab.reconcile(); requeue <= 0 || requeue > 2*time.Minute {
		t.Errorf("no reconcile at the deadline: %s", requeue)
	}
	if c := lab.bridge("brnew").Status.Confirmation; c == nil || c.Deadline == nil || !c.Deadline.Time.Equal(lab.now.Add(2*time.Minute)) {
		t.Fatalf("on the node: %+v", c)
	}
	lab.now = lab.now.Add(3 * time.Minute)
	lab.reconcile()
	lab.reconcile()
	err := lab.c.Get(ctx, types.NamespacedName{Name: "brnew"}, &k4allv1alpha1.NetworkBridge{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("the bridge nobody confirmed is still there: %v", err)
	}

	// A bridge made without a timeout is confirmed at once.
	kept := testBridge("brkept", nics("ens19"))
	lab.create(&kept)
	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	lab.reconcile()
	b := lab.bridge("brkept")
	if b.Annotations[k4allv1alpha1.NetworkLastConfirmedSpecAnnotation] == "" || b.Status.Confirmation != nil {
		t.Fatalf("a change without a timeout: annotations %v, confirmation %+v", b.Annotations, b.Status.Confirmation)
	}

	// Its change with a timeout, not confirmed: the spec goes back.
	mtu := int32(9000)
	b.Spec.MTU = &mtu
	b.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation] = "1m"
	if err := lab.c.Update(ctx, b); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	lab.reconcile()
	lab.now = lab.now.Add(2 * time.Minute)
	lab.reconcile()
	b = lab.bridge("brkept")
	if b.Spec.MTU != nil || b.Status.Confirmation == nil || b.Status.Confirmation.State != confirmationReverted {
		t.Fatalf("after the deadline: mtu %v, confirmation %+v", b.Spec.MTU, b.Status.Confirmation)
	}
	if _, has := b.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation]; has {
		t.Error("the timeout stays after the revert")
	}
	lab.reconcile()
	if c := lab.bridge("brkept").Status.Confirmation; c == nil || c.State != confirmationReverted {
		t.Errorf("the status forgot the revert: %+v", c)
	}

	// The same change, confirmed in time: it stays.
	b = lab.bridge("brkept")
	b.Spec.MTU = &mtu
	b.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation] = "1m"
	if err := lab.c.Update(ctx, b); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	lab.reconcile()
	b = lab.bridge("brkept")
	if c := b.Status.Confirmation; c == nil || c.State != confirmationWaiting || c.Generation != b.Generation {
		t.Fatalf("waiting for the confirmation: %+v", c)
	}
	b.Annotations[k4allv1alpha1.NetworkConfirmedGenerationAnnotation] = strconv.FormatInt(b.Generation, 10)
	if err := lab.c.Update(ctx, b); err != nil {
		t.Fatal(err)
	}
	lab.now = lab.now.Add(5 * time.Minute)
	lab.reconcile()
	b = lab.bridge("brkept")
	if b.Spec.MTU == nil || b.Status.Confirmation.State != confirmationConfirmed {
		t.Errorf("a confirmed change: mtu %v, confirmation %+v", b.Spec.MTU, b.Status.Confirmation)
	}
	if _, has := b.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation]; has {
		t.Error("the timeout stays after the confirmation")
	}
}

// Networks: a node port on its bridge, attachments once Multus is there,
// and the finalizers: a bridge with a network on it stays, a deleted
// network takes its port and its attachments with it.
func TestNetwork_NetworksAttachmentsAndFinalizers(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	lab.reports("net-w1", plainNode())
	ctx := context.Background()
	b := testBridge("brlab", nics("ens19"))
	lab.create(&b)
	n := testNetwork("storage-replication", "brlab", 7, staticAccess("net-w1", "192.168.77.10/24"))
	n.Spec.WorkloadAccess = &k4allv1alpha1.NetworkWorkloadAccess{Enabled: true}
	lab.create(&n)

	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	// nmstate made the bridge and the port.
	name := networkInterfaceName("storage-replication")
	nic := ethernet("ens19", off, off)
	nic["controller"] = "brlab"
	bridged := plainNode(ovsBridgeIface("brlab", "up", "ens19", name), ovsInternal(name, "up", static4("192.168.77.10")))
	bridged.current["interfaces"].([]interface{})[1] = nic
	bridged.current["interfaces"].([]interface{})[3].(map[string]interface{})["bridge"].(map[string]interface{})["port"].([]interface{})[1].(map[string]interface{})["vlan"] =
		map[string]interface{}{"mode": "access", "tag": int64(7)}
	lab.reports("net-w1", bridged)
	lab.reconcile()

	got := lab.network("storage-replication")
	if got.Status.InterfaceName != name || len(name) > 15 {
		t.Errorf("interfaceName = %q", got.Status.InterfaceName)
	}
	if len(got.Status.Nodes) != 1 || got.Status.Nodes[0].Phase != k4allv1alpha1.NetworkPhaseReady || got.Status.Nodes[0].Address != "192.168.77.10/24" {
		t.Errorf("nodes = %+v", got.Status.Nodes)
	}
	// Multus is not there: workload access waits, the nodes' side is done.
	if got.Status.Phase != k4allv1alpha1.NetworkPhasePending || !strings.Contains(got.Status.Message, "NetworkAttachmentDefinition API") {
		t.Errorf("without Multus: %s, %q", got.Status.Phase, got.Status.Message)
	}

	serveCRDs(t, "multus.yaml")
	lab.c = envtestClient(t)
	lab.r.Client, lab.r.APIReader = lab.c, lab.c
	lab.reconcile()
	nad := &unstructured.Unstructured{}
	nad.SetGroupVersionKind(nadGVK)
	if err := lab.c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "storage-replication"}, nad); err != nil {
		t.Fatalf("the attachment: %v", err)
	}
	config, _, _ := unstructured.NestedString(nad.Object, "spec", "config")
	if config != `{"bridge":"brlab","cniVersion":"0.4.0","type":"ovs","vlan":7}` ||
		nad.GetAnnotations()[nadResourceAnnotation] != "ovs-cni.network.kubevirt.io/brlab" {
		t.Errorf("attachment config %s, annotations %v", config, nad.GetAnnotations())
	}
	got = lab.network("storage-replication")
	if got.Status.Phase != k4allv1alpha1.NetworkPhaseReady || len(got.Status.Attachments) != 1 {
		t.Errorf("with Multus: %s, %+v", got.Status.Phase, got.Status.Attachments)
	}

	// The bridge is asked to go while the network is on it: it stays.
	if err := lab.c.Delete(ctx, lab.bridge("brlab")); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	held := lab.bridge("brlab")
	if !strings.Contains(held.Status.Message, "it has the networks storage-replication on it") {
		t.Errorf("a bridge with a network on it: %q", held.Status.Message)
	}
	if ports, _, _ := unstructured.NestedSlice(lab.nncp("net-w1").Object, "spec", "desiredState", "interfaces"); len(ports) != 3 {
		t.Errorf("the NNCP lost the bridge: %v", ports)
	}

	// The network goes: its port is removed from the node, then both go.
	if err := lab.c.Delete(ctx, got); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	if err := lab.c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "storage-replication"}, nad); !apierrors.IsNotFound(err) {
		t.Errorf("the attachment of a deleted network: %v", err)
	}
	ifaces, _, _ := unstructured.NestedSlice(lab.nncp("net-w1").Object, "spec", "desiredState", "interfaces")
	absent := 0
	for _, i := range ifaces {
		if i.(map[string]interface{})["state"] == nmstateAbsent {
			absent++
		}
	}
	if absent != 2 {
		t.Errorf("the NNCP removes %d interfaces, want the bridge and the port: %v", absent, ifaces)
	}
	if n := lab.network("storage-replication"); len(n.Finalizers) == 0 {
		t.Error("the network was let go before its port left the node")
	}
	lab.enacts("net-w1", "Available", "")
	lab.reports("net-w1", plainNode())
	lab.reconcile()
	lab.reconcile()
	if err := lab.c.Get(ctx, types.NamespacedName{Name: "storage-replication"}, &k4allv1alpha1.ClusterNetwork{}); !apierrors.IsNotFound(err) {
		t.Errorf("the deleted network is still there: %v", err)
	}
	if err := lab.c.Get(ctx, types.NamespacedName{Name: "brlab"}, &k4allv1alpha1.NetworkBridge{}); !apierrors.IsNotFound(err) {
		t.Errorf("the deleted bridge is still there: %v", err)
	}
	if lab.nncp("net-w1") != nil {
		t.Error("the NNCP stays with nothing left to say")
	}
}

// A cluster without nmstate: the operator runs, and the status says what
// is missing.
func TestNetwork_WithoutNmstate(t *testing.T) {
	lab := newNetworkLab(t, false, labNode("net-w1", false))
	b := testBridge("brlab", nics("ens19"))
	lab.create(&b)
	lab.reconcile()
	got := lab.bridge("brlab")
	if got.Status.Phase != k4allv1alpha1.NetworkPhasePending || !strings.Contains(bridgeNode(got, "net-w1").Message, "nmstate is not installed") {
		t.Errorf("status = %+v", got.Status)
	}
	// Deleted again, it is let go: nothing of it is on any node.
	if err := lab.c.Delete(context.Background(), got); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	if err := lab.c.Get(context.Background(), types.NamespacedName{Name: "brlab"}, &k4allv1alpha1.NetworkBridge{}); !apierrors.IsNotFound(err) {
		t.Errorf("the bridge is held on a cluster without nmstate: %v", err)
	}
}

// bridgedNode is plainNode once nmstate made the bridge on ens19, with
// the interface port of a network on it at address.
func bridgedNode(bridge, port, address string) *networkState {
	nic := ethernet("ens19", off, off)
	nic["controller"] = bridge
	state := plainNode(ovsBridgeIface(bridge, "up", "ens19", port), ovsInternal(port, "up", static4(address)))
	state.current["interfaces"].([]interface{})[1] = nic
	return state
}

// absentIn are the interfaces a node's NNCP removes, as kind/name.
func absentIn(nncp *unstructured.Unstructured) []string {
	ifaces, _, _ := unstructured.NestedSlice(nncp.Object, "spec", "desiredState", "interfaces")
	var out []string
	for _, i := range ifaces {
		if iface := i.(map[string]interface{}); iface["state"] == nmstateAbsent {
			out = append(out, ifaceKey(iface["type"].(string), iface["name"].(string)))
		}
	}
	return out
}

func networkNode(n *k4allv1alpha1.ClusterNetwork, node string) k4allv1alpha1.NetworkNodeStatus {
	for _, s := range n.Status.Nodes {
		if s.Name == node {
			return s
		}
	}
	return k4allv1alpha1.NetworkNodeStatus{}
}

// A node that leaves a bridge's nodeSelector has the bridge and the
// networks' interfaces on it removed, through its NNCP; the status says
// so while they go, and Skipped once they are gone. The chosen node keeps
// its NNCP untouched.
//
//nolint:gocyclo // one scenario, step by step
func TestNetwork_NodeLeavesTheSelection(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-w2", false))
	ctx := context.Background()
	lab.reports("net-w1", plainNode())
	lab.reports("net-w2", plainNode())
	b := testBridge("brlab", nics("ens19"))
	lab.create(&b)
	n := testNetwork("stor", "brlab", 7, staticAccess("net-w1", "192.168.77.11/24", "net-w2", "192.168.77.12/24"))
	lab.create(&n)

	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	lab.reports("net-w1", bridgedNode("brlab", "stor", "192.168.77.11"))
	lab.reconcile()
	lab.enacts("net-w2", "Available", "")
	lab.reports("net-w2", bridgedNode("brlab", "stor", "192.168.77.12"))
	lab.reconcile()
	if got := lab.bridge("brlab"); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady || bridgeNode(got, "net-w2").Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Fatalf("before: %+v", got.Status)
	}

	// The console keeps net-w1 only.
	got := lab.bridge("brlab")
	got.Spec.NodeSelector = hostnameIn("net-w1")
	if err := lab.c.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	w1Generation := lab.nncp("net-w1").GetGeneration()
	lab.reconcile()
	if absent := absentIn(lab.nncp("net-w2")); !slices.Contains(absent, "ovs-bridge/brlab") || !slices.Contains(absent, "ovs-interface/stor") {
		t.Errorf("net-w2's NNCP removes %v, want the bridge and the network's interface", absent)
	}
	if lab.nncp("net-w1").GetGeneration() != w1Generation {
		t.Error("net-w1, still chosen, got its NNCP written again")
	}
	got = lab.bridge("brlab")
	w2 := bridgeNode(got, "net-w2")
	if got.Status.Phase != k4allv1alpha1.NetworkPhaseApplying || w2.Phase != k4allv1alpha1.NetworkPhaseApplying ||
		!strings.Contains(w2.Message, "outside the nodeSelector: being removed") || bridgeNode(got, "net-w1").Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("while net-w2 loses the bridge: %+v", got.Status)
	}
	if s := networkNode(lab.network("stor"), "net-w2"); s.Phase != k4allv1alpha1.NetworkPhaseApplying ||
		!strings.Contains(s.Message, "the bridge brlab is not on this node; its interface is being removed") {
		t.Errorf("the network on net-w2 while it goes: %+v", s)
	}

	// nmstate removed them: Skipped, and the NNCP has nothing left to say.
	lab.enacts("net-w2", "Available", "")
	lab.reports("net-w2", plainNode())
	lab.reconcile()
	got = lab.bridge("brlab")
	if got.Status.Phase != k4allv1alpha1.NetworkPhaseReady || bridgeNode(got, "net-w2").Phase != k4allv1alpha1.NetworkPhaseSkipped ||
		got.Status.Message != "ready on 1 of 1 nodes" {
		t.Errorf("once net-w2 has no bridge: %+v", got.Status)
	}
	if s := networkNode(lab.network("stor"), "net-w2"); s.Phase != k4allv1alpha1.NetworkPhaseSkipped {
		t.Errorf("the network on net-w2 once gone: %+v", s)
	}
	if lab.nncp("net-w2") != nil {
		t.Error("net-w2's NNCP stays with nothing left to say")
	}
}

// A nodeSelector that is not valid (the CRD's schema lets it through)
// fails the bridge: its phase and its Ready condition say why, and its
// networks wait for it. Fixed, the bridge goes to its nodes.
func TestNetwork_InvalidNodeSelector(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	ctx := context.Background()
	lab.reports("net-w1", plainNode())
	b := testBridge("brlab", nics("ens19"))
	b.Spec.NodeSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
		{Key: corev1.LabelHostname, Operator: "Bogus", Values: []string{"net-w1"}}}}
	lab.create(&b)
	n := testNetwork("stor", "brlab", 7, staticAccess("net-w1", "192.168.77.11/24"))
	lab.create(&n)

	lab.reconcile()
	got := lab.bridge("brlab")
	ready := meta.FindStatusCondition(got.Status.Conditions, "Ready")
	if got.Status.Phase != k4allv1alpha1.NetworkPhaseFailed ||
		!strings.HasPrefix(got.Status.Message, "the nodeSelector is not valid: ") || !strings.Contains(got.Status.Message, "Bogus") ||
		ready == nil || ready.Status != metav1.ConditionFalse || ready.Reason != k4allv1alpha1.NetworkPhaseFailed || ready.Message != got.Status.Message {
		t.Errorf("status = %+v", got.Status)
	}
	if s := networkNode(lab.network("stor"), "net-w1"); s.Phase != k4allv1alpha1.NetworkPhasePending ||
		!strings.Contains(s.Message, "the nodeSelector is not valid") {
		t.Errorf("the network on the node: %+v", s)
	}
	if lab.nncp("net-w1") != nil {
		t.Error("a bridge with an invalid nodeSelector reached a node")
	}

	got.Spec.NodeSelector = hostnameIn("net-w1")
	if err := lab.c.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	if got := lab.bridge("brlab"); got.Status.Phase != k4allv1alpha1.NetworkPhaseApplying || lab.nncp("net-w1") == nil {
		t.Errorf("once fixed: %+v", got.Status)
	}
}

// While a bridge that carries the node's address is removed from a node
// that left its selection, its status still says it carries it: Cilium
// keeps it among its devices until it is gone.
func TestNetworkStatus_LeavingCarryingBridgeStillCarries(t *testing.T) {
	b := testBridge(labBridge, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})
	b.Spec.NodeSelector = hostnameIn("another")
	node := planNode{name: "n1", kind: "worker", state: carryingNode(), made: []string{"ovs-bridge/br0", "ovs-interface/br0"},
		labels: map[string]string{corev1.LabelHostname: "n1"}}
	v := networkView{world: &networkWorld{nmstate: true, states: map[string]*networkState{"n1": node.state}},
		plan:     planNetwork([]k4allv1alpha1.NetworkBridge{b}, nil, []planNode{node}),
		decision: rolloutDecision{nodes: map[string]rolloutStep{"n1": {step: rolloutApplying}}}}
	entry, moving := v.bridgeOn(labBridge, "n1")
	if entry.Phase != k4allv1alpha1.NetworkPhaseApplying || !entry.CarriesNodeAddress || !moving ||
		!strings.HasPrefix(entry.Message, "outside the nodeSelector: being removed") {
		t.Errorf("while it goes: %+v, moving %v", entry, moving)
	}

	// A bridge with no single uplink to give the addresses back to stays,
	// and still carries them.
	stuck := carryingNode()
	ifaces := stuck.current["interfaces"].([]interface{})
	ifaces[0], ifaces[2] = ethernet(labNIC, off, off), ovsBridgeIface(labBridge, "up", labBridge)
	node.state = stuck
	v.world.states["n1"], v.plan = node.state, planNetwork([]k4allv1alpha1.NetworkBridge{b}, nil, []planNode{node})
	if entry, moving = v.bridgeOn(labBridge, "n1"); entry.Phase != k4allv1alpha1.NetworkPhaseFailed || !entry.CarriesNodeAddress || moving ||
		!strings.Contains(entry.Message, "no single uplink") {
		t.Errorf("stuck: %+v, moving %v", entry, moving)
	}

	node.state = plainNode()
	v.world.states["n1"], v.plan = node.state, planNetwork([]k4allv1alpha1.NetworkBridge{b}, nil, []planNode{node})
	if entry, moving = v.bridgeOn(labBridge, "n1"); entry.Phase != k4allv1alpha1.NetworkPhaseSkipped || entry.CarriesNodeAddress || moving {
		t.Errorf("once gone: %+v, moving %v", entry, moving)
	}
}
