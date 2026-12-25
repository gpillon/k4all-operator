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
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// A component's lastTransitionTime is the time it came to its state. A
// reconcile that finds the component as it was keeps that time and writes
// nothing: a write of the ReleaseManifest's status starts the next reconcile
// at once, and with it the next try of every Failed component, whatever its
// backoff says.

// notAManifest is an inline manifest that cannot be read: the apply fails at
// once, with the same error at every try.
const notAManifest = "kind: [not a manifest"

// valuesProbe is the hook of the "probe" component: its PreInstall fails
// with err.
type valuesProbe struct {
	hooks.BaseHook
	err error
}

func (p *valuesProbe) PreInstall(
	_ context.Context, _ string, _ k4allv1alpha1.ComponentSpec, _ k4allv1alpha1.ClusterConfigSpec, values map[string]interface{},
) (map[string]interface{}, error) {
	return values, p.err
}

// stepProbe is the hook of the "probe" component: an UpgradeGuard that
// refuses the step with reason, or with err.
type stepProbe struct {
	hooks.BaseHook
	reason string
	err    error
}

func (p *stepProbe) UpgradeBlocked(
	context.Context, k4allv1alpha1.ComponentSpec, string, k4allv1alpha1.ClusterConfigSpec,
) (string, error) {
	return p.reason, p.err
}

// brokenRemover is the hook of the "probe" component: it removes the
// component itself, and fails.
type brokenRemover struct{ hooks.BaseHook }

func (brokenRemover) Remove(context.Context, k4allv1alpha1.ComponentSpec, k4allv1alpha1.ClusterConfigSpec) error {
	return errors.New("its CRD still has objects")
}

// probeWith is the "probe" component on envtest with spec and status, and
// hook as its hook when it is not nil.
func probeWith(
	t *testing.T, spec k4allv1alpha1.ComponentSpec, status k4allv1alpha1.ComponentStatus, hook hooks.Hook,
) (client.Client, *ReleaseReconciler) {
	t.Helper()
	c, r := onEnvtest(t, spec, status)
	t.Cleanup(func() {
		_ = c.Delete(context.Background(), &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "upgrade-path-probe", Namespace: metav1.NamespaceDefault}})
	})
	if hook != nil {
		r.hookReg = hooks.NewRegistry(c, logr.Discard())
		r.hookReg.Register("probe", hook)
	}
	return c, r
}

// manifestProbe is a manifest component at version, changed by with.
func manifestProbe(version string, with ...func(*k4allv1alpha1.ComponentSpec)) k4allv1alpha1.ComponentSpec {
	spec := k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeManifest, Version: version, InlineManifests: []string{probeConfigMap},
	}
	for _, change := range with {
		change(&spec)
	}
	return spec
}

func removedByPolicy(spec *k4allv1alpha1.ComponentSpec) {
	spec.Management = k4allv1alpha1.ComponentManagementRemoved
}

func featureOff(spec *k4allv1alpha1.ComponentSpec) { spec.FeatureGate = gateOff }

func installedAt(version string) k4allv1alpha1.ComponentStatus {
	return k4allv1alpha1.ComponentStatus{
		State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: version, LastTransitionTime: metav1.Now(),
	}
}

// writtenAgo gives every component of the release a lastTransitionTime ago
// in the past, as if the reconcile that brought it to its state had run
// then. It returns the ReleaseManifest as it is stored after that.
func writtenAgo(t *testing.T, c client.Client, ago time.Duration) *k4allv1alpha1.ReleaseManifest {
	t.Helper()
	ctx := context.Background()
	key := types.NamespacedName{Name: "k4all"}
	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := c.Get(ctx, key, rm); err != nil {
		t.Fatal(err)
	}
	then := metav1.NewTime(time.Now().Add(-ago))
	for name, st := range rm.Status.Components {
		st.LastTransitionTime = then
		rm.Status.Components[name] = st
	}
	if err := c.Status().Update(ctx, rm); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, key, rm); err != nil {
		t.Fatal(err)
	}
	return rm
}

