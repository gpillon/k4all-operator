package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/events"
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
		// A slow runner needs more than half a minute for many CRDs at once.
		err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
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
	lab.r = &NetworkReconciler{Client: announcedClient{Client: lab.c, lab: lab}, APIReader: lab.c, Now: func() time.Time { return lab.now }}
	ctx := context.Background()
	for _, n := range nodes {
		if err := lab.c.Create(ctx, n); err != nil {
			t.Fatalf("create node %s: %v", n.Name, err)
		}
		lab.setReady(n.Name, true)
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

// announcedClient is the reconciler's client in a lab. Before it changes a
// node's network (it writes the node's NNCP, or restarts its Cilium agent for
// a bridge that waits for it), some bridge or network says Applying already:
// that is what an upgrade reads, the operator's and the one a node starts by
// itself. So every test of a lab checks it.
type announcedClient struct {
	client.Client
	lab *networkLab
}

func (c announcedClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	c.changes(obj)
	return c.Client.Create(ctx, obj, opts...)
}

func (c announcedClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	c.changes(obj)
	return c.Client.Update(ctx, obj, opts...)
}

func (c announcedClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if pod, ok := obj.(*corev1.Pod); ok && pod.Labels["k8s-app"] == ciliumCNI {
		c.lab.t.Helper()
		bridges := &k4allv1alpha1.NetworkBridgeList{}
		if err := c.lab.c.List(ctx, bridges); err != nil {
			c.lab.t.Fatal(err)
		}
		for i := range bridges.Items {
			if s := bridgeNode(&bridges.Items[i], pod.Spec.NodeName); s.Reason == k4allv1alpha1.NetworkReasonWaitsForCilium {
				c.lab.t.Errorf("the Cilium agent of %s restarts, and the bridge %s says of it: %+v", pod.Spec.NodeName, bridges.Items[i].Name, s)
			}
		}
	}
	return c.Client.Delete(ctx, obj, opts...)
}

func (c announcedClient) changes(obj client.Object) {
	c.lab.t.Helper()
	if obj.GetObjectKind().GroupVersionKind() != nncpGVK {
		return
	}
	if applying, objects := c.lab.applying(); objects > 0 && applying == 0 {
		c.lab.t.Errorf("the NNCP %s is written, and none of the %d bridges and networks says Applying", obj.GetName(), objects)
	}
}

// applying is how many of the lab's bridges and networks say Applying, of
// how many there are.
func (l *networkLab) applying() (applying, objects int) {
	l.t.Helper()
	bridges, networks := &k4allv1alpha1.NetworkBridgeList{}, &k4allv1alpha1.ClusterNetworkList{}
	if err := l.c.List(context.Background(), bridges); err != nil {
		l.t.Fatal(err)
	}
	if err := l.c.List(context.Background(), networks); err != nil {
		l.t.Fatal(err)
	}
	for _, o := range networkObjects(bridges.Items, networks.Items) {
		objects++
		if o.Phase == k4allv1alpha1.NetworkPhaseApplying {
			applying++
		}
	}
	return applying, objects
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

// setReady plays the kubelet: the node's Ready condition, which changed at
// the lab's now.
func (l *networkLab) setReady(name string, ready bool) {
	l.t.Helper()
	setNodeReady(l.t, l.c, name, ready, l.now)
}

// setNodeReady sets a node's Ready condition, as from at.
func setNodeReady(t *testing.T, c client.Client, name string, ready bool, at time.Time) {
	t.Helper()
	ctx := context.Background()
	node := &corev1.Node{}
	if err := c.Get(ctx, types.NamespacedName{Name: name}, node); err != nil {
		t.Fatalf("node %s: %v", name, err)
	}
	status := corev1.ConditionTrue
	if !ready {
		status = corev1.ConditionFalse
	}
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status,
		LastTransitionTime: metav1.NewTime(at)}}
	if err := c.Status().Update(ctx, node); err != nil {
		t.Fatalf("node %s status: %v", name, err)
	}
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
		bridgeNode(got, "net-cp1").Phase != k4allv1alpha1.NetworkPhasePending || bridgeNode(got, "net-w1").Bond != labBond {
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
	unconfirmedBridgeIsDeleted(t, lab)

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
	mtu := int32(9000)
	unconfirmedChangeGoesBack(t, lab, b, mtu)
	confirmedChangeStays(t, lab, mtu)
}

// unconfirmedBridgeIsDeleted: a new bridge, never confirmed, is deleted.
func unconfirmedBridgeIsDeleted(t *testing.T, lab *networkLab) {
	t.Helper()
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
	err := lab.c.Get(context.Background(), types.NamespacedName{Name: "brnew"}, &k4allv1alpha1.NetworkBridge{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("the bridge nobody confirmed is still there: %v", err)
	}
}

// unconfirmedChangeGoesBack: a change of b with a timeout, not confirmed:
// the spec goes back, Reverting until the node has it again.
func unconfirmedChangeGoesBack(t *testing.T, lab *networkLab, b *k4allv1alpha1.NetworkBridge, mtu int32) {
	t.Helper()
	b.Spec.MTU = &mtu
	b.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation] = "1m"
	if err := lab.c.Update(context.Background(), b); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	lab.reconcile()
	lab.now = lab.now.Add(2 * time.Minute)
	lab.reconcile()
	b = lab.bridge("brkept")
	if b.Spec.MTU != nil || b.Status.Confirmation == nil || b.Status.Confirmation.State != confirmationReverting {
		t.Fatalf("after the deadline: mtu %v, confirmation %+v", b.Spec.MTU, b.Status.Confirmation)
	}
	if _, has := b.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation]; has {
		t.Error("the timeout stays after the revert")
	}
	// Reverting until the node has the spec of before again.
	lab.reconcile()
	if c := lab.bridge("brkept").Status.Confirmation; c == nil || c.State != confirmationReverting ||
		!strings.Contains(c.Message, "; not on every node yet: ") {
		t.Errorf("while the node is taken back: %+v", c)
	}
	lab.enacts("net-w1", "Available", "")
	lab.reconcile()
	if c := lab.bridge("brkept").Status.Confirmation; c == nil || c.State != confirmationReverted ||
		!strings.HasSuffix(c.Message, "; the nodes have the last confirmed configuration again") {
		t.Errorf("the node has the spec of before: %+v", c)
	}
	lab.reconcile()
	if c := lab.bridge("brkept").Status.Confirmation; c == nil || c.State != confirmationReverted {
		t.Errorf("the status forgot the revert: %+v", c)
	}
}

