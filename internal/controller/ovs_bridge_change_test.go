package controller

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

// bridgeLab is a cluster on the envtest API server whose release has one
// component, "probe", with a hook that keeps the spec it is given: what
// Cilium's values (its devices) are made from.
type bridgeLab struct {
	t     *testing.T
	c     client.Client
	r     *ReleaseReconciler
	probe *cniProbe
}

func newBridgeLab(t *testing.T, ovsBridge bool) *bridgeLab {
	t.Helper()
	lab := &bridgeLab{t: t, c: envtestClient(t)}
	ctx := context.Background()
	cc := &k4allv1alpha1.ClusterConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "k4all-cluster-config"},
		Spec: k4allv1alpha1.ClusterConfigSpec{
			Networking: k4allv1alpha1.NetworkingConfig{CNI: k4allv1alpha1.CNIConfig{Type: calicoCNI}},
			Features:   k4allv1alpha1.FeaturesConfig{OVSBridge: k4allv1alpha1.OVSBridgeConfig{Enabled: ovsBridge}},
		},
	}
	rm := &k4allv1alpha1.ReleaseManifest{
		ObjectMeta: metav1.ObjectMeta{Name: "k4all"},
		Spec: k4allv1alpha1.ReleaseManifestSpec{Components: map[string]k4allv1alpha1.ComponentSpec{
			"probe": gatedComponent("probe", ""),
		}},
	}
	for _, obj := range []client.Object{cc, rm} {
		if err := lab.c.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = lab.c.Delete(ctx, cc)
		_ = lab.c.Delete(ctx, rm)
		_ = lab.c.Delete(ctx, componentObject("probe"))
	})
	lab.restart()
	return lab
}

// restart gives the lab a new operator, which remembers nothing.
func (l *bridgeLab) restart() {
	l.r = &ReleaseReconciler{Client: l.c, Scheme: l.c.Scheme(), RestConfig: envtestConfig(l.t), Log: logr.Discard()}
	l.r.hookReg = hooks.NewRegistry(l.c, logr.Discard())
	l.probe = &cniProbe{}
	l.r.hookReg.Register("probe", l.probe)
}

func (l *bridgeLab) reconcile() {
	l.t.Helper()
	if _, err := l.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "k4all"}}); err != nil {
		l.t.Fatalf("Reconcile: %v", err)
	}
}

func (l *bridgeLab) config() *k4allv1alpha1.ClusterConfig {
	l.t.Helper()
	cc := &k4allv1alpha1.ClusterConfig{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: "k4all-cluster-config"}, cc); err != nil {
		l.t.Fatal(err)
	}
	return cc
}

// set edits spec.features.ovsBridge.enabled, as an admin would.
func (l *bridgeLab) set(enabled bool) {
	l.t.Helper()
	cc := l.config()
	cc.Spec.Features.OVSBridge.Enabled = enabled
	if err := l.c.Update(context.Background(), cc); err != nil {
		l.t.Fatal(err)
	}
}

// reapply makes the probe component be applied again, so its hook is given
// the spec once more.
func (l *bridgeLab) reapply(version string) {
	l.t.Helper()
	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: "k4all"}, rm); err != nil {
		l.t.Fatal(err)
	}
	probe := rm.Spec.Components["probe"]
	probe.Version = version
	rm.Spec.Components["probe"] = probe
	if err := l.c.Update(context.Background(), rm); err != nil {
		l.t.Fatal(err)
	}
}

// refusal is the message of the ClusterConfig's MainBridge condition,
// which must be False with reason Refused; "" without the condition.
func (l *bridgeLab) refusal() string {
	l.t.Helper()
	cond := meta.FindStatusCondition(l.config().Status.Conditions, k4allv1alpha1.ConditionMainBridge)
	if cond == nil {
		return ""
	}
	if cond.Status != metav1.ConditionFalse || cond.Reason != k4allv1alpha1.ReasonRefused {
		l.t.Errorf("MainBridge is %s/%s, want False/Refused", cond.Status, cond.Reason)
	}
	return cond.Message
}

