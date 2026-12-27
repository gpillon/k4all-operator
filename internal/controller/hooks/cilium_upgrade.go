package hooks

import (
	"context"
	"fmt"

	"github.com/Masterminds/semver/v3"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// UpgradeBlocked implements UpgradeGuard: Cilium goes one minor version at a
// time, the only upgrade that its project tests. The release's upgradePath
// begins at the oldest version k4all 2.x installed, so a Cilium that k4all
// takes over (1.16 from k4all 1.4 to 1.7, gpillon/k4all-operator#233) can be
// further away.
func (h *CiliumHook) UpgradeBlocked(
	_ context.Context, spec k4allv1alpha1.ComponentSpec, installed string, _ k4allv1alpha1.ClusterConfigSpec,
) (string, error) {
	from, err := semver.NewVersion(installed)
	if err != nil {
		return "", nil // nothing runs, or no version to compare
	}
	to, err := semver.NewVersion(spec.Version)
	if err != nil || to.Major() != from.Major() || to.Minor() <= from.Minor()+1 {
		return "", nil
	}
	return fmt.Sprintf("Cilium %s runs, and Cilium is upgraded one minor version at a time: set its management in the "+
		"ReleaseManifest to Unmanaged, bring it to %d.%d by hand, and then set it to Managed again",
		installed, to.Major(), to.Minor()-1), nil
}
