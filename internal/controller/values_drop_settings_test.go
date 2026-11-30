package controller

import (
	"strings"
	"testing"

	"github.com/go-logr/logr"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// The takeover of a Cilium release that would drop l2announcements.enabled
// says to set networking.cni.cilium.l2announcements, not to carry the value
// in componentOverrides (which the hook's own value would fight): the
// v2.7.1 note on setting it before allow-values-drop, in the message itself
// (k4all-operator#52).
func TestRefusedTakeover_NamesTheClusterConfigFields(t *testing.T) {
	hook := hooks.NewRegistry(nil, logr.Discard()).Get("cilium")
	for name, tc := range map[string]struct {
		paths []string
		keep  string
	}{
		"some": {[]string{"hubble.relay.enabled", "k8sClientRateLimit.qps", "l2announcements.enabled"},
			"to keep them, set the ClusterConfig's fields named, and carry the others in its componentOverrides.cilium values;"},
		"all":  {[]string{"l2announcements.enabled"}, "to keep them, set the ClusterConfig's fields named;"},
		"none": {[]string{"routingMode"}, "to keep them, carry them in the ClusterConfig's componentOverrides.cilium values;"},
	} {
		t.Run(name, func(t *testing.T) {
			dropped := &engine.ValuesDropError{Release: "cilium", Revision: 5, WrittenBy: "Helm", Paths: tc.paths}

			nameSettings(dropped, hook)
			msg := refusedTakeover(k4allv1alpha1.ComponentStatus{}, "cilium", dropped).Message

			if !strings.Contains(msg, tc.keep) {
				t.Errorf("message %q does not say %q", msg, tc.keep)
			}
			for _, p := range tc.paths {
				field := map[string]string{
					"hubble.relay.enabled":    "networking.cni.cilium.hubble",
					"l2announcements.enabled": "networking.cni.cilium.l2announcements",
				}[p]
				want := p
				if field != "" {
					want = p + " (the ClusterConfig's " + field + ")"
				}
				if !strings.Contains(msg, want) {
					t.Errorf("message %q does not name %q", msg, want)
				}
			}
			if !strings.Contains(msg, AllowValuesDropAnnotation+": cilium=5") {
				t.Errorf("message %q lost the way to drop them", msg)
			}
		})
	}
}
