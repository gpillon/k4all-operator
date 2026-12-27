package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// labVMs is the network of these tests: on labBrlab, VLAN 7, with an address
// on the node and attachments for workloads.
const labVMs = "vms"

// ownNAD is an attachment k4all made for a network on labBrlab.
func ownNAD(namespace, network string) unstructured.Unstructured {
	nad := handNAD(namespace, network, fmt.Sprintf(ovsConfig, labBrlab))
	nad.SetLabels(map[string]string{k4allv1alpha1.NetworkManagedByLabel: labelTrue, networkNameLabel: network})
	return nad
}

// Who holds a network that is being deleted: the pods that have not ended
// and that name an attachment k4all made for it.
func TestNetworkUsers(t *testing.T) {
	ended := attachedPod("default", "ended", labVMs)
	ended.Status.Phase = corev1.PodSucceeded
	failed := attachedPod("default", "failed", labVMs)
	failed.Status.Phase = corev1.PodFailed
	defaultNetwork := attachedPod("tenant", "by-default-network", "")
	defaultNetwork.Annotations = map[string]string{podDefaultNetworkAnnotation: "tenant/" + labVMs}
	// One that says it is the network's, and not that k4all made it.
	half := handNAD("half", labVMs, fmt.Sprintf(ovsConfig, labBrlab))
	half.SetLabels(map[string]string{networkNameLabel: labVMs})
	nads := []unstructured.Unstructured{
		ownNAD("default", labVMs), ownNAD("tenant", labVMs),
		ownNAD("default", "storage"),
		// One of a network that is not being deleted, and one written by
		// hand with the name of a network: neither is the network's.
		ownNAD("default", "stays"),
		handNAD("by-hand", labVMs, fmt.Sprintf(ovsConfig, labBrlab)),
		// One in Multus's own namespace: where Multus looks for the
		// attachment a pod names, without a namespace, in place of the pod
		// network.
		ownNAD(multusNamespace, labVMs),
		half,
	}
	insteadFromElsewhere := attachedPod("apps", "instead-of-the-pod-network", "")
	insteadFromElsewhere.Annotations = map[string]string{podDefaultNetworkAnnotation: labVMs}
	insteadAsJSON := attachedPod("apps", "instead-as-json", "")
	insteadAsJSON.Annotations = map[string]string{podDefaultNetworkAnnotation: `[{"name":"vms","namespace":"tenant"}]`}
	pods := []corev1.Pod{
		attachedPod("default", "attached", labVMs),
		attachedPod("default", "twice", labVMs+", default/"+labVMs+"@net2"),
		attachedPod("default", "virt-launcher-vm1-abcde", `[{"name":"vms","namespace":"tenant"}]`),
		attachedPod("default", "on-both", "storage,"+labVMs),
		defaultNetwork, insteadFromElsewhere, insteadAsJSON,
		// White space around each part, as Multus reads it.
		attachedPod("default", "spaced", " vms @net1 , storage"),
		attachedPod("apps", "spaced-namespace", "default / vms"),
		attachedPod("half", "on-the-half-labelled", labVMs),
		ended, failed,
		attachedPod("default", "on-the-one-that-stays", "stays"),
		attachedPod("by-hand", "on-the-hand-made", labVMs),
		// No attachment of the network in this namespace.
		attachedPod("elsewhere", "names-nothing", labVMs),
		{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "plain"}},
	}

	got := networkUsers([]string{labVMs, "storage", "empty"}, nads, pods)
	want := map[string][]string{
		labVMs: {"apps/instead-as-json", "apps/instead-of-the-pod-network", "apps/spaced-namespace", "default/attached", "default/on-both",
			"default/spaced", "default/twice", "default/virt-launcher-vm1-abcde", "tenant/by-default-network"},
		"storage": {"default/on-both", "default/spaced"},
	}
	if len(got) != len(want) || !slices.Equal(got[labVMs], want[labVMs]) || !slices.Equal(got["storage"], want["storage"]) {
		t.Errorf("the pods on the networks:\n got  %v\n want %v", got, want)
	}
	if got := networkUsers(nil, nads, pods); len(got) != 0 {
		t.Errorf("no network is being deleted: %v", got)
	}
}

