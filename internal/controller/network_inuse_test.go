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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// handNAD is a NetworkAttachmentDefinition an admin wrote by hand.
func handNAD(namespace, name, config string) unstructured.Unstructured {
	nad := unstructured.Unstructured{}
	nad.SetGroupVersionKind(nadGVK)
	nad.SetNamespace(namespace)
	nad.SetName(name)
	_ = unstructured.SetNestedField(nad.Object, config, "spec", "config")
	return nad
}

// attachedPod is a pod that asks Multus for networks.
func attachedPod(namespace, name, networks string) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Annotations: map[string]string{podNetworksAnnotation: networks}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "registry.example/c:1"}}},
	}
}

// machine is a VirtualMachine whose spec names attachments.
func machine(namespace, name string, attachments ...string) unstructured.Unstructured {
	vm := unstructured.Unstructured{}
	vm.SetGroupVersionKind(vmGVK)
	vm.SetNamespace(namespace)
	vm.SetName(name)
	networks := make([]interface{}, 0, 1+len(attachments))
	networks = append(networks, map[string]interface{}{"name": "default", "pod": map[string]interface{}{}})
	for i, a := range attachments {
		networks = append(networks, map[string]interface{}{"name": fmt.Sprintf("net%d", i),
			"multus": map[string]interface{}{"networkName": a}})
	}
	_ = unstructured.SetNestedSlice(vm.Object, networks, "spec", "template", "spec", "networks")
	_ = unstructured.SetNestedField(vm.Object, "Halted", "spec", "runStrategy")
	return vm
}

const ovsConfig = `{"cniVersion":"0.4.0","type":"ovs","bridge":"%s","vlan":100}`

// asksFor makes a pod ask for the ovs-cni resource of a bridge, as KubeVirt
// does on the pod of a VM.
func asksFor(pod corev1.Pod, bridge string) corev1.Pod {
	one := corev1.ResourceList{corev1.ResourceName(ovsCNIResourcePrefix + bridge): resource.MustParse("1")}
	pod.Spec.Containers[0].Resources = corev1.ResourceRequirements{Requests: one, Limits: one}
	return pod
}

