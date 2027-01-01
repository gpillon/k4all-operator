package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// Roles a new node can join with.
const (
	NodeJoinWorker  = "worker"
	NodeJoinControl = "control"
)

// Phases of a NodeJoinRequest. Joined, Expired and Failed are final: the
// join is closed, and its token and its code are deleted.
const (
	NodeJoinPending = "Pending" // the code is not there yet; the message says what it waits for
	NodeJoinReady   = "Ready"   // the code is in the Secret of status.secretRef, and the join is open
	NodeJoinJoined  = "Joined"  // a node used the code: status.nodeName
	NodeJoinExpired = "Expired" // the time was over before a node used the code
	NodeJoinFailed  = "Failed"  // the message says why, and what to do
)

// NodeJoinCodeKey is the key of the code in the Secret of status.secretRef.
const NodeJoinCodeKey = "code"

// NodeJoinRequestSpec opens the cluster for one new node. It cannot change.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="a join request cannot change: make a new one"
// +kubebuilder:validation:XValidation:rule="duration(self.ttl) >= duration('5m')",message="ttl: at least 5m"
// +kubebuilder:validation:XValidation:rule="duration(self.ttl) <= duration('24h')",message="ttl: at most 24h"
// +kubebuilder:validation:XValidation:rule="self.role != 'control' || duration(self.ttl) <= duration('2h')",message="ttl: at most 2h for a control plane"
type NodeJoinRequestSpec struct {
	// What the new node is: worker or control (a control plane).
	// +kubebuilder:validation:Enum=worker;control
	Role string `json:"role"`
	// How long the join is open, from the moment the code is there: hours
	// and minutes, such as 45m or 1h30m. 5m to 24h for a worker, at most 2h
	// for a control plane.
	// +optional
	// +kubebuilder:default="30m"
	// +kubebuilder:validation:MinLength=2
	// +kubebuilder:validation:MaxLength=8
	// +kubebuilder:validation:Pattern=`^([0-9]{1,2}h)?([0-9]{1,4}m)?$`
	TTL string `json:"ttl,omitempty"`
	// How the new node gets the join. command: a code, which an admin gives
	// to join_cluster.sh on the new node.
	// +optional
	// +kubebuilder:default=command
	// +kubebuilder:validation:Enum=command
	Form string `json:"form,omitempty"`
}

// NodeJoinRequestStatus is where the join stands. It has nothing secret.
type NodeJoinRequestStatus struct {
	// Pending, Ready, Joined, Expired or Failed.
	// +optional
	Phase string `json:"phase,omitempty"`
	// What the request waits for, or why it failed and what to do.
	// +optional
	Message string `json:"message,omitempty"`
	// When the join closes by itself. Set with the phase Ready.
	// +optional
	ExpiresAt *metav1.Time `json:"expiresAt,omitempty"`
	// The public half of the bootstrap token.
	// +optional
	TokenID string `json:"tokenID,omitempty"`
	// The Secret that has the code, under the key code. Only while the
	// phase is Ready: the Secret is deleted when the join closes.
	// +optional
	SecretRef *NodeJoinSecretReference `json:"secretRef,omitempty"`
	// The Node that joined.
	// +optional
	NodeName string `json:"nodeName,omitempty"`
	// More Nodes that used the same code. The code is for one node: a name
	// here that you do not know is a machine that should not be in the
	// cluster.
	// +optional
	// +listType=set
	OtherNodeNames []string `json:"otherNodeNames,omitempty"`
	// The Node that joined has been Ready; a control plane also has its
	// etcd and its API server.
	// +optional
	NodeReady bool `json:"nodeReady,omitempty"`
	// When the join was closed: Joined, Expired or Failed.
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`
}

// NodeJoinSecretReference names a Secret.
type NodeJoinSecretReference struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Role",type="string",JSONPath=".spec.role"
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Node",type="string",JSONPath=".status.nodeName"
// +kubebuilder:printcolumn:name="Expires",type="string",JSONPath=".status.expiresAt"
// +kubebuilder:printcolumn:name="Message",type="string",JSONPath=".status.message",priority=1
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// NodeJoinRequest opens the cluster for one new node, for a limited time.
// The operator makes a bootstrap token, and a Secret with the code that
// join_cluster.sh takes on the new node. It deletes both when a node has
// joined, when the time is over, and when the request is deleted.
type NodeJoinRequest struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +kubebuilder:validation:Required
	Spec   NodeJoinRequestSpec   `json:"spec"`
	Status NodeJoinRequestStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// NodeJoinRequestList is a list of NodeJoinRequests.
type NodeJoinRequestList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NodeJoinRequest `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &NodeJoinRequest{}, &NodeJoinRequestList{})
		return nil
	})
}
