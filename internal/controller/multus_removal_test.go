package controller

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/operatorscheme"
)

// removalLab is a secondaryLab with nodes. It is what envtest does not run:
// the DaemonSet controller, the kubelets and the CNI directory of each node,
// where Multus's file comes when Multus starts and goes when a script of the
// removal ends well.
type removalLab struct {
	*secondaryLab
	nodes []string
	// clock is the nodes' clock: each start and each end has its own second.
	clock time.Time
	// file: the node has Multus's file. off: the node is off.
	file, off map[string]bool
	// fails is what a step ("take-off/n1") says when it does not end well.
	fails map[string]string
	// steps are the steps that ended, in order.
	steps []string
}

func newRemovalLab(t *testing.T, nodes ...string) *removalLab {
	t.Helper()
	l := &removalLab{secondaryLab: newSecondaryLab(t, true), nodes: nodes, clock: time.Now().Add(-time.Hour).Truncate(time.Second),
		file: map[string]bool{}, off: map[string]bool{}, fails: map[string]string{}}
	ctx := context.Background()
	for _, name := range nodes {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if err := l.c.Create(ctx, node); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.c.Delete(ctx, node) })
		l.ready(name, true)
	}
	t.Cleanup(func() {
		for _, pod := range l.pods() {
			_ = l.c.Delete(ctx, &pod, client.GracePeriodSeconds(0))
		}
	})
	l.reconcile()
	l.kubelets()
	l.reconcile()
	l.wantBack("installed")
	return l
}

func (l *removalLab) tick() metav1.Time {
	l.clock = l.clock.Add(2 * time.Second)
	return metav1.NewTime(l.clock)
}

// ready turns a node on or off.
func (l *removalLab) ready(name string, on bool) {
	l.t.Helper()
	node := &corev1.Node{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: name}, node); err != nil {
		l.t.Fatal(err)
	}
	status := corev1.ConditionTrue
	if !on {
		status = corev1.ConditionUnknown
	}
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}}
	if err := l.c.Status().Update(context.Background(), node); err != nil {
		l.t.Fatal(err)
	}
	l.off[name] = !on
}

// pods are Multus's pods and those of the removal.
func (l *removalLab) pods() []corev1.Pod {
	l.t.Helper()
	all := &corev1.PodList{}
	if err := l.c.List(context.Background(), all); err != nil {
		l.t.Fatal(err)
	}
	return slices.DeleteFunc(all.Items, func(p corev1.Pod) bool {
		return p.Labels[multusStepLabel] == "" && p.Labels["name"] != multusPodName
	})
}

func (l *removalLab) status(pod *corev1.Pod) {
	l.t.Helper()
	if err := l.c.Status().Update(context.Background(), pod); err != nil {
		l.t.Fatal(err)
	}
}

// startMultus runs Multus's container on a node: it writes the file.
func (l *removalLab) startMultus(pod *corev1.Pod) {
	pod.Status.Phase = corev1.PodRunning
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: multusContainer,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: l.tick()}}}}
	l.status(pod)
	l.file[pod.Spec.NodeName] = true
}

