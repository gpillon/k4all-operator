package hooks

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
)

// The lease of the Ceph CSI controllers (gpillon/k4all-operator#297). Each
// sidecar of a driver's one controller pod works only while it holds a lease,
// and ceph-csi-operator makes that last 137 seconds. A pod that is stopped
// does not give it back, so the pod that replaces it, on another node when
// its own is drained, attaches no volume until the lease has ended. The
// sidecars have a feature gate that gives it back (ReleaseLeaderElectionOnExit,
// alpha), but they exit at once when the plugin, which stops at the same
// moment, closes its socket: it cannot be relied on. A second copy would wait
// for the same lease.
//
// With more than one node the lease is 35 seconds. A sidecar renews it every
// 4, and tries for 30 before it gives up: an API behind a shared address can be
// without an answer for about 15 while a control plane restarts. By then (4+30)
// the lease has not ended yet. A sidecar that gives up starts again in its pod
// and takes its own lease at once. On one node no pod moves to another one, and
// the drivers keep upstream's lease, which writes less to etcd.
const (
	cephCSILeaseSeconds = 35
	cephCSIRenewSeconds = 30
	cephCSIRetrySeconds = 4
)

// cephCSISidecars are the containers of a driver's controller pod that hold a
// lease.
var cephCSISidecars = []string{"csi-provisioner", "csi-attacher", "csi-resizer", "csi-snapshotter"}

// shortLeaseWanted tells whether the Ceph CSI controllers get k4all's lease:
// while the cluster has more than one node.
func (h *CephCSIDriversHook) shortLeaseWanted(ctx context.Context) (bool, error) {
	nodes := &corev1.NodeList{}
	if err := h.client.List(ctx, nodes); err != nil {
		return false, fmt.Errorf("list nodes: %w", err)
	}
	return len(nodes.Items) > 1, nil
}

// cephCSILeaseValues give every driver of ceph-csi-drivers k4all's lease, as
// arguments of the sidecars: the chart has no value for a Driver's
// leaderElection. ceph-csi-operator puts them after its own, and the last one
// counts. They are the OperatorConfig's defaults, so what an admin sets for a
// container there, or for a driver, takes their place.
func cephCSILeaseValues(values map[string]interface{}) {
	args := nested(values, "operatorConfig", "driverSpecDefaults", "controllerPlugin", "containerExtraArgs")
	for _, sidecar := range cephCSISidecars {
		args[sidecar] = []interface{}{
			fmt.Sprintf("--leader-election-lease-duration=%ds", cephCSILeaseSeconds),
			fmt.Sprintf("--leader-election-renew-deadline=%ds", cephCSIRenewSeconds),
			fmt.Sprintf("--leader-election-retry-period=%ds", cephCSIRetrySeconds),
		}
	}
}
