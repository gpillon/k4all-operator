package hooks

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The addresses of the ingress tests (documentation range).
const (
	bootIP     = "192.0.2.10"
	worker1IP  = "192.0.2.11"
	worker2IP  = "192.0.2.12"
	control2IP = "192.0.2.13"
)

// ingressNode is a node with InternalIP ip; control puts the control-plane
// label on it, boot the bootstrap annotation too.
func ingressNode(name, ip string, control, boot bool) *corev1.Node {
	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{}, Annotations: map[string]string{}},
		Status:     corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: ip}}},
	}
	if control {
		n.Labels[controlPlaneLabel] = ""
	}
	if boot {
		n.Labels["node-role.kubernetes.io/worker"] = ""
		n.Annotations[k4allv1alpha1.NodeTypeAnnotation] = "bootstrap"
	}
	return n
}

// labCluster is the cluster of the issue: two workers whose names sort
// first, a second control plane, and the bootstrap node, named so that
// neither the name order nor the list order picks it.
func labCluster() []*corev1.Node {
	return []*corev1.Node{
		ingressNode("a-worker", worker1IP, false, false),
		ingressNode("b-worker", worker2IP, false, false),
		ingressNode("c-control", control2IP, true, false),
		ingressNode("x-boot", bootIP, true, true),
	}
}

// listedAs is a client over nodes whose node list comes in order, a
// permutation of the nodes' indexes: the cache keeps no order.
func listedAs(nodes []*corev1.Node, order []int) client.Client {
	objs := make([]client.Object, 0, len(nodes))
	for _, n := range nodes {
		objs = append(objs, n.DeepCopy())
	}
	base := fake.NewClientBuilder().WithObjects(objs...).Build()
	return interceptor.NewClient(base, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := c.List(ctx, list, opts...); err != nil {
				return err
			}
			nl, ok := list.(*corev1.NodeList)
			if !ok {
				return nil
			}
			byName := map[string]corev1.Node{}
			for _, n := range nl.Items {
				byName[n.Name] = n
			}
			nl.Items = nl.Items[:0]
			for _, i := range order {
				nl.Items = append(nl.Items, byName[nodes[i].Name])
			}
			return nil
		},
	})
}

// permutations are every order of n indexes.
func permutations(n int) [][]int {
	if n == 0 {
		return [][]int{{}}
	}
	var out [][]int
	for _, p := range permutations(n - 1) {
		for i := 0; i <= len(p); i++ {
			q := slices.Insert(slices.Clone(p), i, n-1)
			out = append(out, q)
		}
	}
	return out
}

// The same node on every reconcile, whatever order the cache lists the
// nodes in: the bootstrap node, a control plane. Never a worker, where the
// Traefik DaemonSet does not run (#103).
func TestNodeInternalIP_TheBootstrapNodeInEveryListOrder(t *testing.T) {
	nodes := labCluster()
	for _, order := range permutations(len(nodes)) {
		ip, err := nodeInternalIP(context.Background(), listedAs(nodes, order))
		if err != nil || ip != bootIP {
			t.Errorf("listed as %v: %q, %v; want %s", order, ip, err, bootIP)
		}
	}
}

// Without the bootstrap annotation (an agent that has not published it
// yet), the first control plane by name, in every list order.
func TestNodeInternalIP_AControlPlaneByNameWithoutTheBootstrapAnnotation(t *testing.T) {
	nodes := labCluster()
	delete(nodes[3].Annotations, k4allv1alpha1.NodeTypeAnnotation)
	for _, order := range permutations(len(nodes)) {
		ip, err := nodeInternalIP(context.Background(), listedAs(nodes, order))
		if err != nil || ip != control2IP {
			t.Errorf("listed as %v: %q, %v; want %s (c-control)", order, ip, err, control2IP)
		}
	}
}

