package controller

import (
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
)

// The Event of the CRDs in a component's chart that are not k4all's to update.
const (
	crdsLeftAloneReason = "CRDsLeftAlone"
	applyCRDsAction     = "ApplyCRDs"
)

// crdsLeftAlone is told which CRDs of a component's chart somebody else owns
// (engine.CRDsLeftAlone). The component's message says it until its rollout is
// over, and an Event stays after it.
func (r *ReleaseReconciler) crdsLeftAlone(rm *k4allv1alpha1.ReleaseManifest, name string, said *string) func(string) {
	return func(what string) {
		*said = "the CRDs of its chart that others own are left as they are: " + what
		r.event(rm, corev1.EventTypeWarning, crdsLeftAloneReason, applyCRDsAction, name, name+": "+*said)
	}
}