// Each kind that uses a bridge is found, and only for the bridge it is on.
func TestBridgeUsers(t *testing.T) {
	own := handNAD("default", "of-a-network", fmt.Sprintf(ovsConfig, "brlab"))
	own.SetLabels(map[string]string{k4allv1alpha1.NetworkManagedByLabel: labelTrue})
	byResource := handNAD("vms", "by-resource", `{"cniVersion":"0.4.0","type":"ovs"}`)
	byResource.SetAnnotations(map[string]string{nadResourceAnnotation: ovsCNIResourcePrefix + "brlab"})
	nads := []unstructured.Unstructured{
		handNAD("default", "vlan100", fmt.Sprintf(ovsConfig, "brlab")),
		own,
		byResource,
		handNAD("vms", "chained", `{"cniVersion":"0.4.0","name":"c","plugins":[{"type":"ovs","bridge":"brlab"},{"type":"tuning"}]}`),
		handNAD("default", "other", fmt.Sprintf(ovsConfig, "br-other")),
		handNAD("default", "broken", `{"cniVersion":`),
		handNAD("default", "macvlan", `{"cniVersion":"0.4.0","type":"macvlan","master":"ens19"}`),
		// On the bridge's own interface.
		handNAD("default", "macvlan-on-it", `{"cniVersion":"0.4.0","type":"macvlan","master":"brlab","mode":"bridge"}`),
		handNAD("vms", "ipvlan-on-it", `{"cniVersion":"0.4.0","name":"c","plugins":[{"type":"ipvlan","master":"brlab"},{"type":"tuning"}]}`),
		// A field of a type nobody expects hides none of the others.
		handNAD("default", "odd-plugins", `{"cniVersion":"0.4.0","type":"ovs","bridge":"brlab","plugins":{}}`),
		handNAD("default", "odd-master", `{"cniVersion":"0.4.0","type":"ovs","bridge":"brlab","master":0}`),
		handNAD("default", "odd-plugin", `{"cniVersion":"0.4.0","name":"c","plugins":[7,{"type":"ovs","bridge":"brlab","master":["a"]}]}`),
		handNAD("default", "odd-bridge", `{"cniVersion":"0.4.0","type":"ovs","bridge":{"name":"brlab"}}`),
	}
	// The resource in the limits only, and on an init container.
	limitsOnly := attachedPod("vms", "limits-only", "deleted")
	limitsOnly.Spec.Containers[0].Resources.Limits = corev1.ResourceList{corev1.ResourceName(ovsCNIResourcePrefix + "brlab"): resource.MustParse("1")}
	initContainer := attachedPod("vms", "init-container", "deleted")
	initContainer.Spec.InitContainers = []corev1.Container{{Name: "init", Image: "registry.example/c:1", Resources: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceName(ovsCNIResourcePrefix + "brlab"): resource.MustParse("1")}}}}
	ended := attachedPod("default", "ended", "vlan100")
	ended.Status.Phase = corev1.PodSucceeded
	failed := attachedPod("default", "failed", "vlan100")
	failed.Status.Phase = corev1.PodFailed
	pods := []corev1.Pod{
		attachedPod("default", "by-name", "vlan100"),
		attachedPod("default", "by-names", "macvlan, vlan100@net1"),
		attachedPod("apps", "other-namespace", "default/vlan100"),
		// The same name in the pod's own namespace is another attachment.
		attachedPod("apps", "own-namespace", "vlan100"),
		attachedPod("apps", "by-json", `[{"name":"by-resource","namespace":"vms","interface":"net1"}]`),
		attachedPod("default", "by-json-own-namespace", `[{"name":"of-a-network"}]`),
		attachedPod("vms", "virt-launcher-vm1-abcde", `[{"interface":"pod37a8eec1ce1","name":"chained","namespace":"vms"}]`),
		attachedPod("default", "on-the-other", "other"),
		attachedPod("default", "bad-json", `[{"name":`),
		attachedPod("default", "plain", ""),
		attachedPod("default", "on-a-macvlan", "macvlan-on-it"),
		// In place of the pod network.
		{ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "by-default-network",
			Annotations: map[string]string{podDefaultNetworkAnnotation: "vms/ipvlan-on-it"}}},
		// Its attachment is gone; it still asks for the bridge's resource.
		asksFor(attachedPod("vms", "virt-launcher-vm2-fghij", "deleted"), "brlab"),
		asksFor(attachedPod("vms", "asks-for-another", "deleted"), "br-other"),
		limitsOnly, initContainer,
		ended, failed,
	}
	vms := []unstructured.Unstructured{
		machine("vms", "stopped", "chained"),
		machine("vms", "elsewhere", "default/vlan100"),
		machine("vms", "pod-network-only"),
		machine("default", "on-the-other", "other"),
	}
	got := bridgeUsers([]string{"brlab", "br-unused"}, nads, pods, vms)
	want := bridgeUse{
		// Not the one k4all made for a ClusterNetwork: that network holds the
		// bridge by itself.
		attachments: []string{"default/macvlan-on-it", "default/odd-master", "default/odd-plugin", "default/odd-plugins", "default/vlan100",
			"vms/by-resource", "vms/chained", "vms/ipvlan-on-it"},
		machines: []string{"vms/elsewhere", "vms/stopped"},
		pods: []string{"apps/by-default-network", "apps/by-json", "apps/other-namespace", "default/by-json-own-namespace", "default/by-name",
			"default/by-names", "default/on-a-macvlan", "vms/init-container", "vms/limits-only", "vms/virt-launcher-vm1-abcde",
			"vms/virt-launcher-vm2-fghij"},
	}
	if use := got["brlab"]; !slices.Equal(use.attachments, want.attachments) || !slices.Equal(use.machines, want.machines) ||
		!slices.Equal(use.pods, want.pods) {
		t.Errorf("brlab is used by\n %+v, want\n %+v", use, want)
	}
	if got["br-unused"].any() {
		t.Errorf("a bridge nothing names is used by %+v", got["br-unused"])
	}
	if _, asked := got["br-other"]; asked {
		t.Errorf("a bridge that was not asked for: %+v", got["br-other"])
	}

	// Without an attachment that names the bridge, only a pod that asks for
	// the bridge's resource is known to be on it, whatever the other pods and
	// the VirtualMachines say.
	got = bridgeUsers([]string{"brlab"}, nil, pods, vms)
	if use := got["brlab"]; len(use.attachments)+len(use.machines) != 0 || !slices.Equal(use.pods, []string{"vms/init-container", "vms/limits-only", "vms/virt-launcher-vm2-fghij"}) {
		t.Errorf("without any NetworkAttachmentDefinition: %+v", got)
	}
}

