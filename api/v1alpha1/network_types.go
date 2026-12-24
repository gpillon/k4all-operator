/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// The node network API (k4all v2.7.7): three cluster-scoped kinds, and the
// interface inventory in the NodeConfig status.
//
//   - NetworkBridge: an OVS bridge on the nodes, with its uplink (a NIC, a
//     bond of NICs, or none). What a virtual switch is on a virtualizer.
//   - ClusterNetwork: a network on a bridge, a VLAN or the untagged one.
//     Nodes can have an address on it (storage, migration), and VMs and
//     pods can attach to it. What a port group is on a virtualizer.
//   - NetworkTest: a one-shot check that the nodes really talk to each
//     other on a network, or on a VLAN that is not configured yet.
//
// The operator turns bridges and networks into one nmstate
// NodeNetworkConfigurationPolicy per node, applied one node at a time, and
// into NetworkAttachmentDefinitions. Other consumers (Cairn for Ceph's
// networks, Hangar for the workload networks its VMs attach to) read
// ClusterNetwork and its roles.

// Annotations of a NetworkBridge or a ClusterNetwork.
const (
	// NetworkConfirmTimeoutAnnotation, set together with a create or a spec
	// change: once the change is on every node, it must be confirmed within
	// this duration (a Go duration, 30s to 30m), or the operator puts the
	// spec back as it was at the last confirmed change (and deletes an
	// object that was never confirmed). It does the same when the rollout
	// stops before that and stands still for 15 minutes, or for this duration
	// when it is longer.
	NetworkConfirmTimeoutAnnotation = "network.k4all.magesgate.com/confirm-timeout"
	// NetworkConfirmedGenerationAnnotation confirms a change: the
	// metadata.generation that is kept.
	NetworkConfirmedGenerationAnnotation = "network.k4all.magesgate.com/confirmed-generation"
	// NetworkLastConfirmedSpecAnnotation is the operator's: the spec, as
	// JSON, of the last confirmed generation.
	NetworkLastConfirmedSpecAnnotation = "network.k4all.magesgate.com/last-confirmed-spec"
	// NetworkCiliumDeviceAddedAnnotation, "true" on a NetworkBridge, is for a
	// Cilium that k4all does not manage: the admin added the bridge to
	// Cilium's devices and restarted its agents, so the bridge may take the
	// nodes' addresses. The operator still checks what it can read. It
	// changes nothing where k4all manages Cilium. Any other value is as none.
	NetworkCiliumDeviceAddedAnnotation = "network.k4all.magesgate.com/cilium-device-added"
	// NetworkManagedByLabel marks the objects the operator makes from
	// bridges and networks (NNCPs, NetworkAttachmentDefinitions, test pods).
	NetworkManagedByLabel = "network.k4all.magesgate.com/managed"
)

// The bridge on the nodes' main interface.
const (
	// MainBridgeName is the name of the NetworkBridge on the nodes' main
	// interface, and of the bridge on the nodes: host scripts name it.
	MainBridgeName = "ovs-bridge"
	// MainBridgeSeededAnnotation on the ClusterConfig says that the operator
	// decided, once, whether the cluster starts with the NetworkBridge
	// MainBridgeName: "true" when it made sure the object exists (the
	// cluster was installed with features.ovsBridge), "false" when it made
	// none. It never decides again: an admin who removes the bridge keeps it
	// removed, and features.ovsBridge.enabled only says what the install
	// started with.
	MainBridgeSeededAnnotation = "network.k4all.magesgate.com/main-bridge-seeded"
	// MainBridgeTakeOverAnnotation on the NetworkBridge MainBridgeName asks
	// k4all, with the value "true", to take over the bridge on the nodes
	// that have it from an install before v0.8.0: one node at a time, the
	// node's own policy names the bridge and the policy of the older k4all
	// is deleted. Without it k4all leaves those nodes as they are until the
	// NetworkBridge's spec is changed or the NetworkBridge is deleted, which
	// ask for the same.
	MainBridgeTakeOverAnnotation = "network.k4all.magesgate.com/take-over"
	// MainBridgeAsFoundAnnotation on the NetworkBridge MainBridgeName is the
	// generation it had when k4all first found it on a cluster whose nodes
	// have the bridge from an install before v0.8.0. A later generation is a
	// change of its spec: it asks for the take-over.
	MainBridgeAsFoundAnnotation = "network.k4all.magesgate.com/as-found-generation"
	// NetworkConditionWaitsForTakeOver is the condition (True) of the
	// NetworkBridge MainBridgeName while nodes have the bridge from an
	// install before v0.8.0 and nobody asked for the take-over. Its message
	// says how many nodes, and how to ask. Nothing waits for it.
	NetworkConditionWaitsForTakeOver = "WaitsForTakeOver"
	// NetworkTakeOverOnDemandReason is the reason of that condition.
	NetworkTakeOverOnDemandReason = "OnDemand"
)

