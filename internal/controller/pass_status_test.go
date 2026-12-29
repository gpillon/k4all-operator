package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// slowServer serves a ConfigMap as a manifest. A request for /hang waits until
// answer is called, one for /gone gets a 404.
type slowServer struct {
	*httptest.Server
	asked  chan struct{} // one for every request of /hang
	answer func()
}

func newSlowServer(t *testing.T) *slowServer {
	t.Helper()
	asked, held := make(chan struct{}, 100), make(chan struct{})
	s := &slowServer{asked: asked, answer: sync.OnceFunc(func() { close(held) })}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/gone":
			http.NotFound(w, req)
			return
		case "/hang":
			asked <- struct{}{}
			<-held
		}
		_, _ = fmt.Fprint(w, probeConfigMap)
	}))
	t.Cleanup(func() { s.answer(); s.Close() })
	return s
}

func (s *slowServer) component(version, path string, after ...string) k4allv1alpha1.ComponentSpec {
	return k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeManifest, Version: version, Source: s.URL + path, DependsOn: after,
	}
}

// passLab is a ReleaseReconciler on envtest whose status writes are recorded.
type passLab struct {
	t *testing.T
	c client.Client
	r *ReleaseReconciler
	// written are the ReleaseManifests that status writes left, refuse makes
	// one fail.
	mu      sync.Mutex
	written []*k4allv1alpha1.ReleaseManifest
	refuse  func(n int) error
}

// newPassLab is a passLab for a release of components with that status, whose
// Ready condition is ready.
func newPassLab(t *testing.T, components map[string]k4allv1alpha1.ComponentSpec,
	status map[string]k4allv1alpha1.ComponentStatus, ready metav1.Condition) *passLab {
	t.Helper()
	cfg, s, ctx := envtestConfig(t), gateScheme(t), context.Background()
	c, err := client.NewWithWatch(cfg, client.Options{Scheme: s})
	if err != nil {
		t.Fatal(err)
	}
	l := &passLab{t: t, c: c}
	cc := &k4allv1alpha1.ClusterConfig{ObjectMeta: metav1.ObjectMeta{Name: "k4all-cluster-config"},
		Spec: k4allv1alpha1.ClusterConfigSpec{Networking: k4allv1alpha1.NetworkingConfig{CNI: k4allv1alpha1.CNIConfig{Type: "calico"}}}}
	rm := &k4allv1alpha1.ReleaseManifest{ObjectMeta: metav1.ObjectMeta{Name: "k4all"},
		Spec: k4allv1alpha1.ReleaseManifestSpec{Components: components}}
	for _, obj := range []client.Object{cc, rm} {
		if err := c.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Delete(context.Background(), obj) })
	}
	t.Cleanup(func() {
		_ = c.Delete(context.Background(), &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "upgrade-path-probe", Namespace: metav1.NamespaceDefault}})
	})
	rm.Status.Components = status
	ready.Type, ready.LastTransitionTime = "Ready", metav1.NewTime(time.Now().Add(-time.Hour))
	rm.Status.Conditions = []metav1.Condition{ready}
	if err := c.Status().Update(ctx, rm); err != nil {
		t.Fatal(err)
	}
	recorded := interceptor.NewClient(c, interceptor.Funcs{SubResourcePatch: func(
		ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption,
	) error {
		written, ok := obj.(*k4allv1alpha1.ReleaseManifest)
		if data, err := patch.Data(obj); !ok || err != nil || string(data) == "{}" {
			return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		l.written = append(l.written, nil)
		if l.refuse != nil {
			if err := l.refuse(len(l.written)); err != nil {
				return err
			}
		}
		err := c.SubResource(sub).Patch(ctx, obj, patch, opts...)
		l.written[len(l.written)-1] = written.DeepCopy()
		return err
	}})
	l.r = &ReleaseReconciler{Client: recorded, Scheme: s, RestConfig: cfg, Log: logr.Discard()}
	return l
}

func (l *passLab) hook(name string, hook hooks.Hook) {
	if l.r.hookReg == nil {
		l.r.hookReg = hooks.NewRegistry(l.c, logr.Discard())
	}
	l.r.hookReg.Register(name, hook)
}

func (l *passLab) release() *k4allv1alpha1.ReleaseManifest {
	l.t.Helper()
	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: "k4all"}, rm); err != nil {
		l.t.Fatal(err)
	}
	return rm
}