// workloadsFirst is how the message of a bridge with networks and pods or
// VirtualMachines on it ends, before heldDeleteNote.
const workloadsFirst = "delete the pods and VirtualMachines, or take them off the bridge, first, and the networks only after them: " +
	"once a network is deleted, what is attached through it no longer holds the bridge"

// The message names at most ten users, and counts the rest. It says that the
// delete waits and cannot be taken back, and, with networks and workloads on
// the bridge, that the networks go last.
func TestInUseMessage(t *testing.T) {
	many := func(prefix string, n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("%s%02d", prefix, i)
		}
		return out
	}
	for name, c := range map[string]struct {
		networks []string
		use      bridgeUse
		want     string
	}{
		"nothing": {want: ""},
		"networks, as it always said": {networks: []string{"storage", "backup"},
			want: "the bridge is not removed: it has the networks backup, storage on it; delete them first" +
				". The delete waits for that, and cannot be taken back"},
		// The networks last: a deleted network takes its attachments with
		// it, and the pods on them then hold nothing.
		"a network and a pod on it": {networks: []string{"vms"}, use: bridgeUse{pods: []string{"default/attached"}},
			want: "the bridge is not removed: it has the networks vms on it; the pod default/attached is attached to it; " + workloadsFirst + heldDeleteNote},
		"one of each": {networks: []string{"storage"},
			use: bridgeUse{attachments: []string{"default/vlan100"}, machines: []string{"vms/vm1"}, pods: []string{"vms/virt-launcher-vm1-abcde"}},
			want: "the bridge is not removed: it has the networks storage on it; " +
				"the NetworkAttachmentDefinition default/vlan100, which k4all did not make, names it; " +
				"the VirtualMachine vms/vm1 attaches to it; the pod vms/virt-launcher-vm1-abcde is attached to it; " +
				"delete the pods and VirtualMachines, or take them off the bridge, first, and the networks only after them: " +
				"once a network is deleted, what is attached through it no longer holds the bridge" +
				". The delete waits for that, and cannot be taken back"},
		"more than ten": {use: bridgeUse{attachments: many("default/nad", 2), machines: many("vms/vm", 9), pods: many("vms/pod", 30)},
			want: "the bridge is not removed: the NetworkAttachmentDefinitions default/nad00, default/nad01, which k4all did not make, name it; " +
				"the VirtualMachines vms/vm00, vms/vm01, vms/vm02, vms/vm03, vms/vm04, vms/vm05, vms/vm06, vms/vm07 and 1 more attach to it; " +
				"30 pods are attached to it; delete them, or take them off the bridge, first" + heldDeleteNote},
	} {
		if got := inUseMessage(c.networks, c.use); got != c.want {
			t.Errorf("%s:\n got  %q\n want %q", name, got, c.want)
		}
	}
	long := inUseMessage(many("lan", 4), bridgeUse{attachments: many("default/nad", 400), machines: many("vms/vm", 400), pods: many("vms/pod", 4000)})
	if named := strings.Count(long, "lan0") + strings.Count(long, "default/nad"); named != bridgeUsersNamed || len(long) > 600 {
		t.Errorf("a bridge with thousands of users names %d of them in %d characters: %q", named, len(long), long)
	}
}

// usedBridgeLab is a node with the bridge brlab, made by k4all, on a cluster
// with Multus.
func usedBridgeLab(t *testing.T) (*networkLab, *events.FakeRecorder) {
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
	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	lab.reports("net-w1", bridgeOnly())
	lab.reconcile()
	if got := lab.bridge(labBrlab); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Fatalf("the bridge is not on the node: %+v", got.Status)
	}
	return lab, rec
}