// keepsItsTime reconciles three times and fails the test unless every
// component is still as before says, with the time it has there, and the
// ReleaseManifest was not written.
func keepsItsTime(t *testing.T, c client.Client, reconcile func(), before *k4allv1alpha1.ReleaseManifest) {
	t.Helper()
	for n := 1; n <= 3; n++ {
		reconcile()
		rm := &k4allv1alpha1.ReleaseManifest{}
		if err := c.Get(context.Background(), types.NamespacedName{Name: "k4all"}, rm); err != nil {
			t.Fatal(err)
		}
		for name, was := range before.Status.Components {
			st := rm.Status.Components[name]
			if st.State != was.State || st.Message != was.Message {
				t.Fatalf("reconcile %d: %s is %s (%s), want it to stay %s (%s)", n, name, st.State, st.Message, was.State, was.Message)
			}
			if !st.LastTransitionTime.Equal(&was.LastTransitionTime) {
				t.Errorf("reconcile %d: %s is %s since %s, want since %s: nothing changed", n, name, st.State,
					st.LastTransitionTime.UTC().Format(time.RFC3339), was.LastTransitionTime.UTC().Format(time.RFC3339))
			}
		}
		if rm.ResourceVersion != before.ResourceVersion {
			t.Fatalf("reconcile %d wrote the ReleaseManifest (resourceVersion %s, was %s) with nothing changed: "+
				"the write starts the next reconcile at once", n, rm.ResourceVersion, before.ResourceVersion)
		}
	}
}