// The first time the operator sees the ClusterConfig it notes what the
// cluster is installed with, and that is no change.
func TestOVSBridge_TheInstallIsNoted(t *testing.T) {
	for _, installed := range []bool{true, false} {
		lab := newBridgeLab(t, installed)

		lab.reconcile()

		want := strconv.FormatBool(installed)
		if got := lab.config().Annotations[k4allv1alpha1.OVSBridgeInstalledAnnotation]; got != want {
			t.Errorf("installed with ovsBridge %t: the note is %q, want %q", installed, got, want)
		}
		if msg := lab.refusal(); msg != "" {
			t.Errorf("installed with ovsBridge %t: refused as a change: %s", installed, msg)
		}
		if got := lab.probe.config.Features.OVSBridge.Enabled; got != installed {
			t.Errorf("installed with ovsBridge %t: the hooks got %t", installed, got)
		}
		// The next test of the loop makes its own ClusterConfig.
		_ = lab.c.Delete(context.Background(), lab.config())
		_ = lab.c.Delete(context.Background(), &k4allv1alpha1.ReleaseManifest{ObjectMeta: metav1.ObjectMeta{Name: "k4all"}})
	}
}

// The field edited on a running cluster, in either direction: refused. The
// note stays, the hooks (Cilium's devices) keep the bridge of the install,
// and the message names the Network page and the value to put back; also
// for an operator that starts in that state.
func TestOVSBridge_AChangeOnARunningClusterIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name      string
		installed bool
		says      []string
	}{
		{"on to off", true, []string{"only says what the install started with", "on the Network page", "Set the field back to true."}},
		{"off to on", false, []string{"only says what the install started with", "on the Network page", "Set the field back to false."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lab := newBridgeLab(t, tc.installed)
			lab.reconcile()
			lab.set(!tc.installed)

			check := func(when, version string) {
				t.Helper()
				lab.reapply(version)
				lab.reconcile()
				msg := lab.refusal()
				for _, want := range tc.says {
					if !strings.Contains(msg, want) {
						t.Errorf("%s: the MainBridge condition does not say %q: %q", when, want, msg)
					}
				}
				if lab.probe.installs != 1 {
					t.Fatalf("%s: the probe was applied %d times, want once", when, lab.probe.installs)
				}
				if got := lab.probe.config.Features.OVSBridge.Enabled; got != tc.installed {
					t.Errorf("%s: the hooks got ovsBridge %t, want %t as the cluster was installed", when, got, tc.installed)
				}
				cc := lab.config()
				if got, want := cc.Annotations[k4allv1alpha1.OVSBridgeInstalledAnnotation], strconv.FormatBool(tc.installed); got != want {
					t.Errorf("%s: the note is %q, want %q", when, got, want)
				}
				if cc.Spec.Features.OVSBridge.Enabled == tc.installed {
					t.Errorf("%s: the operator wrote the field back", when)
				}
			}
			lab.probe.installs = 0
			check("first reconcile", "v2")
			lab.restart()
			check("after a restart", "v3")

			lab.set(tc.installed)
			lab.reconcile()
			if msg := lab.refusal(); msg != "" {
				t.Errorf("the field is back, the condition stays: %s", msg)
			}
		})
	}
}

// The note is written also while the reconcile is paused for a node
// upgrade: an operator that starts during a hop must note the install before
// anybody edits the field, or the edit would be taken for the install.
func TestOVSBridge_TheNoteIsWrittenWhileANodeUpgrades(t *testing.T) {
	lab := newBridgeLab(t, true)
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "bridge-note-node",
		Annotations: map[string]string{UpgradeInProgressAnnotation: "v2.7.8->v2.8.0"}}}
	createAll(t, lab.c, node)

	lab.reconcile()

	if lab.probe.installs != 0 {
		t.Fatal("the reconcile applied a component while a node upgrades: the test does not test the pause")
	}
	if got := lab.config().Annotations[k4allv1alpha1.OVSBridgeInstalledAnnotation]; got != strconv.FormatBool(true) {
		t.Errorf("the note is %q while a node upgrades, want true", got)
	}

	// The field is edited during the hop: once it is over the edit is
	// refused, against the note.
	lab.set(false)
	lab.reconcile()
	if err := lab.c.Delete(context.Background(), node); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	if msg := lab.refusal(); !strings.Contains(msg, "Set the field back to true.") {
		t.Errorf("the edit made during the hop is not refused after it: %q", msg)
	}
	if !lab.probe.config.Features.OVSBridge.Enabled {
		t.Error("the hooks got ovsBridge off after the hop")
	}
}

