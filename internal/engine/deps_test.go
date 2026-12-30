package engine

import (
	"maps"
	"slices"
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

func TestTopologicalSort_Linear(t *testing.T) {
	components := map[string]k4allv1alpha1.ComponentSpec{
		"a": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "1"},
		"b": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "1", DependsOn: []string{"a"}},
		"c": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "1", DependsOn: []string{"b"}},
	}

	g := NewDependencyGraph(components)
	order, err := g.TopologicalSort()
	if err != nil {
		t.Fatal(err)
	}

	if len(order) != 3 {
		t.Fatalf("expected 3 components, got %d", len(order))
	}

	indexOf := func(name string) int {
		for i, n := range order {
			if n == name {
				return i
			}
		}
		return -1
	}

	if indexOf("a") > indexOf("b") {
		t.Error("a must come before b")
	}
	if indexOf("b") > indexOf("c") {
		t.Error("b must come before c")
	}
}

func TestTopologicalSort_Diamond(t *testing.T) {
	components := map[string]k4allv1alpha1.ComponentSpec{
		"base":  {Type: k4allv1alpha1.ComponentTypeManifest, Version: "1"},
		"left":  {Type: k4allv1alpha1.ComponentTypeManifest, Version: "1", DependsOn: []string{"base"}},
		"right": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "1", DependsOn: []string{"base"}},
		"top":   {Type: k4allv1alpha1.ComponentTypeManifest, Version: "1", DependsOn: []string{"left", "right"}},
	}

	g := NewDependencyGraph(components)
	order, err := g.TopologicalSort()
	if err != nil {
		t.Fatal(err)
	}

	if len(order) != 4 {
		t.Fatalf("expected 4 components, got %d", len(order))
	}

	indexOf := func(name string) int {
		for i, n := range order {
			if n == name {
				return i
			}
		}
		return -1
	}

	if indexOf("base") > indexOf("left") || indexOf("base") > indexOf("right") {
		t.Error("base must come before left and right")
	}
	if indexOf("left") > indexOf("top") || indexOf("right") > indexOf("top") {
		t.Error("left and right must come before top")
	}
}

func TestTopologicalSort_Cycle(t *testing.T) {
	components := map[string]k4allv1alpha1.ComponentSpec{
		"a": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "1", DependsOn: []string{"c"}},
		"b": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "1", DependsOn: []string{"a"}},
		"c": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "1", DependsOn: []string{"b"}},
	}

	g := NewDependencyGraph(components)
	_, err := g.TopologicalSort()
	if err == nil {
		t.Fatal("expected cycle detection error")
	}
}

func TestTopologicalSort_NoDeps(t *testing.T) {
	components := map[string]k4allv1alpha1.ComponentSpec{
		"x": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "1"},
		"y": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "1"},
		"z": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "1"},
	}

	g := NewDependencyGraph(components)
	order, err := g.TopologicalSort()
	if err != nil {
		t.Fatal(err)
	}

	if len(order) != 3 {
		t.Fatalf("expected 3 components, got %d", len(order))
	}
}

func TestFilterActiveComponents(t *testing.T) {
	components := map[string]k4allv1alpha1.ComponentSpec{
		"calico":       {Type: k4allv1alpha1.ComponentTypeManifest, Version: "1"},
		"cilium":       {Type: k4allv1alpha1.ComponentTypeHelmOCI, Version: "1"},
		"cert-manager": {Type: k4allv1alpha1.ComponentTypeHelm, Version: "1"},
		"kubevirt":     {Type: k4allv1alpha1.ComponentTypeManifest, Version: "1", FeatureGate: "virt"},
		"argocd":       {Type: k4allv1alpha1.ComponentTypeHelm, Version: "1", FeatureGate: "argocd"},
	}

	config := k4allv1alpha1.ClusterConfigSpec{
		Networking: k4allv1alpha1.NetworkingConfig{
			CNI: k4allv1alpha1.CNIConfig{Type: "calico"},
		},
		Features: k4allv1alpha1.FeaturesConfig{
			Virt:   k4allv1alpha1.VirtConfig{Enabled: true},
			ArgoCD: k4allv1alpha1.ArgoCDConfig{Enabled: false},
		},
	}

	active := FilterActiveComponents(components, config)

	if _, ok := active["calico"]; !ok {
		t.Error("calico should be active (selected CNI)")
	}
	if _, ok := active["cilium"]; ok {
		t.Error("cilium should NOT be active (calico selected)")
	}
	if _, ok := active["cert-manager"]; !ok {
		t.Error("cert-manager should always be active")
	}
	if _, ok := active["kubevirt"]; !ok {
		t.Error("kubevirt should be active (virt enabled)")
	}
	if _, ok := active["argocd"]; ok {
		t.Error("argocd should NOT be active (argocd disabled)")
	}
}

