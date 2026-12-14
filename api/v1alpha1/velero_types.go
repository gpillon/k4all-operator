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
)

// The ClusterConfig API of Velero backups: spec.features.velero and the
// VeleroReady condition. k4all owns Velero's install (the node agent, the
// plugins, the server's defaults); the Cellar console owns everything that
// is a Velero object (storage locations, schedules, backups, restores) and
// the ConfigMaps Velero reads. Every field is optional and has no CRD
// default: absent means no Velero.

// VeleroConfig installs Velero, the backup tool, and its Cellar console
// (feature gate velero).
// +kubebuilder:validation:XValidation:rule="!has(self.defaults) || !has(self.defaults.volumeMethod) || self.defaults.volumeMethod == 'Snapshot' || !has(self.nodeAgent) || self.nodeAgent",message="volumeMethod SnapshotAndCopy and FileCopy need the node agent: set nodeAgent true, or volumeMethod Snapshot"
type VeleroConfig struct {
	// Install Velero and the Cellar console. Turning it off does not remove
	// Velero while a backup or a restore runs. Velero's CRDs stay, with the
	// objects Cellar made, and so does every backup in the storage
	// locations.
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// Run Velero's node agent on every node: it moves the data of volume
	// snapshots out of the cluster and copies files of volumes, so
	// SnapshotAndCopy and FileCopy need it. Absent: true.
	// +optional
	NodeAgent *bool `json:"nodeAgent,omitempty"`
	// What a backup gets when it does not say: the Velero server's defaults.
	// Absent: SnapshotAndCopy with the node agent (Snapshot without it), and
	// Velero's backup lifetime of 30 days.
	// +optional
	Defaults *VeleroDefaults `json:"defaults,omitempty"`
}

// VeleroDefaults are the defaults of the Velero server, for the backups
// that do not set these themselves (Cellar's backups and schedules can).
type VeleroDefaults struct {
	// How a backup keeps the data of the volumes it finds:
	//   - SnapshotAndCopy: a CSI snapshot of each volume, whose data the node
	//     agent then copies to the backup storage location (the snapshot is
	//     deleted after the copy). A real backup: it outlives the cluster.
	//   - Snapshot: a CSI snapshot of each volume, kept where the volume is.
	//     Fast, but not a backup by itself: it is lost with the storage.
	//   - FileCopy: the node agent copies the files of each mounted volume
	//     to the backup storage location, without a snapshot; for volumes
	//     whose storage has no snapshots. Not consistent at one point in
	//     time.
	//
	// A snapshot needs a VolumeSnapshotClass of the volume's CSI driver:
	// k4all makes one for TopoLVM, Ceph and NFS. SnapshotAndCopy and
	// FileCopy need the node agent. Absent: SnapshotAndCopy with the node
	// agent, Snapshot without it.
	// +optional
	// +kubebuilder:validation:Enum=SnapshotAndCopy;Snapshot;FileCopy
	VolumeMethod string `json:"volumeMethod,omitempty"`
	// How long a backup is kept before Velero deletes it, with its data
	// (e.g. 720h for 30 days, 168h for a week). Absent: Velero's 30 days.
	// +optional
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1m')",message="backupTTL is a duration of 1m or more, e.g. 720h"
	BackupTTL *metav1.Duration `json:"backupTTL,omitempty"`
}

// Values of VeleroDefaults.VolumeMethod.
const (
	// VeleroVolumeMethodSnapshotAndCopy snapshots each volume and copies the
	// snapshot's data to the storage location (Velero's
	// --default-snapshot-move-data).
	VeleroVolumeMethodSnapshotAndCopy = "SnapshotAndCopy"
	// VeleroVolumeMethodSnapshot keeps a CSI snapshot of each volume, in the
	// volume's storage.
	VeleroVolumeMethodSnapshot = "Snapshot"
	// VeleroVolumeMethodFileCopy copies the files of each volume to the
	// storage location without a snapshot (Velero's
	// --default-volumes-to-fs-backup).
	VeleroVolumeMethodFileCopy = "FileCopy"
)

