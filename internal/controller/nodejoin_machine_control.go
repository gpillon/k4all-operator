package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/readiness"
)

// A machine that waits in Cloister becomes a control plane (gpillon/k4all#561).
// It gets the key of the cluster's certificates, so more has to be right than
// for a worker, and all of it before its disk is erased.

// networkStartAllowed: the machine of the request may have started over the
// network, or through its baseboard controller. A control plane may not, whatever
// the request says. This is the one place that decides it.
func networkStartAllowed(join *k4allv1alpha1.NodeJoinRequest) bool {
	return join.Spec.Machine.AllowNetworkStart && join.Spec.Role != k4allv1alpha1.NodeJoinControl
}

// machineForRole is machineHost. That the cluster can never take a control plane
// is said before anything of the machine.
func (r *NodeJoinReconciler) machineForRole(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest) (host *cloisterHost, refusal string, err error) {
	if join.Spec.Role == k4allv1alpha1.NodeJoinControl {
		if alone, err := r.noSharedAddress(ctx); alone != "" || err != nil {
			return nil, alone, err
		}
	}
	return r.machineHost(ctx, join)
}

// certificateKey is controlPlaneKey for a request of any form that may be for a
// control plane. A worker has none, and does not wait. While the cluster cannot
// take a control plane, the request waits, and what was made of the key before
// is gone. wait: also when the request ended here. An open join is not asked.
func (r *NodeJoinReconciler) certificateKey(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest) (key string, wait bool, requeue time.Duration, err error) {
	if join.Spec.Role != k4allv1alpha1.NodeJoinControl {
		return "", false, 0, nil
	}
	// First what never passes: it is not waited for.
	if never, err := r.noSharedAddress(ctx); err != nil {
		return "", false, 0, err
	} else if never != "" {
		requeue, err = r.close(ctx, join, k4allv1alpha1.NodeJoinFailed, never+ofTheDisk(join))
		return "", true, requeue, err
	}
	holds, err := r.controlPlaneHolds(ctx)
	if err != nil {
		return "", false, 0, err
	}
	if holds == "" {
		key, requeue, err = r.controlPlaneKey(ctx, join)
		return key, key == "", requeue, err
	}
	if left, err := r.clean(ctx, join); err != nil || left {
		return "", true, nodeJoinPoll, err
	}
	join.Status.Phase, join.Status.Message = k4allv1alpha1.NodeJoinPending, holds+" The request waits until that is over."+ofTheDisk(join)
	return "", true, nodeJoinPoll * 5, nil
}

// controlPlaneHolds says why the cluster cannot take a control plane now, ""
// when it can. kubeadm finds the same, but on a machine that is erased by then.
func (r *NodeJoinReconciler) controlPlaneHolds(ctx context.Context) (string, error) {
	nodes := &corev1.NodeList{}
	if err := r.reader().List(ctx, nodes); err != nil {
		return "", err
	}
	upgrade := &k4allv1alpha1.ClusterUpgrade{}
	if err := r.reader().Get(ctx, types.NamespacedName{Name: k4allv1alpha1.ClusterUpgradeName}, upgrade); client.IgnoreNotFound(err) != nil {
		return "", err
	}
	if busy := upgradeBusy(upgrade, nodes.Items); busy != "" {
		return "No control plane joins during an upgrade: " + busy + ".", nil
	}
	joins := &k4allv1alpha1.NodeJoinRequestList{}
	if err := r.reader().List(ctx, joins); err != nil {
		return "", err
	}
	if half := r.halfControlPlane(joins.Items, nodes.Items); half != "" {
		return fmt.Sprintf("One control plane joins at a time, and %s is none yet: its member of etcd starts.", half), nil
	}
	pods := &corev1.PodList{}
	if err := r.reader().List(ctx, pods, client.InNamespace(kubeSystemNamespace), client.MatchingLabels{"component": "etcd"}); err != nil {
		return "", err
	}
	if away := etcdMembersAway(nodes.Items, pods.Items); len(away) > 0 {
		return fmt.Sprintf("etcd, the database of the cluster, takes a new member only when all of its members are there, and the one on %s is not "+
			"Ready. If that node is gone for good, take it out of etcd and delete its Node.", strings.Join(away, ", ")), nil
	}
	return "", nil
}

// halfControlPlane is a node that joined for a control plane and that kubeadm
// has not labelled as one yet, "" for none. Its request has ended with its Node,
// and its member of etcd comes after that: until it has a pod, etcdMembersAway
// does not see it. Not for ever: a join that stopped halfway stays like that.
func (r *NodeJoinReconciler) halfControlPlane(joins []k4allv1alpha1.NodeJoinRequest, nodes []corev1.Node) string {
	for i := range joins {
		j := &joins[i]
		if j.Spec.Role != k4allv1alpha1.NodeJoinControl || j.Status.Phase != k4allv1alpha1.NodeJoinJoined || j.Status.CompletionTime == nil ||
			!r.now().Before(j.Status.CompletionTime.Add(nodeJoinSlow)) {
			continue
		}
		if slices.ContainsFunc(nodes, func(n corev1.Node) bool { return n.Name == j.Status.NodeName && !isControlPlane(&n) }) {
			return j.Status.NodeName
		}
	}
	return ""
}

// etcdMembersAway are the nodes whose member of etcd is not Ready, or not there.
// None when no node has one: etcd is outside the cluster.
func etcdMembersAway(nodes []corev1.Node, pods []corev1.Pod) []string {
	ready := map[string]bool{}
	for i := range pods {
		if p := &pods[i]; readiness.IsEtcdMember(p) {
			ready[p.Spec.NodeName] = p.DeletionTimestamp.IsZero() && slices.ContainsFunc(p.Status.Conditions, func(c corev1.PodCondition) bool {
				return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
			})
		}
	}
	if len(ready) == 0 {
		return nil
	}
	for i := range nodes {
		if _, has := ready[nodes[i].Name]; !has && isControlPlane(&nodes[i]) {
			ready[nodes[i].Name] = false
		}
	}
	var away []string
	for node, is := range ready {
		if !is {
			away = append(away, node)
		}
	}
	slices.Sort(away)
	return away
}

// controlPlaneLost says why the machine of an open request, which has nothing
// yet, could not join as a control plane any more. "" when it can.
func (r *NodeJoinReconciler) controlPlaneLost(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest) (string, error) {
	if holds, err := r.controlPlaneHolds(ctx); holds != "" || err != nil {
		return holds, err
	}
	codes, err := r.secrets(ctx, r.Runner.Namespace, join)
	if err != nil {
		return "", err
	}
	for i := range codes {
		if certs, err := r.uploadedCertificates(ctx, string(codes[i].Data[nodeJoinCertificateKey])); certs != nil || err != nil {
			return "", err
		}
	}
	return "The certificates of the cluster that were uploaded for it are gone: somebody deleted them, or made another upload (generate_join.sh control).", nil
}