// kubelets does what the nodes and the DaemonSet controller do next.
func (l *removalLab) kubelets() {
	l.t.Helper()
	ctx := context.Background()
	ds := l.multus()
	has := map[string]bool{}
	for _, pod := range l.pods() {
		node, step := pod.Spec.NodeName, pod.Labels[multusStepLabel]
		if step == "" && ds == nil && pod.DeletionTimestamp == nil {
			if err := l.c.Delete(ctx, &pod); err != nil { // the garbage collector
				l.t.Fatal(err)
			}
			pod.DeletionTimestamp = ptr.To(metav1.Now())
		}
		has[node] = has[node] || step == ""
		switch {
		case l.off[node]:
		case pod.DeletionTimestamp != nil:
			if err := l.c.Delete(ctx, &pod, client.GracePeriodSeconds(0)); client.IgnoreNotFound(err) != nil {
				l.t.Fatal(err)
			}
			has[node] = has[node] && step != ""
		case step == "" || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed:
		default:
			ended := &corev1.ContainerStateTerminated{FinishedAt: l.tick()}
			pod.Status.Phase = corev1.PodSucceeded
			if why := l.fails[step+"/"+node]; why != "" {
				pod.Status.Phase, ended.ExitCode = corev1.PodFailed, 1
				ended.Message = runnerResultMarker + `{"problem":"` + why + `"}`
			} else if step != multusTryPod {
				l.file[node] = false
			}
			if step == multusTryPod && pod.Spec.HostNetwork {
				l.t.Errorf("the pod that tries the network of %s has the node's", node)
			}
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: runnerContainer, State: corev1.ContainerState{Terminated: ended}}}
			l.status(&pod)
			l.steps = append(l.steps, step+"/"+node)
		}
	}
	for _, node := range l.nodes {
		if ds == nil || has[node] || l.off[node] {
			continue
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: metav1.NamespaceSystem, GenerateName: multusDaemonSet + "-",
				Labels: map[string]string{"name": multusPodName},
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "DaemonSet", Name: ds.Name, UID: ds.UID,
					Controller: ptr.To(true)}}},
			Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: multusContainer, Image: "multus"}}},
		}
		if err := l.c.Create(ctx, pod); err != nil {
			l.t.Fatal(err)
		}
		l.startMultus(pod)
	}
}

// step is one reconcile, by an operator that has just started and remembers
// nothing, and what the nodes do after it. No node may have Multus's file once
// Multus's DaemonSet is gone.
func (l *removalLab) step() {
	l.t.Helper()
	l.restart()
	l.reconcile()
	if l.multus() == nil {
		for node, there := range l.file {
			if there {
				l.t.Fatalf("Multus is deleted and %s has its file (after %v)", node, l.steps)
			}
		}
	}
	l.kubelets()
}

// until runs steps until done, 20 at most.
func (l *removalLab) until(what string, done func() bool) {
	l.t.Helper()
	for range 20 {
		if done() {
			return
		}
		l.step()
	}
	l.t.Fatalf("never: %s (after %v; condition %+v; multus-cni %+v; ovs-cni %+v)", what, l.steps, l.condition(),
		componentStatus(l.t, l.c, multusComponent), componentStatus(l.t, l.c, ovsCNIComponent))
}

func (l *removalLab) condition() metav1.Condition {
	l.t.Helper()
	if cond := meta.FindStatusCondition(l.config().Status.Conditions, k4allv1alpha1.ConditionSecondaryNetworks); cond != nil {
		return *cond
	}
	return metav1.Condition{}
}

// removed tells whether both components are in state, and nothing of the
// removal is left.
func (l *removalLab) removed(multus, ovs k4allv1alpha1.ComponentState) bool {
	return componentStatus(l.t, l.c, multusComponent).State == multus && componentStatus(l.t, l.c, ovsCNIComponent).State == ovs &&
		l.multus() == nil && len(l.pods()) == 0
}

// back tells whether Multus and its file are on every node, and nothing of the
// removal is left.
func (l *removalLab) back() bool {
	for _, node := range l.nodes {
		if !l.file[node] {
			return false
		}
	}
	return l.multus() != nil && len(l.pods()) == len(l.nodes)
}

func (l *removalLab) wantBack(when string) {
	l.t.Helper()
	l.until("Multus's file on every node "+when, func() bool {
		return l.back() && !strings.Contains(componentStatus(l.t, l.c, multusComponent).Message, "again")
	})
	l.wantInstalled(when, l.multus().UID)
}

// manage sets the management of multus-cni in the release, as an admin would.
func (l *removalLab) manage(m k4allv1alpha1.ComponentManagement) {
	l.t.Helper()
	rm := releaseOf(l.t, l.c)
	spec := rm.Spec.Components[multusComponent]
	spec.Management = m
	rm.Spec.Components[multusComponent] = spec
	if err := l.c.Update(context.Background(), rm); err != nil {
		l.t.Fatal(err)
	}
}

