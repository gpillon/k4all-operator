package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/nodesettings"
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
	// An upgrade and the node settings start no node while the request has its
	// Secret (controlPlaneJoins), and it gets none while a node is in its step.
	// Under their lock one of the two is first, and the other sees it.
	defer r.Lock.lock()()
	mine, err := r.secrets(ctx, r.Runner.Namespace, join)
	if err != nil {
		return "", false, 0, err
	}
	holds, err := r.controlPlaneHolds(ctx, len(mine) > 0)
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
// begun: the request has its Secret, so an upgrade waits for it (controlPlaneJoins),
// and only a node that is in its hop all the same, started by hand, counts.
func (r *NodeJoinReconciler) controlPlaneHolds(ctx context.Context, begun bool) (string, error) {
	nodes := &corev1.NodeList{}
	if err := r.reader().List(ctx, nodes); err != nil {
		return "", err
	}
	upgrade := &k4allv1alpha1.ClusterUpgrade{}
	if err := r.reader().Get(ctx, types.NamespacedName{Name: k4allv1alpha1.ClusterUpgradeName}, upgrade); client.IgnoreNotFound(err) != nil {
		return "", err
	}
	if begun {
		upgrade = nil
	}
	if busy := upgradeBusy(upgrade, nodes.Items); busy != "" {
		return "No control plane joins during an upgrade: " + busy + ".", nil
	}
	for i := range nodes.Items {
		if nodesettings.StepRunning(nodes.Items[i].Annotations) {
			return fmt.Sprintf("No control plane joins while a node takes new settings, which can restart it: %s does.", nodes.Items[i].Name), nil
		}
	}
	joins := &k4allv1alpha1.NodeJoinRequestList{}
	if err := r.reader().List(ctx, joins); err != nil {
		return "", err
	}
	if half, _ := halfControlPlane(joins.Items, nodes.Items, r.now()); half != "" {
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
// does not see it. Not for ever, but until then: a join that stopped halfway
// stays like that.
func halfControlPlane(joins []k4allv1alpha1.NodeJoinRequest, nodes []corev1.Node, now time.Time) (node string, until time.Time) {
	for i := range joins {
		j := &joins[i]
		if j.Spec.Role != k4allv1alpha1.NodeJoinControl || j.Status.Phase != k4allv1alpha1.NodeJoinJoined || j.Status.CompletionTime == nil ||
			!now.Before(j.Status.CompletionTime.Add(nodeJoinSlow)) {
			continue
		}
		if slices.ContainsFunc(nodes, func(n corev1.Node) bool { return n.Name == j.Status.NodeName && !isControlPlane(&n) }) {
			return j.Status.NodeName, j.Status.CompletionTime.Add(nodeJoinSlow)
		}
	}
	return "", time.Time{}
}

// controlPlaneJoins says which control plane joins the cluster, for an upgrade
// and the node settings, "" for none: neither starts a node then. etcd takes the
// new member some minutes after the machine began, and the join stops halfway
// when another control plane reboots in that moment.
//
// A request holds them from its Secret on, which it makes under their lock
// (certificateKey), until it ends; a code or a file too, which anybody can use at
// any time. After that its Node does, until kubeadm is done. One that waits, or is
// deleted, holds nothing. Each has an end that needs nobody to write it.
func controlPlaneJoins(ctx context.Context, live client.Reader, namespace string, nodes []corev1.Node, now time.Time) (string, error) {
	const wait = "waiting for the new control plane %s: no node starts while it joins, at most until %s%s"
	list := &k4allv1alpha1.NodeJoinRequestList{}
	if err := live.List(ctx, list); err != nil {
		return "", fmt.Errorf("list NodeJoinRequests: %w", err)
	}
	joins := slices.DeleteFunc(list.Items, func(j k4allv1alpha1.NodeJoinRequest) bool {
		return j.Spec.Role != k4allv1alpha1.NodeJoinControl || !j.DeletionTimestamp.IsZero()
	})
	for i := range joins {
		j := &joins[i]
		var until time.Time
		switch {
		case joinClosed(j):
			continue
		case j.Status.Phase == k4allv1alpha1.NodeJoinReady && j.Status.ExpiresAt != nil:
			until = j.Status.ExpiresAt.Add(nodeJoinRegister)
		default:
			made := &corev1.SecretList{}
			if err := live.List(ctx, made, client.InNamespace(namespace), client.MatchingLabels{nodeJoinLabel: nodeJoinID(j)}); err != nil {
				return "", fmt.Errorf("list the Secrets of the NodeJoinRequest %s: %w", j.Name, err)
			}
			ttl, err := time.ParseDuration(j.Spec.TTL)
			if len(made.Items) == 0 || err != nil {
				continue
			}
			until = made.Items[0].CreationTimestamp.Add(ttl)
		}
		if now.Before(until) {
			return fmt.Sprintf(wait, "of the NodeJoinRequest "+j.Name, until.UTC().Format(time.RFC3339), ". To go on now, delete the request, which ends the join"), nil
		}
	}
	if half, until := halfControlPlane(joins, nodes, now); half != "" {
		return fmt.Sprintf(wait, half+", whose member of etcd starts", until.UTC().Format(time.RFC3339), ""), nil
	}
	return "", nil
}

// stillUploads is the status while the pod of the upload runs. One that looks
// at the members of etcd again leaves what the last look found.
func stillUploads(join *k4allv1alpha1.NodeJoinRequest) {
	if !strings.Contains(join.Status.Message, memberAgain) {
		join.Status.Message = "A control plane uploads the certificates of the cluster, encrypted, for the new one." + ofTheDisk(join)
	}
	join.Status.Phase = k4allv1alpha1.NodeJoinPending
}

// heldByMember: the pod did not upload the certificates because of the members of
// etcd. The request waits, and what was made of the key is gone, so that no
// upgrade waits for it meanwhile.
func (r *NodeJoinReconciler) heldByMember(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest, out runnerOutcome, where string) (held bool, requeue time.Duration, err error) {
	var report struct {
		Exit int          `json:"exit"`
		Left []etcdMember `json:"left"`
	}
	if out.result == "" || json.Unmarshal([]byte(out.result), &report) != nil || report.Exit != uploadHeld {
		return false, 0, nil
	}
	join.Status.Phase, join.Status.Message = k4allv1alpha1.NodeJoinPending, memberLeft(report.Left, where)+ofTheDisk(join)
	if !out.ended {
		return true, nodeJoinPoll, nil // the pod ends in a moment
	}
	if left, err := r.clean(ctx, join); err != nil || left {
		return true, nodeJoinPoll, err
	}
	return true, nodeJoinIdle, nil
}

// memberLeft says why etcd takes no new member although each control plane has
// its own: one is left of a node that is gone (uploadCertificatesScript). where
// is a control plane, "" for left when etcd did not answer there.
func memberLeft(left []etcdMember, where string) string {
	const etcdctl = "kubectl -n kube-system exec etcd-%s -- etcdctl --cacert /etc/kubernetes/pki/etcd/ca.crt " +
		"--cert /etc/kubernetes/pki/etcd/peer.crt --key /etc/kubernetes/pki/etcd/peer.key member "
	if len(left) == 0 {
		return fmt.Sprintf("etcd, the database of the cluster, does not tell its members on %s, and one that is left of a node that is gone stops the join. Look yourself: "+
			etcdctl+"list. "+memberAgain, where, where)
	}
	m := left[0]
	name := m.Name
	if name == "" {
		name = "at " + m.Peer + ", which never started"
	}
	id, _ := strconv.ParseUint(m.ID, 10, 64)
	return fmt.Sprintf("etcd, the database of the cluster, still has the member %s, and no control plane of the cluster has that name. etcd takes no new member while one is missing. "+
		"If that machine is gone for good, take its member out: "+etcdctl+"remove %x. If it still runs, restart its kubelet, and its Node comes back. "+
		memberAgain, name, where, id)
}

// memberAgain ends both. They stay in the status while the request looks again.
const memberAgain = "The request looks again every minute."

// etcdMember is a member of etcd as uploadCertificatesScript prints it.
type etcdMember struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Peer string `json:"peer"`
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
	if holds, err := r.controlPlaneHolds(ctx, true); holds != "" || err != nil {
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
