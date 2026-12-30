package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// Who gives a LoadBalancer Service without a class its address, when MetalLB
// runs next to Cilium (gpillon/k4all#176).
//
// MetalLB takes every such Service, also with no pool of its own: it clears
// an address that is in none of its pools. Cilium's LB IPAM takes them too as
// soon as one CiliumLoadBalancerIPPool exists, whatever the pool selects, and
// clears what it did not give. Together they rewrite the status of each of
// them, Traefik's first, without end. So while k4all runs MetalLB, Cilium
// gets defaultLBServiceIPAM "none": its LB IPAM then serves only the Services
// that name one of Cilium's classes, and does not touch the others.
//
// Only cilium-operator allocates addresses, and it reads the value at its
// start: k4all restarts it when the value changes (restartOperatorForLBIPAM).
// The agents read it for one thing: whether they drop traffic to a port that
// a Service without a class does not serve on its address. They need no
// restart for it, and take it at their next one.
const (
	ciliumLBIPAMValue = "defaultLBServiceIPAM"
	// ciliumLBIPAMKey is its key in cilium-config.
	ciliumLBIPAMKey     = "default-lb-service-ipam"
	ciliumLBIPAMNone    = "none"
	ciliumLBIPAMDefault = "lbipam" // the chart's and Cilium's default

	// ciliumOperatorLBIPAMAnnotation on cilium-config is the value k4all last
	// saw to it that cilium-operator runs with; without it, the default.
	ciliumOperatorLBIPAMAnnotation = "k4all.magesgate.com/operator-lb-ipam"
	// ciliumOperatorLabel selects the pods of Deployment cilium-operator.
	ciliumOperatorLabel      = "io.cilium/app"
	ciliumOperatorLabelValue = "operator"
	// ciliumOperatorContainer is the container of those pods.
	ciliumOperatorContainer = "cilium-operator"

	metalLBController = "controller" // MetalLB's Deployment
)

// ciliumOperatorOnlyKeys are the keys of cilium-config a change of which asks
// for no restart of the agents.
var ciliumOperatorOnlyKeys = []string{ciliumLBIPAMKey}

// metalLBLeft tells whether k4all's MetalLB is still in the cluster although
// the ClusterConfig no longer asks for it: its uninstall refused, failed, or
// not started. A MetalLB that k4all did not apply is not k4all's to make room
// for: it may have a class of its own.
func (h *CiliumHook) metalLBLeft(ctx context.Context, config k4allv1alpha1.ClusterConfigSpec) (bool, error) {
	if h.client == nil || engine.MetalLBWanted(config) {
		return false, nil
	}
	// Past the cache: MetalLB may have been uninstalled in this reconcile.
	var reader client.Reader = h.client
	if h.reader != nil {
		reader = h.reader
	}
	d := &appsv1.Deployment{}
	err := reader.Get(ctx, types.NamespacedName{Namespace: metalLBNamespace, Name: metalLBController}, d)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read whether MetalLB runs (%s/%s): %w", metalLBNamespace, metalLBController, err)
	}
	return d.DeletionTimestamp == nil && slices.ContainsFunc(d.ManagedFields, func(m metav1.ManagedFieldsEntry) bool {
		return m.Manager == engine.FieldManager && m.Subresource == ""
	}), nil
}

// lbIPAMOf is the value cilium-config has, or the annotation; the default
// when it is not set.
func lbIPAMOf(value string) string {
	if value == "" {
		return ciliumLBIPAMDefault
	}
	return value
}

// restartOperatorForLBIPAM restarts cilium-operator once after
// ciliumLBIPAMKey changed: it deletes the pods created before cilium-config
// was written, and records the value. Not a rollout of the Deployment: on a
// cluster of one node the new pod cannot be scheduled next to the old one
// (the chart's anti-affinity, two replicas), which then stays. No traffic
// goes through cilium-operator.
func (h *CiliumHook) restartOperatorForLBIPAM(ctx context.Context, cm *corev1.ConfigMap) error {
	value := lbIPAMOf(cm.Data[ciliumLBIPAMKey])
	if value == lbIPAMOf(cm.Annotations[ciliumOperatorLBIPAMAnnotation]) {
		return nil
	}
	pods := &corev1.PodList{}
	if err := h.client.List(ctx, pods, client.InNamespace(cm.Namespace),
		client.MatchingLabels{ciliumOperatorLabel: ciliumOperatorLabelValue}); err != nil {
		return fmt.Errorf("list the pods of cilium-operator: %w", err)
	}
	// Both times are the API server's.
	written := dataWrittenAt(cm)
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.DeletionTimestamp != nil || createdSince(pod, written) {
			continue
		}
		h.log.Info("restarting cilium-operator, which reads who serves LoadBalancer Services without a class at its start",
			"pod", pod.Namespace+"/"+pod.Name, ciliumLBIPAMKey, value)
		if err := h.client.Delete(ctx, pod, client.Preconditions{UID: &pod.UID}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("restart cilium-operator (pod %s/%s): %w", pod.Namespace, pod.Name, err)
		}
	}
	patch, err := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{
		"annotations": map[string]interface{}{ciliumOperatorLBIPAMAnnotation: value}}})
	if err != nil {
		return err
	}
	if err := h.client.Patch(ctx, cm, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("record the restart of cilium-operator on %s/%s: %w", cm.Namespace, cm.Name, err)
	}
	return nil
}

// createdSince tells whether a pod was created at a time or after it; false
// when the time is not known.
func createdSince(pod *corev1.Pod, at time.Time) bool {
	return !at.IsZero() && !pod.CreationTimestamp.Time.Before(at)
}
