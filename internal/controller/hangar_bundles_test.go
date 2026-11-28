package controller

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// Hangar's two bundles in hangar-system have a switch each under
// features.virt.hangar: false uninstalls that one from a cluster with virt,
// through its own Remover, and leaves the other installed.
func TestReconcile_AHangarSwitchUninstallsOnlyItsBundle(t *testing.T) {
	for _, tc := range []struct {
		name       string
		hangar     *k4allv1alpha1.HangarSettings
		gone, kept string
	}{
		{"guestBridge false", &k4allv1alpha1.HangarSettings{GuestBridge: ptr.To(false)}, "hangar-guest-bridge", "hangar-node-agent"},
		{"nodeAgent false", &k4allv1alpha1.HangarSettings{NodeAgent: ptr.To(false)}, "hangar-node-agent", "hangar-guest-bridge"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, r := groupsOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{
				"hangar-node-agent":   gatedComponent("hangar-node-agent", "virt"),
				"hangar-guest-bridge": gatedComponent("hangar-guest-bridge", "virt"),
			})
			builtInRemover(t, r, tc.gone)
			setHangar(t, c, tc.hangar)

			reconcileProbe(t, r)

			assertGone(t, c, tc.gone)
			assertKept(t, c, "", tc.kept)
		})
	}
}

// setHangar turns virt on in the ClusterConfig, with hangar's settings.
func setHangar(t *testing.T, c client.Client, hangar *k4allv1alpha1.HangarSettings) {
	t.Helper()
	cc := &k4allv1alpha1.ClusterConfig{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "k4all-cluster-config"}, cc); err != nil {
		t.Fatal(err)
	}
	cc.Spec.Features.Virt = k4allv1alpha1.VirtConfig{Enabled: true, Hangar: hangar}
	if err := c.Update(context.Background(), cc); err != nil {
		t.Fatal(err)
	}
}
