package readiness

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

func TestPDBArithmetic(t *testing.T) {
	for name, tc := range map[string]struct {
		budget   policyv1.PodDisruptionBudget
		here     int  // replicas on boot
		stuck    bool // they come back only on boot
		podMods  []podOpt
		want     string // the kind on boot, "" for none
		notWants []string
	}{
		"never allows": {budget: pdb("b", "web", 0, 1, 1, 1), here: 1, want: "Blocks/" + KindPDBNeverAllows},
		"short of healthy pods is no blocker": {budget: pdb("b", "web", 0, 0, 1, 1), here: 1,
			notWants: []string{"Blocks/" + KindPDBNeverAllows}},
		"a pod that is not running is deleted without a check": {budget: pdb("b", "web", 0, 1, 1, 1), here: 1,
			podMods: []podOpt{notRunning}, notWants: []string{"Blocks/" + KindPDBNeverAllows}},
		"not seen yet by the disruption controller": {budget: func() policyv1.PodDisruptionBudget {
			b := pdb("b", "web", 0, 1, 1, 1)
			b.Generation = 2
			return b
		}(), here: 1, notWants: []string{"Blocks/" + KindPDBNeverAllows}},
		"more than allowed, all come back elsewhere: sequential": {budget: pdb("b", "web", 1, 3, 3, 2), here: 3,
			want: "Info/" + KindPDBSequential, notWants: []string{"Blocks/" + KindPDBExhausted}},
		"more than allowed, one comes back only here: exhausted": {budget: pdb("b", "web", 1, 3, 3, 2), here: 3, stuck: true,
			want: "Blocks/" + KindPDBExhausted},
		"no more than allowed": {budget: pdb("b", "web", 3, 3, 3, 0), here: 3, stuck: true,
			notWants: []string{"Blocks/" + KindPDBExhausted, "Info/" + KindPDBSequential}},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Snapshot{Nodes: three()}
			var nodes []string
			for range tc.here {
				nodes = append(nodes, "boot")
			}
			names := deployment(s, "web", nodes...)
			for i := range s.Pods {
				for _, m := range tc.podMods {
					m(&s.Pods[i])
				}
			}
			if tc.stuck {
				// one replica waits for its volume on boot
				boundClaim(s, "data", "local", "local.csi", corev1.LabelHostname, "boot")
				claim("data")(&s.Pods[0])
			}
			s.PDBs = append(s.PDBs, tc.budget)
			res := evaluate(t, s, Options{})
			got := kinds(res.Node("boot"))
			if tc.want != "" && got[tc.want] == 0 {
				t.Errorf("no %s in %v", tc.want, got)
			}
			for _, k := range tc.notWants {
				if got[k] > 0 {
					t.Errorf("%s in %v", k, got)
				}
			}
			if tc.want == "Blocks/"+KindPDBNeverAllows {
				f := findingOf(res.Node("boot"), KindPDBNeverAllows)
				if f.Object.Kind != "PodDisruptionBudget" || f.Pods[0] != testNS+"/"+names[0] {
					t.Errorf("finding %+v", f)
				}
			}
		})
	}
}