// A cluster whose field was turned off under an operator that removed
// nothing still has k4all's policies for the bridge: it is noted as
// installed with the bridge, and the field as it is now is refused.
func TestOVSBridge_PoliciesOfAnOlderOperatorSayTheBridgeIsThere(t *testing.T) {
	serveCRDs(t, "nmstate.yaml")
	lab := newBridgeLab(t, false)
	nncp := k4allNNCP()
	createAll(t, lab.c, nncp)

	lab.reconcile()

	if got := lab.config().Annotations[k4allv1alpha1.OVSBridgeInstalledAnnotation]; got != strconv.FormatBool(true) {
		t.Errorf("the note is %q, want true: a node has k4all's policy for the bridge", got)
	}
	if msg := lab.refusal(); !strings.Contains(msg, "Set the field back to true.") {
		t.Errorf("the field off is not refused: %q", msg)
	}
	if !lab.probe.config.Features.OVSBridge.Enabled {
		t.Error("the hooks got ovsBridge off: Cilium's devices would lose ovs-bridge while the nodes' addresses are on it")
	}
}

// mainBridgeNode is a fake cluster with nmstate's kinds and one node, ovsNode,
// whose default route goes through a NIC the bridge can take; cc is its
// ClusterConfig.
func mainBridgeNode(t *testing.T, cc *k4allv1alpha1.ClusterConfig, objs ...client.Object) client.Client {
	t.Helper()
	s := gateScheme(t)
	for _, gvk := range []schema.GroupVersionKind{nncpGVK, nnsGVK} {
		s.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		s.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	state := currentState([]interface{}{ethernet("eno1", dhcp4, off)},
		[]interface{}{defaultRoute("eno1", "198.51.100.1")}, nil, nil)
	cc.Name = "k4all-cluster-config"
	objs = append(objs, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: ovsNode}}, cc, nodeNetworkState(state))
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&k4allv1alpha1.NodeConfig{}).Build()
}

// clusterConfigNoted is a ClusterConfig with the field as it is now and the
// note of the install ("" for none).
func clusterConfigNoted(field bool, note string) *k4allv1alpha1.ClusterConfig {
	cc := &k4allv1alpha1.ClusterConfig{
		Spec: k4allv1alpha1.ClusterConfigSpec{
			Features: k4allv1alpha1.FeaturesConfig{OVSBridge: k4allv1alpha1.OVSBridgeConfig{Enabled: field}},
		},
	}
	if note != "" {
		cc.Annotations = map[string]string{k4allv1alpha1.OVSBridgeInstalledAnnotation: note}
	}
	return cc
}

// Off to on, on a node: no policy is written, the node's address stays on
// its NIC. Before, every node got its policy at once.
func TestOVSBridge_TurnedOnWritesNoPolicy(t *testing.T) {
	c := mainBridgeNode(t, clusterConfigNoted(true, strconv.FormatBool(false)))

	res, st, nncp := reconcileOVSNode(t, c)

	if nncp != nil {
		t.Fatalf("a policy was written for a bridge the cluster was not installed with: %v", nncp.Object["spec"])
	}
	if st.State != networkInterfaceReady || st.Phase != "" {
		t.Errorf("the NodeConfig says %s/%s (%s), want Ready with no phase", st.State, st.Phase, st.Message)
	}
	if res.RequeueAfter != 0 {
		t.Errorf("the reconcile comes back after %s for a bridge it does not make", res.RequeueAfter)
	}
}

