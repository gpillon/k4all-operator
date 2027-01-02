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
	"k8s.io/apimachinery/pkg/types"
)

// ClusterUpgradeName is the name of the only ClusterUpgrade. The operator
// creates it, so its status always shows the cluster's release.
const ClusterUpgradeName = "k4all"

// DefaultUpgradeGraphURL is the graph k4all-upgrade reads on the nodes.
const DefaultUpgradeGraphURL = "https://github.com/gpillon/k4all/releases/latest/download/upgrade-graph.json"

// Node annotations of the upgrade protocol between the operator and
// k4all-upgrade on each node (fcos-k8s ai/migrazioni/contratto-host-operator.md).
const (
	// Written by k4all-upgrade. On the sync node upgrade-phase and
	// upgrade-done may report the sync of a cluster patch (SYNC, HOLD; the
	// cluster patch); release never does: it is the release of the node's
	// OS image.
	NodeReleaseAnnotation        = "k4all.magesgate.com/release"         // release the node runs, set at each COMMIT and at boot
	NodeTypeAnnotation           = "k4all.magesgate.com/node-type"       // bootstrap | control | worker; or NodeTypeExternal
	NodeUpgradePhaseAnnotation   = "k4all.magesgate.com/upgrade-phase"   // hop phase, e.g. STAGE, REBOOT, HOLD
	NodeUpgradeMessageAnnotation = "k4all.magesgate.com/upgrade-message" // why the hop is in HOLD
	NodeUpgradeDoneAnnotation    = "k4all.magesgate.com/upgrade-done"    // release of the hop, or of the cluster patch, just finished
	// Optional, next to HOLD: why, as a NodeUpgradeReason (TargetRejected,
	// RollbackRebooted). Without it a HOLD is HostHold.
	// Next to another phase, from v2.8.6 on: ApplyingManifest (SYNC: this node
	// applies a release manifest now; for the other nodes) or Stopped (no
	// k4all-upgrade works on the hop; upgrade-message says what goes on with it).
	NodeUpgradeReasonAnnotation = "k4all.magesgate.com/upgrade-reason"
	// The answer to upgrade-download, from v2.8.6 on: "<release> Downloading",
	// "<release> Done" or "<release> Failed: <why>". The
	// operator removes it with the request.
	NodeUpgradeDownloadStateAnnotation = "k4all.magesgate.com/upgrade-download-state"

	// Written by the operator. On the sync node, and with no
	// upgrade-cordoned, upgrade-target names a cluster patch: the manifest
	// k4all-upgrade must sync, with no drain and no reboot.
	NodeUpgradeTargetAnnotation   = "k4all.magesgate.com/upgrade-target"   // release of the hop the node must run
	NodeUpgradeCordonedAnnotation = "k4all.magesgate.com/upgrade-cordoned" // the node is in its hop; values below
	// The release whose image the node downloads now, before it is cordoned
	// and drained for the hop to it (k4all#356). It starts no hop. It stays
	// while the node drains, and goes with the patch that writes
	// upgrade-target, or once nobody wants that hop any more: k4all-upgrade
	// then removes the image.
	NodeUpgradeDownloadAnnotation = "k4all.magesgate.com/upgrade-download"
	// Written with upgrade-target, in one patch: "<release> for
	// <targetRelease>". It stays when k4all-upgrade or a person removes
	// upgrade-target before the step is done, so that a step which was given
	// up is never asked again by the same request, whatever the status says,
	// and no other node is. Gone with the step, with a retry, and with the
	// request; a request that is changed while the step goes on takes it over.
	NodeUpgradeAskedAnnotation = "k4all.magesgate.com/upgrade-asked"
	// The node's part of the readiness report (DrainReadiness, JSON), for
	// k4all-upgrade on that node.
	NodeDrainReadinessAnnotation = "k4all.magesgate.com/drain-readiness"

	// Set by the user (or the UI) on the ClusterUpgrade, with any value: the
	// operator runs again the node that failed with reason DrainTimeout or
	// Abandoned (cordoned, with no upgrade-target), starting its drain over
	// with a full drain timeout, then asking for the hop again. It does not
	// touch a node in HOLD, which k4all-upgrade resumes on the node. It also
	// retries every remediation record that failed, as
	// ClusterUpgradeRetryRemediationAnnotation does for the records it
	// names (a fix that an Accept or another approved option answers is
	// not applied again). An update of the k4all-operator itself that was
	// taken back is tried again from the start, also while its node is in
	// HOLD; a try of it that runs is the first one then. The operator
	// removes the annotation after the reconcile that read it. On the
	// ClusterConfig, it retries the failed records of the node-settings
	// rollout (status.nodes.remediations), with
	// the same rules, and no drain starts over (v0.9.0; an older operator
	// ignores it). It also gives a node that was rolled back by hand the
	// kernel arguments of its settings again, in a step with its drain.
	ClusterUpgradeRetryAnnotation = "k4all.magesgate.com/retry"
	// Set by the user (or the UI) on the ClusterUpgrade, to the id of a
	// remediation record (status.remediations[].id), or several ids
	// separated by commas: the operator retries those records only. A fix
	// whose apply failed is applied again, unless an Accept answers its
	// finding for its node or another option of that finding is approved
	// (then the record stays, and so does that answer); a restore that
	// failed is tried again. No drain starts over, no other record is
	// touched, and an id that names no record retries nothing. While another
	// failed fix of the node holds it, a fix retried waits, approved, until
	// that hold is answered. The operator removes the annotation after the
	// reconcile that read it (v0.7.1; an older operator ignores it). On the
	// ClusterConfig, it names records of the node-settings rollout (v0.9.0).
	ClusterUpgradeRetryRemediationAnnotation = "k4all.magesgate.com/retry-remediation"

	// Set by the user (or the UI) on the ClusterUpgrade, with any value: the
	// operator checks the readiness again now, with dry-run evictions, and
	// removes the annotation after the check.
	ClusterUpgradeCheckReadinessAnnotation = "k4all.magesgate.com/check-readiness"
	// Set by the user (or the UI) on the ClusterUpgrade, to a remediation
	// record id or "all": the operator restores those records now, for a node
	// that will not come back, and removes the annotation.
	ClusterUpgradeRestoreAnnotation = "k4all.magesgate.com/restore"
	// ClusterUpgradeRestoreAll is the restore annotation's value for every record.
	ClusterUpgradeRestoreAll = "all"
)

