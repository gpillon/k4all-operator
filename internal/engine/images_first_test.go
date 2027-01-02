package engine

import (
	"context"
	goerrors "errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const newAgent = "registry.example/agent:v2@sha256:22"

// kubelets are the nodes of a cluster without any: what each says of the pod
// that loads images, by how long the pod is there. The time is synctest's.
type kubelets struct {
	t    *testing.T
	says map[string]func(pod *corev1.Pod, age time.Duration)
	// loads are the pods in the order they were made, and most how many there
	// were at one time.
	loads []*corev1.Pod
	most  int
	c     client.Client
}

func newKubelets(t *testing.T, says map[string]func(*corev1.Pod, time.Duration), objs ...client.Object) *kubelets {
	k := &kubelets{t: t, says: says}
	made := map[string]time.Time{}
	k.c = fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := c.Create(ctx, obj, opts...); err != nil {
				return err
			}
			made[obj.GetName()] = time.Now()
			k.loads = append(k.loads, obj.DeepCopyObject().(*corev1.Pod))
			k.most = max(k.most, len(k.left()))
			return nil
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if ctx.Err() != nil {
				return ctx.Err() // as a real client, which the fake one is not
			}
			return c.Delete(ctx, obj, opts...)
		},
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}
			if pod, ok := obj.(*corev1.Pod); ok && k.says[pod.Spec.NodeName] != nil {
				k.says[pod.Spec.NodeName](pod, time.Since(made[pod.Name]))
			}
			return nil
		},
	}).Build()
	return k
}

// left are the pods that load images and are in the cluster now.
func (k *kubelets) left() []corev1.Pod {
	pods := &corev1.PodList{}
	if err := k.c.List(context.Background(), pods, client.HasLabels{loadsImagesLabel}); err != nil {
		k.t.Fatal(err)
	}
	return pods.Items
}

func (k *kubelets) triedNodes() []string {
	nodes := make([]string, 0, len(k.loads))
	for _, pod := range k.loads {
		nodes = append(nodes, pod.Spec.NodeName)
	}
	return nodes
}

func (k *kubelets) loader() *ImageLoader {
	return &ImageLoader{
		Client: k.c, Reader: k.c, Component: "agent",
		GoOn: func(ctx context.Context) error { return ctx.Err() }, Says: func(context.Context, string) {},
	}
}

// containersSay is a kubelet that took the pod, and says reason of each of its
// containers.
func containersSay(pod *corev1.Pod, reason, message string) {
	pod.Status.StartTime = ptr.To(metav1.Now())
	pod.Status.ContainerStatuses = nil
	for _, c := range pod.Spec.Containers {
		pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{
			Name: c.Name, Image: c.Image,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: message}},
		})
	}
}

// loadsIn has the images after d. No image has the command: CRI-O says so when
// it makes the container, with a shell in the image or without one.
func loadsIn(d time.Duration) func(*corev1.Pod, time.Duration) {
	return func(pod *corev1.Pod, age time.Duration) {
		if age < d {
			containersSay(pod, "ContainerCreating", "")
			return
		}
		containersSay(pod, "CreateContainerError", "executable file `"+noCommand+"` not found: No such file or directory")
	}
}

func cannotPull(pod *corev1.Pod, _ time.Duration) {
	containersSay(pod, "ImagePullBackOff", "registry.example does not answer")
}

func readyNode(name string, change ...func(*corev1.Node)) *corev1.Node {
	node := clusterNode(name, corev1.ConditionTrue)
	for _, f := range change {
		f(node)
	}
	return node
}

func controlPlane(node *corev1.Node) {
	node.Labels = map[string]string{"node-role.kubernetes.io/control-plane": ""}
}

func agentImages(nodes ...string) []PodImages {
	return []PodImages{{Namespace: "probe", HostNetwork: true, Images: []string{newAgent}, Nodes: nodes}}
}

