package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The cluster's default StorageClass (spec.storage.defaultClass). Absent or
// empty, TopoLVM's topolvm-provisioner stays the default, as before: the
// release's chart value isDefaultClass true. Set to another class (an NFS
// entry, ceph-rbd), k4all annotates that class first, and only then gives
// TopoLVM's chart value false; moving it back, the new default first, then
// the old one's annotation goes. Every step reads the classes as the API
// server has them now, so the cluster is never without a default: two for a
// moment are harmless (Kubernetes picks the newest). The steps are the NFS
// hook's (its classes' annotation), and the TopoLVM hook's (its chart value,
// and the annotation on ceph-rbd, Rook's seed, which k4all owns only for
// this).
const (
	defaultClassAnnotation = "storageclass.kubernetes.io/is-default-class"
	// annotationTrue is the value of a default-class annotation that makes
	// the class a default; any other is not one.
	annotationTrue = "true"

	// defaultClassRecheck is how soon a hook looks again while the default
	// moves: the next step reads what the previous one wrote.
	defaultClassRecheck = 15 * time.Second
)

// defaultClassTarget is the class spec.storage.defaultClass names,
// topolvm-provisioner when absent or empty.
func defaultClassTarget(config k4allv1alpha1.ClusterConfigSpec) string {
	if config.Storage != nil && config.Storage.DefaultClass != "" {
		return config.Storage.DefaultClass
	}
	return topolvmStorageClass
}

// classDefaults is which StorageClasses exist and which are a default, as
// the API server has them now.
type classDefaults struct {
	exists    map[string]bool
	isDefault map[string]bool
}

// readClassDefaults lists the StorageClasses, past any cache: the handover
// reads what the step before it wrote.
func readClassDefaults(ctx context.Context, c client.Client) (classDefaults, error) {
	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion("storage.k8s.io/v1")
	list.SetKind("StorageClassList")
	if err := c.List(ctx, list); err != nil {
		return classDefaults{}, fmt.Errorf("list StorageClasses: %w", err)
	}
	d := classDefaults{exists: map[string]bool{}, isDefault: map[string]bool{}}
	for _, sc := range list.Items {
		d.exists[sc.GetName()] = true
		d.isDefault[sc.GetName()] = sc.GetAnnotations()[defaultClassAnnotation] == annotationTrue
	}
	return d, nil
}

// targetReady tells whether target, the class the ClusterConfig names, is a
// default now, so the others may give it up. A cluster without
// topolvm-provisioner (TopoLVM not installed) has nothing to hand back to:
// the other classes give the default up at once.
func (d classDefaults) targetReady(target string) bool {
	if target == topolvmStorageClass && !d.exists[target] {
		return true
	}
	return d.isDefault[target]
}

// keepsDefault tells whether class, an NFS class or ceph-rbd, carries k4all's
// default annotation now: it is the target, or it is a default and the
// target is not one yet.
func (d classDefaults) keepsDefault(class, target string) bool {
	return class == target || (d.isDefault[class] && !d.targetReady(target))
}

// topolvmDefault is TopoLVM's chart value isDefaultClass: true when it is
// the target; false once the target is a default. While the target is not
// one yet TopoLVM keeps the default it has, and takes it back when no class
// is a default any more (the class it went to was deleted).
func (d classDefaults) topolvmDefault(target string) bool {
	if target == topolvmStorageClass {
		return true
	}
	if d.targetReady(target) {
		return false
	}
	return d.isDefault[topolvmStorageClass] || !d.anyDefault()
}

func (d classDefaults) anyDefault() bool {
	for _, isDefault := range d.isDefault {
		if isDefault {
			return true
		}
	}
	return false
}

// defaultWaits says what the default class waits for, "" when nothing.
// topolvm-provisioner waits for nothing: its default is the chart value the
// TopoLVM hook gives it (topolvmDefault).
func (d classDefaults) defaultWaits(target string) string {
	switch {
	case target == topolvmStorageClass || d.targetReady(target):
		return ""
	case !d.exists[target]:
		return fmt.Sprintf("the default StorageClass stays as it is until StorageClass %s exists "+
			"(spec.storage.defaultClass)", target)
	default:
		return fmt.Sprintf("the default StorageClass stays as it is until k4all makes %s the default "+
			"(spec.storage.defaultClass)", target)
	}
}

// topolvmDefaultFalse is the TopoLVM hook's ClusterInputs while
// topolvm-provisioner is not the default: the chart value isDefaultClass is
// then false.
const topolvmDefaultFalse = "isDefaultClass=false"

// ClusterInputs is the default-class part of TopoLVM's values (the
// reconciler adds it to the component's appliedHash): empty while topolvm-provisioner is
// the default, as on every cluster before spec.storage, topolvmDefaultFalse
// once the class spec.storage.defaultClass names is. So TopoLVM is applied
// again when the handover reaches it, with no change of the ClusterConfig.
func (h *TopolvmHook) ClusterInputs(
	ctx context.Context, _ k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
) (string, error) {
	target := defaultClassTarget(config)
	if target == topolvmStorageClass {
		return "", nil
	}
	d, err := readClassDefaults(ctx, h.client)
	if err != nil {
		return "", err
	}
	if d.topolvmDefault(target) {
		return "", nil
	}
	return topolvmDefaultFalse, nil
}

