package hooks

import (
	"strings"
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
)

var _ UpgradeGuard = &CiliumHook{}

func TestCiliumGoesOneMinorAtATime(t *testing.T) {
	release := k4allv1alpha1.ComponentSpec{Version: "1.20.6", UpgradePath: []k4allv1alpha1.UpgradeStep{{Version: "1.19.12"}}}
	for installed, first := range map[string]string{ // first: what has to run before k4all goes on; "" it goes on
		"":         "", // a fresh install
		"1.16.1":   "1.18",
		"v1.17.18": "1.18",
		"1.18.18":  "",
		"1.19.1":   "",
		"1.19.12":  "",
		"1.20.6":   "",
		"1.21.0":   "", // a downgrade has its own guard
		"latest":   "",
	} {
		step, _ := engine.UpgradeStep(release, installed)
		reason, err := (&CiliumHook{}).UpgradeBlocked(t.Context(), step, installed, k4allv1alpha1.ClusterConfigSpec{})
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case first == "" && reason != "":
			t.Errorf("Cilium %q to %s is refused: %s", installed, step.Version, reason)
		case first != "" && !strings.Contains(reason, "bring it to "+first+" by hand,"):
			t.Errorf("Cilium %q to %s: %q, want it brought to %s first", installed, step.Version, reason, first)
		}
	}
}
