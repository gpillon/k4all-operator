package readiness

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// kvNodes are three nodes that run VMs: boot and w1 Intel with the same host
// model, w2 AMD.
func kvNodes() []corev1.Node {
	intel := func(n *corev1.Node) {
		n.Labels[cpuVendorLabel+"Intel"] = yes
		n.Labels[hostModelCPULabel+"Skylake-Client-IBRS"] = yes
		n.Labels[hostModelFeatureLabel+"vmx"] = yes
		n.Labels[migrationCPUModelLabel+"Skylake-Client-IBRS"] = yes
		n.Labels[cpuFeatureLabel+"vmx"] = yes
	}
	amd := func(n *corev1.Node) {
		n.Labels[cpuVendorLabel+"AMD"] = yes
		n.Labels[hostModelCPULabel+"EPYC-Rome"] = yes
		n.Labels[migrationCPUModelLabel+"EPYC-Rome"] = yes
	}
	return []corev1.Node{
		node("boot", "bootstrap", schedulable, intel), node("w1", "worker", schedulable, intel), node("w2", "worker", schedulable, amd),
	}
}

func TestVMMigratability(t *testing.T) {
	for name, tc := range map[string]struct {
		opts     []vmOpt
		mod      func(*Snapshot)
		want     string
		contains string
	}{
		"None shuts down":      {opts: []vmOpt{strategy("None")}, want: "Disrupts/" + KindVMShutdown, contains: "at once on w1"},
		"no strategy is None":  {want: "Disrupts/" + KindVMShutdown},
		"cluster default":      {mod: func(s *Snapshot) { s.KubeVirts = append(s.KubeVirts, kubevirtCR("LiveMigrate")) }, want: "Info/VMLiveMigrates"},
		"LiveMigrate migrates": {opts: []vmOpt{strategy("LiveMigrate")}, want: "Info/VMLiveMigrates", contains: "live, to w1"},
		"DisksNotLiveMigratable": {opts: []vmOpt{strategy("LiveMigrate"), notMigratable("DisksNotLiveMigratable")},
			want: "Blocks/" + KindVMNotMigratable, contains: "DisksNotLiveMigratable"},
		"InterfaceNotLiveMigratable": {opts: []vmOpt{strategy("External"), notMigratable("InterfaceNotLiveMigratable")},
			want: "Blocks/" + KindVMNotMigratable, contains: "InterfaceNotLiveMigratable"},
		"HostDeviceNotLiveMigratable": {opts: []vmOpt{strategy("LiveMigrate"), notMigratable("HostDeviceNotLiveMigratable")},
			want: "Blocks/" + KindVMNotMigratable, contains: "HostDeviceNotLiveMigratable"},
		"HotplugNotLiveMigratable": {opts: []vmOpt{strategy("LiveMigrate"), notMigratable("HotplugNotLiveMigratable")},
			want: "Blocks/" + KindVMNotMigratable, contains: "HotplugNotLiveMigratable"},
		"IfPossible and not migratable shuts down": {opts: []vmOpt{strategy("LiveMigrateIfPossible"), notMigratable("DisksNotLiveMigratable")},
			want: "Disrupts/" + KindVMShutdown, contains: "cannot migrate live"},
		"clipboard hook": {opts: []vmOpt{strategy("LiveMigrate"), clipboardHook},
			want: "Blocks/" + KindVMNotMigratable, contains: "clipboard hook"},
		"host model only on another vendor": {opts: []vmOpt{strategy("LiveMigrate")},
			mod:  func(s *Snapshot) { s.Nodes[1].Spec.Unschedulable = true },
			want: "Blocks/" + KindVMNotMigratable, contains: "compatible CPU"},
		"no host model label": {opts: []vmOpt{strategy("LiveMigrate")},
			mod: func(s *Snapshot) {
				for k := range s.Nodes[0].Labels {
					if strings.HasPrefix(k, hostModelCPULabel) {
						delete(s.Nodes[0].Labels, k)
					}
				}
			},
			want: "Blocks/" + KindVMNotMigratable},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Snapshot{Nodes: kvNodes()}
			vm(s, "web", "boot", tc.opts...)
			if tc.mod != nil {
				tc.mod(s)
			}
			res := evaluate(t, s, Options{})
			boot := res.Node("boot")
			got := kinds(boot)
			if got[tc.want] != 1 {
				t.Fatalf("no %s: %v", tc.want, boot.Findings)
			}
			kind := tc.want[strings.Index(tc.want, "/")+1:]
			f := findingOf(boot, kind)
			if !strings.Contains(f.Message, tc.contains) {
				t.Errorf("message %q does not say %q", f.Message, tc.contains)
			}
			if f.Object.Kind != kindVM || f.Object.Group != "kubevirt.io" || f.Object.Name != "web" {
				t.Errorf("object %+v", f.Object)
			}
		})
	}
}