func (l *passLab) change(with func(*k4allv1alpha1.ReleaseManifest)) {
	l.t.Helper()
	rm := l.release()
	with(rm)
	if err := l.c.Update(context.Background(), rm); err != nil {
		l.t.Fatal(err)
	}
}

func (l *passLab) reconcile() error {
	_, err := l.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "k4all"}})
	return err
}

// pass runs one reconcile and returns the statuses that it wrote.
func (l *passLab) pass() []*k4allv1alpha1.ReleaseManifest {
	l.t.Helper()
	l.written = nil
	if err := l.reconcile(); err != nil {
		l.t.Fatal(err)
	}
	return l.written
}

// whileHanging starts a reconcile, runs look when s was asked for /hang, then
// lets s answer and waits for the end of the reconcile.
func (l *passLab) whileHanging(s *slowServer, look func()) {
	l.t.Helper()
	done := make(chan error, 1)
	go func() { done <- l.reconcile() }()
	select {
	case <-s.asked:
	case err := <-done:
		l.t.Fatalf("the reconcile ended (%v) and asked for nothing", err)
	case <-time.After(time.Minute):
		l.t.Fatal("nothing was asked for")
	}
	look()
	s.answer()
	if err := <-done; err != nil {
		l.t.Fatal(err)
	}
}

func passReady(rm *k4allv1alpha1.ReleaseManifest) metav1.Condition {
	if c := meta.FindStatusCondition(rm.Status.Conditions, "Ready"); c != nil {
		return *c
	}
	return metav1.Condition{}
}

func (l *passLab) wantReady(rm *k4allv1alpha1.ReleaseManifest, status metav1.ConditionStatus, reason string, says ...string) {
	l.t.Helper()
	ready := passReady(rm)
	if ready.Status != status || ready.Reason != reason {
		l.t.Errorf("Ready is %s %s (%s), want %s %s", ready.Status, ready.Reason, ready.Message, status, reason)
	}
	for _, text := range says {
		if !strings.Contains(ready.Message, text) {
			l.t.Errorf("Ready says %q, not %q", ready.Message, text)
		}
	}
}

func (l *passLab) wantComponent(rm *k4allv1alpha1.ReleaseManifest, name string, state k4allv1alpha1.ComponentState, says ...string) {
	l.t.Helper()
	st := rm.Status.Components[name]
	if st.State != state {
		l.t.Errorf("%s is %s (%s), want %s", name, st.State, st.Message, state)
	}
	for _, text := range says {
		if !strings.Contains(st.Message, text) {
			l.t.Errorf("%s says %q, not %q", name, st.Message, text)
		}
	}
}

// allReady is the Ready condition of the end of a pass on generation 1.
func allReady() metav1.Condition {
	return metav1.Condition{Status: metav1.ConditionTrue, Reason: "AllComponentsReconciled",
		Message: "2/2 components installed", ObservedGeneration: 1}
}

// The status of gpillon/k4all-operator#270: components that cannot be
// downloaded, and a Ready that stayed True until the last of them had failed.
func TestStatusDuringAPass_SaysWhatIsInWorkAndWhatFailed(t *testing.T) {
	s := newSlowServer(t)
	l := newPassLab(t, map[string]k4allv1alpha1.ComponentSpec{
		"first": s.component("v2", "/gone"), "second": s.component("v2", "/hang", "first"),
		"third": s.component("v2", "/ok", "second"),
	}, map[string]k4allv1alpha1.ComponentStatus{
		"first": installedAt("v1"), "second": installedAt("v1"), "third": installedAt("v1"),
	}, allReady())

	var since metav1.Time
	l.whileHanging(s, func() {
		rm := l.release()
		l.wantReady(rm, metav1.ConditionFalse, componentsInWorkReason, "second (downloads v2 from ", "failed (see their status): first")
		l.wantComponent(rm, "first", k4allv1alpha1.ComponentStateFailed, "/gone")
		l.wantComponent(rm, "second", k4allv1alpha1.ComponentStateInstalling, inWorkPrefix+"downloads v2 from "+strings.TrimPrefix(s.URL, "http://"))
		l.wantComponent(rm, "third", k4allv1alpha1.ComponentStateInstalled)
		if got := rm.Status.Components["second"].InstalledVersion; got != "v1" {
			t.Errorf("second runs %q during its upgrade, want v1", got)
		}
		since = passReady(rm).LastTransitionTime
		time.Sleep(1100 * time.Millisecond) // the times are of whole seconds
	})

	rm := l.release()
	l.wantReady(rm, metav1.ConditionFalse, componentsFailedReason)
	l.wantComponent(rm, "first", k4allv1alpha1.ComponentStateFailed, "/gone")
	for _, name := range []string{"second", "third"} {
		l.wantComponent(rm, name, k4allv1alpha1.ComponentStateInstalled, engine.InstalledMessage)
		if st := rm.Status.Components[name]; st.InstalledVersion != "v2" || st.AppliedHash == applyAgainHash || st.AppliedHash == "" {
			t.Errorf("%s ends as %+v", name, st)
		}
	}
	if got := passReady(rm).LastTransitionTime; !got.Equal(&since) {
		t.Errorf("Ready is False since %s, and said %s during the pass", got, since)
	}
	// The start of each component, the failure of the first, and the end.
	if n := len(l.written); n != 5 {
		t.Errorf("%d writes of the status for 3 components, want 5", n)
	}
}