// A budget's pod that is terminating: the replica a put-back removes, on
// another node, unready. With minAvailable as a number the disruption
// controller counts it in expectedPods and not in currentHealthy; the
// check leaves it out of the pods expected, and the budget never lets the
// pod on boot go (#116). With maxUnavailable or a percentage expectedPods
// is the controller's scale: unchanged.
func TestTerminatingPodOfABudget(t *testing.T) {
	for name, tc := range map[string]struct {
		spec  policyv1.PodDisruptionBudgetSpec
		extra []podOpt // the replica on w1
		never bool
	}{
		"minAvailable 1, the extra replica terminating": {spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable: ptr.To(intstr.FromInt32(1))}, extra: []podOpt{unready, terminating}, never: true},
		"minAvailable 1, the extra replica unready, not terminating": {spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable: ptr.To(intstr.FromInt32(1))}, extra: []podOpt{unready}},
		"maxUnavailable 1, a replica terminating": {spec: policyv1.PodDisruptionBudgetSpec{
			MaxUnavailable: ptr.To(intstr.FromInt32(1))}, extra: []podOpt{unready, terminating}},
		"minAvailable 50%, a replica terminating": {spec: policyv1.PodDisruptionBudgetSpec{
			MinAvailable: ptr.To(intstr.FromString("50%"))}, extra: []podOpt{unready, terminating}},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Snapshot{Nodes: three()}
			names := deployment(s, "web", "boot", "w1")
			s.Deployments[0].Spec.Replicas = ptr.To(int32(1))
			for _, m := range tc.extra {
				m(&s.Pods[1])
			}
			// The disruption controller's status: 2 pods expected, the one
			// on boot healthy, 1 needed.
			b := pdb("web", "web", 0, 1, 2, 1)
			tc.spec.Selector = b.Spec.Selector
			b.Spec = tc.spec
			s.PDBs = append(s.PDBs, b)
			res := evaluate(t, s, Options{})
			f := findingOf(res.Node("boot"), KindPDBNeverAllows)
			if !tc.never {
				if f != nil {
					t.Fatalf("PDBNeverAllows %+v", f)
				}
				return
			}
			want := "allows no disruption of pod " + testNS + "/" + names[0] + " (1 of 1 pods healthy, 1 needed): " +
				"its drain would wait for ever"
			if f == nil || f.Severity != k4allv1alpha1.FindingBlocks || f.Message != want {
				t.Fatalf("PDBNeverAllows %+v, want the message %q", f, want)
			}
			if o := option(f, "pdb-scale-up"); o == nil || o.Target.Kind != kindDeployment || o.Target.Name != "web" {
				t.Errorf("options %v: no pdb-scale-up of web", options(f))
			}
		})
	}
}

func TestUnhealthyPodEvictionPolicy(t *testing.T) {
	s := &Snapshot{Nodes: three()}
	deployment(s, "web", "boot")
	unready(&s.Pods[0])
	b := pdb("b", "web", 0, 0, 1, 1)
	b.Spec.UnhealthyPodEvictionPolicy = ptr.To(policyv1.AlwaysAllow)
	s.PDBs = append(s.PDBs, b)
	res := evaluate(t, s, Options{})
	f, _ := res.Facts(testNS + "/" + s.Pods[0].Name)
	if here := f["pdbs"].([]any)[0].(map[string]any)["here"]; here != int64(0) {
		t.Errorf("an unready pod with AlwaysAllow counts for its budget: here %v", here)
	}
}

func TestNodeBoundVolumes(t *testing.T) {
	zone := "topology.kubernetes.io/zone"
	for name, tc := range map[string]struct {
		class, driver, key string
		values             []string
		bound              bool
	}{
		"TopoLVM":                             {"topolvm", "topolvm.io", "topology.topolvm.io/node", []string{"boot"}, true},
		"local PV":                            {"local-path", "rancher.io/local-path", corev1.LabelHostname, []string{"boot"}, true},
		"a zonal CSI that admits two nodes":   {"zonal", "pd.csi", zone, []string{"z1"}, false},
		"a network volume, no node affinity":  {"ceph-rbd", "rbd.csi.ceph.com", "", nil, false},
		"a zone that only this node is in":    {"zonal", "pd.csi", zone, []string{"z0"}, true},
		"TopoLVM's key on another node first": {"topolvm", "topolvm.io", "topology.topolvm.io/node", []string{"w1"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Snapshot{Nodes: []corev1.Node{
				node("boot", "bootstrap", withLabel(zone, "z0"), withLabel("topology.topolvm.io/node", "boot")),
				node("w1", "worker", withLabel(zone, "z1"), withLabel("topology.topolvm.io/node", "w1")),
				node("w2", "worker", withLabel(zone, "z1"), withLabel("topology.topolvm.io/node", "w2")),
			}}
			deployment(s, "db", "boot")
			boundClaim(s, "data", tc.class, tc.driver, tc.key, tc.values...)
			claim("data")(&s.Pods[0])
			res := evaluate(t, s, Options{})
			f := findingOf(res.Node("boot"), KindNodeBoundVolume)
			if (f != nil) != tc.bound {
				t.Fatalf("NodeBoundVolume %v, want %v (%v)", f, tc.bound, kinds(res.Node("boot")))
			}
			facts, _ := res.Facts(testNS + "/" + s.Pods[0].Name)
			v := facts["volumes"].([]any)[0].(map[string]any)
			if v["nodeBound"] != tc.bound || v["storageClass"] != tc.class || v["claim"] != "data" {
				t.Errorf("volume facts %v", v)
			}
			if tc.bound && (f.Object.Kind != "PersistentVolumeClaim" || f.Object.Name != "data" || f.Severity != "Disrupts") {
				t.Errorf("finding %+v", f)
			}
		})
	}
}