// The whole removal, with a new operator at every step: held by the pod that
// uses it; then the first node alone, the others, OVS CNI and Multus, a last
// look at each node, and nothing left.
func TestMultusRemoval_EveryNodeIsDoneBeforeMultusGoes(t *testing.T) {
	l := newRemovalLab(t, "n1", "n2", "n3")
	pod := l.attached()
	l.set(false)
	l.step()
	if got := l.refusal(); got != secondaryRefusal(heldByPod) {
		t.Errorf("condition %q", got)
	}
	if len(l.steps) != 0 {
		t.Errorf("a node was touched while a pod uses Multus: %v", l.steps)
	}
	if err := l.c.Delete(context.Background(), pod, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}

	l.step()
	cond := l.condition()
	if cond.Status != metav1.ConditionFalse || cond.Reason != k4allv1alpha1.ReasonRemoving ||
		!strings.Contains(cond.Message, "n1: its CNI configurations are being looked at; n2: after n1; n3: after n1") {
		t.Errorf("condition %+v", cond)
	}
	if !slices.Equal(l.steps, []string{"take-off/n1"}) || !l.file["n2"] || !l.file["n3"] {
		t.Errorf("more than the first node was touched: %v", l.steps)
	}
	l.until("the end", func() bool {
		return l.removed(k4allv1alpha1.ComponentStateSkipped, k4allv1alpha1.ComponentStateSkipped)
	})
	want := []string{"take-off/n1", "try-pod/n1", "take-off/n2", "take-off/n3", "try-pod/n2", "try-pod/n3",
		"last-look/n1", "last-look/n2", "last-look/n3"}
	if !slices.Equal(l.steps, want) {
		t.Errorf("steps %v, want %v", l.steps, want)
	}
	if cond := l.condition(); cond.Type != "" {
		t.Errorf("condition after the end: %+v", cond)
	}
	if err := l.c.Get(context.Background(), client.ObjectKeyFromObject(componentObject(ovsCNIComponent)), componentObject(ovsCNIComponent)); err == nil {
		t.Error("OVS CNI is still there")
	}
}

// The feature on again, or a pod that comes to use a network, at any point of
// the removal: Multus stays, or comes back, with its file on every node.
func TestMultusRemoval_TakenBackAtAnyPoint(t *testing.T) {
	for _, at := range []string{"take-off/n1", "try-pod/n1", "try-pod/n2", "last-look/n1"} {
		t.Run(strings.ReplaceAll(at, "/", " "), func(t *testing.T) {
			l := newRemovalLab(t, "n1", "n2")
			l.set(false)
			l.until(at, func() bool { return slices.Contains(l.steps, at) })
			l.set(true)
			l.step()
			l.wantBack("on again after " + at)
			if cond := l.condition(); cond.Type != "" {
				t.Errorf("condition %+v", cond)
			}
		})
	}
	t.Run("a pod in the middle", func(t *testing.T) {
		l := newRemovalLab(t, "n1", "n2")
		l.set(false)
		l.until("n1 is done", func() bool { return slices.Contains(l.steps, "try-pod/n1") })
		l.attached()
		l.step()
		l.wantBack("a pod uses it")
		if got := l.refusal(); got != secondaryRefusal(heldByPod) {
			t.Errorf("condition %q", got)
		}
	})
}