// uses creates an object that uses the bridge, and deletes it with the test.
func (l *networkLab) uses(obj client.Object) {
	l.t.Helper()
	l.create(obj)
	l.t.Cleanup(func() { l.letsGo(obj) })
}

// letsGo deletes an object that used the bridge, at once.
func (l *networkLab) letsGo(obj client.Object) {
	l.t.Helper()
	if err := l.c.Delete(context.Background(), obj, client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
		l.t.Fatalf("delete %s: %v", obj.GetName(), err)
	}
}

// held reconciles and tells what the InUse condition of the bridge, which
// is being deleted, says: "" when it has none. The node keeps the bridge.
func (l *networkLab) held() string {
	l.t.Helper()
	requeue := l.reconcile()
	b := l.bridge(labBrlab)
	c := meta.FindStatusCondition(b.Status.Conditions, bridgeInUseCondition)
	if c == nil {
		return ""
	}
	if c.Status != metav1.ConditionTrue || c.Reason != bridgeInUseReason || b.Status.Message != c.Message {
		l.t.Errorf("the InUse condition: %+v; status.message %q", c, b.Status.Message)
	}
	if len(b.Finalizers) == 0 {
		l.t.Error("a bridge in use lost its finalizer")
	}
	if absent := absentIn(l.nncp("net-w1")); len(absent) != 0 {
		l.t.Errorf("a bridge in use is being removed from the node: %v", absent)
	}
	if b.Status.Phase != k4allv1alpha1.NetworkPhaseReady || bridgeNode(b, "net-w1").Phase != k4allv1alpha1.NetworkPhaseReady {
		l.t.Errorf("a bridge in use is still on its nodes, as it was: %s, %+v", b.Status.Phase, b.Status.Nodes)
	}
	if requeue <= 0 || requeue > bridgeInUsePoll {
		l.t.Errorf("a bridge in use is looked at again in %s, want within %s", requeue, bridgeInUsePoll)
	}
	return c.Message
}

// removed plays nmstate removing the bridge from the node, and tells
// whether the NetworkBridge is gone then.
func (l *networkLab) removed() bool {
	l.t.Helper()
	if absent := absentIn(l.nncp("net-w1")); !slices.Contains(absent, ifaceKey(nmstateOVSBridge, labBrlab)) {
		l.t.Errorf("the NNCP does not remove the bridge that nothing uses: %v", absent)
		return false
	}
	l.enacts("net-w1", "Available", "")
	l.reports("net-w1", plainNode())
	l.reconcile()
	l.reconcile()
	err := l.c.Get(context.Background(), types.NamespacedName{Name: labBrlab}, &k4allv1alpha1.NetworkBridge{})
	return apierrors.IsNotFound(err)
}

