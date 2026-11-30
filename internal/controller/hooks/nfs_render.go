package hooks

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The NFS StorageClasses k4all makes from spec.features.nfs.classes, for the
// csi-driver-nfs component (gpillon/k4all-operator#63).
const (
	// NFSComponent is the component of csi-driver-nfs, gate nfs.
	NFSComponent = "csi-driver-nfs"
	// nfsNamespace is where the k4all release installs it, and where the
	// hook keeps its Secrets, its state and the probe's objects.
	nfsNamespace = "csi-nfs"
	nfsDriver    = "nfs.csi.k8s.io"

	// componentLabel marks, with the NFSClassAnnotation, what the hook made.
	componentLabel = "k4all.magesgate.com/component"

	defaultVirtClassAnnotation = "storageclass.kubevirt.io/is-default-virt-class"
	cloneStrategyAnnotation    = "cdi.kubevirt.io/clone-strategy"

	// nfsSnapshotClassName is the VolumeSnapshotClass of the driver: one for
	// every server (a snapshot is a tar.gz of the folder, kept on its server).
	nfsSnapshotClassName = "nfs"

	// The secret parameters the external-provisioner passes to CreateVolume
	// and DeleteVolume: the controller mounts the share itself to make,
	// delete and clone folders, with the Secret's mountOptions (csi-driver-nfs
	// v4.13.6), and else with default options, not the class's NFS version.
	provisionerSecretName      = "csi.storage.k8s.io/provisioner-secret-name"
	provisionerSecretNamespace = "csi.storage.k8s.io/provisioner-secret-namespace"
	mountOptionsKey            = "mountOptions"
)

// The defaults of an entry, the operator's (no CRD defaults: absent means
// k4all's default, which the hook writes).
const (
	defaultNFSVersion       = "4.1"
	defaultNFSReclaim       = corev1.PersistentVolumeReclaimDelete
	defaultNFSOnDelete      = "delete"
	defaultMountPermissions = "0"
)

func nfsVersion(e k4allv1alpha1.NFSClass) string {
	if e.NFSVersion != "" {
		return e.NFSVersion
	}
	return defaultNFSVersion
}

func nfsReclaimPolicy(e k4allv1alpha1.NFSClass) corev1.PersistentVolumeReclaimPolicy {
	if e.ReclaimPolicy != "" {
		return corev1.PersistentVolumeReclaimPolicy(e.ReclaimPolicy)
	}
	return defaultNFSReclaim
}

func nfsOnDelete(e k4allv1alpha1.NFSClass) string {
	if e.OnDelete != "" {
		return e.OnDelete
	}
	return defaultNFSOnDelete
}

func nfsMountPermissions(e k4allv1alpha1.NFSClass) string {
	if e.MountPermissions != "" {
		return e.MountPermissions
	}
	return defaultMountPermissions
}

// nfsMountOptions are the class's mount options: the NFS version, hard (a
// server that goes away hangs the pods, not their writes), then the
// entry's own.
func nfsMountOptions(e k4allv1alpha1.NFSClass) []string {
	return append([]string{"nfsvers=" + nfsVersion(e), "hard"}, e.MountOptions...)
}

// nfsSecretName is the Secret with the entry's mount options for the
// controller. Fixed per entry: an options change updates the Secret, never
// the class's immutable parameters.
func nfsSecretName(class string) string {
	return class + "-mount-options"
}

// nfsParameters are the StorageClass parameters of an entry. subDir only
// when set: absent, the driver makes one folder per volume, named after its
// PersistentVolume.
func nfsParameters(e k4allv1alpha1.NFSClass) map[string]string {
	params := map[string]string{
		"server":                   e.Server,
		"share":                    e.Share,
		"onDelete":                 nfsOnDelete(e),
		"mountPermissions":         nfsMountPermissions(e),
		provisionerSecretName:      nfsSecretName(e.Name),
		provisionerSecretNamespace: nfsNamespace,
	}
	if e.SubDir != "" {
		params["subDir"] = e.SubDir
	}
	return params
}

// nfsMarks are the label and annotation of what the hook makes for entry.
func nfsMarks(entry string) (labels, annotations map[string]string) {
	return map[string]string{componentLabel: NFSComponent},
		map[string]string{k4allv1alpha1.NFSClassAnnotation: entry}
}

// isNFSObject tells whether obj carries the hook's marks for entry: the
// component label, and the entry's name in the nfs-class annotation. An
// object of an entry's name without them is someone else's.
func isNFSObject(obj metav1.Object, entry string) bool {
	return obj.GetLabels()[componentLabel] == NFSComponent &&
		obj.GetAnnotations()[k4allv1alpha1.NFSClassAnnotation] == entry
}

// nfsDescription is the class's description, as ceph-rbd has one.
func nfsDescription(e k4allv1alpha1.NFSClass) string {
	return fmt.Sprintf("NFS on %s:%s (shared: VMs can live-migrate)", e.Server, e.Share)
}