// defaultClassValues gives the values about to be applied isDefaultClass
// false on topolvm-provisioner once another class is the cluster's default
// (topolvmDefault). The release's storageClasses list is copied, since helm
// replaces lists; the user's componentOverrides go on top of it. True is the
// release's own value, so nothing is added then.
func (h *TopolvmHook) defaultClassValues(
	ctx context.Context, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
	values map[string]interface{},
) (map[string]interface{}, error) {
	state, err := h.ClusterInputs(ctx, spec, config)
	if err != nil || state == "" {
		return values, err
	}
	release := map[string]interface{}{}
	if spec.Values != nil && len(spec.Values.Raw) > 0 {
		if err := json.Unmarshal(spec.Values.Raw, &release); err != nil {
			return values, fmt.Errorf("topolvm values: %w", err)
		}
	}
	classes, _ := release["storageClasses"].([]interface{})
	found := false
	for _, c := range classes {
		entry, _ := c.(map[string]interface{})
		if entry["name"] != topolvmStorageClass {
			continue
		}
		class, _ := entry["storageClass"].(map[string]interface{})
		if class == nil {
			class = map[string]interface{}{}
			entry["storageClass"] = class
		}
		class["isDefaultClass"] = false
		found = true
	}
	if !found {
		h.log.Info("the release's TopoLVM values have no topolvm-provisioner class: its default is the chart's")
		return values, nil
	}
	if values == nil {
		values = map[string]interface{}{}
	}
	values["storageClasses"] = classes
	return values, nil
}

// syncDefaultClass is the TopoLVM hook's part of the handover once TopoLVM
// is applied: the annotation on ceph-rbd, and a Waiting while the class
// spec.storage.defaultClass names is not the default yet. After a write it
// asks to run again soon: TopoLVM's chart value follows what it wrote
// (ClusterInputs). A wait does not: the hook that makes the class (Rook's, the
// NFS one) brings the next reconcile, the periodic one at the latest.
func (h *TopolvmHook) syncDefaultClass(ctx context.Context, config k4allv1alpha1.ClusterConfigSpec) (time.Duration, error) {
	target := defaultClassTarget(config)
	d, err := readClassDefaults(ctx, h.client)
	if err != nil {
		return 0, err
	}
	var after time.Duration
	if d.exists[cephStorageClassName] {
		wrote, err := h.applyCephDefault(ctx, target == cephStorageClassName, d.targetReady(target))
		if err != nil {
			return defaultClassRecheck, err
		}
		if wrote {
			after = defaultClassRecheck
			if d, err = readClassDefaults(ctx, h.client); err != nil {
				return after, err
			}
		}
	}
	if why := d.defaultWaits(target); why != "" {
		return after, Waiting{Reason: why}
	}
	return after, nil
}

// applyCephDefault puts k4all's default annotation on ceph-rbd when it is
// the target, and takes the one k4all put there away once the target is a
// default (targetReady). ceph-rbd is the Rook hook's create-only seed: k4all
// owns only this annotation there, applied alone as k4all-operator, and
// removed by an apply without it. An annotation someone else set stays, and
// is never taken over unless ceph-rbd is the target. The apply carries the
// class's uid, so it never creates a ceph-rbd deleted in between. It tells
// whether it wrote.
func (h *TopolvmHook) applyCephDefault(ctx context.Context, isTarget, targetReady bool) (bool, error) {
	live := &unstructured.Unstructured{}
	live.SetAPIVersion("storage.k8s.io/v1")
	live.SetKind("StorageClass")
	err := h.client.Get(ctx, types.NamespacedName{Name: cephStorageClassName}, live)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get StorageClass %s: %w", cephStorageClassName, err)
	}
	owned := appliedField(live, ownedFieldManager, "f:metadata", "f:annotations", "f:"+defaultClassAnnotation)
	isDefault := live.GetAnnotations()[defaultClassAnnotation] == annotationTrue
	want := isTarget
	switch {
	case isTarget && owned && isDefault:
		return false, nil
	case !isTarget && (!owned || !targetReady):
		// Not k4all's, or kept until the target is a default.
		return false, nil
	}
	metadata := map[string]interface{}{"name": cephStorageClassName, "uid": string(live.GetUID())}
	if want {
		metadata["annotations"] = map[string]interface{}{defaultClassAnnotation: annotationTrue}
	}
	apply := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "storage.k8s.io/v1",
		"kind":       "StorageClass",
		"metadata":   metadata,
	}}
	if err := h.client.Apply(ctx, client.ApplyConfigurationFromUnstructured(apply),
		client.FieldOwner(ownedFieldManager), client.ForceOwnership); err != nil {
		return false, fmt.Errorf("apply the default-class annotation of StorageClass %s: %w", cephStorageClassName, err)
	}
	h.log.Info("default-class annotation", "storageClass", cephStorageClassName, "default", want)
	return true, nil
}

// appliedField tells whether manager's apply owns the field at path (in
// managedFields' "f:" form) of obj.
func appliedField(obj client.Object, manager string, path ...string) bool {
	for _, e := range obj.GetManagedFields() {
		if e.Manager != manager || e.Operation != metav1.ManagedFieldsOperationApply || e.FieldsV1 == nil {
			continue
		}
		var fields map[string]interface{}
		if err := json.Unmarshal(e.FieldsV1.GetRawBytes(), &fields); err != nil {
			continue
		}
		var at interface{} = fields
		for _, key := range path {
			m, ok := at.(map[string]interface{})
			if !ok {
				at = nil
				break
			}
			at = m[key]
		}
		if at != nil {
			return true
		}
	}
	return false
}