// confirmedChangeStays: the same change, confirmed in time, stays.
func confirmedChangeStays(t *testing.T, lab *networkLab, mtu int32) {
	t.Helper()
	b := lab.bridge("brkept")
	b.Spec.MTU = &mtu
	b.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation] = "1m"
	if err := lab.c.Update(context.Background(), b); err != nil {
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
	if err := lab.c.Update(context.Background(), b); err != nil {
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
	// Multus is not there: workload access waits, the nodes' side is done,
	// and an upgrade does not wait for it.
	if got.Status.Phase != k4allv1alpha1.NetworkPhaseFailed || !strings.Contains(got.Status.Message, "NetworkAttachmentDefinition API") ||
		lab.upgradeWaits() != "" {
		t.Errorf("without Multus: %s, %q; an upgrade waits: %q", got.Status.Phase, got.Status.Message, lab.upgradeWaits())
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

// bridgedNode is plainNode once nmstate made the bridge brlab on ens19,
// with the interface of the network stor on it at address.
func bridgedNode(address string) *networkState {
	nic := ethernet("ens19", off, off)
	nic["controller"] = labBrlab
	state := plainNode(ovsBridgeIface(labBrlab, "up", "ens19", "stor"), ovsInternal("stor", "up", static4(address)))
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
func TestNetwork_NodeLeavesTheSelection(t *testing.T) {
	lab := storageNetworkLab(t)
	ctx := context.Background()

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
	nodeLosesTheBridge(t, lab)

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

// storageNetworkLab is a lab of two nodes with the bridge brlab and the
// network stor on it, Ready.
func storageNetworkLab(t *testing.T) *networkLab {
	t.Helper()
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-w2", false))
	lab.reports("net-w1", plainNode())
	lab.reports("net-w2", plainNode())
	b := testBridge("brlab", nics("ens19"))
	lab.create(&b)
	n := testNetwork("stor", "brlab", 7, staticAccess("net-w1", "192.168.77.11/24", "net-w2", "192.168.77.12/24"))
	lab.create(&n)

	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	lab.reports("net-w1", bridgedNode("192.168.77.11"))
	lab.reconcile()
	lab.enacts("net-w2", "Available", "")
	lab.reports("net-w2", bridgedNode("192.168.77.12"))
	lab.reconcile()
	if got := lab.bridge("brlab"); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady || bridgeNode(got, "net-w2").Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Fatalf("before: %+v", got.Status)
	}
	return lab
}

// nodeLosesTheBridge: while nmstate removes the bridge and the network from
// net-w2, which left the bridge's nodeSelector.
func nodeLosesTheBridge(t *testing.T, lab *networkLab) {
	t.Helper()
	got := lab.bridge("brlab")
	w2 := bridgeNode(got, "net-w2")
	if got.Status.Phase != k4allv1alpha1.NetworkPhaseApplying || w2.Phase != k4allv1alpha1.NetworkPhaseApplying ||
		!strings.Contains(w2.Message, "outside the nodeSelector: being removed") || bridgeNode(got, "net-w1").Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("while net-w2 loses the bridge: %+v", got.Status)
	}
	// A console tells a node that leaves from its reason, not its message.
	if w2.Reason != k4allv1alpha1.NetworkReasonOutsideSelector || bridgeNode(got, "net-w1").Reason != "" {
		t.Errorf("the reasons while net-w2 loses the bridge: %+v", got.Status.Nodes)
	}
	if s := networkNode(lab.network("stor"), "net-w2"); s.Phase != k4allv1alpha1.NetworkPhaseApplying ||
		s.Reason != k4allv1alpha1.NetworkReasonOutsideSelector ||
		!strings.Contains(s.Message, "the bridge brlab is not on this node; its interface is being removed") {
		t.Errorf("the network on net-w2 while it goes: %+v", s)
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
	if s := networkNode(lab.network("stor"), "net-w1"); s.Phase != k4allv1alpha1.NetworkPhaseFailed ||
		!strings.HasPrefix(s.Message, "the bridge brlab on this node: the nodeSelector is not valid") {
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

	// A node nmstate does not report (any more) keeps what the status said:
	// nobody saw the bridge give the addresses back.
	delete(v.world.states, "n1")
	if entry, _ = v.bridgeRemoval(labBridge, "n1", k4allv1alpha1.NetworkReasonRemoving); entry.CarriesNodeAddress {
		t.Errorf("not reported, and never said to carry: %+v", entry)
	}
	said := b
	said.Status.Nodes = []k4allv1alpha1.BridgeNodeStatus{{Name: "n0"}, {Name: "n1", CarriesNodeAddress: true}}
	v.world.bridges = []k4allv1alpha1.NetworkBridge{testBridge("other", nics("ens19")), said}
	if entry, _ = v.bridgeRemoval(labBridge, "n1", k4allv1alpha1.NetworkReasonRemoving); !entry.CarriesNodeAddress {
		t.Errorf("not reported, and said to carry: %+v", entry)
	}
	if entry, _ = v.bridgeRemoval(labBridge, "n0", k4allv1alpha1.NetworkReasonRemoving); entry.CarriesNodeAddress {
		t.Errorf("not reported, and said not to carry: %+v", entry)
	}
}

// generations are the generations of the nodes' NNCPs: an NNCP written
// again has a new one.
func (l *networkLab) generations(nodes ...string) map[string]int64 {
	l.t.Helper()
	out := map[string]int64{}
	for _, node := range nodes {
		if nncp := l.nncp(node); nncp != nil {
			out[node] = nncp.GetGeneration()
		}
	}
	return out
}

// untouched fails the test when a node's NNCP was written again, deleted,
// or removes anything.
func (l *networkLab) untouched(step string, before map[string]int64) {
	l.t.Helper()
	for node, generation := range before {
		nncp := l.nncp(node)
		switch {
		case nncp == nil:
			l.t.Errorf("%s: the NNCP of %s was deleted", step, node)
		case nncp.GetGeneration() != generation:
			l.t.Errorf("%s: the NNCP of %s was written again: it removes %v", step, node, absentIn(nncp))
		case len(absentIn(nncp)) > 0:
			l.t.Errorf("%s: the NNCP of %s removes %v", step, node, absentIn(nncp))
		}
	}
}

func (l *networkLab) update(obj client.Object) {
	l.t.Helper()
	if err := l.c.Update(context.Background(), obj); err != nil {
		l.t.Fatalf("update %s: %v", obj.GetName(), err)
	}
}

// bridgeOnly is plainNode once nmstate made the bridge brlab on ens19,
// alone.
func bridgeOnly() *networkState {
	nic := ethernet("ens19", off, off)
	nic["controller"] = labBrlab
	state := plainNode(ovsBridgeIface(labBrlab, "up", "ens19"))
	state.current["interfaces"].([]interface{})[1] = nic
	return state
}

// A change of a bridge or of a network that the operator cannot plan (a
// NIC the node does not have, a nodeSelector that is not valid, an address
// that is none) changes nothing on the nodes that have them: their NNCPs
// are not written again, and the status says why and that the nodes keep
// what they have. Fixed, everything is Ready again, still without a write.
func TestNetwork_UnplannableChangeChangesNothing(t *testing.T) {
	lab := storageNetworkLab(t)
	before := lab.generations("net-w1", "net-w2")
	unplannableUplink(t, lab, before)
	unplannableSelector(t, lab, before)
	unplannableAddress(t, lab, before)

	// A subnet that is none: the whole network fails.
	net := lab.network("stor")
	net.Spec.NodeAccess = staticAccess("net-w1", "192.168.77.11/24", "net-w2", "192.168.77.12/24")
	net.Spec.CIDR = "192.168.77.0"
	lab.update(net)
	lab.reconcile()
	lab.untouched("a subnet that is none", before)
	if got := lab.network("stor"); got.Status.Phase != k4allv1alpha1.NetworkPhaseFailed ||
		!strings.Contains(got.Status.Message, "is not a subnet") || !strings.HasSuffix(got.Status.Message, "; the nodes keep their current configuration") {
		t.Errorf("the network: %s, %q", got.Status.Phase, got.Status.Message)
	}

	// All fixed: Ready again, and still nothing written.
	net = lab.network("stor")
	net.Spec.CIDR = ""
	lab.update(net)
	lab.reconcile()
	lab.untouched("all fixed", before)
	if got, net := lab.bridge("brlab"), lab.network("stor"); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady ||
		net.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("fixed: bridge %s %q, network %s %q", got.Status.Phase, got.Status.Message, net.Status.Phase, net.Status.Message)
	}
}

// unplannableUplink: a typo in the uplink.
func unplannableUplink(t *testing.T, lab *networkLab, before map[string]int64) {
	t.Helper()
	got := lab.bridge("brlab")
	got.Spec.Uplink = nics("ens91")
	lab.update(got)
	lab.reconcile()
	lab.untouched("an uplink NIC no node has", before)
	got = lab.bridge("brlab")
	for _, node := range []string{"net-w1", "net-w2"} {
		if s := bridgeNode(got, node); s.Phase != k4allv1alpha1.NetworkPhaseFailed ||
			s.Message != "the node has no interface named ens91; "+keptNote || !slices.Equal(s.Uplink, []string{"ens19"}) {
			t.Errorf("the bridge on %s: %+v", node, s)
		}
		if s := networkNode(lab.network("stor"), node); s.Phase != k4allv1alpha1.NetworkPhaseFailed || s.Reason != k4allv1alpha1.NetworkReasonKeepsCurrent ||
			s.Message != "the bridge brlab on this node: the node has no interface named ens91; "+keptNote {
			t.Errorf("the network on %s: %+v", node, s)
		}
	}
	if got.Status.Phase != k4allv1alpha1.NetworkPhaseFailed {
		t.Errorf("the bridge: %s, %q", got.Status.Phase, got.Status.Message)
	}
}

// unplannableSelector: a nodeSelector that is not valid, after the uplink
// is fixed.
func unplannableSelector(t *testing.T, lab *networkLab, before map[string]int64) {
	t.Helper()
	got := lab.bridge("brlab")
	got.Spec.Uplink = nics("ens19")
	got.Spec.NodeSelector = hostnameIn()
	lab.update(got)
	lab.reconcile()
	lab.untouched("a nodeSelector that is not valid", before)
	got = lab.bridge("brlab")
	if got.Status.Phase != k4allv1alpha1.NetworkPhaseFailed || !strings.HasPrefix(got.Status.Message, "the nodeSelector is not valid: ") ||
		!strings.HasSuffix(got.Status.Message, "; the nodes keep their current configuration") {
		t.Errorf("the bridge: %s, %q", got.Status.Phase, got.Status.Message)
	}
}

// unplannableAddress: the selector fixed, an address that is none for one
// node.
func unplannableAddress(t *testing.T, lab *networkLab, before map[string]int64) {
	t.Helper()
	got := lab.bridge("brlab")
	got.Spec.NodeSelector = nil
	lab.update(got)
	net := lab.network("stor")
	net.Spec.NodeAccess = staticAccess("net-w1", "192.168.77.11/24", "net-w2", "192.168.77.12")
	lab.update(net)
	lab.reconcile()
	lab.untouched("an address that is none", before)
	if s := networkNode(lab.network("stor"), "net-w2"); s.Phase != k4allv1alpha1.NetworkPhaseFailed ||
		!strings.Contains(s.Message, "is not an address with its prefix length") || !strings.HasSuffix(s.Message, "; "+keptNote) ||
		s.Address != "192.168.77.12/24" {
		t.Errorf("the network on net-w2: %+v", s)
	}
	if got := lab.bridge("brlab"); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("the bridge, fixed: %s, %q", got.Status.Phase, got.Status.Message)
	}
}

// A bridge whose first apply is still running when an edit the operator
// cannot plan comes: once nmstate made it, it stays.
func TestNetwork_UnplannableEditWhileTheFirstApplyRuns(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	lab.reports("net-w1", plainNode())
	b := testBridge("brlab", nics("ens19"))
	lab.create(&b)
	lab.reconcile()
	if lab.nncp("net-w1") == nil {
		t.Fatal("no NNCP")
	}

	got := lab.bridge("brlab")
	got.Spec.Uplink = nics("ens91")
	lab.update(got)
	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	lab.reports("net-w1", bridgeOnly())
	before := lab.generations("net-w1")
	lab.reconcile()
	lab.reconcile()
	lab.untouched("after the first apply", before)
	if s := bridgeNode(lab.bridge("brlab"), "net-w1"); s.Phase != k4allv1alpha1.NetworkPhaseFailed ||
		s.Message != "the node has no interface named ens91; "+keptNote {
		t.Errorf("the bridge on the node: %+v", s)
	}
}

// An edit the operator cannot plan, made with a confirm timeout and not
// confirmed, is put back at the deadline; the node never changed.
func TestNetwork_UnplannableEditIsReverted(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	lab.reports("net-w1", plainNode())
	b := testBridge("brlab", nics("ens19"))
	lab.create(&b)
	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	lab.reports("net-w1", bridgeOnly())
	lab.reconcile()
	before := lab.generations("net-w1")

	got := lab.bridge("brlab")
	got.Spec.Uplink = nics("ens91")
	got.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation] = "1m"
	lab.update(got)
	lab.reconcile()
	got = lab.bridge("brlab")
	if c := got.Status.Confirmation; got.Status.Phase != k4allv1alpha1.NetworkPhaseFailed || c == nil ||
		c.State != confirmationWaiting || c.Deadline == nil {
		t.Fatalf("the failed edit: %s, confirmation %+v", got.Status.Phase, c)
	}
	lab.untouched("the failed edit", before)

	lab.now = lab.now.Add(networkRepairTimeout + time.Minute)
	lab.reconcile()
	got = lab.bridge("brlab")
	if got.Spec.Uplink == nil || !slices.Equal(got.Spec.Uplink.Interfaces, []string{"ens19"}) ||
		got.Status.Confirmation == nil || got.Status.Confirmation.State != confirmationReverting {
		t.Fatalf("after the deadline: uplink %+v, confirmation %+v", got.Spec.Uplink, got.Status.Confirmation)
	}
	lab.reconcile()
	lab.untouched("after the revert", before)
	if got := lab.bridge("brlab"); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady ||
		got.Status.Confirmation == nil || got.Status.Confirmation.State != confirmationReverted {
		t.Errorf("after the revert: %s, %q, confirmation %+v", got.Status.Phase, got.Status.Message, got.Status.Confirmation)
	}
}

// A network that fails as a whole keeps its NetworkAttachmentDefinitions:
// the VMs and pods on it keep their network.
func TestNetwork_FailedNetworkKeepsItsAttachments(t *testing.T) {
	serveCRDs(t, "multus.yaml")
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	lab.reports("net-w1", plainNode())
	ctx := context.Background()
	b := testBridge("brlab", nics("ens19"))
	lab.create(&b)
	n := testNetwork("vms", "brlab", 9, nil)
	n.Spec.WorkloadAccess = &k4allv1alpha1.NetworkWorkloadAccess{Enabled: true}
	lab.create(&n)
	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	lab.reports("net-w1", bridgeOnly())
	lab.reconcile()
	nad := &unstructured.Unstructured{}
	nad.SetGroupVersionKind(nadGVK)
	key := types.NamespacedName{Namespace: "default", Name: "vms"}
	if err := lab.c.Get(ctx, key, nad); err != nil {
		t.Fatalf("the attachment: %v", err)
	}
	config, _, _ := unstructured.NestedString(nad.Object, "spec", "config")

	got := lab.network("vms")
	got.Spec.CIDR = "10.9.0.0"
	lab.update(got)
	lab.reconcile()
	if got := lab.network("vms"); got.Status.Phase != k4allv1alpha1.NetworkPhaseFailed ||
		!strings.HasSuffix(got.Status.Message, "; its attachments stay as they are") ||
		len(got.Status.Attachments) != 1 || got.Status.Attachments[0].Name != "vms" {
		t.Errorf("the network: %s, %q, attachments %+v", got.Status.Phase, got.Status.Message, got.Status.Attachments)
	}
	kept := &unstructured.Unstructured{}
	kept.SetGroupVersionKind(nadGVK)
	if err := lab.c.Get(ctx, key, kept); err != nil {
		t.Fatalf("the attachment of the failed network: %v", err)
	}
	if now, _, _ := unstructured.NestedString(kept.Object, "spec", "config"); now != config {
		t.Errorf("the attachment changed: %s -> %s", config, now)
	}

	// Deleted, the network takes its attachment with it.
	if err := lab.c.Delete(ctx, lab.network("vms")); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	if err := lab.c.Get(ctx, key, &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "k8s.cni.cncf.io/v1", "kind": "NetworkAttachmentDefinition"}}); !apierrors.IsNotFound(err) {
		t.Errorf("the attachment of the deleted network: %v", err)
	}
}

