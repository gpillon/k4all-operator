package controller

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/remediation"
)

// The upgrade's metrics, in controller-runtime's registry (served on
// /metrics), set from the ClusterUpgrade status at every reconcile.
// The remediations of the node-settings rollout are set from the
// ClusterConfig status. Alerting rules on top of them are a later phase.
var (
	upgradeFindings = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "k4all_upgrade_findings",
		Help: "Findings of the last readiness check, by node (empty for the cluster's) and severity.",
	}, []string{"node", "severity"})
	upgradeNodeBlocked = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "k4all_upgrade_node_blocked",
		Help: "1 while the upgrade waits on the node for this reason (DrainBlocked, WaitingForApproval, Remediating, Restoring, RestoreFailed), else 0.",
	}, []string{"node", "reason"})
	// The ClusterUpgrade's operation is empty: to Prometheus an empty label is
	// none, and the series is the one from before the rollout's was counted.
	remediationsActive = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "k4all_remediations_active",
		Help: "Remediation records neither Restored nor Superseded: what k4all changed on other objects and must still put back, " +
			"or that failed, by operation (empty for the ClusterUpgrade, node-settings for the node-settings rollout).",
	}, []string{"operation"})
)

// The operations of k4all_remediations_active.
const (
	upgradeOperation = ""
	rolloutOperation = "node-settings"
)

// blockedReasons are the node reasons k4all_upgrade_node_blocked reports.
var blockedReasons = []k4allv1alpha1.NodeUpgradeReason{
	k4allv1alpha1.NodeReasonDrainBlocked, k4allv1alpha1.NodeReasonWaitingForApproval, k4allv1alpha1.NodeReasonRemediating,
	k4allv1alpha1.NodeReasonRestoring, k4allv1alpha1.NodeReasonRestoreFailed,
}

func init() {
	metrics.Registry.MustRegister(upgradeFindings, upgradeNodeBlocked, remediationsActive)
}

// recordUpgradeMetrics sets the metrics from a ClusterUpgrade status.
func recordUpgradeMetrics(status k4allv1alpha1.ClusterUpgradeStatus) {
	upgradeFindings.Reset()
	if r := status.Readiness; r != nil {
		count := func(node string, s k4allv1alpha1.ReadinessSummary) {
			upgradeFindings.WithLabelValues(node, string(k4allv1alpha1.FindingBlocks)).Set(float64(s.Blocks))
			upgradeFindings.WithLabelValues(node, string(k4allv1alpha1.FindingDisrupts)).Set(float64(s.Disrupts))
			upgradeFindings.WithLabelValues(node, string(k4allv1alpha1.FindingInfo)).Set(float64(s.Info))
		}
		var cluster k4allv1alpha1.ReadinessSummary
		for _, f := range r.Cluster {
			switch f.Severity {
			case k4allv1alpha1.FindingBlocks:
				cluster.Blocks++
			case k4allv1alpha1.FindingDisrupts:
				cluster.Disrupts++
			default:
				cluster.Info++
			}
		}
		count("", cluster)
		for _, n := range r.Nodes {
			count(n.Name, n.Summary)
		}
	}
	upgradeNodeBlocked.Reset()
	for _, n := range status.Nodes {
		for _, reason := range blockedReasons {
			v := 0.0
			if n.Reason == reason {
				v = 1
			}
			upgradeNodeBlocked.WithLabelValues(n.Name, string(reason)).Set(v)
		}
	}
	recordActiveRemediations(upgradeOperation, status.Remediations)
}

// recordActiveRemediations sets how many of the records of operation are
// active.
func recordActiveRemediations(operation string, records []k4allv1alpha1.RemediationRecordStatus) {
	active := 0
	for _, rec := range records {
		if remediation.Active(rec) {
			active++
		}
	}
	remediationsActive.WithLabelValues(operation).Set(float64(active))
}