// A node that is off holds the removal, before its start and in the middle:
// Multus stays for it to come back to. After Multus is gone, the removal is
// not over until the node was looked at.
func TestMultusRemoval_ANodeThatIsOff(t *testing.T) {
	l := newRemovalLab(t, "n1", "n2")
	l.ready("n2", false)
	l.set(false)
	l.step()
	if got := l.refusal(); !strings.Contains(got, "the node n2 not Ready") || len(l.steps) != 0 {
		t.Errorf("condition %q, steps %v", got, l.steps)
	}
	l.ready("n2", true)
	l.until("n1 is done", func() bool { return slices.Contains(l.steps, "try-pod/n1") })
	l.ready("n2", false)
	l.step()
	if got := l.refusal(); !strings.Contains(got, "the node n2 not Ready") {
		t.Errorf("in the middle: condition %q", got)
	}
	l.until("Multus's file is back on n1", func() bool { return l.file["n1"] })
	l.wantInstalled("with n2 off", l.multus().UID)
	l.ready("n2", true)
	l.until("Multus's DaemonSet is gone", func() bool { return l.multus() == nil })
	l.ready("n2", false)
	for range 4 {
		l.step()
	}
	if cond := l.condition(); cond.Reason != k4allv1alpha1.ReasonRemoving || !strings.Contains(cond.Message, "n2: ") ||
		strings.Contains(cond.Message, "n1: ") || !strings.Contains(cond.Message, "not Ready") {
		t.Errorf("after Multus is gone: condition %+v", cond)
	}
	l.ready("n2", true)
	l.until("the end", func() bool {
		return l.removed(k4allv1alpha1.ComponentStateSkipped, k4allv1alpha1.ComponentStateSkipped)
	})
}

// Multus that starts again on a node that is done (a reboot) has written its
// file again: the node is done again before Multus goes.
func TestMultusRemoval_AMultusThatStartsAgain(t *testing.T) {
	l := newRemovalLab(t, "n1", "n2")
	l.set(false)
	l.until("n1 is done", func() bool { return slices.Contains(l.steps, "try-pod/n1") })
	for _, pod := range l.pods() {
		if pod.Spec.NodeName == "n1" && pod.Labels[multusStepLabel] == "" {
			l.startMultus(&pod)
		}
	}
	l.until("the end", func() bool {
		return l.removed(k4allv1alpha1.ComponentStateSkipped, k4allv1alpha1.ComponentStateSkipped)
	})
	if n := strings.Count(strings.Join(l.steps, " "), "take-off/n1"); n != 2 {
		t.Errorf("n1 was done %d times, want 2: %v", n, l.steps)
	}
}

// A first node that cannot be done stops the removal there: the others are not
// touched, Multus stays, and the message has the reason.
func TestMultusRemoval_AFirstNodeThatFails(t *testing.T) {
	for _, step := range []string{multusTakeOff, multusTryPod} {
		t.Run(step, func(t *testing.T) {
			l := newRemovalLab(t, "n1", "n2")
			l.fails[step+"/n1"] = "no other CNI configuration"
			l.set(false)
			for range 6 {
				l.step()
			}
			ds := l.multus()
			if ds == nil || !l.file["n2"] || slices.ContainsFunc(l.steps, func(s string) bool { return strings.HasSuffix(s, "/n2") }) {
				t.Errorf("steps %v, Multus %v", l.steps, ds)
			}
			if cond := l.condition(); cond.Reason != k4allv1alpha1.ReasonRemoving || !strings.Contains(cond.Message, "n1: ") {
				t.Errorf("condition %+v", cond)
			}
			if st := componentStatus(t, l.c, multusComponent); st.State != k4allv1alpha1.ComponentStateInstalled {
				t.Errorf("multus-cni is %s", st.State)
			}
			l.fails = nil
			l.until("the end", func() bool {
				return l.removed(k4allv1alpha1.ComponentStateSkipped, k4allv1alpha1.ComponentStateSkipped)
			})
		})
	}
}