// An edit the operator cannot plan, after nmstate failed the change before
// it on the node: the node's NNCP goes back to what the node has, and
// removes nothing.
func TestNetwork_UnplannableEditAfterAFailedApply(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	lab.reports("net-w1", plainNode())
	b := testBridge("brlab", nics("ens19"))
	lab.create(&b)
	lab.reconcile()
	first, _, _ := unstructured.NestedMap(lab.nncp("net-w1").Object, "spec", "desiredState")
	lab.enacts("net-w1", "Available", "")
	lab.reports("net-w1", bridgeOnly())
	lab.reconcile()

	got := lab.bridge("brlab")
	mtu := int32(9000)
	got.Spec.MTU = &mtu
	lab.update(got)
	lab.reconcile()
	lab.enacts("net-w1", "Failing", "error reconciling: failed runnig probes after network changes: rolling back desired state configuration")
	lab.reconcile()

	got = lab.bridge("brlab")
	got.Spec.Uplink = nics("ens91")
	lab.update(got)
	lab.reconcile()
	nncp := lab.nncp("net-w1")
	if desired, _, _ := unstructured.NestedMap(nncp.Object, "spec", "desiredState"); !equality.Semantic.DeepEqual(desired, first) ||
		len(absentIn(nncp)) > 0 {
		t.Errorf("the NNCP after the edit: %v, want the first apply's %v", desired, first)
	}
	if s := bridgeNode(lab.bridge("brlab"), "net-w1"); s.Phase != k4allv1alpha1.NetworkPhaseFailed ||
		s.Message != "the node has no interface named ens91; "+keptNote {
		t.Errorf("the bridge on the node: %+v", s)
	}
	if got := lab.bridge("brlab"); got.Status.Phase != k4allv1alpha1.NetworkPhaseApplying || lab.upgradeWaits() == "" {
		t.Errorf("while nmstate works on it: %s (%s); an upgrade waits: %q", got.Status.Phase, got.Status.Message, lab.upgradeWaits())
	}
	lab.settled("while nmstate works on it")
	lab.enacts("net-w1", "Available", "")
	lab.reconcile()
	if got := lab.bridge("brlab"); got.Status.Phase != k4allv1alpha1.NetworkPhaseFailed || lab.upgradeWaits() != "" {
		t.Errorf("once it is applied: %s (%s); an upgrade waits: %q", got.Status.Phase, got.Status.Message, lab.upgradeWaits())
	}
}