// A bridge that is deleted while a hand-made attachment names it, and a pod
// is attached through it, stays on the node until both are gone. The cluster
// has no KubeVirt: that is no error.
func TestNetwork_BridgeInUseByAnAttachmentAndAPod(t *testing.T) {
	lab, rec := usedBridgeLab(t)
	ctx := context.Background()
	nad := handNAD("default", "vlan100", fmt.Sprintf(ovsConfig, labBrlab))
	lab.uses(&nad)
	// One on another bridge, and a pod on it, hold nothing.
	other := handNAD("default", "elsewhere", fmt.Sprintf(ovsConfig, "br-other"))
	lab.uses(&other)
	bystander := attachedPod("default", "bystander", "elsewhere")
	lab.uses(&bystander)
	pod := attachedPod("default", "attached", "vlan100")
	lab.uses(&pod)
	recorded(rec)

	if err := lab.c.Delete(ctx, lab.bridge(labBrlab)); err != nil {
		t.Fatal(err)
	}
	want := "the bridge is not removed: the NetworkAttachmentDefinition default/vlan100, which k4all did not make, names it; " +
		"the pod default/attached is attached to it; delete them, or take them off the bridge, first" + heldDeleteNote
	if got := lab.held(); got != want {
		t.Errorf("held by an attachment and a pod:\n got  %q\n want %q", got, want)
	}
	if got := recorded(rec); len(got) != 1 || !strings.Contains(got[0], "Warning "+bridgeInUseReason) || !strings.Contains(got[0], "default/attached") {
		t.Errorf("the events of a bridge in use: %q", got)
	}
	// Looked at again with nothing changed: no second Event.
	if got := lab.held(); got != want {
		t.Errorf("held still: %q", got)
	}
	if got := recorded(rec); len(got) != 0 {
		t.Errorf("an Event for every look at a bridge in use: %q", got)
	}

	// The pod goes: the attachment still holds the bridge, and says so anew.
	lab.letsGo(&pod)
	want = "the bridge is not removed: the NetworkAttachmentDefinition default/vlan100, which k4all did not make, names it; delete them first" + heldDeleteNote
	if got := lab.held(); got != want {
		t.Errorf("held by an attachment:\n got  %q\n want %q", got, want)
	}
	if got := recorded(rec); len(got) != 1 || strings.Contains(got[0], "default/attached") {
		t.Errorf("the events once the pod is gone: %q", got)
	}

	// The attachment goes: the bridge is removed from the node, then let go.
	lab.letsGo(&nad)
	lab.reconcile()
	if c := meta.FindStatusCondition(lab.bridge(labBrlab).Status.Conditions, bridgeInUseCondition); c != nil {
		t.Errorf("a bridge nothing uses any more: %+v", c)
	}
	if !lab.removed() {
		t.Error("the bridge nothing uses any more is still there")
	}
}

// A pod that has ended holds nothing, and neither does an attachment of
// k4all's own: the bridge of a network that is deleted with it goes.
func TestNetwork_BridgeInUseNotByAnEndedPod(t *testing.T) {
	lab, _ := usedBridgeLab(t)
	ctx := context.Background()
	nad := handNAD("default", "vlan100", fmt.Sprintf(ovsConfig, labBrlab))
	nad.SetLabels(map[string]string{k4allv1alpha1.NetworkManagedByLabel: labelTrue, networkNameLabel: "vlan100"})
	lab.uses(&nad)
	pod := attachedPod("default", "ended", "vlan100")
	lab.uses(&pod)
	pod.Status.Phase = corev1.PodSucceeded
	if err := lab.c.Status().Update(ctx, &pod); err != nil {
		t.Fatal(err)
	}
	if err := lab.c.Delete(ctx, lab.bridge(labBrlab)); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	if c := meta.FindStatusCondition(lab.bridge(labBrlab).Status.Conditions, bridgeInUseCondition); c != nil {
		t.Errorf("held by a pod that has ended: %+v", c)
	}
	if !lab.removed() {
		t.Error("the bridge is still there")
	}
}

// A pod attached through the attachment of a ClusterNetwork holds the bridge
// with the network, and the network's own attachment is not listed.
func TestNetwork_BridgeInUseByANetworkAndItsPod(t *testing.T) {
	lab, _ := usedBridgeLab(t)
	ctx := context.Background()
	n := testNetwork("vms", labBrlab, 100, nil)
	n.Spec.WorkloadAccess = &k4allv1alpha1.NetworkWorkloadAccess{Enabled: true}
	lab.create(&n)
	lab.reconcile()
	pod := attachedPod("default", "attached", "vms")
	lab.uses(&pod)
	if err := lab.c.Delete(ctx, lab.bridge(labBrlab)); err != nil {
		t.Fatal(err)
	}
	want := "the bridge is not removed: it has the networks vms on it; the pod default/attached is attached to it; " +
		workloadsFirst + heldDeleteNote
	if got := lab.held(); got != want {
		t.Errorf("held by a network and its pod:\n got  %q\n want %q", got, want)
	}
	lab.letsGo(&pod)
	want = "the bridge is not removed: it has the networks vms on it; delete them first" + heldDeleteNote
	if got := lab.held(); got != want {
		t.Errorf("held by a network:\n got  %q\n want %q", got, want)
	}
	if err := lab.c.Delete(ctx, lab.network("vms")); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	lab.reconcile()
	if !lab.removed() {
		t.Error("the bridge whose network is gone is still there")
	}
}

