package hooks

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The Rook objects k4all creates, as the multi-node lab runs them
// (fcos-k8s ai/hangar/lab/06-rook).
const (
	rookNamespace      = "rook-ceph"
	cephClusterName    = "rook-ceph"
	cephAPIVersion     = "ceph.rook.io/v1"
	cephClusterKind    = "CephCluster"
	cephBlockPoolKind  = "CephBlockPool"
	cephFilesystemKind = "CephFilesystem"
	cephDataDirOnHosts = "/var/lib/rook"
	// crashDaysToRetain is how long the crash collector keeps a dump.
	crashDaysToRetain = 30
)

// cephClusterObject is the CephCluster k4all creates: the counts of the
// plan, the OSD devices of the settings, only aes256k cephx keys
// (CVE-2025-30156; the lab's 12 keys all moved to aes256k with HEALTH_OK),
// and no mgr module list: Rook 1.21 disables the "rook" module on Ceph 20
// whatever the list says.
func cephClusterObject(plan rookPlan, settings RookSettings, image string) *unstructured.Unstructured {
	resources := func(cpu, memory, limit string) map[string]interface{} {
		return map[string]interface{}{
			"requests": map[string]interface{}{"cpu": cpu, "memory": memory},
			"limits":   map[string]interface{}{"memory": limit},
		}
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": cephAPIVersion,
		"kind":       cephClusterKind,
		"metadata":   map[string]interface{}{"name": cephClusterName, "namespace": rookNamespace},
		"spec": map[string]interface{}{
			"cephVersion":     map[string]interface{}{"image": image},
			"dataDirHostPath": cephDataDirOnHosts,
			"mon": map[string]interface{}{
				"count":                int64(plan.Mons),
				"allowMultiplePerNode": false,
			},
			"mgr": map[string]interface{}{"count": int64(plan.Mgrs)},
			"security": map[string]interface{}{
				"cephx": map[string]interface{}{"allowedCiphers": []interface{}{"aes256k"}},
			},
			"dashboard":      map[string]interface{}{"enabled": true, "ssl": false},
			"crashCollector": map[string]interface{}{"disable": false, "daysToRetain": int64(crashDaysToRetain)},
			"monitoring":     map[string]interface{}{"enabled": false},
			"storage":        cephStorage(settings),
			"resources": map[string]interface{}{
				"mon": resources("100m", "512Mi", "1Gi"),
				"mgr": resources("100m", "512Mi", "1Gi"),
				"osd": resources("200m", "1Gi", "2Gi"),
			},
			"priorityClassNames": map[string]interface{}{
				"mon": "system-node-critical",
				"osd": "system-node-critical",
				"mgr": "system-cluster-critical",
			},
			"disruptionManagement": map[string]interface{}{"managePodBudgets": true},
		},
	}}
}

// cephStorage is the CephCluster's spec.storage: every blank device of
// every node, the devices matching DeviceFilter, or only the devices of the
// named nodes, one OSD each (Rook's limit for logical volumes; k4all sets no
// encryption, which they cannot have either).
func cephStorage(settings RookSettings) map[string]interface{} {
	if len(settings.Nodes) > 0 {
		nodes := make([]interface{}, 0, len(settings.Nodes))
		for _, node := range settings.Nodes {
			devices := make([]interface{}, 0, len(node.Devices))
			for _, device := range node.Devices {
				devices = append(devices, map[string]interface{}{"name": device})
			}
			nodes = append(nodes, map[string]interface{}{"name": node.Name, "devices": devices})
		}
		return map[string]interface{}{
			"useAllNodes":   false,
			"useAllDevices": false,
			"config":        map[string]interface{}{"osdsPerDevice": "1"},
			"nodes":         nodes,
		}
	}
	storage := map[string]interface{}{
		"useAllNodes":   true,
		"useAllDevices": settings.DeviceFilter == "",
	}
	if settings.DeviceFilter != "" {
		storage["deviceFilter"] = settings.DeviceFilter
	}
	return storage
}

