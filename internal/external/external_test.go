package external

import (
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func node(name, os, runtime string, kv ...string) corev1.Node {
	n := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{}}}
	n.Status.NodeInfo.OSImage, n.Status.NodeInfo.ContainerRuntimeVersion = os, runtime
	for i := 0; i+1 < len(kv); i += 2 {
		n.Annotations[kv[i]] = kv[i+1]
	}
	return n
}

func TestIs(t *testing.T) {
	const fedora, crio = "Fedora Linux 45 (Forty Five)", "cri-o://1.36.9"
	for name, c := range map[string]struct {
		node corev1.Node
		want bool
	}{
		"a k4all node":                        {node("n", fedora, crio, k4allv1alpha1.NodeReleaseAnnotation, "v2.8.0", k4allv1alpha1.NodeTypeAnnotation, "worker"), false},
		"a k4all node before 2.8":             {node("n", "Fedora CoreOS 43.20260301.3.0", "cri-o://1.35.2"), false},
		"just joined, nothing reported":       {node("n", fedora, crio), false},
		"no nodeInfo yet":                     {node("n", "", ""), false},
		"another Linux":                       {node("n", "CachyOS", crio), true},
		"another runtime":                     {node("n", fedora, "containerd://2.2.1"), true},
		"another Linux, annotated by hand":    {node("n", "CachyOS", crio, k4allv1alpha1.NodeReleaseAnnotation, "v2.8.0", k4allv1alpha1.NodeTypeAnnotation, "worker"), true},
		"the operator's mark decides nothing": {node("n", fedora, crio, k4allv1alpha1.NodeTypeAnnotation, k4allv1alpha1.NodeTypeExternal), false},
		"the admin says external":             {node("n", fedora, crio, k4allv1alpha1.NodeExternalAnnotation, "true"), true},
		"the admin says it is k4all's":        {node("n", "CachyOS", crio, k4allv1alpha1.NodeExternalAnnotation, "False"), false},
		"an annotation that says neither":     {node("n", "CachyOS", crio, k4allv1alpha1.NodeExternalAnnotation, "maybe"), true},
	} {
		if got := Is(&c.node); got != c.want {
			t.Errorf("%s: external = %v, want %v", name, got, c.want)
		}
	}
}

func TestKeepOff(t *testing.T) {
	nodes := []corev1.Node{node("a", "Fedora Linux 45", ""), node("b", "CachyOS", ""), node("c", "Debian GNU/Linux 13", "")}
	if got := KeepOff(nodes[:1]); got != nil {
		t.Errorf("no external node: affinity %+v, want none", got)
	}
	terms := KeepOff(nodes).NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) != 1 || len(terms[0].MatchFields) != 2 || terms[0].MatchFields[0].Values[0] != "b" || terms[0].MatchFields[1].Values[0] != "c" {
		t.Errorf("terms = %+v, want one that leaves out b and c, a name in each expression", terms)
	}
}
