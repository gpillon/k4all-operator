package controller

import (
	"context"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

// setKubeVirtSettings sets the KubeVirtSettings condition of config from its
// features.virt.kubevirt (hooks.KubeVirtSettingsCondition), and removes it
// while virt is off. With none of these settings in the ClusterConfig it is
// set only when it reports a problem: a gate set by hand in the KubeVirt CR
// that KubeVirt ignores.
func (r *ReleaseReconciler) setKubeVirtSettings(ctx context.Context, config *k4allv1alpha1.ClusterConfig) {
	virt := config.Spec.Features.Virt
	if !virt.Enabled {
		meta.RemoveStatusCondition(&config.Status.Conditions, k4allv1alpha1.ConditionKubeVirtSettings)
		return
	}
	var settings k4allv1alpha1.KubeVirtSettings
	if virt.KubeVirt != nil {
		settings = *virt.KubeVirt
	}
	cond := hooks.KubeVirtSettingsCondition(ctx, r.Client, settings)
	if virt.KubeVirt == nil && cond.Status != metav1.ConditionFalse {
		meta.RemoveStatusCondition(&config.Status.Conditions, k4allv1alpha1.ConditionKubeVirtSettings)
		return
	}
	cond.ObservedGeneration = config.Generation
	meta.SetStatusCondition(&config.Status.Conditions, cond)
}