// A change with a confirm timeout fails, and an edit that k4all cannot plan
// comes after it: the change is on no node. While the node is written back
// there is nothing to confirm; then it is a change that cannot be made, with
// the time to repair it. It never says that it is there to be confirmed.
func TestNetwork_AnEditThatIsOnNoNodeIsNotThereToConfirm(t *testing.T) {
	const network, bridge = "vms", "brlab"
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	lab.reports("net-w1", plainNode())
	b := testBridge(bridge, nics("ens19"))
	lab.create(&b)
	n := testNetwork(network, bridge, 7, staticAccess("net-w1", "192.168.77.10/24"))
	lab.create(&n)
	state := plainNode()
	applied := func() {
		t.Helper()
		lab.enacts("net-w1", "Available", "")
		desired, _, _ := unstructured.NestedMap(lab.nncp("net-w1").Object, "spec", "desiredState")
		state = asReported(t, state, &nodePlan{desired: desired})
		lab.reports("net-w1", state)
		lab.reconcile()
	}
	lab.reconcile()
	applied()
	// Of each its confirmation, and an edit that nmstate fails and one that
	// k4all cannot plan.
	bridgeOf := func(edit func(b *k4allv1alpha1.NetworkBridge)) func() *k4allv1alpha1.NetworkConfirmation {
		return func() *k4allv1alpha1.NetworkConfirmation {
			got := lab.bridge(bridge)
			if edit != nil {
				edit(got)
				got.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation] = "2m"
				lab.update(got)
			}
			return got.Status.Confirmation
		}
	}
	networkOf := func(edit func(n *k4allv1alpha1.ClusterNetwork)) func() *k4allv1alpha1.NetworkConfirmation {
		return func() *k4allv1alpha1.NetworkConfirmation {
			got := lab.network(network)
			if edit != nil {
				edit(got)
				got.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation] = "2m"
				lab.update(got)
			}
			return got.Status.Confirmation
		}
	}
	for name, c := range map[string]struct {
		fails, cannot, is func() *k4allv1alpha1.NetworkConfirmation
		stopped           string
	}{
		"a network": {is: networkOf(nil), stopped: "the change cannot be made, and is on no node: ",
			fails:  networkOf(func(n *k4allv1alpha1.ClusterNetwork) { n.Spec.VLAN = ptrTo(int32(8)) }),
			cannot: networkOf(func(n *k4allv1alpha1.ClusterNetwork) { n.Spec.CIDR = "192.168.77.0/33" })},
		"a bridge": {is: bridgeOf(nil), stopped: "the change is on 0 of 1 nodes, and the rollout stopped at node net-w1: ",
			fails:  bridgeOf(func(b *k4allv1alpha1.NetworkBridge) { b.Spec.MTU = ptrTo(int32(9000)) }),
			cannot: bridgeOf(func(b *k4allv1alpha1.NetworkBridge) { b.Spec.Uplink = nics("ens91") })},
	} {
		t.Run(name, func(t *testing.T) {
			c.fails()
			lab.reconcile()
			lab.enacts("net-w1", "Failing", "it cannot")
			lab.reconcile()
			before := lab.generations("net-w1")
			c.cannot()
			lab.reconcile()
			if got := lab.generations("net-w1"); got["net-w1"] == before["net-w1"] || lab.upgradeWaits() == "" {
				t.Fatalf("the node is not written back, or an upgrade does not wait: %q", lab.upgradeWaits())
			}
			for range 3 {
				if got := c.is(); got == nil || got.State != confirmationWaiting || got.Deadline != nil || !strings.HasPrefix(got.Message, "the change is going to the nodes") {
					t.Fatalf("while the node is written back: %+v", got)
				}
				lab.now = lab.now.Add(2 * time.Minute)
				lab.reconcile()
			}
			applied()
			if got := c.is(); got == nil || got.Deadline == nil || !got.Deadline.Time.Equal(lab.now.Add(networkRepairTimeout)) || !strings.HasPrefix(got.Message, c.stopped) {
				t.Errorf("once it is written back: %+v", got)
			}
			lab.now = lab.now.Add(networkRepairTimeout)
			lab.reconcile()
			lab.reconcile()
			if got := c.is(); got.State != confirmationReverted {
				t.Errorf("nobody repaired it: %+v", got)
			}
		})
	}
}

