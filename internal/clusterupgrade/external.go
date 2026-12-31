package clusterupgrade

import (
	"maps"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/external"
)

// externalAside takes from the external nodes what k4all-upgrade writes on a
// k4all node: there it is the operator's own release, for the k4all-upgrade of
// the other nodes (NodeTypeExternal), or left from before. What another
// rollout has in work there stays. letGo ends the step of a node that was made
// external in the middle of it: nobody answers there.
func externalAside(nodes []Node) (out []Node, letGo []Action) {
	out = append([]Node(nil), nodes...)
	for i := range out {
		n := &out[i]
		if !n.External {
			continue
		}
		switch {
		case n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != "":
			letGo = append(letGo, Action{Kind: Finish, Node: n.Name})
		case clusterRequest(*n):
			letGo = append(letGo, Action{Kind: ClearRequest, Node: n.Name})
		}
		n.Annotations = maps.Clone(n.Annotations)
		if n.Annotations == nil {
			n.Annotations = map[string]string{}
		}
		for _, key := range []string{k4allv1alpha1.NodeReleaseAnnotation, k4allv1alpha1.NodeUpgradePhaseAnnotation,
			k4allv1alpha1.NodeUpgradeMessageAnnotation, k4allv1alpha1.NodeUpgradeDoneAnnotation,
			k4allv1alpha1.NodeUpgradeReasonAnnotation, k4allv1alpha1.NodeUpgradeTargetAnnotation,
			k4allv1alpha1.NodeUpgradeCordonedAnnotation, k4allv1alpha1.NodeUpgradeAskedAnnotation} {
			delete(n.Annotations, key)
		}
		n.Annotations[k4allv1alpha1.NodeTypeAnnotation] = k4allv1alpha1.NodeTypeExternal
	}
	return out, letGo
}

func externalMessage(n Node) string {
	return external.LeftAlone + "; Kubernetes " + n.KubeletVersion
}