// quietHook notes the Ready condition that is stored when its component is
// looked at.
type quietHook struct {
	hooks.BaseHook
	look func()
}

func (h *quietHook) Sync(context.Context, k4allv1alpha1.ComponentSpec, k4allv1alpha1.ClusterConfigSpec) (time.Duration, error) {
	h.look()
	return 0, nil
}

func TestStatusDuringAPass_ReadyOfAnOlderSpecEndsAtOnce(t *testing.T) {
	l := newPassLab(t, map[string]k4allv1alpha1.ComponentSpec{"probe": manifestProbe("v1")},
		map[string]k4allv1alpha1.ComponentStatus{"probe": installedAt("v1")}, allReady())
	var during metav1.Condition
	l.hook("probe", &quietHook{look: func() { during = passReady(l.release()) }})
	l.pass() // records the applied hash

	if wrote := l.pass(); len(wrote) != 0 || during.Status != metav1.ConditionTrue {
		t.Fatalf("a pass with nothing to do wrote %d times, and Ready was %s meanwhile", len(wrote), during.Status)
	}
	l.change(func(rm *k4allv1alpha1.ReleaseManifest) { rm.Spec.OSImage.ImageTag = "v9.9.9" })
	l.pass()
	if during.Status != metav1.ConditionFalse || during.Reason != componentsInWorkReason || during.ObservedGeneration != 2 {
		t.Errorf("Ready was %+v while the components of the changed release were looked at", during)
	}
	rm := l.release()
	l.wantReady(rm, metav1.ConditionTrue, "AllComponentsReconciled")
	if got := passReady(rm).ObservedGeneration; got != 2 {
		t.Errorf("Ready is of generation %d, want 2", got)
	}
	if wrote := l.pass(); len(wrote) != 0 {
		t.Errorf("the pass after it wrote %d times", len(wrote))
	}
}

// A component that is tried again from the same inputs stays Failed, with its
// text, and the try writes nothing. Other inputs are other work.
func TestStatusDuringAPass_ARetryDoesNotHideTheFailure(t *testing.T) {
	s := newSlowServer(t)
	l := newPassLab(t, map[string]k4allv1alpha1.ComponentSpec{"probe": s.component("v1", "/gone")}, nil, allReady())
	l.pass()
	failed := l.release()
	l.wantComponent(failed, "probe", k4allv1alpha1.ComponentStateFailed, "/gone")

	for range 3 {
		l.r.tries = nil // the next try is due
		if wrote := l.pass(); len(wrote) != 0 {
			t.Fatalf("a retry that failed as before wrote %d times, first %+v", len(wrote), wrote[0].Status)
		}
	}
	// So does the first try of a new operator, which knows no try before.
	l.r = &ReleaseReconciler{Client: l.r.Client, Scheme: l.r.Scheme, RestConfig: l.r.RestConfig, Log: logr.Discard()}
	if wrote := l.pass(); len(wrote) != 0 {
		t.Fatalf("the first try of a new operator wrote %d times", len(wrote))
	}

	l.change(func(rm *k4allv1alpha1.ReleaseManifest) { rm.Spec.Components["probe"] = s.component("v1", "/hang") })
	l.whileHanging(s, func() {
		rm := l.release()
		l.wantReady(rm, metav1.ConditionFalse, componentsInWorkReason, "probe (downloads v1 from")
		l.wantComponent(rm, "probe", k4allv1alpha1.ComponentStateInstalling, "the last try failed: ", "/gone")
	})
	l.wantComponent(l.release(), "probe", k4allv1alpha1.ComponentStateInstalled)
}