// confirmTimeout is the annotation of a change to confirm within d.
func confirmTimeout(d string) map[string]string {
	return map[string]string{k4allv1alpha1.NetworkConfirmTimeoutAnnotation: d}
}

// A node that is not ready does not hold the others: the rollout passes it
// by, the bridge settles on the other nodes and the confirm deadline
// starts; once the node is back it gets the bridge.
func TestNetwork_NodeNotReadyDoesNotHoldTheRollout(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-w2", false), labNode("net-cp1", true))
	for _, node := range []string{"net-w1", "net-w2", "net-cp1"} {
		lab.reports(node, plainNode())
	}
	lab.setReady("net-w1", false)
	b := testBridge("brlab", nics("ens19"))
	b.Annotations = confirmTimeout("2m")
	lab.create(&b)

	lab.reconcile()
	if lab.nncp("net-w1") != nil || lab.nncp("net-w2") == nil {
		t.Fatalf("first step: NNCP of net-w1 %v, of net-w2 %v", lab.nncp("net-w1") != nil, lab.nncp("net-w2") != nil)
	}
	if s := bridgeNode(lab.bridge("brlab"), "net-w1"); s.Phase != k4allv1alpha1.NetworkPhasePending || s.Message != notReadyMessage ||
		s.Reason != k4allv1alpha1.NetworkReasonNotReady {
		t.Errorf("the bridge on the node that is not ready: %+v", s)
	}
	if s := bridgeNode(lab.bridge("brlab"), "net-cp1"); s.Reason != k4allv1alpha1.NetworkReasonWaitsForTurn {
		t.Errorf("the bridge on the node whose turn has not come: %+v", s)
	}
	lab.enacts("net-w2", "Available", "")
	lab.reconcile()
	lab.enacts("net-cp1", "Available", "")
	lab.reconcile()
	got := lab.bridge("brlab")
	if c := got.Status.Confirmation; c == nil || c.State != confirmationWaiting || c.Deadline == nil {
		t.Fatalf("the bridge is on every node that is there, and the deadline did not start: %+v (%s)", c, got.Status.Message)
	}
	if got.Status.Phase != k4allv1alpha1.NetworkPhasePending || !strings.Contains(got.Status.Message, "net-w1") {
		t.Errorf("the bridge: %s, %q", got.Status.Phase, got.Status.Message)
	}
	// An upgrade waits for a bridge that is on some nodes and not on one that
	// was passed by: the bridge's own message names the node and the two ways
	// out.
	for _, want := range []string{"2 of 3 nodes ready; node net-w1: the node is not ready", "an upgrade waits",
		"bring the node back", "remove its Node object when it is gone for good"} {
		if !strings.Contains(got.Status.Message, want) {
			t.Errorf("the message of a bridge with a node passed by lacks %q: %q", want, got.Status.Message)
		}
	}
	if !strings.HasSuffix(unreportedMessage, passedByWaysOut) || !strings.HasSuffix(notReadyMessage, passedByWaysOut) {
		t.Error("a node passed by does not say the ways out")
	}

	lab.setReady("net-w1", true)
	lab.reconcile()
	if lab.nncp("net-w1") == nil {
		t.Fatal("the node back did not get the bridge")
	}
}

// A node that stops answering while nmstate applies its change stops the
// rollout, as a failure does: the change may have cut it off. The bridge
// settles there, the time to repair it starts, and then the change goes.
// An apply nmstate never finishes on a ready node stops it too.
func TestNetwork_NodeLostDuringItsApplyStopsTheRollout(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-cp1", true))
	lab.reports("net-w1", plainNode())
	lab.reports("net-cp1", plainNode())
	b := testBridge("brlab", nics("ens19"))
	b.Annotations = confirmTimeout("2m")
	lab.create(&b)
	lab.reconcile()
	if lab.nncp("net-w1") == nil {
		t.Fatal("no NNCP for the worker")
	}

	lab.setReady("net-w1", false)
	lab.reconcile()
	got := lab.bridge("brlab")
	if s := bridgeNode(got, "net-w1"); s.Phase != k4allv1alpha1.NetworkPhaseFailed || s.Message != lostMessage {
		t.Errorf("the bridge on the lost node: %+v", s)
	}
	if lab.nncp("net-cp1") != nil {
		t.Error("the rollout went on after a node was lost during its apply")
	}
	if c := got.Status.Confirmation; c == nil || c.Deadline == nil {
		t.Fatalf("the rollout stopped and the deadline did not start: %+v", c)
	}
	lab.now = lab.now.Add(networkRepairTimeout - time.Minute)
	lab.reconcile()
	if got := lab.bridge("brlab"); !got.DeletionTimestamp.IsZero() {
		t.Fatal("the bridge went before anybody could repair it")
	}
	lab.now = lab.now.Add(2 * time.Minute)
	lab.reconcile()
	lab.reconcile()
	gone := &k4allv1alpha1.NetworkBridge{}
	if err := lab.c.Get(context.Background(), types.NamespacedName{Name: "brlab"}, gone); err == nil && gone.DeletionTimestamp.IsZero() {
		t.Error("the bridge nobody confirmed is not being deleted")
	}
}