func kubevirtCR(strategy string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1", "kind": "KubeVirt", "metadata": map[string]any{"namespace": "kubevirt", "name": "kubevirt"},
		"spec": map[string]any{"configuration": map[string]any{"evictionStrategy": strategy}},
	}}
}

func TestVMHostDeviceCapacity(t *testing.T) {
	vf := corev1.ResourceName("example.com/iris-xe-vf")
	s := &Snapshot{Nodes: kvNodes()}
	s.Nodes[0].Status.Allocatable[vf] = *resourceQ("2")
	launcher := vm(s, "gpu", "boot", strategy("None"), func(vmi map[string]any) {
		vmi["spec"].(map[string]any)["domain"].(map[string]any)["devices"] = map[string]any{
			"hostDevices": []any{map[string]any{"name": "vf", "deviceName": string(vf)}}}
	})
	requests(vf, "1")(launcher)
	res := evaluate(t, s, Options{})
	f := findingOf(res.Node("boot"), KindVMShutdown)
	if f == nil || !strings.Contains(f.Message, "only when boot is back") || !strings.Contains(f.Message, "no other node has a free example.com/iris-xe-vf") {
		t.Fatalf("VMShutdown %+v", f)
	}
	if s := res.Report.Summary; s.VMShutdowns != 1 || s.VMsDownUntilNodeBack != 1 {
		t.Errorf("summary %+v", s)
	}
	// A node with a free VF: it starts again there.
	s.Nodes[2].Status.Allocatable[vf] = *resourceQ("1")
	res = evaluate(t, s, Options{})
	if f := findingOf(res.Node("boot"), KindVMShutdown); !strings.Contains(f.Message, "at once on w2, on an AMD CPU (it ran on Intel)") {
		t.Errorf("VMShutdown %q", f.Message)
	}
}

func TestVMShutsDownTwiceInAHop(t *testing.T) {
	s := &Snapshot{Nodes: kvNodes()}
	s.Nodes[1].Spec.Unschedulable = true // w1 cordoned by its admin: every VM goes to w2, then w2's drain
	vm(s, "web", "boot")
	vm(s, "halted", "boot", func(map[string]any) {})
	s.VMs[1].Object["spec"] = map[string]any{"runStrategy": "Manual"}
	res := evaluate(t, s, Options{Order: []string{"boot", "w2"}})
	if f := findingOf(res.Node("w2"), KindVMShutdown); f == nil || !strings.Contains(f.Message, "second time in this hop") {
		t.Fatalf("w2: %+v", res.Node("w2").Findings)
	}
	boot := res.Node("boot")
	var halted *Finding
	for i := range boot.Findings {
		if boot.Findings[i].Object.Name == "halted" {
			halted = &boot.Findings[i]
		}
	}
	if halted == nil || !strings.Contains(halted.Message, "stays off (runStrategy Manual)") {
		t.Errorf("halted: %+v", halted)
	}
	if len(res.Node("w2").VMShutdowns) != 1 {
		t.Errorf("a VM that stays off moved to w2: %v", res.Node("w2").VMShutdowns)
	}
	if s := res.Report.Summary; s.VMShutdowns != 2 || s.VMsDownUntilNodeBack != 0 {
		t.Errorf("summary %+v", s)
	}
}

// After a live migration the source launcher stays on its old node, phase
// Succeeded; the new launcher carries KubeVirt's anti-affinity against the
// VMI's pods. The finished pod does not keep the VM off its old node.
func TestVMMigratesBackAfterAMigration(t *testing.T) {
	s := &Snapshot{Nodes: kvNodes()}
	const createdBy = "kubevirt.io/created-by"
	launcher := vm(s, "web", "w1", strategy("LiveMigrate"))
	withLabels(createdBy, "vmi-uid-web")(launcher)
	launcher.Spec.Affinity = &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{TopologyKey: corev1.LabelHostname,
			LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{createdBy: "vmi-uid-web"}}}}}}
	source := pod("virt-launcher-web-fghij", "boot", ownedBy("kubevirt.io/v1", "VirtualMachineInstance", "web"),
		withLabels("kubevirt.io", "virt-launcher", "vm.kubevirt.io/name", "web", createdBy, "vmi-uid-web"),
		nodeSelector("kubevirt.io/schedulable", yes), requests(corev1.ResourceMemory, "1Gi"), succeeded)
	s.Pods = append(s.Pods, source)
	res := evaluate(t, s, Options{})
	w1 := res.Node("w1")
	f := findingOf(w1, "VMLiveMigrates")
	if f == nil || f.Severity != "Info" || !strings.Contains(f.Message, "live, to boot") {
		t.Fatalf("w1: %+v", w1.Findings)
	}
	if got := kinds(w1); got["Disrupts/"+KindVMShutdown] != 0 || got["Blocks/"+KindVMNotMigratable] != 0 {
		t.Errorf("w1: %v", got)
	}
}