func TestNetworkInUseMessage(t *testing.T) {
	if got := networkInUseMessage(nil); got != "" {
		t.Errorf("no pod: %q", got)
	}
	want := "the network is not removed: the pod default/attached is attached to it; " +
		"delete them, or take them off the network, first. The delete waits for that, and cannot be taken back"
	if got := networkInUseMessage([]string{"default/attached"}); got != want {
		t.Errorf("one pod:\n got  %q\n want %q", got, want)
	}
	pods := make([]string, 4000)
	for i := range pods {
		pods[i] = fmt.Sprintf("vms/pod%04d", i)
	}
	long := networkInUseMessage(pods)
	if strings.Count(long, "vms/pod") != bridgeUsersNamed || !strings.Contains(long, " and 3990 more are attached to it; ") || len(long) > 400 {
		t.Errorf("thousands of pods (%d characters): %q", len(long), long)
	}
}

// usedNetworkLab is a lab with one node, the bridge labBrlab on it, and the
// network labVMs on the bridge: its interface on the node, and its
// attachment in the default namespace. confirm is the network's
// confirm-timeout annotation; "" for none.
func usedNetworkLab(t *testing.T, confirm string) (*networkLab, *events.FakeRecorder) {
	t.Helper()
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	serveCRDs(t, "multus.yaml")
	lab.c = envtestClient(t)
	lab.r.Client, lab.r.APIReader = lab.c, lab.c
	rec := events.NewFakeRecorder(100)
	lab.r.Recorder = rec
	lab.reports("net-w1", plainNode())
	b := testBridge(labBrlab, nics("ens19"))
	lab.create(&b)
	n := testNetwork(labVMs, labBrlab, 7, staticAccess("net-w1", "192.168.77.10/24"))
	n.Spec.WorkloadAccess = &k4allv1alpha1.NetworkWorkloadAccess{Enabled: true}
	if confirm != "" {
		n.Annotations = confirmTimeout(confirm)
	}
	lab.create(&n)
	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	name := networkInterfaceName(labVMs)
	nic := ethernet("ens19", off, off)
	nic["controller"] = labBrlab
	bridged := plainNode(ovsBridgeIface(labBrlab, "up", "ens19", name), ovsInternal(name, "up", static4("192.168.77.10")))
	bridged.current["interfaces"].([]interface{})[1] = nic
	bridged.current["interfaces"].([]interface{})[3].(map[string]interface{})["bridge"].(map[string]interface{})["port"].([]interface{})[1].(map[string]interface{})["vlan"] =
		map[string]interface{}{"mode": "access", "tag": int64(7)}
	lab.reports("net-w1", bridged)
	lab.reconcile()
	if got := lab.network(labVMs); len(got.Status.Attachments) != 1 || len(got.Status.Nodes) != 1 || got.Status.Nodes[0].Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Fatalf("the network is not on the node with its attachment: %+v", got.Status)
	}
	return lab, rec
}

// attachment is the network's NetworkAttachmentDefinition in the default
// namespace; nil when there is none.
func (l *networkLab) attachment() *unstructured.Unstructured {
	l.t.Helper()
	nad := &unstructured.Unstructured{}
	nad.SetGroupVersionKind(nadGVK)
	err := l.c.Get(context.Background(), types.NamespacedName{Namespace: metav1.NamespaceDefault, Name: labVMs}, nad)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		l.t.Fatalf("the attachment: %v", err)
	}
	return nad
}

