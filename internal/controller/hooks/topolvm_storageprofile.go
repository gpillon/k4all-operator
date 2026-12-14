package hooks

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"time"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CDI keeps its settings for a StorageClass in the StorageProfile of the same
// name: the spec is the admin's (cloneStrategy, claimPropertySets,
// snapshotClass, dataImportCronSourceFormat), the status is CDI's. CDI
// deletes the profile once its class is gone, and creates it empty when the
// class comes back (CDI v1.64.0, storageprofile-controller.go). So a hook
// that recreates a StorageClass saves the spec before it deletes the class,
// and its Sync puts it back on the profile CDI creates for the new class
// (gpillon/k4all#80): the TopoLVM hook for topolvm-provisioner, the NFS hook
// for its classes (storageProfileKeeper).
const (
	storageProfileAPIVersion, storageProfileKind = "cdi.kubevirt.io/v1beta1", "StorageProfile"

	// savedProfileConfigMap keeps the spec of topolvm-provisioner's profile,
	// in the TopoLVM namespace, from before the delete until the restore: an
	// operator restart in between does not lose it.
	savedProfileConfigMap = "topolvm-storageprofile-saved"
	savedSpecKey          = "spec"
	savedUIDKey           = "storageProfileUID"
	savedAtKey            = "savedAt"

	// profileRecheckInterval is how soon Sync runs again while CDI has not
	// created the new profile yet, seconds after the class was created.
	profileRecheckInterval = 10 * time.Second
	// profileWaitWindow is how long after the save Sync keeps coming back
	// every profileRecheckInterval: after it (CDI down), the periodic
	// reconcile is enough, and the saved spec stays until the profile is
	// there.
	profileWaitWindow = 10 * time.Minute
	// profileKeptSettle is how long the new class must exist before a profile
	// CDI has not replaced counts as kept: the class may be created again
	// before CDI sees it gone, and CDI then keeps the profile and its spec.
	profileKeptSettle = time.Minute
)

// storageProfileKeeper saves the spec of the CDI StorageProfile of one
// StorageClass before the class is recreated, and puts it back on the
// profile CDI creates for the new class. The saved copy is a ConfigMap, so
// an operator restart in between does not lose it.
type storageProfileKeeper struct {
	client client.Client
	log    logr.Logger
	now    func() time.Time
	// class is the StorageClass, and its StorageProfile's name.
	class string
	// saved is the ConfigMap that keeps the spec.
	saved types.NamespacedName
	// labels and annotations of that ConfigMap.
	labels, annotations map[string]string
}

// savedStorageProfile is the spec saved before the recreate, and the profile
// it came from.
type savedStorageProfile struct {
	spec map[string]interface{}
	uid  types.UID
	at   time.Time
}

// save saves the spec of the class's StorageProfile before the class is
// deleted. Nothing is saved without CDI, without a profile, or when its spec
// is empty. A spec saved by an earlier recreate that has not been put back
// yet stays: the profile there now is CDI's empty one.
func (k storageProfileKeeper) save(ctx context.Context) error {
	profile, found, err := getOperatorCR(ctx, k.client, storageProfileAPIVersion, storageProfileKind,
		types.NamespacedName{Name: k.class})
	if err != nil || !found {
		return err
	}
	spec, _, _ := unstructured.NestedMap(profile.Object, "spec")
	if len(spec) == 0 {
		return nil
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return fmt.Errorf("StorageProfile %s spec: %w", k.class, err)
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   k.saved.Namespace,
			Name:        k.saved.Name,
			Labels:      maps.Clone(k.labels),
			Annotations: maps.Clone(k.annotations),
		},
		Data: map[string]string{
			savedSpecKey: string(raw),
			savedUIDKey:  string(profile.GetUID()),
			savedAtKey:   k.now().UTC().Format(time.RFC3339),
		},
	}
	if err := k.client.Create(ctx, cm); err != nil {
		if errors.IsAlreadyExists(err) {
			k.log.Info("a StorageProfile spec saved by an earlier recreate is not back yet: keeping it",
				"storageProfile", k.class, "configMap", k.saved.String())
			return nil
		}
		return fmt.Errorf("save StorageProfile %s spec: %w", k.class, err)
	}
	k.log.Info("saved the StorageProfile spec: CDI empties it when the StorageClass is recreated",
		"storageProfile", k.class, "configMap", k.saved.String())
	return nil
}