func TestReconcile_ALastingStateKeepsItsTimeAndWritesNothing(t *testing.T) {
	hour := time.Hour
	for name, tc := range map[string]struct {
		cluster func(t *testing.T) (client.Client, *ReleaseReconciler)
		state   k4allv1alpha1.ComponentState
		message string // how the component's message starts
		ago     time.Duration
	}{
		// kubevirt-manager in k4all's own release: on every cluster.
		"Removed": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			return probeWith(t, manifestProbe("v1", removedByPolicy), k4allv1alpha1.ComponentStatus{
				State: k4allv1alpha1.ComponentStateRemoved, Message: "removed by management policy",
				LastTransitionTime: metav1.Now(),
			}, nil)
		}, k4allv1alpha1.ComponentStateRemoved, "removed by management policy", hour},
		"Removed, first seen by this operator": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			return probeWith(t, manifestProbe("v1", removedByPolicy), k4allv1alpha1.ComponentStatus{}, nil)
		}, k4allv1alpha1.ComponentStateRemoved, "removed by management policy", hour},
		"Installed": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			return probeWith(t, manifestProbe("v1"), k4allv1alpha1.ComponentStatus{}, nil)
		}, k4allv1alpha1.ComponentStateInstalled, engine.InstalledMessage, hour},
		"Installed, its hook fails": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			webhook := errors.New("the webhook does not answer")
			return probeWith(t, manifestProbe("v1"), k4allv1alpha1.ComponentStatus{},
				&postInstallProbe{errs: []error{webhook, webhook, webhook, webhook, webhook, webhook}})
		}, k4allv1alpha1.ComponentStateInstalled, hookFailedPrefix, hour},
		"Failed: the apply fails": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			return probeWith(t, manifestProbe("v1", func(spec *k4allv1alpha1.ComponentSpec) {
				spec.InlineManifests = []string{notAManifest}
			}), k4allv1alpha1.ComponentStatus{}, nil)
		}, k4allv1alpha1.ComponentStateFailed, "", hour},
		"Failed: its values cannot be prepared": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			return probeWith(t, manifestProbe("v1"), k4allv1alpha1.ComponentStatus{},
				&valuesProbe{err: errors.New("no node has an address")})
		}, k4allv1alpha1.ComponentStateFailed, "preparing values failed: ", hour},
		"Pending: its values wait": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			return probeWith(t, manifestProbe("v1"), k4allv1alpha1.ComponentStatus{},
				&valuesProbe{err: hooks.Waiting{Reason: "a node has not reported its CPU level"}})
		}, k4allv1alpha1.ComponentStatePending, "waiting: ", hour},
		"Failed: a downgrade is refused": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			return probeWith(t, manifestProbe(probePinned), installedAt(probeInstalled), nil)
		}, k4allv1alpha1.ComponentStateFailed, downgradeRefusedPrefix, hour},
		"Failed: its hook refuses the upgrade": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			return probeWith(t, manifestProbe("v2"), installedAt("v1"), &stepProbe{reason: "a VM still runs the old machine type"})
		}, k4allv1alpha1.ComponentStateFailed, "not upgrading to v2: ", hour},
		"Pending: its hook prepares the upgrade": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			return probeWith(t, manifestProbe("v2"), installedAt("v1"),
				&stepProbe{err: hooks.Waiting{Reason: "the agents restart"}})
		}, k4allv1alpha1.ComponentStatePending, "waiting: ", hour},
		"Failed: the upgrade path cannot start": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			return switchedToManagedOnEnvtest(t, &runningProbe{err: errors.New("the API server does not answer")})
		}, k4allv1alpha1.ComponentStateFailed, "cannot tell which version of probe runs: ", hour},
		"Pending: what runs is not ready for its upgrade path": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			return switchedToManagedOnEnvtest(t, &runningProbe{version: "v1.14.0"})
		}, k4allv1alpha1.ComponentStatePending, "probe runs v1.14.0 but is not ready", hour},
		"Upgrading: the step applied does not run yet": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			c, r := switchedToManagedOnEnvtest(t, &runningProbe{version: "v1.14.0", ready: true})
			t.Cleanup(func() {
				_ = c.Delete(context.Background(), &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: "upgrade-path-probe", Namespace: metav1.NamespaceDefault}})
			})
			return c, r
		}, k4allv1alpha1.ComponentStateUpgrading, "upgrade step v1.15.0 applied, waiting for it to run", hour},
		"Unmanaged": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			return probeWith(t, manifestProbe("v1", func(spec *k4allv1alpha1.ComponentSpec) {
				spec.Management = k4allv1alpha1.ComponentManagementUnmanaged
			}), k4allv1alpha1.ComponentStatus{}, nil)
		}, k4allv1alpha1.ComponentStateUnmanaged, "lifecycle not managed by operator", hour},
		"Unmanaged: its removal is refused": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			return probeWith(t, manifestProbe("v1", removedByPolicy), k4allv1alpha1.ComponentStatus{
				State: k4allv1alpha1.ComponentStateUnmanaged, Message: "lifecycle not managed by operator",
				LastTransitionTime: metav1.Now(),
			}, nil)
		}, k4allv1alpha1.ComponentStateUnmanaged, uninstallRefusedPrefix, hour},
		"Skipped": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			return probeWith(t, manifestProbe("v1", featureOff), k4allv1alpha1.ComponentStatus{}, nil)
		}, k4allv1alpha1.ComponentStateSkipped, skippedMessage, hour},
		"Installed: its hook refuses the uninstall": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			return probeWith(t, manifestProbe("v1", featureOff), installedAt("v1"), &guardProbe{reason: "a CephCluster holds data"})
		}, k4allv1alpha1.ComponentStateInstalled, uninstallRefusedPrefix, hour},
		"Installed: its hook refuses the removal": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			return probeWith(t, manifestProbe("v1", removedByPolicy), installedAt("v1"), &guardProbe{reason: "a CephCluster holds data"})
		}, k4allv1alpha1.ComponentStateInstalled, uninstallRefusedPrefix, hour},
		// Its time is what uninstallWait (15 minutes) counts from.
		"Uninstalling: its operator is not done": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			return probeWith(t, manifestProbe("v1", featureOff), installedAt("v1"), &preparerProbe{pending: "KubeVirt kubevirt/kubevirt is being deleted"})
		}, k4allv1alpha1.ComponentStateUninstalling, "KubeVirt kubevirt/kubevirt is being deleted", 5 * time.Minute},
		"Failed: the uninstall fails": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			return probeWith(t, manifestProbe("v1", featureOff), installedAt("v1"), brokenRemover{})
		}, k4allv1alpha1.ComponentStateFailed, "uninstall failed (feature gate disabled): ", hour},
		"Failed: the removal fails": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			return probeWith(t, manifestProbe("v1", removedByPolicy), installedAt("v1"), brokenRemover{})
		}, k4allv1alpha1.ComponentStateFailed, "removal failed: ", hour},
		// The rollout check: envtest runs no controller, so the
		// Deployment that was applied never rolls out.
		"Installing: its workloads are not rolled out": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			return releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": webSpec("registry.example/web:no-such-tag")})
		}, k4allv1alpha1.ComponentStateInstalling, workloadsWaitingPrefix, hour},
		"Failed: its rollout is late": {func(t *testing.T) (client.Client, *ReleaseReconciler) {
			c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"probe": webSpec("registry.example/web:no-such-tag")})
			reconcileProbe(t, r)
			longAgo(t, c)
			return c, r
		}, k4allv1alpha1.ComponentStateFailed, workloadsLatePrefix, hour},
	} {
		t.Run(name, func(t *testing.T) {
			c, r := tc.cluster(t)
			// Into the state, then once more: some messages are the
			// second reconcile's (a step that was applied, then waits).
			reconcileProbe(t, r)
			reconcileProbe(t, r)
			if st := probeStatus(t, c); st.State != tc.state || !strings.HasPrefix(st.Message, tc.message) {
				t.Fatalf("probe is %s (%s), want %s (%s…)", st.State, st.Message, tc.state, tc.message)
			}

			keepsItsTime(t, c, func() { reconcileProbe(t, r) }, writtenAgo(t, c, tc.ago))
		})
	}
}