// Phases of a bridge or a network, cluster-wide and per node.
const (
	NetworkPhasePending    = "Pending"
	NetworkPhaseApplying   = "Applying"
	NetworkPhaseReady      = "Ready"
	NetworkPhaseFailed     = "Failed"
	NetworkPhaseRolledBack = "RolledBack"
	// A node the object does not concern: outside the bridge's nodeSelector.
	NetworkPhaseSkipped = "Skipped"
	// A bridge the node had already, which k4all did not make.
	NetworkPhaseAdopted = "Adopted"
)

// Reasons of a node's entry in the status of a NetworkBridge or of a
// ClusterNetwork (status.nodes[].reason): why the node is in its phase, for
// a console to act on without reading the message. Empty when there is
// nothing to say (Ready). The message stays the text for people.
const (
	// The node is not concerned (Skipped): outside the bridge's
	// nodeSelector (for a network, its bridge is not on the node); or, in
	// phase Applying or Failed, it left the selection and what k4all made
	// there is being removed.
	NetworkReasonOutsideSelector = "OutsideSelector"
	// A network with nodeAccess has no address for the node (Skipped); or
	// it lost it, and its interface is being removed.
	NetworkReasonNoAddress = "NoAddress"
	// The object is being deleted, and is being removed from the node.
	NetworkReasonRemoving = "Removing"
	// The bridge was on the node before k4all managed it, made by hand:
	// k4all leaves it as it is (Adopted).
	NetworkReasonAdopted = "Adopted"
	// The bridge is the one an older k4all made on the node's main interface
	// (its policy ovs-bridge-<node> is still there). The NetworkBridge takes
	// it over once that was asked for (MainBridgeTakeOverAnnotation), at the
	// node's turn; until then the node says Adopted with this reason: nothing
	// moves on the node, and nothing waits for it.
	NetworkReasonWaitsForTakeOver = "WaitsForTakeOver"
	// nmstate has not reported the node's network (Pending). Once it had the
	// time to and did not, the rollout goes on without the node.
	NetworkReasonUnreported = "Unreported"
	// nmstate is not installed on the cluster (Pending).
	NetworkReasonNoNmstate = "NoNmstate"
	// The node is not ready (Pending): the rollout goes on without it, and
	// it gets its configuration in its turn once it is back.
	NetworkReasonNotReady = "NotReady"
	// The bridge takes the node's addresses once the CNI knows it, and k4all
	// cannot see to that yet, or at all: the message says what is missing
	// (Pending). The nodes after it wait too.
	NetworkReasonWaitsForCilium = "WaitsForCilium"
	// k4all restarts the Cilium agent of the node, which then knows the
	// bridge: the node's address has not moved yet (Applying).
	NetworkReasonRestartsCilium = "RestartsCilium"
	// The Cilium agent k4all restarted was not ready in time: the rollout
	// stopped, and the node's address has not moved (Failed).
	NetworkReasonCiliumNotReady = "CiliumNotReady"
	// The network waits for its bridge on the node (Pending).
	NetworkReasonWaitsForBridge = "WaitsForBridge"
	// Another node goes first: one node at a time (Pending).
	NetworkReasonWaitsForTurn = "WaitsForTurn"
	// A CNI switch, an upgrade hop or a node-settings step changes a node now
	// (Pending): the rollout goes on by itself once that is over. A network
	// that waits for its bridge on a node where the bridge waits for this has
	// the same reason. An object that is Pending and whose Pending nodes all
	// have this reason waits for the other change, and must not hold it: an
	// upgrade that waited for such an object would wait for ever.
	NetworkReasonNodesBusy = "NodesBusy"
	// The rollout stopped at a node where the change failed (Pending): it
	// goes on once the bridges or the networks change.
	NetworkReasonStoppedByFailure = "StoppedByFailure"
	// nmstate applies the node's change now (Applying).
	NetworkReasonApplying = "Applying"
	// nmstate failed the node's change, or rolled the node back (Failed or
	// RolledBack); the message is nmstate's.
	NetworkReasonApplyFailed = "ApplyFailed"
	// The node stopped answering while nmstate applied its change (Failed).
	NetworkReasonLost = "Lost"
	// nmstate did not finish the node's change in time (Failed).
	NetworkReasonTimeout = "Timeout"
	// The spec cannot be made on the node, which never had it (Failed).
	NetworkReasonUnplannable = "Unplannable"
	// The spec cannot be made on the node, which keeps what it has of the
	// object as it was last applied (Failed).
	NetworkReasonKeepsCurrent = "KeepsCurrent"
	// The node has an interface of the name already, which k4all did not
	// make (Failed).
	NetworkReasonNameTaken = "NameTaken"
	// The bridge carries the node's addresses and has no single uplink to
	// give them back to: it stays until they are moved by hand (Failed).
	NetworkReasonStuck = "Stuck"
	// The API VIP of this control plane cannot follow the node's address, so
	// the address does not move: nothing changed on the node (Failed).
	NetworkReasonVIPRefused = "VIPRefused"
	// The node's address moves, and the API VIP with it: the operator checks
	// that it can before, and waits until it did after (Applying).
	NetworkReasonMovesVIP = "MovesVIP"
	// The node's address moved, and the API VIP did not follow in time, or
	// the node's kube-vip did not run again (Failed).
	NetworkReasonVIPNotMoved = "VIPNotMoved"
)

