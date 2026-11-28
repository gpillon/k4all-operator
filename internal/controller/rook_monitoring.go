package controller

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// rookMonitoringCondition is the RookMonitoring condition of the
// ClusterConfig, while Rook is on: True (Enabled) while k4all runs the Ceph
// metrics, False when features.rook.monitoring is off (Disabled) or the
// cluster serves no Prometheus Operator (PrometheusOperatorMissing).
// false: Rook is off, and the ClusterConfig has no RookMonitoring.
func (r *ReleaseReconciler) rookMonitoringCondition(
	ctx context.Context, config *k4allv1alpha1.ClusterConfig,
) (metav1.Condition, bool) {
	if !engine.FeatureEnabled(engine.FeatureRook, config.Spec) {
		return metav1.Condition{}, false
	}
	cond := metav1.Condition{Type: k4allv1alpha1.ConditionRookMonitoring, ObservedGeneration: config.Generation}
	m, err := hooks.ReadRookMonitoring(ctx, r.Client, config.Spec)
	switch {
	case err != nil:
		cond.Status, cond.Reason, cond.Message = metav1.ConditionUnknown, rookReasonCheckFailed, err.Error()
	case m.Running:
		cond.Status, cond.Reason, cond.Message = metav1.ConditionTrue, m.Reason, m.Message
	default:
		cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, m.Reason, m.Message
	}
	return cond, true
}