// A CNI switch that is refused: the components of the CNI that runs stay
// Installed, the others Skipped with the refusal, until a person acts.
func TestCNI_ARefusedSwitchKeepsEveryTimeAndWritesNothing(t *testing.T) {
	lab := calicoThenCilium(t)
	lab.reconcile()
	lab.reconcile()
	if st := lab.status(ciliumCNI); st.State != k4allv1alpha1.ComponentStateSkipped ||
		!strings.HasPrefix(st.Message, cniSwitchRefusedPrefix) {
		t.Fatalf("cilium is %s (%s), want Skipped with the refusal", st.State, st.Message)
	}

	keepsItsTime(t, lab.c, lab.reconcile, writtenAgo(t, lab.c, time.Hour))
}

// newTime fails the test unless the probe is in state since a time that is
// not earlier than start (to the second, as the status keeps it).
func newTime(t *testing.T, c client.Client, state k4allv1alpha1.ComponentState, start time.Time) {
	t.Helper()
	st := probeStatus(t, c)
	if st.State != state {
		t.Fatalf("probe is %s (%s), want %s", st.State, st.Message, state)
	}
	if st.LastTransitionTime.Time.Before(start.Truncate(time.Second)) {
		t.Fatalf("probe is %s since %s, want since this reconcile (%s): its state changed", state,
			st.LastTransitionTime.UTC().Format(time.RFC3339), start.UTC().Format(time.RFC3339))
	}
}

// setProbeSpec changes the probe's spec in the release, as a release sync
// or an admin does.
func setProbeSpec(t *testing.T, c client.Client, change func(*k4allv1alpha1.ComponentSpec)) {
	t.Helper()
	ctx := context.Background()
	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := c.Get(ctx, types.NamespacedName{Name: "k4all"}, rm); err != nil {
		t.Fatal(err)
	}
	spec := rm.Spec.Components["probe"]
	change(&spec)
	rm.Spec.Components["probe"] = spec
	if err := c.Update(ctx, rm); err != nil {
		t.Fatal(err)
	}
}