// multus-cni marked Removed goes the same way: held by what uses it, then off
// every node before it is deleted. OVS CNI, whose feature is on, stays.
func TestMultusRemoval_MarkedRemoved(t *testing.T) {
	l := newRemovalLab(t, "n1", "n2")
	pod := l.attached()
	l.manage(k4allv1alpha1.ComponentManagementRemoved)
	l.step()
	st := componentStatus(t, l.c, multusComponent)
	if st.State != k4allv1alpha1.ComponentStateInstalled || st.Message != uninstallRefusedPrefix+heldByPod || len(l.steps) != 0 {
		t.Errorf("multus-cni %+v, steps %v", st, l.steps)
	}
	if err := l.c.Delete(context.Background(), pod, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	l.step()
	if cond := l.condition(); cond.Reason != k4allv1alpha1.ReasonRemoving {
		t.Errorf("condition %+v", cond)
	}
	l.until("the end", func() bool {
		return l.removed(k4allv1alpha1.ComponentStateRemoved, k4allv1alpha1.ComponentStateInstalled)
	})
}

// The removal has no part in the apply. For OVS CNI a cluster that comes to an
// operator with it applies nothing again, whatever its ClusterConfig says, and
// Multus's hash is the one of what its apply needs.
func TestMultusHook_KeepsTheAppliedHash(t *testing.T) {
	config := k4allv1alpha1.ClusterConfigSpec{Networking: k4allv1alpha1.NetworkingConfig{CNI: k4allv1alpha1.CNIConfig{Type: calicoCNI}}}
	without := &ReleaseReconciler{hookReg: hooks.NewRegistry(nil, logr.Discard())}
	without.hookReg.Register(multusComponent, hooks.NewMultusHook(nil, logr.Discard()))
	with := &ReleaseReconciler{hookReg: operatorHooks(nil)}
	for _, name := range []string{multusComponent, ovsCNIComponent} {
		spec := secondaryRelease()[name]
		if a, b := without.appliedHash(name, spec, config, nil), with.appliedHash(name, spec, config, nil); a != b {
			t.Errorf("%s: the hash without the removal is %s, with it %s", name, a, b)
		}
	}
}

// Multus has one hook, which does both: the apply gives it the API server's
// own endpoint while there is one control plane, again when that changes, and
// features.ovsCni off takes it off each node first. Each change of the answer
// is one new generation of the DaemonSet, and a control plane that is not Ready
// is none.
func TestMultusHook_GivesTheEndpointAndLeavesTheNodes(t *testing.T) {
	ctx := context.Background()
	c := envtestClient(t)
	kubeadm := func(endpoint string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: metav1.NamespaceSystem, Name: "kubeadm-config"},
			Data: map[string]string{"ClusterConfiguration": "controlPlaneEndpoint: " + endpoint + "\n"}}
	}
	if err := c.Create(ctx, kubeadm("192.0.2.9:6443")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Delete(ctx, kubeadm("")) })
	l := newRemovalLab(t, "n1", "n2")
	control := func(name string, on bool) {
		t.Helper()
		node := &corev1.Node{}
		if err := c.Get(ctx, types.NamespacedName{Name: name}, node); err != nil {
			t.Fatal(err)
		}
		delete(node.Labels, hooks.ControlPlaneLabel)
		if on {
			node.Labels = map[string]string{hooks.ControlPlaneLabel: ""}
		}
		if err := c.Update(ctx, node); err != nil {
			t.Fatal(err)
		}
		l.step()
	}
	wantEnv := func(want ...corev1.EnvVar) {
		t.Helper()
		if env := l.multus().Spec.Template.Spec.Containers[0].Env; !slices.Equal(env, want) {
			t.Errorf("Multus's environment is %v, want %v", env, want)
		}
	}
	wantEndpoint := func(host, port string) {
		t.Helper()
		wantEnv(corev1.EnvVar{Name: "KUBERNETES_SERVICE_HOST", Value: host}, corev1.EnvVar{Name: "KUBERNETES_SERVICE_PORT", Value: port})
	}
	generation := l.multus().Generation
	wantRolled := func(when string, times int64) {
		t.Helper()
		if got := l.multus().Generation; got != generation+times {
			t.Errorf("%s: %d new generations of Multus's DaemonSet, want %d", when, got-generation, times)
		}
		generation = l.multus().Generation
	}
	wantEnv() // no node is known as a control plane
	control("n1", true)
	wantEndpoint("192.0.2.9", "6443")
	wantRolled("one control plane", 1)
	control("n2", true)
	wantEnv()
	wantRolled("a second one", 1)
	l.ready("n2", false)
	l.step()
	wantEnv()
	wantRolled("the second one is not Ready", 0)
	l.ready("n2", true)
	control("n2", false)
	wantEndpoint("192.0.2.9", "6443")
	wantRolled("back to one", 1)
	if err := c.Update(ctx, kubeadm("192.0.2.8:8443")); err != nil {
		t.Fatal(err)
	}
	l.step()
	wantEndpoint("192.0.2.8", "8443")

	l.set(false)
	l.until("the end", func() bool {
		return l.removed(k4allv1alpha1.ComponentStateSkipped, k4allv1alpha1.ComponentStateSkipped)
	})
	want := []string{"take-off/n1", "try-pod/n1", "take-off/n2", "try-pod/n2", "last-look/n1", "last-look/n2"}
	if !slices.Equal(l.steps, want) {
		t.Errorf("steps %v, want %v", l.steps, want)
	}
	l.set(true)
	l.until("Multus is back", l.back)
	wantEndpoint("192.0.2.8", "8443")
}

