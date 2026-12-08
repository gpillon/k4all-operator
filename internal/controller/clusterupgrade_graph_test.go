package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/upgradegraph"
)

// graphPublisher serves upgrade-graph.json for any URL from memory, so that a
// test can publish a release behind the graph URL the operator reads.
type graphPublisher struct {
	mu       sync.Mutex
	releases []map[string]interface{}
	requests int
}

func graphRelease(version, kind, minFrom string) map[string]interface{} {
	return map[string]interface{}{"version": version, "kind": kind, "minFrom": minFrom,
		"kubernetes": "1.35.10", "crio": "1.35", "fedora": 45}
}

func (p *graphPublisher) publish(r map[string]interface{}) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.releases = append(p.releases, r)
}

func (p *graphPublisher) asked() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.requests
}

func (p *graphPublisher) RoundTrip(req *http.Request) (*http.Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests++
	body, err := json.Marshal(map[string]interface{}{"releases": p.releases})
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header{},
		Body: io.NopCloser(bytes.NewReader(body)), Request: req}, nil
}

// publishedGraphTestbed is an upgrade testbed whose reconciler reads the
// graph with the operator's Fetcher, on a clock the test moves, from a
// graph that lists v2.5.0 only until the test publishes more.
func publishedGraphTestbed(t *testing.T) (*upgradeTestbed, *graphPublisher, *time.Time) {
	t.Helper()
	b := newUpgradeTestbed(t, upgradeNode("cu-graph-cp", "bootstrap", "v2.5.0"))
	pub := &graphPublisher{releases: []map[string]interface{}{graphRelease("v2.5.0", "minor", "v2.4.0")}}
	clock := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	b.r.Graphs = &upgradegraph.Fetcher{Client: &http.Client{Transport: pub}, Now: func() time.Time { return clock }}
	return b, pub, &clock
}

func (b *upgradeTestbed) reconcileResult() (k4allv1alpha1.ClusterUpgrade, ctrl.Result) {
	b.t.Helper()
	ctx := context.Background()
	res, err := b.r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: k4allv1alpha1.ClusterUpgradeName}})
	if err != nil {
		b.t.Fatalf("Reconcile: %v", err)
	}
	cu := k4allv1alpha1.ClusterUpgrade{}
	if err := b.c.Get(ctx, types.NamespacedName{Name: k4allv1alpha1.ClusterUpgradeName}, &cu); err != nil {
		b.t.Fatal(err)
	}
	return cu, res
}

func failedReason(cu k4allv1alpha1.ClusterUpgrade) string {
	if c := meta.FindStatusCondition(cu.Status.Conditions, k4allv1alpha1.ConditionFailed); c != nil && c.Status == "True" {
		return c.Reason
	}
	return ""
}

// k4all-operator#114: a targetRelease published behind the graph URL since
// the operator last read it starts at once, not after the graph's 10-minute
// refresh, even when that last read was a few seconds before.
func TestClusterUpgrade_AReleasePublishedSinceTheLastReadStartsAtOnce(t *testing.T) {
	b, pub, clock := publishedGraphTestbed(t)
	if cu := b.reconcile(); cu.Status.Phase != k4allv1alpha1.ClusterUpgradeIdle || len(cu.Status.AvailableReleases) != 0 {
		t.Fatalf("before the release: %s, available %+v; want Idle with none", cu.Status.Phase, cu.Status.AvailableReleases)
	}

	pub.publish(graphRelease(nextRelease, "minor", "v2.5.0"))
	*clock = clock.Add(10 * time.Second)
	b.targetNextRelease()
	cu := b.reconcile()
	if cu.Status.Phase != k4allv1alpha1.ClusterUpgradeProgressing || cu.Status.CurrentHop != nextRelease {
		t.Errorf("status = %s (%s), hop %q; want Progressing towards %s", cu.Status.Phase, cu.Status.Message,
			cu.Status.CurrentHop, nextRelease)
	}
	if reason := failedReason(cu); reason != "" {
		t.Errorf("Failed condition True with reason %s, want False", reason)
	}
	// A target the graph lists asks for no read before the refresh.
	asked := pub.asked()
	if b.reconcile(); pub.asked() != asked {
		t.Errorf("%d graph requests with the target listed, want none", pub.asked()-asked)
	}
}

// A target the graph does not list fails with NoPath, and that failure is
// not for good: the ClusterUpgrade is looked at again, and once the graph
// lists the target the upgrade starts with no change to it.
func TestClusterUpgrade_NoPathClearsOnceTheGraphListsTheTarget(t *testing.T) {
	b, pub, clock := publishedGraphTestbed(t)
	b.reconcile()
	b.targetNextRelease()

	cu, res := b.reconcileResult()
	if cu.Status.Phase != k4allv1alpha1.ClusterUpgradeFailed || failedReason(cu) != "NoPath" {
		t.Fatalf("status = %s (%s), Failed reason %q; want Failed with NoPath", cu.Status.Phase, cu.Status.Message, failedReason(cu))
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > 10*time.Minute {
		t.Fatalf("RequeueAfter %v with NoPath, want at most the graph's 10-minute refresh", res.RequeueAfter)
	}
	// Within the minute no read is asked again.
	asked := pub.asked()
	if b.reconcile(); pub.asked() != asked {
		t.Errorf("%d graph requests in a second reconcile within the minute, want none", pub.asked()-asked)
	}

	pub.publish(graphRelease(nextRelease, "minor", "v2.5.0"))
	*clock = clock.Add(res.RequeueAfter)
	cu = b.reconcile()
	if cu.Status.Phase != k4allv1alpha1.ClusterUpgradeProgressing || cu.Status.CurrentHop != nextRelease {
		t.Errorf("after the requeue: %s (%s), hop %q; want Progressing towards %s", cu.Status.Phase, cu.Status.Message,
			cu.Status.CurrentHop, nextRelease)
	}
	if reason := failedReason(cu); reason != "" {
		t.Errorf("Failed condition True with reason %s after the requeue, want False", reason)
	}
}