// heldNetwork reconciles, and returns the message of the InUse condition of
// the network, which is being deleted: "" without one. It checks that the
// network, its attachment and the node are as they were.
func (l *networkLab) heldNetwork(before map[string]int64) string {
	l.t.Helper()
	requeue := l.reconcile()
	n := l.network(labVMs)
	c := meta.FindStatusCondition(n.Status.Conditions, networkInUseCondition)
	if c == nil {
		return ""
	}
	if c.Status != metav1.ConditionTrue || c.Reason != networkInUseReason || n.Status.Message != c.Message {
		l.t.Errorf("the InUse condition: %+v; status.message %q", c, n.Status.Message)
	}
	if !slices.Contains(n.Finalizers, networkFinalizer) {
		l.t.Error("a network in use lost its finalizer")
	}
	if l.attachment() == nil {
		l.t.Error("the attachment of a network in use was deleted under its pods")
	}
	l.untouched("a network in use", before)
	if len(n.Status.Attachments) != 1 || len(n.Status.Nodes) != 1 || n.Status.Nodes[0].Phase != k4allv1alpha1.NetworkPhaseReady ||
		n.Status.Nodes[0].Reason == k4allv1alpha1.NetworkReasonRemoving {
		l.t.Errorf("a network in use is still on its nodes, with its attachments, as it was: %+v", n.Status)
	}
	if requeue <= 0 || requeue > bridgeInUsePoll {
		l.t.Errorf("a network in use is looked at again in %s, want within %s", requeue, bridgeInUsePoll)
	}
	return c.Message
}

// goneFromTheNode ends the removal on the node, and tells whether the
// network (and the bridge too, when withBridge) is gone.
func (l *networkLab) goneFromTheNode(withBridge bool) bool {
	l.t.Helper()
	ctx := context.Background()
	if l.attachment() != nil {
		l.t.Error("the attachment of a network nothing uses is still there")
	}
	absent := absentIn(l.nncp("net-w1"))
	if !slices.Contains(absent, ifaceKey(nmstateOVSInterface, networkInterfaceName(labVMs))) ||
		slices.Contains(absent, ifaceKey(nmstateOVSBridge, labBrlab)) != withBridge {
		l.t.Errorf("the NNCP removes %v (the bridge too: %v)", absent, withBridge)
	}
	l.enacts("net-w1", "Available", "")
	if withBridge {
		l.reports("net-w1", plainNode())
	} else {
		l.reports("net-w1", bridgeOnly())
	}
	l.reconcile()
	l.reconcile()
	gone := apierrors.IsNotFound(l.c.Get(ctx, types.NamespacedName{Name: labVMs}, &k4allv1alpha1.ClusterNetwork{}))
	if withBridge {
		gone = gone && apierrors.IsNotFound(l.c.Get(ctx, types.NamespacedName{Name: labBrlab}, &k4allv1alpha1.NetworkBridge{}))
	}
	return gone
}

const networkHeldByThePod = "the network is not removed: the pod default/attached is attached to it; " +
	"delete them, or take them off the network, first" + heldDeleteNote