// The text of a failure that a retry of the same inputs changes is written
// before the next component, and the retry that hangs leaves the first text.
func TestStatusDuringAPass_ARetryThatHangsLeavesTheFailure(t *testing.T) {
	s := newSlowServer(t)
	l := newPassLab(t, map[string]k4allv1alpha1.ComponentSpec{"probe": s.component("v1", "/hang")},
		map[string]k4allv1alpha1.ComponentStatus{"probe": {
			State: k4allv1alpha1.ComponentStateFailed, Message: "no route to host", LastTransitionTime: metav1.Now(),
		}}, metav1.Condition{Status: metav1.ConditionFalse, Reason: componentsFailedReason, ObservedGeneration: 1})
	l.whileHanging(s, func() {
		rm := l.release()
		l.wantReady(rm, metav1.ConditionFalse, componentsFailedReason)
		l.wantComponent(rm, "probe", k4allv1alpha1.ComponentStateFailed, "no route to host")
	})
	l.wantComponent(l.release(), "probe", k4allv1alpha1.ComponentStateInstalled)
}

// A component whose values wait on the cluster is asked every ten seconds:
// only the first of these passes writes.
func TestStatusDuringAPass_AWaitIsWrittenOnce(t *testing.T) {
	l := newPassLab(t, map[string]k4allv1alpha1.ComponentSpec{"probe": manifestProbe("v1")}, nil, allReady())
	l.hook("probe", &valuesProbe{err: hooks.Waiting{Reason: "node n1 has not said its CPU level"}})
	if wrote := l.pass(); len(wrote) != 2 {
		t.Errorf("the first pass wrote %d times, want 2: the start and the wait", len(wrote))
	}
	l.wantComponent(l.release(), "probe", k4allv1alpha1.ComponentStatePending, "CPU level")
	for range 3 {
		if wrote := l.pass(); len(wrote) != 0 {
			t.Fatalf("a pass that still waits wrote %d times", len(wrote))
		}
	}
}

// Writes that fail during the pass stop nothing, and its end says all.
func TestStatusDuringAPass_AFailedWriteStopsNothing(t *testing.T) {
	s := newSlowServer(t)
	components := map[string]k4allv1alpha1.ComponentSpec{
		"first": s.component("v2", "/gone"), "second": s.component("v2", "/ok", "first"),
	}
	for name, refuse := range map[string]func(int) error{
		"the first":           func(n int) error { return errorIf(n == 1) },
		"all before the last": func(n int) error { return errorIf(n <= 3) },
	} {
		t.Run(name, func(t *testing.T) {
			l := newPassLab(t, components, map[string]k4allv1alpha1.ComponentStatus{
				"first": installedAt("v1"), "second": installedAt("v1")}, allReady())
			l.refuse = refuse
			if n := len(l.pass()); n != 4 {
				t.Errorf("%d writes were tried, want 4", n)
			}
			rm := l.release()
			l.wantReady(rm, metav1.ConditionFalse, componentsFailedReason)
			l.wantComponent(rm, "first", k4allv1alpha1.ComponentStateFailed, "/gone")
			l.wantComponent(rm, "second", k4allv1alpha1.ComponentStateInstalled, engine.InstalledMessage)
		})
	}
}

func errorIf(refused bool) error {
	if refused {
		return errors.New("the API server is away")
	}
	return nil
}

// behind is a client whose cache has the ReleaseManifest as it was when the
// pass began.
type behind struct {
	client.Client
	rm *k4allv1alpha1.ReleaseManifest
}

func (b *behind) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if rm, ok := obj.(*k4allv1alpha1.ReleaseManifest); ok {
		b.rm.DeepCopyInto(rm)
		return nil
	}
	return b.Client.Get(ctx, key, obj, opts...)
}

