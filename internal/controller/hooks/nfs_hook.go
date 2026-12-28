package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// +kubebuilder:rbac:groups="",resources=persistentvolumes,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=events,verbs=get;list
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshotclasses,verbs=get;list;create
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshotcontents,verbs=list
// +kubebuilder:rbac:groups=cdi.kubevirt.io,resources=storageprofiles,verbs=get;list;patch

// NFSHook makes the StorageClasses of spec.features.nfs.classes for the
// csi-driver-nfs component: one class and one mount-options Secret per
// entry (server-side apply as k4all-operator, which owns every field), the
// VolumeSnapshotClass nfs (created once, then the admins'), the probe of each
// server through its class (nfs_probe.go), and its part of the default-class
// handover (default_class.go). The driver is not uninstalled while a volume
// or a snapshot of it exists.
type NFSHook struct {
	BaseHook
	client client.Client
	log    logr.Logger
	now    func() time.Time
	// dial opens the probe's TCP connection to a server's port 2049.
	dial func(ctx context.Context, network, address string) (net.Conn, error)
	// toolsImage is the image of the probe's pods.
	toolsImage string
}

// DefaultToolsImage is the operator's --tools-image default. The Deployment
// (config/manager/manager.yaml) names it too, so that whoever mirrors the
// images of a release finds it there. Pinned by the digest of the multi-arch
// index, the tag for readers; tools/Dockerfile says what is in it, and
// .github/workflows/build-tool-container.yml makes the next one.
const DefaultToolsImage = "ghcr.io/gpillon/k4all-tools:v1@sha256:61b283acf6c4b7d355c6ab796cf25d1dbb385a12b86173e25fc6e0b970e5ccf6"

func NewNFSHook(c client.Client, log logr.Logger) *NFSHook {
	return &NFSHook{
		client:     c,
		log:        log,
		now:        time.Now,
		dial:       (&net.Dialer{Timeout: nfsDialTimeout}).DialContext,
		toolsImage: DefaultToolsImage,
	}
}

// nfsEntries are the classes of the ClusterConfig, none without NFS.
func nfsEntries(config k4allv1alpha1.ClusterConfigSpec) []k4allv1alpha1.NFSClass {
	if config.Features.NFS == nil {
		return nil
	}
	return config.Features.NFS.Classes
}

// Sync makes the cluster's NFS classes what the ClusterConfig says. The
// reconciler runs it after every apply of csi-driver-nfs and at every
// reconcile:
//   - each entry's Secret, then its StorageClass: created, patched in place
//     (mountOptions, annotations), or recreated when an immutable field
//     changes (parameters, reclaimPolicy), its CDI StorageProfile saved
//     first and put back after. The class spec.storage.defaultClass names
//     goes first, so the default it takes is there before the others give
//     theirs up. A class or Secret of an entry's name that k4all did not
//     make is never taken over: the entry is skipped, and the error says
//     why;
//   - the classes and Secrets of removed entries are deleted, k4all's only;
//   - the VolumeSnapshotClass nfs, once the snapshot API is served;
//   - the probes (syncProbes).
func (h *NFSHook) Sync(ctx context.Context, _ k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) (time.Duration, error) {
	entries := nfsEntries(config)
	target := defaultClassTarget(config)
	state, err := h.readState(ctx)
	if err != nil {
		return 0, err
	}
	d, err := readClassDefaults(ctx, h.client)
	if err != nil {
		return 0, err
	}

	ordered := slices.Clone(entries)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Name == target && ordered[j].Name != target })
	var problems []string
	var after time.Duration
	var synced []k4allv1alpha1.NFSClass
	for _, e := range ordered {
		changedDefault, err := h.syncEntry(ctx, e, d.keepsDefault(e.Name, target))
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		synced = append(synced, e)
		if changedDefault {
			after = sooner(after, defaultClassRecheck)
			if d, err = readClassDefaults(ctx, h.client); err != nil {
				return after, err
			}
		}
		if e.Name != target && d.isDefault[e.Name] {
			// Kept as a default until the target is one.
			after = sooner(after, defaultClassWait)
		}
	}
	kept, err := h.deleteRemoved(ctx, entries, d, target)
	if err != nil {
		problems = append(problems, err.Error())
	}
	if kept {
		after = sooner(after, defaultClassWait)
	}
	for _, e := range synced {
		wait, err := h.profileKeeper(e.Name).restore(ctx)
		after = sooner(after, wait)
		if err != nil {
			problems = append(problems, err.Error())
		}
	}
	if err := h.seedSnapshotClass(ctx, state); err != nil {
		problems = append(problems, err.Error())
	}
	wait, err := h.syncProbes(ctx, synced, entries, state)
	after = sooner(after, wait)
	if err != nil {
		problems = append(problems, err.Error())
	}
	if len(problems) > 0 {
		return after, errors.New(strings.Join(problems, "; "))
	}
	return after, nil
}