// Rook is on only with features.rook.enabled: a cluster without the rook
// field (every v2.6.x cluster) or with it off runs no Rook, and nothing
// behind the rook gate (Cairn).
func TestFeatureEnabled_RookFollowsTheClusterConfig(t *testing.T) {
	everythingElse := k4allv1alpha1.FeaturesConfig{
		Virt:   k4allv1alpha1.VirtConfig{Enabled: true},
		ArgoCD: k4allv1alpha1.ArgoCDConfig{Enabled: true},
		OVSCNI: k4allv1alpha1.OVSCNIConfig{Enabled: true},
	}
	cairn := map[string]k4allv1alpha1.ComponentSpec{
		"cairn": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "v0.1.0", FeatureGate: FeatureRook},
	}
	for _, tc := range []struct {
		name string
		rook *k4allv1alpha1.RookConfig
		want bool
	}{
		{"no rook field", nil, false},
		{"rook: {}", &k4allv1alpha1.RookConfig{}, false},
		{"enabled false", &k4allv1alpha1.RookConfig{Enabled: false, SmallCluster: k4allv1alpha1.RookSmallClusterAllow}, false},
		{"enabled true", &k4allv1alpha1.RookConfig{Enabled: true}, true},
	} {
		features := everythingElse
		features.Rook = tc.rook
		config := k4allv1alpha1.ClusterConfigSpec{Features: features}
		if got := FeatureEnabled(FeatureRook, config); got != tc.want {
			t.Errorf("%s: rook on %v, want %v", tc.name, got, tc.want)
		}
		if _, got := FilterActiveComponents(cairn, config)["cairn"]; got != tc.want {
			t.Errorf("%s: cairn active %v, want %v", tc.name, got, tc.want)
		}
	}
}

