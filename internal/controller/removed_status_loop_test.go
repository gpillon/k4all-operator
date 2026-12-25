package controller

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

// slowFailure is the hook of a component whose apply takes more than a
// second and then fails, as a Helm install that runs into its timeout does:
// PreInstall is the slow part, the component's manifest the failure. It
// counts the tries.
type slowFailure struct {
	hooks.BaseHook
	takes time.Duration
	tries atomic.Int64
}

func (s *slowFailure) PreInstall(
	_ context.Context, _ string, _ k4allv1alpha1.ComponentSpec, _ k4allv1alpha1.ClusterConfigSpec, values map[string]interface{},
) (map[string]interface{}, error) {
	s.tries.Add(1)
	time.Sleep(s.takes)
	return values, nil
}

// v0.8.0 on every k4all cluster: kubevirt-manager is Removed in k4all's own
// release, and the operator wrote its status again at every reconcile with
// the time of that reconcile. Times are kept to the second, so a reconcile
// that ran into the next second wrote a changed status, and that write
// started the next reconcile at once. A quick reconcile ends within its
// second and the cluster is quiet. One component that fails slowly makes
// every reconcile slow: it was then tried again back to back, with no
// backoff (18 tries in 90 s on a node, a Helm revision at each).
//
// The cluster of this test is the one that was measured: a component that
// is already Removed, one whose rollout is late, and one that takes more
// than a second to fail at each try. The operator starts on it 31 s after
// the two failed. It tries the slow one as it starts, and then not again:
// the first slot of the backoff (30 s) is over, the next is a minute away,
// and so is the next look at the late rollout.
func TestReleaseReconciler_ASlowFailureKeepsItsBackoffNextToARemovedAndALateComponent(t *testing.T) {
	const (
		// Long enough for a loop to show: it comes back every 1.1 s.
		quiet = 8 * time.Second
		// Well before the reconcile is due again, about a minute after
		// the start.
		limit = 25 * time.Second
	)
	failedFor := retryBackoff[0] + time.Second
	slow := &slowFailure{takes: 1100 * time.Millisecond}
	c, _, _ := releaseOnManagerWith(t,
		map[string]k4allv1alpha1.ComponentSpec{
			"gone": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1", Management: k4allv1alpha1.ComponentManagementRemoved},
			"late": webSpec("registry.example/web:no-such-tag"),
			"slow": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1", InlineManifests: []string{notAManifest}},
		},
		map[string]k4allv1alpha1.ComponentStatus{"gone": {
			State: k4allv1alpha1.ComponentStateRemoved, Message: "removed by management policy",
			LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Hour)),
		}},
		func(c client.Client, r *ReleaseReconciler) {
			// The operator that ran before: it applied late, whose
			// Deployment never rolled out, and tried slow.
			ctx := context.Background()
			ensureNamespace(t, c, webNamespace)
			t.Cleanup(func() {
				_ = c.Delete(context.Background(), &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: webNamespace, Name: webName}})
			})
			before := &ReleaseReconciler{Client: c, Scheme: c.Scheme(), RestConfig: r.RestConfig, Log: logr.Discard()}
			before.hookReg = hooks.NewRegistry(c, logr.Discard())
			before.hookReg.Register("slow", slow)
			key := types.NamespacedName{Name: "k4all"}
			reconcile := func() {
				if _, err := before.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
					t.Fatal(err)
				}
			}
			reconcile()
			rm := &k4allv1alpha1.ReleaseManifest{}
			if err := c.Get(ctx, key, rm); err != nil {
				t.Fatal(err)
			}
			late := rm.Status.Components["late"]
			if late.Rollout == nil {
				t.Fatalf("late waits for no rollout (%s: %s)", late.State, late.Message)
			}
			late.Rollout.Since = metav1.NewTime(time.Now().Add(-workloadsWait - time.Minute))
			rm.Status.Components["late"] = late
			if err := c.Status().Update(ctx, rm); err != nil {
				t.Fatal(err)
			}
			reconcile()

			if err := c.Get(ctx, key, rm); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"late", "slow"} {
				st := rm.Status.Components[name]
				if st.State != k4allv1alpha1.ComponentStateFailed {
					t.Fatalf("%s is %s (%s), want Failed", name, st.State, st.Message)
				}
				st.LastTransitionTime = metav1.NewTime(time.Now().Add(-failedFor))
				rm.Status.Components[name] = st
			}
			if err := c.Status().Update(ctx, rm); err != nil {
				t.Fatal(err)
			}

			// The operator under test starts here.
			slow.tries.Store(0)
			r.hookReg = hooks.NewRegistry(r.Client, logr.Discard())
			r.hookReg.Register("slow", slow)
		})

	deadline := time.Now().Add(30 * time.Second)
	for slow.tries.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the slow component was never tried")
		}
		time.Sleep(100 * time.Millisecond)
	}
	first := time.Now()
	last, lastAt := slow.tries.Load(), first
	for time.Since(lastAt) < quiet {
		if time.Since(first) > limit {
			t.Fatalf("the slow component was tried %d times in %s, back to back: want the tries of the operator's start, "+
				"then none until its backoff's next slot", last, limit)
		}
		time.Sleep(100 * time.Millisecond)
		if now := slow.tries.Load(); now != last {
			last, lastAt = now, time.Now()
		}
	}
	t.Logf("%d tries as the operator started, then none for %s", last, quiet)

	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "k4all"}, rm); err != nil {
		t.Fatal(err)
	}
	if st := rm.Status.Components["slow"]; st.State != k4allv1alpha1.ComponentStateFailed {
		t.Errorf("slow is %s (%s), want Failed", st.State, st.Message)
	}
	if st := rm.Status.Components["late"]; st.State != k4allv1alpha1.ComponentStateFailed ||
		!strings.HasPrefix(st.Message, workloadsLatePrefix) {
		t.Errorf("late is %s (%s), want Failed for its late rollout", st.State, st.Message)
	}
	if st := rm.Status.Components["gone"]; st.State != k4allv1alpha1.ComponentStateRemoved ||
		time.Since(st.LastTransitionTime.Time) < 59*time.Minute {
		t.Errorf("gone is %s since %s, want Removed since an hour ago: nothing changed for it", st.State,
			st.LastTransitionTime.UTC().Format(time.RFC3339))
	}
}
