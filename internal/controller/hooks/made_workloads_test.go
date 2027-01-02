package hooks

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// gpillon/k4all-operator#195: what the operator of a component makes, as each
// hook reads it (RolloutReporter). The clusters of these tests have nodes "a"
// and up; a DaemonSet has one pod on each, by the node's name.

func aNode(name string, change ...func(*corev1.Node)) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	for _, c := range change {
		c(n)
	}
	return n
}

func away(n *corev1.Node)     { n.Status.Conditions[0].Status = corev1.ConditionUnknown }
func cordoned(n *corev1.Node) { n.Spec.Unschedulable = true }

// madeSet is a DaemonSet with the container main at image.
func madeSet(namespace, name, main, image string, desired, updated, available int32) *appsv1.DaemonSet {
	labels := map[string]string{"app": name}
	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, UID: types.UID(name), Generation: 2},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{HostNetwork: true, Containers: []corev1.Container{{Name: main, Image: image}}}},
		},
		Status: appsv1.DaemonSetStatus{ObservedGeneration: 2, DesiredNumberScheduled: desired, UpdatedNumberScheduled: updated,
			NumberReady: available, NumberAvailable: available, NumberUnavailable: desired - available},
	}
}

// podOf is the pod of d on node, five minutes old, whose container waits with
// reason ("" runs and is ready).
func podOf(d *appsv1.DaemonSet, node, reason string) *corev1.Pod {
	image := d.Spec.Template.Spec.Containers[0].Image
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: d.Namespace, Name: d.Name + "-" + node,
			Labels:            map[string]string{"app": d.Name, appsv1.DefaultDaemonSetUniqueLabelKey: "new"},
			CreationTimestamp: metav1.NewTime(time.Now().Add(-5 * time.Minute)),
			OwnerReferences:   []metav1.OwnerReference{*metav1.NewControllerRef(d, appsv1.SchemeGroupVersion.WithKind("DaemonSet"))}},
		Spec: corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue}, {Type: corev1.PodReadyToStartContainers, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{Name: "main", Image: image}}},
	}
	if reason != "" {
		p.Status.Conditions[0].Status = corev1.ConditionFalse
		p.Status.ContainerStatuses[0].State.Waiting = &corev1.ContainerStateWaiting{Reason: reason}
	}
	return p
}

// revisionOf is the last revision of d, the one of podOf's pods.
func revisionOf(d *appsv1.DaemonSet) *appsv1.ControllerRevision {
	return &appsv1.ControllerRevision{Revision: 2, ObjectMeta: metav1.ObjectMeta{Namespace: d.Namespace, Name: d.Name + "-new",
		Labels:          map[string]string{"app": d.Name, appsv1.DefaultDaemonSetUniqueLabelKey: "new"},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(d, appsv1.SchemeGroupVersion.WithKind("DaemonSet"))}}}
}

// before makes p a pod of the revision before.
func before(p *corev1.Pod) *corev1.Pod {
	p.Labels[appsv1.DefaultDaemonSetUniqueLabelKey] = "old"
	return p
}

// notReady makes p a pod that runs for so long, and is not ready.
func notReady(p *corev1.Pod, runs time.Duration) *corev1.Pod {
	p.Status.Conditions[0].Status = corev1.ConditionFalse
	p.Status.ContainerStatuses[0].State.Running = &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(time.Now().Add(-runs))}
	return p
}

// noVolume makes p a pod whose node does not have a volume of it.
func noVolume(p *corev1.Pod) *corev1.Pod {
	p.Status.Conditions[1].Status = corev1.ConditionFalse
	return p
}

func young(p *corev1.Pod) *corev1.Pod {
	p.CreationTimestamp = metav1.NewTime(time.Now().Add(-30 * time.Second))
	return p
}

// customResource is a custom resource of which only its existence counts.
func customResource(apiVersion, kind, namespace, name string, spec map[string]interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{"spec": spec}}
	u.SetAPIVersion(apiVersion)
	u.SetKind(kind)
	u.SetNamespace(namespace)
	u.SetName(name)
	return u
}

type lookCase struct {
	objects []client.Object
	want    string // a part of what is waited for, "" when nothing is
}

func checkLooks(t *testing.T, hook Hook, version string, cases map[string]lookCase) {
	t.Helper()
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			cl := fake.NewClientBuilder().WithObjects(c.objects...).Build()
			got, gone := hook.(RolloutReporter).RolloutWaits(context.Background(), cl, version)
			if gone || (c.want == "") != (got == "") || !strings.Contains(got, c.want) || strings.Contains(got, "\n") {
				t.Errorf("RolloutWaits = (%q, %t), want %q", got, gone, c.want)
			}
		})
	}
}

