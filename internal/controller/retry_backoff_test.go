package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// A Failed component is tried again 30 s after it failed, then every minute
// until 9m30, then every 5 minutes: the next try counted from when it
// went Failed, so nothing but its status says where it is.
func TestRetryAfter_BacksOffFromTheFailure(t *testing.T) {
	for _, tc := range []struct{ failedFor, want time.Duration }{
		{0, 30 * time.Second},
		{10 * time.Second, 20 * time.Second},
		{30 * time.Second, time.Minute},           // tried at 30 s: next at 1m30
		{89 * time.Second, time.Second},           // the 1m30 try is due
		{90 * time.Second, time.Minute},           // tried at 1m30: next at 2m30
		{510 * time.Second, time.Minute},          // tried at 8m30: next at 9m30
		{570 * time.Second, 5 * time.Minute},      // tried at 9m30: every 5 minutes from there
		{571 * time.Second, 299 * time.Second},    // still 14m30
		{time.Hour, 270 * time.Second},            // 1h: tried at 59m30, next at 1h4m30
		{-10 * time.Second, 30 * time.Second},     // a clock behind the stored time
		{365 * 24 * time.Hour, 270 * time.Second}, // never more than 5 minutes
	} {
		if got := retryAfter(tc.failedFor); got != tc.want {
			t.Errorf("Failed for %v: retry in %v, want %v", tc.failedFor, got, tc.want)
		}
	}
}

// requeueNear fails the test unless got is want, give or take the second
// the stored lastTransitionTime drops and the test's own run time.
func requeueNear(t *testing.T, step string, got, want time.Duration) {
	t.Helper()
	if got > want || got < want-3*time.Second {
		t.Errorf("%s: RequeueAfter %v, want about %v", step, got, want)
	}
}

// setTransition sets the component's lastTransitionTime to ago before now.
func (cl *cluster) setTransition(name string, ago time.Duration) metav1.Time {
	cl.t.Helper()
	rm := cl.manifest()
	st := rm.Status.Components[name]
	st.LastTransitionTime = metav1.NewTime(time.Now().Add(-ago))
	rm.Status.Components[name] = st
	if err := cl.c.Status().Update(context.Background(), rm); err != nil {
		cl.t.Fatal(err)
	}
	return cl.manifest().Status.Components[name].LastTransitionTime
}

// A component that fails to apply is tried again soon, not at the 5-minute
// resync (Calico failing on DNS at first boot left a cluster waiting 13
// minutes), and less often the longer it fails, whatever the error. Its
// lastTransitionTime stays the time it went Failed.
func TestReconcile_AFailedComponentIsRetriedWithBackoff(t *testing.T) {
	// "unsupported": the apply fails at once, without network access.
	cl := newCluster(t,
		map[string]k4allv1alpha1.ComponentSpec{"probe": {Type: "unsupported", Version: "1"}},
		map[string]k4allv1alpha1.ComponentStatus{"probe": {State: k4allv1alpha1.ComponentStatePending}},
	)

	requeueNear(t, "just failed", cl.reconcile().RequeueAfter, 30*time.Second)
	if st := cl.state("probe"); st != k4allv1alpha1.ComponentStateFailed {
		t.Fatalf("state %s, want Failed", st)
	}

	for _, tc := range []struct{ failedFor, want time.Duration }{
		{40 * time.Second, 50 * time.Second},
		{100 * time.Second, 50 * time.Second},
		{time.Hour, 270 * time.Second},
	} {
		since := cl.setTransition("probe", tc.failedFor)
		res := cl.reconcile()
		st := cl.manifest().Status.Components["probe"]
		if st.State != k4allv1alpha1.ComponentStateFailed || !st.LastTransitionTime.Equal(&since) {
			t.Fatalf("failed for %v: %s since %v, want Failed since %v", tc.failedFor, st.State, st.LastTransitionTime, since)
		}
		requeueNear(t, "failed for "+tc.failedFor.String(), res.RequeueAfter, tc.want)
	}
}