// The nodes that were not installed with k4all (internal/external).
const (
	// Set by the user on a Node: "true", the node is external; "false", it is
	// a k4all node. Without it the operator tells from status.nodeInfo.
	NodeExternalAnnotation = "k4all.magesgate.com/external"
	// The node-type of an external node, written by the operator, together
	// with a release that is not the node's: the one of the k4all nodes.
	// k4all-upgrade syncs a cluster patch only when every Node has that
	// release, and no k4all-upgrade runs on an external node to write it. So
	// the release next to this node-type is never read as a node's.
	NodeTypeExternal = "external"
)

// What k4all changed on other owners' objects for a drain. The operator adds
// them to the target with the change and removes them at the restore.
const (
	// Annotation on the target: its remediation records (RemediationRecord,
	// a JSON list). The durable copy; status.remediations is a view of it.
	RemediationsAnnotation = "k4all.magesgate.com/remediations"
	// Label on the target, "true" while it carries a record, so the operator
	// finds the remediated objects with a label selector.
	RemediatedLabel = "k4all.magesgate.com/remediated"
	// Field manager of the fields a remediation changes on another owner's
	// object, never k4all-operator: a console must not read them as k4all's.
	RemediationFieldManager = "k4all-remediation"
)

// Values of upgrade-cordoned. The operator removes it at the end of the hop.
const (
	// The operator cordoned the node. It uncordons it once k4all-upgrade is
	// past the reboot (upgrade-phase SYNC or COMMIT), or at the end of the hop.
	NodeCordonedByOperator = "true"
	// The node was cordoned already: it stays cordoned after the hop.
	NodeCordonedAlready = "already"
	// The operator uncordoned the node after its reboot, before the end of the hop.
	NodeCordonReleased = "released"
)

