package readiness

import (
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/drain"
)

var stayNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// taint gives a node a taint that no pod here tolerates.
func taint(key string) func(*corev1.Node) {
	return func(n *corev1.Node) {
		n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: key, Effect: corev1.TaintEffectNoSchedule})
	}
}

// lost makes a node not Ready since ago, with the taints Kubernetes gives it.
func lost(ago time.Duration) func(*corev1.Node) {
	return func(n *corev1.Node) {
		n.Status.Conditions[0].Status = corev1.ConditionUnknown
		n.Status.Conditions[0].LastTransitionTime = metav1.NewTime(stayNow.Add(-ago))
		n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: corev1.TaintNodeUnreachable, Effect: corev1.TaintEffectNoSchedule},
			corev1.Taint{Key: corev1.TaintNodeUnreachable, Effect: corev1.TaintEffectNoExecute})
	}
}

func cordoned(n *corev1.Node) { n.Spec.Unschedulable = true }

// foreign makes a node an external one, as its kubelet reports it and the
// operator marks it.
func foreign(n *corev1.Node) {
	n.Status.NodeInfo.OSImage = "CachyOS"
	n.Annotations[k4allv1alpha1.NodeTypeAnnotation] = k4allv1alpha1.NodeTypeExternal
}

// apart gives a pod the label app=x and a required anti-affinity to that label.
func apart(p *corev1.Pod) {
	p.Labels["app"] = "x"
	p.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{TopologyKey: corev1.LabelHostname,
			LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "x"}}}}}}
}

// inDNS makes a pod one of the cluster's DNS, made minutes after the others.
func inDNS(minutes int) podOpt {
	return func(p *corev1.Pod) {
		p.Namespace = dnsNamespace
		p.Labels[dnsLabel] = dnsApp
		p.CreationTimestamp = metav1.NewTime(p.CreationTimestamp.Add(time.Duration(minutes) * time.Minute))
	}
}

func onHostPort(port int32) podOpt {
	return func(p *corev1.Pod) {
		p.Spec.Containers[0].Ports = []corev1.ContainerPort{{HostPort: port, ContainerPort: port}}
	}
}

func restart(policy corev1.RestartPolicy) podOpt {
	return func(p *corev1.Pod) { p.Spec.RestartPolicy = policy }
}

var replicated = ownedBy("apps/v1", "ReplicaSet", "rs")

