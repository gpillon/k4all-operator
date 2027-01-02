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
)

// ComponentType is how a component is installed. static-pod is deprecated:
// its manifest has only an image, no args, env or volumes; the operator
// leaves alone a manifest it did not write.
// +kubebuilder:validation:Enum=helm;"helm-oci";manifest;binary;"static-pod"
type ComponentType string

const (
	ComponentTypeHelm      ComponentType = "helm"
	ComponentTypeHelmOCI   ComponentType = "helm-oci"
	ComponentTypeManifest  ComponentType = "manifest"
	ComponentTypeBinary    ComponentType = "binary"
	ComponentTypeStaticPod ComponentType = "static-pod" // deprecated, see ComponentType
)

// +kubebuilder:validation:Enum=merge;strategic;json
type PatchType string

const (
	PatchTypeMerge     PatchType = "merge"
	PatchTypeStrategic PatchType = "strategic"
	PatchTypeJSON      PatchType = "json"
)

type ComponentState string

const (
	ComponentStatePending ComponentState = "Pending"
	// Installing: the operator works on the component now (its message says
	// at what), or it is applied and the operator waits for its workloads to
	// be rolled out (ComponentStatus.Rollout).
	ComponentStateInstalling   ComponentState = "Installing"
	ComponentStateInstalled    ComponentState = "Installed"
	ComponentStateUpgrading    ComponentState = "Upgrading"
	ComponentStateFailed       ComponentState = "Failed"
	ComponentStateUninstalling ComponentState = "Uninstalling"
	ComponentStateSkipped      ComponentState = "Skipped"
	ComponentStateRemoved      ComponentState = "Removed"
	ComponentStateUnmanaged    ComponentState = "Unmanaged"
)

// +kubebuilder:validation:Enum=Managed;Removed;Unmanaged
type ComponentManagement string

const (
	ComponentManagementManaged   ComponentManagement = "Managed"
	ComponentManagementRemoved   ComponentManagement = "Removed"
	ComponentManagementUnmanaged ComponentManagement = "Unmanaged"
)

// ReleaseManifestSpec mirrors the k4all-release.yaml structure
type ReleaseManifestSpec struct {
	// OS image specification
	OSImage OSImageSpec `json:"osImage,omitempty"`
	// Components to install, keyed by component name
	Components map[string]ComponentSpec `json:"components"`
}

type OSImageSpec struct {
	Name       string `json:"name,omitempty"`
	Repository string `json:"repository,omitempty"`
	ImageTag   string `json:"imageTag,omitempty"`
}

type ComponentSpec struct {
	// Type of component installation strategy. static-pod is deprecated: its
	// manifest has only an image, and the operator leaves alone a manifest
	// it did not write.
	Type ComponentType `json:"type"`
	// Lifecycle management policy: Managed (default), Removed, or Unmanaged
	// +kubebuilder:default=Managed
	// +optional
	Management ComponentManagement `json:"management,omitempty"`
	// Desired version; "latest" triggers resolution via VersionURL
	Version string `json:"version"`
	// URL to fetch the latest version string (for "latest" resolution)
	// +optional
	VersionURL string `json:"versionUrl,omitempty"`
	// Helm repository URL (for type helm) or OCI reference (for type helm-oci)
	// +optional
	Repo string `json:"repo,omitempty"`
	// Helm chart name
	// +optional
	Chart string `json:"chart,omitempty"`
	// Single manifest URL (supports {{ version }} and {{ arch }} templates)
	// +optional
	Source string `json:"source,omitempty"`
	// Multiple manifest URLs, applied in order
	// +optional
	Sources []string `json:"sources,omitempty"`
	// Target namespace for the component
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// Inline Helm values (arbitrary YAML)
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	Values *apiextensionsv1.JSON `json:"values,omitempty"`
	// References to ConfigMaps containing Helm values
	// +optional
	ValuesFrom []ValuesReference `json:"valuesFrom,omitempty"`
	// Extra Helm CLI-style arguments (e.g. "--set installCRDs=true")
	// +optional
	HelmArgs []string `json:"helmArgs,omitempty"`
	// Host filesystem path for binary installation
	// +optional
	InstallPath string `json:"installPath,omitempty"`
	// Container image reference (for static-pod type, supports {{ version }})
	// +optional
	Image string `json:"image,omitempty"`
	// Components that must be installed before this one
	// +optional
	DependsOn []string `json:"dependsOn,omitempty"`
	// Post-install patches to apply to cluster resources
	// +optional
	Patches []ComponentPatch `json:"patches,omitempty"`
	// Raw YAML manifests to apply inline (for manifest-type components).
	// Applied after URL-sourced manifests, with retry for CRD availability.
	// +optional
	InlineManifests []string `json:"inlineManifests,omitempty"`
	// User-customizable key-value pairs preserved across upgrades
	// +optional
	Custom map[string]string `json:"custom,omitempty"`
	// Intermediate versions the component must pass through, one per
	// reconcile, when upgrading from an older installed version to version
	// (e.g. cert-manager one minor at a time). Only versions strictly between
	// the installed version and version are applied; fresh installs go
	// straight to version.
	// +optional
	UpgradePath []UpgradeStep `json:"upgradePath,omitempty"`
	// If set, this component is only installed when the named feature is enabled in ClusterConfig
	// +optional
	FeatureGate string `json:"featureGate,omitempty"`
}