// ClusterUpgradeSpec is the release the cluster should reach.
type ClusterUpgradeSpec struct {
	// Release to bring every node to, e.g. v2.7.0. Empty means no upgrade is
	// requested. Lowering it, or emptying it, stops the upgrade after the
	// node in progress. A release older than the cluster's is refused
	// (Failed, reason Downgrade). A release the cluster went past another
	// way, after the upgrade to it was planned or done, is no failure: the
	// upgrade is Succeeded, and its message says what the cluster runs.
	// +optional
	// +kubebuilder:validation:Pattern=`^(v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?)?$`
	TargetRelease string `json:"targetRelease,omitempty"`

	// Upgrade graph the path is planned on. It must be the graph the nodes'
	// k4all-upgrade reads. Empty means the k4all release graph on GitHub.
	// +optional
	GraphURL string `json:"graphUrl,omitempty"`

	// Paused stops the upgrade before the next node, and before the next try
	// of the k4all-operator's own update. A node already upgrading finishes
	// its hop, and a try that runs comes to its end.
	// +optional
	Paused bool `json:"paused,omitempty"`

	// +optional
	// +kubebuilder:default={}
	Drain DrainSpec `json:"drain,omitempty"`

	// Answers to the remediations of the readiness report, for this upgrade.
	// An approval for another release than targetRelease is ignored.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=256
	Approvals []RemediationApproval `json:"approvals,omitempty"`
}

// DrainSpec sets how a node is drained before its hop. A cluster with a
// single node is only cordoned: its pods have nowhere to go.
type DrainSpec struct {
	// Minutes to wait for the evictions, which PodDisruptionBudgets can hold
	// back. Then the node fails, unless continueOnTimeout is set.
	// +optional
	// +kubebuilder:default=30
	// +kubebuilder:validation:Minimum=1
	TimeoutMinutes int32 `json:"timeoutMinutes,omitempty"`

	// Run the hop anyway when the drain times out. The pods left on the node
	// stop at its reboot.
	// +optional
	ContinueOnTimeout bool `json:"continueOnTimeout,omitempty"`

	// Minutes to wait, after a node finishes its hop, for every
	// PodDisruptionBudget to have its healthy pods again before the next
	// node is cordoned. Then the next node starts anyway. 0 does not wait.
	// +optional
	// +kubebuilder:default=10
	// +kubebuilder:validation:Minimum=0
	SettleMinutes *int32 `json:"settleMinutes,omitempty"`

	// Wait for an answer (an approval) also for findings that only disrupt:
	// a node's before its drain, and the cluster's before a cluster patch
	// is synced.
	// +optional
	ConfirmDisruptions bool `json:"confirmDisruptions,omitempty"`
}

// RemediationApproval is a person's answer to one remediation of one object,
// for one upgrade: apply it, or accept going on without it.
type RemediationApproval struct {
	// The remediation's id in the catalog, e.g. cnpg-maintenance-window.
	Remediation string `json:"remediation"`
	// The object the remediation changes.
	Target ObjectRef `json:"target"`
	// Only for this node's drain. Empty: every node of the upgrade.
	// +optional
	Node string `json:"node,omitempty"`
	// Apply runs the remediation. Accept goes on without it: the disruption
	// happens; for a finding that blocks, the node is cordoned and drained
	// anyway, up to drain.timeoutMinutes. Left out: Apply.
	//
	// An Accept counts for the whole finding: one of its remediations in mode
	// auto does not run either. An Apply of any remediation of the finding wins
	// over an Accept, unless its mode is off or it has failed. A change that is
	// made already stays while the node waits and is updated; spec.paused puts
	// it back before the node is cordoned.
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
	// The targetRelease it was given for. An approval for another release is
	// ignored: approvals never carry over to the next upgrade.
	// +kubebuilder:validation:Pattern=`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`
	Release string `json:"release"`
}

// EffectiveDecision is the approval's decision, Apply when it is left out.
func (a RemediationApproval) EffectiveDecision() ApprovalDecision {
	return a.Decision.OrDefault()
}

// ApprovalDecision is the answer of an approval.
// +kubebuilder:validation:Enum=Apply;Accept
type ApprovalDecision string

const (
	// Run the remediation.
	ApprovalApply ApprovalDecision = "Apply"
	// Go on without the remediation: the disruption happens.
	ApprovalAccept ApprovalDecision = "Accept"
)

// OrDefault is d, or Apply when d is empty: an approval without a decision
// applies the remediation (the API server sets no default).
func (d ApprovalDecision) OrDefault() ApprovalDecision {
	if d == "" {
		return ApprovalApply
	}
	return d
}

