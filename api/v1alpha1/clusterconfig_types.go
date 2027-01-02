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
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

// ClusterConfigSpec defines the desired state of the k4all cluster
// +kubebuilder:validation:XValidation:rule="!has(self.storage) || !has(self.storage.defaultClass) || size(self.storage.defaultClass) == 0 || self.storage.defaultClass in ['topolvm-provisioner', 'ceph-rbd'] || (has(self.features.nfs) && has(self.features.nfs.classes) && self.features.nfs.classes.exists(c, c.name == self.storage.defaultClass))",message="storage.defaultClass is topolvm-provisioner, ceph-rbd or the name of a features.nfs.classes entry"
type ClusterConfigSpec struct {
	// Networking configuration
	Networking NetworkingConfig `json:"networking"`
	// Features to enable
	Features FeaturesConfig `json:"features"`
	// Control plane / HA configuration
	Cluster ControlPlaneConfig `json:"cluster"`
	// Ingress controller configuration
	// +optional
	Ingress IngressConfig `json:"ingress,omitempty"`
	// The HTTP proxy that is the way to the internet. Each node has its own
	// from its file; here it is for what runs in the cluster: the operator's
	// downloads, those of its Jobs, and CDI's imports of disk images
	// (importProxy of the CDI resource, unless somebody else wrote it). A
	// change needs no restart. The operator never asks a proxy for the API
	// server.
	// +optional
	Proxy *ProxyConfig `json:"proxy,omitempty"`
	// Per-component value overrides (component name -> Helm values or custom config).
	// These override values from ReleaseManifest for the named component.
	// +optional
	ComponentOverrides map[string]ComponentOverride `json:"componentOverrides,omitempty"`
	// Node settings k4all owns, the same on every node: kubelet settings,
	// hugepages, IOMMU. The operator rolls a change out one node at a time.
	// Absent, or a field of it absent: k4all does not own that setting and
	// leaves what kubeadm or the admin set. Clearing a field undoes what
	// k4all had written for it, and only that: a kubelet field gets back the
	// value kube-system/kubelet-config had before k4all first wrote it (or
	// goes, if it had none), and the kernel arguments k4all added are removed.
	// +optional
	Nodes *NodesConfig `json:"nodes,omitempty"`
	// How the operator's drains (ClusterUpgrade, node-settings rollout) treat
	// what the readiness check finds. Absent: the catalog defaults.
	// +optional
	Upgrades *UpgradesConfig `json:"upgrades,omitempty"`
	// The cluster's storage settings: its default StorageClass. Absent:
	// TopoLVM's topolvm-provisioner stays the default.
	// +optional
	Storage *StorageConfig `json:"storage,omitempty"` // a pointer: a Go client must not add storage: {}
}

// NodesConfig is the node settings k4all owns. Every field is optional and
// absent means "not owned by k4all": k4all writes nothing for it.
type NodesConfig struct {
	// Kubelet settings, written to kube-system/kubelet-config (the
	// KubeletConfiguration kubeadm gives every node, joining nodes too).
	// Fields left out keep the value kubeadm or the admin set there.
	// +optional
	Kubelet *KubeletSettings `json:"kubelet,omitempty"`
	// Hugepages to reserve on every node, as kernel arguments: page size
	// ("1Gi" or "2Mi") to the number of pages per node; 0 reserves none. A
	// change reboots the nodes. A size left out is not owned. k4all removes
	// only the kernel arguments it added, never ones set by hand.
	// +optional
	// +kubebuilder:validation:XValidation:rule="self.all(size, size == '1Gi' || size == '2Mi')",message="hugepages page sizes are 1Gi and 2Mi"
	// +kubebuilder:validation:XValidation:rule="self.all(size, self[size] >= 0)",message="hugepage counts are 0 or more"
	Hugepages map[string]int32 `json:"hugepages,omitempty"`
	// IOMMU in passthrough mode (intel_iommu=on or amd_iommu=on, iommu=pt) as
	// kernel arguments, for PCI passthrough to VMs. A change reboots the nodes.
	// true: k4all adds them. false or absent: k4all adds none and removes the
	// ones it had added; arguments set by hand are never touched.
	// +optional
	IOMMU *bool `json:"iommu,omitempty"`
	// How the operator rolls a change of these settings out.
	// +optional
	Rollout *NodeRollout `json:"rollout,omitempty"`
}

// KubeletSettings is the part of the KubeletConfiguration k4all owns. A field
// left out is not owned: k4all does not write it. Once k4all has written a
// field, clearing it puts back the value kubelet-config had before k4all first
// wrote it, or removes the field if it had none.
// +kubebuilder:validation:XValidation:rule="!has(self.cpuManagerPolicy) || self.cpuManagerPolicy != 'static' || (has(self.reservedSystemCPUs) && size(self.reservedSystemCPUs) > 0)",message="the static CPU manager needs reservedSystemCPUs"
type KubeletSettings struct {
	// Maximum number of pods per node. It must fit the pod CIDR of each node
	// (at most 250 with Cilium's /24). Changing only this restarts kubelet,
	// without a drain.
	// +optional
	// +kubebuilder:validation:Minimum=10
	// +kubebuilder:validation:Maximum=1000
	MaxPods *int32 `json:"maxPods,omitempty"`
	// Kubelet CPU manager policy. static gives Guaranteed pods with integer
	// CPU requests exclusive CPUs, and needs reservedSystemCPUs. A change
	// drains each node and resets its CPU manager state.
	// +optional
	// +kubebuilder:validation:Enum=none;static
	CPUManagerPolicy string `json:"cpuManagerPolicy,omitempty"`
	// CPUs kept for the system and kubelet, as a cpuset ("0-1", "0,2"): no pod
	// gets them exclusively. Required with the static CPU manager. Every node
	// must have them. A change drains each node and resets its CPU manager
	// state.
	// +optional
	ReservedSystemCPUs string `json:"reservedSystemCPUs,omitempty"`
	// Kubelet topology manager policy: how CPU, memory and device allocations
	// are aligned on NUMA nodes.
	// +optional
	// +kubebuilder:validation:Enum=none;best-effort;restricted;single-numa-node
	TopologyManagerPolicy string `json:"topologyManagerPolicy,omitempty"`
	// Kubelet topology manager scope: align each container, or the whole pod.
	// +optional
	// +kubebuilder:validation:Enum=container;pod
	TopologyManagerScope string `json:"topologyManagerScope,omitempty"`
}