// NodeAgentWanted says whether the node agent runs: yes unless nodeAgent is
// false.
func (v *VeleroConfig) NodeAgentWanted() bool {
	return v == nil || v.NodeAgent == nil || *v.NodeAgent
}

// EffectiveVolumeMethod is defaults.volumeMethod, or its default when
// absent: SnapshotAndCopy with the node agent, Snapshot without it.
func (v *VeleroConfig) EffectiveVolumeMethod() string {
	if v != nil && v.Defaults != nil && v.Defaults.VolumeMethod != "" {
		return v.Defaults.VolumeMethod
	}
	if v.NodeAgentWanted() {
		return VeleroVolumeMethodSnapshotAndCopy
	}
	return VeleroVolumeMethodSnapshot
}

// ConditionVeleroReady reports the Velero of spec.features.velero: its
// server, its node agents and the backup storage locations Cellar made.
// Absent when Velero is off and not installed.
const ConditionVeleroReady = "VeleroReady"

// Reasons of the VeleroReady condition. The first that applies wins, in this
// order; the message says what is missing and what to do.
const (
	// ReasonVeleroUninstallRefused (False): Velero is turned off (or its
	// component set to management Removed), and stays installed: its
	// uninstall is refused while Velero has work in progress. The message
	// has the refusal, with what to do.
	ReasonVeleroUninstallRefused = "UninstallRefused"
	// ReasonVeleroUninstalling (False): Velero is turned off, and its
	// uninstall waits for another component's or failed and is tried
	// again; the message has the component's.
	ReasonVeleroUninstalling = "VeleroUninstalling"
	// ReasonVeleroNotInRelease (False): the cluster's release
	// (ReleaseManifest) has no velero component: it does not ship Velero.
	ReasonVeleroNotInRelease = "NotInRelease"
	// ReasonVeleroNotManaged (False): the release's velero component has
	// management Unmanaged or Removed: k4all-operator neither installs nor
	// checks it. The message has the component's state.
	ReasonVeleroNotManaged = "NotManaged"
	// ReasonVeleroInstallFailed (False): the velero component's install or
	// upgrade failed; the message has the component's error. The operator
	// tries again with a growing wait, unless the failure waits on a person
	// (a refused downgrade or values drop).
	ReasonVeleroInstallFailed = "InstallFailed"
	// ReasonVeleroInstalling (False): the velero component is being
	// installed (set before Helm runs) or is not installed yet; the message
	// has the component's state.
	ReasonVeleroInstalling = "VeleroInstalling"
	// ReasonVeleroCheckFailed (Unknown): the operator could not read
	// Velero's objects; the message has the error.
	ReasonVeleroCheckFailed = "CheckFailed"
	// ReasonVeleroServerUnavailable (False): the Velero server Deployment
	// is missing or not available.
	ReasonVeleroServerUnavailable = "ServerUnavailable"
	// ReasonVeleroNodeAgentsNotReady (False): the node agent runs on fewer
	// nodes than it should ("ready on N of M nodes").
	ReasonVeleroNodeAgentsNotReady = "NodeAgentsNotReady"
	// ReasonVeleroNoStorageLocation (False): Velero runs, and has no backup
	// storage location yet: add one in Cellar.
	ReasonVeleroNoStorageLocation = "NoStorageLocation"
	// ReasonVeleroStorageLocationsUnavailable (False): no backup storage
	// location is Available; the message has Velero's reason for each.
	ReasonVeleroStorageLocationsUnavailable = "StorageLocationsUnavailable"
	// ReasonVeleroSomeStorageLocationsUnavailable (True): backups can be
	// made, to the locations that are Available; the message names the
	// others.
	ReasonVeleroSomeStorageLocationsUnavailable = "SomeStorageLocationsUnavailable"
	// ReasonVeleroReady (True): the server runs, the node agents are ready,
	// and every backup storage location is Available.
	ReasonVeleroReady = "Ready"
)
