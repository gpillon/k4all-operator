package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// The cephcsi build of the Ceph CSI drivers (gpillon/k4all#121), as the
// reconciler runs it.

// inputsProbe is the hook of the "probe" component: its values follow the
// cluster (ClusterInputs), and its PreInstall can wait.
type inputsProbe struct {
	hooks.BaseHook
	inputs     string
	wait       string
	preInstall int
}

func (p *inputsProbe) ClusterInputs(context.Context, k4allv1alpha1.ComponentSpec, k4allv1alpha1.ClusterConfigSpec) (string, error) {
	return p.inputs, nil
}

func (p *inputsProbe) PreInstall(_ context.Context, _ string, _ k4allv1alpha1.ComponentSpec,
	_ k4allv1alpha1.ClusterConfigSpec, values map[string]interface{}) (map[string]interface{}, error) {
	p.preInstall++
	if p.wait != "" {
		return nil, hooks.Waiting{Reason: p.wait}
	}
	return values, nil
}

func inputsProbeOnEnvtest(t *testing.T, probe *inputsProbe) (client.Client, *ReleaseReconciler) {
	t.Helper()
	spec := k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1", InlineManifests: []string{probeConfigMap},
	}
	c, r := onEnvtest(t, spec, k4allv1alpha1.ComponentStatus{State: k4allv1alpha1.ComponentStatePending})
	r.hookReg = hooks.NewRegistry(c, logr.Discard())
	r.hookReg.Register("probe", probe)
	return c, r
}

// A hook whose values follow the cluster: the component is applied again
// when what it reads there changes, and only then.
func TestReconcile_ClusterInputsApplyTheComponentAgain(t *testing.T) {
	probe := &inputsProbe{inputs: "cephcsi=k4all-cephcsi-v3.18.2"}
	c, r := inputsProbeOnEnvtest(t, probe)

	reconcileProbe(t, r)
	first := probeStatus(t, c)
	if first.State != k4allv1alpha1.ComponentStateInstalled || probe.preInstall != 1 {
		t.Fatalf("probe %s (%s), %d PreInstall; want Installed after one", first.State, first.Message, probe.preInstall)
	}
	reconcileProbe(t, r)
	if probe.preInstall != 1 {
		t.Fatalf("%d PreInstall with the same inputs, want no new apply", probe.preInstall)
	}

	probe.inputs = "cephcsi=k4all-cephcsi-v3.18.2-rocky9"
	reconcileProbe(t, r)
	if probe.preInstall != 2 {
		t.Fatalf("%d PreInstall after the inputs changed, want the component applied again", probe.preInstall)
	}
	if got := probeStatus(t, c).AppliedHash; got == first.AppliedHash {
		t.Errorf("appliedHash %s unchanged by the inputs", got)
	}
}

// The hook's values wait on the cluster (no driver yet, a node not
// reported): nothing is applied, the component is Pending with the reason,
// and the reconcile comes back soon. Once it no longer waits, it is applied.
func TestReconcile_ValuesThatWaitLeaveTheComponentPending(t *testing.T) {
	probe := &inputsProbe{wait: "the Ceph CSI drivers wait for node a to report its x86-64 level"}
	c, r := inputsProbeOnEnvtest(t, probe)

	res := reconcileProbe(t, r)
	st := probeStatus(t, c)
	if st.State != k4allv1alpha1.ComponentStatePending || st.Message != "waiting: "+probe.wait {
		t.Fatalf("probe %s (%q), want Pending, waiting", st.State, st.Message)
	}
	if res.RequeueAfter != upgradeStepInterval {
		t.Errorf("RequeueAfter %v, want %v", res.RequeueAfter, upgradeStepInterval)
	}

	probe.wait = ""
	reconcileProbe(t, r)
	if st := probeStatus(t, c); st.State != k4allv1alpha1.ComponentStateInstalled {
		t.Fatalf("probe %s (%s) once the values no longer wait, want Installed", st.State, st.Message)
	}
}

// failingInputs is a hook whose inputs cannot be read.
type failingInputs struct{ hooks.BaseHook }

func (failingInputs) ClusterInputs(context.Context, k4allv1alpha1.ComponentSpec, k4allv1alpha1.ClusterConfigSpec) (string, error) {
	return "", errors.New("nodes unreadable")
}

// Inputs that cannot be read: nothing is applied, the status stays, and the
// reconcile comes back soon.
func TestReconcile_UnreadableInputsApplyNothing(t *testing.T) {
	cl := newCluster(t,
		map[string]k4allv1alpha1.ComponentSpec{"probe": {Type: "unsupported", Version: "1"}},
		map[string]k4allv1alpha1.ComponentStatus{"probe": {
			State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: "1", Message: engine.InstalledMessage,
		}},
	)
	cl.r.hookReg = hooks.NewRegistry(cl.c, logr.Discard())
	cl.r.hookReg.Register("probe", failingInputs{})

	if res := cl.reconcile(); res.RequeueAfter != upgradeStepInterval {
		t.Errorf("RequeueAfter %v, want %v", res.RequeueAfter, upgradeStepInterval)
	}
	if st := cl.manifest().Status.Components["probe"]; st.State != k4allv1alpha1.ComponentStateInstalled ||
		st.Message != engine.InstalledMessage {
		t.Errorf("probe %s (%q), want it as it was", st.State, st.Message)
	}
}

