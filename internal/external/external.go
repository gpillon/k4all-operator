// Package external tells the nodes that were not installed with k4all: another
// Linux with its own kubelet, joined with kubeadm join. k4all runs its
// components on an external node and leaves its operating system alone.
package external

import (
	"fmt"
	"strings"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// What each k4all node says of itself in status.nodeInfo, and always did: the
// image is made from Fedora (Fedora CoreOS before 2.8) and runs its containers
// with CRI-O. An image with another name in /etc/os-release, or with another
// runtime, needs a change here first, in a release that the clusters get
// before it.
const (
	k4allOS      = "Fedora"
	k4allRuntime = "cri-o://"
)

// Is tells whether node is external. The admin's annotation decides
// (NodeExternalAnnotation, "true" or "false"). Without it a node is external
// when it says that it runs another Linux, or another container runtime, than
// a k4all node can. No time is waited for, and no annotation of k4all-upgrade
// counts: a node that has not reported its release (it has just joined, or its
// agent does not run) and may be k4all's is not external, and an upgrade says
// that it waits for its report.
func Is(node *corev1.Node) bool {
	switch strings.ToLower(strings.TrimSpace(node.Annotations[k4allv1alpha1.NodeExternalAnnotation])) {
	case "true":
		return true
	case "false":
		return false
	}
	info := node.Status.NodeInfo
	return info.OSImage != "" && !strings.HasPrefix(info.OSImage, k4allOS) ||
		info.ContainerRuntimeVersion != "" && !strings.HasPrefix(info.ContainerRuntimeVersion, k4allRuntime)
}

// LeftAlone is what a status says of an external node where k4all would change
// a k4all node's operating system.
const LeftAlone = "external node (not installed with k4all): its operating system is left alone"

// Split returns the nodes installed with k4all, and the external ones.
func Split(nodes []corev1.Node) (k4all, others []corev1.Node) {
	for i := range nodes {
		if Is(&nodes[i]) {
			others = append(others, nodes[i])
		} else {
			k4all = append(k4all, nodes[i])
		}
	}
	return k4all, others
}

// Undecided is what to do about the node name that has not reported and is not
// taken for an external one.
func Undecided(name string) string {
	return fmt.Sprintf("If it was not installed with k4all, say so, and its operating system is left alone: "+
		"kubectl annotate node %s %s=true", name, k4allv1alpha1.NodeExternalAnnotation)
}

// KeepOff is the affinity that keeps a pod off the external ones of nodes, nil
// when there is none. One expression for each: a matchFields expression takes
// one name.
func KeepOff(nodes []corev1.Node) *corev1.Affinity {
	_, others := Split(nodes)
	if len(others) == 0 {
		return nil
	}
	var term corev1.NodeSelectorTerm
	for _, n := range others {
		term.MatchFields = append(term.MatchFields, corev1.NodeSelectorRequirement{
			Key: metav1.ObjectNameField, Operator: corev1.NodeSelectorOpNotIn, Values: []string{n.Name}})
	}
	return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{term}}}}
}