// A ClusterNetwork that is deleted while a pod is attached through its
// attachment stays as it is: the attachment, the interface on the node, the
// finalizer. Deleting the attachment would leave the pod on the bridge with
// nothing in the cluster that says so, and the bridge could then be removed
// under it. The network goes when the pod does.
func TestNetwork_NetworkInUseByAPod(t *testing.T) {
	lab, rec := usedNetworkLab(t, "")
	ctx := context.Background()
	// A pod that ended, and one on another attachment, hold nothing.
	ended := attachedPod("default", "ended", labVMs)
	lab.uses(&ended)
	ended.Status.Phase = corev1.PodSucceeded
	if err := lab.c.Status().Update(ctx, &ended); err != nil {
		t.Fatal(err)
	}
	other := handNAD("default", "elsewhere", fmt.Sprintf(ovsConfig, "br-other"))
	lab.uses(&other)
	bystander := attachedPod("default", "bystander", "elsewhere")
	lab.uses(&bystander)
	pod := attachedPod("default", "attached", labVMs)
	lab.uses(&pod)
	recorded(rec)
	before := lab.generations("net-w1")

	if err := lab.c.Delete(ctx, lab.network(labVMs)); err != nil {
		t.Fatal(err)
	}
	if got := lab.heldNetwork(before); got != networkHeldByThePod {
		t.Errorf("held by a pod:\n got  %q\n want %q", got, networkHeldByThePod)
	}
	if got := recorded(rec); len(got) != 1 || !strings.Contains(got[0], "Warning "+networkInUseReason) || !strings.Contains(got[0], "default/attached") {
		t.Errorf("the events of a network in use: %q", got)
	}
	// Looked at again with nothing changed: no second Event.
	if got := lab.heldNetwork(before); got != networkHeldByThePod {
		t.Errorf("held still: %q", got)
	}
	if got := recorded(rec); len(got) != 0 {
		t.Errorf("an Event for every look at a network in use: %q", got)
	}
	// The network holds its bridge as before: the bridge is not held by a
	// network that is about to vanish.
	if b := lab.bridge(labBrlab); meta.FindStatusCondition(b.Status.Conditions, bridgeInUseCondition) != nil || b.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("the bridge of a network in use, which nobody deleted: %+v", b.Status)
	}

	// The pod goes: the attachment and the interface go, then the network.
	lab.letsGo(&pod)
	lab.reconcile()
	if c := meta.FindStatusCondition(lab.network(labVMs).Status.Conditions, networkInUseCondition); c != nil {
		t.Errorf("a network nothing uses any more: %+v", c)
	}
	if !lab.goneFromTheNode(false) {
		t.Error("the network nothing uses any more is still there")
	}
}

// workloadAccess is turned off, or loses the namespace, under a pod or a
// VirtualMachine: the attachment stays while one uses it, and the network says
// so. Before, it went at once: the pod did not start again, and the network
// could then be deleted under it (#187).
func TestNetwork_AnAttachmentStaysWhileItIsUsed(t *testing.T) {
	const why = "workloadAccess does not ask for the attachment in default any more, and it stays while it is used by "
	pod, stopped := attachedPod("default", "attached", labVMs), machine("default", "stopped", labVMs)
	for name, tc := range map[string]struct {
		edit  func(*k4allv1alpha1.ClusterNetwork)
		user  client.Object
		phase string
		want  string
	}{
		"turned off, under a pod": {
			edit: func(n *k4allv1alpha1.ClusterNetwork) { n.Spec.WorkloadAccess = nil },
			user: &pod, phase: k4allv1alpha1.NetworkPhaseReady, want: "; " + why + "the pod default/attached",
		},
		"turned off, with a machine that does not run": {
			edit: func(n *k4allv1alpha1.ClusterNetwork) { n.Spec.WorkloadAccess = nil },
			user: &stopped, phase: k4allv1alpha1.NetworkPhaseReady, want: "; " + why + "the VirtualMachine default/stopped",
		},
		"for a namespace that is not there": {
			edit: func(n *k4allv1alpha1.ClusterNetwork) { n.Spec.WorkloadAccess.Namespaces = []string{"not-made-yet"} },
			user: &pod, phase: k4allv1alpha1.NetworkPhaseFailed,
			want: "the namespace not-made-yet does not exist; " + why + "the pod default/attached",
		},
	} {
		t.Run(name, func(t *testing.T) {
			lab, rec := usedNetworkLab(t, "")
			virtWorkloadAPIs(t)
			lab.c = envtestClient(t)
			lab.r.Client, lab.r.APIReader = lab.c, lab.c
			user := tc.user.DeepCopyObject().(client.Object)
			lab.uses(user)
			recorded(rec)
			before := lab.generations("net-w1")
			n := lab.network(labVMs)
			tc.edit(n)
			lab.update(n)
			for range 3 {
				requeue := lab.reconcile()
				n = lab.network(labVMs)
				if lab.attachment() == nil {
					t.Fatal("the attachment was deleted while it is used")
				}
				if n.Status.Phase != tc.phase || !strings.HasSuffix(n.Status.Message, tc.want) || len(n.Status.Attachments) != 1 {
					t.Errorf("%s: %q, attachments %+v", n.Status.Phase, n.Status.Message, n.Status.Attachments)
				}
				if requeue <= 0 || requeue > bridgeInUsePoll {
					t.Errorf("looked at again in %s, want within %s", requeue, bridgeInUsePoll)
				}
			}
			if got := recorded(rec); len(got) != 1 || !strings.Contains(got[0], attachmentInUseReason) {
				t.Errorf("the events: %q, want one", got)
			}
			lab.untouched("a network whose attachment is held", before)

			lab.letsGo(user)
			lab.reconcile()
			if n = lab.network(labVMs); lab.attachment() != nil || strings.Contains(n.Status.Message, "it stays while") || len(n.Status.Attachments) != 0 {
				t.Errorf("nothing uses it: attachment there %v, %q, %+v", lab.attachment() != nil, n.Status.Message, n.Status.Attachments)
			}
		})
	}
}