// The other half: the time does move when the component's state does, and
// when an apply changes what is installed.
func TestReconcile_AChangeMovesTheTime(t *testing.T) {
	for name, tc := range map[string]struct {
		cluster func(t *testing.T) (client.Client, *ReleaseReconciler)
		from    k4allv1alpha1.ComponentState
		ago     time.Duration
		change  func(*k4allv1alpha1.ComponentSpec)
		to      k4allv1alpha1.ComponentState
	}{
		"Installed, then Removed": {
			func(t *testing.T) (client.Client, *ReleaseReconciler) {
				return probeWith(t, manifestProbe("v1"), k4allv1alpha1.ComponentStatus{}, nil)
			},
			k4allv1alpha1.ComponentStateInstalled, time.Hour, removedByPolicy, k4allv1alpha1.ComponentStateRemoved,
		},
		"Removed, then back in the release": {
			func(t *testing.T) (client.Client, *ReleaseReconciler) {
				return probeWith(t, manifestProbe("v1", removedByPolicy), k4allv1alpha1.ComponentStatus{}, nil)
			},
			k4allv1alpha1.ComponentStateRemoved, time.Hour,
			func(spec *k4allv1alpha1.ComponentSpec) { spec.Management = k4allv1alpha1.ComponentManagementManaged },
			k4allv1alpha1.ComponentStateInstalled,
		},
		"Failed, then repaired": {
			func(t *testing.T) (client.Client, *ReleaseReconciler) {
				return probeWith(t, manifestProbe("v1", func(spec *k4allv1alpha1.ComponentSpec) {
					spec.InlineManifests = []string{notAManifest}
				}), k4allv1alpha1.ComponentStatus{}, nil)
			},
			k4allv1alpha1.ComponentStateFailed, time.Hour,
			func(spec *k4allv1alpha1.ComponentSpec) { spec.InlineManifests = []string{probeConfigMap} },
			k4allv1alpha1.ComponentStateInstalled,
		},
		// The state is the same, what is installed is not: the backoff of
		// a hook that fails after this apply counts from this time.
		"Installed, then applied again from other inputs": {
			func(t *testing.T) (client.Client, *ReleaseReconciler) {
				return probeWith(t, manifestProbe("v1"), k4allv1alpha1.ComponentStatus{}, nil)
			},
			k4allv1alpha1.ComponentStateInstalled, time.Hour,
			func(spec *k4allv1alpha1.ComponentSpec) {
				spec.InlineManifests = []string{strings.Replace(probeConfigMap, `"true"`, `"again"`, 1)}
			},
			k4allv1alpha1.ComponentStateInstalled,
		},
		// uninstallWait counts from the time the component went
		// Uninstalling, which no reconcile in between moved.
		"Uninstalling for too long, then Failed": {
			func(t *testing.T) (client.Client, *ReleaseReconciler) {
				return probeWith(t, manifestProbe("v1", featureOff), installedAt("v1"),
					&preparerProbe{pending: "KubeVirt kubevirt/kubevirt is being deleted"})
			},
			k4allv1alpha1.ComponentStateUninstalling, uninstallWait + time.Minute, nil, k4allv1alpha1.ComponentStateFailed,
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, r := tc.cluster(t)
			reconcileProbe(t, r)
			if st := probeStatus(t, c); st.State != tc.from {
				t.Fatalf("probe is %s (%s), want %s", st.State, st.Message, tc.from)
			}
			writtenAgo(t, c, tc.ago)
			if tc.change != nil {
				setProbeSpec(t, c, tc.change)
			}

			start := time.Now()
			reconcileProbe(t, r)

			newTime(t, c, tc.to, start)
		})
	}
}

// A component stored with no time (written by hand, or by a client that
// drops the field) gets one at the next reconcile, once.
func TestReconcile_AStatusStoredWithNoTimeGetsOne(t *testing.T) {
	c, r := probeWith(t, manifestProbe("v1", removedByPolicy), k4allv1alpha1.ComponentStatus{
		State: k4allv1alpha1.ComponentStateRemoved, Message: "removed by management policy",
	}, nil)

	start := time.Now()
	reconcileProbe(t, r)

	newTime(t, c, k4allv1alpha1.ComponentStateRemoved, start)
	keepsItsTime(t, c, func() { reconcileProbe(t, r) }, writtenAgo(t, c, time.Hour))
}