// restore puts back the StorageProfile spec saved before the StorageClass
// was recreated, once CDI has created the profile for the new class, and
// then drops the saved copy. Without a saved spec it does nothing. While the
// profile is not there yet it asks to run again soon, for profileWaitWindow.
// A profile CDI did not replace still has its spec: once the new class has
// existed for profileKeptSettle, the saved copy is dropped untouched.
func (k storageProfileKeeper) restore(ctx context.Context) (time.Duration, error) {
	saved, found, err := k.read(ctx)
	if err != nil || !found {
		return 0, err
	}
	now := k.now()
	wait := time.Duration(0)
	if now.Sub(saved.at) < profileWaitWindow {
		wait = profileRecheckInterval
	}

	// Read from the API server, not a cache: an old class seen here would
	// pass for one CDI kept.
	sc := &unstructured.Unstructured{}
	sc.SetAPIVersion("storage.k8s.io/v1")
	sc.SetKind("StorageClass")
	if err := k.client.Get(ctx, types.NamespacedName{Name: k.class}, sc); err != nil {
		if errors.IsNotFound(err) {
			k.log.V(1).Info("StorageProfile spec saved: waiting for the StorageClass to be created",
				"storageClass", k.class)
			return wait, nil
		}
		return wait, fmt.Errorf("get StorageClass %s: %w", k.class, err)
	}
	profile, found, err := getOperatorCR(ctx, k.client, storageProfileAPIVersion, storageProfileKind,
		types.NamespacedName{Name: k.class})
	if err != nil {
		return wait, err
	}
	if !found || profile.GetDeletionTimestamp() != nil {
		k.log.V(1).Info("StorageProfile spec saved: waiting for CDI to create the StorageProfile",
			"storageProfile", k.class)
		return wait, nil
	}

	if profile.GetUID() == saved.uid {
		if age := now.Sub(sc.GetCreationTimestamp().Time); age < profileKeptSettle {
			k.log.V(1).Info("StorageProfile spec saved: waiting to see whether CDI replaces the StorageProfile",
				"storageProfile", k.class, "classAge", age)
			return profileRecheckInterval, nil
		}
		k.log.Info("CDI kept the StorageProfile and its spec: dropping the saved copy",
			"storageProfile", k.class)
		return 0, k.drop(ctx)
	}

	current, _, _ := unstructured.NestedMap(profile.Object, "spec")
	if !specHolds(current, saved.spec) {
		patch, err := json.Marshal(map[string]interface{}{"spec": saved.spec})
		if err != nil {
			return wait, err
		}
		if err := k.client.Patch(ctx, profile, client.RawPatch(types.MergePatchType, patch)); err != nil {
			return wait, fmt.Errorf("restore StorageProfile %s spec: %w", k.class, err)
		}
		k.log.Info("restored the StorageProfile spec CDI emptied when the StorageClass was recreated",
			"storageProfile", k.class, "spec", string(patch))
	}
	return 0, k.drop(ctx)
}

// read reads the saved spec. The ConfigMap is read as unstructured, straight
// from the API server: a typed read would make the manager cache every
// ConfigMap of the cluster.
func (k storageProfileKeeper) read(ctx context.Context) (savedStorageProfile, bool, error) {
	cm := &unstructured.Unstructured{}
	cm.SetAPIVersion("v1")
	cm.SetKind("ConfigMap")
	if err := k.client.Get(ctx, k.saved, cm); err != nil {
		if errors.IsNotFound(err) {
			return savedStorageProfile{}, false, nil
		}
		return savedStorageProfile{}, false, fmt.Errorf("get ConfigMap %s: %w", k.saved, err)
	}
	data, _, _ := unstructured.NestedStringMap(cm.Object, "data")
	saved := savedStorageProfile{uid: types.UID(data[savedUIDKey])}
	if err := json.Unmarshal([]byte(data[savedSpecKey]), &saved.spec); err != nil {
		return saved, false, fmt.Errorf("ConfigMap %s: %s: %w", k.saved, savedSpecKey, err)
	}
	at, err := time.Parse(time.RFC3339, data[savedAtKey])
	if err != nil {
		return saved, false, fmt.Errorf("ConfigMap %s: %s: %w", k.saved, savedAtKey, err)
	}
	saved.at = at
	return saved, true, nil
}

func (k storageProfileKeeper) drop(ctx context.Context) error {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: k.saved.Namespace, Name: k.saved.Name}}
	if err := k.client.Delete(ctx, cm); err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("delete ConfigMap %s: %w", k.saved, err)
	}
	return nil
}

// specHolds tells whether current already has every saved field with the
// saved value. Both sides go through JSON: the saved spec was decoded from
// the ConfigMap, the current one from the API server.
func specHolds(current, saved map[string]interface{}) bool {
	for field, want := range saved {
		a, errA := json.Marshal(current[field])
		b, errB := json.Marshal(want)
		if errA != nil || errB != nil || !bytes.Equal(a, b) {
			return false
		}
	}
	return true
}

// profileKeeper keeps the StorageProfile of topolvm-provisioner, which the
// hook deletes for helm to recreate it with another volumeBindingMode.
func (h *TopolvmHook) profileKeeper() storageProfileKeeper {
	return storageProfileKeeper{
		client: h.client,
		log:    h.log,
		now:    h.now,
		class:  topolvmStorageClass,
		saved:  types.NamespacedName{Namespace: topolvmNamespace, Name: savedProfileConfigMap},
		labels: map[string]string{"app.kubernetes.io/managed-by": "k4all-operator"},
	}
}

// saveStorageProfile saves the spec of topolvm-provisioner's StorageProfile
// before the class is deleted (storageProfileKeeper.save).
func (h *TopolvmHook) saveStorageProfile(ctx context.Context) error {
	return h.profileKeeper().save(ctx)
}

// Sync puts back the StorageProfile spec saved before topolvm-provisioner
// was recreated, once CDI has created the profile for the new class
// (storageProfileKeeper.restore), hands the cluster's default StorageClass
// over (syncDefaultClass), and creates TopoLVM's VolumeSnapshotClass once
// the snapshot API is served (seedSnapshotClass). The reconciler runs it
// after every install of TopoLVM and on every reconcile.
func (h *TopolvmHook) Sync(ctx context.Context, _ k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) (time.Duration, error) {
	after, err := h.profileKeeper().restore(ctx)
	if err != nil {
		return after, err
	}
	wait, err := h.syncDefaultClass(ctx, config)
	after = sooner(after, wait)
	if err != nil {
		return after, err
	}
	return after, h.seedSnapshotClass(ctx)
}

// sooner is the shorter of two positive durations, 0 standing for none.
func sooner(a, b time.Duration) time.Duration {
	if a <= 0 || (b > 0 && b < a) {
		return b
	}
	return a
}
