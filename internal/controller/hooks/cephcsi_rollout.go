package hooks

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// helmReleaseAnnotation is where Helm writes the release an object is of.
const helmReleaseAnnotation = "meta.helm.sh/release-name"

// RolloutWaits and RolloutLimit implement RolloutReporter: the chart of
// ceph-csi-drivers has only Driver resources, and the ceph-csi operator of
// rook-ceph makes from each a Deployment (<driver>-ctrlplugin) and a DaemonSet
// (<driver>-nodeplugin), with the plugin of the image set that the Driver
// names. A Driver has no status, so they are the sign.
//
// The drivers run with any Ceph, and with none: its health and its OSDs are
// not asked. Only the chart's Drivers count, not one that an admin made.
func (h *CephCSIDriversHook) RolloutWaits(ctx context.Context, c client.Reader, _ string) (string, bool) {
	drivers := &unstructured.UnstructuredList{}
	drivers.SetAPIVersion(csiDriverAPIVersion)
	drivers.SetKind(csiDriverKind + "List")
	if err := c.List(ctx, drivers); err != nil {
		if kindNotServed(err) {
			return "", false
		}
		return fmt.Sprintf("the Ceph CSI drivers cannot be read: %v", err), false
	}
	for i := range drivers.Items {
		driver := &drivers.Items[i]
		if driver.GetAnnotations()[helmReleaseAnnotation] != CephCSIDriversComponent || driver.GetDeletionTimestamp() != nil {
			continue
		}
		image, err := pluginImage(ctx, c, driver)
		if err != nil {
			return err.Error(), false
		}
		namespace, name := driver.GetNamespace(), driver.GetName()
		if waits := madeDeploymentWaits(ctx, c, namespace, name+"-ctrlplugin", wantsImage(image)); waits != "" {
			return waits, false
		}
		if waits := madeDaemonSetWaits(ctx, c, namespace, name+"-nodeplugin", wantsImage(image), false); waits != "" {
			return waits, false
		}
	}
	return "", false
}

func (h *CephCSIDriversHook) RolloutLimit(int) time.Duration { return 15 * time.Minute }

// AwaitsOtherOperator implements OtherOperatorsRollout.
func (h *CephCSIDriversHook) AwaitsOtherOperator() bool { return true }

// pluginImage is the cephcsi image of the image set that driver names, ""
// when it names none, or one without it.
func pluginImage(ctx context.Context, c client.Reader, driver *unstructured.Unstructured) (string, error) {
	name, _, _ := unstructured.NestedString(driver.Object, "spec", "imageSet", "name")
	if name == "" {
		return "", nil
	}
	set := &corev1.ConfigMap{}
	key := types.NamespacedName{Namespace: driver.GetNamespace(), Name: name}
	if err := c.Get(ctx, key, set); client.IgnoreNotFound(err) != nil {
		return "", fmt.Errorf("the image set %s of the driver %s cannot be read: %w", key, driver.GetName(), err)
	}
	return set.Data[cephCSIPluginKey], nil
}