// A VirtualMachine whose spec names an attachment on the bridge holds it,
// running or not; the pod of a running one holds it too.
func TestNetwork_BridgeInUseByAVirtualMachine(t *testing.T) {
	lab, _ := usedBridgeLab(t)
	virtWorkloadAPIs(t)
	lab.c = envtestClient(t)
	lab.r.Client, lab.r.APIReader = lab.c, lab.c
	ctx := context.Background()
	nad := handNAD("default", "vlan100", fmt.Sprintf(ovsConfig, labBrlab))
	lab.uses(&nad)
	stopped := machine("default", "stopped", "vlan100")
	lab.uses(&stopped)
	unattached := machine("default", "unattached")
	lab.uses(&unattached)
	launcher := attachedPod("default", "virt-launcher-running-x7k2p", `[{"interface":"pod37a8eec1ce1","name":"vlan100","namespace":"default"}]`)
	lab.uses(&launcher)

	if err := lab.c.Delete(ctx, lab.bridge(labBrlab)); err != nil {
		t.Fatal(err)
	}
	want := "the bridge is not removed: the NetworkAttachmentDefinition default/vlan100, which k4all did not make, names it; " +
		"the VirtualMachine default/stopped attaches to it; the pod default/virt-launcher-running-x7k2p is attached to it; " +
		"delete them, or take them off the bridge, first" + heldDeleteNote
	if got := lab.held(); got != want {
		t.Errorf("held by a VirtualMachine:\n got  %q\n want %q", got, want)
	}
	lab.letsGo(&launcher)
	// The VirtualMachine is taken off the network, not deleted.
	current := &unstructured.Unstructured{}
	current.SetGroupVersionKind(vmGVK)
	if err := lab.c.Get(ctx, client.ObjectKeyFromObject(&stopped), current); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedSlice(current.Object, []interface{}{map[string]interface{}{"name": "default", "pod": map[string]interface{}{}}},
		"spec", "template", "spec", "networks")
	if err := lab.c.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	if got := lab.held(); strings.Contains(got, "VirtualMachine") || strings.Contains(got, "pod") || !strings.Contains(got, "default/vlan100") {
		t.Errorf("once the VirtualMachine is off the network: %q", got)
	}
	lab.letsGo(&nad)
	lab.reconcile()
	if !lab.removed() {
		t.Error("the bridge nothing uses any more is still there")
	}
}

// A cluster without Multus's kind and without KubeVirt's: nothing can be
// attached to a bridge, whatever a pod's annotation says, and its removal
// reads neither kind.
func TestNetwork_BridgeInUseWithoutMultusAndKubeVirt(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	lab.reports("net-w1", plainNode())
	b := testBridge(labBrlab, nics("ens19"))
	lab.create(&b)
	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	lab.reports("net-w1", bridgeOnly())
	lab.reconcile()
	pod := attachedPod("default", "asks-in-vain", "vlan100")
	lab.uses(&pod)
	// It asks for the resource of another bridge.
	other := asksFor(attachedPod("default", "on-another", ""), "br-other")
	lab.uses(&other)
	if err := lab.c.Delete(context.Background(), lab.bridge(labBrlab)); err != nil {
		t.Fatal(err)
	}
	if requeue := lab.reconcile(); requeue == bridgeInUsePoll {
		t.Errorf("a bridge nothing can use is looked at again as one in use (%s)", requeue)
	}
	if c := meta.FindStatusCondition(lab.bridge(labBrlab).Status.Conditions, bridgeInUseCondition); c != nil {
		t.Errorf("without Multus: %+v", c)
	}
	if !lab.removed() {
		t.Error("the bridge is still there")
	}
}