func TestChooseIngressNode(t *testing.T) {
	deref := func(nodes []*corev1.Node) []corev1.Node {
		out := make([]corev1.Node, 0, len(nodes))
		for _, n := range nodes {
			out = append(out, *n)
		}
		return out
	}
	t.Run("the workers' addresses answer nothing", func(t *testing.T) {
		got := chooseIngressNode(deref(labCluster()))
		if got.ip != bootIP || !slices.Equal(got.elsewhere, []string{worker1IP, worker2IP}) {
			t.Errorf("%+v, want %s and the workers' addresses", got, bootIP)
		}
	})
	t.Run("a node being deleted is left out", func(t *testing.T) {
		nodes := labCluster()
		nodes[3].DeletionTimestamp = &metav1.Time{}
		if got := chooseIngressNode(deref(nodes)); got.ip != control2IP {
			t.Errorf("%+v, want %s", got, control2IP)
		}
	})
	t.Run("a node without an address is left out", func(t *testing.T) {
		nodes := labCluster()
		nodes[3].Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeHostName, Address: "x-boot"}}
		if got := chooseIngressNode(deref(nodes)); got.ip != control2IP {
			t.Errorf("%+v, want %s", got, control2IP)
		}
	})
	t.Run("no control-plane label at all: every node, by name", func(t *testing.T) {
		nodes := []*corev1.Node{ingressNode("b", worker2IP, false, false), ingressNode("a", worker1IP, false, false)}
		if got := chooseIngressNode(deref(nodes)); got.ip != worker1IP || len(got.elsewhere) != 0 {
			t.Errorf("%+v, want %s and nothing elsewhere", got, worker1IP)
		}
	})
	t.Run("only workers have addresses", func(t *testing.T) {
		nodes := labCluster()
		nodes[2].Status.Addresses, nodes[3].Status.Addresses = nil, nil
		if got := chooseIngressNode(deref(nodes)); got.ip != "" {
			t.Errorf("%+v, want no address: the controller runs on the control planes only", got)
		}
	})
}

func TestIngressNodeInputs(t *testing.T) {
	ctx := context.Background()
	got, err := ingressNodeInputs(ctx, listedAs(labCluster(), []int{0, 1, 2, 3}))
	if err != nil || got != "ingress-node-ip="+bootIP {
		t.Errorf("%q, %v", got, err)
	}
	// No address: nothing to follow, as PreInstall then leaves it out.
	if got, err := ingressNodeInputs(ctx, fake.NewClientBuilder().Build()); err != nil || got != "" {
		t.Errorf("no node: %q, %v; want empty", got, err)
	}
	// The nodes cannot be read: an error, nothing is applied on a guess.
	broken := interceptor.NewClient(fake.NewClientBuilder().Build(), interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("cache not synced")
		},
	})
	if _, err := ingressNodeInputs(ctx, broken); err == nil {
		t.Error("an unreadable node list gives no error")
	}
}

// Traefik's Service gets the bootstrap node's address in externalIPs, and
// its appliedHash follows that address, so a cluster that got a worker's
// address applies it again. With a dedicated IP the nodes add nothing.
func TestTraefikHook_PublishedOnAControlPlane(t *testing.T) {
	ctx := context.Background()
	nodes := labCluster()
	hook := NewTraefikHook(listedAs(nodes, []int{0, 1, 2, 3}), logr.Discard())
	nodePorts := k4allv1alpha1.ClusterConfigSpec{Ingress: k4allv1alpha1.IngressConfig{
		Traefik: &k4allv1alpha1.TraefikIngressConfig{IsDefault: true}}}

	values, err := hook.PreInstall(ctx, "traefik", k4allv1alpha1.ComponentSpec{}, nodePorts, map[string]interface{}{})
	if err != nil {
		t.Fatal(err)
	}
	spec := values["service"].(map[string]interface{})["spec"].(map[string]interface{})
	if got := spec["externalIPs"]; !slices.Equal(got.([]string), []string{bootIP}) {
		t.Errorf("externalIPs %v, want [%s]", got, bootIP)
	}

	var inputs ClusterInputs = hook
	if got, err := inputs.ClusterInputs(ctx, k4allv1alpha1.ComponentSpec{}, nodePorts); err != nil || got != "ingress-node-ip="+bootIP {
		t.Errorf("ClusterInputs %q, %v", got, err)
	}
	dedicated := nodePorts
	dedicated.Ingress.Traefik = &k4allv1alpha1.TraefikIngressConfig{IsDefault: true, DedicatedIP: "198.51.100.30"}
	if got, err := inputs.ClusterInputs(ctx, k4allv1alpha1.ComponentSpec{}, dedicated); err != nil || got != "" {
		t.Errorf("dedicated IP: ClusterInputs %q, %v; want empty", got, err)
	}
}