// An attachment that is held follows its network: a pod that is made again
// there gets the VLAN that the network has now.
func TestNetwork_AHeldAttachmentFollowsItsNetwork(t *testing.T) {
	lab, _ := usedNetworkLab(t, "")
	pod := attachedPod("default", "attached", labVMs)
	lab.uses(&pod)
	n := lab.network(labVMs)
	n.Spec.VLAN, n.Spec.WorkloadAccess = ptr.To(int32(8)), nil
	lab.update(n)
	lab.reconcile()
	nad := lab.attachment()
	if nad == nil {
		t.Fatal("the attachment was deleted while it is used")
	}
	if config, _, _ := unstructured.NestedString(nad.Object, "spec", "config"); !strings.Contains(config, `"vlan":8`) {
		t.Errorf("the held attachment has the VLAN of before: %s", config)
	}
}

// The spec.mtu of a bridge that the node had before k4all managed it is more than
// the uplink has: the bridge is Ready and its own message says what to set, until
// that is so. The attachment and the node's NNCP have what the spec says, whatever
// nmstate reports of the uplink (#178).
func TestNetwork_AnMTUThatTheUplinkOfAnAdoptedBridgeDoesNotHave(t *testing.T) {
	const main = "ovs-bridge"
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	serveCRDs(t, "multus.yaml")
	lab.c = envtestClient(t)
	lab.r.Client, lab.r.APIReader = lab.c, lab.c
	b := testBridge(main, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})
	b.Spec.MTU = ptr.To(int32(9000))
	lab.create(&b)
	n := testNetwork(labVMs, main, 7, nil)
	n.Spec.WorkloadAccess = &k4allv1alpha1.NetworkWorkloadAccess{Enabled: true}
	lab.create(&n)
	is := func(when string, uplink int64, mtu int, says bool) {
		t.Helper()
		lab.reports("net-w1", adoptedState(uplink))
		for range 2 {
			lab.reconcile()
			status := lab.bridge(main).Status
			told := strings.Contains(status.Message, "ready on 1 of 1 nodes; node net-w1: spec.mtu 9000 is more than its uplink has (1450)") &&
				strings.HasSuffix(status.Message, "Set spec.mtu to 1450")
			if status.Phase != k4allv1alpha1.NetworkPhaseReady || told != says {
				t.Errorf("%s: %s %q", when, status.Phase, status.Message)
			}
			nad := lab.attachment()
			if nad == nil {
				t.Fatalf("%s: no attachment", when)
			}
			if config, _, _ := unstructured.NestedString(nad.Object, "spec", "config"); !strings.Contains(config, fmt.Sprintf(`"mtu":%d`, mtu)) {
				t.Errorf("%s: the attachment is %s, want the MTU %d", when, config, mtu)
			}
		}
	}
	is("more than the uplink has", 1450, 9000, true)
	is("the uplink says none for a moment", 0, 9000, false)
	is("the uplink has it", 9000, 9000, false)
	bridge := lab.bridge(main)
	bridge.Spec.MTU = ptr.To(int32(1450))
	lab.update(bridge)
	is("the spec is corrected", 1450, 1450, false)
}