func TestCalicoHook_RolloutWaits(t *testing.T) {
	const oldImage, newImage = "quay.io/calico/node:v3.32.4", "quay.io/calico/node:v3.33.1"
	installation := customResource("operator.tigera.io/v1", "Installation", "", "default", map[string]interface{}{})
	node := func(image string, desired, updated, available int32) *appsv1.DaemonSet {
		return madeSet("calico-system", "calico-node", "calico-node", image, desired, updated, available)
	}
	one, two, three := node(newImage, 1, 1, 0), node(newImage, 2, 1, 0), node(newImage, 3, 1, 2)
	checkLooks(t, NewCalicoHook(nil, logr.Discard()), "v3.33.1", map[string]lookCase{
		"no Installation": {objects: []client.Object{aNode("a")}},
		"calico-node is not there yet": {objects: []client.Object{installation, aNode("a")},
			want: "daemonset calico-system/calico-node: its operator has not made it yet"},
		"calico-node is of the version before": {objects: []client.Object{installation, aNode("a"), node(oldImage, 1, 1, 1)},
			want: "daemonset calico-system/calico-node: it is of v3.32.4, and its operator is rolling out v3.33.1"},
		"calico-node is of the version before and a node is down": {
			objects: []client.Object{installation, aNode("a"), aNode("b", away), node(oldImage, 2, 2, 1)}, want: "it is of v3.32.4"},
		"calico-node rolls out": {objects: []client.Object{installation, aNode("a"), aNode("b"), node(newImage, 2, 1, 2)},
			want: "daemonset calico-system/calico-node: 1 of 2 pods are updated"},
		"one node, all runs":        {objects: []client.Object{installation, aNode("a"), node(newImage, 1, 1, 1)}},
		"one node that is cordoned": {objects: []client.Object{installation, aNode("a", cordoned), node(newImage, 1, 1, 1)}},
		"an image by its digest":    {objects: []client.Object{installation, aNode("a"), node("calico/node@sha256:0f", 1, 1, 1)}},
		// calico-node is not ready without a BGP peer, and the only one is away.
		"the only other node is down": {objects: []client.Object{installation, aNode("a"), aNode("b", away), two, revisionOf(two),
			notReady(podOf(two, "a", ""), 5*time.Minute), before(podOf(two, "b", ""))}},
		"the only other node is down and the new pod has just started": {
			objects: []client.Object{installation, aNode("a"), aNode("b", away), two, revisionOf(two),
				notReady(podOf(two, "a", ""), 20*time.Second), before(podOf(two, "b", ""))},
			want: "0 of 1 pods on the nodes that are up are updated and available (down: b)"},
		"the new pod crashes and a node is down": {
			objects: []client.Object{installation, aNode("a"), aNode("b", away), two, revisionOf(two),
				podOf(two, "a", "CrashLoopBackOff"), before(podOf(two, "b", ""))},
			want: "container main: CrashLoopBackOff"},
		"the nodes that are up have it": {
			objects: []client.Object{installation, aNode("a"), aNode("b"), aNode("c", away), three, revisionOf(three),
				podOf(three, "a", ""), notReady(podOf(three, "b", ""), 5*time.Minute), before(podOf(three, "c", ""))}},
		// The pod of the node that is down is the one that may be unavailable.
		"a node that is down holds up the others": {
			objects: []client.Object{installation, aNode("a"), aNode("b"), aNode("c", away), three, revisionOf(three),
				podOf(three, "a", ""), before(podOf(three, "b", "")), before(podOf(three, "c", ""))},
			want: "1 of 2 pods on the nodes that are up are updated and available (down: c). A node that is down can hold up"},
		// Only the nmstate handler is allowed to miss a volume.
		"a volume that is not there": {
			objects: []client.Object{installation, aNode("a"), one, noVolume(podOf(one, "a", "ContainerCreating"))},
			want:    "0 of 1 pods are available"},
		"the image cannot be pulled": {
			objects: []client.Object{installation, aNode("a"), aNode("b"), two, podOf(two, "a", "ImagePullBackOff")},
			want:    "container main: ImagePullBackOff (image " + newImage + ")"},
		"the image cannot be pulled and a node is down": {
			objects: []client.Object{installation, aNode("a"), aNode("b", away), two, podOf(two, "a", "ImagePullBackOff")},
			want:    "container main: ImagePullBackOff (image " + newImage + ")"},
	})
}