// The pool and classes VMs use on Ceph.
const (
	cephPoolName          = "vm-pool"
	cephStorageClassName  = "ceph-rbd"
	cephSnapshotClassName = "ceph-rbd-snapshot"
	cephRBDDriver         = "rook-ceph.rbd.csi.ceph.com"

	snapshotAPIVersion = "snapshot.storage.k8s.io/v1"
	snapshotClassKind  = "VolumeSnapshotClass"

	// The CSI secrets Rook creates in its namespace for the RBD driver.
	rbdProvisionerSecret = "rook-csi-rbd-provisioner"
	rbdNodeSecret        = "rook-csi-rbd-node"
)

// cephBlockPoolObject is vm-pool: the plan's replicas, one per host. Rook
// refuses a single replica unless requireSafeReplicaSize is off.
func cephBlockPoolObject(plan rookPlan) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": cephAPIVersion,
		"kind":       cephBlockPoolKind,
		"metadata":   map[string]interface{}{"name": cephPoolName, "namespace": rookNamespace},
		"spec": map[string]interface{}{
			"failureDomain": "host",
			"replicated": map[string]interface{}{
				"size":                   int64(plan.PoolSize),
				"requireSafeReplicaSize": plan.PoolSize > 1,
			},
			"parameters": map[string]interface{}{"compression_mode": "none"},
		},
	}}
}

// cephStorageClass is ceph-rbd, on vm-pool. Block volumes of RBD can be
// shared (RWX Block), so VMs on it live-migrate. The image features are all
// those the kernel's RBD client maps since Linux 5.4; rxbounce avoids the
// CRC errors of guests that rewrite a buffer in flight (Windows). Its
// description carries the plan's warning, where the consoles show it.
func cephStorageClass(plan rookPlan) *storagev1.StorageClass {
	replicas := fmt.Sprintf("%d replicas across hosts", plan.PoolSize)
	if plan.PoolSize == 1 {
		replicas = "a single replica"
	}
	description := "Ceph RBD, " + replicas + " (shared: VMs can live-migrate)"
	if plan.Warning != "" {
		description += ". Warning: " + plan.Warning
	}
	expand := true
	reclaim := corev1.PersistentVolumeReclaimDelete
	binding := storagev1.VolumeBindingImmediate
	secrets := map[string]string{
		"provisioner":        rbdProvisionerSecret,
		"controller-expand":  rbdProvisionerSecret,
		"controller-publish": rbdProvisionerSecret,
		"controller-modify":  rbdProvisionerSecret,
		"node-stage":         rbdNodeSecret,
		"node-publish":       rbdNodeSecret,
	}
	params := map[string]string{
		"clusterID":                 rookNamespace,
		"pool":                      cephPoolName,
		"imageFormat":               "2",
		"imageFeatures":             "layering,deep-flatten,exclusive-lock,object-map,fast-diff",
		"mounter":                   "rbd",
		"mapOptions":                "krbd:rxbounce",
		"csi.storage.k8s.io/fstype": "ext4",
	}
	for use, secret := range secrets {
		params["csi.storage.k8s.io/"+use+"-secret-name"] = secret
		params["csi.storage.k8s.io/"+use+"-secret-namespace"] = rookNamespace
	}
	return &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{
			Name:        cephStorageClassName,
			Annotations: map[string]string{"description": description},
		},
		Provisioner:          cephRBDDriver,
		Parameters:           params,
		AllowVolumeExpansion: &expand,
		ReclaimPolicy:        &reclaim,
		VolumeBindingMode:    &binding,
	}
}

// cephSnapshotClass is the VolumeSnapshotClass of ceph-rbd, labelled as the
// one Velero takes for the driver (gpillon/k4all#134; one an earlier
// operator created keeps the labels it has: Cellar marks it).
func cephSnapshotClass() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": snapshotAPIVersion,
		"kind":       snapshotClassKind,
		"metadata":   map[string]interface{}{"name": cephSnapshotClassName, "labels": veleroSnapshotClassLabels(nil)},
		"driver":     cephRBDDriver,
		"parameters": map[string]interface{}{
			"clusterID": rookNamespace,
			"csi.storage.k8s.io/snapshotter-secret-name":      rbdProvisionerSecret,
			"csi.storage.k8s.io/snapshotter-secret-namespace": rookNamespace,
		},
		"deletionPolicy": "Delete",
	}}
}