// An unconfirmed new bridge that something came to use is deleted by the
// operator, as any; it stays on the nodes while it is used.
func TestNetwork_UnconfirmedBridgeInUseStaysOnTheNodes(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	serveCRDs(t, "multus.yaml")
	lab.c = envtestClient(t)
	lab.r.Client, lab.r.APIReader = lab.c, lab.c
	lab.reports("net-w1", plainNode())
	b := testBridge(labBrlab, nics("ens19"))
	b.Annotations = confirmTimeout("2m")
	lab.create(&b)
	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	lab.reports("net-w1", bridgeOnly())
	lab.reconcile()
	nad := handNAD("default", "vlan100", fmt.Sprintf(ovsConfig, labBrlab))
	lab.uses(&nad)
	lab.now = lab.now.Add(3 * time.Minute)
	lab.reconcile()
	if lab.bridge(labBrlab).DeletionTimestamp.IsZero() {
		t.Fatal("the bridge nobody confirmed is not being deleted")
	}
	if got := lab.held(); !strings.Contains(got, "default/vlan100") {
		t.Errorf("an unconfirmed bridge in use: %q", got)
	}
	if c := lab.bridge(labBrlab).Status.Confirmation; c == nil || c.State != confirmationReverting || !strings.Contains(c.Message, "default/vlan100") {
		t.Errorf("its confirmation: %+v", c)
	}
	// Reverting holds every upgrade and CNI switch, for as long as the bridge
	// is used: the bridge says so.
	lab.reconcile()
	if got := lab.held(); !strings.HasSuffix(got, "The bridge was not confirmed and is being undone: until it is gone, upgrades and CNI switches wait") {
		t.Errorf("an unconfirmed bridge in use does not say that upgrades wait: %q", got)
	}
	lab.letsGo(&nad)
	lab.reconcile()
	if !lab.removed() {
		t.Error("the bridge is still there")
	}
}

// A macvlan on the bridge's own interface holds the bridge as an ovs
// attachment does. So does a pod whose attachment was deleted while it ran,
// when it asks for the bridge's ovs-cni resource (the pod of a VM does):
// nothing else in the cluster says which bridge such a pod is on.
func TestNetwork_BridgeInUseByAMacvlanAndByAPodWhoseAttachmentIsGone(t *testing.T) {
	lab, _ := usedBridgeLab(t)
	nad := handNAD("default", "macvlan-on-it", fmt.Sprintf(`{"cniVersion":"0.4.0","type":"macvlan","master":"%s"}`, labBrlab))
	lab.uses(&nad)
	pod := asksFor(attachedPod("default", "virt-launcher-vm1-abcde", "deleted-meanwhile"), labBrlab)
	lab.uses(&pod)
	// It asks for the resource of another bridge.
	bystander := asksFor(attachedPod("default", "bystander", "deleted-meanwhile"), "br-other")
	lab.uses(&bystander)

	if err := lab.c.Delete(context.Background(), lab.bridge(labBrlab)); err != nil {
		t.Fatal(err)
	}
	want := "the bridge is not removed: the NetworkAttachmentDefinition default/macvlan-on-it, which k4all did not make, names it; " +
		"the pod default/virt-launcher-vm1-abcde is attached to it; delete them, or take them off the bridge, first" + heldDeleteNote
	if got := lab.held(); got != want {
		t.Errorf("held by a macvlan and a pod:\n got  %q\n want %q", got, want)
	}
	lab.letsGo(&nad)
	want = "the bridge is not removed: the pod default/virt-launcher-vm1-abcde is attached to it; delete them, or take them off the bridge, first" + heldDeleteNote
	if got := lab.held(); got != want {
		t.Errorf("held by a pod whose attachment is gone:\n got  %q\n want %q", got, want)
	}
	lab.letsGo(&pod)
	lab.reconcile()
	if !lab.removed() {
		t.Error("the bridge nothing uses any more is still there")
	}
}

// failingReads is a client whose List fails where fail says so, and whose Get
// of a CustomResourceDefinition fails with crd when that is set.
type failingReads struct {
	client.Client
	fail func(list client.ObjectList) error
	crd  error
}

func (f failingReads) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := f.fail(list); err != nil {
		return err
	}
	return f.Client.List(ctx, list, opts...)
}

func (f failingReads) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if f.crd != nil && obj.GetObjectKind().GroupVersionKind().Kind == "CustomResourceDefinition" {
		return f.crd
	}
	return f.Client.Get(ctx, key, obj, opts...)
}