// The condition InUse of a NetworkBridge (status.conditions). It is there,
// and True, on a bridge that is being deleted while something uses it: a
// ClusterNetwork on it, a NetworkAttachmentDefinition k4all did not make
// whose configuration names it (as its bridge, as the master of a macvlan,
// ipvlan or vlan, or by its ovs-cni resource), a pod attached through an
// attachment that names it or that asks for its ovs-cni resource, or a
// VirtualMachine whose spec names such an attachment. The bridge stays on its
// nodes meanwhile, and the message lists what uses it. A bridge that is not
// being deleted has no such condition: nothing is looked up for it, and an
// edit of its spec is not held (NetworkBridgeSpec.nodeSelector).
//
// The delete is not refused: it waits, and it cannot be taken back. The
// bridge is removed from its nodes when the last thing that uses it is gone.
// Removing the object's finalizer by hand ends the wait the other way: the
// object is gone at once, and the operator then removes the bridge from the
// nodes whatever uses it. A new bridge that nobody confirmed and that the
// operator deletes to undo it is held in the same way: its confirmation stays
// Reverting meanwhile, and that state holds upgrades and CNI switches.
//
// What is not seen: a pod whose attachment was deleted while it ran, unless
// it asks for the bridge's ovs-cni resource (the pod of a VM does not):
// nothing in the cluster says which bridge it is on. The delete of a
// ClusterNetwork does not delete its attachments under a pod (the network's
// own condition InUse). An edit of spec.workloadAccess on a network that is
// not being deleted still does, and an attachment written by hand can be
// deleted by hand.
//
// A pod or a VM whose bridge, or whose attachment, was removed under it does
// not get its interface back when they return: it keeps running, with a dead
// interface and no sign of it, until it is restarted.
const (
	NetworkBridgeConditionInUse = "InUse"
	// NetworkBridgeInUseReason is the reason of the condition, and of the
	// Warning Event written when what uses the bridge changes.
	NetworkBridgeInUseReason = "BridgeInUse"
)

// The condition InUse of a ClusterNetwork (status.conditions). It is there,
// and True, on a network that is being deleted while a pod that has not ended
// is attached through one of its NetworkAttachmentDefinitions (the pod of a
// VM is one). The network stays as it is meanwhile: its attachments, its
// interfaces on the nodes, and its hold on its bridge. The message lists the
// pods. As for a bridge, the delete is not refused: it waits, and cannot be
// taken back; removing the finalizer by hand ends the wait at once, under the
// pods. While it waits, the attachments stay as they are, whatever
// spec.workloadAccess comes to say. The wait ends at the first look that
// finds no such pod: a VM that is restarted meanwhile lets the delete go on
// in the gap between its two pods.
//
// A network that is not being deleted has no such condition, and an edit
// that takes a namespace out of its spec.workloadAccess, or turns it off, is
// not held: those attachments are deleted under the pods there.
const (
	ClusterNetworkConditionInUse = "InUse"
	// ClusterNetworkInUseReason is the reason of the condition, and of the
	// Warning Event written when what uses the network changes.
	ClusterNetworkInUseReason = "NetworkInUse"
)

// NetworkNodeReasons are the reasons a node's entry can have, each once.
var NetworkNodeReasons = []string{
	NetworkReasonOutsideSelector, NetworkReasonNoAddress, NetworkReasonRemoving, NetworkReasonAdopted,
	NetworkReasonWaitsForTakeOver,
	NetworkReasonUnreported, NetworkReasonNoNmstate, NetworkReasonNotReady, NetworkReasonWaitsForCilium,
	NetworkReasonRestartsCilium, NetworkReasonCiliumNotReady,
	NetworkReasonWaitsForBridge, NetworkReasonWaitsForTurn, NetworkReasonNodesBusy, NetworkReasonStoppedByFailure,
	NetworkReasonApplying, NetworkReasonApplyFailed, NetworkReasonLost, NetworkReasonTimeout,
	NetworkReasonUnplannable, NetworkReasonKeepsCurrent, NetworkReasonNameTaken, NetworkReasonStuck,
	NetworkReasonVIPRefused, NetworkReasonMovesVIP, NetworkReasonVIPNotMoved,
}