func TestPinnedAndBarePods(t *testing.T) {
	s := &Snapshot{Nodes: three()}
	deployment(s, "headlamp", "boot")
	nodeSelector(corev1.LabelHostname, "boot")(&s.Pods[0])
	deployment(s, "spread", "boot", "w1") // not every replica here, can go elsewhere
	nodeSelector("disk", "ssd")(&s.Pods[1])
	s.Nodes[1].Labels["disk"] = "ssd"
	s.Nodes[0].Labels["disk"] = "ssd"
	s.Pods = append(s.Pods, pod("debug", "boot")) // no controller
	s.Pods = append(s.Pods, pod("job-run", "boot", ownedBy("batch/v1", "Job", "run"), func(p *corev1.Pod) {
		p.Status.Phase = corev1.PodSucceeded
	}))
	res := evaluate(t, s, Options{})
	boot := res.Node("boot")
	got := kinds(boot)
	if got["Disrupts/"+KindPinnedToNode] != 1 {
		t.Errorf("pinned: %v", got)
	}
	if f := findingOf(boot, KindPinnedToNode); f.Object.Kind != kindDeployment || f.Object.Name != "headlamp" {
		t.Errorf("pinned object %v", f.Object)
	}
	if f := findingOf(boot, KindBarePod); f == nil || f.Object.Name != "debug" || f.Severity != "Blocks" {
		t.Errorf("bare pod: %+v", f)
	}
	if got["Blocks/"+KindBarePod] != 1 {
		t.Errorf("a finished pod counts as bare: %v", got)
	}
	if f, _ := res.Facts(testNS + "/" + s.Pods[0].Name); f["placement"].(map[string]any)["pinned"] != true {
		t.Error("placement.pinned")
	}
}

func TestAllReplicasHereAndNoRoom(t *testing.T) {
	s := &Snapshot{Nodes: three()}
	deployment(s, "single", "boot")
	deployment(s, "big", "boot")
	requests(corev1.ResourceMemory, "15Gi")(&s.Pods[1])
	s.Nodes[1].Status.Allocatable[corev1.ResourceMemory] = *resourceQ("8Gi")
	s.Nodes[2].Status.Allocatable[corev1.ResourceMemory] = *resourceQ("8Gi")
	res := evaluate(t, s, Options{})
	boot := res.Node("boot")
	if f := findingOf(boot, KindAllReplicasHere); f == nil || f.Count != 1 || f.Object.Kind != kindNode {
		t.Errorf("AllReplicasHere %+v", f)
	}
	if f := findingOf(boot, KindNoRoomElsewhere); f == nil || f.Object.Name != "big" || !strings.Contains(f.Message, "room on 2") {
		t.Errorf("NoRoomElsewhere %+v", f)
	}
}

func TestCapacityWithExtendedResources(t *testing.T) {
	vf := corev1.ResourceName("example.com/vf")
	s := &Snapshot{Nodes: three(withAllocatable(vf, "1"))}
	deployment(s, "gpu-a", "boot", "w2")
	deployment(s, "gpu-b", "boot", "w2")
	deployment(s, "gpu-w2", "w2")
	for i := range s.Pods {
		requests(vf, "1")(&s.Pods[i])
	}
	// w2 has its one VF taken by gpu-w2... and gpu-a/gpu-b replicas: over its
	// allocatable, as a snapshot can be; w1 has one free.
	res := evaluate(t, s, Options{})
	f := findingOf(res.Node("boot"), KindCapacity)
	if f == nil || f.Severity != "Disrupts" || !strings.Contains(f.Message, "1 example.com/vf") || len(f.Pods) != 1 {
		t.Fatalf("Capacity %+v", f)
	}
}

func TestCapacityInfoWhenTight(t *testing.T) {
	s := &Snapshot{Nodes: three()}
	deployment(s, "a", "boot", "w1")
	requests(corev1.ResourceMemory, "14Gi")(&s.Pods[0])
	requests(corev1.ResourceMemory, "1Gi")(&s.Pods[1])
	s.Nodes[2].Spec.Unschedulable = true
	res := evaluate(t, s, Options{})
	if f := findingOf(res.Node("boot"), KindCapacity); f == nil || f.Severity != "Info" {
		t.Fatalf("Capacity %+v", f)
	}
}

