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

// The ClusterConfig API of NFS StorageClasses (k4all v2.7.2,
// gpillon/k4all-operator#63): spec.features.nfs, spec.storage and
// status.features.nfs. Every field is optional and has no CRD default:
// absent means no NFS, and TopoLVM stays the default StorageClass. The
// defaults of an entry come from the operator.

// NFSConfig is the external NFS servers k4all makes StorageClasses for,
// with the csi-driver-nfs component (feature gate nfs).
// +kubebuilder:validation:XValidation:rule="!has(self.classes) || self.classes.filter(c, has(c.defaultForVMs) && c.defaultForVMs).size() <= 1",message="at most one class can be defaultForVMs"
type NFSConfig struct {
	// Install csi-driver-nfs and make a StorageClass for each entry of
	// classes. Turning it off does not remove the driver while a
	// PersistentVolume or a VolumeSnapshotContent of nfs.csi.k8s.io exists.
	// +optional
	Enabled bool `json:"enabled,omitempty"`
	// One StorageClass per entry, named after it. Removing an entry deletes
	// its StorageClass; its volumes keep working.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=32
	Classes []NFSClass `json:"classes,omitempty"`
}

// NFSClass is one StorageClass on one NFS export. server and share cannot
// change: volumes keep the export they were made on, so a new export is a
// new entry.
// +kubebuilder:validation:XValidation:rule="self.server == oldSelf.server && self.share == oldSelf.share",message="server and share cannot change: add a new entry"
type NFSClass struct {
	// The StorageClass name, a DNS-1123 label. Not topolvm-provisioner,
	// ceph-rbd or ceph-cephfs, k4all's other classes.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="!(self in ['topolvm-provisioner', 'ceph-rbd', 'ceph-cephfs'])",message="topolvm-provisioner, ceph-rbd and ceph-cephfs are k4all's other classes"
	Name string `json:"name"`
	// The server: an IP address or a name the nodes resolve. It cannot
	// change.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[^\s]+$`
	Server string `json:"server"`
	// The export path on the server, from /. It cannot change.
	// +kubebuilder:validation:MaxLength=1024
	// +kubebuilder:validation:Pattern=`^/`
	Share string `json:"share"`
	// The NFS version of the mounts. Absent: 4.1, whose files are nfs_t and
	// shared by pods of any SELinux level; 4.2 against a server that exports
	// SELinux labels breaks volumes shared by several pods (the probe says
	// so). A change applies to new volumes only.
	// +optional
	// +kubebuilder:validation:Enum="4.1";"4.2";"4.0"
	NFSVersion string `json:"nfsVersion,omitempty"`
	// Extra mount options, one per item (no comma), after nfsvers= and
	// hard. Not nfsvers= or vers= (nfsVersion sets it), sec=krb5*, or
	// context=. A change applies to new volumes only.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=256
	// +kubebuilder:validation:XValidation:rule="self.all(o, !o.contains(','))",message="one mount option per item: no comma"
	// +kubebuilder:validation:XValidation:rule="self.all(o, !o.startsWith('nfsvers=') && !o.startsWith('vers='))",message="nfsvers= and vers= are set by nfsVersion"
	// +kubebuilder:validation:XValidation:rule="self.all(o, !(o.startsWith('sec=') && o.contains('krb5')))",message="Kerberos (sec=krb5, krb5i, krb5p) is not supported"
	// +kubebuilder:validation:XValidation:rule="self.all(o, !o.startsWith('context='))",message="context= is not supported"
	MountOptions []string `json:"mountOptions,omitempty"`
	// The folder of each volume under the share, from
	// ${pvc.metadata.namespace}, ${pvc.metadata.name} and
	// ${pv.metadata.name}; it must hold ${pv.metadata.name}, or both pvc
	// fields. Absent: the driver's, one folder per volume named after its
	// PersistentVolume. A change recreates the StorageClass, for new volumes.
	// +optional
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:XValidation:rule="!self.replace('${pvc.metadata.namespace}', '').replace('${pvc.metadata.name}', '').replace('${pv.metadata.name}', '').contains('${')",message="subDir knows only ${pvc.metadata.namespace}, ${pvc.metadata.name} and ${pv.metadata.name}"
	// +kubebuilder:validation:XValidation:rule="self.contains('${pv.metadata.name}') || (self.contains('${pvc.metadata.namespace}') && self.contains('${pvc.metadata.name}'))",message="subDir must hold ${pv.metadata.name}, or both ${pvc.metadata.namespace} and ${pvc.metadata.name}: one folder per volume"
	SubDir string `json:"subDir,omitempty"`
	// The reclaim policy of the PersistentVolumes. Absent: Delete. A change
	// recreates the StorageClass, for new volumes.
	// +optional
	// +kubebuilder:validation:Enum=Delete;Retain
	ReclaimPolicy string `json:"reclaimPolicy,omitempty"`
	// What the driver does with a deleted volume's folder: delete it,
	// retain it, or archive it (renamed archived-<folder>). Absent: delete.
	// A change recreates the StorageClass, for new volumes.
	// +optional
	// +kubebuilder:validation:Enum=delete;retain;archive
	OnDelete string `json:"onDelete,omitempty"`
	// The mode of a new volume's folder, in octal; "0" leaves it as the
	// server creates it. Absent: "0". A change recreates the StorageClass,
	// for new volumes.
	// +optional
	// +kubebuilder:validation:Pattern=`^[0-7]{1,4}$`
	MountPermissions string `json:"mountPermissions,omitempty"`
	// The default StorageClass of VM disks (KubeVirt's
	// storageclass.kubevirt.io/is-default-virt-class). At most one entry.
	// +optional
	DefaultForVMs bool `json:"defaultForVMs,omitempty"`
	// CDI's clone strategy for the class (its cdi.kubevirt.io/clone-strategy
	// annotation): copy or csi-clone. Absent or empty: CDI's choice.
	// +optional
	// +kubebuilder:validation:Enum="";copy;csi-clone
	CloneStrategy string `json:"cloneStrategy,omitempty"`
}