// The drain of the only control plane leaves the pods that no other node can
// take, and the reason for each; every other node's drain moves all.
func TestStay(t *testing.T) {
	w1, w2 := node("w1", "worker"), node("w2", "worker")
	for name, tc := range map[string]struct {
		nodes  []corev1.Node // with boot
		pods   []corev1.Pod
		volume string // the only node of the claim "data"
		want   string // the pods that stay on boot, sorted
		why    string // in the reason of the first
	}{
		"a pod that fits elsewhere goes": {
			nodes: []corev1.Node{w1}, pods: []corev1.Pod{pod("web", "boot", replicated)},
		},
		"its volume admits this node only": {
			nodes: []corev1.Node{w1, w2}, volume: "boot",
			pods: []corev1.Pod{pod("db", "boot", replicated, claim("data")), pod("web", "boot", replicated)},
			want: "apps/db", why: "no other node takes it (volume topology on 2)",
		},
		"its volume admits another node": {
			nodes: []corev1.Node{w1, w2}, volume: "w2", pods: []corev1.Pod{pod("db", "boot", replicated, claim("data"))},
		},
		"its node selector admits this node only": {
			nodes: []corev1.Node{w1}, pods: []corev1.Pod{pod("vpn", "boot", replicated, nodeSelector(corev1.LabelHostname, "boot"))},
			want: "apps/vpn", why: "node selector or affinity on 1",
		},
		"the other nodes have a taint it does not tolerate": {
			nodes: []corev1.Node{node("w1", "worker", taint("gpu")), node("w2", "worker", taint("gpu"))},
			pods:  []corev1.Pod{pod("web", "boot", replicated)}, want: "apps/web", why: "taints on 2",
		},
		"the only other node is cordoned": {
			nodes: []corev1.Node{node("w1", "worker", cordoned)}, pods: []corev1.Pod{pod("web", "boot", replicated)},
			want: "apps/web", why: "cordoned on 1",
		},
		"required anti-affinity: the other replica has the other node": {
			nodes: []corev1.Node{w1},
			pods:  []corev1.Pod{pod("a", "boot", replicated, apart), pod("b", "w1", replicated, apart)},
			want:  "apps/a", why: "pod anti-affinity on 1",
		},
		"required anti-affinity: a third node is free": {
			nodes: []corev1.Node{w1, w2},
			pods:  []corev1.Pod{pod("a", "boot", replicated, apart), pod("b", "w1", replicated, apart)},
		},
		"its host port is taken on the other node": {
			nodes: []corev1.Node{w1}, pods: []corev1.Pod{pod("a", "boot", replicated, onHostPort(80)), pod("b", "w1", replicated, onHostPort(80))},
			want: "apps/a", why: "host ports on 1",
		},
		"the other node is full now: it goes": {
			nodes: []corev1.Node{w1},
			pods:  []corev1.Pod{pod("web", "boot", replicated, requests("memory", "2Gi")), pod("big", "w1", replicated, requests("memory", "15Gi"))},
		},
		"it asks for more than the other node has at all": {
			nodes: []corev1.Node{w1}, pods: []corev1.Pod{pod("big", "boot", replicated, requests("memory", "20Gi"))},
			want: "apps/big", why: "room on 1",
		},
		"it asks for a device that no other node has": {
			nodes: []corev1.Node{w1}, pods: []corev1.Pod{pod("ai", "boot", replicated, requests("example.com/gpu", "1"))},
			want: "apps/ai", why: "room on 1",
		},
		"no controller makes it again elsewhere": {
			nodes: []corev1.Node{w1}, pods: []corev1.Pod{pod("bare", "boot")}, want: "apps/bare", why: "declares no controller",
		},
		"no controller, and the kubelet does not start it again: the admin's call": {
			nodes: []corev1.Node{w1}, pods: []corev1.Pod{pod("debug", "boot", restart(corev1.RestartPolicyNever))},
		},
		"not named: what no drain moves": {
			nodes: []corev1.Node{node("w1", "worker", cordoned)},
			pods: []corev1.Pod{pod("ds", "boot", ownedBy("apps/v1", "DaemonSet", "ds")), pod("done", "boot", replicated, failed),
				pod("ends", "boot", replicated, terminating), pod("there", "w1", replicated)},
		},
		"DNS: one of two stays, the older": {
			nodes: []corev1.Node{w1}, pods: []corev1.Pod{pod("dns-b", "boot", replicated, inDNS(2)), pod("dns-c", "boot", replicated, inDNS(1))},
			want: "kube-system/dns-c", why: "the cluster's DNS keeps a pod here",
		},
		"DNS: a Ready one stays, not one that is not": {
			nodes: []corev1.Node{w1}, pods: []corev1.Pod{pod("dns-b", "boot", replicated, inDNS(2)), pod("dns-c", "boot", replicated, inDNS(1), unready)},
			want: "kube-system/dns-b",
		},
		"DNS: the only one stays, also when it is not Ready": {
			nodes: []corev1.Node{w1}, pods: []corev1.Pod{pod("dns", "boot", replicated, inDNS(1), unready)}, want: "kube-system/dns",
		},
		"DNS: with one that stays anyway, the other goes": {
			nodes: []corev1.Node{w1, w2},
			pods: []corev1.Pod{pod("dns-b", "boot", replicated, inDNS(1)),
				pod("dns-c", "boot", replicated, inDNS(2), nodeSelector(corev1.LabelHostname, "boot"))},
			want: "kube-system/dns-c",
		},
		"another program's pod with the label, in another namespace, goes": {
			nodes: []corev1.Node{w1}, pods: []corev1.Pod{pod("dns", "boot", replicated, withLabels(dnsLabel, dnsApp))},
		},
		"a node lost a moment ago still counts": {
			nodes: []corev1.Node{node("w1", "worker", lost(LostAfter-time.Second))}, pods: []corev1.Pod{pod("web", "boot", replicated)},
		},
		"every other node is lost: all stays": {
			nodes: []corev1.Node{node("w1", "worker", lost(LostAfter)), node("w2", "worker", lost(time.Hour))},
			pods:  []corev1.Pod{pod("web", "boot", replicated), pod("api", "boot", replicated)}, want: "apps/api apps/web", why: "not Ready on 2",
		},
		"one of two is lost: the other takes it": {
			nodes: []corev1.Node{node("w1", "worker", lost(time.Hour)), w2}, pods: []corev1.Pod{pod("web", "boot", replicated)},
		},
		"a node that is back and still has the taint takes it": {
			nodes: []corev1.Node{node("w1", "worker", taint(corev1.TaintNodeNotReady))}, pods: []corev1.Pod{pod("web", "boot", replicated)},
		},
		"a single node": {pods: []corev1.Pod{pod("bare", "boot"), pod("dns", "boot", replicated, inDNS(1))}},
		"two control planes": {
			nodes: []corev1.Node{node("cp1", "control")}, pods: []corev1.Pod{pod("bare", "boot"), pod("dns", "boot", replicated, inDNS(1))},
		},
		"another control plane that is lost": {
			nodes: []corev1.Node{node("cp1", "control", lost(time.Hour)), w1}, pods: []corev1.Pod{pod("bare", "boot")},
		},
		"another control plane that only its label tells": {
			nodes: []corev1.Node{node("cp1", "", withLabel("node-role.kubernetes.io/control-plane", "")), w1}, pods: []corev1.Pod{pod("bare", "boot")},
		},
		// An external node is a node like the others here: the scheduler puts
		// pods there, and its API server answers.
		"an external worker takes what fits there, and has no hugepages of the node settings": {
			nodes: []corev1.Node{node("ext", "", foreign)},
			pods:  []corev1.Pod{pod("web", "boot", replicated), pod("vm", "boot", replicated, requests("hugepages-1Gi", "2Gi"))},
			want:  "apps/vm", why: "room on 1",
		},
		"another control plane that is external": {
			nodes: []corev1.Node{node("ext", "", foreign, withLabel("node-role.kubernetes.io/control-plane", "")), w1}, pods: []corev1.Pod{pod("bare", "boot")},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Snapshot{Nodes: append([]corev1.Node{node("boot", "bootstrap")}, tc.nodes...), Pods: tc.pods}
			if tc.volume != "" {
				boundClaim(s, "data", "local", "example.com", corev1.LabelHostname, tc.volume)
			}
			stay := Stay(s, "boot", stayNow)
			got := make([]string, 0, len(stay))
			for p := range stay {
				got = append(got, p)
			}
			sort.Strings(got)
			if strings.Join(got, " ") != tc.want {
				t.Fatalf("stay = %v, want %q", stay, tc.want)
			}
			if len(got) > 0 && !strings.Contains(stay[got[0]], tc.why) {
				t.Errorf("why = %q, want %q", stay[got[0]], tc.why)
			}
			if len(tc.nodes) > 0 && Stay(s, tc.nodes[0].Name, stayNow) != nil {
				t.Errorf("the drain of %s leaves pods too", tc.nodes[0].Name)
			}
		})
	}
}

