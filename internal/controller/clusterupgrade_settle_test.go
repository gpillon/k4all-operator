package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// setReady gives p the condition Ready with that status, since then.
func (b *upgradeTestbed) setReady(p *corev1.Pod, status corev1.ConditionStatus, since time.Time) {
	b.t.Helper()
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: status, LastTransitionTime: metav1.NewTime(since)}}
	if err := b.c.Status().Update(context.Background(), p); err != nil {
		b.t.Fatal(err)
	}
}

// The next node is not drained before the DaemonSet pods of the node that
// just finished are Ready, and an Event names the components that are Failed
// when it starts.
func TestClusterUpgrade_TheNextNodeWaitsForTheDaemonSetPods(t *testing.T) {
	done := upgradeNode("cu-cp", "bootstrap", nextRelease,
		k4allv1alpha1.NodeUpgradeCordonedAnnotation, "true",
		k4allv1alpha1.NodeUpgradeTargetAnnotation, nextRelease,
		k4allv1alpha1.NodeUpgradeDoneAnnotation, nextRelease)
	b := newUpgradeTestbed(t, done, upgradeNode("cu-w", "worker", "v2.5.0"))
	recorder := events.NewFakeRecorder(20)
	b.r.Recorder = recorder
	rm := &k4allv1alpha1.ReleaseManifest{ObjectMeta: metav1.ObjectMeta{Name: "k4all"},
		Spec: k4allv1alpha1.ReleaseManifestSpec{Components: map[string]k4allv1alpha1.ComponentSpec{
			"velero": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1"}}}}
	if err := b.c.Create(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.c.Delete(context.Background(), rm) })
	rm.Status.Components = map[string]k4allv1alpha1.ComponentStatus{
		"velero": {State: k4allv1alpha1.ComponentStateFailed, LastTransitionTime: metav1.Now()}}
	if err := b.c.Status().Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
	daemonSet := metav1.OwnerReference{APIVersion: "apps/v1", Kind: "DaemonSet", Name: "traefik", UID: "ds-uid", Controller: ptrTo(true)}
	agent := b.pod("traefik-a", daemonSet)
	b.setReady(agent, corev1.ConditionFalse, time.Now())
	b.reconcile()
	b.targetNextRelease()
	b.reconcile() // cu-cp is done

	cu := b.reconcile()
	if b.node("cu-w").Spec.Unschedulable || !strings.Contains(cu.Status.Message, "waiting for pod default/traefik-a on cu-cp to be Ready") {
		t.Fatalf("%q, cu-w cordoned %t: want the wait for the pod", cu.Status.Message, b.node("cu-w").Spec.Unschedulable)
	}

	// The states of the components are from before the hop until the release
	// controller has looked again.
	b.setReady(agent, corev1.ConditionTrue, time.Now())
	paused := func(status metav1.ConditionStatus, reason string) {
		meta.SetStatusCondition(&rm.Status.Conditions, metav1.Condition{Type: manifestReady, Status: status, Reason: reason})
		if err := b.c.Status().Update(context.Background(), rm); err != nil {
			t.Fatal(err)
		}
	}
	paused(metav1.ConditionFalse, pausedReason)
	cu = b.reconcile()
	if b.node("cu-w").Spec.Unschedulable || !strings.Contains(cu.Status.Message, "waiting for k4all to look at the components after the hop of cu-cp") {
		t.Fatalf("%q, cu-w cordoned %t: want the wait for the release controller", cu.Status.Message, b.node("cu-w").Spec.Unschedulable)
	}

	paused(metav1.ConditionFalse, componentsFailedReason)
	cu = b.reconcile()
	if !b.node("cu-w").Spec.Unschedulable || !strings.HasSuffix(cu.Status.Message, "components that are not Installed: velero (Failed)") {
		t.Fatalf("%q, cu-w cordoned %t: want its drain, and velero named", cu.Status.Message, b.node("cu-w").Spec.Unschedulable)
	}
	b.reconcile()
	const want = "Warning ComponentsNotInstalled the upgrade goes on with node cu-w, and there are components that are not Installed: velero (Failed)"
	told := 0
	for len(recorder.Events) > 0 {
		if e := <-recorder.Events; e == want {
			told++
		}
	}
	if told != 1 {
		t.Errorf("the Event about velero was recorded %d times, want once", told)
	}
}

// The next control plane is not drained while the etcd member of the last one is
// away (#260): first as for its DaemonSet pods, and past that time by the finding,
// until a person answers it or the member is back.
func TestClusterUpgrade_TheNextControlPlaneWaitsForEtcd(t *testing.T) {
	const last, next = "cu-a", "cu-b"
	control := func(name, role, release string, annotations ...string) *corev1.Node {
		n := upgradeNode(name, role, release, annotations...)
		n.Labels = map[string]string{"node-role.kubernetes.io/control-plane": ""}
		return n
	}
	b := newUpgradeTestbed(t, control(last, "bootstrap", nextRelease,
		k4allv1alpha1.NodeUpgradeCordonedAnnotation, "true",
		k4allv1alpha1.NodeUpgradeTargetAnnotation, nextRelease,
		k4allv1alpha1.NodeUpgradeDoneAnnotation, nextRelease),
		control(next, "control", "v2.5.0"), control("cu-c", "control", "v2.5.0"))
	members := map[string]*corev1.Pod{}
	for _, node := range []string{last, next, "cu-c"} {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: metav1.NamespaceSystem, Name: "etcd-" + node,
			Labels:      map[string]string{"component": "etcd", "tier": "control-plane"},
			Annotations: map[string]string{corev1.MirrorPodAnnotationKey: "x"}},
			Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "etcd", Image: "etcd"}}}}
		if err := b.c.Create(context.Background(), p); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = b.c.Delete(context.Background(), p, client.GracePeriodSeconds(0)) })
		b.setReady(p, corev1.ConditionTrue, time.Now())
		members[node] = p
	}
	b.setReady(members[last], corev1.ConditionFalse, time.Now())
	b.reconcile()
	b.targetNextRelease()
	b.reconcile() // cu-a is done
	waits := func(want string) {
		t.Helper()
		if cu := b.reconcile(); b.node(next).Spec.Unschedulable || !strings.Contains(cu.Status.Message, want) {
			t.Fatalf("%q, %s cordoned %t: want %q", cu.Status.Message, next, b.node(next).Spec.Unschedulable, want)
		}
	}
	waits("waiting for pod kube-system/etcd-cu-a on cu-a to be Ready")

	cu := b.reconcile()
	for i := range cu.Status.Nodes {
		if n := &cu.Status.Nodes[i]; n.Name == last {
			n.CompletedAt = ptrTo(metav1.NewTime(time.Now().Add(-10 * time.Minute)))
		}
	}
	if err := b.c.Status().Update(context.Background(), &cu); err != nil {
		t.Fatal(err)
	}
	waits(next + " is held: EtcdMemberAway kube-system/etcd-cu-a: etcd is not Ready on cu-a: the reboot of cu-b would leave 1 of 3 members")

	b.setReady(members[last], corev1.ConditionTrue, time.Now())
	if cu := b.reconcile(); !b.node(next).Spec.Unschedulable {
		t.Errorf("the member is back: %s is not cordoned, %q", next, cu.Status.Message)
	}
}