// A read that fails is not "nothing uses the bridge": the reconcile ends with
// the error, the node's policy is not written, and the bridge keeps its
// finalizer. A held delete is a standing order, asked again at every
// reconcile for as long as the hold lasts: one wrong "nothing" executes it.
// So "the cluster has no such kind" is believed only when the kind's
// CustomResourceDefinition is not there: an API server, or a discovery, that
// is still starting gives the same answer while the kind exists.
func TestNetwork_BridgeInUseStaysWhenAReadFails(t *testing.T) {
	nadList := func(list client.ObjectList) bool {
		return list.GetObjectKind().GroupVersionKind().Kind == nadGVK.Kind+"List"
	}
	podList := func(list client.ObjectList) bool { _, pods := list.(*corev1.PodList); return pods }
	multus := schema.GroupResource{Group: nadGVK.Group, Resource: "network-attachment-definitions"}
	for _, tc := range []struct {
		name string
		// fails is the list that fails, with err.
		fails func(client.ObjectList) bool
		err   error
		// crd is the error of the read of the kind's CRD; nil: it is read.
		crd  error
		says string
	}{
		{name: "the attachments cannot be listed: forbidden", fails: nadList,
			err: apierrors.NewForbidden(multus, "", errors.New("RBAC")), says: "list NetworkAttachmentDefinition"},
		{name: "the attachments cannot be listed: the API server times out", fails: nadList,
			err: apierrors.NewServerTimeout(multus, "list", 1), says: "list NetworkAttachmentDefinition"},
		{name: "the pods cannot be listed", fails: podList,
			err: apierrors.NewInternalError(errors.New("etcd is away")), says: "list Pods"},
		{name: "the discovery says no such kind, and the cluster has it", fails: nadList,
			err:  &meta.NoKindMatchError{GroupKind: nadGVK.GroupKind(), SearchedVersions: []string{nadGVK.Version}},
			says: "though the cluster has the kind"},
		{name: "the API server says not found, and the cluster has the kind", fails: nadList,
			err: apierrors.NewNotFound(multus, ""), says: "though the cluster has the kind"},
		{name: "no such kind, and whether the cluster has it cannot be read", fails: nadList,
			err: &meta.NoKindMatchError{GroupKind: nadGVK.GroupKind(), SearchedVersions: []string{nadGVK.Version}},
			crd: apierrors.NewServiceUnavailable("the API server is starting"), says: "cannot be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lab, _ := usedBridgeLab(t)
			nad := handNAD("default", "vlan100", fmt.Sprintf(ovsConfig, labBrlab))
			lab.uses(&nad)
			pod := asksFor(attachedPod("default", "attached", "vlan100"), labBrlab)
			lab.uses(&pod)
			if err := lab.c.Delete(context.Background(), lab.bridge(labBrlab)); err != nil {
				t.Fatal(err)
			}
			before := lab.nncp("net-w1").GetGeneration()
			reads := failingReads{Client: lab.c, crd: tc.crd, fail: func(list client.ObjectList) error {
				if tc.fails(list) {
					return tc.err
				}
				return nil
			}}
			lab.r.Client, lab.r.APIReader = reads, reads

			for range 2 {
				_, err := lab.r.Reconcile(context.Background(), networkRequest)
				if err == nil || !strings.Contains(err.Error(), tc.says) {
					t.Fatalf("the reconcile ends with %v, want an error that says %q", err, tc.says)
				}
			}

			if after := lab.nncp("net-w1").GetGeneration(); after != before {
				t.Errorf("the node's policy was written (generation %d, was %d): %v", after, before, absentIn(lab.nncp("net-w1")))
			}
			if got := lab.bridge(labBrlab); !slices.Contains(got.Finalizers, networkFinalizer) {
				t.Errorf("the bridge lost its finalizer: %v", got.Finalizers)
			}

			// The read works again: held, by name.
			lab.r.Client, lab.r.APIReader = lab.c, lab.c
			lab.reconcile()
			if got := lab.held(); !strings.Contains(got, "default/vlan100") || !strings.Contains(got, "default/attached") {
				t.Errorf("once the read works: %q", got)
			}
			if after := lab.nncp("net-w1").GetGeneration(); after != before {
				t.Errorf("the node's policy was written (generation %d, was %d)", after, before)
			}
		})
	}
}