// nmstate does not finish an apply on a ready node: after
// networkApplyTimeout the rollout stops there.
func TestNetwork_ApplyNmstateDoesNotFinishStopsTheRollout(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-cp1", true))
	lab.reports("net-w1", plainNode())
	lab.reports("net-cp1", plainNode())
	b := testBridge("brlab", nics("ens19"))
	lab.create(&b)
	lab.reconcile()
	lab.now = lab.now.Add(networkApplyTimeout - time.Minute)
	lab.reconcile()
	if s := bridgeNode(lab.bridge("brlab"), "net-w1"); s.Phase != k4allv1alpha1.NetworkPhaseApplying {
		t.Errorf("before the timeout: %+v", s)
	}
	lab.now = lab.now.Add(2 * time.Minute)
	lab.reconcile()
	if s := bridgeNode(lab.bridge("brlab"), "net-w1"); s.Phase != k4allv1alpha1.NetworkPhaseFailed ||
		!strings.Contains(s.Message, "nmstate has not finished applying this node's configuration in 10m0s") {
		t.Errorf("after the timeout: %+v", s)
	}
	if lab.nncp("net-cp1") != nil {
		t.Error("the rollout went on past an apply nmstate did not finish")
	}
	// nmstate answers at last: the rollout goes on.
	lab.enacts("net-w1", "Available", "")
	lab.reconcile()
	if lab.nncp("net-cp1") == nil {
		t.Error("the rollout did not go on once nmstate answered")
	}
}

// The order holds while nmstate has not reported a worker: the control
// plane waits for it, until nmstate had the time to report it.
func TestNetwork_UnreportedWorkerHoldsTheControlPlane(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-cp1", true))
	lab.reports("net-cp1", plainNode())
	b := testBridge("brlab", nics("ens19"))
	lab.create(&b)
	lab.reconcile()
	if lab.nncp("net-cp1") != nil {
		t.Fatal("the control plane went before a worker nmstate has not reported")
	}
	if s := bridgeNode(lab.bridge("brlab"), "net-cp1"); s.Phase != k4allv1alpha1.NetworkPhasePending ||
		!strings.Contains(s.Message, "waits for nmstate to report node net-w1") {
		t.Errorf("the control plane: %+v", s)
	}
	lab.now = lab.now.Add(networkReportTimeout + time.Minute)
	lab.reconcile()
	if lab.nncp("net-cp1") == nil {
		t.Fatal("a worker nmstate never reported holds the control plane for good")
	}
	if s := bridgeNode(lab.bridge("brlab"), "net-w1"); s.Phase != k4allv1alpha1.NetworkPhasePending || s.Message != unreportedMessage {
		t.Errorf("the worker nmstate never reported: %+v", s)
	}
}

// The NNCP of a node that left the cluster goes: a node that joins again
// with its name gets its configuration through the rollout, in its turn,
// not from an NNCP left behind. Also with no bridge and no network left.
func TestNetwork_NNCPOfADeletedNodeGoes(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-w2", false))
	lab.reports("net-w1", plainNode())
	lab.reports("net-w2", plainNode())
	b := testBridge("brlab", nics("ens19"))
	lab.create(&b)
	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	lab.reconcile()
	lab.enacts("net-w2", "Available", "")
	lab.reconcile()
	if lab.nncp("net-w1") == nil || lab.nncp("net-w2") == nil {
		t.Fatal("no NNCPs")
	}
	ctx := context.Background()
	if err := lab.c.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "net-w1"}}); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	if lab.nncp("net-w1") != nil {
		t.Error("the NNCP of a deleted node stays")
	}
	if lab.nncp("net-w2") == nil {
		t.Error("the NNCP of a node still there went")
	}

	// No bridge left, and the last node goes: its NNCP goes too.
	got := lab.bridge("brlab")
	got.Finalizers = nil
	lab.update(got)
	if err := lab.c.Delete(ctx, got); err != nil {
		t.Fatal(err)
	}
	if err := lab.c.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "net-w2"}}); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	if lab.nncp("net-w2") != nil {
		t.Error("the NNCP of a deleted node stays when nothing else is left")
	}
}

// A confirm timeout that is no duration fails closed: the change is not
// confirmed and does not reach the nodes, the status says why with an
// Event, and the annotation stays for the user to correct. Corrected, the
// change goes as any change with a timeout.
func TestNetwork_ConfirmTimeoutThatIsNoDurationFailsClosed(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	rec := events.NewFakeRecorder(100)
	lab.r.Recorder = rec
	lab.reports("net-w1", plainNode())
	b := testBridge("brlab", nics("ens19"))
	lab.create(&b)
	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	lab.reports("net-w1", bridgeOnly())
	lab.reconcile()
	before := lab.generations("net-w1")
	confirmed := lab.bridge("brlab").Annotations[k4allv1alpha1.NetworkLastConfirmedSpecAnnotation]
	recordedEvents(rec)

	got := lab.bridge("brlab")
	mtu := int32(9000)
	got.Spec.MTU = &mtu
	got.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation] = "5min"
	lab.update(got)
	lab.reconcile()
	lab.reconcile()
	lab.untouched("a timeout that is no duration", before)
	got = lab.bridge("brlab")
	if got.Status.Phase != k4allv1alpha1.NetworkPhaseFailed ||
		!strings.HasPrefix(got.Status.Message, `the confirm timeout "5min" is not a duration like 2m`) ||
		!strings.HasSuffix(got.Status.Message, "; the nodes keep their current configuration") {
		t.Errorf("the bridge: %s, %q", got.Status.Phase, got.Status.Message)
	}
	if got.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation] != "5min" ||
		got.Annotations[k4allv1alpha1.NetworkLastConfirmedSpecAnnotation] != confirmed {
		t.Errorf("annotations: %v", got.Annotations)
	}
	if c := got.Status.Confirmation; c != nil && c.State == confirmationConfirmed {
		t.Errorf("the change was confirmed: %+v", c)
	}
	invalid := 0
	for _, e := range recordedEvents(rec) {
		if strings.HasPrefix(e, "Warning InvalidConfirmTimeout ") {
			invalid++
		}
	}
	lab.reconcile()
	for _, e := range recordedEvents(rec) {
		if strings.HasPrefix(e, "Warning InvalidConfirmTimeout ") {
			invalid++
		}
	}
	if invalid != 1 {
		t.Errorf("%d InvalidConfirmTimeout Events, want one", invalid)
	}

	got.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation] = "2m"
	lab.update(got)
	lab.reconcile()
	if got := lab.bridge("brlab"); got.Status.Phase != k4allv1alpha1.NetworkPhaseApplying ||
		got.Status.Confirmation == nil || got.Status.Confirmation.State != confirmationWaiting {
		t.Errorf("corrected: %s %q, confirmation %+v", got.Status.Phase, got.Status.Message, got.Status.Confirmation)
	}
}

