package hooks

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// k4all-operator#198: TopoLVM was Installed with a node image that no node
// could pull. A node without the volume group stays allowed: lvmd crashes
// there, and topolvm-node waits for it in its init container.
func TestTopolvmHook_RolloutWaitsForTheImages(t *testing.T) {
	const image = "registry.example/topolvm:new"
	waiting := func(reason string) corev1.ContainerStatus {
		return corev1.ContainerStatus{Name: "main", Image: image, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}}
	}
	running := corev1.ContainerStatus{Name: "main", Image: image, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}
	// Two nodes, a and b. The pods are those of topolvm-node, or of another
	// DaemonSet when set names it; by node.
	type state struct {
		set              string
		init, containers map[string]corev1.ContainerStatus
		noSandbox        bool
		bDown            bool
		notUpdated       bool
		notSeen          bool
		foreign          bool
		deleted          bool
	}
	for name, c := range map[string]struct {
		state state
		want  string // "" when nothing is waited for
	}{
		"the pods run": {state: state{containers: map[string]corev1.ContainerStatus{"a": running, "b": running}}},
		"a node without the volume group: lvmd crashes": {
			state: state{set: "topolvm-lvmd-0", containers: map[string]corev1.ContainerStatus{"a": running, "b": waiting("CrashLoopBackOff")}}},
		"a node without the volume group: topolvm-node waits for lvmd": {state: state{
			init:       map[string]corev1.ContainerStatus{"b": running},
			containers: map[string]corev1.ContainerStatus{"a": running, "b": waiting("PodInitializing")}}},
		"the image cannot be pulled": {
			state: state{containers: map[string]corev1.ContainerStatus{"a": running, "b": waiting("ImagePullBackOff")}},
			want:  "daemonset topolvm-system/topolvm-node: pod topolvm-node-b on node b: container main: ImagePullBackOff (image " + image + ")"},
		"the image of an init container cannot be pulled": {
			state: state{init: map[string]corev1.ContainerStatus{"a": waiting("ErrImagePull")}, containers: map[string]corev1.ContainerStatus{"a": waiting("PodInitializing")}},
			want:  "pod topolvm-node-a on node a: container main: ErrImagePull"},
		"lvmd's image cannot be pulled": {
			state: state{set: "topolvm-lvmd-0", containers: map[string]corev1.ContainerStatus{"a": waiting("InvalidImageName")}},
			want:  "daemonset topolvm-system/topolvm-lvmd-0: pod topolvm-lvmd-0-a on node a: container main: InvalidImageName"},
		"a failed pull is said before one that goes on": {
			state: state{containers: map[string]corev1.ContainerStatus{"a": waiting("ContainerCreating"), "b": waiting("ErrImagePull")}},
			want:  "on node b: container main: ErrImagePull"},
		"the image is still being pulled": {
			state: state{containers: map[string]corev1.ContainerStatus{"a": running, "b": waiting("ContainerCreating")}},
			want:  "pod topolvm-node-b on node b: container main is being created (image " + image + ")"},
		"the pod waits for something of its node, not for the image": {
			state: state{noSandbox: true, containers: map[string]corev1.ContainerStatus{"b": waiting("ContainerCreating")}}},
		"on a node that is down": {
			state: state{bDown: true, containers: map[string]corev1.ContainerStatus{"a": running, "b": waiting("ImagePullBackOff")}}},
		"no pod is of the last revision yet": {
			state: state{notUpdated: true, containers: map[string]corev1.ContainerStatus{"a": running, "b": running}},
			want:  "topolvm-node: none of its pods is updated yet"},
		"no pod is of the last revision, and a node is down": {
			state: state{notUpdated: true, bDown: true, containers: map[string]corev1.ContainerStatus{"a": running}}},
		"the DaemonSet controller has not seen the change": {
			state: state{notSeen: true, containers: map[string]corev1.ContainerStatus{"a": running}},
			want:  "its controller has not seen the last change yet"},
		"another DaemonSet of the namespace": {
			state: state{set: "backup-agent", containers: map[string]corev1.ContainerStatus{"a": waiting("ImagePullBackOff")}}},
		"a pod that is not of the DaemonSet": {
			state: state{foreign: true, containers: map[string]corev1.ContainerStatus{"a": waiting("ImagePullBackOff")}}},
		"a pod on its way out": {
			state: state{deleted: true, containers: map[string]corev1.ContainerStatus{"a": waiting("ImagePullBackOff")}}},
	} {
		t.Run(name, func(t *testing.T) {
			s := c.state
			if s.set == "" {
				s.set = "topolvm-node"
			}
			labels := map[string]string{"app": s.set}
			set := &appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{Namespace: "topolvm-system", Name: s.set, UID: types.UID(s.set), Generation: 2},
				Spec:       appsv1.DaemonSetSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}},
				Status:     appsv1.DaemonSetStatus{ObservedGeneration: 2, DesiredNumberScheduled: 2, UpdatedNumberScheduled: 1}}
			if s.notUpdated {
				set.Status.UpdatedNumberScheduled = 0
			}
			if s.notSeen {
				set.Status.ObservedGeneration = 1
			}
			objects := []client.Object{set}
			for _, node := range []string{"a", "b"} {
				ready := corev1.ConditionTrue
				if node == "b" && s.bDown {
					ready = corev1.ConditionUnknown
				}
				objects = append(objects, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: node},
					Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}}}})
				main, hasPod := s.containers[node]
				if !hasPod {
					continue
				}
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "topolvm-system", Name: s.set + "-" + node, Labels: labels,
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(set, appsv1.SchemeGroupVersion.WithKind("DaemonSet"))}},
					Spec: corev1.PodSpec{NodeName: node}}
				sandbox := corev1.ConditionTrue
				if s.noSandbox {
					sandbox = corev1.ConditionFalse
				}
				pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReadyToStartContainers, Status: sandbox}}
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{main}
				if init, ok := s.init[node]; ok {
					pod.Status.InitContainerStatuses = []corev1.ContainerStatus{init}
				}
				if s.foreign {
					pod.OwnerReferences = nil
				}
				if s.deleted {
					now := metav1.Now()
					pod.DeletionTimestamp, pod.Finalizers = &now, []string{"example.com/keep"}
				}
				objects = append(objects, pod)
			}
			var h Hook = &TopolvmHook{}
			got, gone := h.(RolloutReporter).RolloutWaits(context.Background(), fake.NewClientBuilder().WithObjects(objects...).Build(), "17.4.0")
			if gone || (got == "") != (c.want == "") || !strings.Contains(got, c.want) {
				t.Errorf("RolloutWaits = (%q, %t), want %q", got, gone, c.want)
			}
		})
	}
}