// alone takes the VirtualMachine away: nothing makes the VMI again.
func alone(vmi map[string]any) {
	md := vmi["metadata"].(map[string]any)
	delete(md, "ownerReferences")
	md["uid"], md["creationTimestamp"] = "u-alone", "2026-12-01T00:00:00Z"
}

func inPhase(phase string) vmOpt {
	return func(vmi map[string]any) { vmi["status"].(map[string]any)["phase"] = phase }
}

// A VMI that nothing makes again holds the node when its drain would shut it
// down, as a bare pod does, with one answer: acknowledge on the VMI
// (k4all-operator#232). One that moves, or that a controller makes again, or
// that has ended, does not.
func TestAVMIWithoutAVirtualMachineHoldsTheNode(t *testing.T) {
	const shutdown = KindVMShutdown
	for name, tc := range map[string]struct {
		opts     []vmOpt
		want     string // "" when it holds nothing
		contains string
	}{
		"it could migrate":  {[]vmOpt{alone, strategy("None")}, shutdown, "makes it again; migrate it live, stop it yourself, or accept that it is lost"},
		"it cannot migrate": {[]vmOpt{alone, strategy("LiveMigrateIfPossible"), notMigratable("DisksNotLiveMigratable")}, shutdown, "accept that it is lost (it cannot migrate live: "},
		"its eviction is refused": {[]vmOpt{alone, strategy("LiveMigrate"), notMigratable("DisksNotLiveMigratable")},
			KindVMNotMigratable, "nothing makes it again once it stops"},
		"it migrates": {[]vmOpt{alone, strategy("LiveMigrate")}, "", ""},
		"a replica set makes another": {[]vmOpt{strategy("None"), func(vmi map[string]any) {
			vmi["metadata"].(map[string]any)["ownerReferences"] = []any{map[string]any{"apiVersion": "kubevirt.io/v1",
				"kind": "VirtualMachineInstanceReplicaSet", "name": "web", "uid": "u-rs", "controller": true}}
		}}, "", "its VirtualMachineInstanceReplicaSet makes another"},
		"it has ended": {[]vmOpt{alone, inPhase("Succeeded")}, "", "stays off"},
		"somebody deletes it": {[]vmOpt{alone, func(vmi map[string]any) {
			vmi["metadata"].(map[string]any)["deletionTimestamp"] = "2026-12-02T00:00:00Z"
		}}, "", "stays off"},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Snapshot{Nodes: kvNodes()}
			vm(s, "web", "boot", tc.opts...)
			s.VMs = nil
			res := evaluate(t, s, Options{})
			held := res.Holding("boot", false)
			if tc.want == "" {
				if len(held) != 0 {
					t.Errorf("held by %+v", held)
				}
				if f := findingOf(res.Node("boot"), shutdown); tc.contains != "" && (f == nil || !strings.Contains(f.Message, tc.contains) || f.UID != "") {
					t.Errorf("VMShutdown %+v, want %q in it and no uid", f, tc.contains)
				}
				return
			}
			if len(held) != 1 || held[0].Kind != tc.want || !strings.Contains(held[0].Message, tc.contains) {
				t.Fatalf("held by %+v, want one %s with %q", held, tc.want, tc.contains)
			}
			f := held[0]
			vmi := k4allv1alpha1.ObjectRef{Group: "kubevirt.io", Kind: "VirtualMachineInstance", Namespace: testNS, Name: "web"}
			if f.Object != vmi || f.UID != "u-alone" || f.Created.IsZero() {
				t.Errorf("object %+v uid %q created %v", f.Object, f.UID, f.Created)
			}
			if len(f.Remediations) != 1 || f.Remediations[0].Remediation != AcknowledgeID || f.Remediations[0].Target != vmi {
				t.Errorf("options %+v, want acknowledge on the VMI alone", f.Remediations)
			}
		})
	}
}