type ValuesReference struct {
	// Kind of the reference (ConfigMap or Secret)
	// +kubebuilder:validation:Enum=ConfigMap;Secret
	Kind string `json:"kind"`
	// Name of the ConfigMap or Secret
	Name string `json:"name"`
	// Namespace of the ConfigMap or Secret; defaults to the release namespace
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// Key in the ConfigMap/Secret data; defaults to "values.yaml"
	// +optional
	ValuesKey string `json:"valuesKey,omitempty"`
}

type ComponentPatch struct {
	// Target resource to patch
	Target PatchTarget `json:"target"`
	// Patch strategy
	Type PatchType `json:"type"`
	// Raw patch content (JSON or YAML)
	Patch string `json:"patch"`
}

type PatchTarget struct {
	// API version of the target resource
	// +optional
	APIVersion string `json:"apiVersion,omitempty"`
	// Kind of the target resource
	Kind string `json:"kind"`
	// Name of the target resource
	Name string `json:"name"`
	// Namespace of the target resource; empty for cluster-scoped
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// ReleaseManifestStatus tracks per-component installation state
type ReleaseManifestStatus struct {
	// Per-component installation status
	// +optional
	Components map[string]ComponentStatus `json:"components,omitempty"`
	// Standard conditions
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// Resolved OS image tag (stamped by CI)
	// +optional
	ResolvedOSImageTag string `json:"resolvedOSImageTag,omitempty"`
	// What the operator notes for the update of itself.
	// +optional
	Operator *OperatorStatus `json:"operator,omitempty"`
}

// ConditionOperatorWentBack, on the ReleaseManifest, is True while the
// operator runs the version before, because the one that the release asked for
// did not get Ready.
const ConditionOperatorWentBack = "OperatorWentBack"

// OperatorStatus is what the operator notes for the update of itself.
type OperatorStatus struct {
	// The operator's own entry of spec.components, as it was when that
	// version was last seen Installed. The operator puts it back when a new
	// version does not get Ready.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	Entry *apiextensionsv1.JSON `json:"entry,omitempty"`
	// The last version that did not get Ready, and its tries. It is removed
	// when another version is Installed, or this one after all.
	// +optional
	WentBack *OperatorWentBack `json:"wentBack,omitempty"`
}

// OperatorWentBack is an update of the operator that was taken back, and its
// tries. They are counted for one entry (hash): another version, or the same
// one from another entry, starts at zero.
type OperatorWentBack struct {
	// The version that did not get Ready.
	Version string `json:"version"`
	// The sha256 of the entry that asked for it (as appliedHash of a
	// component): the same entry is applied for a try only.
	Hash string `json:"hash"`
	// The entry that asked for it. The next try writes it again.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	Asked *apiextensionsv1.JSON `json:"asked,omitempty"`
	// The release that the ClusterUpgrade had asked a node for, whose sync
	// wrote that entry. Empty when no ClusterUpgrade asked.
	// +optional
	Release string `json:"release,omitempty"`
	// How many tries have begun. It is written before a try changes
	// anything. 0: a person asked to start again, and the first has not begun.
	Tries int32 `json:"tries"`
	// With tries at 0: a retry of the ClusterUpgrade asked to start again. The
	// first try begins when the ClusterUpgrade says so, as every other one,
	// and not when somebody writes the entry again.
	// +optional
	WaitsForUpgrade bool `json:"waitsForUpgrade,omitempty"`
	// Why each try failed, the first one first: one less than tries while a
	// try runs. It is written before the operator goes back.
	// +optional
	Reasons []string `json:"reasons,omitempty"`
	// When the last try was given up.
	At metav1.Time `json:"at"`
	// When the way back from it was over: the pod template and the entry of
	// before are in place, and the Deployment is complete on them. An
	// operator that restarts before that goes on with the way back.
	// +optional
	DoneAt *metav1.Time `json:"doneAt,omitempty"`
	// What failed and what runs, with the reasons.
	// +optional
	Message string `json:"message,omitempty"`
}

// Trying tells whether a try runs: it has begun, and did not fail yet.
func (w *OperatorWentBack) Trying() bool { return int(w.Tries) > len(w.Reasons) }

// UpgradeStep is one intermediate version of a component's upgradePath.
type UpgradeStep struct {
	// Version to install at this step, in the same format as the component version
	Version string `json:"version"`
	// Helm arguments for this step; when set they replace the component's helmArgs
	// +optional
	HelmArgs []string `json:"helmArgs,omitempty"`
	// Inline Helm values for this step; when set they replace the component's values
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	Values *apiextensionsv1.JSON `json:"values,omitempty"`
}

type ComponentStatus struct {
	// Current state of the component
	State ComponentState `json:"state,omitempty"`
	// Currently installed version
	InstalledVersion string `json:"installedVersion,omitempty"`
	// Hash of the inputs last applied (component spec, its componentOverrides
	// and, for components with a hook, the ClusterConfig spec). A change at the
	// same version makes the operator apply the component again.
	// +optional
	AppliedHash string `json:"appliedHash,omitempty"`
	// Human-readable message
	Message string `json:"message,omitempty"`
	// Last time the state transitioned
	LastTransitionTime metav1.Time `json:"lastTransitionTime,omitempty"`
	// The rollout the operator waits for after it applied the component. It
	// is set from the apply until the workloads that were applied are rolled
	// out: the component is Installing (or Upgrading, on a step of its
	// upgradePath) until then, and Failed when that takes too long. It is
	// removed when the component is Installed. An Installed component has
	// none: a pod that restarts later does not change its state.
	// +optional
	Rollout *ComponentRollout `json:"rollout,omitempty"`
}

// ComponentRollout is the rollout the operator waits for after an apply.
type ComponentRollout struct {
	// When the component was applied. The time limit of the rollout counts
	// from here. It starts again when the operator goes on after a node
	// upgrade paused it.
	Since metav1.Time `json:"since"`
	// The workloads that were applied. The component is Installed when all of
	// them are rolled out.
	// +optional
	Workloads []WorkloadReference `json:"workloads,omitempty"`
	// When the operator first saw every workload rolled out, on the looks in
	// a row since then. The component is Installed when a later look still
	// sees them rolled out, with no container restart in between.
	// +optional
	RolledOutSince *metav1.Time `json:"rolledOutSince,omitempty"`
	// How many times the containers of the workloads' pods had restarted at
	// that look.
	// +optional
	Restarts int64 `json:"restarts,omitempty"`
	// When the component was last applied again because one of the workloads
	// was no longer in the cluster.
	// +optional
	AppliedAgain *metav1.Time `json:"appliedAgain,omitempty"`
}

// WorkloadReference names a Deployment, a StatefulSet or a DaemonSet.
type WorkloadReference struct {
	// Kind of the workload: Deployment, StatefulSet or DaemonSet
	Kind string `json:"kind"`
	// Namespace of the workload
	// +optional
	Namespace string `json:"namespace,omitempty"`
	// Name of the workload
	Name string `json:"name"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Reason",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].reason"
// +kubebuilder:printcolumn:name="Message",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].message",priority=1
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// ReleaseManifest is the Schema for the releasemanifests API.
// It defines all components and their versions for a k4all cluster.
type ReleaseManifest struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ReleaseManifestSpec   `json:"spec,omitempty"`
	Status ReleaseManifestStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ReleaseManifestList contains a list of ReleaseManifest
type ReleaseManifestList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ReleaseManifest `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &ReleaseManifest{}, &ReleaseManifestList{})
		return nil
	})
}
