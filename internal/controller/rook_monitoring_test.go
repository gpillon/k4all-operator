package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// RookMonitoring is on the ClusterConfig while Rook is on: Disabled while
// features.rook.monitoring is off, Enabled (True) with the labels once on.
// The case without a Prometheus Operator is the hooks package's
// (TestRookMonitoring_WithoutAPrometheusOperator): a fake client serves
// every kind.
func TestRookMonitoringCondition(t *testing.T) {
	r := &ReleaseReconciler{Client: fake.NewClientBuilder().WithScheme(gateScheme(t)).Build(), Log: logr.Discard()}

	config := rookOn("")
	cond, set := r.rookMonitoringCondition(context.Background(), &config)
	if !set || cond.Type != k4allv1alpha1.ConditionRookMonitoring || cond.Status != metav1.ConditionFalse ||
		cond.Reason != k4allv1alpha1.ReasonRookMonitoringDisabled || cond.ObservedGeneration != 4 {
		t.Errorf("monitoring off: %+v (set %t)", cond, set)
	}

	config.Spec.Features.Rook.Monitoring = &k4allv1alpha1.RookMonitoring{
		Enabled: true, Labels: map[string]string{"release": "kube-prometheus-stack", "team": "storage"},
	}
	cond, _ = r.rookMonitoringCondition(context.Background(), &config)
	if cond.Status != metav1.ConditionTrue || cond.Reason != k4allv1alpha1.ReasonRookMonitoringEnabled ||
		!strings.Contains(cond.Message, "rook-ceph/k4all-ceph-alerts, labelled release=kube-prometheus-stack, team=storage") {
		t.Errorf("monitoring on: %s (%s): %s", cond.Status, cond.Reason, cond.Message)
	}

	config.Spec.Features.Rook.Enabled = false
	if _, set := r.rookMonitoringCondition(context.Background(), &config); set {
		t.Error("RookMonitoring set with Rook off")
	}
}