// defaultClassWait is how soon the hook looks again while one of its classes
// stays a default only until the target is one.
const defaultClassWait = 30 * time.Second

// errNotOurs says why an entry is skipped.
func errNotOurs(kind, name, entry string) error {
	return fmt.Errorf("%s %s exists and k4all did not make it: entry %s is skipped "+
		"(delete that %s, or give the entry another name)", kind, name, entry, kind)
}

// syncEntry writes an entry's Secret and StorageClass, and tells whether the
// class's default annotation changed.
func (h *NFSHook) syncEntry(ctx context.Context, e k4allv1alpha1.NFSClass, isDefault bool) (bool, error) {
	liveU, err := getUnstructured(ctx, h.client, "storage.k8s.io/v1", "StorageClass", "", e.Name)
	if err != nil {
		return false, err
	}
	if liveU != nil && !isNFSObject(liveU, e.Name) {
		return false, errNotOurs("StorageClass", e.Name, e.Name)
	}
	if err := h.syncSecret(ctx, e); err != nil {
		return false, err
	}

	desired := nfsStorageClass(e, isDefault)
	var live *storagev1.StorageClass
	ownsClone := false
	if liveU != nil {
		live = &storagev1.StorageClass{}
		if err := decodeUnstructured(liveU, live); err != nil {
			return false, fmt.Errorf("decode the StorageClass %s: %w", e.Name, err)
		}
		ownsClone = appliedField(liveU, ownedFieldManager, "f:metadata", "f:annotations", "f:"+cloneStrategyAnnotation)
	}
	change := planNFSClass(live, desired, ownsClone)
	switch change {
	case nfsNone:
		return false, nil
	case nfsRecreate:
		if err := h.profileKeeper(e.Name).save(ctx); err != nil {
			return false, err
		}
		h.log.Info("recreating the StorageClass: its parameters and reclaimPolicy are immutable",
			"storageClass", e.Name)
		uid := live.UID
		err := h.client.Delete(ctx, live, client.Preconditions{UID: &uid})
		if err != nil && !apierrors.IsNotFound(err) {
			return false, fmt.Errorf("delete StorageClass %s to recreate it: %w", e.Name, err)
		}
	}
	if err := h.apply(ctx, desired); err != nil {
		return false, fmt.Errorf("apply StorageClass %s: %w", e.Name, err)
	}
	h.log.Info("StorageClass applied", "storageClass", e.Name, "change", string(change))
	wasDefault := live != nil && live.Annotations[defaultClassAnnotation] == annotationTrue
	return wasDefault != isDefault, nil
}

// syncSecret writes the entry's mount-options Secret, before its class: the
// class names it for the controller.
func (h *NFSHook) syncSecret(ctx context.Context, e k4allv1alpha1.NFSClass) error {
	desired := nfsSecret(e)
	liveU, err := getUnstructured(ctx, h.client, "v1", "Secret", nfsNamespace, desired.Name)
	if err != nil {
		return err
	}
	if liveU != nil {
		if !isNFSObject(liveU, e.Name) {
			return errNotOurs("Secret", nfsNamespace+"/"+desired.Name, e.Name)
		}
		live := &corev1.Secret{}
		if err := decodeUnstructured(liveU, live); err != nil {
			return fmt.Errorf("decode the Secret %s/%s: %w", nfsNamespace, desired.Name, err)
		}
		if !nfsSecretChanged(live, desired) {
			return nil
		}
	}
	if err := h.apply(ctx, desired); err != nil {
		return fmt.Errorf("apply Secret %s/%s: %w", nfsNamespace, desired.Name, err)
	}
	return nil
}

// apply server-side applies obj as k4all-operator, taking back any field
// someone else changed.
func (h *NFSHook) apply(ctx context.Context, obj client.Object) error {
	u, err := toApply(obj)
	if err != nil {
		return err
	}
	return h.client.Apply(ctx, client.ApplyConfigurationFromUnstructured(u),
		client.FieldOwner(ownedFieldManager), client.ForceOwnership)
}