// One pod after the other: more nodes take longer, up to the time that
// k4all-upgrade has for all components.
func TestCalicoHook_RolloutLimitFollowsTheNodes(t *testing.T) {
	for nodes, want := range map[int]time.Duration{1: 30, 20: 30, 30: 40, 35: 45, 200: 45} {
		if got := NewCalicoHook(nil, logr.Discard()).RolloutLimit(nodes); got != want*time.Minute {
			t.Errorf("%d nodes: %s, want %d minutes", nodes, got, want)
		}
	}
}

func TestNMStateHook_RolloutWaits(t *testing.T) {
	const oldImage, newImage = "quay.io/nmstate/kubernetes-nmstate-handler:v0.86.0", "quay.io/nmstate/kubernetes-nmstate-handler:v0.87.3"
	cr := customResource("nmstate.io/v1", "NMState", "", "nmstate", map[string]interface{}{})
	operator := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "nmstate", Name: "nmstate-operator"},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "nmstate-operator", Env: []corev1.EnvVar{{Name: "RELATED_IMAGE_HANDLER_IMAGE", Value: newImage}}}}}}}}
	handler := func(image string, desired, updated, available int32) *appsv1.DaemonSet {
		return madeSet("nmstate", "nmstate-handler", "nmstate-handler", image, desired, updated, available)
	}
	one, two := handler(newImage, 1, 1, 0), handler(newImage, 2, 2, 1)
	checkLooks(t, NewNMStateHook(nil, logr.Discard()), "v0.87.3", map[string]lookCase{
		"no NMState": {objects: []client.Object{aNode("a"), operator}},
		"the handler is not there yet": {objects: []client.Object{cr, operator, aNode("a")},
			want: "daemonset nmstate/nmstate-handler: its operator has not made it yet"},
		"the handler is of the version before": {objects: []client.Object{cr, operator, aNode("a"), handler(oldImage, 1, 1, 1)},
			want: "daemonset nmstate/nmstate-handler: its operator has not given it the image " + newImage + " yet"},
		"an operator that names no image": {objects: []client.Object{cr, aNode("a"), handler(oldImage, 1, 1, 1)}},
		"one node, all runs":              {objects: []client.Object{cr, operator, aNode("a"), handler(newImage, 1, 1, 1)}},
		"one node that is cordoned":       {objects: []client.Object{cr, operator, aNode("a", cordoned), handler(newImage, 1, 1, 1)}},
		"a node is down": {objects: []client.Object{cr, operator, aNode("a"), aNode("b", away), two, revisionOf(two),
			podOf(two, "a", ""), before(podOf(two, "b", ""))}},
		"the image cannot be pulled": {objects: []client.Object{cr, operator, aNode("a"), one, podOf(one, "a", "ErrImagePull")},
			want: "container main: ErrImagePull (image " + newImage + ")"},
		"the handler crashes": {objects: []client.Object{cr, operator, aNode("a"), one, podOf(one, "a", "CrashLoopBackOff")},
			want: "container main: CrashLoopBackOff"},
		// kind, and any host without NetworkManager.
		"a node without the D-Bus socket": {objects: []client.Object{cr, operator, aNode("a"), one, noVolume(podOf(one, "a", "ContainerCreating"))}},
		"a pod whose volumes come": {objects: []client.Object{cr, operator, aNode("a"), one, young(noVolume(podOf(one, "a", "ContainerCreating")))},
			want: "0 of 1 pods are available"},
		"a node without the socket and one that crashes": {
			objects: []client.Object{cr, operator, aNode("a"), aNode("b"), two,
				noVolume(podOf(two, "a", "ContainerCreating")), podOf(two, "b", "CrashLoopBackOff")},
			want: "1 of 2 pods are available"},
	})
}

