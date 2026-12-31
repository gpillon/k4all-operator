package readiness

import (
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/upgradegraph"
)

// anyControlPlaneFirst is where the bootstrap node loses its place at the head
// of an upgrade (k4all#557): from v2.9.0 on, its release candidates included,
// k4all-upgrade starts a hop on any control plane, and the first one that finds
// the cluster on an older Kubernetes runs `kubeadm upgrade apply`. The tool of a
// release before runs it on the bootstrap node only, and lets no other control
// plane go before that node. A hop runs with the tool of the release it leaves.
const anyControlPlaneFirst = "v2.9.0-0"

// The places of the node types (the node-type annotation) in an upgrade; other
// nodes go last.
const (
	rankBootstrap = iota
	rankControlPlane
	rankWorker
	rankOther
)

// UpgradeRank returns the place of a node in an upgrade, from its annotations:
// the control planes, then the workers, then the others. annotations are those
// of every node: the bootstrap node goes before the other control planes only
// while one of them reports a release whose k4all-upgrade needs that, or none.
func UpgradeRank(annotations []map[string]string) func(map[string]string) int {
	bootstrap := rankControlPlane
	for _, a := range annotations {
		switch a[k4allv1alpha1.NodeTypeAnnotation] {
		case "bootstrap", "control":
			if c, err := upgradegraph.Compare(a[k4allv1alpha1.NodeReleaseAnnotation], anyControlPlaneFirst); err != nil || c < 0 {
				bootstrap = rankBootstrap
			}
		}
	}
	return func(a map[string]string) int {
		switch a[k4allv1alpha1.NodeTypeAnnotation] {
		case "bootstrap":
			return bootstrap
		case "control":
			return rankControlPlane
		case "worker":
			return rankWorker
		}
		return rankOther
	}
}