// Known roles of a ClusterNetwork. A consumer looks for the role it needs.
const (
	// NetworkRoleWorkload is a workload network: VMs and pods attach to it.
	NetworkRoleWorkload           = "workload"
	NetworkRoleStorage            = "storage"
	NetworkRoleStorageReplication = "storage-replication"
	NetworkRoleMigration          = "migration"
	NetworkRoleBackup             = "backup"
)

// ---------------------------------------------------------------- bridge

// NetworkBridgeSpec is an OVS bridge on the nodes.
// +kubebuilder:validation:XValidation:rule="!has(self.nodes) || self.nodes.all(n, self.nodes.exists_one(m, m.name == n.name))",message="a node has one entry in nodes"
type NetworkBridgeSpec struct {
	// What the bridge is for, in a few words.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Description string `json:"description,omitempty"`
	// The nodes that get the bridge: a label selector over the Node
	// objects. matchLabels picks nodes by label; chosen nodes are a
	// matchExpressions entry {key: kubernetes.io/hostname, operator: In,
	// values: [their hostname labels]}. Absent or empty: every node. A node
	// that leaves the selection has the bridge removed, also under the pods
	// and the VMs attached to it there: only a delete of the bridge waits
	// for what uses it (the condition InUse). A selector that is
	// not valid fails the bridge (phase Failed), and the nodes keep what
	// they have of it, as any change the operator cannot plan.
	// +optional
	NodeSelector *metav1.LabelSelector `json:"nodeSelector,omitempty"`
	// The uplink of the bridge on every node, unless nodes says otherwise
	// for one. Absent: a bridge with no uplink, a network inside each node.
	// +optional
	Uplink *BridgeUplink `json:"uplink,omitempty"`
	// The uplink on the nodes whose NICs differ.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=256
	Nodes []BridgeNodeUplink `json:"nodes,omitempty"`
	// MTU of the bridge and of its uplink. Absent: the uplink's.
	// +optional
	// +kubebuilder:validation:Minimum=576
	// +kubebuilder:validation:Maximum=9216
	MTU *int32 `json:"mtu,omitempty"`
}

// BridgeUplink is what connects a bridge to the physical network.
// +kubebuilder:validation:XValidation:rule="!(has(self.defaultRoute) && self.defaultRoute && has(self.interfaces) && size(self.interfaces) > 0)",message="defaultRoute or interfaces, not both"
// +kubebuilder:validation:XValidation:rule="!has(self.bond) || (has(self.interfaces) && size(self.interfaces) >= 1)",message="a bond needs interfaces"
type BridgeUplink struct {
	// Take the interface the node's default route goes through, whatever
	// its name. The node's addresses, routes and DNS move to the bridge:
	// the node keeps its address. This is "an OVS bridge on every node".
	// +optional
	DefaultRoute bool `json:"defaultRoute,omitempty"`
	// The NICs, by name. One: the uplink is that NIC. Two or more: they
	// are bonded. An interface that carries the node's addresses moves
	// them to the bridge.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=15
	Interfaces []string `json:"interfaces,omitempty"`
	// The bond of two or more interfaces. Absent with two or more
	// interfaces: active-backup.
	// +optional
	Bond *BridgeBond `json:"bond,omitempty"`
}

// BridgeBond is the bond a bridge has as its uplink.
type BridgeBond struct {
	// active-backup needs nothing on the switch. 802.3ad is LACP: the
	// switch ports must be an LACP group. balance-xor needs a static
	// group on the switch.
	// +optional
	// +kubebuilder:validation:Enum=active-backup;802.3ad;balance-xor;balance-tlb;balance-alb
	Mode string `json:"mode,omitempty"`
	// The bond's name on the node. Absent: the operator names it after
	// the bridge.
	// +optional
	// +kubebuilder:validation:MaxLength=15
	// +kubebuilder:validation:Pattern=`^[a-zA-Z][a-zA-Z0-9_.-]*$`
	Name string `json:"name,omitempty"`
}

// BridgeNodeUplink is the uplink of a bridge on one node.
type BridgeNodeUplink struct {
	// The node's name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// The uplink there, in place of spec.uplink.
	Uplink BridgeUplink `json:"uplink"`
}