// deleteRemoved deletes the StorageClasses and Secrets k4all made for
// entries no longer in the ClusterConfig, with their saved StorageProfile.
// Their volumes keep working: mounts and deletes use the PV's volumeHandle.
// A class that is still a default waits until the target is one (kept):
// the entry and the default may go in the same change.
func (h *NFSHook) deleteRemoved(ctx context.Context, entries []k4allv1alpha1.NFSClass,
	d classDefaults, target string) (kept bool, err error) {
	inSpec := map[string]bool{}
	for _, e := range entries {
		inSpec[e.Name] = true
	}
	err = h.deleteMarked(ctx, func(entry string) bool {
		if inSpec[entry] {
			return false
		}
		if d.isDefault[entry] && !d.targetReady(target) {
			kept = true
			return false
		}
		return true
	})
	return kept, err
}

// deleteMarked deletes the StorageClasses, Secrets and saved StorageProfile
// ConfigMaps that carry the hook's marks for an entry gone says yes to.
func (h *NFSHook) deleteMarked(ctx context.Context, gone func(entry string) bool) error {
	for _, kind := range []struct{ apiVersion, kind, namespace string }{
		{"storage.k8s.io/v1", "StorageClass", ""},
		{"v1", "Secret", nfsNamespace},
		{"v1", "ConfigMap", nfsNamespace},
	} {
		items, err := listMarked(ctx, h.client, kind.apiVersion, kind.kind, kind.namespace)
		if err != nil {
			return err
		}
		for i := range items {
			obj := &items[i]
			entry := obj.GetAnnotations()[k4allv1alpha1.NFSClassAnnotation]
			if entry == "" || !gone(entry) {
				continue
			}
			if kind.kind == "StorageClass" && obj.GetName() != entry {
				continue
			}
			if err := h.client.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
				return fmt.Errorf("delete %s %s: %w", kind.kind, obj.GetName(), err)
			}
			h.log.Info("deleted: its entry is gone", "kind", kind.kind, "name", obj.GetName(), "entry", entry)
		}
	}
	return nil
}

// listMarked lists the objects of a kind with the hook's component label,
// from the API server.
func listMarked(ctx context.Context, c client.Client, apiVersion, kind, namespace string) ([]unstructured.Unstructured, error) {
	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion(apiVersion)
	list.SetKind(kind + "List")
	opts := []client.ListOption{client.MatchingLabels{componentLabel: NFSComponent}}
	if namespace != "" {
		opts = append(opts, client.InNamespace(namespace))
	}
	if err := c.List(ctx, list, opts...); err != nil {
		if kindNotServed(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list %ss: %w", kind, err)
	}
	return list.Items, nil
}

// getUnstructured reads an object from the API server; nil when it is not
// there.
func getUnstructured(ctx context.Context, c client.Client, apiVersion, kind, namespace, name string) (*unstructured.Unstructured, error) {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion(apiVersion)
	u.SetKind(kind)
	err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, u)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get %s %s: %w", kind, name, err)
	}
	return u, nil
}

// profileKeeper keeps the CDI StorageProfile of an entry's class across a
// recreate, in a ConfigMap of csi-nfs with the hook's marks.
func (h *NFSHook) profileKeeper(entry string) storageProfileKeeper {
	labels, annotations := nfsMarks(entry)
	return storageProfileKeeper{
		client:      h.client,
		log:         h.log,
		now:         h.now,
		class:       entry,
		saved:       types.NamespacedName{Namespace: nfsNamespace, Name: entry + "-storageprofile-saved"},
		labels:      labels,
		annotations: annotations,
	}
}

// The hook's state, a ConfigMap of csi-nfs: the VolumeSnapshotClass seed
// record and the probe records (probe.<entry>). Cleanup deletes it.
const (
	nfsStateConfigMap = "k4all-nfs-state"
	nfsSeedKey        = "seed.volumesnapshotclass.nfs"
)

// nfsState is the hook's state as read at the start of a Sync.
type nfsState struct {
	exists bool
	data   map[string]string
}

func (h *NFSHook) readState(ctx context.Context) (*nfsState, error) {
	u, err := getUnstructured(ctx, h.client, "v1", "ConfigMap", nfsNamespace, nfsStateConfigMap)
	if err != nil || u == nil {
		return &nfsState{data: map[string]string{}}, err
	}
	data, _, _ := unstructured.NestedStringMap(u.Object, "data")
	if data == nil {
		data = map[string]string{}
	}
	return &nfsState{exists: true, data: data}, nil
}