// The component ends as it began, but for its hash: a patch against the cached
// status would leave Ready False, and the component in work.
func TestStatusDuringAPass_TheEndDoesNotTrustTheCache(t *testing.T) {
	before := installedAt("v1")
	before.Message, before.AppliedHash = engine.InstalledMessage, "of other inputs"
	ready := allReady()
	ready.Message = "1/1 components installed"
	l := newPassLab(t, map[string]k4allv1alpha1.ComponentSpec{"probe": manifestProbe("v1")},
		map[string]k4allv1alpha1.ComponentStatus{"probe": before}, ready)
	l.r.APIReader = l.c
	l.r.Client = &behind{Client: l.r.Client, rm: l.release()}
	if n := len(l.pass()); n != 2 {
		t.Errorf("%d writes, want 2", n)
	}
	rm := l.release()
	l.wantReady(rm, metav1.ConditionTrue, "AllComponentsReconciled")
	l.wantComponent(rm, "probe", k4allv1alpha1.ComponentStateInstalled, engine.InstalledMessage)
}

// An operator that stopped during a pass left a component in work: the next
// one applies it, also from the inputs it had before, and takes the step of
// its path that was not seen rolled out.
func TestStatusDuringAPass_TheNextOperatorGoesOn(t *testing.T) {
	spec := manifestProbe("v3", func(s *k4allv1alpha1.ComponentSpec) {
		s.UpgradePath = []k4allv1alpha1.UpgradeStep{{Version: "v2"}}
	})
	atStep := installedAt("v2")
	atStep.State, atStep.AppliedHash = k4allv1alpha1.ComponentStateUpgrading, "of other inputs"
	atStep.Rollout = &k4allv1alpha1.ComponentRollout{Since: metav1.Now(), Workloads: []k4allv1alpha1.WorkloadReference{
		{Kind: "Deployment", Namespace: "default", Name: "web"}}}
	for name, tc := range map[string]struct {
		spec    k4allv1alpha1.ComponentSpec
		status  k4allv1alpha1.ComponentStatus
		applies string
	}{
		"an upgrade":              {manifestProbe("v2"), installedAt("v1"), "v2"},
		"a first install":         {manifestProbe("v2"), k4allv1alpha1.ComponentStatus{}, "v2"},
		"a step that was awaited": {spec, atStep, "v2"},
		"a path":                  {spec, installedAt("v1"), "v2"},
	} {
		t.Run(name, func(t *testing.T) {
			l := newPassLab(t, map[string]k4allv1alpha1.ComponentSpec{"probe": tc.spec},
				map[string]k4allv1alpha1.ComponentStatus{"probe": tc.status}, allReady())
			l.refuse = func(n int) error { return errorIf(n > 1) } // it stopped after the first write
			if err := l.reconcile(); err == nil {
				t.Fatal("the pass wrote its end")
			}
			rm := l.release()
			st := rm.Status.Components["probe"]
			if !inWork(st) || !duringPass(rm) || st.InstalledVersion != tc.status.InstalledVersion {
				t.Fatalf("the operator left %+v", st)
			}
			l.refuse = nil
			l.r = &ReleaseReconciler{Client: l.r.Client, Scheme: l.r.Scheme, RestConfig: l.r.RestConfig, Log: logr.Discard()}
			l.pass()
			rm = l.release()
			if st = rm.Status.Components["probe"]; st.InstalledVersion != tc.applies || inWork(st) || duringPass(rm) {
				t.Errorf("the next operator has it as %+v", st)
			}
		})
	}
}

// The inputs of a component go back to what they were after an operator stopped
// while it applied others: it is applied again, though its hash was the one of
// these inputs, and its rollout is still to be seen.
func TestStatusDuringAPass_InputsThatGoBackAreApplied(t *testing.T) {
	l := newPassLab(t, map[string]k4allv1alpha1.ComponentSpec{"probe": manifestProbe("v1")}, nil, allReady())
	l.pass()
	rm := l.release()
	st := rm.Status.Components["probe"]
	st.State = k4allv1alpha1.ComponentStateInstalling
	st.Rollout = &k4allv1alpha1.ComponentRollout{Since: metav1.Now(), Workloads: []k4allv1alpha1.WorkloadReference{
		{Kind: "Deployment", Namespace: "default", Name: "web"}}}
	rm.Status.Components["probe"] = st
	if err := l.c.Status().Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
	l.pass()
	l.wantComponent(l.release(), "probe", k4allv1alpha1.ComponentStateInstalling, workloadsWaitingPrefix)

	l.change(func(rm *k4allv1alpha1.ReleaseManifest) { rm.Spec.Components["probe"] = manifestProbe("v2") })
	l.written, l.refuse = nil, func(n int) error { return errorIf(n > 1) }
	if err := l.reconcile(); err == nil {
		t.Fatal("the pass wrote its end")
	}
	l.refuse = nil
	l.change(func(rm *k4allv1alpha1.ReleaseManifest) { rm.Spec.Components["probe"] = manifestProbe("v1") })
	l.pass()
	l.wantComponent(l.release(), "probe", k4allv1alpha1.ComponentStateInstalled, engine.InstalledMessage)
}

