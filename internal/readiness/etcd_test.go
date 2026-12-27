package readiness

import (
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// etcdMember is the static pod of the etcd member on node, as the kubelet shows it.
func etcdMember(node string, ready corev1.ConditionStatus) corev1.Pod {
	p := pod("etcd-"+node, node, withLabels("component", "etcd", "tier", "control-plane"))
	p.Namespace = "kube-system"
	p.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "x"}
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}}
	return p
}

// A member of etcd is away: the control planes whose reboot takes the quorum with
// it are held, and no other node (#260). An answer lets a person go on.
func TestEtcdMemberAwayHoldsTheOtherControlPlanes(t *testing.T) {
	const up, down, none = corev1.ConditionTrue, corev1.ConditionFalse, corev1.ConditionStatus("")
	for name, tc := range map[string]struct {
		members []corev1.ConditionStatus // of cp-0, cp-1, ...; none: no pod
		opts    Options
		held    []string
		says    string
	}{
		"three members":                      {members: []corev1.ConditionStatus{up, up, up}},
		"one of three is away":               {members: []corev1.ConditionStatus{down, up, up}, held: []string{"cp-1", "cp-2"}, says: "etcd is not Ready on cp-0: the reboot of cp-1 would leave 1 of 3 members, etcd needs 2"},
		"its pod is not there":               {members: []corev1.ConditionStatus{none, up, up}, held: []string{"cp-1", "cp-2"}, says: "etcd has no pod on cp-0: the reboot"},
		"one of five: the others are enough": {members: []corev1.ConditionStatus{down, up, up, up, up}},
		"two of five are away":               {members: []corev1.ConditionStatus{down, down, up, up, up}, held: []string{"cp-2", "cp-3", "cp-4"}, says: "etcd is not Ready on cp-0, cp-1"},
		"two members: every reboot stops it": {members: []corev1.ConditionStatus{down, up}},
		"one control plane":                  {members: []corev1.ConditionStatus{down}},
		"etcd is outside the cluster":        {members: []corev1.ConditionStatus{none, none, none}},
		"a drain without a reboot":           {members: []corev1.ConditionStatus{down, up, up}, opts: Options{NoReboot: true}},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Snapshot{Nodes: []corev1.Node{node("w-0", "worker")}}
			job := etcdMember("cp-0", corev1.ConditionFalse) // a backup's, with the same labels
			job.Name, job.Annotations = "etcd-backup", nil
			s.Pods = append(s.Pods, job)
			for i, ready := range tc.members {
				cp := "cp-" + string(rune('0'+i))
				s.Nodes = append(s.Nodes, node(cp, "control", func(n *corev1.Node) { n.Labels[controlPlaneLabel] = "" }))
				if ready != none {
					s.Pods = append(s.Pods, etcdMember(cp, ready))
				}
			}
			var held []string
			for _, n := range evaluate(t, s, tc.opts).Nodes {
				f := findingOf(&n, KindEtcdMemberAway)
				if f == nil {
					continue
				}
				held = append(held, n.Name)
				if f.Severity != k4allv1alpha1.FindingBlocks || len(f.Remediations) != 1 || f.Remediations[0].Remediation != AcknowledgeID {
					t.Errorf("%s: %+v, want a finding that blocks and can be accepted", n.Name, f.Finding)
				}
				if n.Name == tc.held[0] && !strings.Contains(f.Message, tc.says) {
					t.Errorf("%q does not say %q", f.Message, tc.says)
				}
			}
			slices.Sort(held)
			if !slices.Equal(held, tc.held) {
				t.Errorf("held %v, want %v", held, tc.held)
			}
		})
	}
}