// NFS is on only with features.nfs.enabled: a cluster without the nfs field
// (every cluster before v2.7.2), or with it off, runs no csi-driver-nfs,
// whatever its classes say. The group is csi-driver-nfs alone: the shared
// snapshot controller follows its own gate.
func TestFeatureEnabled_NFSFollowsTheClusterConfig(t *testing.T) {
	everythingElse := k4allv1alpha1.FeaturesConfig{
		Virt:   k4allv1alpha1.VirtConfig{Enabled: true},
		ArgoCD: k4allv1alpha1.ArgoCDConfig{Enabled: true},
		Rook:   &k4allv1alpha1.RookConfig{Enabled: true},
	}
	components := map[string]k4allv1alpha1.ComponentSpec{
		"csi-driver-nfs": {Type: k4allv1alpha1.ComponentTypeHelm, Version: "4.13.6", FeatureGate: FeatureNFS},
	}
	classes := []k4allv1alpha1.NFSClass{{Name: "nas", Server: "nas.example.lan", Share: "/k8s"}}
	for _, tc := range []struct {
		name string
		nfs  *k4allv1alpha1.NFSConfig
		want bool
	}{
		{"no nfs field", nil, false},
		{"nfs: {}", &k4allv1alpha1.NFSConfig{}, false},
		{"classes, enabled false", &k4allv1alpha1.NFSConfig{Classes: classes}, false},
		{"enabled true", &k4allv1alpha1.NFSConfig{Enabled: true}, true},
		{"enabled true, classes", &k4allv1alpha1.NFSConfig{Enabled: true, Classes: classes}, true},
	} {
		features := everythingElse
		features.NFS = tc.nfs
		config := k4allv1alpha1.ClusterConfigSpec{Features: features}
		if got := FeatureEnabled(FeatureNFS, config); got != tc.want {
			t.Errorf("%s: nfs on %v, want %v", tc.name, got, tc.want)
		}
		if _, got := FilterActiveComponents(components, config)["csi-driver-nfs"]; got != tc.want {
			t.Errorf("%s: csi-driver-nfs active %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Velero is on only with features.velero.enabled: a cluster without the
// velero field, or with it off, runs no Velero and no Cellar, whatever its
// defaults say. Both components are of the gate velero.
func TestFeatureEnabled_VeleroFollowsTheClusterConfig(t *testing.T) {
	everythingElse := k4allv1alpha1.FeaturesConfig{
		Virt: k4allv1alpha1.VirtConfig{Enabled: true},
		Rook: &k4allv1alpha1.RookConfig{Enabled: true},
		NFS:  &k4allv1alpha1.NFSConfig{Enabled: true},
	}
	components := map[string]k4allv1alpha1.ComponentSpec{
		"velero": {Type: k4allv1alpha1.ComponentTypeHelm, Version: "12.2.5", FeatureGate: FeatureVelero},
		"cellar": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "v0.1.0", FeatureGate: FeatureVelero,
			DependsOn: []string{"velero"}},
	}
	off := false
	defaults := &k4allv1alpha1.VeleroDefaults{VolumeMethod: k4allv1alpha1.VeleroVolumeMethodSnapshot}
	for _, tc := range []struct {
		name   string
		velero *k4allv1alpha1.VeleroConfig
		want   bool
	}{
		{"no velero field", nil, false},
		{"velero: {}", &k4allv1alpha1.VeleroConfig{}, false},
		{"defaults, enabled false", &k4allv1alpha1.VeleroConfig{Defaults: defaults}, false},
		{"enabled true", &k4allv1alpha1.VeleroConfig{Enabled: true}, true},
		{"enabled true, no node agent", &k4allv1alpha1.VeleroConfig{Enabled: true, NodeAgent: &off, Defaults: defaults}, true},
	} {
		features := everythingElse
		features.Velero = tc.velero
		config := k4allv1alpha1.ClusterConfigSpec{Features: features}
		if got := FeatureEnabled(FeatureVelero, config); got != tc.want {
			t.Errorf("%s: velero on %v, want %v", tc.name, got, tc.want)
		}
		active := FilterActiveComponents(components, config)
		for name := range components {
			if _, got := active[name]; got != tc.want {
				t.Errorf("%s: %s active %v, want %v", tc.name, name, got, tc.want)
			}
		}
	}
}

// Cloister is on only with features.cloister.enabled: a cluster without the
// cloister field, or with it off, runs neither Cloister nor its engine. It
// brings nothing else: the snapshot controller follows its own gate.
func TestFeatureEnabled_CloisterFollowsTheClusterConfig(t *testing.T) {
	everythingElse := k4allv1alpha1.FeaturesConfig{
		Virt:   k4allv1alpha1.VirtConfig{Enabled: true},
		Velero: &k4allv1alpha1.VeleroConfig{Enabled: true},
	}
	components := map[string]k4allv1alpha1.ComponentSpec{
		"cloister-engine": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "v0.1.0", FeatureGate: FeatureCloister,
			DependsOn: []string{"cert-manager"}},
		"cloister": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "v0.1.0", FeatureGate: FeatureCloister,
			DependsOn: []string{"cloister-engine"}},
	}
	for _, tc := range []struct {
		name     string
		cloister *k4allv1alpha1.CloisterConfig
		want     bool
	}{
		{"no cloister field", nil, false},
		{"cloister: {}", &k4allv1alpha1.CloisterConfig{}, false},
		{"enabled true", &k4allv1alpha1.CloisterConfig{Enabled: true}, true},
	} {
		features := everythingElse
		features.Cloister = tc.cloister
		config := k4allv1alpha1.ClusterConfigSpec{Features: features}
		if got := FeatureEnabled(FeatureCloister, config); got != tc.want {
			t.Errorf("%s: cloister on %v, want %v", tc.name, got, tc.want)
		}
		active := FilterActiveComponents(components, config)
		for name := range components {
			if _, got := active[name]; got != tc.want {
				t.Errorf("%s: %s active %v, want %v", tc.name, name, got, tc.want)
			}
		}
	}
	alone := k4allv1alpha1.ClusterConfigSpec{Features: k4allv1alpha1.FeaturesConfig{
		Cloister: &k4allv1alpha1.CloisterConfig{Enabled: true}}}
	if FeatureEnabled(FeatureSnapshots, alone) {
		t.Error("cloister alone turns the snapshot controller on")
	}
}

// The boot server has a switch of its own beside hosted clusters: alone it
// brings neither Cloister with hosted clusters nor the engine, and
// features.cloister.enabled means what it meant without it.
func TestFeatureEnabled_CloisterBootServerWithAndWithoutHostedClusters(t *testing.T) {
	gated := func(gate string) k4allv1alpha1.ComponentSpec {
		return k4allv1alpha1.ComponentSpec{Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1", FeatureGate: gate}
	}
	components := map[string]k4allv1alpha1.ComponentSpec{
		"cloister-engine": gated(FeatureCloister), "cloister": gated(FeatureCloister), "cloister-boot": gated(FeatureCloisterBootServer),
	}
	boot := func(on bool) *k4allv1alpha1.CloisterBootServerConfig {
		return &k4allv1alpha1.CloisterBootServerConfig{Enabled: on}
	}
	for _, tc := range []struct {
		name     string
		cloister *k4allv1alpha1.CloisterConfig
		want     []string
	}{
		{"nothing", nil, nil},
		{"both off", &k4allv1alpha1.CloisterConfig{BootServer: boot(false)}, nil},
		{"hosted clusters, as ever", &k4allv1alpha1.CloisterConfig{Enabled: true}, []string{"cloister", "cloister-engine"}},
		{"the boot server alone", &k4allv1alpha1.CloisterConfig{BootServer: boot(true)}, []string{"cloister-boot"}},
		{"both", &k4allv1alpha1.CloisterConfig{Enabled: true, BootServer: boot(true)}, []string{"cloister", "cloister-boot", "cloister-engine"}},
	} {
		config := k4allv1alpha1.ClusterConfigSpec{Features: k4allv1alpha1.FeaturesConfig{Cloister: tc.cloister}}
		if got := slices.Sorted(maps.Keys(FilterActiveComponents(components, config))); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The CSI snapshot controller serves the four features (D13, D18): KubeVirt
// and Hangar snapshot VM disks, ceph-rbd and nfs have a VolumeSnapshotClass,
// csi-driver-nfs's csi-snapshotter needs the API, and Velero backs volumes
// up from CSI snapshots. It is on with any of them, off with none.
func TestFeatureEnabled_SnapshotsWithVirtRookNFSOrVelero(t *testing.T) {
	rookOn := &k4allv1alpha1.RookConfig{Enabled: true}
	nfsOn := &k4allv1alpha1.NFSConfig{Enabled: true}
	veleroOn := &k4allv1alpha1.VeleroConfig{Enabled: true}
	for _, tc := range []struct {
		name   string
		virt   bool
		rook   *k4allv1alpha1.RookConfig
		nfs    *k4allv1alpha1.NFSConfig
		velero *k4allv1alpha1.VeleroConfig
		want   bool
	}{
		{"none", false, nil, nil, nil, false},
		{"rook field off", false, &k4allv1alpha1.RookConfig{}, nil, nil, false},
		{"nfs field off, with classes", false, nil,
			&k4allv1alpha1.NFSConfig{Classes: []k4allv1alpha1.NFSClass{{Name: "nas"}}}, nil, false},
		{"velero field off", false, nil, nil, &k4allv1alpha1.VeleroConfig{}, false},
		{"virt", true, nil, nil, nil, true},
		{"rook", false, rookOn, nil, nil, true},
		{"nfs", false, nil, nfsOn, nil, true},
		{"velero", false, nil, nil, veleroOn, true},
		{"virt and rook", true, rookOn, nil, nil, true},
		{"all four", true, rookOn, nfsOn, veleroOn, true},
	} {
		config := k4allv1alpha1.ClusterConfigSpec{Features: k4allv1alpha1.FeaturesConfig{
			Virt:   k4allv1alpha1.VirtConfig{Enabled: tc.virt},
			Rook:   tc.rook,
			NFS:    tc.nfs,
			Velero: tc.velero,
		}}
		if got := FeatureEnabled(FeatureSnapshots, config); got != tc.want {
			t.Errorf("%s: snapshots on %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Hangar's node agent comes with virt (D6) unless the ClusterConfig says
// nodeAgent: false; absent means the release's default, installed.
func TestFilterActiveComponents_HangarNodeAgent(t *testing.T) {
	components := map[string]k4allv1alpha1.ComponentSpec{
		"hangar":            {Type: k4allv1alpha1.ComponentTypeManifest, Version: "v0.1.0", FeatureGate: FeatureVirt},
		"hangar-node-agent": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "v0.1.0", FeatureGate: FeatureVirt},
	}
	yes, no := true, false
	for _, tc := range []struct {
		name   string
		virt   bool
		hangar *k4allv1alpha1.HangarSettings
		want   bool
	}{
		{"virt off", false, nil, false},
		{"virt off, nodeAgent true", false, &k4allv1alpha1.HangarSettings{NodeAgent: &yes}, false},
		{"virt, no hangar field", true, nil, true},
		{"virt, hangar: {}", true, &k4allv1alpha1.HangarSettings{}, true},
		{"virt, nodeAgent true", true, &k4allv1alpha1.HangarSettings{NodeAgent: &yes}, true},
		{"virt, nodeAgent false", true, &k4allv1alpha1.HangarSettings{NodeAgent: &no}, false},
	} {
		config := k4allv1alpha1.ClusterConfigSpec{Features: k4allv1alpha1.FeaturesConfig{
			Virt: k4allv1alpha1.VirtConfig{Enabled: tc.virt, Hangar: tc.hangar},
		}}
		active := FilterActiveComponents(components, config)
		if _, got := active["hangar-node-agent"]; got != tc.want {
			t.Errorf("%s: hangar-node-agent active %v, want %v", tc.name, got, tc.want)
		}
		if _, got := active["hangar"]; got != tc.virt {
			t.Errorf("%s: hangar active %v, want %v (with virt)", tc.name, got, tc.virt)
		}
	}
}

// Hangar's guest bridge, as its node agent: with virt unless the
// ClusterConfig says guestBridge: false (absent: installed), and each switch
// leaves the other component alone.
func TestFilterActiveComponents_HangarGuestBridge(t *testing.T) {
	components := map[string]k4allv1alpha1.ComponentSpec{
		"hangar-node-agent":   {Type: k4allv1alpha1.ComponentTypeManifest, Version: "v0.2.0", FeatureGate: FeatureVirt},
		"hangar-guest-bridge": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "v0.2.0", FeatureGate: FeatureVirt},
	}
	yes, no := true, false
	for _, tc := range []struct {
		name              string
		virt              bool
		hangar            *k4allv1alpha1.HangarSettings
		bridge, nodeAgent bool
	}{
		{"virt off", false, nil, false, false},
		{"virt off, guestBridge true", false, &k4allv1alpha1.HangarSettings{GuestBridge: &yes}, false, false},
		{"virt, no hangar field", true, nil, true, true},
		{"virt, hangar: {}", true, &k4allv1alpha1.HangarSettings{}, true, true},
		{"virt, guestBridge true", true, &k4allv1alpha1.HangarSettings{GuestBridge: &yes}, true, true},
		{"virt, guestBridge false", true, &k4allv1alpha1.HangarSettings{GuestBridge: &no}, false, true},
		{"virt, nodeAgent false", true, &k4allv1alpha1.HangarSettings{NodeAgent: &no}, true, false},
		{"virt, both false", true, &k4allv1alpha1.HangarSettings{NodeAgent: &no, GuestBridge: &no}, false, false},
	} {
		config := k4allv1alpha1.ClusterConfigSpec{Features: k4allv1alpha1.FeaturesConfig{
			Virt: k4allv1alpha1.VirtConfig{Enabled: tc.virt, Hangar: tc.hangar},
		}}
		active := FilterActiveComponents(components, config)
		if _, got := active["hangar-guest-bridge"]; got != tc.bridge {
			t.Errorf("%s: hangar-guest-bridge active %v, want %v", tc.name, got, tc.bridge)
		}
		if _, got := active["hangar-node-agent"]; got != tc.nodeAgent {
			t.Errorf("%s: hangar-node-agent active %v, want %v", tc.name, got, tc.nodeAgent)
		}
	}
}

// The gates the ReleaseManifest names follow their ClusterConfig switch.
func TestFeatureEnabled_FollowsTheClusterConfig(t *testing.T) {
	for _, gate := range []string{FeatureVirt, "argocd", "ovsCni"} {
		on := k4allv1alpha1.ClusterConfigSpec{Features: k4allv1alpha1.FeaturesConfig{
			Virt:   k4allv1alpha1.VirtConfig{Enabled: true},
			ArgoCD: k4allv1alpha1.ArgoCDConfig{Enabled: true},
			OVSCNI: k4allv1alpha1.OVSCNIConfig{Enabled: true},
		}}
		if !FeatureEnabled(gate, on) {
			t.Errorf("%s: off with its switch on", gate)
		}
		if FeatureEnabled(gate, k4allv1alpha1.ClusterConfigSpec{}) {
			t.Errorf("%s: on with its switch off", gate)
		}
	}
	if FeatureEnabled("unknown", k4allv1alpha1.ClusterConfigSpec{}) {
		t.Error("an unknown gate is on")
	}
}

func TestFeatureEnabled_Galleria(t *testing.T) {
	var c k4allv1alpha1.ClusterConfigSpec
	if FeatureEnabled(FeatureGalleria, c) {
		t.Error("galleria is on without features.galleria")
	}
	c.Features.Galleria = &k4allv1alpha1.GalleriaConfig{}
	if FeatureEnabled(FeatureGalleria, c) {
		t.Error("galleria is on with enabled: false")
	}
	c.Features.Galleria.Enabled = true
	if !FeatureEnabled(FeatureGalleria, c) || FeatureEnabled(FeatureSnapshots, c) {
		t.Error("features.galleria.enabled turns on galleria, and nothing else")
	}
}
