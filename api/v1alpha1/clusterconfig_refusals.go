package v1alpha1

// ClusterConfig condition types for a change of the spec on a running
// cluster that k4all does not carry out. Each is there, False with reason
// Refused, while the spec asks for what the cluster does not have; its
// message says what is refused, why, and what to do. It is removed when the
// spec is what the cluster has again.
const (
	// ConditionCNISwitch: spec.networking.cni.type is not the CNI the
	// cluster runs (status.activeCNI). While it is refused k4all uninstalls
	// no CNI, installs none, and keeps MetalLB.
	ConditionCNISwitch = "CNISwitch"
)

// ReasonRefused is the reason of ConditionCNISwitch while k4all does not
// carry the change out.
const ReasonRefused = "Refused"

// The values of ClusterConfig.status.activeCNI besides a CNI's name
// ("calico", "cilium"): what the cluster runs, never a copy of the spec.
const (
	// ActiveCNINone: the cluster has no CNI yet (a first install).
	ActiveCNINone = "none"
	// ActiveCNIMixed: the cluster has objects of Calico and of Cilium, and
	// nothing tells which one carries the pods.
	ActiveCNIMixed = "mixed"
)