// Several nodes have too little: the bridge's message is about the one with the
// least, so that one change of spec.mtu is right on all.
func TestNetwork_TheLeastMTUOfTheNodesIsTheOneToSet(t *testing.T) {
	const main = "ovs-bridge"
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-w2", false), labNode("net-w3", false))
	b := testBridge(main, &k4allv1alpha1.BridgeUplink{DefaultRoute: true})
	b.Spec.MTU = ptr.To(int32(9000))
	lab.create(&b)
	for node, mtu := range map[string]int64{"net-w1": 1500, "net-w2": 1450, "net-w3": 9000} {
		lab.reports(node, adoptedState(mtu))
	}
	lab.reconcile()
	lab.reconcile()
	message := lab.bridge(main).Status.Message
	if !strings.Contains(message, "; node net-w2: ") || !strings.HasSuffix(message, "Set spec.mtu to 1450") || strings.Contains(message, "net-w1") {
		t.Errorf("message %q, want the MTU of net-w2", message)
	}
}

// The network and its bridge deleted together, as kubectl delete -f does,
// under a running pod: both stay, the bridge held by the network and by the
// pod. Before, the network went at once with its attachment, and the bridge
// after it, under the pod.
func TestNetwork_NetworkAndBridgeDeletedTogetherUnderAPod(t *testing.T) {
	lab, _ := usedNetworkLab(t, "")
	ctx := context.Background()
	pod := attachedPod("default", "attached", labVMs)
	lab.uses(&pod)
	before := lab.generations("net-w1")

	if err := lab.c.Delete(ctx, lab.network(labVMs)); err != nil {
		t.Fatal(err)
	}
	if err := lab.c.Delete(ctx, lab.bridge(labBrlab)); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if got := lab.heldNetwork(before); got != networkHeldByThePod {
			t.Fatalf("the network:\n got  %q\n want %q", got, networkHeldByThePod)
		}
		want := "the bridge is not removed: it has the networks vms on it; the pod default/attached is attached to it; " +
			"delete them, or take them off the bridge, first" + heldDeleteNote
		b := lab.bridge(labBrlab)
		if got := inUseOf(b.Status.Conditions); got != want || !slices.Contains(b.Finalizers, networkFinalizer) {
			t.Fatalf("the bridge (finalizers %v):\n got  %q\n want %q", b.Finalizers, got, want)
		}
	}

	lab.letsGo(&pod)
	lab.reconcile()
	if !lab.goneFromTheNode(true) {
		t.Error("the network and the bridge nothing uses any more are still there")
	}
}

// The undo of a new network nobody confirmed is a delete too: it waits for
// the pods that attached meanwhile, and says that upgrades wait with it.
func TestNetwork_UnconfirmedNetworkInUseStays(t *testing.T) {
	lab, _ := usedNetworkLab(t, "2m")
	pod := attachedPod("default", "attached", labVMs)
	lab.uses(&pod)
	lab.now = lab.now.Add(3 * time.Minute)
	lab.reconcile()
	if lab.network(labVMs).DeletionTimestamp.IsZero() {
		t.Fatal("the network nobody confirmed is not being deleted")
	}
	before := lab.generations("net-w1")
	lab.reconcile()
	if got := lab.heldNetwork(before); got != networkHeldByThePod+heldNetworkRevertNote {
		t.Errorf("an unconfirmed network in use:\n got  %q\n want %q", got, networkHeldByThePod+heldNetworkRevertNote)
	}
	if c := lab.network(labVMs).Status.Confirmation; c == nil || c.State != confirmationReverting {
		t.Errorf("its confirmation: %+v", c)
	}
	lab.letsGo(&pod)
	lab.reconcile()
	if !lab.goneFromTheNode(false) {
		t.Error("the network is still there")
	}
}

