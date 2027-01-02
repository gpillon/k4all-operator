package controller

import (
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// appliedConfig is the spec the components are applied from: spec without
// features.cloister.bootServer when the release has no component for it. The
// Cloister of such a release cannot run its boot server alone, and nothing
// is installed for the setting, its console in Headlamp included
// (CloisterBootServerReady says so).
func appliedConfig(
	spec k4allv1alpha1.ClusterConfigSpec, components map[string]k4allv1alpha1.ComponentSpec,
) k4allv1alpha1.ClusterConfigSpec {
	if _, inRelease := components[hooks.CloisterBootComponent]; inRelease ||
		!engine.FeatureEnabled(engine.FeatureCloisterBootServer, spec) {
		return spec
	}
	without := *spec.DeepCopy()
	without.Features.Cloister.BootServer = nil
	return without
}

// cloisterBootServerCondition is the CloisterBootServerReady condition of the
// ClusterConfig: the component cloister-boot, or what is missing for it.
// false: the boot server is off and not installed, and the ClusterConfig has
// no such condition.
func cloisterBootServerCondition(
	config *k4allv1alpha1.ClusterConfig, rm *k4allv1alpha1.ReleaseManifest,
) (metav1.Condition, bool) {
	set := func(status metav1.ConditionStatus, reason, message string) (metav1.Condition, bool) {
		return metav1.Condition{Type: k4allv1alpha1.ConditionCloisterBootServerReady, ObservedGeneration: config.Generation,
			Status: status, Reason: reason, Message: message}, true
	}
	name := hooks.CloisterBootComponent
	st := rm.Status.Components[name]
	about := fmt.Sprintf("%s is %s", name, orPending(st.State))
	if st.Message != "" {
		about += ": " + st.Message
	}
	if !engine.FeatureEnabled(engine.FeatureCloisterBootServer, config.Spec) {
		if uninstallUnfinished(st) || strings.HasPrefix(st.Message, uninstallQueuedPrefix) ||
			strings.HasPrefix(st.Message, uninstallRefusedPrefix) {
			return set(metav1.ConditionFalse, k4allv1alpha1.ReasonCloisterBootServerUninstalling, about)
		}
		return metav1.Condition{}, false
	}
	spec, inRelease := rm.Spec.Components[name]
	if !inRelease {
		return set(metav1.ConditionFalse, k4allv1alpha1.ReasonCloisterBootServerNotInRelease, fmt.Sprintf(
			"Nothing is installed for features.cloister.bootServer: ReleaseManifest %s has no component %s. The Cloister of "+
				"this k4all release%s cannot run its boot server for k4all. Upgrade k4all to a release that has the component",
			rm.Name, name, versionInBrackets(rm.Spec.Components[hooks.CloisterComponent].Version)))
	}
	switch {
	case spec.Management == k4allv1alpha1.ComponentManagementUnmanaged ||
		spec.Management == k4allv1alpha1.ComponentManagementRemoved:
		return set(metav1.ConditionFalse, k4allv1alpha1.ReasonCloisterBootServerNotManaged, fmt.Sprintf(
			"ReleaseManifest %s has %s with management %s: k4all-operator neither installs nor checks it (%s)",
			rm.Name, name, spec.Management, about))
	case st.State == k4allv1alpha1.ComponentStateFailed:
		return set(metav1.ConditionFalse, k4allv1alpha1.ReasonCloisterBootServerInstallFailed, about)
	case st.State != k4allv1alpha1.ComponentStateInstalled:
		return set(metav1.ConditionFalse, k4allv1alpha1.ReasonCloisterBootServerInstalling, about)
	}
	// Hosted clusters that are off stay installed while a HostedCluster holds
	// them (CloisterHook.UninstallBlocked).
	with := "without hosted clusters"
	cloister := rm.Status.Components[hooks.CloisterComponent]
	if engine.FeatureEnabled(engine.FeatureCloister, config.Spec) ||
		cloister.State == k4allv1alpha1.ComponentStateInstalled || cloister.InstalledVersion != "" {
		with = "beside the hosted clusters"
	}
	return set(metav1.ConditionTrue, k4allv1alpha1.ReasonCloisterBootServerReady, fmt.Sprintf(
		"The boot server of Cloister %s runs %s", st.InstalledVersion, with))
}

func versionInBrackets(version string) string {
	if version == "" {
		return ""
	}
	return " (" + version + ")"
}