// RookCSIImage is on the ClusterConfig while Rook is on and the release has
// ceph-csi-drivers, with the hook's choice; not otherwise.
func TestRookCSIImageCondition(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
		Name:        "kube-worker-x7k2p",
		Labels:      map[string]string{corev1.LabelArchStable: "amd64"},
		Annotations: map[string]string{k4allv1alpha1.NodeX86LevelAnnotation: "v2"},
	}}
	c := fake.NewClientBuilder().WithScheme(gateScheme(t)).WithObjects(node).Build()
	r := &ReleaseReconciler{Client: c, Log: logr.Discard(), hookReg: hooks.NewRegistry(c, logr.Discard())}
	rm := &k4allv1alpha1.ReleaseManifest{Spec: k4allv1alpha1.ReleaseManifestSpec{Components: map[string]k4allv1alpha1.ComponentSpec{
		"ceph-csi-drivers": {Type: k4allv1alpha1.ComponentTypeHelm, Namespace: "rook-ceph", Image: "quay.io/cephcsi/cephcsi:v3.18.2"},
	}}}

	config := rookOn("")
	cond, set := r.rookCSIImageCondition(context.Background(), &config, rm)
	if !set || cond.Type != k4allv1alpha1.ConditionRookCSIImage || cond.Status != metav1.ConditionTrue ||
		cond.Reason != k4allv1alpha1.ReasonCephCSIOlderCPUNode || cond.ObservedGeneration != 4 ||
		cond.Message != "cephcsi v3.18.2-rocky9, the build for CPUs below x86-64-v3: node kube-worker-x7k2p reports x86-64-v2" {
		t.Errorf("RookCSIImage %+v (set %t)", cond, set)
	}

	config.Spec.Features.Rook.CSI = &k4allv1alpha1.RookCSI{ImageVariant: k4allv1alpha1.RookCSIImageStandard}
	if cond, _ := r.rookCSIImageCondition(context.Background(), &config, rm); cond.Status != metav1.ConditionFalse ||
		cond.Reason != k4allv1alpha1.ReasonCephCSIOverride {
		t.Errorf("Standard forced on a v2 node: %s (%s), want False (Override): %s", cond.Status, cond.Reason, cond.Message)
	}

	off := rookOn("")
	off.Spec.Features.Rook.Enabled = false
	if _, set := r.rookCSIImageCondition(context.Background(), &off, rm); set {
		t.Error("RookCSIImage set with Rook off")
	}
	if _, set := r.rookCSIImageCondition(context.Background(), &config, &k4allv1alpha1.ReleaseManifest{}); set {
		t.Error("RookCSIImage set for a release without ceph-csi-drivers")
	}
}

// The reconcile follows the Node events the image rule reads: a node added
// or removed, its x86-64 level, its architecture, its Ready condition
// turning. Not a heartbeat of its status.
func TestCephCSINodeChange(t *testing.T) {
	ready := func(status corev1.ConditionStatus, at time.Time) *corev1.Node {
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "n", Labels: map[string]string{corev1.LabelArchStable: "amd64"}},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{
				Type: corev1.NodeReady, Status: status, LastTransitionTime: metav1.NewTime(at),
				LastHeartbeatTime: metav1.NewTime(at),
			}}},
		}
	}
	at := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	base := ready(corev1.ConditionTrue, at)
	change := func(mutate func(*corev1.Node)) *corev1.Node {
		n := base.DeepCopy()
		mutate(n)
		return n
	}
	for name, tc := range map[string]struct {
		after *corev1.Node
		want  bool
	}{
		"level written": {change(func(n *corev1.Node) {
			n.Annotations = map[string]string{k4allv1alpha1.NodeX86LevelAnnotation: "v2"}
		}), true},
		"architecture":    {change(func(n *corev1.Node) { n.Labels[corev1.LabelArchStable] = "arm64" }), true},
		"a control plane": {change(func(n *corev1.Node) { n.Labels[hooks.ControlPlaneLabel] = "" }), true},
		"not ready":       {change(func(n *corev1.Node) { n.Status.Conditions[0].Status = corev1.ConditionFalse }), true},
		"ready again":     {change(func(n *corev1.Node) { n.Status.Conditions[0].LastTransitionTime = metav1.NewTime(at.Add(time.Hour)) }), true},
		"a heartbeat":     {change(func(n *corev1.Node) { n.Status.Conditions[0].LastHeartbeatTime = metav1.NewTime(at.Add(time.Minute)) }), false},
		"another annotation": {change(func(n *corev1.Node) {
			n.Annotations = map[string]string{"k4all.magesgate.com/release": "v2.7.2"}
		}), false},
	} {
		if got := cephCSINodeChange.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: tc.after}); got != tc.want {
			t.Errorf("%s: %t, want %t", name, got, tc.want)
		}
	}
	if !cephCSINodeChange.Create(event.CreateEvent{Object: base}) || !cephCSINodeChange.Delete(event.DeleteEvent{Object: base}) {
		t.Error("a node added or removed does not reconcile")
	}
	if strings.Contains(readyTurn(&corev1.Node{}), "True") {
		t.Error("a node without Ready condition reads as Ready")
	}
}