// What the report says of the only control plane, with Options.Stay: about the
// pods that stay it says what the reboot does, and a budget that forbids that
// still holds the node, until it is answered.
func TestEvaluate_WhatStaysOnTheOnlyControlPlane(t *testing.T) {
	pinned := nodeSelector(corev1.LabelHostname, "boot")
	dep := func(s *Snapshot, app string, n int, opts ...podOpt) {
		deployment(s, app, slices.Repeat([]string{"boot"}, n)...)
		for i := len(s.Pods) - n; i < len(s.Pods); i++ {
			for _, o := range opts {
				o(&s.Pods[i])
			}
		}
	}
	const stops = "Info/StopsAtReboot"
	for name, tc := range map[string]struct {
		have     func(s *Snapshot)
		want     map[string]int
		held     string // the start of the hold's message, "" when nothing holds the node
		says     string // in the message of the finding of kind
		kind     string
		noReboot bool
	}{
		"a pinned pod": {
			have: func(s *Snapshot) { dep(s, "vpn", 1, pinned) },
			want: map[string]int{stops: 1, "Disrupts/PinnedToNode": 1},
			kind: KindStopsAtReboot, says: "1 pod stays on the node and stops at its reboot (DaemonSets, static pods, and what no other node can take)",
		},
		"a volume that admits this node only": {
			have: func(s *Snapshot) {
				boundClaim(s, "data", "local", "example.com", corev1.LabelHostname, "boot")
				dep(s, "files", 1, claim("data"))
			},
			want: map[string]int{stops: 1, "Disrupts/NodeBoundVolume": 1},
			kind: KindNodeBoundVolume, says: "pod apps/files-5d9c8-0 stays on boot and is down for its reboot",
		},
		"a budget that never allows it: the reboot does what it forbids": {
			have: func(s *Snapshot) {
				dep(s, "db", 1, pinned)
				s.PDBs = append(s.PDBs, pdb("db", "db", 0, 1, 1, 1))
			},
			want: map[string]int{stops: 1, "Disrupts/PinnedToNode": 1, "Blocks/PDBNeverAllows": 1},
			held: "PDBNeverAllows apps/db: allows no disruption of pod apps/db-5d9c8-0 (1 of 1 pods healthy, 1 needed), which stays on boot",
		},
		"a budget that allows one, and two stay": {
			have: func(s *Snapshot) {
				dep(s, "db", 2, pinned)
				s.PDBs = append(s.PDBs, pdb("db", "db", 1, 2, 2, 1))
			},
			want: map[string]int{stops: 2, "Disrupts/PinnedToNode": 1, "Blocks/PDBExhausted": 1},
			held: "PDBExhausted apps/db: 2 of its pods stay on boot and stop together at its reboot, and it allows 1 away now",
		},
		"a budget that allows one, and one stays": {
			have: func(s *Snapshot) {
				dep(s, "db", 1, pinned)
				s.PDBs = append(s.PDBs, pdb("db", "db", 1, 3, 3, 2))
			},
			want: map[string]int{stops: 1, "Disrupts/PinnedToNode": 1},
		},
		"a budget that is short of a healthy pod elsewhere: it waits": {
			have: func(s *Snapshot) {
				dep(s, "db", 1, pinned)
				s.PDBs = append(s.PDBs, pdb("db", "db", 0, 2, 3, 2))
			},
			want: map[string]int{stops: 1, "Disrupts/PinnedToNode": 1, "Blocks/PDBExhausted": 1},
			held: "PDBExhausted apps/db: 1 of its pods stays on boot and stops at its reboot, and it allows 0 away now (2 healthy, 2 needed)",
		},
		"a budget whose only pod is broken already": {
			have: func(s *Snapshot) {
				dep(s, "db", 1, pinned, unready)
				s.PDBs = append(s.PDBs, pdb("db", "db", 0, 0, 1, 1))
			},
			want: map[string]int{stops: 1, "Disrupts/PinnedToNode": 1},
		},
		"a budget of a pod that goes: as every drain": {
			have: func(s *Snapshot) {
				dep(s, "web", 1)
				s.PDBs = append(s.PDBs, pdb("web", "web", 0, 1, 1, 1))
			},
			want: map[string]int{"Blocks/PDBNeverAllows": 1},
			held: "cannot be drained: PDB apps/web allows no disruption of pod apps/web-5d9c8-0",
		},
		"a pod that no controller makes again": {
			have: func(s *Snapshot) { s.Pods = append(s.Pods, pod("bare", "boot")) },
			want: map[string]int{stops: 1},
		},
		"one that does not start again either": {
			have: func(s *Snapshot) { s.Pods = append(s.Pods, pod("debug", "boot", restart(corev1.RestartPolicyNever))) },
			want: map[string]int{"Blocks/BarePod": 1}, held: "runs pods that declare no controller: apps/debug",
		},
		"it asks for more time than the reboot gives": {
			have: func(s *Snapshot) { dep(s, "slow", 1, pinned, graceSeconds(1800)) },
			want: map[string]int{stops: 1, "Disrupts/PinnedToNode": 1, "Disrupts/SingleNodeShortStop": 1},
			kind: KindSingleNodeShortStop, says: "the pod asks 1800 s to stop; at the reboot it gets 300 s",
		},
		"its emptyDir is not lost with an eviction": {
			have: func(s *Snapshot) {
				dep(s, "cache", 1, pinned, func(p *corev1.Pod) {
					p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: "tmp",
						VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
				})
			},
			want: map[string]int{stops: 1, "Disrupts/PinnedToNode": 1},
		},
		"a drain without a reboot: what stays runs on": {
			have: func(s *Snapshot) {
				dep(s, "db", 1, pinned)
				s.PDBs = append(s.PDBs, pdb("db", "db", 0, 1, 1, 1))
			},
			noReboot: true,
			want:     map[string]int{},
		},
		"DNS here: one stays": {
			have: func(s *Snapshot) {
				s.Pods = append(s.Pods, pod("dns-a", "boot", replicated, inDNS(1)), pod("dns-b", "boot", replicated, inDNS(2)))
			},
			want: map[string]int{stops: 1},
		},
		"DNS elsewhere": {
			have: func(s *Snapshot) { s.Pods = append(s.Pods, pod("dns-a", "w1", replicated, inDNS(1))) },
			want: map[string]int{"Info/DNSElsewhere": 1},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Snapshot{Nodes: three()}
			tc.have(s)
			res := evaluate(t, s, Options{Stay: true, Now: stayNow, NoReboot: tc.noReboot})
			got := kinds(res.Node("boot"))
			delete(got, "Info/AllReplicasHere")
			delete(got, "Info/PDBShort")
			if len(got) != len(tc.want) {
				t.Errorf("findings %v, want %v", got, tc.want)
			}
			for k, n := range tc.want {
				if got[k] != n {
					t.Errorf("%s: %d, want %d", k, got[k], n)
				}
			}
			if h := res.Hold("boot", false); (tc.held == "") != !h.Holds() || !strings.HasPrefix(h.Message, tc.held) {
				t.Errorf("held: %q, want %q", h.Message, tc.held)
			}
			if tc.kind != "" {
				if f := findingOf(res.Node("boot"), tc.kind); f == nil || !strings.Contains(f.Message, tc.says) {
					t.Errorf("%s = %+v, want %q in it", tc.kind, f, tc.says)
				}
			}
			if old := evaluate(t, s, Options{Now: stayNow}).Node("boot"); findingOf(old, KindStopsAtReboot) != nil || findingOf(old, KindDNSElsewhere) != nil {
				t.Errorf("without Options.Stay something stays: %v", kinds(old))
			}
		})
	}
}