// On to off, on a node: the policy the node has stays. A node that joins
// gets no policy here any more, with the field off or on: its bridge is the
// NetworkBridge's to make (TestDecideSeed,
// TestMainBridge_FieldOffSeedsTheNodesThatHaveIt).
func TestOVSBridge_TurnedOffLeavesTheNodesAsTheyAre(t *testing.T) {
	t.Run("the policy of a node stays", func(t *testing.T) {
		c := mainBridgeNode(t, clusterConfigNoted(false, strconv.FormatBool(true)), k4allNNCP([3]string{"Available", "True", "SuccessfullyConfigured"}))
		_, _, nncp := reconcileOVSNode(t, c)
		if nncp == nil {
			t.Fatal("the node's policy was deleted")
		}
	})
	t.Run("a node that joins gets no policy from the NodeConfig reconcile", func(t *testing.T) {
		c := mainBridgeNode(t, clusterConfigNoted(false, strconv.FormatBool(true)))
		res, st, nncp := reconcileOVSNode(t, c)
		if nncp != nil {
			t.Fatalf("a policy was written for a node while the field is off: %v", nncp.Object["spec"])
		}
		if st.State != networkInterfaceReady || st.Phase != "" {
			t.Errorf("the NodeConfig says %s/%s (%s), want Ready with no phase", st.State, st.Phase, st.Message)
		}
		if res.RequeueAfter != 0 {
			t.Errorf("the reconcile comes back after %s for a bridge it does not make", res.RequeueAfter)
		}
	})
	t.Run("nor once the field is back on", func(t *testing.T) {
		c := mainBridgeNode(t, clusterConfigNoted(true, strconv.FormatBool(true)))
		_, _, nncp := reconcileOVSNode(t, c)
		if nncp != nil {
			t.Fatalf("the NodeConfig reconcile wrote a policy for the main bridge: %v", nncp.Object["spec"])
		}
	})
}

// Without the note yet (a first install, a cluster that comes from an older
// operator), the cluster counts as installed with what the note will say.
func TestOVSBridgeInstalled_WithoutTheNote(t *testing.T) {
	other := k4allNNCP()
	other.SetName(nncpName("another-node"))
	for _, tc := range []struct {
		name  string
		field bool
		objs  []client.Object
		want  bool
	}{
		{"the field on", true, nil, true},
		{"the field off", false, nil, false},
		{"the field off, a policy of k4all on another node", false, []client.Object{other}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := clusterConfigNoted(tc.field, "")
			c := mainBridgeNode(t, cc, tc.objs...)
			got, err := ovsBridgeInstalled(context.Background(), c, cc)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("ovsBridgeInstalled = %t, want %t", got, tc.want)
			}
		})
	}
}

// Once the network reconciler decided about the NetworkBridge of the main
// interface, what it decided is the reference of the refusal, whatever the
// note of the install and the policies say: the bridge is a NetworkBridge
// from then on, and the admin who removes it on the Network page changes no
// field and is refused nothing.
func TestOVSBridgeInstalled_TheSeedIsTheReference(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mark, note string
		field      bool
		want       bool
		refused    bool
	}{
		{name: "seeded with the bridge, the field on", mark: "true", note: "true", field: true, want: true},
		{name: "seeded with the bridge, the field turned off: refused", mark: "true", note: "true", field: false, want: true, refused: true},
		{name: "seeded with the bridge on a cluster noted without", mark: "true", note: "false", field: true, want: true},
		{name: "seeded with none, the note says installed: the field off is as the cluster is", mark: "false", note: "true", want: false},
		{name: "seeded with none, the field turned on: refused", mark: "false", note: "false", field: true, want: false, refused: true},
		{name: "a mark that is no value is no mark: the note", mark: "yes", note: "true", field: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := clusterConfigNoted(tc.field, tc.note)
			cc.Annotations[k4allv1alpha1.MainBridgeSeededAnnotation] = tc.mark
			c := mainBridgeNode(t, cc)
			got, err := ovsBridgeInstalled(context.Background(), c, cc)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("ovsBridgeInstalled = %t, want %t", got, tc.want)
			}
			if d := decideOVSBridge(tc.field, got); (d.refused != "") != tc.refused {
				t.Errorf("refused: %q, want refused %t", d.refused, tc.refused)
			}
		})
	}
}