// What holds Multus, and what does not.
func TestMultusHolds(t *testing.T) {
	object := func(gvk schema.GroupVersionKind, name string, labels map[string]string, spec map[string]interface{}) client.Object {
		u := &unstructured.Unstructured{Object: map[string]interface{}{"spec": spec}}
		u.SetGroupVersionKind(gvk)
		u.SetNamespace("lab")
		u.SetName(name)
		u.SetLabels(labels)
		return u
	}
	pod := func(phase corev1.PodPhase, annotations map[string]string, resource string) client.Object {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "lab", Name: "p", Annotations: annotations},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "c"}}}, Status: corev1.PodStatus{Phase: phase}}
		if resource != "" {
			p.Spec.Containers[0].Resources.Requests = corev1.ResourceList{corev1.ResourceName(resource): {}}
		}
		return p
	}
	vm := func(networks ...interface{}) client.Object {
		return object(vmGVK, "v", nil, map[string]interface{}{"template": map[string]interface{}{
			"spec": map[string]interface{}{"networks": networks}}})
	}
	ours := map[string]string{k4allv1alpha1.NetworkManagedByLabel: labelTrue}
	const held = "the pod lab/p with a secondary network"
	for name, tc := range map[string]struct {
		obj  client.Object
		want string
	}{
		"nothing":                       {pod(corev1.PodRunning, nil, ""), ""},
		"a pod with a network":          {pod(corev1.PodRunning, map[string]string{podNetworksAnnotation: "lan"}, ""), held},
		"a pod that has not started":    {pod(corev1.PodPending, map[string]string{podNetworksAnnotation: `[{"name":"lan"}]`}, ""), held},
		"an empty list of networks":     {pod(corev1.PodRunning, map[string]string{podNetworksAnnotation: "[]"}, ""), ""},
		"a pod that has ended":          {pod(corev1.PodSucceeded, map[string]string{podNetworksAnnotation: "lan"}, ""), ""},
		"another default network":       {pod(corev1.PodRunning, map[string]string{podDefaultNetworkAnnotation: "lan"}, ""), held},
		"a bridge of OVS CNI":           {pod(corev1.PodRunning, nil, ovsCNIResourcePrefix+"br1"), held},
		"a VM with a Multus network":    {vm(map[string]interface{}{"multus": map[string]interface{}{"networkName": "lan"}}), "the VirtualMachine lab/v with a secondary network"},
		"a VM on the pod network":       {vm(map[string]interface{}{"pod": map[string]interface{}{}}), ""},
		"an attachment of an admin":     {object(nadGVK, "a", nil, nil), "the NetworkAttachmentDefinition lab/a that k4all did not make and the removal would delete"},
		"an attachment that k4all made": {object(nadGVK, "a", ours, nil), ""},
	} {
		t.Run(name, func(t *testing.T) {
			s := operatorscheme.New()
			for _, gvk := range []schema.GroupVersionKind{nadGVK, vmGVK} {
				if !s.Recognizes(gvk) {
					s.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
					s.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
				}
			}
			ready := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
			c := fake.NewClientBuilder().WithScheme(s).WithObjects(tc.obj, ready).Build()
			if got, err := multusHolds(context.Background(), c, c); err != nil || got != tc.want {
				t.Errorf("multusHolds = %q, %v, want %q", got, err, tc.want)
			}
		})
	}
}