// What a pass writes before its end starts no reconcile; everything else about
// the ReleaseManifest does, during a pass too.
func TestStatusDuringAPass_StartsNoReconcile(t *testing.T) {
	quiet := manifestProbe("v1")
	c, counting, _ := releaseOnManagerWith(t, map[string]k4allv1alpha1.ComponentSpec{"probe": quiet}, nil, nil)
	ctx := context.Background()
	before := counting.settled(t)
	write := func(change func(*k4allv1alpha1.ReleaseManifest), status bool) {
		t.Helper()
		rm := &k4allv1alpha1.ReleaseManifest{}
		if err := c.Get(ctx, types.NamespacedName{Name: "k4all"}, rm); err != nil {
			t.Fatal(err)
		}
		change(rm)
		err := error(nil)
		if status {
			err = c.Status().Update(ctx, rm)
		} else {
			err = c.Update(ctx, rm)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	write(func(rm *k4allv1alpha1.ReleaseManifest) {
		engine.SetReadyCondition(rm, metav1.ConditionFalse, componentsInWorkReason, inWorkPrefix+"probe (applies v1)")
	}, true)
	if after := counting.settled(t); after != before {
		t.Fatalf("%d reads of the ReleaseManifest after a write during a pass, want no reconcile", after-before)
	}
	write(func(rm *k4allv1alpha1.ReleaseManifest) { rm.Annotations = map[string]string{"a": "b"} }, false)
	if after := counting.settled(t); after == before {
		t.Fatal("no reconcile after an annotation that came during a pass")
	}
	old := &k4allv1alpha1.ReleaseManifest{ObjectMeta: metav1.ObjectMeta{Generation: 1}}
	engine.SetReadyCondition(old, metav1.ConditionFalse, componentsInWorkReason, inWorkPrefix+"probe")
	edited := old.DeepCopy()
	edited.Generation = 2
	if !notDuringPass.Update(event.UpdateEvent{ObjectOld: old, ObjectNew: edited}) {
		t.Error("a spec that changes during a pass starts no reconcile")
	}
}

// The passes of a release with a component that fails end: one works, the
// status of its end starts the second, and nothing starts more until a try is
// due (30 s).
func TestStatusDuringAPass_DoesNotLoop(t *testing.T) {
	s := newSlowServer(t)
	passes := 0
	l := &quietHook{look: func() { passes++ }}
	c, counting, _ := releaseOnManagerWith(t, map[string]k4allv1alpha1.ComponentSpec{
		"quiet": manifestProbe("v1"), "first": s.component("v1", "/gone", "quiet"), "second": s.component("v1", "/hang", "first"),
	}, nil, func(c client.Client, r *ReleaseReconciler) {
		r.hookReg = hooks.NewRegistry(c, logr.Discard())
		r.hookReg.Register("quiet", l)
	})
	<-s.asked
	if passes != 1 {
		t.Errorf("%d passes while the first one hangs", passes)
	}
	s.answer()
	counting.settled(t)
	if passes > 3 {
		t.Errorf("%d passes for one change", passes)
	}
	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "k4all"}, rm); err != nil {
		t.Fatal(err)
	}
	if duringPass(rm) || rm.Status.Components["second"].State != k4allv1alpha1.ComponentStateInstalled {
		t.Errorf("it settles as %+v", rm.Status)
	}
}