// NodeRollout controls the rollout of node settings.
type NodeRollout struct {
	// Stop the rollout before the next node; the node in progress finishes.
	// false or absent: the rollout goes on, one node at a time.
	// +optional
	Paused bool `json:"paused,omitempty"`
	// Answers to the remediations the rollout's drains wait for. An approval
	// for another settingsHash than status.nodes.settingsHash is ignored.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=256
	Approvals []NodeRolloutApproval `json:"approvals,omitempty"`
}

// NodeRolloutApproval is a person's answer to one remediation of one object,
// for one change of the node settings: apply it, or accept going on without
// it. As a ClusterUpgrade's approval, bound to a settings hash, not a release.
type NodeRolloutApproval struct {
	// The remediation's id in the catalog, e.g. pdb-scale-up.
	Remediation string `json:"remediation"`
	// The object the remediation changes.
	Target ObjectRef `json:"target"`
	// Only for this node's drain. Empty: every node of the rollout.
	// +optional
	Node string `json:"node,omitempty"`
	// Apply runs the remediation. Accept goes on without it: the disruption
	// happens; for a finding that blocks, the node is cordoned and drained
	// anyway. Left out: Apply.
	//
	// An Accept counts for the whole finding: one of its remediations in mode
	// auto does not run either. An Apply of any remediation of the finding wins
	// over an Accept, unless its mode is off or it has failed. A change that is
	// made already stays while the node waits and is updated; rollout.paused
	// puts it back before the node is cordoned.
	//
	// acknowledge changes nothing. On a finding that blocks it counts with
	// Accept only; on one that disrupts every decision means Accept. A pod that
	// declares no controller is then deleted by the drain, and nothing makes it
	// again. The same goes for a VirtualMachineInstance that no VirtualMachine
	// and no other controller makes again. One that is made later under the same
	// name needs an Accept of its own: uid tells the two apart. Without uid, k4all
	// tells it by the last write of the tool that set the approvals, so take an
	// entry out once its object is gone.
	// +optional
	Decision ApprovalDecision `json:"decision,omitempty"`
	// The uid of the object that the Accept is for, as the finding shows it. The
	// approval then counts for that object only, and never for another one of the
	// same name. Read for a finding that has a uid; left out: see decision.
	// +optional
	UID types.UID `json:"uid,omitempty"`
	// The status.nodes.settingsHash it was given for. An approval for another
	// hash is ignored: approvals never carry over to the next change of
	// spec.nodes.
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{16}$`
	SettingsHash string `json:"settingsHash"`
}

// EffectiveDecision is the approval's decision, Apply when it is left out.
func (a NodeRolloutApproval) EffectiveDecision() ApprovalDecision {
	return a.Decision.OrDefault()
}

// UpgradesConfig is how the operator's drains (upgrades, node settings) treat
// what they find.
type UpgradesConfig struct {
	// Mode of each remediation of the catalog, by id. Left out: the catalog
	// default. An id the catalog does not know, or auto on a remediation the
	// catalog does not allow in auto, is ignored (read as the default) and
	// named in the UnknownRemediation condition. In YAML, quote "off":
	// unquoted, it reads as false.
	// +optional
	Remediations map[string]RemediationMode `json:"remediations,omitempty"`
}

// RemediationMode is how the drains use one remediation of the catalog.
// auto: apply without asking (only remediations the catalog marks
// autoAllowed); ask: apply once a person approves it for the object; off:
// report only.
// +kubebuilder:validation:Enum=auto;ask;off
type RemediationMode string

const (
	RemediationModeAuto RemediationMode = "auto"
	RemediationModeAsk  RemediationMode = "ask"
	RemediationModeOff  RemediationMode = "off"
)

// IngressConfig defines the desired ingress controller settings.
type IngressConfig struct {
	// Deprecated since k4all v2.6.0: use ingress.traefik. From v2.6.0 the
	// operator moves these settings to ingress.traefik and removes this key.
	// +optional
	Nginx *NginxIngressConfig `json:"nginx,omitempty"`
	// +optional
	Cilium CiliumIngressConfig `json:"cilium,omitempty"`
	// Traefik replaces NGINX from k4all v2.6.0. When absent, Traefik takes the
	// nginx settings, so clusters installed earlier keep their IP and default.
	// +optional
	Traefik *TraefikIngressConfig `json:"traefik,omitempty"`
	// The ingress domain: k4all and its consoles name their routes
	// <name>.<domain>, and the dashboard is dashboard.<domain>. Type the
	// domain of a wildcard DNS record that points at the ingress IP
	// (status.ingress.ip): apps.example.com for *.apps.example.com. The
	// record is yours: k4all neither makes it nor checks it. Empty or left
	// out, the domain is <ingress IP>.nip.io. While k4all finds no ingress
	// IP, status.ingress is absent with a domain too, and nothing is
	// published under it. Routes that you made under another domain stay as
	// they are.
	// +optional
	// +kubebuilder:validation:MaxLength=189
	// +kubebuilder:validation:XValidation:rule="self == '' || (self.matches('^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?([.][a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)*$') && !self.matches('^[0-9.]+$'))",message="type the domain alone, in small letters, e.g. apps.example.com for the DNS record *.apps.example.com: no *. in front, no IP address, no https://, no port"
	Domain string `json:"domain,omitempty"` // 189: a name of 63 characters and its dot still fit in front (253)
}

// NginxIngressConfig configures the NGINX ingress controller (k4all before v2.6.0).
type NginxIngressConfig struct {
	// Dedicated LoadBalancer IP; leave empty to use the node IP directly
	// +optional
	DedicatedIP string `json:"dedicatedIP,omitempty"`
	// Whether NGINX should be the default IngressClass. Left out, it is.
	// +optional
	// +kubebuilder:default=true
	IsDefault bool `json:"isDefault"` // no omitempty: a Go client must send false, or the default turns it true
}

// TraefikIngressConfig configures the Traefik ingress controller.
type TraefikIngressConfig struct {
	// Dedicated LoadBalancer IP; leave empty to use the node IP directly
	// +optional
	DedicatedIP string `json:"dedicatedIP,omitempty"`
	// Whether Traefik should be the default IngressClass. Left out, it is.
	// +optional
	// +kubebuilder:default=true
	IsDefault bool `json:"isDefault"` // no omitempty: a Go client must send false, or the default turns it true
}

// CiliumIngressConfig configures the Cilium ingress.
type CiliumIngressConfig struct {
	// Dedicated LoadBalancer IP for Cilium ingress
	// +optional
	DedicatedIP string `json:"dedicatedIP,omitempty"`
}

// ProxyConfig holds cluster-wide HTTP(S) proxy settings.
type ProxyConfig struct {
	// The proxy for http:// addresses, like http://proxy.example.com:3128. A
	// user and password in it are no secret: who can read this resource, the
	// Jobs of k4all-operator-system or the CDI resource reads them. With
	// Virtualization on it is every account of the cluster, that of any pod
	// too: CDI imports disk images through this proxy, and shows it in the
	// CDIConfig, which all may read. Give the proxy a user for this alone.
	// +optional
	HTTPProxy string `json:"httpProxy,omitempty"`
	// The proxy for https:// addresses, most often the same one, with http://
	// too: nearly every download is https. Empty: these go without a proxy. Who
	// can read a user and password in it: see httpProxy.
	// +optional
	HTTPSProxy string `json:"httpsProxy,omitempty"`
	// What goes without the proxy: names, domains such as .example.com, and
	// networks, separated by commas. In the cluster the operator adds what is
	// missing of localhost, .svc, .cluster.local, the networks of the Services,
	// the pods and the nodes (the /24 of each node's address), and the API
	// endpoint. The file of a node needs all of them written out.
	// +optional
	NoProxy string `json:"noProxy,omitempty"`
}

// ComponentOverride allows per-component value overrides in ClusterConfig
type ComponentOverride struct {
	// Inline Helm values to merge on top of ReleaseManifest values
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	Values *apiextensionsv1.JSON `json:"values,omitempty"`
	// Extra Helm arguments to append
	// +optional
	HelmArgs []string `json:"helmArgs,omitempty"`
}

type NetworkingConfig struct {
	// CNI plugin selection
	CNI CNIConfig `json:"cni"`
	// Firewalld settings
	// +optional
	Firewalld FirewalldConfig `json:"firewalld,omitempty"`
	// How LoadBalancer addresses are announced on the local network.
	// +optional
	LoadBalancer *LoadBalancerConfig `json:"loadBalancer,omitempty"` // a pointer: a Go client must not add loadBalancer: {}
}

// LoadBalancerConfig holds how MetalLB announces LoadBalancer addresses.
type LoadBalancerConfig struct {
	// Let MetalLB announce from control-plane nodes. kubeadm labels them
	// node.kubernetes.io/exclude-from-external-load-balancers, and MetalLB
	// announces nothing from a node with that label: on a cluster of control
	// planes only, no LoadBalancer address (a dedicated ingress IP included)
	// answers from the network. Left out, k4all decides from the nodes: on
	// when no node outside the control plane can run pods, off when one can.
	// A node that k4all drains, or that restarts, still counts; one that is
	// cordoned by hand, or not Ready for 15 minutes, does not.
	// The node label is not changed. MetalLB only: Cilium's L2 announcements
	// are not concerned.
	// +optional
	AnnounceFromControlPlane *bool `json:"announceFromControlPlane,omitempty"`
}

type CNIConfig struct {
	// +kubebuilder:validation:Enum=calico;cilium
	Type string `json:"type"`
	// Cilium options, used when type is cilium. The operator translates them
	// into Cilium Helm values; componentOverrides.cilium can still override any value.
	// +optional
	Cilium CiliumConfig `json:"cilium,omitempty"`
}

// CiliumConfig holds the Cilium options exposed by the k4all installer.
type CiliumConfig struct {
	// Interfaces Cilium works on. With the OVS bridge feature, or with a
	// NetworkBridge that carries a node's address, they are in addition to
	// those bridges and to what Cilium finds by itself. Without either, Cilium
	// uses only the interfaces of this list, on every node: name one of each
	// node, or a node without any of them has no network for its pods.
	// +optional
	AdditionalDevices []string `json:"additionalDevices,omitempty"`
	// Announce LoadBalancer IPs on the local network (L2 announcements).
	// +optional
	L2Announcements bool `json:"l2announcements,omitempty"`
	// Deploy Hubble Relay and the Hubble UI.
	// +optional
	Hubble bool `json:"hubble,omitempty"`
	// Enable Cilium's Gateway API implementation.
	// +optional
	GatewayAPI bool `json:"gatewayAPI,omitempty"`
}

type FirewalldConfig struct {
	Enabled bool `json:"enabled,omitempty"`
}

type FeaturesConfig struct {
	// Virtualization feature (KubeVirt + CDI + the Hangar console)
	// +optional
	Virt VirtConfig `json:"virt,omitempty"`
	// Rook/Ceph storage, with the Cairn console. Optional: absent or not
	// enabled, k4all installs no Rook.
	// +optional
	Rook *RookConfig `json:"rook,omitempty"` // a pointer: a Go client must not add rook: {} to a cluster without it
	// ArgoCD GitOps feature
	// +optional
	ArgoCD ArgoCDConfig `json:"argocd,omitempty"`
	// OVS networking with Multus + OVS-CNI
	// +optional
	OVSCNI OVSCNIConfig `json:"ovsCni,omitempty"`
	// OVS bridge creation via nmstate NNCP on every node
	// +optional
	OVSBridge OVSBridgeConfig `json:"ovsBridge,omitempty"`
	// StorageClasses on external NFS servers, with csi-driver-nfs.
	// Optional: absent or not enabled, k4all installs no NFS driver.
	// +optional
	NFS *NFSConfig `json:"nfs,omitempty"` // a pointer, as rook: a Go client must not add nfs: {}
	// Velero backups, with the Cellar console. Optional: absent or not
	// enabled, k4all installs no Velero.
	// +optional
	Velero *VeleroConfig `json:"velero,omitempty"` // a pointer, as rook: a Go client must not add velero: {}
	// Hosted Kubernetes clusters, with the Cloister console, and Cloister's
	// boot server for physical machines, each with its own switch. Optional:
	// absent or with neither enabled, k4all installs no Cloister.
	// +optional
	Cloister *CloisterConfig `json:"cloister,omitempty"` // a pointer, as rook: a Go client must not add cloister: {}
	// The Galleria application store in Headlamp. Optional: absent or not
	// enabled, Headlamp has no Galleria. It has no component of its own:
	// its hub and OLM are installed from Galleria, when asked.
	// +optional
	Galleria *GalleriaConfig `json:"galleria,omitempty"` // a pointer, as rook: a Go client must not add galleria: {}
}

type VirtConfig struct {
	Enabled bool `json:"enabled,omitempty"`
	// Emulation mode, set in the KubeVirt CR as useEmulation (the operator puts
	// back a value changed there by hand): "true", "false", or "auto". With
	// "auto" the nodes decide, from the devices.kubevirt.io/kvm that
	// virt-handler offers where /dev/kvm exists: emulation is off once a node
	// offers KVM, on once virt-handler runs and none does.
	// +kubebuilder:validation:Enum="true";"false";auto
	// +kubebuilder:default="auto"
	Emulation string `json:"emulation,omitempty"`
	// KubeVirt settings k4all owns in the KubeVirt CR. Absent: k4all owns none
	// of them; Hangar or the admin set them in the KubeVirt CR.
	// +optional
	KubeVirt *KubeVirtSettings `json:"kubevirt,omitempty"`
	// Settings of the Hangar console, which k4all installs with virt.
	// Absent: the release's defaults.
	// +optional
	Hangar *HangarSettings `json:"hangar,omitempty"`
	// The metadata service VMs reach on 169.254.169.254 (OpenStack and EC2
	// formats, workload-identity tokens). Absent: off, as enabled false.
	// +optional
	Metadata *MetadataSettings `json:"metadata,omitempty"`
}

// KubeVirtSettings is what k4all owns in the KubeVirt CR's
// developerConfiguration and spec. A field left out is not owned: k4all
// writes nothing for it, and removes only what it had written itself.
// +kubebuilder:validation:XValidation:rule="!has(self.featureGates) || !has(self.disabledFeatureGates) || !self.featureGates.exists(g, g in self.disabledFeatureGates)",message="a gate cannot be both on and off"
// +kubebuilder:validation:XValidation:rule="!has(self.featureGates) || !('HotplugVolumes' in self.featureGates && 'DeclarativeHotplugVolumes' in self.featureGates)",message="HotplugVolumes turns DeclarativeHotplugVolumes off: set one"
type KubeVirtSettings struct {
	// Feature gates k4all turns on. They are added to the gates already in the
	// KubeVirt CR (set by Hangar or the admin), which stay; a gate removed
	// from this list is removed from the CR only if k4all had added it.
	// HotplugVolumes turns DeclarativeHotplugVolumes off: list one of them.
	// MigrationStallDetection must be off while KubeVirt goes to 1.10: until
	// then the operator refuses that upgrade, and afterwards it turns the gate
	// on only once no VM runs on an older virt-launcher. VGPULiveMigration is
	// written as MDevVGPULiveMigration, its name from KubeVirt 1.10.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	FeatureGates []string `json:"featureGates,omitempty"`
	// Feature gates k4all turns off: removed from featureGates and, on
	// KubeVirt 1.8 and later, written to disabledFeatureGates. A gate cannot
	// be in both lists. KubeVirt ignores a GA gate here; the operator reports
	// it in the KubeVirtSettings condition where KubeVirt does.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MaxItems=64
	DisabledFeatureGates []string `json:"disabledFeatureGates,omitempty"`
	// StorageClass of the persistent VM state (EFI variables, TPM), as the
	// KubeVirt CR's vmStateStorageClass. Absent: not owned; the value set in
	// the KubeVirt CR applies, and without one the default StorageClass. A
	// StorageClass that does not exist is still written, and reported in the
	// KubeVirtSettings condition.
	// +optional
	VMStateStorageClass string `json:"vmStateStorageClass,omitempty"`
}

// HangarSettings configures the Hangar console k4all installs with virt.
type HangarSettings struct {
	// Install Hangar's privileged node agent (host inventory, device
	// passthrough), needed by Hangar's Hardware tab and PCI passthrough.
	// Absent: the release's default, which installs it with virt.
	// +optional
	NodeAgent *bool `json:"nodeAgent,omitempty"`
	// Install Hangar's guest bridge (the aggregated API
	// subresources.hangar.magesgate.com, one pod per node), needed by
	// Hangar's Guest and Files tabs. Absent: the release's default, which
	// installs it with virt. false uninstalls it.
	// +optional
	GuestBridge *bool `json:"guestBridge,omitempty"`
}

// Values of MetadataSettings.Scope.
const (
	// MetadataScopeLabelled serves the VMs whose template has the label
	// k4all.magesgate.com/metadata: enabled. An empty scope means this.
	MetadataScopeLabelled = "Labelled"
	// MetadataScopeAll serves every VM in the namespaces whose PodSecurity
	// level allows it.
	MetadataScopeAll = "All"
)

// MetadataSettings configures the metadata service on 169.254.169.254: one
// server in each VM's virt-launcher pod, from the VM's own spec.
type MetadataSettings struct {
	// Serve metadata to the VMs of the scope. false or absent: off.
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// Which VMs get the service: Labelled (the VM template has the label
	// k4all.magesgate.com/metadata: enabled) or All (every VM in the
	// namespaces whose PodSecurity level allows it). Empty means Labelled.
	// +optional
	// +kubebuilder:validation:Enum=Labelled;All
	Scope string `json:"scope,omitempty"`
	// The workload-identity tokens (service account tokens) served to the
	// guest. Absent: the operator's defaults.
	// +optional
	Tokens *MetadataTokens `json:"tokens,omitempty"`
	// Name of a ConfigMap in each VM's namespace with the cloud-init
	// vendor-data served to its VMs; a namespace without it serves none.
	// Absent: no vendor-data.
	// +optional
	VendorDataConfigMap string `json:"vendorDataConfigMap,omitempty"`
}

// MetadataTokens configures the service account tokens served to the guest.
type MetadataTokens struct {
	// Audiences of the tokens. Never the API server's own audience: a token
	// taken from a guest must not be able to call the API server. Absent: the
	// operator's default.
	// +optional
	// +listType=set
	Audiences []string `json:"audiences,omitempty"`
	// Lifetime of a token, in seconds; at least 600, kubelet's minimum for a
	// projected token. Absent: the operator's default.
	// +optional
	// +kubebuilder:validation:Minimum=600
	ExpirationSeconds *int64 `json:"expirationSeconds,omitempty"`
}

// Values of RookConfig.SmallCluster.
const (
	// RookSmallClusterRefuse creates nothing below 3 nodes, and the status
	// says why. An empty smallCluster means this.
	RookSmallClusterRefuse = "Refuse"
	// RookSmallClusterAllow creates the cluster below 3 nodes: one mon, pool
	// size the node count, no redundancy.
	RookSmallClusterAllow = "Allow"
)

// RookCSI configures the Ceph CSI drivers k4all installs.
type RookCSI struct {
	// Which cephcsi build the drivers run. Auto: the build for CPUs below
	// x86-64-v3 when any amd64 node needs it or cannot tell, else the
	// standard one. Standard / OlderCPUs force one. Absent means Auto.
	// +optional
	// +kubebuilder:validation:Enum=Auto;Standard;OlderCPUs
	ImageVariant string `json:"imageVariant,omitempty"`
}

// Values of RookCSI.ImageVariant.
const (
	// RookCSIImageAuto picks the build from the nodes' CPUs (the
	// RookCSIImage condition says which and why). An empty imageVariant
	// means this.
	RookCSIImageAuto = "Auto"
	// RookCSIImageStandard is upstream's standard cephcsi build, which needs
	// x86-64-v3 on amd64.
	RookCSIImageStandard = "Standard"
	// RookCSIImageOlderCPUs is the build for CPUs below x86-64-v3 (upstream's
	// -rocky9 tags), the same ceph-csi version.
	RookCSIImageOlderCPUs = "OlderCPUs"
)

// NodeX86LevelAnnotation is the x86-64 microarchitecture level a node's
// CPU supports ("v1" to "v4"), which k4all's host tool publishes on its
// Node: on x86_64 nodes only, and removed when the host cannot tell. Nodes on
// k4all releases before v2.7.2 never write it. A protocol constant shared
// with the host (k4all ADR-0006).
const NodeX86LevelAnnotation = "k4all.magesgate.com/x86-64-level"

// RookMonitoring turns on the Ceph metrics for a Prometheus Operator the
// cluster runs (k4all ships none).
type RookMonitoring struct {
	// Turn the metrics on: Rook's ServiceMonitors (the mgr's prometheus
	// module, ceph-exporter) and k4all's Ceph alert rules (PrometheusRule
	// rook-ceph/k4all-ceph-alerts). They need the Prometheus Operator's
	// ServiceMonitor and PrometheusRule APIs: without them nothing is
	// created, and the RookMonitoring condition says so. false or absent:
	// off, and k4all removes what it had created.
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// Labels of the ServiceMonitors and the PrometheusRule: what the
	// cluster's Prometheus selects them by (e.g. release:
	// kube-prometheus-stack). Absent: none.
	// +optional
	// +kubebuilder:validation:MaxProperties=8
	Labels map[string]string `json:"labels,omitempty"`
}

// RookFilesystem configures the CephFS filesystem k4all creates, a shared
// (RWX) Filesystem StorageClass next to ceph-rbd.
type RookFilesystem struct {
	// Create the CephFS filesystem rook-ceph/cephfs, its StorageClass
	// ceph-cephfs and VolumeSnapshotClass ceph-cephfs-snapshot, once, as
	// the CephCluster: from then on they are their admins'. Absent: they
	// come with a CephCluster k4all creates (k4all v2.7.2 and later), not on
	// one created before. true: created now if missing. false: never
	// created; k4all deletes none either. The CephFS CSI driver runs while
	// the filesystem is wanted or a volume of it exists.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
}

// RookConfig configures the optional Rook/Ceph storage. k4all creates the
// CephCluster, its pool and StorageClass once; from then on they belong to
// the Cairn console, and a change to storage here does not reach them.
type RookConfig struct {
	// Install Rook and create the Ceph cluster. Turning it off does not remove
	// Rook while a CephCluster exists, and k4all never wipes disks.
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// The Ceph metrics for the cluster's Prometheus. Absent: off.
	// +optional
	Monitoring *RookMonitoring `json:"monitoring,omitempty"`
	// The CephFS filesystem and its RWX StorageClass. Absent: created with a
	// CephCluster k4all creates.
	// +optional
	Filesystem *RookFilesystem `json:"filesystem,omitempty"`
	// Which disks become OSDs, read once, when k4all creates the CephCluster.
	// Absent: every blank device of every node (a device with a filesystem
	// or an LVM signature, as the OS disk and TopoLVM's, is skipped). A
	// logical volume becomes an OSD only when storage.nodes names it.
	// +optional
	Storage *RookStorage `json:"storage,omitempty"`
	// What to do below 3 nodes, or below 3 named nodes with storage.nodes:
	// Refuse (nothing is created, the status says why) or Allow (one mon
	// below 3 nodes, one replica per node, no redundancy). Empty means
	// Refuse.
	// +optional
	// +kubebuilder:validation:Enum=Refuse;Allow
	SmallCluster string `json:"smallCluster,omitempty"`
	// The Ceph CSI drivers k4all installs. Absent: the defaults (the cephcsi
	// build chosen as imageVariant Auto does).
	// +optional
	CSI *RookCSI `json:"csi,omitempty"`
}

// RookStorage selects the disks of the CephCluster k4all creates: a device
// filter on every node, or the devices of named nodes, not both.
// +kubebuilder:validation:XValidation:rule="!(has(self.deviceFilter) && has(self.nodes))",message="deviceFilter and nodes are exclusive"
type RookStorage struct {
	// Regular expression on device names ("^sdb$", "^nvme[01]n1$"), as
	// Rook's storage.deviceFilter. Absent: every blank device. Rook never
	// takes a logical volume this way: name it in nodes instead.
	// +optional
	DeviceFilter string `json:"deviceFilter,omitempty"`
	// The nodes that get OSDs and their devices, as Rook's storage.nodes.
	// Set: only these devices become OSDs (useAllNodes and useAllDevices
	// false), one OSD per device, and vm-pool counts these nodes for its
	// size, one replica per host. k4all creates the CephCluster once every
	// named node is in the cluster with no taint that keeps Rook's pods away.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	Nodes []RookStorageNode `json:"nodes,omitempty"`
}

// RookStorageNode is a node and its devices that become OSDs.
type RookStorageNode struct {
	// The Node's name.
	Name string `json:"name"`
	// The node's devices that become OSDs, one OSD each.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	Devices []RookDevice `json:"devices"`
}

// RookDevice is a device that becomes an OSD. A logical volume must be thick
// (not in a thin pool, as TopoLVM's are) and carry no signature: Rook's OSD
// prepare job refuses one that does.
type RookDevice struct {
	// A device path: /dev/<vg>/<lv>, /dev/disk/by-id/<id> or /dev/<name>.
	// +kubebuilder:validation:Pattern=`^/dev/[A-Za-z0-9._/:+-]+$`
	Name string `json:"name"`
}

// CloisterConfig installs Cloister, which runs Kubernetes clusters inside
// this one, with its engine (Cluster API and Kamaji) and its console
// (feature gate cloister). Not the CloisterConfig of cloister.magesgate.com,
// Cloister's own settings, which are Cloister's.
type CloisterConfig struct {
	// Install Cloister, its engine and its console. Turning it off does not
	// remove Cloister while a hosted cluster exists. Its CRDs stay, with the
	// objects of its admins: settings, node providers, physical machines.
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// Cloister's boot server, with or without hosted clusters. Absent or not
	// enabled: k4all installs none.
	// +optional
	BootServer *CloisterBootServerConfig `json:"bootServer,omitempty"` // a pointer: a Go client must not add bootServer: {}
}

// CloisterBootServerConfig is the boot server of Cloister: physical machines
// that start from its ISO, or from the network, appear in Cloister's list of
// hosts and wait there for an admin.
type CloisterBootServerConfig struct {
	// Install the boot server. With cloister.enabled false it runs alone: the
	// boot server, the list of hosts and the console, without hosted clusters,
	// Cluster API and Kamaji. With cloister.enabled true it runs beside them.
	// Turning cloister.enabled on or off leaves the hosts and the boot media
	// as they are. It keeps system images on a volume of 5 GiB, and machines
	// reach it at the node ports 30443 and, to start from the network, 30080.
	// Turning it off keeps the hosts, the boot media and their certificate, and
	// waits for a machine that is installing itself as a node of this cluster.
	// Needs a k4all release with the component cloister-boot: the condition
	// CloisterBootServerReady says when it is missing.
	// +optional
	Enabled bool `json:"enabled,omitempty"`
}

// ConditionCloisterBootServerReady reports the boot server of
// spec.features.cloister.bootServer. Absent while it is off and not
// installed. Where machines reach it is in status.bootURL of Cloister's
// CloisterConfig.
const ConditionCloisterBootServerReady = "CloisterBootServerReady"

// Reasons of the CloisterBootServerReady condition.
const (
	// ReasonCloisterBootServerNotInRelease (False): the ReleaseManifest has
	// no component cloister-boot. The Cloister of this k4all release cannot
	// run its boot server alone, and k4all installs nothing for the setting.
	ReasonCloisterBootServerNotInRelease = "NotInRelease"
	// ReasonCloisterBootServerNotManaged (False): the component has
	// management Unmanaged or Removed.
	ReasonCloisterBootServerNotManaged = "NotManaged"
	// ReasonCloisterBootServerInstalling (False): it is not rolled out yet.
	// The message has the component's state.
	ReasonCloisterBootServerInstalling = "Installing"
	// ReasonCloisterBootServerInstallFailed (False): the message says why.
	ReasonCloisterBootServerInstallFailed = "InstallFailed"
	// ReasonCloisterBootServerUninstalling (False): it is off, and its
	// uninstall is not over.
	ReasonCloisterBootServerUninstalling = "Uninstalling"
	// ReasonCloisterBootServerReady (True): it runs.
	ReasonCloisterBootServerReady = "Ready"
)

type ArgoCDConfig struct {
	Enabled bool `json:"enabled,omitempty"`
}

type GalleriaConfig struct {
	// Load Galleria's plugin in Headlamp. Turning it off removes the plugin
	// only: what was installed with Galleria, its hub and OLM stay.
	// +optional
	Enabled bool `json:"enabled,omitempty"`
}

type OVSCNIConfig struct {
	Enabled bool `json:"enabled,omitempty"`
}

type OVSBridgeConfig struct {
	Enabled bool `json:"enabled,omitempty"`
}

type ControlPlaneConfig struct {
	// Use hostname as API endpoint instead of IP
	ApiEndPointUseHostName bool `json:"apiEndPointUseHostName,omitempty"`
	// Custom hostname for the control plane API endpoint
	// +optional
	CustomApiEndPoint string `json:"customApiEndPoint,omitempty"`
	// HA configuration
	// +optional
	HA HAConfig `json:"ha,omitempty"`
	// Pod network CIDR (default: "10.100.0.1/18"). It is read when the CNI is
	// installed: a later change does not move the pods.
	// +optional
	PodNetwork string `json:"podNetwork,omitempty"`
	// Service network CIDR (default: "10.96.0.0/16")
	// +optional
	ServiceNetwork string `json:"serviceNetwork,omitempty"`
}

type HAConfig struct {
	// Network interface for the virtual IP
	// +optional
	Interface string `json:"interface,omitempty"`
	// How the control planes share the API address: not at all, or with
	// kube-vip. keepalived is not supported from k4all v2.8.0: see
	// https://github.com/gpillon/k4all/wiki/Keepalived-to-kube-vip.
	// +kubebuilder:validation:Enum=none;kubevip
	// +kubebuilder:default=none
	Type string `json:"type,omitempty"`
	// Virtual IP address for the control plane
	// +optional
	ApiControlEndpoint string `json:"apiControlEndpoint,omitempty"`
	// Subnet size for the virtual IP (e.g. "24")
	// +optional
	ApiControlEndpointSubnetSize string `json:"apiControlEndpointSubnetSize,omitempty"`
}

// ClusterConfigStatus reflects the observed cluster state
type ClusterConfigStatus struct {
	// Standard conditions (Reconciled, Degraded)
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// Most recently processed generation of the spec
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Currently active CNI
	// +optional
	ActiveCNI string `json:"activeCNI,omitempty"`
	// Per-feature observed state
	// +optional
	Features FeaturesStatus `json:"features,omitempty"`
	// Last time the config was reconciled
	// +optional
	LastReconcileTime metav1.Time `json:"lastReconcileTime,omitempty"`
	// Rollout of spec.nodes, written by the operator. Absent until spec.nodes
	// sets something.
	// +optional
	Nodes *NodesStatus `json:"nodes,omitempty"`
	// Where k4all's ingress controller answers, and how routes on it are
	// named: the ingress IP, the ingress domain and k4all's IngressClass
	// (k4all ADR-0013). Consoles name a default route <name>.<domain>.
	// Absent when there is no ingress IP: no dedicated IP and no node to
	// choose.
	// +optional
	Ingress *IngressStatus `json:"ingress,omitempty"`
}

// IngressStatus is where k4all's ingress controller answers (k4all
// ADR-0013). The operator computes it as it names the dashboard host,
// dashboard.<domain>, so the two always agree.
type IngressStatus struct {
	// The ingress IP: the controller's dedicated IP, or else the InternalIP
	// of the node the operator chooses: a control plane, the bootstrap node
	// first (any node on a cluster with no control-plane label).
	// +optional
	IP string `json:"ip,omitempty"`
	// The ingress domain: routes are named <name>.<domain>. It is
	// spec.ingress.domain, or else <ip>.nip.io.
	// +optional
	Domain string `json:"domain,omitempty"`
	// The IngressClass of k4all's ingress controller: Traefik's, or nginx
	// on a cluster that has no IngressClass of Traefik yet.
	// +optional
	ClassName string `json:"className,omitempty"`
}

// ClusterConfig condition types, besides Reconciled and Degraded.
const (
	// ConditionPodNetworkOverlap is True when Cilium's pod addresses (its
	// pool, the nodes' pod CIDRs) overlap a network they must stay clear of;
	// the message lists what overlaps. It only reports.
	ConditionPodNetworkOverlap = "PodNetworkOverlap"
	// ConditionKubeVirtSettings reports spec.features.virt.kubevirt in the
	// KubeVirt CR: refused gates, a vmStateStorageClass that does not exist;
	// also a gate set there by hand by a name KubeVirt no longer has.
	ConditionKubeVirtSettings = "KubeVirtSettings"
	// ConditionUnsupportedHA is True while spec.cluster.ha.type is
	// keepalived, a value the CRD had before k4all v2.8.0: the message says
	// how to move to kube-vip.
	ConditionUnsupportedHA = "UnsupportedHA"
	// ConditionNodeSettingsRollout reports the rollout of spec.nodes.
	ConditionNodeSettingsRollout = "NodeSettingsRollout"
	// ConditionRookReady reports the Rook/Ceph cluster of spec.features.rook,
	// or why k4all did not create it.
	ConditionRookReady = "RookReady"
	// ConditionMetadataService reports the metadata service of
	// spec.features.virt.metadata.
	ConditionMetadataService = "MetadataService"
	// ConditionRookCSIImage reports the cephcsi build the Ceph CSI drivers
	// run (spec.features.rook.csi.imageVariant), and why: True, or False
	// when it does not fit a node (a forced Standard build on a node below
	// x86-64-v3).
	ConditionRookCSIImage = "RookCSIImage"
	// ConditionRookMonitoring reports spec.features.rook.monitoring: True
	// (Enabled) while k4all runs the metrics, False when off (Disabled) or
	// without a Prometheus Operator (PrometheusOperatorMissing).
	ConditionRookMonitoring = "RookMonitoring"
	// ConditionUnknownRemediation is True while an entry of
	// spec.upgrades.remediations is ignored, with reason UnknownId or
	// AutoNotAllowed; the message names the ignored entries.
	ConditionUnknownRemediation = "UnknownRemediation"
)

// Reasons of the RookCSIImage condition.
const (
	// The standard build: every amd64 node runs x86-64-v3 or later (it says
	// so, or the standard build ran on it), or there is no amd64 node.
	ReasonCephCSIStandardImage = "StandardImage"
	// The build for older CPUs: an amd64 node reports a level below
	// x86-64-v3.
	ReasonCephCSIOlderCPUNode = "OlderCPUNode"
	// The build for older CPUs: an amd64 node reports no level (a release
	// before v2.7.2, or a node k4all did not install), and the standard
	// build has not run on it.
	ReasonCephCSINodeLevelUnknown = "NodeLevelUnknown"
	// The build the drivers run now is kept: a node turned Ready less than 5
	// minutes ago and has not reported its level yet, or every node runs
	// x86-64-v3 for less than 10 minutes. Without drivers yet, their install
	// waits.
	ReasonCephCSINodeLevelPending = "NodeLevelPending"
	// The build spec.features.rook.csi.imageVariant forces.
	ReasonCephCSIOverride = "Override"
	// A componentOverride sets the cephcsi image (rook-ceph's csi.cephcsi, an
	// imageSet of ceph-csi-drivers): k4all sets none.
	ReasonCephCSIComponentOverride = "ComponentOverride"
)

// Reasons of the RookMonitoring condition.
const (
	ReasonRookMonitoringEnabled     = "Enabled"
	ReasonRookMonitoringDisabled    = "Disabled"
	ReasonPrometheusOperatorMissing = "PrometheusOperatorMissing"
)

// Reasons of the UnknownRemediation condition.
const (
	// An id the catalog does not know.
	ReasonUnknownRemediationID = "UnknownId"
	// auto on a remediation the catalog does not mark autoAllowed.
	ReasonAutoNotAllowed = "AutoNotAllowed"
)

// Values of NodeRolloutStatus.Phase.
const (
	// NodeRolloutIdle: every node has the settings, nothing to roll out.
	NodeRolloutIdle = "Idle"
	// NodeRolloutRolling: a node is being given the settings.
	NodeRolloutRolling = "Rolling"
	// NodeRolloutPaused: spec.nodes.rollout.paused stopped it between nodes.
	NodeRolloutPaused = "Paused"
	// NodeRolloutBlocked: the rollout cannot go on (a ClusterUpgrade runs, a
	// node refuses the settings); the message says why.
	NodeRolloutBlocked = "Blocked"
)

// NodesStatus is the rollout state of spec.nodes.
type NodesStatus struct {
	// Hash of the node settings the nodes must have (spec.nodes and the
	// action they take: restart, drain and restart, drain and reboot).
	// +optional
	SettingsHash string `json:"settingsHash,omitempty"`
	// The rollout across the nodes.
	// +optional
	Rollout NodeRolloutStatus `json:"rollout,omitempty"`
	// One entry per node.
	// +optional
	// +listType=map
	// +listMapKey=name
	PerNode []NodeSettingsStatus `json:"perNode,omitempty"`
	// What the rollout changed on other objects for a drain and must put
	// back. A view: the durable copy is on each target (annotation
	// k4all.magesgate.com/remediations).
	// +optional
	Remediations []RemediationRecordStatus `json:"remediations,omitempty"`
}

// NodeRolloutStatus is where the rollout of the node settings is.
type NodeRolloutStatus struct {
	// Idle, Rolling, Paused or Blocked.
	// +optional
	Phase string `json:"phase,omitempty"`
	// The node being given the settings, while Rolling.
	// +optional
	CurrentNode string `json:"currentNode,omitempty"`
	// What the rollout does or waits for, in words.
	// +optional
	Message string `json:"message,omitempty"`
}

// NodeSettingsStatus is the node settings state of one node.
type NodeSettingsStatus struct {
	// Node name.
	Name string `json:"name"`
	// Settings hash the node last reported applied (its
	// k4all.magesgate.com/node-settings-applied annotation).
	// +optional
	AppliedHash string `json:"appliedHash,omitempty"`
	// Where the node is in its rollout step.
	// +optional
	Phase string `json:"phase,omitempty"`
	// What the node does or waits for, or why it refuses the settings.
	// +optional
	Message string `json:"message,omitempty"`
	// What holds this node's drain now: findings that block, or that wait
	// for an answer.
	// +optional
	Blockers []Finding `json:"blockers,omitempty"`
}

// FeaturesStatus reports the observed state of each feature toggle.
type FeaturesStatus struct {
	// +optional
	VirtReady bool `json:"virtReady,omitempty"`
	// +optional
	ArgoCDReady bool `json:"argocdReady,omitempty"`
	// +optional
	OVSCNIReady bool `json:"ovsCniReady,omitempty"`
	// +optional
	OVSBridgeReady bool `json:"ovsBridgeReady,omitempty"`
	// The NFS classes of spec.features.nfs. Absent without NFS.
	// +optional
	NFS *NFSStatus `json:"nfs,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="CNI",type="string",JSONPath=".spec.networking.cni.type"
// +kubebuilder:printcolumn:name="Virt",type="boolean",JSONPath=".spec.features.virt.enabled"
// +kubebuilder:printcolumn:name="ArgoCD",type="boolean",JSONPath=".spec.features.argocd.enabled"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// ClusterConfig is the Schema for the clusterconfigs API.
// It defines user intent for which components and features to enable.
type ClusterConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ClusterConfigSpec   `json:"spec,omitempty"`
	Status ClusterConfigStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ClusterConfigList contains a list of ClusterConfig
type ClusterConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ClusterConfig `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &ClusterConfig{}, &ClusterConfigList{})
		return nil
	})
}
