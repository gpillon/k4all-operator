package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The crash collector of the CephCluster k4all creates (gpillon/k4all#122):
// on in the seed from k4all v2.7.2, and on, once, in one it created before.

// crashCollectorKey is the seed record's entry that says the crash
// collector's compare-and-set of k4all v2.7.2 ran (crashCollectorOnce): it
// never runs again.
const (
	crashCollectorKey     = "crashCollector"
	crashCollectorRelease = "v2.7.2"
)

// crashCollectorOnce turns the crash collector of a CephCluster k4all
// created before v2.7.2 on, once: a compare-and-set of the seed's old value.
// Only while spec.crashCollector.disable is still true and still the seed
// manager's alone (nobody changed it) does it write the new seed value, as
// the seed manager: k4all owns no field there, and a value an admin set
// stays. The seed record's crashCollector entry says it ran.
func (h *RookHook) crashCollectorOnce(ctx context.Context, record *corev1.ConfigMap) error {
	if _, done := record.Data[crashCollectorKey]; done {
		return nil
	}
	if !strings.HasPrefix(record.Data[seedKey(cephClusterKind, cephClusterName)], seedCreated) {
		return nil
	}
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		live := &unstructured.Unstructured{}
		live.SetAPIVersion(cephAPIVersion)
		live.SetKind(cephClusterKind)
		err := h.client.Get(ctx, types.NamespacedName{Namespace: rookNamespace, Name: cephClusterName}, live)
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("get CephCluster %s/%s: %w", rookNamespace, cephClusterName, err)
		}
		disable, _, _ := unstructured.NestedBool(live.Object, "spec", "crashCollector", "disable")
		if !disable || !onlyManagerOf(live, seedFieldManager, "spec", "crashCollector", "disable") {
			return nil
		}
		on := live.DeepCopy()
		if err := unstructured.SetNestedField(on.Object, false, "spec", "crashCollector", "disable"); err != nil {
			return err
		}
		if err := unstructured.SetNestedField(on.Object, int64(crashDaysToRetain), "spec", "crashCollector", "daysToRetain"); err != nil {
			return err
		}
		h.log.Info("turning the crash collector on, as k4all v2.7.2 seeds it", "cephcluster", rookNamespace+"/"+cephClusterName)
		return h.client.Patch(ctx, on, client.MergeFromWithOptions(live, client.MergeFromWithOptimisticLock{}),
			client.FieldOwner(seedFieldManager))
	})
	if err != nil {
		return fmt.Errorf("turn the crash collector of CephCluster %s/%s on: %w", rookNamespace, cephClusterName, err)
	}
	return h.recordSeed(ctx, record, crashCollectorKey, crashCollectorRelease)
}

// onlyManagerOf tells whether manager, and no other, owns the field at path
// of obj (its managedFields).
func onlyManagerOf(obj client.Object, manager string, path ...string) bool {
	owners := 0
	for _, entry := range obj.GetManagedFields() {
		if !ownsField(entry, path) {
			continue
		}
		if entry.Manager != manager {
			return false
		}
		owners++
	}
	return owners > 0
}

// ownsField tells whether the managedFields entry owns the field at path.
func ownsField(entry metav1.ManagedFieldsEntry, path []string) bool {
	if entry.FieldsV1 == nil {
		return false
	}
	var fields map[string]interface{}
	if err := json.Unmarshal(entry.FieldsV1.GetRawBytes(), &fields); err != nil {
		return false
	}
	for _, name := range path {
		next, ok := fields["f:"+name].(map[string]interface{})
		if !ok {
			return false
		}
		fields = next
	}
	return true
}
