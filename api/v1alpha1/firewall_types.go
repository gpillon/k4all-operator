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

// The node firewall API: openings only. A FirewallRule opens ports on the
// nodes' firewall (firewalld); nothing here closes a port or changes a
// zone. All the rules of a node become one firewalld policy named k4all,
// which the operator owns whole. Whether firewalld runs at all is the
// install-time spec.networking.firewalld of the ClusterConfig.
//
// An owner marks its rules with the label app.kubernetes.io/managed-by
// (cairn, hangar, ...): a console edits only its own. Rules made by hand
// carry no such label.

// Phases of a FirewallRule, cluster-wide and per node.
const (
	FirewallPhasePending  = "Pending"
	FirewallPhaseApplying = "Applying"
	FirewallPhaseReady    = "Ready"
	FirewallPhaseFailed   = "Failed"
	// A node outside the nodeSelector.
	FirewallPhaseSkipped = "Skipped"
	// A node where firewalld does not run: every port is open there.
	FirewallPhaseNotEnforced = "NotEnforced"
)

// Reasons of a node's entry in the status of a FirewallRule
// (status.nodes[].reason): why the node is in its phase. Empty when there is
// nothing to say (Ready). The message stays the text for people.
const (
	// The node is outside the rule's nodeSelector (Skipped).
	FirewallReasonOutsideSelector = "OutsideSelector"
	// The node is not ready (Pending): its firewall is read and changed
	// once it is back.
	FirewallReasonNotReady = "NotReady"
	// The node's firewall has not been read yet (Pending).
	FirewallReasonUnread = "Unread"
	// The node's firewall could not be read (Failed).
	FirewallReasonReadFailed = "ReadFailed"
	// firewalld does not run on the node: every port is open (NotEnforced).
	FirewallReasonNotEnforced = "NotEnforced"
	// The node's policy is being changed now (Applying).
	FirewallReasonApplying = "Applying"
	// Open in the running firewall, not yet in its permanent
	// configuration (Applying).
	FirewallReasonNotPermanent = "NotPermanent"
	// Another node's policy is changed first: one node at a time (Pending).
	FirewallReasonWaitsForTurn = "WaitsForTurn"
	// With the change the node no longer reached the API server: the change
	// was taken back (Failed).
	FirewallReasonCheckFailed = "CheckFailed"
	// The node did not reach the API server before the change, or could
	// not tell: nothing changed (Failed).
	FirewallReasonUnchecked = "Unchecked"
	// The running firewall has changes its permanent configuration lacks,
	// which the one reload k4all needs would drop: nothing changed (Failed).
	FirewallReasonUnsaved = "Unsaved"
	// Another change of the node's firewall ran meanwhile, that of a pod
	// k4all had let go of: this one did not start, or its result is not
	// what it should be (Failed). It is tried again.
	FirewallReasonBusy = "Busy"
	// firewalld refused the change, which was taken back (Failed).
	FirewallReasonRefused = "Refused"
)

// FirewallNodeReasons are the reasons a node's entry can have, each once.
var FirewallNodeReasons = []string{
	FirewallReasonOutsideSelector, FirewallReasonNotReady, FirewallReasonUnread, FirewallReasonReadFailed,
	FirewallReasonNotEnforced, FirewallReasonApplying, FirewallReasonNotPermanent, FirewallReasonWaitsForTurn,
	FirewallReasonCheckFailed, FirewallReasonUnchecked, FirewallReasonUnsaved, FirewallReasonBusy,
	FirewallReasonRefused,
}

// FirewallPolicyName is the firewalld policy the operator makes of the
// rules on each node.
const FirewallPolicyName = "k4all"