// An answer that let a database with one instance go before a drain counts for
// one that stays: the finding, its object and its options are the same.
func TestEvaluate_ADatabaseThatStaysAsksWithTheSameOptions(t *testing.T) {
	s := &Snapshot{Nodes: three()}
	cnpgSingleInstance(s, "boot")
	boundClaim(s, "pg-1-local", "local", "example.com", corev1.LabelHostname, "boot")
	claim("pg-1-local")(&s.Pods[len(s.Pods)-1])

	before := findingOf(evaluate(t, s, Options{}).Node("boot"), "CNPGSingleInstance")
	res := evaluate(t, s, Options{Stay: true, Now: stayNow})
	now := findingOf(res.Node("boot"), "CNPGSingleInstance")
	if before == nil || now == nil || now.Severity != k4allv1alpha1.FindingBlocks || now.Object != before.Object {
		t.Fatalf("before %+v, now %+v", before, now)
	}
	if len(now.Remediations) != len(before.Remediations) || len(now.Remediations) == 0 {
		t.Errorf("options %+v, want %+v", now.Remediations, before.Remediations)
	}
	if !strings.HasSuffix(now.Message, "it stays there and is down for the reboot") {
		t.Errorf("message %q", now.Message)
	}
	if h := res.Hold("boot", false); strings.Contains(h.Message, "cannot be drained: ") || !strings.HasSuffix(h.Message, drain.NotCordoned) {
		t.Errorf("held: %q", h.Message)
	}
}