// StorageConfig is the cluster's storage settings.
type StorageConfig struct {
	// The cluster's default StorageClass: topolvm-provisioner, ceph-rbd, or
	// the name of a spec.features.nfs.classes entry (so that entry cannot be
	// removed while it is the default). Absent or empty: topolvm-provisioner.
	// The new default is annotated before the old one loses its annotation:
	// the cluster is never without a default. A class that does not exist
	// yet (ceph-rbd before Rook makes it) leaves the default where it is
	// until it does.
	// +optional
	// +kubebuilder:validation:MaxLength=63
	DefaultClass string `json:"defaultClass,omitempty"`
}

// NFSStatus is what the operator sees of the NFS classes.
type NFSStatus struct {
	// One entry per spec.features.nfs.classes entry, and per removed entry
	// whose PersistentVolumes still exist.
	// +optional
	// +listType=map
	// +listMapKey=name
	Classes []NFSClassStatus `json:"classes,omitempty"`
}

// NFSClassStatus is the state of one NFS class.
type NFSClassStatus struct {
	// The entry's name.
	Name string `json:"name"`
	// The StorageClass k4all made for the entry; "" while there is none
	// (not made yet, deleted with the entry, or skipped: a StorageClass of
	// that name k4all did not make).
	// +optional
	StorageClass string `json:"storageClass"`
	// false: the entry was removed from spec, and its PersistentVolumes
	// still exist.
	// +optional
	InSpec bool `json:"inSpec"`
	// The PersistentVolumes of the class (spec.storageClassName), the
	// probe's own left out.
	// +optional
	PersistentVolumes int32 `json:"persistentVolumes"`
	// Of those, the ones provisioned with other mountOptions than the class
	// has now: an option change applies to new volumes only.
	// +optional
	PersistentVolumesOtherOptions int32 `json:"persistentVolumesOtherOptions"`
	// The last probe of the server through the class. Absent: none ran yet.
	// +optional
	Probe *NFSProbeStatus `json:"probe,omitempty"`
}

// Values of NFSProbeStatus.Owners.
const (
	// NFSOwnersNumeric: a chown to 4242:4243 worked and reads back so, on
	// every node: what k4all needs.
	NFSOwnersNumeric = "numeric"
	// NFSOwnersNames: the server maps NFSv4 owners to names, and refuses the
	// numeric owners the client sends (EINVAL), or reads them back as nobody.
	NFSOwnersNames = "names"
	// NFSOwnersSquashed: root is squashed (EPERM, the file belongs to
	// 65534): apps running as root cannot chown, and owners are lost.
	NFSOwnersSquashed = "squashed"
	// NFSOwnersBroken: anything else; the message names the step and the
	// error.
	NFSOwnersBroken = "broken"
)

// NFSProbeStatus is the result of a probe of an NFS class: a TCP connect to
// the server's port 2049 from the operator, then a volume of the class and
// two unprivileged pods on two nodes (one on a single node) that chown a
// file to 4242:4243 and read it back. While a probe runs, owners is empty
// and message says what it waits for.
type NFSProbeStatus struct {
	// The operator reached the server's port 2049. false: no volume was
	// made, and owners is empty.
	// +optional
	Reachable bool `json:"reachable"`
	// How the server keeps owners: numeric, names, squashed or broken.
	// Empty while the probe runs, and when the server was not reachable.
	// +optional
	// +kubebuilder:validation:Enum=numeric;names;squashed;broken
	Owners string `json:"owners,omitempty"`
	// The server exports SELinux labels (NFSv4.2 on an export with
	// security_label): the file's context is not nfs_t. Volumes shared by
	// several pods break there; use NFS 4.1.
	// +optional
	LabeledNFS bool `json:"labeledNFS"`
	// When the probe ended; while it runs, when it started.
	// +optional
	At metav1.Time `json:"at,omitempty"`
	// What went wrong, or what a running probe waits for; empty when owners
	// is numeric and nothing failed.
	// +optional
	Message string `json:"message,omitempty"`
}

// Annotations and labels of NFS.
const (
	// NFSProbeAnnotation, set on the ClusterConfig by the k4all addon (or
	// kubectl) to entry names separated by commas, asks for a new probe of
	// those classes. The operator removes it once their probes have started.
	// A class whose probe runs already, for the same settings, keeps it.
	NFSProbeAnnotation = "k4all.magesgate.com/nfs-probe"
	// NFSProbeLabel, on the probe's PersistentVolumeClaim and pods, names
	// the class they probe.
	NFSProbeLabel = "k4all.magesgate.com/nfs-probe"
	// NFSClassAnnotation, on the StorageClass and the Secret k4all makes for
	// an entry, names the entry. With the label
	// k4all.magesgate.com/component: csi-driver-nfs it marks them as
	// k4all's: consoles show them read-only.
	NFSClassAnnotation = "k4all.magesgate.com/nfs-class"
)