// FirewallRuleSpec opens ports on the nodes.
type FirewallRuleSpec struct {
	// What the opening is for, in a few words.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	Description string `json:"description,omitempty"`
	// The nodes that get the opening: a label selector over the Node
	// objects. matchLabels picks nodes by label; chosen nodes are a
	// matchExpressions entry {key: kubernetes.io/hostname, operator: In,
	// values: [their hostname labels]}. Absent or empty: every node. A
	// selector that is not valid fails the rule, which then opens nothing.
	// +optional
	NodeSelector *metav1.LabelSelector `json:"nodeSelector,omitempty"`
	// The ports that open.
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	Ports []FirewallPort `json:"ports"`
	// Where connections may come from, as CIDRs (192.168.7.0/24). Absent,
	// and no network: from anywhere.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=43
	Sources []string `json:"sources,omitempty"`
	// A ClusterNetwork: its cidr is added to sources.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	Network string `json:"network,omitempty"`
}

// FirewallPort is a port, or a range of ports, of one protocol.
// +kubebuilder:validation:XValidation:rule="!has(self.endPort) || self.endPort >= self.port",message="endPort is not below port"
type FirewallPort struct {
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
	// The last port of a range that starts at port.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	EndPort *int32 `json:"endPort,omitempty"`
	// +optional
	// +kubebuilder:default=TCP
	// +kubebuilder:validation:Enum=TCP;UDP;SCTP
	Protocol string `json:"protocol,omitempty"`
}

// FirewallRuleStatus is where the opening is.
type FirewallRuleStatus struct {
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Pending, Applying, Ready or Failed.
	// +optional
	Phase string `json:"phase,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// One entry per node.
	// +optional
	// +listType=map
	// +listMapKey=name
	Nodes []FirewallNodeStatus `json:"nodes,omitempty"`
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// FirewallNodeStatus is the opening on one node.
type FirewallNodeStatus struct {
	Name string `json:"name"`
	// Pending, Applying, Ready, Failed, Skipped or NotEnforced.
	// +optional
	Phase string `json:"phase,omitempty"`
	// Why the node is in its phase (FirewallNodeReasons); empty when there
	// is nothing to say.
	// +optional
	// +kubebuilder:validation:Enum=OutsideSelector;NotReady;Unread;ReadFailed;NotEnforced;Applying;NotPermanent;WaitsForTurn;CheckFailed;Unchecked;Unsaved;Busy;Refused
	Reason string `json:"reason,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=fwr
// +kubebuilder:printcolumn:name="Network",type="string",JSONPath=".spec.network"
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Message",type="string",JSONPath=".status.message",priority=1
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// FirewallRule opens ports on the nodes' firewall.
type FirewallRule struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   FirewallRuleSpec   `json:"spec,omitempty"`
	Status FirewallRuleStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// FirewallRuleList contains a list of FirewallRule
type FirewallRuleList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []FirewallRule `json:"items"`
}

// ------------------------------------------------- NodeConfig firewall

// NodeFirewallStatus is a node's firewall as last read, in
// NodeConfig.status.firewall.
type NodeFirewallStatus struct {
	// firewalld is active on the node. False: every port is open.
	Running bool `json:"running"`
	// +optional
	DefaultZone string `json:"defaultZone,omitempty"`
	// The hash of the k4all policy the node has; empty when it has none.
	// +optional
	AppliedHash string `json:"appliedHash,omitempty"`
	// When the firewall was read.
	// +optional
	ObservedAt *metav1.Time `json:"observedAt,omitempty"`
	// The active zones.
	// +optional
	// +listType=map
	// +listMapKey=name
	Zones []FirewallZoneStatus `json:"zones,omitempty"`
	// What the k4all policy opens, as text: 6789-6790/tcp from
	// 192.168.7.0/24.
	// +optional
	// +listType=atomic
	K4allPorts []string `json:"k4allPorts,omitempty"`
}

// FirewallZoneStatus is an active zone of a node's firewall.
type FirewallZoneStatus struct {
	Name string `json:"name"`
	// +optional
	// +listType=atomic
	Interfaces []string `json:"interfaces,omitempty"`
	// +optional
	// +listType=atomic
	Services []string `json:"services,omitempty"`
	// Open ports, as port/protocol.
	// +optional
	// +listType=atomic
	Ports []string `json:"ports,omitempty"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &FirewallRule{}, &FirewallRuleList{})
		return nil
	})
}