// NetworkBridgeStatus is where the bridge is on the nodes.
type NetworkBridgeStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Pending, Applying, Ready, Failed or RolledBack.
	// +optional
	Phase string `json:"phase,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// One entry per node.
	// +optional
	// +listType=map
	// +listMapKey=name
	Nodes []BridgeNodeStatus `json:"nodes,omitempty"`
	// The change that waits for its confirmation, or the last one.
	// +optional
	Confirmation *NetworkConfirmation `json:"confirmation,omitempty"`
	// Ready: the bridge is on its nodes as its spec says. InUse, on a bridge
	// that is being deleted: something uses it, so it stays on its nodes, and
	// the message lists what (ClusterNetworks, NetworkAttachmentDefinitions
	// k4all did not make, pods, VirtualMachines).
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// BridgeNodeStatus is the bridge on one node.
type BridgeNodeStatus struct {
	Name string `json:"name"`
	// Pending, Applying, Ready, Failed, RolledBack, Skipped or Adopted.
	// +optional
	Phase string `json:"phase,omitempty"`
	// The NICs of the uplink on this node.
	// +optional
	// +listType=atomic
	Uplink []string `json:"uplink,omitempty"`
	// The bond, when the uplink is one.
	// +optional
	Bond string `json:"bond,omitempty"`
	// The bridge carries the node's own addresses (it took the interface
	// of the default route, or one with addresses).
	// +optional
	CarriesNodeAddress bool `json:"carriesNodeAddress,omitempty"`
	// Why the node is in its phase (NetworkNodeReasons); empty when there
	// is nothing to say.
	// +optional
	// +kubebuilder:validation:Enum=OutsideSelector;NoAddress;Removing;Adopted;WaitsForTakeOver;Unreported;NoNmstate;NotReady;WaitsForCilium;RestartsCilium;CiliumNotReady;WaitsForBridge;WaitsForTurn;NodesBusy;StoppedByFailure;Applying;ApplyFailed;Lost;Timeout;Unplannable;KeepsCurrent;NameTaken;Stuck;VIPRefused;MovesVIP;VIPNotMoved
	Reason string `json:"reason,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
}