// The decision, case by case: no change is refused, every change is, with
// the value to put back.
func TestDecideOVSBridge(t *testing.T) {
	for _, tc := range []struct {
		wanted, installed bool
		back              string
	}{
		{true, true, ""},
		{false, false, ""},
		{false, true, "Set the field back to true."},
		{true, false, "Set the field back to false."},
	} {
		d := decideOVSBridge(tc.wanted, tc.installed)
		if d.installed != tc.installed {
			t.Errorf("wanted %t, installed %t: the operator works with %t", tc.wanted, tc.installed, d.installed)
		}
		if (d.refused != "") != (tc.back != "") || !strings.Contains(d.refused, tc.back) {
			t.Errorf("wanted %t, installed %t: refused %q, want it to say %q", tc.wanted, tc.installed, d.refused, tc.back)
		}
		if _, has := d.condition(1); has != (tc.back != "") {
			t.Errorf("wanted %t, installed %t: the condition is there: %t", tc.wanted, tc.installed, has)
		}
	}
}

// status.features.ovsBridgeReady of the ClusterConfig is the NetworkBridge of
// the main interface being Ready, whatever features.ovsBridge says: the
// bridge is that object's. (It was declared, and never written.)
func TestOVSBridge_ReadyIsTheNetworkBridgeBeingReady(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		field bool
		phase string // "" for no NetworkBridge
		want  bool
	}{
		{"the bridge is Ready", true, k4allv1alpha1.NetworkPhaseReady, true},
		{"the bridge is Ready, the cluster was installed without it", false, k4allv1alpha1.NetworkPhaseReady, true},
		{"the bridge is being applied", true, k4allv1alpha1.NetworkPhaseApplying, false},
		{"the bridge failed", true, k4allv1alpha1.NetworkPhaseFailed, false},
		{"no NetworkBridge: the admin removed it", true, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lab := newBridgeLab(t, tc.field)
			if tc.phase != "" {
				b := &k4allv1alpha1.NetworkBridge{ObjectMeta: metav1.ObjectMeta{Name: k4allv1alpha1.MainBridgeName},
					Spec: k4allv1alpha1.NetworkBridgeSpec{Uplink: &k4allv1alpha1.BridgeUplink{DefaultRoute: true}}}
				if err := lab.c.Create(ctx, b); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = lab.c.Delete(ctx, b) })
				b.Status.Phase = tc.phase
				if err := lab.c.Status().Update(ctx, b); err != nil {
					t.Fatal(err)
				}
			}

			lab.reconcile()

			if got := lab.config().Status.Features.OVSBridgeReady; got != tc.want {
				t.Errorf("status.features.ovsBridgeReady = %t, want %t", got, tc.want)
			}
		})
	}
}

// After the seed the bridge is a NetworkBridge: the admin who removes it on
// the Network page edits no field, and nothing is refused, though no node
// has a bridge and no policy names one. The field itself still only says
// what the install started with: an edit of it is refused, against what the
// seed decided.
func TestOVSBridge_AfterTheSeedRemovingTheBridgeIsNoChange(t *testing.T) {
	lab := newBridgeLab(t, true)
	lab.reconcile()
	cc := lab.config()
	cc.Annotations[k4allv1alpha1.MainBridgeSeededAnnotation] = strconv.FormatBool(true)
	if err := lab.c.Update(context.Background(), cc); err != nil {
		t.Fatal(err)
	}

	// No NetworkBridge ovs-bridge exists: removed.
	lab.reapply("v2")
	lab.reconcile()
	if msg := lab.refusal(); msg != "" {
		t.Errorf("a removed bridge is refused as a change of the field: %s", msg)
	}
	if lab.config().Status.Features.OVSBridgeReady {
		t.Error("status.features.ovsBridgeReady is true without the NetworkBridge")
	}

	lab.set(false)
	lab.reapply("v3")
	lab.reconcile()
	if msg := lab.refusal(); !strings.Contains(msg, "Set the field back to true.") {
		t.Errorf("the field turned off after the seed is not refused: %q", msg)
	}
}