// cephStorageProfile is CDI's StorageProfile of ceph-rbd: VM disks default
// to its first set, shared block volumes (RWX Block), which live migration
// needs. The second, RWO Filesystem, is for KubeVirt's persistent VM state
// (EFI, TPM) on a vmStateStorageClass ceph-rbd: KubeVirt creates it as a
// Filesystem volume, with an access mode of the profile's Filesystem sets,
// and without one the VM never starts. RBD has no RWX Filesystem; on RWO
// KubeVirt copies the state when the VM migrates.
func cephStorageProfile() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": storageProfileAPIVersion,
		"kind":       storageProfileKind,
		"metadata":   map[string]interface{}{"name": cephStorageClassName},
		"spec": map[string]interface{}{
			"claimPropertySets": []interface{}{
				map[string]interface{}{
					"accessModes": []interface{}{"ReadWriteMany"},
					"volumeMode":  "Block",
				},
				map[string]interface{}{
					"accessModes": []interface{}{"ReadWriteOnce"},
					"volumeMode":  "Filesystem",
				},
			},
		},
	}}
}

// The .mgr pool, which Ceph creates with 3 replicas (min_size 2) on the
// default host rule: on one or two hosts its placement group stays
// undersized+peered, the mgr modules cannot write to it, and
// PG_AVAILABILITY and PG_DEGRADED show for ever. Rook manages it as the
// CephBlockPool builtin-mgr.
const (
	cephMgrPoolName = "builtin-mgr"
	cephMgrPool     = ".mgr"
)

// mgrPoolNeeded tells whether the plan needs builtin-mgr: below 3
// replicas, the hosts cannot hold Ceph's 3 copies of .mgr.
func mgrPoolNeeded(plan rookPlan) bool { return plan.PoolSize < cephMinNodes }

// cephMgrPoolObject is builtin-mgr: .mgr with the plan's replicas, one per
// host, allowed below Rook's safe size.
func cephMgrPoolObject(plan rookPlan) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": cephAPIVersion,
		"kind":       cephBlockPoolKind,
		"metadata":   map[string]interface{}{"name": cephMgrPoolName, "namespace": rookNamespace},
		"spec": map[string]interface{}{
			"name":          cephMgrPool,
			"failureDomain": "host",
			"replicated": map[string]interface{}{
				"size":                   int64(plan.PoolSize),
				"requireSafeReplicaSize": false,
			},
		},
	}}
}

// The CephFS filesystem and its classes: shared files (RWX Filesystem) next
// to ceph-rbd's shared blocks.
const (
	cephFSName              = "cephfs"
	cephFSDataPool          = "data0"
	cephFSStorageClassName  = "ceph-cephfs"
	cephFSSnapshotClassName = "ceph-cephfs-snapshot"
	cephFSDriver            = "rook-ceph.cephfs.csi.ceph.com"

	// The CSI secrets Rook creates in its namespace for the CephFS driver.
	cephFSProvisionerSecret = "rook-csi-cephfs-provisioner"
	cephFSNodeSecret        = "rook-csi-cephfs-node"
)

// cephFilesystemObject is the CephFS filesystem cephfs: a metadata pool and
// a data pool data0, replicated as vm-pool, kept when the CephFilesystem is
// deleted (preserveFilesystemOnDelete); one active MDS and a standby-replay
// one, whose cache Rook sizes from the 1Gi memory limit, on two nodes when
// it can (mdsAntiAffinity).
func cephFilesystemObject(plan rookPlan) *unstructured.Unstructured {
	pool := func() map[string]interface{} {
		return map[string]interface{}{
			"failureDomain": "host",
			"replicated": map[string]interface{}{
				"size":                   int64(plan.PoolSize),
				"requireSafeReplicaSize": plan.PoolSize > 1,
			},
			"parameters": map[string]interface{}{"compression_mode": "none"},
		}
	}
	data := pool()
	data["name"] = cephFSDataPool
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": cephAPIVersion,
		"kind":       cephFilesystemKind,
		"metadata":   map[string]interface{}{"name": cephFSName, "namespace": rookNamespace},
		"spec": map[string]interface{}{
			"metadataPool":               pool(),
			"dataPools":                  []interface{}{data},
			"preserveFilesystemOnDelete": true,
			"metadataServer": map[string]interface{}{
				"activeCount":       int64(1),
				"activeStandby":     true,
				"priorityClassName": "system-cluster-critical",
				"resources": map[string]interface{}{
					"requests": map[string]interface{}{"cpu": "100m", "memory": "512Mi"},
					"limits":   map[string]interface{}{"memory": "1Gi"},
				},
				"placement": map[string]interface{}{"podAntiAffinity": mdsAntiAffinity()},
			},
		},
	}}
}

