package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/resource"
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

// The forms of a join.
const (
	NodeJoinCommand = "command"
	NodeJoinProfile = "profile"
	NodeJoinMachine = "machine"
)

// The keys of the Secret of status.secretRef.
const (
	NodeJoinCodeKey       = "code"          // the code for join_cluster.sh
	NodeJoinVolumeFileKey = "node.json"     // form profile: the file of the join volume
	NodeJoinVolumeKey     = "k4allnode.iso" // form profile: the volume itself, as an image with that file
)

// NodeJoinRequestSpec opens the cluster for one new node. It cannot change.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="a join request cannot change: make a new one"
// +kubebuilder:validation:XValidation:rule="duration(self.ttl) >= duration('5m')",message="ttl: at least 5m"
// +kubebuilder:validation:XValidation:rule="duration(self.ttl) <= duration('24h')",message="ttl: at most 24h"
// +kubebuilder:validation:XValidation:rule="(self.form == 'profile') == has(self.profile)",message="profile: with the form profile, and only with it"
// +kubebuilder:validation:XValidation:rule="(self.form == 'machine') == has(self.machine)",message="machine: with the form machine, and only with it"
// +kubebuilder:validation:XValidation:rule="self.form != 'machine' || self.role == 'worker'",message="role: a machine that waits in Cloister becomes a worker"
// +kubebuilder:validation:XValidation:rule="self.form != 'machine' || duration(self.ttl) >= duration('2h')",message="ttl: at least 2h for a machine: its last hour and a half is kept for the installation"
// +kubebuilder:validation:XValidation:rule="self.role != 'control' || duration(self.ttl) <= duration('2h')",message="ttl: at most 2h for a control plane"
type NodeJoinRequestSpec struct {
	// What the new node is: worker or control (a control plane).
	// +kubebuilder:validation:Enum=worker;control
	Role string `json:"role"`
	// How long the join is open, from the moment the code is there: hours
	// and minutes, such as 45m or 1h30m. 5m to 24h for a worker, at most 2h
	// for a control plane. With the form machine it runs from the moment the
	// request is made and is at least 2h: the machine has to begin an hour
	// and a half before the end.
	// +optional
	// +kubebuilder:default="30m"
	// +kubebuilder:validation:MinLength=2
	// +kubebuilder:validation:MaxLength=8
	// +kubebuilder:validation:Pattern=`^([0-9]{1,2}h)?([0-9]{1,4}m)?$`
	TTL string `json:"ttl,omitempty"`
	// How the new node gets the join. command: a code, which an admin gives
	// to join_cluster.sh on the new node. profile: a join volume, with which
	// the ISO of k4all installs the new node and joins it, and asks nothing.
	// machine: a machine that waits in Cloister is installed and joined.
	// +optional
	// +kubebuilder:default=command
	// +kubebuilder:validation:Enum=command;profile;machine
	Form string `json:"form,omitempty"`
	// What the installer needs to know. Only with the form profile.
	// +optional
	Profile *NodeProfile `json:"profile,omitempty"`
	// The machine, and what the installer needs to know. Only with the form
	// machine.
	// +optional
	Machine *NodeJoinHost `json:"machine,omitempty"`
}

// NodeJoinHost is a machine that waits in Cloister, a Host in the namespace
// cloister-system, and the answers of the installer for it. host, start and
// disk are copies of what the Host says: when one of them is not true any
// more, nothing is erased and the request fails.
type NodeJoinHost struct {
	// The name of the Host.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`
	Host string `json:"host"`
	// The Host's status.start, as the person who asks saw it. A machine that
	// started again since is another case: somebody has to look at it again.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	Start string `json:"start"`
	// The disk that is ERASED and gets the system.
	Disk NodeJoinDisk `json:"disk"`
	// The name of the node. Without it k4all makes one, such as
	// kube-worker-1a2b3.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`
	Name string `json:"name,omitempty"`
	// The network. Without it, or without an address, DHCP. An address
	// without an interface is for the card through which the machine reached
	// Cloister.
	// +optional
	Network *NodeProfileNetwork `json:"network,omitempty"`
	// How an admin logs in to the node, as the user core.
	User NodeProfileUser `json:"user"`
	// Accept a machine that started over the network, or through its baseboard
	// controller (the Host's status.startedFrom). Nobody can tell whether
	// somebody on the way changed what such a machine runs, and it gets the
	// join data of the cluster. Only for a network that you trust.
	// +optional
	AllowNetworkStart bool `json:"allowNetworkStart,omitempty"`
}

