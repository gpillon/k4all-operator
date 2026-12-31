package readiness

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// What the drain of the only control plane leaves on its node. While that node
// is away the cluster has no API, so nothing starts anywhere: a pod that no
// other node can take comes back with the node and not before. To evict it only
// makes it be away for longer, for the whole drain and not for the reboot
// alone, and what the other nodes need to reach the API server (the cluster's
// DNS, a pod that connects them) can be one of those. So that drain moves what
// another node can take, and the rest stops at the reboot, as every pod of a
// cluster with one node does.

// LostAfter is how long a node may be not Ready and still count as one that
// takes pods. After it the drain of the only control plane waits for nothing
// there: a pod that fits on lost nodes alone stays, and with every other node
// lost all of them do, so that the hop is asked for. It is counted from the
// change of the node's condition Ready, which Kubernetes makes less than a
// minute after the node's last sign.
const LostAfter = 2 * time.Minute

// The pods of the cluster's DNS, as kubeadm labels them.
const (
	dnsNamespace = "kube-system"
	dnsLabel     = "k8s-app"
	dnsApp       = "kube-dns"
)

// OnlyControlPlane tells whether node is the only control plane of a cluster
// that has other nodes. One that is lost or being deleted counts as another.
func OnlyControlPlane(nodes []corev1.Node, node string) bool {
	found := false
	for i := range nodes {
		if isControlPlane(&nodes[i]) != (nodes[i].Name == node) {
			return false
		}
		found = found || nodes[i].Name == node
	}
	return found && len(nodes) > 1
}

// isControlPlane tells whether n is a control plane: k4all-upgrade says so, or
// the control-plane label does.
func isControlPlane(n *corev1.Node) bool {
	role := n.Annotations[k4allv1alpha1.NodeTypeAnnotation]
	_, labelled := n.Labels["node-role.kubernetes.io/control-plane"]
	return labelled || role == "bootstrap" || role == "control"
}

// CollectPlacement is Collect for Stay alone: the nodes, the pods and their
// volumes.
func CollectPlacement(ctx context.Context, c client.Reader) (*Snapshot, error) {
	nodes, pods := &corev1.NodeList{}, &corev1.PodList{}
	pvcs, pvs := &corev1.PersistentVolumeClaimList{}, &corev1.PersistentVolumeList{}
	for what, list := range map[string]client.ObjectList{
		"nodes": nodes, "pods": pods, "PersistentVolumeClaims": pvcs, "PersistentVolumes": pvs,
	} {
		if err := c.List(ctx, list); err != nil {
			return nil, fmt.Errorf("list %s: %w", what, err)
		}
	}
	return &Snapshot{Nodes: nodes.Items, Pods: pods.Items, PVCs: pvcs.Items, PVs: pvs.Items}, nil
}

// Stay says which pods of node (namespace/name) its drain leaves there, and
// why, for the only control plane of several nodes; nil for any other node,
// whose drain moves them all. The pods no drain moves (DaemonSet, static,
// finished) are not named.
func Stay(s *Snapshot, node string, now time.Time) map[string]string {
	if !OnlyControlPlane(s.Nodes, node) {
		return nil
	}
	return newState(s, "").staying(node, now)
}

// staying is Stay on the state as it is now.
func (st *state) staying(node string, now time.Time) map[string]string {
	out := map[string]string{}
	var dns []*simPod
	for _, p := range st.onNode(node) {
		if !p.moves() {
			continue
		}
		if p.isDNS() {
			dns = append(dns, p)
		}
		if why := st.staysOn(p, node, now); why != "" {
			out[p.key] = why
		}
	}
	if keep := keptDNS(dns, out); keep != nil && out[keep.key] == "" {
		out[keep.key] = "the cluster's DNS keeps a pod here"
	}
	return out
}

// staysOn says why p stays on node: "" when another node can take it.
func (st *state) staysOn(p *simPod, node string, now time.Time) string {
	if p.self {
		return "without the API of this node the operator can do nothing elsewhere"
	}
	if p.bare {
		// To evict it is to delete it, wherever it fits. One that no kubelet
		// starts again (restartPolicy) does not come back with its node either:
		// it waits for the admin (BarePod).
		if p.startsAgain() {
			return "it declares no controller, so nothing makes it again elsewhere"
		}
		return ""
	}
	misfits := map[string]misfit{}
	for _, name := range st.nodeNames {
		if name == node {
			continue
		}
		m := st.takes(p, st.nodes[name], now)
		if m == 0 {
			return ""
		}
		misfits[name] = m
	}
	return "no other node takes it (" + misfitText(misfits) + ")"
}

// startsAgain tells whether the kubelet starts the pod's containers again after
// a reboot.
func (p *simPod) startsAgain() bool {
	return p.pod.Spec.RestartPolicy == "" || p.pod.Spec.RestartPolicy == corev1.RestartPolicyAlways
}

// takes tells which filters keep p off n for as long as nothing else changes.
// Two things that pass do not count: a node not Ready for less than LostAfter,
// and one that is full now. How full a node is says a request, not whether the
// pod can run there: others end, scale down or are preempted. A resource that n
// does not have, or has less of than p asks, does count.
func (st *state) takes(p *simPod, n *corev1.Node, now time.Time) misfit {
	m := st.fits(p, withoutLostTaints(n))&^misfitResources | tooBig(p, n)
	if m&misfitNotReady != 0 && now.Sub(readySince(n)) < LostAfter {
		m &^= misfitNotReady
	}
	return m
}

// tooBig is misfitResources when p asks n for more than it has for all pods.
func tooBig(p *simPod, n *corev1.Node) misfit {
	if roomIn(n.Status.Allocatable, nil, 0, p.requests) {
		return 0
	}
	return misfitResources
}

// readySince is when the node's condition Ready last changed; zero when it has
// none.
func readySince(n *corev1.Node) time.Time {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.LastTransitionTime.Time
		}
	}
	return time.Time{}
}

// withoutLostTaints is n without the taints Kubernetes gives a node that is not
// Ready: they follow its condition, which is read itself.
func withoutLostTaints(n *corev1.Node) *corev1.Node {
	out := *n
	out.Spec.Taints = nil
	for _, t := range n.Spec.Taints {
		if t.Key != corev1.TaintNodeNotReady && t.Key != corev1.TaintNodeUnreachable {
			out.Spec.Taints = append(out.Spec.Taints, t)
		}
	}
	return &out
}

// isDNS tells whether p is a pod of the cluster's DNS.
func (p *simPod) isDNS() bool {
	return p.pod.Namespace == dnsNamespace && p.pod.Labels[dnsLabel] == dnsApp
}

// keptDNS is the pod of the cluster's DNS that stays on the node, of those
// there: a Ready one before any other, then one that stays anyway, then the
// oldest. nil when there is none.
func keptDNS(pods []*simPod, stays map[string]string) *simPod {
	better := func(p, q *simPod) bool {
		if p.ready() != q.ready() {
			return p.ready()
		}
		if (stays[p.key] != "") != (stays[q.key] != "") {
			return stays[p.key] != ""
		}
		a, b := p.pod.CreationTimestamp, q.pod.CreationTimestamp
		if !a.Equal(&b) {
			return a.Before(&b)
		}
		return p.key < q.key
	}
	var best *simPod
	for _, p := range pods {
		if best == nil || better(p, best) {
			best = p
		}
	}
	return best
}