func TestImageLoader_OneNodeAfterTheOther(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := loadsIn(100 * time.Second)
		k := newKubelets(t, map[string]func(*corev1.Pod, time.Duration){"cp1": slow, "cp2": slow, "w1": slow},
			readyNode("w1"), readyNode("cp2", controlPlane), readyNode("cp1", controlPlane))
		// Two DaemonSets on the same nodes are one pod on each.
		images := append(agentImages("w1", "cp2", "cp1"),
			PodImages{Namespace: "probe", Images: []string{"registry.example/envoy:v2", newAgent}, Nodes: []string{"cp1"}})
		on, left, err := k.loader().Load(t.Context(), images, 15*time.Minute)
		if err != nil || left != "" || !slices.Equal(on, []string{"cp1", "cp2", "w1"}) {
			t.Fatalf("loaded on %v, left %q, error %v", on, left, err)
		}
		if !slices.Equal(k.triedNodes(), []string{"cp1", "cp2", "w1"}) || k.most != 1 {
			t.Errorf("the nodes were %v, at most %d at a time: want the control planes first, one at a time", k.triedNodes(), k.most)
		}
		if left := k.left(); len(left) != 0 {
			t.Errorf("%d pods are left", len(left))
		}
		first := k.loads[0].Spec
		if len(first.Containers) != 2 || first.Containers[0].Image != newAgent || !first.HostNetwork ||
			first.Containers[0].ImagePullPolicy != corev1.PullIfNotPresent || first.Containers[0].Command[0] != noCommand {
			t.Errorf("the pod on cp1 does not name the images as the DaemonSets do, or runs something: %+v", first)
		}
	})
}

// Whatever does not work, the update comes: Load ends in its time, says why,
// and leaves nothing.
func TestImageLoader_NeverHoldsAnUpdate(t *testing.T) {
	quick := loadsIn(3 * time.Second)
	for name, tc := range map[string]struct {
		says  map[string]func(*corev1.Pod, time.Duration)
		nodes []client.Object
		tried []string
		on    []string
		left  string
		most  time.Duration
	}{
		"a download without an end": {
			says:  map[string]func(*corev1.Pod, time.Duration){"w1": loadsIn(24 * time.Hour), "w2": quick},
			nodes: []client.Object{readyNode("w1"), readyNode("w2")}, tried: []string{"w1"},
			left: "w1: not in time: still loading " + newAgent + "; not tried: w2", most: 15*time.Minute + loadLook,
		},
		"a registry that does not answer": {
			says:  map[string]func(*corev1.Pod, time.Duration){"w1": cannotPull, "w2": cannotPull, "w3": quick, "w4": quick},
			nodes: []client.Object{readyNode("w1"), readyNode("w2"), readyNode("w3"), readyNode("w4")}, tried: []string{"w1", "w2"},
			left: "not tried: w3, w4", most: 2*loadStartWait + 2*loadLook,
		},
		"one node that cannot": {
			says:  map[string]func(*corev1.Pod, time.Duration){"w1": cannotPull, "w2": quick},
			nodes: []client.Object{readyNode("w1"), readyNode("w2")}, tried: []string{"w1", "w2"}, on: []string{"w2"},
			left: "w1: ImagePullBackOff (image " + newAgent + "): registry.example does not answer", most: loadStartWait + 4*loadLook,
		},
		"a kubelet that does not take the pod": {
			nodes: []client.Object{readyNode("w1")}, tried: []string{"w1"},
			left: "w1: its kubelet did not take the pod for them", most: loadStartWait + loadLook,
		},
		"a node with too many pods": {
			says: map[string]func(*corev1.Pod, time.Duration){"w1": func(pod *corev1.Pod, _ time.Duration) {
				pod.Status = corev1.PodStatus{Phase: corev1.PodFailed, Reason: "OutOfpods", Message: "Node didn't have enough resource: pods"}
			}},
			nodes: []client.Object{readyNode("w1")}, tried: []string{"w1"}, left: "w1: OutOfpods Node didn't have", most: loadLook,
		},
		"nodes that are down, full, or have the image": {
			nodes: []client.Object{
				clusterNode("w1", corev1.ConditionUnknown),
				readyNode("w2", func(n *corev1.Node) {
					n.Status.Conditions = append(n.Status.Conditions, corev1.NodeCondition{Type: corev1.NodeDiskPressure, Status: corev1.ConditionTrue})
				}),
				readyNode("w3", func(n *corev1.Node) {
					n.Status.Images = []corev1.ContainerImage{{Names: []string{"registry.example/agent@sha256:22"}}}
				}),
			},
			left: "w2: its disk is nearly full",
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				k := newKubelets(t, tc.says, tc.nodes...)
				began := time.Now()
				on, left, err := k.loader().Load(t.Context(), agentImages("w1", "w2", "w3", "w4"), 15*time.Minute)
				if err != nil || !strings.Contains(left, tc.left) || !slices.Equal(on, tc.on) {
					t.Errorf("loaded on %v, left %q, error %v; want %v and %q", on, left, err, tc.on, tc.left)
				}
				if took := time.Since(began); took > tc.most {
					t.Errorf("it took %s, want %s at most", took, tc.most)
				}
				if !slices.Equal(k.triedNodes(), tc.tried) || len(k.left()) != 0 {
					t.Errorf("tried %v, %d pods are left; want %v and none", k.triedNodes(), len(k.left()), tc.tried)
				}
			})
		})
	}
}

