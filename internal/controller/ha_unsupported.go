package controller

import (
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// haKeepalived is a value of ha.type up to k4all-operator v0.7. The CRD no
// longer has it, and k4all v2.7.8 starts no hop into v2.8.0 on a node that
// finds it, but a stored ClusterConfig may still carry it: a worker cannot
// find keepalived, and an admin can force the hop. The API server accepts
// every write that leaves the value as it is (CRD validation ratcheting,
// Kubernetes 1.30 and later), so the operator goes on with everything else.
// It does nothing for keepalived, and keeps its hands off the address of the
// control planes (nodeRender.vipRefuses, vipScript).
const haKeepalived = "keepalived"

const keepalivedUnsupported = "keepalived is not supported from v0.8.0 of k4all-operator (k4all v2.8.0): " +
	"move the API address to kube-vip, as https://github.com/gpillon/k4all/wiki/Keepalived-to-kube-vip says"

// setUnsupportedHA sets the UnsupportedHA condition of config while its
// ha.type is keepalived, and removes it otherwise.
func setUnsupportedHA(config *k4allv1alpha1.ClusterConfig) {
	if config.Spec.Cluster.HA.Type != haKeepalived {
		meta.RemoveStatusCondition(&config.Status.Conditions, k4allv1alpha1.ConditionUnsupportedHA)
		return
	}
	meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
		Type:               k4allv1alpha1.ConditionUnsupportedHA,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: config.Generation,
		Reason:             "Keepalived",
		Message:            keepalivedUnsupported + "; until then k4all leaves keepalived and the control planes' address as they are",
	})
}
