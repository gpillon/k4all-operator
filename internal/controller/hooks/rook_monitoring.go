package hooks

import (
	"context"
	_ "embed"
	"fmt"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The Ceph metrics for a Prometheus the cluster runs, opt-in
// (features.rook.monitoring, gpillon/k4all#122). They exist already: the
// mgr's prometheus module on rook-ceph-mgr:9283, ceph-exporter on 9926.
// Turned on, k4all owns:
//   - the rook-ceph value monitoring.enabled, which creates the RBAC of
//     Rook's ServiceMonitors;
//   - in the CephCluster it created, spec.monitoring.enabled and
//     spec.labels.monitoring (keepOwnedFields): Rook then creates its
//     ServiceMonitors, with those labels;
//   - the PrometheusRule rook-ceph/k4all-ceph-alerts, Rook's own alert
//     rules (rook_alert_rules.yaml) with the labels.
//
// All of it needs the Prometheus Operator's APIs; k4all ships none. Turned
// off, the PrometheusRule is deleted, the value goes back to the release's,
// and the CephCluster's fields go with k4all's next apply of them.

const (
	monitoringAPIVersion  = "monitoring.coreos.com/v1"
	serviceMonitorKind    = "ServiceMonitor"
	prometheusRuleKind    = "PrometheusRule"
	cephAlertRulesName    = "k4all-ceph-alerts"
	prometheusOperatorMsg = "monitoring.coreos.com ServiceMonitor and PrometheusRule are not served: " +
		"install a Prometheus Operator (k4all ships none)"
)

//go:embed rook_alert_rules.yaml
var rookAlertRules []byte

// rookMonitoring is features.rook.monitoring and what the cluster serves of
// the Prometheus Operator's APIs.
type rookMonitoring struct {
	enabled bool
	labels  map[string]string
	// served: the cluster serves ServiceMonitor and PrometheusRule.
	served bool
}

// on tells whether k4all runs the metrics: turned on, with a Prometheus
// Operator.
func (m rookMonitoring) on() bool { return m.enabled && m.served }

// RookMonitoring is the RookMonitoring condition's status: whether the
// metrics run, and why not.
type RookMonitoring struct {
	// Running: enabled, with a Prometheus Operator.
	Running bool
	Reason  string
	Message string
}

// monitoring reads features.rook.monitoring and, when it is on, whether the
// cluster serves the Prometheus Operator's APIs.
func (h *RookHook) monitoring(ctx context.Context, config k4allv1alpha1.ClusterConfigSpec) (rookMonitoring, error) {
	return readRookMonitoring(ctx, h.client, config)
}

func readRookMonitoring(ctx context.Context, c client.Client, config k4allv1alpha1.ClusterConfigSpec) (rookMonitoring, error) {
	m := rookMonitoring{}
	if rook := config.Features.Rook; rook != nil && rook.Monitoring != nil {
		m.enabled, m.labels = rook.Monitoring.Enabled, rook.Monitoring.Labels
	}
	if !m.enabled {
		return m, nil
	}
	served, err := PrometheusOperatorServed(ctx, c)
	m.served = served
	return m, err
}

// PrometheusOperatorServed tells whether the cluster serves the Prometheus
// Operator's ServiceMonitor and PrometheusRule.
func PrometheusOperatorServed(ctx context.Context, c client.Client) (bool, error) {
	for _, kind := range []string{serviceMonitorKind, prometheusRuleKind} {
		list := &unstructured.UnstructuredList{}
		list.SetAPIVersion(monitoringAPIVersion)
		list.SetKind(kind + "List")
		err := c.List(ctx, list, client.InNamespace(rookNamespace), client.Limit(1))
		switch {
		case kindNotServed(err):
			return false, nil
		case err != nil:
			return false, fmt.Errorf("list %ss: %w", kind, err)
		}
	}
	return true, nil
}

// ReadRookMonitoring is the RookMonitoring condition of features.rook.
func ReadRookMonitoring(ctx context.Context, c client.Client, config k4allv1alpha1.ClusterConfigSpec) (RookMonitoring, error) {
	m, err := readRookMonitoring(ctx, c, config)
	switch {
	case err != nil:
		return RookMonitoring{}, err
	case !m.enabled:
		return RookMonitoring{Reason: k4allv1alpha1.ReasonRookMonitoringDisabled,
			Message: "features.rook.monitoring is off: k4all creates no ServiceMonitor or alert rule"}, nil
	case !m.served:
		return RookMonitoring{Reason: k4allv1alpha1.ReasonPrometheusOperatorMissing, Message: prometheusOperatorMsg}, nil
	}
	message := "Rook's ServiceMonitors and the PrometheusRule " + rookNamespace + "/" + cephAlertRulesName
	if len(m.labels) > 0 {
		message += ", labelled " + labelList(m.labels)
	}
	state, err := ReadRookCluster(ctx, c, config)
	if err != nil {
		return RookMonitoring{}, err
	}
	if state.CephCluster != nil && state.Seeded != seedCreated {
		message += fmt.Sprintf("; CephCluster %s is not one k4all created: its admins set spec.monitoring there", state.Name)
	}
	return RookMonitoring{Running: true, Reason: k4allv1alpha1.ReasonRookMonitoringEnabled, Message: message}, nil
}

// labelList is labels as "k=v, k=v", by key.
func labelList(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+labels[k])
	}
	return strings.Join(parts, ", ")
}