func TestImageLoader_APolicyThatRefusesThePodIsNamed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := newKubelets(t, nil, readyNode("w1"))
		l := k.loader()
		l.Client = interceptor.NewClient(k.c.(client.WithWatch), interceptor.Funcs{
			Create: func(context.Context, client.WithWatch, client.Object, ...client.CreateOption) error {
				return errors.NewForbidden(schema.GroupResource{Resource: "pods"}, "x", goerrors.New("denied by policy only-signed"))
			},
		})
		on, left, err := l.Load(t.Context(), agentImages("w1"), 15*time.Minute)
		if err != nil || len(on) != 0 || !strings.Contains(left, "denied by policy only-signed") {
			t.Errorf("loaded on %v, left %q, error %v", on, left, err)
		}
	})
}

// What the apply was for changed: no pod stays, and the caller hears that it
// must not apply.
func TestImageLoader_EndsAtOnceWhenTheApplyIsOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		changed := goerrors.New("the release changed")
		k := newKubelets(t, map[string]func(*corev1.Pod, time.Duration){"w1": loadsIn(time.Hour)}, readyNode("w1"))
		l, began := k.loader(), time.Now()
		l.GoOn = func(context.Context) error {
			if time.Since(began) < 30*time.Second {
				return nil
			}
			return changed
		}
		if _, _, err := l.Load(t.Context(), agentImages("w1"), 15*time.Minute); err != changed || time.Since(began) > time.Minute {
			t.Errorf("error %v after %s, want %v", err, time.Since(began), changed)
		}
		if len(k.loads) != 1 || len(k.left()) != 0 {
			t.Errorf("%d pods made, %d left", len(k.loads), len(k.left()))
		}
	})
}

// The operator stops while a node loads (its own update, or a lease that it
// lost while etcd did not write): the next one goes on with the same pod, and
// makes another only for one that failed meanwhile.
func TestImageLoader_TheNextOperatorGoesOnWithTheLoad(t *testing.T) {
	for name, failed := range map[string]bool{"the node still loads": false, "the pod failed meanwhile": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				k := newKubelets(t, map[string]func(*corev1.Pod, time.Duration){"w1": loadsIn(100 * time.Second)}, readyNode("w1"))
				ctx, cancel := context.WithTimeout(t.Context(), 61*time.Second)
				defer cancel()
				began := time.Now()
				if _, _, err := k.loader().Load(ctx, agentImages("w1"), 15*time.Minute); err == nil {
					t.Fatal("the caller did not hear that the operator stops, and would apply")
				}
				made, most := 1, 102*time.Second
				if failed {
					pod := k.left()[0]
					pod.Status.Phase = corev1.PodFailed
					if err := k.c.Status().Update(t.Context(), &pod); err != nil {
						t.Fatal(err)
					}
					made, most = 2, 164*time.Second
				}
				on, left, err := k.loader().Load(t.Context(), agentImages("w1"), 15*time.Minute)
				if err != nil || left != "" || len(on) != 1 || time.Since(began) > most {
					t.Errorf("loaded on %v, left %q, error %v, after %s", on, left, err, time.Since(began))
				}
				if len(k.loads) != made || len(k.left()) != 0 {
					t.Errorf("%d pods made, %d left; want %d and none", len(k.loads), len(k.left()), made)
				}
			})
		})
	}
}

func TestRemoveImageLoads_DeletesWhatAnOperatorLeft(t *testing.T) {
	c := rolloutClient(agentPod("w1", "a", true),
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "probe", Name: "x", Labels: map[string]string{loadsImagesLabel: "agent"}}})
	if err := RemoveImageLoads(t.Context(), c, c); err != nil {
		t.Fatal(err)
	}
	pods := &corev1.PodList{}
	if err := c.List(t.Context(), pods); err != nil || len(pods.Items) != 1 || pods.Items[0].Name != "agent-w1" {
		t.Errorf("left %+v, error %v; want the agent's pod alone", pods.Items, err)
	}
}

