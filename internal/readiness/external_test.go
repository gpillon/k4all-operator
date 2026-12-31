package readiness

import (
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

func TestExternalKubelets(t *testing.T) {
	kubelet := func(name, os, version string, labels map[string]string) corev1.Node {
		n := corev1.Node{}
		n.Name, n.Labels, n.Status.NodeInfo.OSImage, n.Status.NodeInfo.KubeletVersion = name, labels, os, version
		return n
	}
	cp := kubelet("cp-0", "Fedora Linux 45 (Forty Five)", "v1.36.8", map[string]string{"node-role.kubernetes.io/control-plane": ""})
	for _, c := range []struct {
		version, target string
		want            k4allv1alpha1.FindingSeverity
	}{
		{"v1.36.8", "1.36.8", ""},
		{"v1.36.12", "1.36.8", ""}, // only the minor counts
		{"v1.34.1", "1.37.0", ""},
		{"v1.33.9", "1.37.0", k4allv1alpha1.FindingBlocks},
		{"v1.33.9", "", ""},
		{"v1.37.0", "1.36.8", k4allv1alpha1.FindingDisrupts},
		{"v1.37.0", "1.37.0", k4allv1alpha1.FindingDisrupts}, // until the upgrade is done
		{"no version", "1.36.8", ""},
	} {
		got := externalKubelets([]corev1.Node{cp, kubelet("ext-0", "CachyOS", c.version, nil)}, c.target)
		if (c.want == "") != (len(got) == 0) || len(got) == 1 && (got[0].Severity != c.want || got[0].Object.Name != "ext-0") {
			t.Errorf("kubelet %s, release with %s: %+v, want %q", c.version, c.target, got, c.want)
		}
	}
	if got := externalKubelets([]corev1.Node{cp, kubelet("w-0", "Fedora Linux 45", "v1.33.0", nil)}, "1.37.0"); len(got) != 0 {
		t.Errorf("a k4all node gets its kubelet with its hop: %+v", got)
	}
}
