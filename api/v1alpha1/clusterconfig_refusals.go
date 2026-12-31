package v1alpha1

// ClusterConfig condition types for a change of the spec on a running
// cluster that k4all does not carry out, or not yet. Each is there, False
// with reason Refused, while the spec asks for what the cluster does not
// have; its message says what is refused, why, and what to do. It is removed
// when the spec is what the cluster has again.
const (
	// ConditionCNISwitch: spec.networking.cni.type is not the CNI the
	// cluster runs (status.activeCNI). While it is refused k4all uninstalls
	// no CNI, installs none, and keeps MetalLB.
	ConditionCNISwitch = "CNISwitch"
	// ConditionMainBridge: spec.features.ovsBridge.enabled is not what the
	// cluster was installed with (OVSBridgeInstalledAnnotation). The field
	// only says what the install starts with: while the edit is refused
	// k4all changes nothing on the nodes' network.
	ConditionMainBridge = "MainBridge"
	// ConditionSecondaryNetworks: spec.features.ovsCni.enabled is off on a
	// cluster where k4all installed Multus. Refused while something needs
	// Multus, or a node is not Ready: Multus and OVS CNI stay installed and
	// managed, and status.features.ovsCniReady says what they are; the
	// removal starts by itself when that is over. ReasonRemoving while they
	// are being removed, with the nodes that are not done.
	ConditionSecondaryNetworks = "SecondaryNetworks"
)

// ReasonRefused is the reason of ConditionCNISwitch, ConditionMainBridge and
// ConditionSecondaryNetworks while k4all does not carry the change out.
const ReasonRefused = "Refused"

// ReasonRemoving is the reason of ConditionSecondaryNetworks while k4all
// removes Multus and OVS CNI.
const ReasonRemoving = "Removing"

// The values of ClusterConfig.status.activeCNI besides a CNI's name
// ("calico", "cilium"): what the cluster runs, never a copy of the spec.
const (
	// ActiveCNINone: the cluster has no CNI yet (a first install).
	ActiveCNINone = "none"
	// ActiveCNIMixed: the cluster has objects of Calico and of Cilium, and
	// nothing tells which one carries the pods.
	ActiveCNIMixed = "mixed"
)

// OVSBridgeInstalledAnnotation on the ClusterConfig is k4all's note of
// spec.features.ovsBridge.enabled as the cluster was installed: "true" or
// "false". The operator writes it once, the first time it sees the
// ClusterConfig, and works with it from then on: the field only says what
// the install starts with, and a later edit of it is refused
// (ConditionMainBridge).
const OVSBridgeInstalledAnnotation = "k4all.magesgate.com/ovs-bridge-installed"
