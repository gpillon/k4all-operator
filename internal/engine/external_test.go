package engine

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestKeepOffExternal(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	node := func(name, os string) *corev1.Node {
		n := &corev1.Node{}
		n.Name, n.Labels = name, map[string]string{"node-role.kubernetes.io/control-plane": ""}
		n.Status.NodeInfo.OSImage = os
		return n
	}
	k4all, other := node("cp-0", "Fedora Linux 45 (Forty Five)"), node("cp-1", "Debian GNU/Linux 13")
	on := func(nodes ...*corev1.Node) (*corev1.Affinity, error) {
		b := fake.NewClientBuilder().WithScheme(scheme)
		for _, n := range nodes {
			b = b.WithObjects(n)
		}
		return keepOffExternal(context.Background(), b.Build())
	}
	if a, err := on(k4all); a != nil || err != nil {
		t.Errorf("no external node: %v, %v; want no affinity", a, err)
	}
	if a, err := on(k4all, other); a == nil || err != nil {
		t.Errorf("one external control plane: %v, %v; want an affinity", a, err)
	}
	if _, err := on(other); err == nil || !strings.Contains(err.Error(), "cp-1") {
		t.Errorf("external control planes only: %v, want a refusal that names cp-1", err)
	}
}