// The first pass after a node upgrade, and one with components held for the
// CNI: k4all-upgrade and the ClusterUpgrade wait for the end of either by the
// reason of Ready, which so stays until then.
func TestStatusDuringAPass_KeepsTheReasonsOthersWaitFor(t *testing.T) {
	s := newSlowServer(t)
	l := newPassLab(t, map[string]k4allv1alpha1.ComponentSpec{"probe": s.component("v2", "/hang")},
		map[string]k4allv1alpha1.ComponentStatus{"probe": installedAt("v1")},
		metav1.Condition{Status: metav1.ConditionFalse, Reason: pausedReason, Message: "node upgrade in progress: n1", ObservedGeneration: 1})
	l.whileHanging(s, func() {
		l.wantReady(l.release(), metav1.ConditionFalse, pausedReason, "the node upgrade is over; in work: probe")
		in := clusterupgrade.Input{}
		if err := (&ClusterUpgradeReconciler{Client: l.c}).manifestState(context.Background(), &in); err != nil {
			t.Fatal(err)
		}
		if !in.ManifestPaused || len(in.Components) != 1 || in.Components[0].State != k4allv1alpha1.ComponentStateInstalling {
			t.Errorf("the ClusterUpgrade reads %+v", in)
		}
	})
	l.wantReady(l.release(), metav1.ConditionTrue, "AllComponentsReconciled")

	p := &passStatus{rm: &k4allv1alpha1.ReleaseManifest{}}
	reason, message := p.ready(&k4allv1alpha1.ReleaseManifest{Status: k4allv1alpha1.ReleaseManifestStatus{
		Components: map[string]k4allv1alpha1.ComponentStatus{"metallb": {Message: cniHeldPrefix + "two CNIs"}},
	}}, inWorkPrefix+"probe")
	if reason != clusterupgrade.ManifestHeldReason || !strings.HasPrefix(message, heldMessage([]string{"metallb"})) {
		t.Errorf("with a held component Ready is %s: %s", reason, message)
	}
}

// Every other status written during a pass reads as "not settled" to the
// ClusterUpgrade, and none of them has all components Installed: k4all-upgrade
// would end its sync there.
func TestStatusDuringAPass_NeverLooksLikeItsEnd(t *testing.T) {
	s := newSlowServer(t)
	l := newPassLab(t, map[string]k4allv1alpha1.ComponentSpec{
		"first": s.component("v2", "/ok"), "second": s.component("v1", "/ok", "first"),
	}, map[string]k4allv1alpha1.ComponentStatus{
		"first": installedAt("v1"),
		// The same version from other values.
		"second": {State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: "v1", AppliedHash: "of other values", LastTransitionTime: metav1.Now()},
	}, metav1.Condition{Status: metav1.ConditionFalse, Reason: componentsUpgradingReason, ObservedGeneration: 1})
	wrote := l.pass()
	if len(wrote) != 3 {
		t.Fatalf("%d writes, want 3", len(wrote))
	}
	for i, rm := range wrote[:2] {
		if !clusterupgrade.ManifestUnsettled(passReady(rm).Reason) {
			t.Errorf("write %d: the ClusterUpgrade takes the reason %s as settled", i, passReady(rm).Reason)
		}
		if !slices.ContainsFunc([]string{"first", "second"}, func(name string) bool { return inWork(rm.Status.Components[name]) }) {
			t.Errorf("write %d has nothing in work: %+v", i, rm.Status.Components)
		}
	}
	l.wantComponent(wrote[1], "first", k4allv1alpha1.ComponentStateInstalled, engine.InstalledMessage)
	if got := wrote[1].Status.Components["first"].InstalledVersion; got != "v2" {
		t.Errorf("the second write has first at %s, want v2", got)
	}
}

// k4all-metadata that is applied again goes on serving: its Secrets stay.
func TestStatusDuringAPass_TheMetadataServiceStays(t *testing.T) {
	spec := k4allv1alpha1.ClusterConfigSpec{}
	spec.Features.Virt.Metadata = &k4allv1alpha1.MetadataSettings{Enabled: true}
	for version, want := range map[string]bool{"v1": true, "": false} {
		rm := &k4allv1alpha1.ReleaseManifest{Status: k4allv1alpha1.ReleaseManifestStatus{
			Components: map[string]k4allv1alpha1.ComponentStatus{hooks.MetadataComponent: {
				State: k4allv1alpha1.ComponentStateInstalling, Message: inWorkPrefix + "applies v2", InstalledVersion: version,
			}}}}
		if got := metadataSettings(spec, rm).Enabled; got != want {
			t.Errorf("in work over version %q the service is on: %t, want %t", version, got, want)
		}
	}
}