// A failure on one node does not hold back the undoing of a change nobody
// confirmed on another: the node whose whole change is the revert goes
// past it. The status says Reverting until the node has the spec of before
// again, then Reverted.
func TestNetwork_RevertGoesPastAnotherFailure(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-w2", false))
	lab.reports("net-w1", plainNode())
	lab.reports("net-w2", plainNode())
	ctx := context.Background()
	kept := testBridge("brlab", nics("ens19"))
	kept.Spec.NodeSelector = hostnameIn("net-w2")
	lab.create(&kept)
	lab.reconcile()
	lab.enacts("net-w2", "Available", "")
	lab.reconcile()

	// Its change with a timeout reaches net-w2.
	b := lab.bridge("brlab")
	mtu := int32(9000)
	b.Spec.MTU = &mtu
	b.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation] = "1m"
	if err := lab.c.Update(ctx, b); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	lab.enacts("net-w2", "Available", "")
	lab.reconcile()
	// Meanwhile another bridge fails on net-w1, first in the order.
	other := testBridge("brother", nics("ens20"))
	other.Spec.NodeSelector = hostnameIn("net-w1")
	lab.create(&other)
	lab.reconcile()
	lab.enacts("net-w1", "Failing", "error: no such device")
	lab.reconcile()

	lab.now = lab.now.Add(2 * time.Minute)
	lab.reconcile()
	if c := lab.bridge("brlab").Status.Confirmation; c == nil || c.State != confirmationReverting {
		t.Fatalf("after the deadline: %+v", c)
	}
	before := lab.generations("net-w2")
	lab.reconcile()
	if lab.generations("net-w2")["net-w2"] == before["net-w2"] {
		t.Fatalf("the revert waits behind the failure on net-w1: %+v", bridgeNode(lab.bridge("brlab"), "net-w2"))
	}
	if c := lab.bridge("brlab").Status.Confirmation; c == nil || c.State != confirmationReverting {
		t.Errorf("Reverted before the node has the spec of before: %+v", c)
	}
	lab.enacts("net-w2", "Available", "")
	lab.reconcile()
	if c := lab.bridge("brlab").Status.Confirmation; c == nil || c.State != confirmationReverted {
		t.Errorf("the node has the spec of before: %+v", c)
	}
	if s := bridgeNode(lab.bridge("brother"), "net-w1"); s.Phase != k4allv1alpha1.NetworkPhaseFailed {
		t.Errorf("the other failure: %+v", s)
	}
}

// Under Cilium a bridge takes a node's addresses only once the node's
// agent knows it as a device: first its status says it carries them (the
// release reconciler adds it to cilium-config's devices), then the agent
// restarts on that configuration, then the NNCP moves the addresses.
func TestNetwork_BridgeTakesTheAddressesOnceCiliumKnowsIt(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	ctx := context.Background()
	config := &k4allv1alpha1.ClusterConfig{ObjectMeta: metav1.ObjectMeta{Name: "a-network-cilium"},
		Spec: k4allv1alpha1.ClusterConfigSpec{Networking: k4allv1alpha1.NetworkingConfig{CNI: k4allv1alpha1.CNIConfig{Type: ciliumCNI}}}}
	lab.create(config)
	t.Cleanup(func() { _ = lab.c.Delete(context.Background(), config) })
	lab.reports("net-w1", plainNode())
	b := testBridge("brlab", &k4allv1alpha1.BridgeUplink{DefaultRoute: true})
	lab.create(&b)

	lab.reconcile()
	if lab.nncp("net-w1") != nil {
		t.Fatal("the addresses moved before Cilium names the bridge among its devices")
	}
	s := bridgeNode(lab.bridge("brlab"), "net-w1")
	if s.Phase != k4allv1alpha1.NetworkPhasePending || !s.CarriesNodeAddress ||
		!strings.Contains(s.Message, "kube-system/cilium-config does not name the bridge among its devices yet") {
		t.Errorf("before cilium-config names it: %+v", s)
	}

	// The release reconciler applied Cilium with the bridge; the agent runs
	// the configuration from before.
	data := map[string]string{"devices": "brlab"}
	raw, _ := json.Marshal(data)
	sum := sha256.Sum256(raw)
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cilium-config", Namespace: "kube-system",
		Annotations: map[string]string{"k4all.magesgate.com/config-changed-at": lab.now.Format(time.RFC3339),
			"k4all.magesgate.com/config-hash": hex.EncodeToString(sum[:])}},
		Data: data}
	lab.create(cm)
	t.Cleanup(func() { _ = lab.c.Delete(context.Background(), cm) })
	agent := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "cilium-net-w1", Namespace: "kube-system",
		Labels: map[string]string{"k8s-app": "cilium"}},
		Spec: corev1.PodSpec{NodeName: "net-w1", Containers: []corev1.Container{{Name: "cilium-agent", Image: "cilium"}}}}
	lab.create(agent)
	t.Cleanup(func() { _ = lab.c.Delete(context.Background(), agent, client.GracePeriodSeconds(0)) })
	startedAt := func(at time.Time) {
		agent.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		agent.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "cilium-agent",
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(at)}}}}
		if err := lab.c.Status().Update(ctx, agent); err != nil {
			t.Fatal(err)
		}
	}
	startedAt(lab.now.Add(-time.Hour))
	lab.reconcile()
	if lab.nncp("net-w1") != nil {
		t.Fatal("the addresses moved before the node's agent restarted")
	}
	if s := bridgeNode(lab.bridge("brlab"), "net-w1"); !strings.Contains(s.Message, "the agent on this node started before") ||
		!strings.Contains(s.Message, "rollout restart ds/cilium") {
		t.Errorf("before the agent restarts: %+v", s)
	}

	startedAt(lab.now.Add(time.Minute))
	lab.reconcile()
	if lab.nncp("net-w1") == nil {
		t.Fatal("the agent knows the bridge, and the addresses did not move")
	}
}

// A node that is away when the spec changes does not come back with the old
// NNCP, which nmstate would run again when its handler starts: the NNCP
// matches no node until the node's turn, and then says the current spec.
func TestNetwork_StaleNNCPOfAnAbsentNodeIsParked(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-w2", false))
	b := testBridge("brlab", nics("ens19"))
	lab.create(&b)
	for _, node := range []string{"net-w1", "net-w2"} {
		lab.reports(node, plainNode())
	}
	for _, node := range []string{"net-w1", "net-w2"} {
		lab.reconcile()
		lab.enacts(node, "Available", "")
	}
	lab.reconcile()
	selector := func(node string) map[string]string {
		t.Helper()
		s, _, _ := unstructured.NestedStringMap(lab.nncp(node).Object, "spec", "nodeSelector")
		return s
	}
	current := map[string]string{corev1.LabelHostname: "net-w1"}
	lab.setReady("net-w1", false)
	lab.reconcile()
	if got := selector("net-w1"); !equality.Semantic.DeepEqual(got, current) {
		t.Fatalf("the NNCP of the current spec was parked: %v", got)
	}

	got := lab.bridge("brlab")
	mtu := int32(9000)
	got.Spec.MTU = &mtu
	lab.update(got)
	lab.reconcile()
	if selector("net-w1")[networkParkedKey] == "" {
		t.Fatalf("the old NNCP of the node that is away still selects it: %v", selector("net-w1"))
	}
	parked := lab.nncp("net-w1")
	if parked.GetAnnotations()[networkMadeAnnotation] == "" || parked.GetAnnotations()[networkAppliedAnnotation] == "" {
		t.Errorf("a parked NNCP forgot what the node has: %v", parked.GetAnnotations())
	}
	if lab.nncp("net-w2").GetAnnotations()[networkHashAnnotation] == parked.GetAnnotations()[networkHashAnnotation] {
		t.Error("the other node does not go on")
	}

	// Back while the other node applies: it waits for its turn.
	lab.setReady("net-w1", true)
	lab.reconcile()
	if selector("net-w1")[networkParkedKey] == "" {
		t.Error("the node that is back applies while another does")
	}
	if s := bridgeNode(lab.bridge("brlab"), "net-w1"); s.Phase != k4allv1alpha1.NetworkPhasePending || s.Reason != k4allv1alpha1.NetworkReasonWaitsForTurn {
		t.Errorf("the node that is back: %+v", s)
	}
	lab.enacts("net-w2", "Available", "")
	lab.reconcile()
	if got := selector("net-w1"); !equality.Semantic.DeepEqual(got, current) {
		t.Errorf("in its turn: %v", got)
	}
	if lab.nncp("net-w1").GetAnnotations()[networkHashAnnotation] != lab.nncp("net-w2").GetAnnotations()[networkHashAnnotation] {
		t.Error("in its turn the node does not get the current spec")
	}
	lab.enacts("net-w1", "Available", "")
	lab.reconcile()

	// Away again, and the spec changes and changes back meanwhile: the
	// parked NNCP says the current spec, and still selects no node.
	lab.setReady("net-w1", false)
	for _, to := range []int32{1500, 9000} {
		got := lab.bridge("brlab")
		got.Spec.MTU = &to
		lab.update(got)
		lab.reconcile()
		lab.enacts("net-w2", "Available", "")
		lab.reconcile()
	}
	if selector("net-w1")[networkParkedKey] == "" {
		t.Fatal("the old NNCP was not parked")
	}
	lab.setReady("net-w1", true)
	lab.reconcile()
	if got := selector("net-w1"); !equality.Semantic.DeepEqual(got, current) {
		t.Errorf("back, with the spec it had: %v", got)
	}
}