// ObjectRef names an object of any kind.
type ObjectRef struct {
	// API group; empty for the core group.
	// +optional
	Group string `json:"group,omitempty"`
	Kind  string `json:"kind"`
	// Empty for a cluster-scoped object.
	// +optional
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name"`
}

// ClusterUpgradePhase is where the whole upgrade stands.
// +kubebuilder:validation:Enum=Idle;Paused;Progressing;Succeeded;Failed
type ClusterUpgradePhase string

const (
	// No targetRelease.
	ClusterUpgradeIdle ClusterUpgradePhase = "Idle"
	// spec.paused, with no node in the middle of a hop.
	ClusterUpgradePaused ClusterUpgradePhase = "Paused"
	// Nodes are being upgraded, or wait for their turn.
	ClusterUpgradeProgressing ClusterUpgradePhase = "Progressing"
	// Every node runs targetRelease. For a targetRelease that is a cluster
	// patch: every node runs its image release, and the cluster's
	// ReleaseManifest is at the cluster patch or after it.
	ClusterUpgradeSucceeded ClusterUpgradePhase = "Succeeded"
	// Stopped: see message. A node in HOLD goes on by itself once
	// k4all-upgrade resumes it; a failed drain needs the retry annotation.
	ClusterUpgradeFailed ClusterUpgradePhase = "Failed"
)

// HopPhase is where one hop of the path stands.
// +kubebuilder:validation:Enum=Done;InProgress;Pending
type HopPhase string

const (
	HopDone       HopPhase = "Done"
	HopInProgress HopPhase = "InProgress"
	HopPending    HopPhase = "Pending"
)

// NodeUpgradePhase is where one node stands in the current hop.
// +kubebuilder:validation:Enum=Pending;Draining;Upgrading;Done;Failed
type NodeUpgradePhase string

const (
	// Waits for its turn in the current hop.
	NodeUpgradePending NodeUpgradePhase = "Pending"
	// Cordoned, its pods being evicted.
	NodeUpgradeDraining NodeUpgradePhase = "Draining"
	// upgrade-target is set: k4all-upgrade runs the hop (see hostPhase).
	NodeUpgradeUpgrading NodeUpgradePhase = "Upgrading"
	// Runs the current hop's release, or a newer one.
	NodeUpgradeDone NodeUpgradePhase = "Done"
	// HOLD on the node, or the drain timed out: see message.
	NodeUpgradeFailed NodeUpgradePhase = "Failed"
)

// NodeUpgradeReason says, in a machine-readable way, why a node failed or
// what the upgrade waits for on it. A reader shows a reason it does not know
// with the node's message.
// +kubebuilder:validation:Enum=DrainTimeout;HostHold;Abandoned;TargetRejected;RollbackRebooted;NodeNotReady;Downloading;DownloadFailed;DrainBlocked;WaitingForApproval;Remediating;Restoring;RestoreFailed
type NodeUpgradeReason string

const (
	// Failed: the drain timed out (PodDisruptionBudgets). Retry annotation.
	NodeReasonDrainTimeout NodeUpgradeReason = "DrainTimeout"
	// Failed: k4all-upgrade put the hop in HOLD; it goes on once resumed on the node.
	NodeReasonHostHold NodeUpgradeReason = "HostHold"
	// Failed: the hop was abandoned on the node (clear-hold --abandon). Retry annotation.
	NodeReasonAbandoned NodeUpgradeReason = "Abandoned"
	// Failed: k4all-upgrade refused the upgrade-target (upgrade-reason annotation).
	NodeReasonTargetRejected NodeUpgradeReason = "TargetRejected"
	// Failed: k4all-upgrade rolled the node back and rebooted it (upgrade-reason annotation).
	NodeReasonRollbackRebooted NodeUpgradeReason = "RollbackRebooted"
	// Not failed: the upgrade waits for this node to be Ready.
	NodeReasonNotReady NodeUpgradeReason = "NodeNotReady"
	// Pending (not cordoned): the node downloads the image of its hop, and is
	// drained once it is there.
	NodeReasonDownloading NodeUpgradeReason = "Downloading"
	// Pending (not cordoned): that download failed (message); the node tries
	// again by itself.
	NodeReasonDownloadFailed NodeUpgradeReason = "DownloadFailed"
	// Pending (not cordoned), or Draining while an eviction is refused: a
	// drain blocker holds the node; blockers names it.
	NodeReasonDrainBlocked NodeUpgradeReason = "DrainBlocked"
	// Pending (not cordoned): a finding waits for an answer in spec.approvals
	// (a remediation in mode ask, or a Disrupts finding with
	// drain.confirmDisruptions).
	NodeReasonWaitingForApproval NodeUpgradeReason = "WaitingForApproval"
	// Pending (not cordoned): the node's remediations are being applied; the
	// cordon waits for them to be ready.
	NodeReasonRemediating NodeUpgradeReason = "Remediating"
	// Done: the node's remediations are being restored; the next node waits.
	NodeReasonRestoring NodeUpgradeReason = "Restoring"
	// A restore failed: the upgrade is Failed and the next node does not
	// start. The retry annotation tries the restore again; the restore
	// annotation forces it.
	NodeReasonRestoreFailed NodeUpgradeReason = "RestoreFailed"
)