// writeState sets key to value in the state (nil: removes it).
func (h *NFSHook) writeState(ctx context.Context, st *nfsState, key string, value *string) error {
	if !st.exists {
		if value == nil {
			return nil
		}
		labels, _ := nfsMarks("")
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: nfsNamespace, Name: nfsStateConfigMap, Labels: labels},
			Data:       map[string]string{key: *value},
		}
		if err := h.client.Create(ctx, cm); err != nil {
			return fmt.Errorf("create ConfigMap %s/%s: %w", nfsNamespace, nfsStateConfigMap, err)
		}
		st.exists = true
		st.data[key] = *value
		return nil
	}
	patch, err := json.Marshal(map[string]interface{}{"data": map[string]interface{}{key: value}})
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: nfsNamespace, Name: nfsStateConfigMap}}
	if err := h.client.Patch(ctx, cm, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("write %s in ConfigMap %s/%s: %w", key, nfsNamespace, nfsStateConfigMap, err)
	}
	if value == nil {
		delete(st.data, key)
	} else {
		st.data[key] = *value
	}
	return nil
}

// seedSnapshotClass creates the VolumeSnapshotClass nfs once, when the
// cluster serves the snapshot API, as the seed manager: from then on it is
// the admins'. One found there is recorded and left alone; one an admin
// deleted is not created again. It carries the hook's component label, and
// Velero's (gpillon/k4all#134; one an earlier operator created keeps the
// labels it has: Cellar marks it).
func (h *NFSHook) seedSnapshotClass(ctx context.Context, st *nfsState) error {
	if _, done := st.data[nfsSeedKey]; done {
		return nil
	}
	labels, _ := nfsMarks("")
	vsc := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion":     snapshotAPIVersion,
		"kind":           snapshotClassKind,
		"metadata":       map[string]interface{}{"name": nfsSnapshotClassName, "labels": veleroSnapshotClassLabels(labels)},
		"driver":         nfsDriver,
		"deletionPolicy": "Delete",
	}}
	how := seedCreated
	err := h.client.Create(ctx, vsc, client.FieldOwner(seedFieldManager))
	switch {
	case kindNotServed(err):
		h.log.V(1).Info("snapshot API not served: no VolumeSnapshotClass yet", "name", nfsSnapshotClassName)
		return nil
	case apierrors.IsAlreadyExists(err):
		how = seedFound
	case err != nil:
		return fmt.Errorf("create VolumeSnapshotClass %s: %w", nfsSnapshotClassName, err)
	default:
		h.log.Info("created", "kind", snapshotClassKind, "name", nfsSnapshotClassName)
	}
	value := how + " " + h.now().UTC().Format(time.RFC3339)
	return h.writeState(ctx, st, nfsSeedKey, &value)
}

// UninstallBlocked refuses the uninstall of csi-driver-nfs while a
// PersistentVolume of nfs.csi.k8s.io exists, from k4all's classes or one a
// console made, or a VolumeSnapshotContent of the driver: without the driver
// their pods cannot mount and their deletes never finish. A running probe is
// stopped first; its own volume is not counted, but the uninstall waits
// until the driver has deleted it.
func (h *NFSHook) UninstallBlocked(ctx context.Context, name string) (string, error) {
	if err := h.stopProbes(ctx, nil); err != nil {
		return "", err
	}
	pvs, err := listAll(ctx, h.client, "v1", "PersistentVolume")
	if err != nil {
		return "", err
	}
	contents, err := listAll(ctx, h.client, snapshotAPIVersion, "VolumeSnapshotContent")
	if err != nil {
		return "", err
	}
	if reason := nfsVolumesBlock(pvs, contents); reason != "" {
		return reason, nil
	}
	var probe []string
	for i := range pvs {
		if isNFSVolume(&pvs[i]) && isProbeVolume(&pvs[i]) {
			if err := h.probeVolumeToDelete(ctx, &pvs[i]); err != nil {
				return "", err
			}
			probe = append(probe, pvs[i].GetName())
		}
	}
	if len(probe) > 0 {
		return fmt.Sprintf("the NFS probe's PersistentVolume %s is being deleted by %s", strings.Join(probe, ", "), name), nil
	}
	return "", nil
}