// A read that fails is not "no pod": nothing is deleted, nothing is written.
func TestNetwork_NetworkInUseStaysWhenAReadFails(t *testing.T) {
	lab, _ := usedNetworkLab(t, "")
	pod := attachedPod("default", "attached", labVMs)
	lab.uses(&pod)
	if err := lab.c.Delete(context.Background(), lab.network(labVMs)); err != nil {
		t.Fatal(err)
	}
	before := lab.generations("net-w1")
	reads := failingReads{Client: lab.c, fail: func(list client.ObjectList) error {
		if _, pods := list.(*corev1.PodList); pods {
			return apierrors.NewInternalError(errors.New("etcd is away"))
		}
		return nil
	}}
	lab.r.Client, lab.r.APIReader = reads, reads
	for range 2 {
		if _, err := lab.r.Reconcile(context.Background(), networkRequest); err == nil || !strings.Contains(err.Error(), "list Pods") {
			t.Fatalf("the reconcile ends with %v, want the error of the list of pods", err)
		}
	}
	if lab.attachment() == nil {
		t.Error("the attachment was deleted while the pods could not be read")
	}
	lab.untouched("the pods cannot be read", before)
	if n := lab.network(labVMs); !slices.Contains(n.Finalizers, networkFinalizer) {
		t.Errorf("the network lost its finalizer: %v", n.Finalizers)
	}
	lab.r.Client, lab.r.APIReader = lab.c, lab.c
	if got := lab.heldNetwork(before); got != networkHeldByThePod {
		t.Errorf("once the read works: %q", got)
	}
}

// While its delete waits, a network's attachments stay as they are, whatever
// its spec says of them. An edit that turns workload access off would delete
// the attachment under the pods, and with it the one thing that holds the
// network and, after it, the bridge: the hold would be walked around in two
// reconciles. Every pod holds, also those the message does not name.
func TestNetwork_NetworkInUseKeepsItsAttachmentsWhateverItsSpecSays(t *testing.T) {
	lab, _ := usedNetworkLab(t, "")
	ctx := context.Background()
	pods := make([]corev1.Pod, 12)
	for i := range pods {
		pods[i] = attachedPod("default", fmt.Sprintf("attached-%02d", i), labVMs)
		lab.uses(&pods[i])
	}
	before := lab.generations("net-w1")
	if err := lab.c.Delete(ctx, lab.network(labVMs)); err != nil {
		t.Fatal(err)
	}
	if got := lab.heldNetwork(before); !strings.Contains(got, "default/attached-09 and 2 more are attached to it; ") {
		t.Fatalf("held by twelve pods: %q", got)
	}

	n := lab.network(labVMs)
	n.Spec.WorkloadAccess = nil
	lab.update(n)
	for range 3 {
		if got := lab.heldNetwork(before); !strings.Contains(got, "and 2 more") {
			t.Fatalf("workload access turned off while the delete waits: %q", got)
		}
	}
	if err := lab.c.Delete(ctx, lab.bridge(labBrlab)); err != nil {
		t.Fatal(err)
	}
	lab.heldNetwork(before)
	if b := lab.bridge(labBrlab); !strings.Contains(inUseOf(b.Status.Conditions), "it has the networks vms on it") {
		t.Errorf("the bridge of a network whose delete waits: %+v", b.Status.Conditions)
	}

	// All but the two the message did not name go: those two still hold.
	for i := range pods[:10] {
		lab.letsGo(&pods[i])
	}
	if got := lab.heldNetwork(before); !strings.Contains(got, "the pods default/attached-10, default/attached-11 are attached to it") {
		t.Fatalf("held by the last two pods: %q", got)
	}
	lab.letsGo(&pods[10])
	lab.letsGo(&pods[11])
	lab.reconcile()
	if !lab.goneFromTheNode(true) {
		t.Error("the network and the bridge nothing uses any more are still there")
	}
}