// Hop is one release of the path.
type Hop struct {
	Release string   `json:"release"`
	Kind    string   `json:"kind,omitempty"` // minor | patch
	Phase   HopPhase `json:"phase"`
	// The release is a cluster patch: this step is the cluster step, always
	// the last of a path. The sync node applies the release's manifest; no
	// node is cordoned, drained or rebooted for it. Its kind is patch.
	// +optional
	ClusterPatch bool `json:"clusterPatch,omitempty"`
	// When the hop became InProgress.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// When every node had run it; for the cluster step, when the cluster's
	// ReleaseManifest was at it.
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
}

// ReleaseInfo describes a release of the upgrade graph.
type ReleaseInfo struct {
	Version    string `json:"version"`
	Kind       string `json:"kind,omitempty"`       // minor | patch
	MinFrom    string `json:"minFrom,omitempty"`    // oldest release that may switch straight to it
	Kubernetes string `json:"kubernetes,omitempty"` // kubelet version in the image
	Crio       string `json:"crio,omitempty"`       // CRI-O minor in the image
	Fedora     int32  `json:"fedora,omitempty"`
	Notes      string `json:"notes,omitempty"`
	// The release is a cluster patch: it changes the cluster's components
	// and keeps the OS image of its image release, so no node reboots for
	// it. Its kind is patch, it has no minFrom, and kubernetes, crio and
	// fedora are its image release's.
	// +optional
	ClusterPatch bool `json:"clusterPatch,omitempty"`
	// Hops from nodeRelease to this release, as the operator would plan
	// them; empty when the graph has no way there. For a cluster patch: the
	// hops to its image release, then the cluster patch itself. Only in
	// availableReleases.
	// +optional
	Path []string `json:"path,omitempty"`
}

// NodeUpgradeStatus is one node's part in the upgrade.
type NodeUpgradeStatus struct {
	Name string `json:"name"`
	// bootstrap, control or worker (the node-type annotation). Nodes are
	// upgraded in this order, one at a time. external: not installed with
	// k4all, and never upgraded.
	Role string `json:"role,omitempty"`
	// Release the node runs (the release annotation).
	Release string           `json:"release,omitempty"`
	Phase   NodeUpgradePhase `json:"phase"`
	// k4all-upgrade's phase of the hop (the upgrade-phase annotation).
	// +optional
	HostPhase string `json:"hostPhase,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// Why the node failed, or what the upgrade waits for on it.
	// +optional
	Reason NodeUpgradeReason `json:"reason,omitempty"`
	// When the operator asked the node for the image of its next hop. Gone
	// once the node is cordoned.
	// +optional
	DownloadStartedAt *metav1.Time `json:"downloadStartedAt,omitempty"`
	// When the operator cordoned the node for the current hop. A retry
	// starts it over.
	// +optional
	DrainStartedAt *metav1.Time `json:"drainStartedAt,omitempty"`
	// When the operator started the node's latest hop (its cordon).
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`
	// When the operator let the node go after its latest hop, or after a
	// drain that a Stop ended (Finish).
	// +optional
	CompletedAt *metav1.Time `json:"completedAt,omitempty"`
	// What holds this node now: findings that block, or that wait for an
	// answer.
	// +optional
	Blockers []Finding `json:"blockers,omitempty"`
}