// mdsAntiAffinity keeps the MDS of cephfs on different nodes, preferred and
// never required: Rook adds none, and both on one node go down together; a
// single node still runs both. The seed is create-only: a filesystem made
// before keeps its placement, and its MDS do not restart.
func mdsAntiAffinity() map[string]interface{} {
	return map[string]interface{}{
		"preferredDuringSchedulingIgnoredDuringExecution": []interface{}{
			map[string]interface{}{
				"weight": int64(100),
				"podAffinityTerm": map[string]interface{}{
					"labelSelector": map[string]interface{}{
						"matchLabels": map[string]interface{}{"app": "rook-ceph-mds", "rook_file_system": cephFSName},
					},
					"topologyKey": corev1.LabelHostname,
				},
			},
		},
	}
}

// cephFSStorageClass is ceph-cephfs, on cephfs's data pool, with the kernel
// client: its mounts outlive a restart of the CSI node plugin (ceph-fuse's
// do not). Every pod gets its own SELinux categories, and CephFS keeps the
// labels a pod writes: pods that share a volume need the same
// seLinuxOptions.level, which its description says, where the consoles
// show it, with the plan's warning.
func cephFSStorageClass(plan rookPlan) *storagev1.StorageClass {
	description := "CephFS, shared files (RWX); pods that share a volume need the same SELinux level"
	if plan.Warning != "" {
		description += ". Warning: " + plan.Warning
	}
	expand := true
	reclaim := corev1.PersistentVolumeReclaimDelete
	binding := storagev1.VolumeBindingImmediate
	params := map[string]string{
		"clusterID": rookNamespace,
		"fsName":    cephFSName,
		"pool":      cephFSName + "-" + cephFSDataPool,
		"mounter":   "kernel",
	}
	for use, secret := range map[string]string{
		"provisioner":        cephFSProvisionerSecret,
		"controller-expand":  cephFSProvisionerSecret,
		"controller-publish": cephFSProvisionerSecret,
		"node-stage":         cephFSNodeSecret,
	} {
		params["csi.storage.k8s.io/"+use+"-secret-name"] = secret
		params["csi.storage.k8s.io/"+use+"-secret-namespace"] = rookNamespace
	}
	return &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{
			Name:        cephFSStorageClassName,
			Annotations: map[string]string{"description": description},
		},
		Provisioner:          cephFSDriver,
		Parameters:           params,
		AllowVolumeExpansion: &expand,
		ReclaimPolicy:        &reclaim,
		VolumeBindingMode:    &binding,
	}
}

// cephFSSnapshotClass is the VolumeSnapshotClass of ceph-cephfs, labelled
// for Velero as cephSnapshotClass.
func cephFSSnapshotClass() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": snapshotAPIVersion,
		"kind":       snapshotClassKind,
		"metadata":   map[string]interface{}{"name": cephFSSnapshotClassName, "labels": veleroSnapshotClassLabels(nil)},
		"driver":     cephFSDriver,
		"parameters": map[string]interface{}{
			"clusterID": rookNamespace,
			"csi.storage.k8s.io/snapshotter-secret-name":      cephFSProvisionerSecret,
			"csi.storage.k8s.io/snapshotter-secret-namespace": rookNamespace,
		},
		"deletionPolicy": "Delete",
	}}
}
