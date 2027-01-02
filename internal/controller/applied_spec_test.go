package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"testing"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// cluster is a fake API server holding one ReleaseManifest and one
// ClusterConfig, reconciled as many times as a test needs.
type cluster struct {
	t *testing.T
	c client.Client
	r *ReleaseReconciler
}

func newCluster(t *testing.T, components map[string]k4allv1alpha1.ComponentSpec, status map[string]k4allv1alpha1.ComponentStatus) *cluster {
	t.Helper()
	s := gateScheme(t)
	rm := &k4allv1alpha1.ReleaseManifest{
		ObjectMeta: metav1.ObjectMeta{Name: "k4all"},
		Spec:       k4allv1alpha1.ReleaseManifestSpec{Components: components},
		Status:     k4allv1alpha1.ReleaseManifestStatus{Components: status},
	}
	cc := &k4allv1alpha1.ClusterConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "k4all-cluster-config"},
		Spec: k4allv1alpha1.ClusterConfigSpec{
			Networking: k4allv1alpha1.NetworkingConfig{CNI: k4allv1alpha1.CNIConfig{Type: "calico"}},
		},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(rm, cc).
		WithStatusSubresource(&k4allv1alpha1.ReleaseManifest{}, &k4allv1alpha1.ClusterConfig{}).
		WithReturnManagedFields().
		Build()
	return &cluster{t: t, c: c, r: &ReleaseReconciler{Client: c, Scheme: s, Log: logr.Discard()}}
}

func (cl *cluster) reconcile() ctrl.Result {
	cl.t.Helper()
	res, err := cl.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "k4all"}})
	if err != nil {
		cl.t.Fatalf("Reconcile: %v", err)
	}
	return res
}

func (cl *cluster) manifest() *k4allv1alpha1.ReleaseManifest {
	cl.t.Helper()
	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := cl.c.Get(context.Background(), types.NamespacedName{Name: "k4all"}, rm); err != nil {
		cl.t.Fatal(err)
	}
	return rm
}

func (cl *cluster) updateSpec(name string, mutate func(*k4allv1alpha1.ComponentSpec)) {
	cl.t.Helper()
	rm := cl.manifest()
	spec := rm.Spec.Components[name]
	mutate(&spec)
	rm.Spec.Components[name] = spec
	if err := cl.c.Update(context.Background(), rm); err != nil {
		cl.t.Fatal(err)
	}
}

func (cl *cluster) state(name string) k4allv1alpha1.ComponentState {
	cl.t.Helper()
	return cl.manifest().Status.Components[name].State
}

// "probe" uses an unsupported type: applying it fails at once without network
// access, so a Failed state means the operator tried to apply it again.
func TestReconcile_SpecChangeAtSameVersionIsReapplied(t *testing.T) {
	cl := newCluster(t,
		map[string]k4allv1alpha1.ComponentSpec{"probe": {Type: "unsupported", Version: "1"}},
		map[string]k4allv1alpha1.ComponentStatus{"probe": {State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: "1"}},
	)

	cl.reconcile()
	if st := cl.state("probe"); st != k4allv1alpha1.ComponentStateInstalled {
		t.Fatalf("after adopting an installed component: state = %q, want Installed (no reinstall on operator upgrade)", st)
	}
	if cl.manifest().Status.Components["probe"].AppliedHash == "" {
		t.Fatalf("adopted component has no appliedHash recorded")
	}

	cl.reconcile()
	if st := cl.state("probe"); st != k4allv1alpha1.ComponentStateInstalled {
		t.Fatalf("unchanged spec: state = %q, want Installed", st)
	}

	cl.updateSpec("probe", func(s *k4allv1alpha1.ComponentSpec) {
		s.InlineManifests = []string{"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: probe\n"}
	})
	cl.reconcile()
	if st := cl.state("probe"); st != k4allv1alpha1.ComponentStateFailed {
		t.Fatalf("spec changed at the same version: state = %q, want Failed (i.e. applied again)", st)
	}
}