// The same for a failed uninstall: tried again soon, with the same backoff.
func TestReconcile_AFailedUninstallIsRetriedWithBackoff(t *testing.T) {
	cl := newCluster(t,
		map[string]k4allv1alpha1.ComponentSpec{"probe": {Type: "unsupported", Version: "1", FeatureGate: "rook"}},
		map[string]k4allv1alpha1.ComponentStatus{"probe": {
			State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: "1",
		}},
	)

	requeueNear(t, "just failed", cl.reconcile().RequeueAfter, 30*time.Second)
	if st := cl.state("probe"); st != k4allv1alpha1.ComponentStateFailed {
		t.Fatalf("state %s, want Failed", st)
	}

	since := cl.setTransition("probe", 40*time.Second)
	res := cl.reconcile()
	if st := cl.manifest().Status.Components["probe"]; st.State != k4allv1alpha1.ComponentStateFailed ||
		!st.LastTransitionTime.Equal(&since) {
		t.Fatalf("%s since %v, want Failed since %v", st.State, st.LastTransitionTime, since)
	}
	requeueNear(t, "failed for 40s", res.RequeueAfter, 50*time.Second)
}

// A refused downgrade waits on a person (the allow-downgrade annotation,
// which starts a reconcile): no backoff for it.
func TestReconcile_ARefusedDowngradeIsNotRetried(t *testing.T) {
	cl := newCluster(t,
		map[string]k4allv1alpha1.ComponentSpec{"probe": {Type: "unsupported", Version: "1.0.0"}},
		map[string]k4allv1alpha1.ComponentStatus{"probe": {
			State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: "2.0.0",
		}},
	)

	if res := cl.reconcile(); res.RequeueAfter != resyncInterval {
		t.Fatalf("RequeueAfter %v with a downgrade refused, want the %v resync", res.RequeueAfter, resyncInterval)
	}
}

// postInstallProbe is the hook of the "probe" component: its PostInstall
// returns the next of errs (nil once they are used up) and counts its calls.
type postInstallProbe struct {
	hooks.BaseHook
	errs  []error
	calls int
}

func (p *postInstallProbe) PostInstall(context.Context, k4allv1alpha1.ComponentSpec, k4allv1alpha1.ClusterConfigSpec) error {
	p.calls++
	if len(p.errs) == 0 {
		return nil
	}
	err := p.errs[0]
	p.errs = p.errs[1:]
	return err
}

// A PostInstall that failed is run again, with the backoff of a failure,
// until it succeeds: it used to wait for the next change of the applied hash
// (MetalLB's pool, missing for good when its webhook was slow to start).
// Then it runs only after an apply again.
func TestReconcile_AFailedPostInstallIsRetried(t *testing.T) {
	probe := &postInstallProbe{errs: []error{errors.New("MetalLB webhook not ready")}}
	cl := newCluster(t,
		map[string]k4allv1alpha1.ComponentSpec{"probe": {Type: "unsupported", Version: "1"}},
		map[string]k4allv1alpha1.ComponentStatus{"probe": {
			State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: "1",
			Message: hookFailedPrefix + "MetalLB webhook not ready", LastTransitionTime: metav1.Now(),
		}},
	)
	cl.r.hookReg = hooks.NewRegistry(cl.c, logr.Discard())
	cl.r.hookReg.Register("probe", probe)

	res := cl.reconcile()

	st := cl.manifest().Status.Components["probe"]
	if probe.calls != 1 || st.State != k4allv1alpha1.ComponentStateInstalled ||
		st.Message != hookFailedPrefix+"MetalLB webhook not ready" {
		t.Fatalf("PostInstall called %d times; %s (%s), want once, Installed with the failure", probe.calls, st.State, st.Message)
	}
	requeueNear(t, "PostInstall failed again", res.RequeueAfter, 30*time.Second)

	res = cl.reconcile()

	if msg := cl.manifest().Status.Components["probe"].Message; probe.calls != 2 || msg != engine.InstalledMessage {
		t.Fatalf("PostInstall called %d times, message %q; want twice, %q", probe.calls, msg, engine.InstalledMessage)
	}
	if res.RequeueAfter != resyncInterval {
		t.Errorf("RequeueAfter %v once PostInstall succeeded, want the %v resync", res.RequeueAfter, resyncInterval)
	}

	cl.reconcile()
	if probe.calls != 2 {
		t.Errorf("PostInstall called %d times, want no call once it succeeded", probe.calls)
	}
}