// NetworkConfirmation is a change made with a confirm timeout.
type NetworkConfirmation struct {
	// The generation the change made.
	Generation int64 `json:"generation"`
	// Waiting (confirm before deadline), Confirmed, Reverting (the spec was
	// put back as last confirmed, and the nodes are being taken back: the
	// message says which are not there yet) or Reverted (the nodes have
	// the last confirmed configuration again).
	// +kubebuilder:validation:Enum=Waiting;Confirmed;Reverting;Reverted
	State string `json:"state"`
	// When the operator undoes the change, unless it is confirmed. Set once
	// every node has the change (but those that are away), a confirm timeout
	// ahead; or, with stoppedAt, while its rollout stands still: then it is
	// also undone only if the rollout does not go on. Not set while the
	// change goes to the nodes.
	// +optional
	Deadline *metav1.Time `json:"deadline,omitempty"`
	// When the rollout of the change stopped before every node had it: a node
	// failed, or some have it and another waits for Cilium. It stays while the
	// rollout goes on, until one more node has the change: if it stops again
	// before, the time until the deadline counts from here.
	// +optional
	StoppedAt *metav1.Time `json:"stoppedAt,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=nbr
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Message",type="string",JSONPath=".status.message",priority=1
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +kubebuilder:validation:XValidation:rule="size(self.metadata.name) <= 15",message="a bridge name has at most 15 characters, as a Linux interface"

// NetworkBridge is an OVS bridge on the nodes: its name is the bridge's. A
// bridge that is deleted is removed from the nodes one at a time, and not
// while something uses it (its condition InUse): the delete waits until
// nothing does, and cannot be taken back. Removing the object's finalizer by
// hand removes the bridge from the nodes at once, whatever uses it.
type NetworkBridge struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   NetworkBridgeSpec   `json:"spec,omitempty"`
	Status NetworkBridgeStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// NetworkBridgeList contains a list of NetworkBridge
type NetworkBridgeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NetworkBridge `json:"items"`
}

// --------------------------------------------------------------- network

// ClusterNetworkSpec is a network on a bridge.
// +kubebuilder:validation:XValidation:rule="self.bridge == oldSelf.bridge",message="the bridge cannot change: make a new network"
type ClusterNetworkSpec struct {
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Description string `json:"description,omitempty"`
	// The NetworkBridge the network is on. It cannot change.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=15
	Bridge string `json:"bridge"`
	// The VLAN. Absent: the untagged network of the bridge.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4094
	VLAN *int32 `json:"vlan,omitempty"`
	// MTU of the node interfaces and of the attachments. Absent: the
	// bridge's.
	// +optional
	// +kubebuilder:validation:Minimum=576
	// +kubebuilder:validation:Maximum=9216
	MTU *int32 `json:"mtu,omitempty"`
	// What the network is for: workload (a workload network, which VMs
	// and pods attach to), storage, storage-replication, migration,
	// backup, or a name of your own. Consoles look a network up by its
	// role.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:items:MaxLength=63
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Roles []string `json:"roles,omitempty"`
	// The subnet of the network, as a CIDR. It says what the network is;
	// node addresses must be inside it.
	// +optional
	// +kubebuilder:validation:MaxLength=43
	CIDR string `json:"cidr,omitempty"`
	// The gateway of the subnet, for tests and for attachments. It never
	// becomes a node's default route.
	// +optional
	// +kubebuilder:validation:MaxLength=39
	Gateway string `json:"gateway,omitempty"`
	// Give the nodes an interface with an address on the network (Ceph,
	// migrations, NFS). Absent: the nodes have no address on it.
	// +optional
	NodeAccess *NetworkNodeAccess `json:"nodeAccess,omitempty"`
	// Let VMs and pods attach to the network, through a
	// NetworkAttachmentDefinition (needs features.ovsCni). Absent: none.
	// +optional
	WorkloadAccess *NetworkWorkloadAccess `json:"workloadAccess,omitempty"`
}

// Modes of a network's nodeAccess.
const (
	NetworkNodeAccessStatic = "Static"
	NetworkNodeAccessDHCP   = "DHCP"
)

// NetworkNodeAccess is the nodes' own interface on a network: an OVS
// internal port of the bridge. It never carries a default route or DNS.
// +kubebuilder:validation:XValidation:rule="self.mode != 'DHCP' || !has(self.addresses) || size(self.addresses) == 0",message="DHCP takes no addresses"
type NetworkNodeAccess struct {
	// Static: each node has the address addresses gives it. DHCP: the
	// network's DHCP server gives it.
	// +kubebuilder:validation:Enum=Static;DHCP
	Mode string `json:"mode"`
	// One address per node, with its prefix length (192.168.7.11/24). A
	// node with no entry gets no interface, and the status says so.
	// +optional
	// +listType=map
	// +listMapKey=node
	// +kubebuilder:validation:MaxItems=256
	Addresses []NetworkNodeAddress `json:"addresses,omitempty"`
}

// NetworkNodeAddress is one node's address on a network.
type NetworkNodeAddress struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Node string `json:"node"`
	// address/prefix.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=43
	Address string `json:"address"`
}

// NetworkWorkloadAccess is the NetworkAttachmentDefinitions of a network.
type NetworkWorkloadAccess struct {
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// The namespaces that get a NetworkAttachmentDefinition named after
	// the network. Absent: default, which every namespace can use as
	// default/<network>.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	Namespaces []string `json:"namespaces,omitempty"`
}

// ClusterNetworkStatus is where the network is.
type ClusterNetworkStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Pending, Applying, Ready, Failed or RolledBack.
	// +optional
	Phase string `json:"phase,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// The name of the nodes' interface on the network (nodeAccess).
	// +optional
	InterfaceName string `json:"interfaceName,omitempty"`
	// One entry per node.
	// +optional
	// +listType=map
	// +listMapKey=name
	Nodes []NetworkNodeStatus `json:"nodes,omitempty"`
	// The NetworkAttachmentDefinitions made for the network.
	// +optional
	// +listType=atomic
	Attachments []NetworkAttachmentRef `json:"attachments,omitempty"`
	// +optional
	Confirmation *NetworkConfirmation `json:"confirmation,omitempty"`
	// Ready: the network is on its nodes as its spec says. InUse, on a
	// network that is being deleted: pods are attached through its
	// attachments, so it stays as it is, and the message lists them.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// NetworkNodeStatus is the network on one node.
type NetworkNodeStatus struct {
	Name string `json:"name"`
	// Pending, Applying, Ready, Failed, RolledBack or Skipped.
	// +optional
	Phase string `json:"phase,omitempty"`
	// The node's address on the network, as the node reports it.
	// +optional
	Address string `json:"address,omitempty"`
	// Why the node is in its phase (NetworkNodeReasons); empty when there
	// is nothing to say.
	// +optional
	// +kubebuilder:validation:Enum=OutsideSelector;NoAddress;Removing;Adopted;WaitsForTakeOver;Unreported;NoNmstate;NotReady;WaitsForCilium;RestartsCilium;CiliumNotReady;WaitsForBridge;WaitsForTurn;NodesBusy;StoppedByFailure;Applying;ApplyFailed;Lost;Timeout;Unplannable;KeepsCurrent;NameTaken;Stuck;VIPRefused;MovesVIP;VIPNotMoved
	Reason string `json:"reason,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
}

// NetworkAttachmentRef names a NetworkAttachmentDefinition.
type NetworkAttachmentRef struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=cnet
// +kubebuilder:printcolumn:name="Bridge",type="string",JSONPath=".spec.bridge"
// +kubebuilder:printcolumn:name="VLAN",type="integer",JSONPath=".spec.vlan"
// +kubebuilder:printcolumn:name="CIDR",type="string",JSONPath=".spec.cidr"
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// ClusterNetwork is a network on a NetworkBridge: a VLAN, or the untagged
// one, with the nodes' addresses on it and the attachments for VMs and pods.
// A network that is deleted keeps its attachments, and stays on its bridge,
// while a pod is attached through one of them (its condition InUse): the
// delete waits until none is, and cannot be taken back.
type ClusterNetwork struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ClusterNetworkSpec   `json:"spec,omitempty"`
	Status ClusterNetworkStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ClusterNetworkList contains a list of ClusterNetwork
type ClusterNetworkList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ClusterNetwork `json:"items"`
}

// ------------------------------------------------------------------ test

// Phases of a NetworkTest.
const (
	NetworkTestPending   = "Pending"
	NetworkTestRunning   = "Running"
	NetworkTestSucceeded = "Succeeded" // every ping of the test passed
	NetworkTestFailed    = "Failed"    // the test ran, and a ping failed
	NetworkTestError     = "Error"     // the test could not run
)

// NetworkTestSpec is one run of a connectivity test. It cannot change.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="a test cannot change: make a new one"
// +kubebuilder:validation:XValidation:rule="has(self.network) != has(self.probe)",message="network or probe, one of them"
type NetworkTestSpec struct {
	// Test a ClusterNetwork. With node addresses on it, the nodes ping
	// each other from those. Without, each node gets a temporary port on
	// the network's bridge and VLAN for the time of the test.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	Network string `json:"network,omitempty"`
	// A probe: test a VLAN that is not configured, before it is a
	// network. Each node gets a temporary interface for the time of the
	// test, and nothing stays.
	// +optional
	Probe *NetworkTestProbe `json:"probe,omitempty"`
	// The nodes that take part. Absent: every node the network or the
	// bridge is on.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	Nodes []string `json:"nodes,omitempty"`
	// More addresses every node pings: the gateway, a NAS, a switch.
	// They answer only from a node address in their subnet.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=16
	Targets []string `json:"targets,omitempty"`
	// Also check that packets of this MTU pass whole (a jumbo frame path).
	// +optional
	// +kubebuilder:validation:Minimum=576
	// +kubebuilder:validation:Maximum=9216
	MTU *int32 `json:"mtu,omitempty"`
}

// NetworkTestProbe is where the temporary interfaces of a probe go.
// +kubebuilder:validation:XValidation:rule="has(self.bridge) != has(self.interface)",message="bridge or interface, one of them"
type NetworkTestProbe struct {
	// On a NetworkBridge (a temporary internal port).
	// +optional
	// +kubebuilder:validation:MaxLength=15
	Bridge string `json:"bridge,omitempty"`
	// On a NIC or a bond that is no bridge's port, by name (a temporary
	// VLAN interface).
	// +optional
	// +kubebuilder:validation:MaxLength=15
	Interface string `json:"interface,omitempty"`
	// The VLAN. Absent: untagged (bridge only).
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4094
	VLAN *int32 `json:"vlan,omitempty"`
	// Temporary addresses, per node, in place of the link-local ones the
	// test picks. Needed to reach targets.
	// +optional
	// +listType=map
	// +listMapKey=node
	Addresses []NetworkNodeAddress `json:"addresses,omitempty"`
}

// NetworkTestStatus is the result of a test.
type NetworkTestStatus struct {
	// Pending, Running, Succeeded, Failed or Error.
	// +optional
	Phase string `json:"phase,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// +optional
	StartTime *metav1.Time `json:"startTime,omitempty"`
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`
	// The address each node tested from.
	// +optional
	// +listType=map
	// +listMapKey=name
	Nodes []NetworkTestNode `json:"nodes,omitempty"`
	// One entry per ping: from a node to another node, or to a target.
	// +optional
	// +listType=atomic
	Results []NetworkTestResult `json:"results,omitempty"`
}

// NetworkTestNode is one node of a test.
type NetworkTestNode struct {
	Name string `json:"name"`
	// The interface and the address the node tested from.
	// +optional
	Interface string `json:"interface,omitempty"`
	// +optional
	Address string `json:"address,omitempty"`
	// Why the node could not take part.
	// +optional
	Message string `json:"message,omitempty"`
}

// NetworkTestResult is one ping of a test, between a pair: from a node to
// another node, or to a target. (A probe is the mode of spec.probe, which
// tests a VLAN before it is a network.)
type NetworkTestResult struct {
	// The node that pinged.
	From string `json:"from"`
	// The node, or the target address, it pinged.
	To string `json:"to"`
	// node or target.
	// +kubebuilder:validation:Enum=node;target
	Kind string `json:"kind"`
	// The address pinged.
	// +optional
	Address   string `json:"address,omitempty"`
	Reachable bool   `json:"reachable"`
	// Packets lost, in percent.
	// +optional
	LossPercent *int32 `json:"lossPercent,omitempty"`
	// The average round trip, as text (0.412 ms).
	// +optional
	RTT string `json:"rtt,omitempty"`
	// Whether packets of spec.mtu passed whole. Absent: not asked.
	// +optional
	MTUOK *bool `json:"mtuOK,omitempty"`
	// The peer's MAC address, when it answered ARP: it tells an address
	// conflict, and a peer that is on the VLAN but drops pings.
	// +optional
	MAC string `json:"mac,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=ntest
// +kubebuilder:printcolumn:name="Network",type="string",JSONPath=".spec.network"
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Message",type="string",JSONPath=".status.message"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// NetworkTest is one connectivity test between the nodes.
type NetworkTest struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   NetworkTestSpec   `json:"spec,omitempty"`
	Status NetworkTestStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// NetworkTestList contains a list of NetworkTest
type NetworkTestList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NetworkTest `json:"items"`
}

// ------------------------------------------------- NodeConfig inventory

// NodeNetworkStatus is a node's network as nmstate reports it, in
// NodeConfig.status.network: what the consoles draw and choose from.
type NodeNetworkStatus struct {
	// The NICs, bonds, VLAN interfaces, OVS bridges and their internal
	// ports. The CNI's own interfaces are left out.
	// +optional
	// +listType=atomic
	Interfaces []NodeInterface `json:"interfaces,omitempty"`
	// The interface of the default route.
	// +optional
	DefaultRouteInterface string `json:"defaultRouteInterface,omitempty"`
	// The gateway of the default route.
	// +optional
	DefaultGateway string `json:"defaultGateway,omitempty"`
	// +optional
	// +listType=atomic
	DNSServers []string `json:"dnsServers,omitempty"`
	// When the inventory was read.
	// +optional
	ObservedAt *metav1.Time `json:"observedAt,omitempty"`
}

// NodeInterface is one interface of a node.
type NodeInterface struct {
	Name string `json:"name"`
	// ethernet, bond, vlan, ovs-bridge, ovs-interface or linux-bridge.
	Type string `json:"type"`
	// up or down.
	// +optional
	State string `json:"state,omitempty"`
	// +optional
	MAC string `json:"mac,omitempty"`
	// +optional
	MTU int32 `json:"mtu,omitempty"`
	// Link speed in Mb/s; 0 when the link is down or the NIC does not say.
	// +optional
	SpeedMbps int32 `json:"speedMbps,omitempty"`
	// Addresses, as address/prefix; IPv6 link-local ones left out.
	// +optional
	// +listType=atomic
	Addresses []string `json:"addresses,omitempty"`
	// Addresses come from DHCP.
	// +optional
	DHCP bool `json:"dhcp,omitempty"`
	// The bond or the bridge the interface is a port of.
	// +optional
	Controller string `json:"controller,omitempty"`
	// The ports of a bond or of a bridge.
	// +optional
	// +listType=atomic
	Ports []string `json:"ports,omitempty"`
	// The bond mode.
	// +optional
	BondMode string `json:"bondMode,omitempty"`
	// The VLAN id: of a vlan interface, or the access tag of an OVS port.
	// +optional
	VLAN *int32 `json:"vlan,omitempty"`
	// The interface a vlan interface is on.
	// +optional
	BaseInterface string `json:"baseInterface,omitempty"`
	// The switch port at the other end, when LLDP tells.
	// +optional
	Neighbor *InterfaceNeighbor `json:"neighbor,omitempty"`
	// The NetworkBridge the interface belongs to (the bridge itself, its
	// uplink, its bond).
	// +optional
	Bridge string `json:"bridge,omitempty"`
	// The ClusterNetwork whose node interface this is.
	// +optional
	Network string `json:"network,omitempty"`
	// The node reaches the cluster through it: it carries the node's
	// InternalIP, or the default route. Changing it can cut the node off.
	// +optional
	Management bool `json:"management,omitempty"`
}

// InterfaceNeighbor is what LLDP says of the other end of a link.
type InterfaceNeighbor struct {
	// +optional
	SystemName string `json:"systemName,omitempty"`
	// +optional
	PortID string `json:"portID,omitempty"`
	// +optional
	PortDescription string `json:"portDescription,omitempty"`
	// The VLANs the switch port announces.
	// +optional
	// +listType=atomic
	VLANs []int32 `json:"vlans,omitempty"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion,
			&NetworkBridge{}, &NetworkBridgeList{},
			&ClusterNetwork{}, &ClusterNetworkList{},
			&NetworkTest{}, &NetworkTestList{},
		)
		return nil
	})
}
