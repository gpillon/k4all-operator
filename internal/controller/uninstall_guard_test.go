package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// guardProbe is the hook of the "probe" component: an UninstallGuard that
// refuses with reason while it is set, and fails with err.
type guardProbe struct {
	hooks.BaseHook
	reason string
	err    error
}

func (g *guardProbe) UninstallBlocked(context.Context, string) (string, error) {
	return g.reason, g.err
}

const guardedConfigMap = `apiVersion: v1
kind: ConfigMap
metadata:
  name: guarded
  namespace: default
`

// A component whose hook refuses its uninstall stays installed when it goes
// away from the release, whichever way: Rook while a CephCluster holds data.
// Its status says why (with its feature off, which component of the feature
// refuses: see uninstall_group_test.go), and the uninstall happens at the
// first reconcile after the hook lets it.
func TestReconcile_UninstallWaitsForTheHookToAllowIt(t *testing.T) {
	for name, tc := range map[string]struct {
		goAway func(*k4allv1alpha1.ComponentSpec)
		want   string
	}{
		"its feature is off": {
			func(s *k4allv1alpha1.ComponentSpec) { s.FeatureGate = "rook" },
			"uninstall refused: probe: CephCluster rook-ceph/rook-ceph holds data",
		},
		"management is Removed": {
			func(s *k4allv1alpha1.ComponentSpec) { s.Management = k4allv1alpha1.ComponentManagementRemoved },
			"uninstall refused: CephCluster rook-ceph/rook-ceph holds data",
		},
	} {
		t.Run(name, func(t *testing.T) {
			spec := k4allv1alpha1.ComponentSpec{
				Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1", InlineManifests: []string{guardedConfigMap},
			}
			tc.goAway(&spec)
			c, r := installedOnEnvtest(t, spec, "v1")
			ctx := context.Background()
			cm := &corev1.ConfigMap{}
			cm.Name, cm.Namespace = "guarded", "default"
			if err := c.Create(ctx, cm); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Delete(context.Background(), cm) })
			guard := &guardProbe{reason: "CephCluster rook-ceph/rook-ceph holds data"}
			r.hookReg = hooks.NewRegistry(c, logr.Discard())
			r.hookReg.Register("probe", guard)

			reconcileProbe(t, r)

			if err := c.Get(ctx, client.ObjectKeyFromObject(cm), &corev1.ConfigMap{}); err != nil {
				t.Fatalf("the component's object: %v, want it kept", err)
			}
			st := probeStatus(t, c)
			if st.State != k4allv1alpha1.ComponentStateInstalled || st.InstalledVersion != "v1" ||
				st.Message != tc.want {
				t.Fatalf("status %s at %q (%s), want Installed at v1 with the refusal", st.State, st.InstalledVersion, st.Message)
			}
			rm := &k4allv1alpha1.ReleaseManifest{}
			if err := c.Get(ctx, types.NamespacedName{Name: "k4all"}, rm); err != nil {
				t.Fatal(err)
			}
			if meta.IsStatusConditionTrue(rm.Status.Conditions, "Ready") {
				t.Error("Ready is True with an uninstall refused")
			}

			guard.reason = ""
			reconcileProbe(t, r)

			if err := c.Get(ctx, client.ObjectKeyFromObject(cm), &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
				t.Fatalf("the component's object: get = %v, want it uninstalled", err)
			}
			if st := probeStatus(t, c); st.State == k4allv1alpha1.ComponentStateInstalled {
				t.Fatalf("status %s (%s) once the hook allows the uninstall", st.State, st.Message)
			}
		})
	}
}

// A guard that cannot tell (the API server did not answer) refuses: an
// uninstall cannot be undone.
func TestReconcile_UninstallIsRefusedWhenTheHookCannotTell(t *testing.T) {
	spec := k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1", InlineManifests: []string{guardedConfigMap},
		FeatureGate: "rook",
	}
	c, r := installedOnEnvtest(t, spec, "v1")
	r.hookReg = hooks.NewRegistry(c, logr.Discard())
	r.hookReg.Register("probe", &guardProbe{err: errors.New("list CephClusters: timeout")})

	reconcileProbe(t, r)

	st := probeStatus(t, c)
	if st.State != k4allv1alpha1.ComponentStateInstalled ||
		!strings.Contains(st.Message, "uninstall refused: probe: cannot tell whether probe may be uninstalled: list CephClusters: timeout") {
		t.Fatalf("status %s (%s), want Installed with the refusal", st.State, st.Message)
	}
	if !strings.Contains(st.Message, "set probe Unmanaged") {
		t.Errorf("the message names no way on: %s", st.Message)
	}
}