// failingApply is a component whose apply fails at each try with another
// text, as a DNS error does that names its source port. It counts the tries.
type failingApply struct {
	tries atomic.Int32
	url   string
}

func newFailingApply(t *testing.T) *failingApply {
	t.Helper()
	f := &failingApply{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// An object without a name: the error names its namespace. The
		// download works, as the engine asks again for one that does not.
		_, _ = fmt.Fprintf(w, "apiVersion: v1\nkind: ConfigMap\nmetadata: {namespace: try-%d}\n", f.tries.Add(1))
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL + "/{{ version }}.yaml"
	return f
}

func (f *failingApply) spec(version string) k4allv1alpha1.ComponentSpec {
	return k4allv1alpha1.ComponentSpec{Type: "manifest", Version: version, Source: f.url}
}

func (f *failingApply) expect(t *testing.T, step string, want int32) {
	t.Helper()
	if got := f.tries.Load(); got != want {
		t.Errorf("%s: %d tries, want %d", step, got, want)
	}
}

// older makes the failure of name d older, as if that time had passed.
func (cl *cluster) older(name string, d time.Duration) {
	cl.t.Helper()
	rm := cl.manifest()
	cl.setTransition(name, time.Since(rm.Status.Components[name].LastTransitionTime.Time)+d)
	triesPass(cl.r, d)
}

// k4all-operator#197: after the retry that comes at once, a reconcile that
// comes for another reason does not try a Failed component before its slot,
// and the slots stay where they are.
func TestReconcile_AFailedComponentWaitsForItsSlot(t *testing.T) {
	probe := newFailingApply(t)
	cl := newCluster(t, map[string]k4allv1alpha1.ComponentSpec{"probe": probe.spec("1")}, nil)
	cl.reconcile()
	probe.expect(t, "the first reconcile", 1)
	first := cl.manifest().Status.Components["probe"]
	cl.reconcile()
	probe.expect(t, "the retry at once", 2)
	held := cl.manifest().Status.Components["probe"]
	if held.Message == first.Message {
		t.Fatalf("both tries failed with %q, want a text of its own for each", held.Message)
	}
	if held.State != k4allv1alpha1.ComponentStateFailed || !held.LastTransitionTime.Equal(&first.LastTransitionTime) {
		t.Fatalf("%+v, want Failed since the first failure (%s)", held, first.LastTransitionTime)
	}
	for range 3 {
		requeueNear(t, "looked at too early", cl.reconcile().RequeueAfter, 30*time.Second)
	}
	probe.expect(t, "three reconciles before the slot", 2)
	if st := cl.manifest().Status.Components["probe"]; !reflect.DeepEqual(st, held) {
		t.Errorf("status %+v, want it as the failure left it: %+v", st, held)
	}
	if cond := meta.FindStatusCondition(cl.manifest().Status.Conditions, "Ready"); cond == nil || cond.Reason != componentsFailedReason {
		t.Errorf("Ready = %+v, want %s while the component waits", cond, componentsFailedReason)
	}

	cl.older("probe", 32*time.Second)
	cl.reconcile()
	requeueNear(t, "the slot at 1m30", cl.reconcile().RequeueAfter, 58*time.Second)
	probe.expect(t, "32 s after the failure", 3)
}

// What can help a Failed component starts its try at once, and a backoff
// from there.
func TestReconcile_AFailedComponentStartsOverWhenSomethingChanged(t *testing.T) {
	probe := newFailingApply(t)
	other := k4allv1alpha1.ComponentSpec{Type: "unsupported", Version: "1"}
	cl := newCluster(t, map[string]k4allv1alpha1.ComponentSpec{"probe": probe.spec("1"), "other": other}, nil)
	tries := int32(0)
	// Two tries, the second at once, and then none before the slot.
	startsOver := func(step string) {
		t.Helper()
		for range 4 {
			cl.reconcile()
		}
		tries += 2
		probe.expect(t, step, tries)
		requeueNear(t, step, cl.reconcile().RequeueAfter, 30*time.Second)
		cl.older("probe", 100*time.Second)
		cl.reconcile()
		tries++
		probe.expect(t, step+", 100 s later", tries)
	}
	startsOver("the first failure")

	cl.updateSpec("probe", func(s *k4allv1alpha1.ComponentSpec) { s.Version = "2" })
	startsOver("another version")

	installed := func(hash string) {
		t.Helper()
		rm := cl.manifest()
		rm.Status.Components["other"] = k4allv1alpha1.ComponentStatus{State: k4allv1alpha1.ComponentStateInstalled,
			InstalledVersion: "1", AppliedHash: hash, Message: engine.InstalledMessage}
		if err := cl.c.Status().Update(context.Background(), rm); err != nil {
			t.Fatal(err)
		}
	}
	installed("")
	startsOver("another component got Installed")

	for _, target := range []string{"probe", forceResyncAll} {
		rm := cl.manifest()
		rm.Annotations = map[string]string{ForceResyncAnnotation: target}
		if err := cl.c.Update(context.Background(), rm); err != nil {
			t.Fatal(err)
		}
		cl.reconcile() // takes the annotation
		if len(cl.r.tries) != 0 {
			t.Errorf("force-resync %s: %v is remembered", target, cl.r.tries)
		}
		for range 3 {
			cl.reconcile()
		}
		tries += 2
		probe.expect(t, "force-resync "+target, tries)
	}

	cl.r = &ReleaseReconciler{Client: cl.c, Scheme: cl.r.Scheme, Log: logr.Discard()}
	cl.reconcile()
	tries++
	probe.expect(t, "a new operator", tries)
}

// What got Installed is compared with what was when the try began: a
// component that follows in the same reconcile counts, and one that was
// applied anew.
func TestGotInstalled(t *testing.T) {
	before := map[string]string{"cni": "a", "dns": "b"}
	for name, tc := range map[string]struct {
		now  map[string]string
		want bool
	}{
		"nothing":       {map[string]string{"cni": "a", "dns": "b"}, false},
		"one less":      {map[string]string{"cni": "a"}, false},
		"one more":      {map[string]string{"cni": "a", "dns": "b", "crds": ""}, true},
		"applied again": {map[string]string{"cni": "a", "dns": "c"}, true},
	} {
		if got := gotInstalled(before, tc.now); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

// A refusal takes the place of the failure in the status: when it is over,
// the component does not wait for the slot of the try before.
func TestRetryNotDue_OnlyWhileTheStatusHasThatFailure(t *testing.T) {
	rm := &k4allv1alpha1.ReleaseManifest{}
	st := k4allv1alpha1.ComponentStatus{State: k4allv1alpha1.ComponentStateFailed, Message: "no such chart", LastTransitionTime: metav1.Now()}
	r := &ReleaseReconciler{tries: map[string]failedTry{"probe": {hash: "h", count: 2, at: time.Now(), message: st.Message}}}
	allOK := true
	if !r.retryNotDue(rm, "probe", "h", st, false, &allOK) || allOK {
		t.Errorf("not held (allOK %v) right after the failure", allOK)
	}
	st.Message = "not upgrading to 1: a VM runs"
	if r.retryNotDue(rm, "probe", "h", st, false, &allOK) {
		t.Error("held for a failure that the status does not have any more")
	}
}

// The slots count from the end of the first try after a change, and what is
// Installed is taken as the try begins.
func TestRetryNotDue_CountsFromTheEndOfTheTry(t *testing.T) {
	failed := func(since time.Duration) k4allv1alpha1.ComponentStatus {
		return k4allv1alpha1.ComponentStatus{State: k4allv1alpha1.ComponentStateFailed, Message: "timed out",
			LastTransitionTime: metav1.NewTime(time.Now().Add(-since))}
	}
	rm := &k4allv1alpha1.ReleaseManifest{Spec: k4allv1alpha1.ReleaseManifestSpec{
		Components: map[string]k4allv1alpha1.ComponentSpec{"probe": {}, "crds": {}}}}
	rm.Status.Components = map[string]k4allv1alpha1.ComponentStatus{"probe": failed(0)}
	r := &ReleaseReconciler{tries: map[string]failedTry{"probe": {hash: "h", count: 1}}}
	held := func(hash string) bool {
		allOK := true
		return r.retryNotDue(rm, "probe", hash, rm.Status.Components["probe"], false, &allOK)
	}

	// The engine dates the status before it applies: this try took 40 s.
	if held("h") {
		t.Fatal("the second try waits")
	}
	rm.Status.Components["probe"] = failed(40 * time.Second)
	r.noteFailedTries(rm)
	if !held("h") {
		t.Error("not held after a try that took longer than the pause")
	}

	// crds follows probe in the same reconcile.
	triesPass(r, time.Hour)
	if held("h") {
		t.Fatal("held although its slot is long over")
	}
	rm.Status.Components["crds"] = k4allv1alpha1.ComponentStatus{State: k4allv1alpha1.ComponentStateInstalled}
	r.noteFailedTries(rm)
	if held("h") {
		t.Error("held although another component got Installed since the try began")
	}

	// Other inputs, and the same text again: Failed for an hour, but the
	// next try is 30 s away.
	rm.Status.Components["probe"] = failed(time.Hour)
	if held("other") {
		t.Fatal("held although its inputs are new")
	}
	r.noteFailedTries(rm)
	requeueNear(t, "failed with new inputs", r.failedRetry(rm, time.Now()), 30*time.Second)
}

// A failing hook is called at every reconcile. A text with another number
// each time is written once, and looked at again when it may be written.
func TestReconcile_ATextWithOtherNumbersDoesNotStartTheNextReconcile(t *testing.T) {
	probe := &postInstallProbe{}
	for n := range 5 {
		probe.errs = append(probe.errs, fmt.Errorf("read udp 10.0.0.1:4%d: i/o timeout", n))
	}
	cl := newCluster(t,
		map[string]k4allv1alpha1.ComponentSpec{"probe": {Type: "unsupported", Version: "1"}},
		map[string]k4allv1alpha1.ComponentStatus{"probe": {
			State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: "1",
			Message: hookFailedPrefix + "read udp 10.0.0.1:1: i/o timeout", LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Hour)),
		}},
	)
	cl.r.hookReg = hooks.NewRegistry(cl.c, logr.Discard())
	cl.r.hookReg.Register("probe", probe)
	cl.reconcile()
	first := cl.manifest()
	for range 3 {
		requeueNear(t, "a text that was kept", cl.reconcile().RequeueAfter, 30*time.Second)
	}
	if now := cl.manifest(); !reflect.DeepEqual(now.Status, first.Status) {
		t.Errorf("the status changed: %+v, then %+v", first.Status, now.Status)
	}
	cl.r.texts["probe"] = time.Now().Add(-time.Minute)
	cl.reconcile()
	if msg := cl.manifest().Status.Components["probe"].Message; probe.calls != 5 || !strings.HasSuffix(msg, ":44: i/o timeout") {
		t.Errorf("%d calls, message %q; want the text of the fifth", probe.calls, msg)
	}
}

// A failed hook or uninstall is tried at every reconcile. A text that
// differs by its numbers must not be the reason for the next one.
func TestKeepFailureTexts_NumbersAloneDoNotStartTheNextTry(t *testing.T) {
	status := func(state k4allv1alpha1.ComponentState, message string) k4allv1alpha1.ComponentStatus {
		return k4allv1alpha1.ComponentStatus{State: state, Message: message}
	}
	const dns = "removal failed: read udp 10.0.0.1:%d->10.96.0.10:53: i/o timeout"
	hook := func(n int) string { return hookFailedPrefix + fmt.Sprintf("try %d", n) }
	r := &ReleaseReconciler{}
	pass := func(before, after k4allv1alpha1.ComponentStatus) string {
		rm := &k4allv1alpha1.ReleaseManifest{}
		rm.Status.Components = map[string]k4allv1alpha1.ComponentStatus{"probe": after}
		r.keepFailureTexts(map[string]k4allv1alpha1.ComponentStatus{"probe": before}, rm)
		return rm.Status.Components["probe"].Message
	}
	failed, installed := k4allv1alpha1.ComponentStateFailed, k4allv1alpha1.ComponentStateInstalled
	for _, tc := range []struct {
		step, want    string
		before, after k4allv1alpha1.ComponentStatus
	}{
		{"the first new number", hook(2), status(installed, hook(1)), status(installed, hook(2))},
		{"the next one, too early", hook(2), status(installed, hook(2)), status(installed, hook(3))},
		{"an uninstall", fmt.Sprintf(dns, 1), status(failed, fmt.Sprintf(dns, 1)), status(failed, fmt.Sprintf(dns, 2))},
		{"a refused uninstall", uninstallRefusedPrefix + "port 1", status(installed, uninstallRefusedPrefix+"port 1"),
			status(installed, uninstallRefusedPrefix+"port 2")},
		{"a refused step", "not upgrading to 2: port 1", status(failed, "not upgrading to 2: port 1"), status(failed, "not upgrading to 2: port 2")},
		{"another text", "removal failed: forbidden", status(failed, fmt.Sprintf(dns, 1)), status(failed, "removal failed: forbidden")},
		{"a failure that is over", engine.InstalledMessage, status(installed, hook(3)), status(installed, engine.InstalledMessage)},
	} {
		if got := pass(tc.before, tc.after); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.step, got, tc.want)
		}
	}
	late, later := status(failed, "1 of 3 pods are ready"), status(failed, "2 of 3 pods are ready")
	later.Rollout = &k4allv1alpha1.ComponentRollout{}
	if got := pass(late, later); got != later.Message {
		t.Errorf("a late rollout says %q, want how far it is now", got)
	}
}