// A VM that stays shuts down at the reboot, whatever its eviction strategy.
func TestEvaluate_AVMThatStays(t *testing.T) {
	here := func(vmi map[string]any) {}
	for name, tc := range map[string]struct {
		opts     []vmOpt
		severity k4allv1alpha1.FindingSeverity
		kind     string
		says     string
	}{
		"strategy None": {[]vmOpt{strategy("None"), here}, k4allv1alpha1.FindingDisrupts, KindVMShutdown,
			"the reboot shuts the VM down; it starts again when boot is back"},
		"it has to migrate and cannot": {[]vmOpt{strategy("LiveMigrate"), notMigratable("DisksNotLiveMigratable")}, k4allv1alpha1.FindingBlocks,
			KindVMNotMigratable, "it stays on boot and shuts down at its reboot"},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Snapshot{Nodes: kvNodes()}
			vm(s, "win", "boot", tc.opts...)
			nodeSelector(corev1.LabelHostname, "boot")(&s.Pods[len(s.Pods)-1])
			s.Pods[len(s.Pods)-1].Spec.TerminationGracePeriodSeconds = ptr.To(int64(60))
			f := findingOf(evaluate(t, s, Options{Stay: true, Now: stayNow}).Node("boot"), tc.kind)
			if f == nil || f.Severity != tc.severity || !strings.Contains(f.Message, tc.says) {
				t.Errorf("%+v, want %s with %q", f, tc.severity, tc.says)
			}
		})
	}
}
