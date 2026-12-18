package hooks_test

import (
	"context"
	"slices"
	"testing"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func speakerDaemonSet(args ...string) *unstructured.Unstructured {
	list := make([]interface{}, 0, len(args))
	for _, a := range args {
		list = append(list, a)
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1",
		"kind":       "DaemonSet",
		"metadata":   map[string]interface{}{"name": "speaker", "namespace": "metallb-system"},
		"spec": map[string]interface{}{"template": map[string]interface{}{"spec": map[string]interface{}{
			"containers": []interface{}{
				map[string]interface{}{"name": "speaker", "args": list},
				map[string]interface{}{"name": "frr", "args": []interface{}{"--keep"}},
			},
		}}},
	}}
}

func speakerArgs(t *testing.T, ds *unstructured.Unstructured) []string {
	t.Helper()
	containers, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "containers")
	for _, raw := range containers {
		c := raw.(map[string]interface{})
		if c["name"] == "speaker" {
			args, _, err := unstructured.NestedStringSlice(c, "args")
			if err != nil {
				t.Fatal(err)
			}
			return args
		}
	}
	t.Fatal("no speaker container")
	return nil
}

func node(name string, controlPlane bool, change func(*corev1.Node)) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{}}}
	if controlPlane {
		n.Labels["node-role.kubernetes.io/control-plane"] = ""
		n.Labels["node.kubernetes.io/exclude-from-external-load-balancers"] = ""
	}
	if change != nil {
		change(n)
	}
	return n
}

type mutatingHook interface {
	hooks.ManifestMutator
	hooks.ClusterInputs
}

func metalLBHook(t *testing.T, nodes ...client.Object) mutatingHook {
	t.Helper()
	c := fake.NewClientBuilder().WithObjects(nodes...).Build()
	h, ok := hooks.NewRegistry(c, logr.Discard()).Get("metallb").(mutatingHook)
	if !ok {
		t.Fatal("the metallb hook mutates no manifest")
	}
	return h
}

func announce(v bool) k4allv1alpha1.ClusterConfigSpec {
	return k4allv1alpha1.ClusterConfigSpec{Networking: k4allv1alpha1.NetworkingConfig{
		LoadBalancer: &k4allv1alpha1.LoadBalancerConfig{AnnounceFromControlPlane: &v},
	}}
}

func TestSpeakerAnnouncesFromControlPlane(t *testing.T) {
	single := []client.Object{node("cp", true, nil)}
	withWorker := []client.Object{node("cp", true, nil), node("w", false, nil)}
	cordoned := []client.Object{node("cp", true, nil), node("w", false, func(n *corev1.Node) { n.Spec.Unschedulable = true })}
	tainted := []client.Object{node("cp", true, nil), node("w", false, func(n *corev1.Node) {
		n.Spec.Taints = []corev1.Taint{{Key: "dedicated", Effect: corev1.TaintEffectNoSchedule}}
	})}
	notReady := []client.Object{node("cp", true, nil), node("w", false, func(n *corev1.Node) {
		n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}
	})}
	for name, c := range map[string]struct {
		nodes  []client.Object
		config k4allv1alpha1.ClusterConfigSpec
		args   []string
		want   []string
	}{
		"one node, left out":               {single, k4allv1alpha1.ClusterConfigSpec{}, []string{"--port=7472"}, []string{"--port=7472", "--ignore-exclude-lb"}},
		"a worker, left out":               {withWorker, k4allv1alpha1.ClusterConfigSpec{}, []string{"--port=7472"}, []string{"--port=7472"}},
		"a cordoned worker does not count": {cordoned, k4allv1alpha1.ClusterConfigSpec{}, nil, []string{"--ignore-exclude-lb"}},
		"a tainted worker does not count":  {tainted, k4allv1alpha1.ClusterConfigSpec{}, nil, []string{"--ignore-exclude-lb"}},
		"a worker that restarts counts":    {notReady, k4allv1alpha1.ClusterConfigSpec{}, nil, []string{}},
		"forced on with a worker":          {withWorker, announce(true), nil, []string{"--ignore-exclude-lb"}},
		"forced off on one node":           {single, announce(false), []string{"--ignore-exclude-lb", "--log-level=info"}, []string{"--log-level=info"}},
		"other forms are replaced":         {single, k4allv1alpha1.ClusterConfigSpec{}, []string{"--ignore-exclude-lb=false", "--ignore-exclude-lb"}, []string{"--ignore-exclude-lb"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := metalLBHook(t, c.nodes...)
			ds := speakerDaemonSet(c.args...)
			if !h.MutatesManifest(ds) {
				t.Fatal("the speaker's DaemonSet is not mutated")
			}
			if err := h.MutateManifest(context.Background(), k4allv1alpha1.ComponentSpec{}, c.config, ds, nil); err != nil {
				t.Fatal(err)
			}
			if got := speakerArgs(t, ds); !slices.Equal(got, c.want) {
				t.Errorf("args %q, want %q", got, c.want)
			}
			containers, _, _ := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "containers")
			if frr := containers[1].(map[string]interface{}); len(frr["args"].([]interface{})) != 1 {
				t.Errorf("another container changed: %v", frr)
			}
		})
	}
}

func TestOnlyTheSpeakerIsMutated(t *testing.T) {
	h := metalLBHook(t)
	other := speakerDaemonSet()
	other.SetName("controller")
	if h.MutatesManifest(other) {
		t.Error("a DaemonSet other than the speaker is mutated")
	}
	broken := speakerDaemonSet()
	_ = unstructured.SetNestedSlice(broken.Object, []interface{}{map[string]interface{}{"name": "other"}}, "spec", "template", "spec", "containers")
	if err := h.MutateManifest(context.Background(), k4allv1alpha1.ComponentSpec{}, announce(true), broken, nil); err == nil {
		t.Error("a speaker DaemonSet without its container gave no error")
	}
}

func TestMetalLBIsAppliedAgainWhenTheDecisionChanges(t *testing.T) {
	ctx := context.Background()
	alone, _ := metalLBHook(t, node("cp", true, nil)).ClusterInputs(ctx, k4allv1alpha1.ComponentSpec{}, k4allv1alpha1.ClusterConfigSpec{})
	joined, _ := metalLBHook(t, node("cp", true, nil), node("w", false, nil)).ClusterInputs(ctx, k4allv1alpha1.ComponentSpec{}, k4allv1alpha1.ClusterConfigSpec{})
	forced, _ := metalLBHook(t, node("cp", true, nil), node("w", false, nil)).ClusterInputs(ctx, k4allv1alpha1.ComponentSpec{}, announce(true))
	if alone == "" || alone == joined || forced != alone {
		t.Errorf("inputs: one node %q, with a worker %q, forced on %q", alone, joined, forced)
	}
}
