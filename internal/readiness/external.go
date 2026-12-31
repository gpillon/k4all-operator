package readiness

import (
	"fmt"

	"github.com/Masterminds/semver/v3"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/external"
	corev1 "k8s.io/api/core/v1"
)

// kubeletSkew is how many minor versions a kubelet may be behind the API
// server (Kubernetes' version skew policy). It may never be newer.
const kubeletSkew = 3

// externalKubelets are the external nodes whose kubelet does not go with the
// API server. target is the Kubernetes of the release checked, "" when not
// known; the API server now is the oldest kubelet of the k4all control planes,
// which run both from one image. Only the minor versions count.
//
// Too old for target blocks: the node would stop to be supported with the
// upgrade, and its own admin has to update it before. Newer than the API
// server is reported and holds nothing: it is so already, and the upgrade can
// only bring the two nearer.
func externalKubelets(nodes []corev1.Node, target string) []Finding {
	k4all, others := external.Split(nodes)
	var api *semver.Version
	for _, n := range k4all {
		if _, controlPlane := n.Labels["node-role.kubernetes.io/control-plane"]; !controlPlane {
			continue
		}
		if v, err := semver.NewVersion(n.Status.NodeInfo.KubeletVersion); err == nil && (api == nil || v.LessThan(api)) {
			api = v
		}
	}
	to, _ := semver.NewVersion(target)
	var out []Finding
	for _, n := range others {
		kubelet, err := semver.NewVersion(n.Status.NodeInfo.KubeletVersion)
		if err != nil {
			continue
		}
		switch {
		case to != nil && minorsAhead(to, kubelet) > kubeletSkew:
			out = append(out, finding(k4allv1alpha1.FindingBlocks, KindExternalKubelet, nodeRef(n.Name), fmt.Sprintf(
				"the external node %s has kubelet %s, too old for Kubernetes %s of this release (%d minor versions behind at most): update the kubelet there first",
				n.Name, kubelet.Original(), target, kubeletSkew)))
		case api != nil && minorsAhead(kubelet, api) > 0:
			out = append(out, finding(k4allv1alpha1.FindingDisrupts, KindExternalKubelet, nodeRef(n.Name), fmt.Sprintf(
				"the external node %s has kubelet %s, newer than the API server (%s), which Kubernetes does not support: go back to kubelet %d.%d there, and hold its package",
				n.Name, kubelet.Original(), api.Original(), api.Major(), api.Minor())))
		}
	}
	return out
}

// minorsAhead is how many minor versions a is after b, negative when before.
// Another major version counts as far away.
func minorsAhead(a, b *semver.Version) int64 {
	const major = 1000
	return (int64(a.Major())-int64(b.Major()))*major + int64(a.Minor()) - int64(b.Minor())
}