// oldAppliedHash is the hash v0.5.2 and earlier recorded: no hook revision.
func oldAppliedHash(t *testing.T, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) string {
	t.Helper()
	hookConfig := config
	hookConfig.ComponentOverrides = nil
	inputs := struct {
		Spec     k4allv1alpha1.ComponentSpec      `json:"spec"`
		Override *k4allv1alpha1.ComponentOverride `json:"override,omitempty"`
		Config   *k4allv1alpha1.ClusterConfigSpec `json:"config,omitempty"`
	}{Spec: spec, Config: &hookConfig}
	raw, err := json.Marshal(inputs)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// A hook with a values revision (cilium) changes the hash an older operator
// recorded, so the component is applied again after the operator upgrade;
// one without (topolvm) is at the hash that an older operator recorded, and
// is left alone.
func TestAppliedHash_HookRevisionReappliesOnlyThatComponent(t *testing.T) {
	r := &ReleaseReconciler{Log: logr.Discard()}
	r.hookReg = hooks.NewRegistry(nil, logr.Discard())
	var config k4allv1alpha1.ClusterConfigSpec
	config.Networking.CNI.Type = "cilium"
	config.Features.Virt.Enabled = true
	spec := k4allv1alpha1.ComponentSpec{Type: "helm", Version: "1.19.8"}

	for name, again := range map[string]bool{"cilium": true, "topolvm": false} {
		hash := r.appliedHash(name, spec, config, nil)
		st := k4allv1alpha1.ComponentStatus{AppliedHash: oldAppliedHash(t, spec, config)}
		if err := r.adoptWholeConfigHash(context.Background(), name, spec, config, nil, &st, hash); err != nil {
			t.Fatal(err)
		}
		if (st.AppliedHash != hash) != again {
			t.Errorf("%s: applied again after the upgrade from an older operator: %t, want %t", name, !again, again)
		}
	}
}

// A binary for one architecture is installed once more after the update of the
// operator, at the same version: the one that is there can be the build for
// another architecture (#302). One without an architecture is left alone.
func TestAppliedHash_ABinaryForAnArchitectureIsInstalledAgain(t *testing.T) {
	r := &ReleaseReconciler{Log: logr.Discard(), hookReg: hooks.NewRegistry(nil, logr.Discard())}
	for source, again := range map[string]bool{
		"https://example.com/{{ version }}/tool-{{ arch }}": true,
		"https://example.com/{{ version }}/tool.sh":         false,
	} {
		spec := k4allv1alpha1.ComponentSpec{Type: k4allv1alpha1.ComponentTypeBinary, Version: "v1", Source: source}
		raw, err := json.Marshal(map[string]any{"spec": spec})
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(raw)
		before := hex.EncodeToString(sum[:])
		if got := r.appliedHash("tool", spec, k4allv1alpha1.ClusterConfigSpec{}, nil); (got != before) != again {
			t.Errorf("%s: installed again: %v, want %v", source, got != before, again)
		}
	}
}

// hookedComponents are the components with a hook: their appliedHash
// covers what the hook reads of the ClusterConfig spec.
var hookedComponents = []string{"kubevirt", "cdi", "cilium", "headlamp", "ingress-nginx", "traefik", "metallb", "topolvm",
	"calico", "nmstate", "kubevirt-manager", "hangar-node-agent", "hangar-guest-bridge", "rook-ceph", "snapshot-controller"}

// How the drains treat what they find (spec.upgrades) and the rollout's own
// controls (spec.nodes.rollout) are no input of any component: a remediation
// mode, an approval or a paused rollout applies none again. What does is in
// TestAppliedHash_AnEditAppliesOnlyWhatItConcerns.
func TestAppliedHash_RemediationModesAndRolloutApplyNoComponentAgain(t *testing.T) {
	r := &ReleaseReconciler{Log: logr.Discard()}
	r.hookReg = hooks.NewRegistry(nil, logr.Discard())
	var config k4allv1alpha1.ClusterConfigSpec
	config.Networking.CNI.Type = ciliumCNI
	config.Features.Virt.Enabled = true
	config.Nodes = &k4allv1alpha1.NodesConfig{}
	spec := k4allv1alpha1.ComponentSpec{Type: "helm", Version: "1.0.0"}

	modes := config
	modes.Upgrades = &k4allv1alpha1.UpgradesConfig{Remediations: map[string]k4allv1alpha1.RemediationMode{
		"cnpg-maintenance-window": k4allv1alpha1.RemediationModeAuto, "vm-stop-start": k4allv1alpha1.RemediationModeOff}}
	rollout := config
	rollout.Nodes = &k4allv1alpha1.NodesConfig{Rollout: &k4allv1alpha1.NodeRollout{Paused: true,
		Approvals: []k4allv1alpha1.NodeRolloutApproval{{Remediation: "pdb-scale-up", SettingsHash: "0011223344556677",
			Target: k4allv1alpha1.ObjectRef{Group: "apps", Kind: "Deployment", Namespace: "a", Name: "b"}}}}}

	for _, name := range hookedComponents {
		if r.hookReg.Get(name) == nil {
			t.Fatalf("%s has no hook", name)
		}
		base := r.appliedHash(name, spec, config, nil)
		if got := r.appliedHash(name, spec, modes, nil); got != base {
			t.Errorf("%s: a remediation mode changes its appliedHash", name)
		}
		if got := r.appliedHash(name, spec, rollout, nil); got != base {
			t.Errorf("%s: a paused rollout or a rollout approval changes its appliedHash", name)
		}
	}
}

// v06AppliedHash is the hash operator v0.6.x recorded for a hooked component:
// the spec with spec.nodes.rollout, no spec.upgrades.
func v06AppliedHash(r *ReleaseReconciler, name string, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) string {
	hookConfig := config
	hookConfig.ComponentOverrides = nil
	return r.hashInputs(name, spec, config, nil, hookConfig)
}

// A cluster whose spec.nodes.rollout is set (paused once) keeps its
// components at the upgrade from v0.6.x: the hash v0.6.x recorded is read
// as the new one, nothing is applied again. Without a rollout the hash is
// the same anyway.
func TestAppliedHash_TheUpgradeFromV06AppliesNothingAgain(t *testing.T) {
	r := &ReleaseReconciler{Log: logr.Discard()}
	r.hookReg = hooks.NewRegistry(nil, logr.Discard())
	var config k4allv1alpha1.ClusterConfigSpec
	config.Networking.CNI.Type = ciliumCNI
	spec := k4allv1alpha1.ComponentSpec{Type: "helm", Version: "1.0.0"}

	hash, _, err := r.appliedHashWithInputs(context.Background(), ciliumCNI, spec, config, nil)
	if err != nil || hash != v06AppliedHash(r, ciliumCNI, spec, config) {
		t.Errorf("no rollout: hash %s, %v: want the v0.6 hash itself", hash, err)
	}

	config.Nodes = &k4allv1alpha1.NodesConfig{Rollout: &k4allv1alpha1.NodeRollout{Paused: false}}
	hash, older, err := r.appliedHashWithInputs(context.Background(), ciliumCNI, spec, config, nil)
	if v06 := v06AppliedHash(r, ciliumCNI, spec, config); err != nil || !slices.Contains(older, v06) || hash == v06 {
		t.Errorf("with a rollout: hash %s, older %q, want %s among them", hash, older, v06)
	}
	if _, older, _ := r.appliedHashWithInputs(context.Background(), "probe", spec, config, nil); len(older) != 0 {
		t.Errorf("a component without a hook has older hashes %q", older)
	}
}