// listAll lists every object of a kind from the API server (or those opts
// select: a namespace); none when the kind is not served.
func listAll(ctx context.Context, c client.Client, apiVersion, kind string, opts ...client.ListOption) ([]unstructured.Unstructured, error) {
	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion(apiVersion)
	list.SetKind(kind + "List")
	if err := c.List(ctx, list, opts...); err != nil {
		if kindNotServed(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list %ss: %w", kind, err)
	}
	return list.Items, nil
}

// isNFSVolume tells whether a PersistentVolume is of nfs.csi.k8s.io.
func isNFSVolume(pv *unstructured.Unstructured) bool {
	driver, _, _ := unstructured.NestedString(pv.Object, "spec", "csi", "driver")
	return driver == nfsDriver
}

// volumesNamed is how many volumes a refusal names; the rest are counted.
const volumesNamed = 5

// nfsVolumesBlock is why csi-driver-nfs may not go, from the cluster's
// PersistentVolumes and VolumeSnapshotContents: those of nfs.csi.k8s.io, the
// probe's own volume left out. Empty when there are none.
func nfsVolumesBlock(pvs, contents []unstructured.Unstructured) string {
	var volumes, snapshots []string
	for i := range pvs {
		pv := &pvs[i]
		if !isNFSVolume(pv) || isProbeVolume(pv) {
			continue
		}
		claimNS, _, _ := unstructured.NestedString(pv.Object, "spec", "claimRef", "namespace")
		claim, _, _ := unstructured.NestedString(pv.Object, "spec", "claimRef", "name")
		if claim != "" {
			volumes = append(volumes, claimNS+"/"+claim)
		} else {
			volumes = append(volumes, pv.GetName())
		}
	}
	for i := range contents {
		vsc := &contents[i]
		if driver, _, _ := unstructured.NestedString(vsc.Object, "spec", "driver"); driver != nfsDriver {
			continue
		}
		ns, _, _ := unstructured.NestedString(vsc.Object, "spec", "volumeSnapshotRef", "namespace")
		snap, _, _ := unstructured.NestedString(vsc.Object, "spec", "volumeSnapshotRef", "name")
		if snap != "" {
			snapshots = append(snapshots, "snapshot "+ns+"/"+snap)
		} else {
			snapshots = append(snapshots, "snapshot content "+vsc.GetName())
		}
	}
	if len(volumes)+len(snapshots) == 0 {
		return ""
	}
	sort.Strings(volumes)
	sort.Strings(snapshots)
	var counts []string
	if n := len(volumes); n > 0 {
		counts = append(counts, plural(n, "PersistentVolume"))
	}
	if n := len(snapshots); n > 0 {
		counts = append(counts, plural(n, "VolumeSnapshotContent"))
	}
	named := append(volumes, snapshots...)
	if len(named) > volumesNamed {
		named = append(named[:volumesNamed:volumesNamed], fmt.Sprintf("%d more", len(named)-volumesNamed))
	}
	verb := "exist"
	if len(volumes)+len(snapshots) == 1 {
		verb = "exists"
	}
	return fmt.Sprintf("%s of %s %s (%s): without the driver their pods cannot mount and their deletes "+
		"never finish; delete them first", strings.Join(counts, " and "), nfsDriver, verb, strings.Join(named, ", "))
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// Cleanup deletes, after an allowed uninstall of csi-driver-nfs, what the
// hook made: the StorageClasses and Secrets with its marks (the component
// label and the nfs-class annotation), the VolumeSnapshotClass nfs while it
// still has the component label, and its own ConfigMaps (state, saved
// StorageProfiles). Nothing else: a StorageClass a console made for
// nfs.csi.k8s.io stays.
func (h *NFSHook) Cleanup(ctx context.Context, _ string, _ k4allv1alpha1.ClusterConfigSpec) error {
	if err := h.stopProbes(ctx, nil); err != nil {
		return err
	}
	if err := h.deleteMarked(ctx, func(string) bool { return true }); err != nil {
		return err
	}
	vsc := &unstructured.Unstructured{}
	vsc.SetAPIVersion(snapshotAPIVersion)
	vsc.SetKind(snapshotClassKind)
	err := h.client.Get(ctx, types.NamespacedName{Name: nfsSnapshotClassName}, vsc)
	switch {
	case kindNotServed(err):
		vsc = nil
	case err != nil:
		return fmt.Errorf("get VolumeSnapshotClass %s: %w", nfsSnapshotClassName, err)
	}
	if vsc != nil && vsc.GetLabels()[componentLabel] == NFSComponent {
		if err := h.client.Delete(ctx, vsc); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete VolumeSnapshotClass %s: %w", nfsSnapshotClassName, err)
		}
	}
	state := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: nfsNamespace, Name: nfsStateConfigMap}}
	if err := h.client.Delete(ctx, state); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete ConfigMap %s/%s: %w", nfsNamespace, nfsStateConfigMap, err)
	}
	h.log.Info("NFS StorageClasses, Secrets and VolumeSnapshotClass removed")
	return nil
}