// ReadinessReport is what each node's drain and reboot would do now.
type ReadinessReport struct {
	// When the check ran.
	CheckedAt metav1.Time `json:"checkedAt"`
	// The release checked: targetRelease, else the newest of availableReleases.
	// Empty for a check that was asked for while no release is ahead.
	Release string `json:"release"`
	// Hops of the path to release. Every hop drains and reboots every node.
	Hops int32 `json:"hops"`
	// This check sent dry-run evictions.
	// +optional
	DryRun bool `json:"dryRun,omitempty"`
	// The findings of the whole report, counted.
	Summary ReadinessSummary `json:"summary"`
	// The report in one sentence.
	// +optional
	Message string `json:"message,omitempty"`
	// Findings about the whole cluster (Ceph health, nodes not Ready).
	// +optional
	Cluster []Finding `json:"cluster,omitempty"`
	// One entry per node, in upgrade order.
	// +optional
	Nodes []NodeReadiness `json:"nodes,omitempty"`
}

// ReadinessSummary counts findings.
type ReadinessSummary struct {
	// Findings that block.
	// +optional
	Blocks int32 `json:"blocks,omitempty"`
	// Findings that disrupt.
	// +optional
	Disrupts int32 `json:"disrupts,omitempty"`
	// Findings worth knowing.
	// +optional
	Info int32 `json:"info,omitempty"`
	// VMs that shut down at least once in a hop.
	// +optional
	VMShutdowns int32 `json:"vmShutdowns,omitempty"`
	// Of those, the VMs that start again only when their node is back.
	// +optional
	VMsDownUntilNodeBack int32 `json:"vmsDownUntilNodeBack,omitempty"`
}

// NodeReadiness is one node's part of the readiness report.
type NodeReadiness struct {
	// Node name.
	Name string `json:"name"`
	// This node's findings, counted (the ones left out too).
	Summary ReadinessSummary `json:"summary"`
	// What this node's drain and reboot would do, Blocks first.
	// +optional
	Findings []Finding `json:"findings,omitempty"`
	// Findings left out over the cap (Info first).
	// +optional
	Truncated int32 `json:"truncated,omitempty"`
}

// FindingSeverity is how much a finding matters to a drain.
// +kubebuilder:validation:Enum=Blocks;Disrupts;Info
type FindingSeverity string

const (
	// The drain cannot end without a change.
	FindingBlocks FindingSeverity = "Blocks"
	// A workload is down for the whole reboot, shuts down, or loses data.
	FindingDisrupts FindingSeverity = "Disrupts"
	// It moves with at most a restart, or is worth knowing.
	FindingInfo FindingSeverity = "Info"
)

// Finding is one thing the readiness check found.
type Finding struct {
	Severity FindingSeverity `json:"severity"`
	// What was found: PDBNeverAllows, CNPGSingleInstance, VMShutdown, ...
	// Kinds come with rules, so this is no enum: a reader shows a kind it
	// does not know with its message.
	Kind string `json:"kind"`
	// The object the finding is about.
	Object ObjectRef `json:"object"`
	// The object's uid, when the drain loses the object for good: a pod that
	// declares no controller, or a VirtualMachineInstance that nothing makes
	// again. For the uid of its approval.
	// +optional
	UID types.UID `json:"uid,omitempty"`
	// +optional
	Message string `json:"message,omitempty"`
	// The remediations that remove or soften the finding.
	// +optional
	Remediations []RemediationOption `json:"remediations,omitempty"`
	// Objects folded into an aggregated finding (Info).
	// +optional
	Count int32 `json:"count,omitempty"`
}

// RemediationRisk is what a remediation costs the workload.
// +kubebuilder:validation:Enum=None;Downtime
type RemediationRisk string

const (
	RemediationRiskNone     RemediationRisk = "None"
	RemediationRiskDowntime RemediationRisk = "Downtime"
)

// RemediationOption is a remediation a finding offers, for one object.
type RemediationOption struct {
	// The remediation's id in the catalog.
	Remediation string `json:"remediation"`
	// The object the remediation changes.
	Target ObjectRef `json:"target"`
	// The mode in effect: ClusterConfig spec.upgrades.remediations, else the
	// catalog default.
	Mode RemediationMode `json:"mode"`
	Risk RemediationRisk `json:"risk"`
	// What it does, in words.
	// +optional
	Summary string `json:"summary,omitempty"`
}