func TestPlacementFilters(t *testing.T) {
	type tc struct {
		mod  func(s *Snapshot)
		want []string // targets of the pod on boot
	}
	for name, c := range map[string]tc{
		"no constraint": {func(*Snapshot) {}, []string{"w1", "w2"}},
		"taint": {func(s *Snapshot) {
			s.Nodes[1].Spec.Taints = []corev1.Taint{{Key: "gpu", Effect: corev1.TaintEffectNoSchedule}}
		}, []string{"w2"}},
		"tolerated taint": {func(s *Snapshot) {
			s.Nodes[1].Spec.Taints = []corev1.Taint{{Key: "gpu", Effect: corev1.TaintEffectNoSchedule}}
			s.Pods[0].Spec.Tolerations = []corev1.Toleration{{Key: "gpu", Operator: corev1.TolerationOpExists}}
		}, []string{"w1", "w2"}},
		"cordoned by its admin": {func(s *Snapshot) { s.Nodes[2].Spec.Unschedulable = true }, []string{"w1"}},
		"cordoned by a drain, back after its reboot": {func(s *Snapshot) {
			s.Nodes[2].Spec.Unschedulable = true
			s.Nodes[2].Labels["k4all.magesgate.com/draining"] = yes
		}, []string{"w1", "w2"}},
		"not ready": {func(s *Snapshot) { notReady(&s.Nodes[1]) }, []string{"w2"}},
		"anti-affinity": {func(s *Snapshot) {
			s.Pods[0].Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{TopologyKey: corev1.LabelHostname,
					LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}}}}}
			s.Pods = append(s.Pods, pod("other-web", "w1", ownedBy("apps/v1", "ReplicaSet", "x"), withLabels("app", "web")))
		}, []string{"w2"}},
		"their anti-affinity": {func(s *Snapshot) {
			p := pod("hater", "w2", ownedBy("apps/v1", "ReplicaSet", "x"))
			p.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{TopologyKey: corev1.LabelHostname,
					LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}}}}}
			s.Pods = append(s.Pods, p)
		}, []string{"w1"}},
		"affinity": {func(s *Snapshot) {
			s.Pods[0].Spec.Affinity = &corev1.Affinity{PodAffinity: &corev1.PodAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{TopologyKey: corev1.LabelHostname,
					LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "cache"}}}}}}
			s.Pods = append(s.Pods, pod("cache", "w2", ownedBy("apps/v1", "ReplicaSet", "x"), withLabels("app", "cache")))
		}, []string{"w2"}},
		"spread": {func(s *Snapshot) {
			s.Pods[0].Spec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{MaxSkew: 1, TopologyKey: corev1.LabelHostname,
				WhenUnsatisfiable: corev1.DoNotSchedule, LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}}}
			s.Pods = append(s.Pods, pod("web-w1", "w1", ownedBy("apps/v1", "ReplicaSet", "x"), withLabels("app", "web")))
		}, []string{"w2"}},
		"host port": {func(s *Snapshot) {
			s.Pods[0].Spec.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: 80, HostPort: 8080}}
			p := pod("port", "w1", ownedBy("apps/v1", "ReplicaSet", "x"))
			p.Spec.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: 80, HostPort: 8080}}
			s.Pods = append(s.Pods, p)
		}, []string{"w2"}},
		"pods count": {func(s *Snapshot) { s.Nodes[1].Status.Allocatable[corev1.ResourcePods] = *resourceQ("0") }, []string{"w2"}},
		// A finished pod is not on its node for the scheduler: it counts for
		// no affinity, anti-affinity, spread or host port.
		"anti-affinity to a finished pod": {func(s *Snapshot) {
			s.Pods[0].Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{TopologyKey: corev1.LabelHostname,
					LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}}}}}
			s.Pods = append(s.Pods, pod("other-web", "w1", ownedBy("apps/v1", "ReplicaSet", "x"), withLabels("app", "web"), succeeded))
		}, []string{"w1", "w2"}},
		"anti-affinity of a finished pod": {func(s *Snapshot) {
			p := pod("hater", "w2", ownedBy("apps/v1", "ReplicaSet", "x"), failed)
			p.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{TopologyKey: corev1.LabelHostname,
					LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}}}}}
			s.Pods = append(s.Pods, p)
		}, []string{"w1", "w2"}},
		"affinity to a finished pod only": {func(s *Snapshot) {
			s.Pods[0].Spec.Affinity = &corev1.Affinity{PodAffinity: &corev1.PodAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{TopologyKey: corev1.LabelHostname,
					LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "cache"}}}}}}
			s.Pods = append(s.Pods, pod("cache", "w2", ownedBy("apps/v1", "ReplicaSet", "x"), withLabels("app", "cache"), succeeded))
		}, []string{}},
		"spread with a finished pod": {func(s *Snapshot) {
			s.Pods[0].Spec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{MaxSkew: 1, TopologyKey: corev1.LabelHostname,
				WhenUnsatisfiable: corev1.DoNotSchedule, LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "web"}}}}
			s.Pods = append(s.Pods, pod("web-w1", "w1", ownedBy("apps/v1", "ReplicaSet", "x"), withLabels("app", "web"), failed))
		}, []string{"w1", "w2"}},
		"host port of a finished pod": {func(s *Snapshot) {
			s.Pods[0].Spec.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: 80, HostPort: 8080}}
			p := pod("port", "w1", ownedBy("apps/v1", "ReplicaSet", "x"), succeeded)
			p.Spec.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: 80, HostPort: 8080}}
			s.Pods = append(s.Pods, p)
		}, []string{"w1", "w2"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Snapshot{Nodes: three()}
			s.Pods = append(s.Pods, pod("web", "boot", ownedBy("apps/v1", "ReplicaSet", "web"), withLabels("app", "web")))
			c.mod(s)
			res := evaluate(t, s, Options{})
			f, _ := res.Facts(testNS + "/web")
			targets := f["placement"].(map[string]any)["restartTargets"].([]any)
			got := make([]string, 0, len(targets))
			for _, n := range targets {
				got = append(got, n.(string))
			}
			if strings.Join(got, ",") != strings.Join(c.want, ",") {
				t.Errorf("targets %v, want %v", got, c.want)
			}
		})
	}
}