func TestCephCSIDriversHook_RolloutWaits(t *testing.T) {
	const name = "rook-ceph.rbd.csi.ceph.com"
	const oldImage, newImage = "quay.io/cephcsi/cephcsi:v3.17.0", "quay.io/cephcsi/cephcsi:v3.18.2"
	driver := customResource("csi.ceph.io/v1", "Driver", "rook-ceph", name,
		map[string]interface{}{"imageSet": map[string]interface{}{"name": "k4all-cephcsi-v3.18.2"}})
	driver.SetAnnotations(map[string]string{"meta.helm.sh/release-name": "ceph-csi-drivers"})
	byHand := customResource("csi.ceph.io/v1", "Driver", "rook-ceph", "by-hand", map[string]interface{}{})
	set := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph", Name: "k4all-cephcsi-v3.18.2"},
		Data: map[string]string{"plugin": newImage}}
	controller := func(image string, available int32) *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "rook-ceph", Name: name + "-ctrlplugin"},
			Spec: appsv1.DeploymentSpec{Replicas: ptr.To(int32(1)), Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "csi-provisioner", Image: "csi-provisioner:v5"}, {Name: "csi-rbdplugin", Image: image}}}}},
			Status: appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: available}}
	}
	plugin := func(image string, desired, updated, available int32) *appsv1.DaemonSet {
		return madeSet("rook-ceph", name+"-nodeplugin", "csi-rbdplugin", image, desired, updated, available)
	}
	ceph := func(health string, osds int64) *unstructured.Unstructured {
		u := customResource("ceph.rook.io/v1", "CephCluster", "rook-ceph", "rook-ceph", map[string]interface{}{})
		u.Object["status"] = map[string]interface{}{"phase": "Progressing", "ceph": map[string]interface{}{"health": health},
			"storage": map[string]interface{}{"osd": map[string]interface{}{"storeType": map[string]interface{}{"bluestore": osds}}}}
		return u
	}
	runs := []client.Object{driver, set, controller(newImage, 1), plugin(newImage, 1, 1, 1)}
	with := func(objects ...client.Object) []client.Object { return append(objects, runs...) }
	two, bad := plugin(newImage, 2, 1, 1), plugin(newImage, 1, 1, 0)
	checkLooks(t, NewCephCSIDriversHook(nil, logr.Discard()), "1.1.2", map[string]lookCase{
		"no driver": {objects: []client.Object{aNode("a")}},
		"the driver's workloads are not there yet": {objects: []client.Object{driver, set, aNode("a")},
			want: "deployment rook-ceph/" + name + "-ctrlplugin: its operator has not made it yet"},
		"no node plugin yet": {objects: []client.Object{driver, set, aNode("a"), controller(newImage, 1)},
			want: "daemonset rook-ceph/" + name + "-nodeplugin: its operator has not made it yet"},
		"the controller plugin is of the image before": {
			objects: []client.Object{driver, set, aNode("a"), controller(oldImage, 1), plugin(newImage, 1, 1, 1)},
			want:    "-ctrlplugin: its operator has not given it the image " + newImage + " yet"},
		"the node plugin is of the image before": {
			objects: []client.Object{driver, set, aNode("a"), controller(newImage, 1), plugin(oldImage, 1, 1, 1)},
			want:    "-nodeplugin: its operator has not given it the image " + newImage + " yet"},
		"the controller plugin does not run": {
			objects: []client.Object{driver, set, aNode("a"), controller(newImage, 0), plugin(newImage, 1, 1, 1)},
			want:    "0 of 1 updated replicas are available"},
		"one node, all runs":             {objects: with(aNode("a"))},
		"a Ceph with a warning":          {objects: with(aNode("a"), ceph("HEALTH_WARN", 1))},
		"a Ceph without OSDs":            {objects: with(aNode("a"), ceph("HEALTH_ERR", 0))},
		"a driver that an admin made":    {objects: with(aNode("a"), byHand)},
		"every node is cordoned":         {objects: []client.Object{driver, set, aNode("a", cordoned), controller(newImage, 0), plugin(newImage, 1, 1, 1)}},
		"an image set that is not there": {objects: []client.Object{driver, aNode("a"), controller(oldImage, 1), plugin(oldImage, 1, 1, 1)}},
		"a node is down": {
			objects: []client.Object{driver, set, aNode("a"), aNode("b", away), controller(newImage, 1), two, revisionOf(two),
				podOf(two, "a", ""), before(podOf(two, "b", ""))}},
		"the image cannot be pulled": {
			objects: []client.Object{driver, set, aNode("a"), controller(newImage, 1), bad, podOf(bad, "a", "ImagePullBackOff")},
			want:    "container main: ImagePullBackOff (image " + newImage + ")"},
	})
}

// A cluster whose API server does not know the resource is as before: the
// component waits for the workloads of its own apply only.
func TestRolloutWaits_WithoutTheCRDNothingIsWaitedFor(t *testing.T) {
	unknown := &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "example.com", Kind: "Any"}}
	cl := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return unknown
		},
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return unknown },
	}).Build()
	registry := NewRegistry(cl, logr.Discard())
	for _, name := range []string{"calico", "nmstate", CephCSIDriversComponent} {
		reporter, ok := registry.Get(name).(RolloutReporter)
		if !ok {
			t.Fatalf("the hook of %s is no RolloutReporter", name)
		}
		if waits, gone := reporter.RolloutWaits(context.Background(), cl, "v1.0.0"); waits != "" || gone {
			t.Errorf("%s: (%q, %t), want nothing", name, waits, gone)
		}
	}
}
