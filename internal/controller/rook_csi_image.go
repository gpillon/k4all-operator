package controller

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// rookCSIReasonCheckFailed is RookCSIImage's reason when the cluster could
// not be read.
const rookCSIReasonCheckFailed = "CheckFailed"

// rookCSIImageCondition is the RookCSIImage condition of the ClusterConfig:
// the cephcsi build the Ceph CSI drivers run, and why (the image rule of
// the ceph-csi-drivers hook, gpillon/k4all#121). false: Rook is off, or the
// release has no ceph-csi-drivers, and the ClusterConfig has no
// RookCSIImage.
func (r *ReleaseReconciler) rookCSIImageCondition(
	ctx context.Context, config *k4allv1alpha1.ClusterConfig, rm *k4allv1alpha1.ReleaseManifest,
) (metav1.Condition, bool) {
	spec, inRelease := rm.Spec.Components[hooks.CephCSIDriversComponent]
	if !engine.FeatureEnabled(engine.FeatureRook, config.Spec) || !inRelease || r.hookReg == nil {
		return metav1.Condition{}, false
	}
	hook, ok := r.hookReg.Get(hooks.CephCSIDriversComponent).(*hooks.CephCSIDriversHook)
	if !ok {
		return metav1.Condition{}, false
	}
	cond := metav1.Condition{Type: k4allv1alpha1.ConditionRookCSIImage, ObservedGeneration: config.Generation}
	image, err := hook.Image(ctx, spec, config.Spec)
	if err != nil {
		cond.Status, cond.Reason, cond.Message = metav1.ConditionUnknown, rookCSIReasonCheckFailed, err.Error()
		return cond, true
	}
	cond.Status, cond.Reason, cond.Message = image.Status, image.Reason, image.Message
	return cond, true
}