// NodeJoinDisk is one disk of the Host's status.inventory.disks. All three
// must fit, so that no other disk is taken for it.
type NodeJoinDisk struct {
	// Its byID, or one of its aliases. When another disk of the machine has
	// the same serial and size, only a name under /dev/disk/by-path counts.
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^/dev/disk/by-(id|path)/[A-Za-z0-9][A-Za-z0-9+=@_.:-]*$`
	Path string `json:"path"`
	// Its serial. Left out only when the inventory has none.
	// +optional
	// +kubebuilder:validation:MaxLength=128
	Serial string `json:"serial,omitempty"`
	// Its size, as the inventory writes it.
	Size resource.Quantity `json:"size"`
}

// NodeProfile is the answers of the installer for one new node.
type NodeProfile struct {
	// The name of the node. Without it k4all makes one, such as
	// kube-worker-1a2b3.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`
	Name string `json:"name,omitempty"`
	// The disk that is ERASED and gets the system: /dev/sda, or better a
	// name that does not change, below /dev/disk/by-id/. When the machine
	// does not have it, the installer stops and writes nothing.
	// +kubebuilder:validation:MaxLength=255
	// +kubebuilder:validation:Pattern=`^/dev/[A-Za-z0-9][A-Za-z0-9/_.:+=@-]*$`
	Disk string `json:"disk"`
	// The network. Without it, or without an address, DHCP.
	// +optional
	Network *NodeProfileNetwork `json:"network,omitempty"`
	// How an admin logs in to the node, as the user core.
	User NodeProfileUser `json:"user"`
}

// NodeProfileNetwork is one network card. An address needs a gateway and a
// DNS server.
type NodeProfileNetwork struct {
	// The card, by its name or its MAC address. Without it, the first one
	// with a link.
	// +optional
	// +kubebuilder:validation:MaxLength=17
	// +kubebuilder:validation:Pattern=`^([A-Za-z0-9][A-Za-z0-9_.-]{0,14}|[0-9A-Fa-f]{2}(:[0-9A-Fa-f]{2}){5})$`
	Interface string `json:"interface,omitempty"`
	// IPv4 with its prefix, such as 192.0.2.20/24.
	// +optional
	// +kubebuilder:validation:MaxLength=18
	Address string `json:"address,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=15
	Gateway string `json:"gateway,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxItems=3
	// +kubebuilder:validation:items:MaxLength=15
	DNS []string `json:"dns,omitempty"`
}

// NodeProfileUser is the login of the user core: at least one of the two.
// +kubebuilder:validation:XValidation:rule="size(self.sshKeys) > 0 || size(self.passwordHash) > 0",message="user: an SSH key or a password hash, or nobody can log in"
type NodeProfileUser struct {
	// Public SSH keys, one line each.
	// +optional
	// +kubebuilder:validation:MaxItems=10
	// +kubebuilder:validation:items:MaxLength=2048
	// +kubebuilder:validation:items:Pattern=`^(ssh|ecdsa|sk-ssh|sk-ecdsa)-[A-Za-z0-9@.-]+ [A-Za-z0-9+/]+={0,3}( [A-Za-z0-9@._+:/ -]*)?$`
	SSHKeys []string `json:"sshKeys,omitempty"`
	// The hash of a password, as `mkpasswd` or `openssl passwd -6` writes
	// it, never the password. Who can read the request can read it: an SSH
	// key is better.
	// +optional
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^\$(y|6|5|2[aby])\$[A-Za-z0-9./$=,]{20,200}$`
	PasswordHash string `json:"passwordHash,omitempty"`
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
	// The Secret that has the code, under the key code, and with the form
	// profile the join volume, under k4allnode.iso and as the file
	// node.json. Only while the phase is Ready: the Secret is deleted when
	// the join closes. With the form machine there is none to read.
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
	// The machine of the form machine, as Cloister tells it.
	// +optional
	Machine *NodeJoinHostStatus `json:"machine,omitempty"`
	// When the join was closed: Joined, Expired or Failed.
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`
}

// NodeJoinHostStatus is how far the machine is.
type NodeJoinHostStatus struct {
	// The NodeApproval in the namespace cloister-system.
	Approval string `json:"approval"`
	// The release of k4all that is installed: the one of the nodes.
	Release string `json:"release"`
	// The machine's serial number, maker and model, as its Host had them when
	// the join opened. They stay when the Host is gone.
	// +optional
	SerialNumber string `json:"serialNumber,omitempty"`
	// +optional
	Manufacturer string `json:"manufacturer,omitempty"`
	// +optional
	Product string `json:"product,omitempty"`
	// The machine must have begun before this time (fetchedAt). What is left
	// until expiresAt is kept for the installation.
	// +optional
	BeginBefore *metav1.Time `json:"beginBefore,omitempty"`
	// The approval's phase: Refused (nothing was given to the machine),
	// Accepted, Installing (the machine has the join data), Installed (the
	// disk is written) or Failed. Empty until Cloister has looked at it.
	// +optional
	Phase string `json:"phase,omitempty"`
	// What Cloister or the installer says.
	// +optional
	Message string `json:"message,omitempty"`
	// 0 to 100.
	// +optional
	Progress int32 `json:"progress,omitempty"`
	// When the machine got the join data. Until then nothing was erased.
	// +optional
	FetchedAt *metav1.Time `json:"fetchedAt,omitempty"`
	// When the operator saw that the disk is written.
	// +optional
	InstalledAt *metav1.Time `json:"installedAt,omitempty"`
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