func TestImagesLoaded(t *testing.T) {
	waiting := func(reasons ...string) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			for _, r := range reasons {
				p.Status.ContainerStatuses = append(p.Status.ContainerStatuses,
					corev1.ContainerStatus{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: r}}})
			}
		}
	}
	for name, tc := range map[string]struct {
		says        func(*corev1.Pod)
		done, stuck bool
	}{
		"CRI-O, no such command":      {waiting("CreateContainerError", "CreateContainerError"), true, false},
		"containerd, no such command": {waiting("RunContainerError", "CrashLoopBackOff"), true, false},
		"one is still loaded":         {waiting("CreateContainerError", "ContainerCreating"), false, false},
		"one cannot be loaded":        {waiting("CreateContainerError", "ErrImagePull"), false, true},
		"one is not named yet":        {waiting("CreateContainerError"), false, false},
		"it tried and ended": {func(p *corev1.Pod) {
			ended := corev1.ContainerStatus{State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "StartError"}}}
			p.Status.Phase, p.Status.ContainerStatuses = corev1.PodFailed, []corev1.ContainerStatus{ended, ended}
		}, true, false},
		"no network": {func(p *corev1.Pod) {
			waiting("ContainerCreating", "ContainerCreating")(p)
			p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReadyToStartContainers, Status: corev1.ConditionFalse}}
		}, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: make([]corev1.Container, 2)}}
			pod.Status.StartTime = ptr.To(metav1.Now())
			tc.says(pod)
			if done, stuck, waits := imagesLoaded(pod); done != tc.done || stuck != tc.stuck {
				t.Errorf("done %v, stuck %v (%s), want %v and %v", done, stuck, waits, tc.done, tc.stuck)
			}
		})
	}
}

func TestNewDaemonSetImages(t *testing.T) {
	const oldAgent = "registry.example/agent:v1"
	template := func(images ...string) corev1.PodTemplateSpec {
		var tpl corev1.PodTemplateSpec
		tpl.Spec.InitContainers = []corev1.Container{{Name: "init", Image: images[0]}}
		for _, image := range images {
			tpl.Spec.Containers = append(tpl.Spec.Containers, corev1.Container{Image: image})
		}
		return tpl
	}
	live := agentDaemonSet(3, 3)
	live.Spec.Template = template(oldAgent, "registry.example/envoy:v1")
	c := rolloutClient(live, agentPod("w1", "a", true), agentPod("w2", "a", false),
		notTheAgents(agentPod("w3", "a", true)), beingDeleted(agentPod("w4", "a", true)))
	surge := func(n intstr.IntOrString) func(*appsv1.DaemonSet) {
		return func(d *appsv1.DaemonSet) {
			d.Spec.UpdateStrategy.RollingUpdate = &appsv1.RollingUpdateDaemonSet{MaxSurge: &n}
		}
	}
	for name, tc := range map[string]struct {
		change func(*appsv1.DaemonSet)
		want   bool
	}{
		"a new image":            {func(*appsv1.DaemonSet) {}, true},
		"no surge":               {surge(intstr.FromInt32(0)), true},
		"the new pod is first":   {surge(intstr.FromString("25%")), false},
		"nobody replaces them":   {func(d *appsv1.DaemonSet) { d.Spec.UpdateStrategy.Type = appsv1.OnDeleteDaemonSetStrategyType }, false},
		"the same images":        {func(d *appsv1.DaemonSet) { d.Spec.Template = template(oldAgent) }, false},
		"it is not in there yet": {func(d *appsv1.DaemonSet) { d.Name = "other" }, false},
	} {
		t.Run(name, func(t *testing.T) {
			next := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Name: "agent"}}
			next.Spec.Template = template(newAgent, "registry.example/envoy:v1")
			tc.change(next)
			next.SetGroupVersionKind(appsv1.SchemeGroupVersion.WithKind(daemonSetKind))
			raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(next)
			if err != nil {
				t.Fatal(err)
			}
			got, err := NewDaemonSetImages(t.Context(), c, []unstructured.Unstructured{{Object: raw}}, "probe")
			if err != nil {
				t.Fatal(err)
			}
			if !tc.want {
				if len(got) != 0 {
					t.Errorf("got %+v, want nothing to load", got)
				}
				return
			}
			if len(got) != 1 || !slices.Equal(got[0].Images, []string{newAgent}) || !slices.Equal(got[0].Nodes, []string{"w1"}) {
				t.Errorf("got %+v, want the new image alone, on the node whose pod is ready", got)
			}
		})
	}
}

func TestStoredImage(t *testing.T) {
	for image, want := range map[string]string{
		"nginx":                            "docker.io/library/nginx:latest",
		"traefik:v3":                       "docker.io/library/traefik:v3",
		"library/traefik:v3":               "docker.io/library/traefik:v3",
		"quay.io/cilium/cilium:v1@sha256:": "quay.io/cilium/cilium@sha256:",
		"localhost:5000/a/b@sha256:1":      "localhost:5000/a/b@sha256:1",
		"localhost:5000/a/b":               "localhost:5000/a/b:latest",
	} {
		if got := storedImage(image); got != want {
			t.Errorf("%s is stored as %s, want %s", image, got, want)
		}
	}
}
