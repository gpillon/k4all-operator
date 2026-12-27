package hooks_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/drain"
	"github.com/gpillon/k4all-operator/internal/nodesettings"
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
	cordoned := func(label, mark string, step ...string) []client.Object {
		return []client.Object{node("cp", true, nil), node("w", false, func(n *corev1.Node) {
			n.Spec.Unschedulable = true
			n.Spec.Taints = []corev1.Taint{{Key: corev1.TaintNodeUnschedulable, Effect: corev1.TaintEffectNoSchedule}}
			if label != "" {
				n.Labels = map[string]string{drain.Label: label}
			}
			n.Annotations = map[string]string{k4allv1alpha1.NodeUpgradeCordonedAnnotation: mark}
			for _, cordon := range step {
				n.Annotations[nodesettings.StepAnnotation] = nodesettings.Step{Cordon: cordon}.Encode()
			}
		})}
	}
	tainted := []client.Object{node("cp", true, nil), node("w", false, func(n *corev1.Node) {
		n.Spec.Taints = []corev1.Taint{{Key: "dedicated", Effect: corev1.TaintEffectNoSchedule}}
	})}
	away := func(since time.Duration, status corev1.ConditionStatus) []client.Object {
		return []client.Object{node("cp", true, nil), node("w", false, func(n *corev1.Node) {
			n.Spec.Unschedulable, n.Labels = true, map[string]string{drain.Label: "true"}
			n.Spec.Taints = []corev1.Taint{{Key: corev1.TaintNodeUnschedulable, Effect: corev1.TaintEffectNoSchedule},
				{Key: corev1.TaintNodeUnreachable, Effect: corev1.TaintEffectNoExecute}}
			n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status,
				LastTransitionTime: metav1.NewTime(time.Now().Add(-since))}}
		})}
	}
	starting := []client.Object{node("cp", true, nil), node("w", false, func(n *corev1.Node) {
		n.Spec.Taints = []corev1.Taint{{Key: "node.cilium.io/agent-not-ready", Effect: corev1.TaintEffectNoSchedule}}
	})}
	for name, c := range map[string]struct {
		nodes  []client.Object
		config k4allv1alpha1.ClusterConfigSpec
		args   []string
		want   []string
	}{
		"one node, left out": {single, k4allv1alpha1.ClusterConfigSpec{}, []string{"--port=7472"}, []string{"--port=7472", "--ignore-exclude-lb"}},
		"a worker, left out": {withWorker, k4allv1alpha1.ClusterConfigSpec{}, []string{"--port=7472"}, []string{"--port=7472"}},
		"a worker that k4all drains counts": {cordoned("true", k4allv1alpha1.NodeCordonedByOperator),
			k4allv1alpha1.ClusterConfigSpec{}, nil, []string{}},
		"a worker cordoned by hand does not": {cordoned("", ""), k4allv1alpha1.ClusterConfigSpec{}, nil, []string{"--ignore-exclude-lb"}},
		"a worker in a step of the node settings counts": {cordoned("true", "", nodesettings.CordonByK4all),
			k4allv1alpha1.ClusterConfigSpec{}, nil, []string{}},
		"nor in a step of the node settings": {cordoned("true", "", nodesettings.CordonAlready),
			k4allv1alpha1.ClusterConfigSpec{}, nil, []string{"--ignore-exclude-lb"}},
		"nor while k4all upgrades it": {cordoned("true", k4allv1alpha1.NodeCordonedAlready),
			k4allv1alpha1.ClusterConfigSpec{}, nil, []string{"--ignore-exclude-lb"}},
		"a tainted worker does not count":  {tainted, k4allv1alpha1.ClusterConfigSpec{}, nil, []string{"--ignore-exclude-lb"}},
		"a worker that restarts counts":    {away(8*time.Minute, corev1.ConditionUnknown), k4allv1alpha1.ClusterConfigSpec{}, nil, []string{}},
		"a worker without its CNI counts":  {starting, k4allv1alpha1.ClusterConfigSpec{}, nil, []string{}},
		"a worker away for long does not":  {away(20*time.Minute, corev1.ConditionUnknown), k4allv1alpha1.ClusterConfigSpec{}, nil, []string{"--ignore-exclude-lb"}},
		"a worker drained for long counts": {away(20*time.Hour, corev1.ConditionTrue), k4allv1alpha1.ClusterConfigSpec{}, nil, []string{}},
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