const (
	multusConf = `{"cniVersion":"0.3.1","name":"multus-cni-network","type":"multus","delegates":[{"type":"calico"}]}`
	calicoConf = `{"name":"k8s-pod-network","plugins":[{"type": "calico"},{"type":"portmap"}]}`
	ciliumConf = `{"name":"cilium","plugins":[{"type":"cilium-cni"}]}`
	crioConf   = `{"name":"crio","plugins":[{"type":"bridge"}]}`
)

// The script on a node, with a root of its own: what is there before and
// after, and what it says.
func TestMultusOffScript(t *testing.T) {
	const kubeconfig = "multus.d/multus.kubeconfig"
	for name, tc := range map[string]struct {
		cni     string
		files   map[string]string
		gone    []string
		problem string
	}{
		"Calico": {calicoCNI, map[string]string{"00-multus.conflist": multusConf, "10-calico.conflist": calicoConf,
			"calico-kubeconfig": "k", kubeconfig: "k", "100-crio-bridge.conflist": crioConf}, []string{"00-multus.conflist"}, ""},
		"the old name": {calicoCNI, map[string]string{"00-multus.conf": multusConf, "10-calico.conflist": calicoConf},
			[]string{"00-multus.conf"}, ""},
		"Cilium":                        {ciliumCNI, map[string]string{"00-multus.conflist": multusConf, "05-cilium.conflist": ciliumConf}, []string{"00-multus.conflist"}, ""},
		"Cilium with exclusive on":      {ciliumCNI, map[string]string{"00-multus.conflist.cilium_bak": multusConf, "05-cilium.conflist": ciliumConf, "10-other.conflist.cilium_bak": crioConf}, []string{"00-multus.conflist.cilium_bak"}, ""},
		"nothing of Multus":             {calicoCNI, map[string]string{"10-calico.conflist": calicoConf}, nil, ""},
		"no other configuration":        {calicoCNI, map[string]string{"00-multus.conflist": multusConf, "calico-kubeconfig": "k"}, nil, "no CNI configuration but Multus's"},
		"another one comes first":       {calicoCNI, map[string]string{"00-multus.conflist": multusConf, "05-other.conf": crioConf, "10-calico.conflist": calicoConf}, nil, "is 05-other.conf, which is not the one of calico"},
		"somebody's file with the name": {calicoCNI, map[string]string{"00-multus.conflist": crioConf, "10-calico.conflist": calicoConf}, nil, "00-multus.conflist is not Multus's"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "etc/cni/net.d")
			for file, content := range tc.files {
				path := filepath.Join(dir, file)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for try := range 2 { // the second finds what the first left
				out, err := exec.Command("sh", "-c", multusOffScript(root, tc.cni)).CombinedOutput()
				result, said := runnerResult(string(out))
				if !said || (err != nil) != (tc.problem != "") || !strings.Contains(result, tc.problem) ||
					tc.problem == "" && result != `{"problem":""}` {
					t.Fatalf("try %d: %v, %s", try, err, out)
				}
			}
			want := maps.Clone(tc.files)
			for _, file := range tc.gone {
				delete(want, file)
			}
			got := map[string]string{}
			_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					content, _ := os.ReadFile(path)
					rel, _ := filepath.Rel(dir, path)
					got[rel] = string(content)
				}
				return nil
			})
			if !maps.Equal(got, want) {
				t.Errorf("left %v, want %v", fmt.Sprint(got), fmt.Sprint(want))
			}
		})
	}
}