// What is to be deleted is read from the manifests of the component: a server
// that does not answer holds an uninstall too. The components keep their status
// meanwhile, and one that stays because of it says so without a write per try.
func TestStatusDuringAPass_SaysWhatIsUninstalled(t *testing.T) {
	for name, out := range map[string]struct {
		change func(*k4allv1alpha1.ComponentSpec)
		gone   k4allv1alpha1.ComponentState
	}{
		"its feature is off": {gone: k4allv1alpha1.ComponentStateSkipped,
			change: func(c *k4allv1alpha1.ComponentSpec) { c.FeatureGate = engine.FeatureRook }},
		"it is Removed": {gone: k4allv1alpha1.ComponentStateRemoved,
			change: func(c *k4allv1alpha1.ComponentSpec) { c.Management = k4allv1alpha1.ComponentManagementRemoved }},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSlowServer(t)
			l := newPassLab(t, map[string]k4allv1alpha1.ComponentSpec{
				"first": s.component("v1", "/first"), "second": s.component("v1", "/second")}, nil, allReady())
			l.pass()
			l.wantReady(l.release(), metav1.ConditionTrue, "AllComponentsReconciled")

			// A manifest that cannot be read: the uninstall is tried again.
			leave := func(path string) {
				l.change(func(rm *k4allv1alpha1.ReleaseManifest) {
					second := s.component("v1", path)
					out.change(&second)
					rm.Spec.Components["second"] = second
				})
				l.r.engine = nil // it keeps the manifests that it applied
			}
			leave("/gone")
			wrote := l.pass()
			if !slices.ContainsFunc(wrote, func(rm *k4allv1alpha1.ReleaseManifest) bool {
				return passReady(rm).Message == "in work: uninstalls second"
			}) {
				t.Errorf("the start of the uninstall is not in the %d statuses written", len(wrote))
			}
			if ready := passReady(l.release()); ready.Status != metav1.ConditionFalse || strings.Contains(ready.Message, inWorkPrefix) {
				t.Errorf("after the uninstall that failed Ready is %s: %s", ready.Status, ready.Message)
			}
			for range 3 {
				l.r.tries = nil
				if wrote := l.pass(); len(wrote) != 0 {
					t.Fatalf("an uninstall that failed as before wrote %d times, first %+v", len(wrote), wrote[0].Status)
				}
			}

			l.change(func(rm *k4allv1alpha1.ReleaseManifest) { rm.Spec.Components["second"] = s.component("v1", "/second") })
			l.pass()
			l.wantReady(l.release(), metav1.ConditionTrue, "AllComponentsReconciled")

			leave("/hang")
			l.whileHanging(s, func() {
				rm := l.release()
				l.wantReady(rm, metav1.ConditionFalse, componentsInWorkReason, "in work: uninstalls second")
				l.wantComponent(rm, "second", k4allv1alpha1.ComponentStateInstalled)
			})
			l.wantReady(l.release(), metav1.ConditionTrue, "AllComponentsReconciled")
			l.wantComponent(l.release(), "second", out.gone)
			if wrote := l.pass(); len(wrote) != 0 {
				t.Errorf("a pass with nothing to uninstall wrote %d times", len(wrote))
			}
		})
	}
}

func TestWorkText(t *testing.T) {
	for want, spec := range map[string]k4allv1alpha1.ComponentSpec{
		"applies 1.2.0": {Version: "1.2.0", InlineManifests: []string{"a"}},
		"downloads 1.2.0 from charts.example.org and applies it": {
			Version: "1.2.0", Type: k4allv1alpha1.ComponentTypeHelm, Repo: "https://user:secret@charts.example.org/stable"},
		"downloads 1.2.0 from quay.io and applies it": {
			Version: "1.2.0", Type: k4allv1alpha1.ComponentTypeHelmOCI, Repo: "quay.io/cilium/charts/cilium"},
		"downloads 1.1.0 (a step towards 1.2.0) from a.example.org, b.example.org and applies it": {
			Version: "1.1.0", Type: k4allv1alpha1.ComponentTypeManifest,
			Sources: []string{"https://a.example.org/{{ version }}/crds.yaml", "https://a.example.org/x", "https://b.example.org/y"}},
		// The version URL is asked only for a version that is not pinned.
		"downloads 1.2.1 (a step towards 1.2.0) from b.example.org and applies it": {
			Version: "1.2.1", VersionURL: "https://a.example.org/releases", Source: "https://b.example.org/y"},
		"downloads latest (a step towards 1.2.0) from a.example.org, b.example.org and applies it": {
			Version: "latest", VersionURL: "https://a.example.org/releases", Source: "https://b.example.org/y"},
	} {
		if got := workText(spec, "1.2.0"); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
