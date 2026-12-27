package readiness

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// controlPlaneLabel is on the Nodes of the control planes, as kubeadm sets it.
const controlPlaneLabel = "node-role.kubernetes.io/control-plane"

// IsEtcdMember tells whether p is the static pod of an etcd member on a control
// plane, as kubeadm makes it: not a pod of a backup with the same labels.
func IsEtcdMember(p *corev1.Pod) bool {
	_, static := p.Annotations[corev1.MirrorPodAnnotationKey]
	return static && p.Namespace == "kube-system" && p.Labels["component"] == "etcd" && p.Labels["tier"] == "control-plane"
}

// etcdAway are the members of etcd that are away on other nodes, when the reboot
// of name takes etcd's quorum with them (#260): the API then stops, and does not
// come back while they are away. The Node says nothing of it: Ready is the kubelet
// and the pod network. The pod's Ready condition does, since its probe is etcd's
// /readyz, which reads with the agreement of the other members. A control plane
// with no such pod is a member that is away, when the others have one.
//
// None for a worker, for a node whose own member is the one that is away (its
// reboot takes nothing more), with fewer than 3 control planes (every reboot takes
// the quorum of 2, and nothing helps), and with an etcd outside the cluster.
func (c *checker) etcdAway(name string) []Finding {
	if c.o.NoReboot || !controlPlane(c.st.nodes[name]) {
		return nil
	}
	pods := map[string]*corev1.Pod{}
	for i := range c.st.snap.Pods {
		if p := &c.st.snap.Pods[i]; IsEtcdMember(p) {
			pods[p.Spec.NodeName] = p
		}
	}
	members, ready := 0, 0
	var away []string
	for _, node := range c.st.nodeNames {
		if !controlPlane(c.st.nodes[node]) {
			continue
		}
		members++
		switch {
		case node == name:
		case pods[node] != nil && podIsReady(pods[node]):
			ready++
		default:
			away = append(away, node)
		}
	}
	quorum := members/2 + 1
	if len(pods) == 0 || members < 3 || ready >= quorum || !podIsReady(pods[name]) {
		return nil
	}
	ref, why := nodeRef(away[0]), "has no pod on "
	if p := pods[away[0]]; p != nil {
		ref, why = podKey(p).ref(), "is not Ready on "
	}
	return []Finding{finding(k4allv1alpha1.FindingBlocks, KindEtcdMemberAway, ref,
		fmt.Sprintf("etcd %s%s: the reboot of %s would leave %d of %d members, etcd needs %d, and the Kubernetes API would stop",
			why, strings.Join(away, ", "), name, ready, members, quorum))}
}

func controlPlane(n *corev1.Node) bool {
	if n == nil {
		return false
	}
	_, ok := n.Labels[controlPlaneLabel]
	return ok
}

func podIsReady(p *corev1.Pod) bool {
	if p == nil || p.DeletionTimestamp != nil {
		return false
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}