// RemediationTrigger is what made the operator apply a remediation.
// +kubebuilder:validation:Enum=approval;auto
type RemediationTrigger string

const (
	// An approval with decision Apply.
	RemediationByApproval RemediationTrigger = "approval"
	// The remediation's mode is auto.
	RemediationByAuto RemediationTrigger = "auto"
)

// RemediationPhase is where a remediation record stands.
// +kubebuilder:validation:Enum=Applying;Applied;Restoring;Restored;Superseded;Failed
type RemediationPhase string

const (
	// The change is written; the operator waits for it to take effect.
	RemediationApplying RemediationPhase = "Applying"
	// The change is in effect: the node can drain.
	RemediationApplied RemediationPhase = "Applied"
	// The change is being put back.
	RemediationRestoring RemediationPhase = "Restoring"
	// Put back.
	RemediationRestored RemediationPhase = "Restored"
	// Someone changed the field since k4all set it: k4all left it alone.
	RemediationSuperseded RemediationPhase = "Superseded"
	// The change or its restore failed: see message.
	RemediationFailed RemediationPhase = "Failed"
)

// RemediationRecordStatus is what k4all changed on an object for a drain and
// must put back. A view: the durable copy is on the target (annotation
// k4all.magesgate.com/remediations).
type RemediationRecordStatus struct {
	// rm- and a short hash of remediation, target, node and hop: the same
	// for every operator that computes it.
	ID string `json:"id"`
	// The remediation's id in the catalog.
	Remediation string `json:"remediation"`
	// The object k4all changed.
	Target ObjectRef `json:"target"`
	// The node whose drain it was applied for.
	Node string `json:"node"`
	// The hop it was applied for (its release), or the node-settings
	// rollout's change.
	Hop   string             `json:"hop"`
	By    RemediationTrigger `json:"by"`
	Phase RemediationPhase   `json:"phase"`
	// +optional
	AppliedAt *metav1.Time `json:"appliedAt,omitempty"`
	// What k4all changed, or why it failed.
	// +optional
	Message string `json:"message,omitempty"`
}

// ClusterUpgradeStatus is the observed state of the upgrade.
type ClusterUpgradeStatus struct {
	// +optional
	Phase ClusterUpgradePhase `json:"phase,omitempty"`
	// What the upgrade waits for, or why it stopped.
	// +optional
	Message string `json:"message,omitempty"`
	// The cluster's release: the release whose manifest the cluster last
	// synced. It is the imageTag of the cluster's ReleaseManifest when that
	// is a cluster patch of nodeRelease (an entry of the graph's
	// clusterPatches with that image release, blocked or not; or, when the
	// graph does not list it, a version after nodeRelease and before the
	// next node release), else nodeRelease. So it never names a cluster
	// patch the cluster did not sync, and while a node syncs one it still
	// names the release before it. Before v0.8.0 it was the oldest release
	// among the nodes, which is nodeRelease now.
	// +optional
	CurrentRelease string `json:"currentRelease,omitempty"`
	// The oldest release among the nodes: the OS image the whole cluster
	// runs. Hops are planned from it.
	// +optional
	NodeRelease string `json:"nodeRelease,omitempty"`
	// The graph's entry for currentRelease (Kubernetes, CRI-O, Fedora).
	// +optional
	CurrentReleaseInfo *ReleaseInfo `json:"currentReleaseInfo,omitempty"`
	// Release of the hop in progress, or of the cluster step.
	// +optional
	CurrentHop string `json:"currentHop,omitempty"`
	// Hops from the release the upgrade started at to targetRelease, in
	// order. All nodes finish a hop before any node starts the next. When
	// targetRelease is a cluster patch the path ends with the cluster step.
	// +optional
	Path []Hop `json:"path,omitempty"`
	// Releases that targetRelease can name, oldest first: the node releases
	// newer than nodeRelease, and the cluster patches newer than the
	// cluster's ReleaseManifest whose image release is nodeRelease or a
	// newer release. Blocked releases are left out.
	// +optional
	AvailableReleases []ReleaseInfo `json:"availableReleases,omitempty"`
	// +optional
	Nodes []NodeUpgradeStatus `json:"nodes,omitempty"`
	// Graph the path was planned on.
	// +optional
	GraphURL string `json:"graphUrl,omitempty"`
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// GraphAvailable (the graph was read; False with the error), and
	// Progressing, Succeeded, Failed, True in the phase of the same name.
	// Their reason is machine-readable: the phase, a NodeUpgradeReason, or
	// for Failed without a node NoPath, Downgrade, OlderKubernetes,
	// NodeNotReported, NotSynced. OperatorWentBack: the last try of the
	// k4all-operator's own update failed, also with the node that waited for
	// it in HOLD.
	// Blocked: True while the next node waits on a blocker or an answer.
	// RulesInvalid: True while a readiness rule does not compile or fails.
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// What each node's drain and reboot would do now. Written by the operator.
	// +optional
	Readiness *ReadinessReport `json:"readiness,omitempty"`
	// What k4all changed on other objects for a drain and must put back. A
	// view: the durable copy is on each target (annotation
	// k4all.magesgate.com/remediations).
	// +optional
	Remediations []RemediationRecordStatus `json:"remediations,omitempty"`
}