func TestOperatorHereAndStopsAtReboot(t *testing.T) {
	s := &Snapshot{Nodes: three()}
	s.Pods = append(s.Pods, pod("k4all-operator-abc", "w1", ownedBy("apps/v1", "ReplicaSet", "op")))
	s.Pods = append(s.Pods, pod("cilium-x", "boot", ownedBy("apps/v1", "DaemonSet", "cilium")))
	s.Pods = append(s.Pods, pod("kube-apiserver-boot", "boot", func(p *corev1.Pod) {
		p.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "x"}
	}))
	res := evaluate(t, s, Options{Self: testNS + "/k4all-operator-abc"})
	order := make([]string, 0, len(res.Nodes))
	for _, n := range res.Nodes {
		order = append(order, n.Name)
	}
	if strings.Join(order, ",") != "boot,w2,w1" {
		t.Errorf("order %v: the operator's node goes last among the workers", order)
	}
	if f := findingOf(res.Node("w1"), KindOperatorHere); f == nil {
		t.Error("no OperatorHere")
	}
	if f := findingOf(res.Node("boot"), KindStopsAtReboot); f == nil || f.Count != 2 {
		t.Errorf("StopsAtReboot %+v", f)
	}
	if f := findingOf(res.Node("boot"), KindBarePod); f != nil {
		t.Errorf("a static pod is bare: %+v", f)
	}

	// A drain that restarts kubelet (a node-settings step) reboots nothing:
	// what stays keeps running.
	res = evaluate(t, s, Options{Self: testNS + "/k4all-operator-abc", NoReboot: true})
	if f := findingOf(res.Node("boot"), KindStopsAtReboot); f != nil {
		t.Errorf("StopsAtReboot without a reboot: %+v", f)
	}
}

func TestClusterFindings(t *testing.T) {
	s := &Snapshot{Nodes: three()}
	notReady(&s.Nodes[2])
	s.PDBs = append(s.PDBs, pdb("short", "web", 0, 1, 2, 2))
	res := evaluate(t, s, Options{})
	got := make([]string, 0, len(res.Cluster))
	for _, f := range res.Cluster {
		got = append(got, string(f.Severity)+"/"+f.Kind+"/"+f.Object.Name)
	}
	if strings.Join(got, ",") != "Blocks/NodeNotReady/w2,Info/PDBShort/short" {
		t.Errorf("cluster %v", got)
	}
	if h := res.Holding("boot", false); len(h) != 1 || h[0].Kind != KindNodeNotReady {
		t.Errorf("holding %v", h)
	}
}

func resourceQ(s string) *resource.Quantity {
	q := resource.MustParse(s)
	return &q
}