// A try goes on with the sources that the last one read. A force-resync does
// not: what changed behind a URL is applied.
func TestReconcile_AForceResyncReadsTheSourcesAgain(t *testing.T) {
	var value atomic.Value
	value.Store("old")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/there.yaml" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = fmt.Fprintf(w, "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: there, namespace: default}\ndata: {k: %s}\n", value.Load())
	}))
	t.Cleanup(srv.Close)
	cl := newCluster(t, map[string]k4allv1alpha1.ComponentSpec{"probe": {
		Type: k4allv1alpha1.ComponentTypeManifest, Version: "1", Sources: []string{srv.URL + "/there.yaml", srv.URL + "/refused.yaml"},
	}}, nil)
	want := func(step, want string) {
		t.Helper()
		cl.reconcile()
		cm := &corev1.ConfigMap{}
		if err := cl.c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "there"}, cm); err != nil || cm.Data["k"] != want {
			t.Errorf("%s: %q (%v), want %q", step, cm.Data["k"], err, want)
		}
	}
	want("the first try", "old")
	value.Store("new")
	want("the second try", "old")
	rm := cl.manifest()
	rm.Annotations = map[string]string{ForceResyncAnnotation: "probe"}
	if err := cl.c.Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
	cl.reconcile() // takes the annotation
	want("a force-resync", "new")
}