// ClusterUpgrade condition types.
const (
	ConditionGraphAvailable = "GraphAvailable"
	ConditionProgressing    = "Progressing"
	ConditionSucceeded      = "Succeeded"
	ConditionFailed         = "Failed"
	// True while the next node waits on a blocker or an answer, or the
	// cluster step waits to start. Its reason is DrainBlocked,
	// WaitingForApproval, Remediating, Restoring, RestoreFailed (the
	// NodeUpgradeReason of the same name), CephNotHealthy or
	// ClusterStepWaiting. The cluster phase stays Progressing, except for
	// RestoreFailed (Failed).
	ConditionBlocked = "Blocked"
	// True while an embedded readiness rule does not compile, or a rule's
	// evaluation failed; the message names the rule ids.
	ConditionRulesInvalid = "RulesInvalid"
	// True while a change of a NetworkBridge or ClusterNetwork holds the
	// upgrade, and no node is in its hop or asked for a sync; the message
	// names the object. The upgrade then waits for the network, and does not
	// keep the network off the nodes: the network rollout reads the phase
	// Progressing or Paused as busy nodes only while this is not True. So a
	// network change, and the undoing of one that nobody confirmed, comes to
	// its end, and the two never wait for each other. Reason
	// NetworkChangeInWork when True.
	ConditionWaitingForNetwork = "WaitingForNetwork"
)

// Reasons of the Blocked, WaitingForNetwork and RulesInvalid conditions
// that are no NodeUpgradeReason.
const (
	// Blocked: Ceph is not healthy, which holds every node, and the cluster
	// step.
	ReasonCephNotHealthy = "CephNotHealthy"
	// Blocked: the cluster step (the sync of a cluster patch) waits to
	// start. The message says for what; when cluster findings hold it, the
	// sync node lists them in its blockers. No node is cordoned for it, and
	// the sync node's phase stays Done: it runs the image release.
	ReasonClusterStepWaiting = "ClusterStepWaiting"
	// WaitingForNetwork: a network change holds the upgrade.
	ReasonNetworkChangeInWork = "NetworkChangeInWork"
	// RulesInvalid: a rule did not compile.
	ReasonRuleCompileError = "CompileError"
	// RulesInvalid: a rule's evaluation failed.
	ReasonRuleEvaluationError = "EvaluationError"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster
// +kubebuilder:validation:XValidation:rule="self.metadata.name == 'k4all'",message="there is one ClusterUpgrade, named k4all"
// +kubebuilder:printcolumn:name="Target",type=string,JSONPath=`.spec.targetRelease`
// +kubebuilder:printcolumn:name="Current",type=string,JSONPath=`.status.currentRelease`
// +kubebuilder:printcolumn:name="Hop",type=string,JSONPath=`.status.currentHop`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// ClusterUpgrade moves every node of the cluster to a k4all release, one hop
// of the upgrade graph at a time and one node at a time. The operator cordons
// and drains a node, then asks k4all-upgrade on it for the hop through the
// node's annotations.
type ClusterUpgrade struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ClusterUpgradeSpec   `json:"spec,omitempty"`
	Status ClusterUpgradeStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// ClusterUpgradeList contains a list of ClusterUpgrade.
type ClusterUpgradeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ClusterUpgrade `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(GroupVersion, &ClusterUpgrade{}, &ClusterUpgradeList{})
		return nil
	})
}