// A component that comes back to the release after a refused uninstall, with
// the inputs it was applied from, is not applied again. Its PostInstall runs
// once: what it writes may be gone since (MetalLB's pool,
// gpillon/k4all-operator#177). Also when the refusal came in the middle of its
// rollout. It does not run for a component that was queued or held for the
// CNI: Calico's would write an Installation next to an operator that is gone.
func TestReconcile_PostInstallRunsOnceAfterARefusedUninstall(t *testing.T) {
	for name, tc := range map[string]struct {
		message string
		midway  bool
		want    int
	}{
		"refused":                       {uninstallRefusedPrefix + "a pool exists", false, 1},
		"refused in a rollout":          {uninstallRefusedPrefix + "a pool exists", true, 1},
		"queued":                        {uninstallQueuedPrefix + "waiting for metallb", false, 0},
		"held for the CNI":              {cniHeldPrefix + "two CNIs", false, 0},
		"held for the CNI in a rollout": {cniHeldPrefix + "two CNIs", true, 0},
	} {
		t.Run(name, func(t *testing.T) {
			c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": webSpec("registry.example/web:v1")})
			probe := &postInstallProbe{}
			r.hookReg = hooks.NewRegistry(c, logr.Discard())
			r.hookReg.Register("probe", probe)
			reconcileRelease(t, r)
			if !tc.midway {
				rollOut(t, c, webKey)
				seenTwice(t, c, r)
			}
			rm := releaseOf(t, c)
			st := rm.Status.Components["probe"]
			if (st.Rollout != nil) != tc.midway {
				t.Fatalf("before the refusal: %s (%s), rollout %+v", st.State, st.Message, st.Rollout)
			}
			st = refusedUninstall(st, "")
			st.Message = tc.message
			rm.Status.Components["probe"] = st
			if err := c.Status().Update(context.Background(), rm); err != nil {
				t.Fatal(err)
			}
			probe.calls = 0

			reconcileRelease(t, r)
			if probe.calls != tc.want {
				t.Errorf("back in the release: PostInstall ran %d times, want %d", probe.calls, tc.want)
			}
			if tc.midway {
				rollOut(t, c, webKey)
			}
			seenTwice(t, c, r)
			reconcileRelease(t, r)
			if probe.calls != tc.want {
				t.Errorf("after more reconciles: PostInstall ran %d times, want %d", probe.calls, tc.want)
			}
			if st := componentOf(t, c, "probe"); st.State != k4allv1alpha1.ComponentStateInstalled || st.Message != engine.InstalledMessage {
				t.Errorf("status %s (%s), want Installed", st.State, st.Message)
			}
		})
	}
}

// A component whose uninstall was refused and that comes back to the release
// (its feature on again, management Managed) drops the refusal from its
// status: nothing is refused any more, and the refusal must not read as a
// reason to wait for the user (k4all-upgrade settles on it).
func TestReconcile_AComponentBackInTheReleaseDropsTheRefusal(t *testing.T) {
	spec := k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1", InlineManifests: []string{guardedConfigMap},
		Management: k4allv1alpha1.ComponentManagementRemoved,
	}
	c, r := installedOnEnvtest(t, spec, "v1")
	ctx := context.Background()
	cm := &corev1.ConfigMap{}
	cm.Name, cm.Namespace = "guarded", "default"
	if err := c.Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), cm) })
	r.hookReg = hooks.NewRegistry(c, logr.Discard())
	r.hookReg.Register("probe", &guardProbe{reason: "CephCluster rook-ceph/rook-ceph holds data"})

	reconcileProbe(t, r)
	if st := probeStatus(t, c); !strings.HasPrefix(st.Message, "uninstall refused: ") {
		t.Fatalf("status %s (%s), want the refusal", st.State, st.Message)
	}

	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := c.Get(ctx, types.NamespacedName{Name: "k4all"}, rm); err != nil {
		t.Fatal(err)
	}
	back := rm.Spec.Components["probe"]
	back.Management = k4allv1alpha1.ComponentManagementManaged
	rm.Spec.Components["probe"] = back
	if err := c.Update(ctx, rm); err != nil {
		t.Fatal(err)
	}
	reconcileProbe(t, r)

	st := probeStatus(t, c)
	if st.State != k4allv1alpha1.ComponentStateInstalled || strings.HasPrefix(st.Message, "uninstall refused: ") {
		t.Fatalf("status %s (%s), want Installed without the refusal", st.State, st.Message)
	}
}