// cephAlertRules is the PrometheusRule k4all-ceph-alerts: Rook's alert
// rules, under k4all's name and with the labels the cluster's Prometheus
// selects it by.
func cephAlertRules(labels map[string]string) (*unstructured.Unstructured, error) {
	rules := &unstructured.Unstructured{}
	if err := yaml.Unmarshal(rookAlertRules, &rules.Object); err != nil {
		return nil, fmt.Errorf("parse the alert rules of Rook: %w", err)
	}
	meta := map[string]interface{}{"name": cephAlertRulesName, "namespace": rookNamespace}
	all := map[string]interface{}{"app.kubernetes.io/managed-by": "k4all-operator"}
	for k, v := range labels {
		all[k] = v
	}
	meta["labels"] = all
	rules.Object["metadata"] = meta
	return rules, nil
}

// syncAlertRules applies k4all's PrometheusRule while the metrics run, and
// deletes it otherwise.
func (h *RookHook) syncAlertRules(ctx context.Context, m rookMonitoring) error {
	if m.on() {
		rules, err := cephAlertRules(m.labels)
		if err != nil {
			return err
		}
		if err := h.client.Apply(ctx, client.ApplyConfigurationFromUnstructured(rules),
			client.FieldOwner(ownedFieldManager), client.ForceOwnership); err != nil {
			return fmt.Errorf("apply the PrometheusRule %s/%s: %w", rookNamespace, cephAlertRulesName, err)
		}
		return nil
	}
	rules := &unstructured.Unstructured{}
	rules.SetAPIVersion(monitoringAPIVersion)
	rules.SetKind(prometheusRuleKind)
	rules.SetNamespace(rookNamespace)
	rules.SetName(cephAlertRulesName)
	if err := h.client.Delete(ctx, rules); err != nil && !apierrors.IsNotFound(err) && !kindNotServed(err) {
		return fmt.Errorf("delete the PrometheusRule %s/%s: %w", rookNamespace, cephAlertRulesName, err)
	}
	return nil
}

// PreInstall turns the rook-ceph value monitoring.enabled on while the
// metrics run: the chart then creates the RBAC of Rook's ServiceMonitors.
// Off, the release's value applies.
func (h *RookHook) PreInstall(ctx context.Context, _ string, _ k4allv1alpha1.ComponentSpec,
	config k4allv1alpha1.ClusterConfigSpec, values map[string]interface{}) (map[string]interface{}, error) {
	m, err := h.monitoring(ctx, config)
	if err != nil {
		return nil, err
	}
	if m.on() {
		nested(values, "monitoring")["enabled"] = true
	}
	return values, nil
}

// ClusterInputs: with monitoring turned on, whether the cluster serves the
// Prometheus Operator's APIs, so rook-ceph is applied again once it does
// (or no longer does).
func (h *RookHook) ClusterInputs(ctx context.Context, _ k4allv1alpha1.ComponentSpec,
	config k4allv1alpha1.ClusterConfigSpec) (string, error) {
	m, err := h.monitoring(ctx, config)
	if err != nil || !m.enabled {
		return "", err
	}
	return fmt.Sprintf("prometheus-operator=%t", m.served), nil
}