// nfsStorageClass is the StorageClass of an entry. isDefault is the
// cluster default annotation, as the handover has it now
// (classDefaults.keepsDefault). Both default annotations are always written,
// "true" or "false": k4all owns them, and one set by hand comes back.
func nfsStorageClass(e k4allv1alpha1.NFSClass, isDefault bool) *storagev1.StorageClass {
	labels, annotations := nfsMarks(e.Name)
	annotations[defaultClassAnnotation] = strconv.FormatBool(isDefault)
	annotations[defaultVirtClassAnnotation] = strconv.FormatBool(e.DefaultForVMs)
	annotations["description"] = nfsDescription(e)
	if e.CloneStrategy != "" {
		annotations[cloneStrategyAnnotation] = e.CloneStrategy
	}
	reclaim := nfsReclaimPolicy(e)
	binding := storagev1.VolumeBindingImmediate
	expand := true
	return &storagev1.StorageClass{
		TypeMeta:             metav1.TypeMeta{APIVersion: "storage.k8s.io/v1", Kind: "StorageClass"},
		ObjectMeta:           metav1.ObjectMeta{Name: e.Name, Labels: labels, Annotations: annotations},
		Provisioner:          nfsDriver,
		Parameters:           nfsParameters(e),
		ReclaimPolicy:        &reclaim,
		VolumeBindingMode:    &binding,
		AllowVolumeExpansion: &expand,
		MountOptions:         nfsMountOptions(e),
	}
}

// nfsSecret is the Secret of an entry's mount options, comma-joined, as the
// driver reads them from the provisioner secret.
func nfsSecret(e k4allv1alpha1.NFSClass) *corev1.Secret {
	labels, annotations := nfsMarks(e.Name)
	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{
			Name: nfsSecretName(e.Name), Namespace: nfsNamespace, Labels: labels, Annotations: annotations,
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{mountOptionsKey: []byte(strings.Join(nfsMountOptions(e), ","))},
	}
}

// nfsChange is what a Sync does to an entry's StorageClass.
type nfsChange string

const (
	nfsCreate   nfsChange = "create"
	nfsRecreate nfsChange = "recreate" // parameters, reclaimPolicy: immutable
	nfsPatch    nfsChange = "patch"    // mountOptions, annotations: in place
	nfsNone     nfsChange = "none"
)

// planNFSClass compares the class the cluster has (nil: none) with the one
// rendered from the entry: the defaults are rendered, so an absent field and
// its default are the same. ownsCloneStrategy tells whether k4all's apply
// owns the live class's clone-strategy annotation: only then does a class
// without one in the entry need a patch to drop it.
func planNFSClass(live, desired *storagev1.StorageClass, ownsCloneStrategy bool) nfsChange {
	if live == nil {
		return nfsCreate
	}
	reclaim := func(sc *storagev1.StorageClass) corev1.PersistentVolumeReclaimPolicy {
		if sc.ReclaimPolicy == nil {
			return corev1.PersistentVolumeReclaimDelete // the API server's default
		}
		return *sc.ReclaimPolicy
	}
	binding := func(sc *storagev1.StorageClass) storagev1.VolumeBindingMode {
		if sc.VolumeBindingMode == nil {
			return storagev1.VolumeBindingImmediate
		}
		return *sc.VolumeBindingMode
	}
	if live.Provisioner != desired.Provisioner || !maps.Equal(live.Parameters, desired.Parameters) ||
		reclaim(live) != reclaim(desired) || binding(live) != binding(desired) {
		return nfsRecreate
	}
	expand := func(sc *storagev1.StorageClass) bool {
		return sc.AllowVolumeExpansion != nil && *sc.AllowVolumeExpansion
	}
	if !slices.Equal(live.MountOptions, desired.MountOptions) || expand(live) != expand(desired) {
		return nfsPatch
	}
	for k, v := range desired.Labels {
		if live.Labels[k] != v {
			return nfsPatch
		}
	}
	for k, v := range desired.Annotations {
		if live.Annotations[k] != v {
			return nfsPatch
		}
	}
	if _, has := desired.Annotations[cloneStrategyAnnotation]; !has && ownsCloneStrategy {
		if _, live := live.Annotations[cloneStrategyAnnotation]; live {
			return nfsPatch
		}
	}
	return nfsNone
}

// nfsSecretChanged tells whether the live Secret's mount options or marks
// differ from the rendered one's.
func nfsSecretChanged(live, desired *corev1.Secret) bool {
	if string(live.Data[mountOptionsKey]) != string(desired.Data[mountOptionsKey]) {
		return true
	}
	return !isNFSObject(live, desired.Annotations[k4allv1alpha1.NFSClassAnnotation])
}

// nfsProbeHash identifies what the probe of an entry depends on: how its
// volumes are made and mounted (parameters, reclaim policy, mount options).
// Not the annotations: a new default class or virt default does not mount
// differently.
func nfsProbeHash(e k4allv1alpha1.NFSClass) string {
	raw, _ := json.Marshal(struct {
		Parameters   map[string]string `json:"parameters"`
		Reclaim      string            `json:"reclaim"`
		MountOptions []string          `json:"mountOptions"`
	}{nfsParameters(e), string(nfsReclaimPolicy(e)), nfsMountOptions(e)})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

// toApply is obj as an unstructured object for a server-side apply: no
// creationTimestamp, which the converter writes as null.
func toApply(obj runtime.Object) (*unstructured.Unstructured, error) {
	raw, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, err
	}
	u := &unstructured.Unstructured{Object: raw}
	unstructured.RemoveNestedField(u.Object, "metadata", "creationTimestamp")
	return u, nil
}

// decodeUnstructured decodes u into the typed obj.
func decodeUnstructured(u *unstructured.Unstructured, obj interface{}) error {
	return runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, obj)
}