// A Cilium that k4all does not manage: the bridge waits until its
// annotation says that Cilium knows it.
func TestNetwork_BridgeTakesTheAddressesOnceTheAdminSaysSo(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	config := &k4allv1alpha1.ClusterConfig{ObjectMeta: metav1.ObjectMeta{Name: "a-network-cilium"},
		Spec: k4allv1alpha1.ClusterConfigSpec{Networking: k4allv1alpha1.NetworkingConfig{CNI: k4allv1alpha1.CNIConfig{Type: ciliumCNI}}}}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cilium-config", Namespace: "kube-system"}, Data: map[string]string{"devices": "brlab"}}
	for _, obj := range []client.Object{config, cm} {
		lab.create(obj)
		t.Cleanup(func() { _ = lab.c.Delete(context.Background(), obj) })
	}
	lab.reports("net-w1", plainNode())
	b := testBridge("brlab", &k4allv1alpha1.BridgeUplink{DefaultRoute: true})
	lab.create(&b)
	lab.reconcile()
	if s := bridgeNode(lab.bridge("brlab"), "net-w1"); s.Reason != k4allv1alpha1.NetworkReasonWaitsForCilium ||
		!strings.Contains(s.Message, k4allv1alpha1.NetworkCiliumDeviceAddedAnnotation+"=true") || lab.nncp("net-w1") != nil {
		t.Errorf("before the annotation: %+v", s)
	}
	got := lab.bridge("brlab")
	metav1.SetMetaDataAnnotation(&got.ObjectMeta, k4allv1alpha1.NetworkCiliumDeviceAddedAnnotation, "true")
	lab.update(got)
	lab.reconcile()
	if lab.nncp("net-w1") == nil {
		t.Errorf("after it: %+v", bridgeNode(lab.bridge("brlab"), "net-w1"))
	}
}

// A new bridge nobody confirmed is deleted: until it is gone from every
// node, its confirmation says Reverting, and where it still is.
func TestNetwork_UnconfirmedBridgeRevertingUntilGone(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-w2", false))
	lab.reports("net-w1", plainNode())
	lab.reports("net-w2", plainNode())
	b := testBridge(labBrlab, nics("ens19"))
	b.Annotations = confirmTimeout("2m")
	lab.create(&b)
	for _, node := range []string{"net-w1", "net-w2"} {
		lab.reconcile()
		lab.enacts(node, "Available", "")
		lab.reports(node, bridgeOnly())
	}
	lab.reconcile()
	if c := lab.bridge(labBrlab).Status.Confirmation; c == nil || c.Deadline == nil {
		t.Fatalf("on the nodes: %+v", c)
	}
	lab.now = lab.now.Add(3 * time.Minute)
	lab.reconcile()
	lab.reconcile()
	got := lab.bridge(labBrlab)
	if got.DeletionTimestamp.IsZero() {
		t.Fatal("the bridge nobody confirmed is not being deleted")
	}
	if c := got.Status.Confirmation; c == nil || c.State != confirmationReverting ||
		!strings.Contains(c.Message, "; not removed from every node yet: ") {
		t.Errorf("while it is removed: %+v", c)
	}
	for _, node := range []string{"net-w1", "net-w2"} {
		lab.enacts(node, "Available", "")
		lab.reports(node, plainNode())
		lab.reconcile()
	}
	lab.reconcile()
	gone := &k4allv1alpha1.NetworkBridge{}
	if err := lab.c.Get(context.Background(), types.NamespacedName{Name: labBrlab}, gone); !apierrors.IsNotFound(err) {
		t.Errorf("the bridge is still there: %v, %+v", err, gone.Status)
	}
}

// The NNCP remembers the MTU a NIC had, also while nmstate has not reported
// the bridge, and the deletion of the bridge puts it back.
func TestNetwork_MTUIsPutBack(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("mtu-n1", false))
	before := withMTUs(plainNode(), map[string]int64{"ens19": 1500})
	lab.reports("mtu-n1", before)
	b := jumbo(nics("ens19"), true)[0]
	lab.create(&b)
	lab.reconcile()
	recorded := func(want string) {
		t.Helper()
		if got := lab.nncp("mtu-n1").GetAnnotations()[networkMTUAnnotation]; got != want {
			t.Errorf("recorded %s, want %s", got, want)
		}
	}
	recorded(`{"brlab":{"ens19":1500}}`)
	lab.enacts("mtu-n1", "Available", "")
	lab.reconcile()

	// Changed again before the node is reported with the bridge.
	mtu := int32(8000)
	got := lab.bridge(labBrlab)
	got.Spec.MTU = &mtu
	if err := lab.c.Update(context.Background(), got); err != nil {
		t.Fatal(err)
	}
	lab.reports("mtu-n1", withMTUs(plainNode(ovsBridgeIface(labBrlab, "up", "ens19")), map[string]int64{"ens19": 9000}))
	lab.reconcile()
	recorded(`{"brlab":{"ens19":1500}}`)
	lab.enacts("mtu-n1", "Available", "")

	if err := lab.c.Delete(context.Background(), lab.bridge(labBrlab)); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	recorded(`{}`)
	if raw := toJSON(lab.nncp("mtu-n1").Object["spec"]); !strings.Contains(raw, `"mtu":1500`) || !strings.Contains(raw, `"state":"absent"`) {
		t.Errorf("the change that removes the bridge: %s", raw)
	}
}
