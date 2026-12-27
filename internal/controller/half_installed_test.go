package controller

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// leftEvents counts the Events that say what a component left.
func leftEvents(recorder *events.FakeRecorder) int {
	said := 0
	for len(recorder.Events) > 0 {
		if strings.Contains(<-recorder.Events, leftoversReason) {
			said++
		}
	}
	return said
}

// k4all-operator#252: a first install fails half way, and its feature is
// turned off. The component said Skipped, and nobody was told of what stays.
// It names what the operator applied, and deletes nothing.
func TestReconcile_AHalfInstalledComponentNamesWhatStays(t *testing.T) {
	const persons = "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: a-persons, namespace: default}\ndata: {k: v}\n"
	object := func(name string) *corev1.ConfigMap {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Data: map[string]string{"k": "v"}}
	}
	ctx := context.Background()
	for _, state := range []k4allv1alpha1.ComponentState{
		k4allv1alpha1.ComponentStateFailed, k4allv1alpha1.ComponentStatePending, k4allv1alpha1.ComponentStateInstalling,
	} {
		t.Run(string(state), func(t *testing.T) {
			url := goneSource(t)
			cl := newCluster(t, map[string]k4allv1alpha1.ComponentSpec{"probe": {
				Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1",
				Sources: []string{url + "/there.yaml", url + "/gone.yaml"}, InlineManifests: []string{persons},
			}}, nil)
			recorder := events.NewFakeRecorder(20)
			cl.r.Recorder = recorder
			if err := cl.c.Create(ctx, object("a-persons")); err != nil {
				t.Fatal(err)
			}
			cl.reconcile()
			if err := cl.c.Get(ctx, client.ObjectKeyFromObject(object("restored")), object("restored")); err != nil || cl.state("probe") != k4allv1alpha1.ComponentStateFailed {
				t.Fatalf("%s, the object of its first source: %v; want it Failed with a part of it in the cluster", cl.state("probe"), err)
			}
			rm := cl.manifest()
			st := rm.Status.Components["probe"]
			st.State = state // it waits for something, or the operator stopped
			rm.Status.Components["probe"] = st
			if err := cl.c.Status().Update(ctx, rm); err != nil {
				t.Fatal(err)
			}
			cl.updateSpec("probe", func(s *k4allv1alpha1.ComponentSpec) { s.FeatureGate = gateOff })
			for range 2 {
				cl.reconcile()
				st = cl.manifest().Status.Components["probe"]
				if st.State != k4allv1alpha1.ComponentStateSkipped || !strings.HasPrefix(st.Message, skippedMessage) ||
					!strings.Contains(st.Message, "ConfigMap default/restored (there can be more: ") || strings.Contains(st.Message, "a-persons") {
					t.Errorf("%s (%s), want it Skipped, with the object that stays", st.State, st.Message)
				}
			}
			if said := leftEvents(recorder); said != 1 {
				t.Errorf("%d Events say what stays, want 1", said)
			}
			for _, name := range []string{"restored", "a-persons"} {
				if err := cl.c.Get(ctx, client.ObjectKeyFromObject(object(name)), object(name)); err != nil {
					t.Errorf("%s: %v, want it kept", name, err)
				}
			}
		})
	}
}

// What stays is looked at again after a time: the message goes when a person has
// deleted it, and a source that did not answer is asked again. A Namespace is
// not named, as another component can run in it.
func TestReconcile_WhatStaysIsLookedAtAgain(t *testing.T) {
	const space = "apiVersion: v1\nkind: Namespace\nmetadata: {name: shared-by-two, labels: {a: b}}\n"
	ctx := context.Background()
	answers := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !answers {
			w.WriteHeader(http.StatusForbidden) // the engine waits and asks again after a 5xx
			return
		}
		_, _ = w.Write([]byte(unmanagedObject))
	}))
	t.Cleanup(srv.Close)
	cl := newCluster(t, map[string]k4allv1alpha1.ComponentSpec{"probe": {
		Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1",
		Sources: []string{srv.URL + "/there.yaml", goneSource(t) + "/gone.yaml"}, InlineManifests: []string{space},
	}}, nil)
	recorder := events.NewFakeRecorder(20)
	cl.r.Recorder = recorder
	cl.reconcile()
	cl.updateSpec("probe", func(s *k4allv1alpha1.ComponentSpec) { s.FeatureGate, s.Sources = gateOff, s.Sources[:1] })
	answers = false
	look := func(after time.Duration, want string) {
		t.Helper()
		if last, asked := cl.r.leftoversAsked["probe"]; asked {
			cl.r.leftoversAsked["probe"] = last.Add(-after)
		}
		cl.reconcile()
		st := cl.manifest().Status.Components["probe"]
		if st.State != k4allv1alpha1.ComponentStateSkipped || !strings.HasPrefix(st.Message, skippedMessage+want) ||
			(want == "" && st.Message != skippedMessage) || strings.Contains(st.Message, "Namespace") {
			t.Errorf("%s (%s), want it Skipped with %q", st.State, st.Message, want)
		}
	}
	const stays = "; its install had failed half way, and this stays in the cluster: ConfigMap default/restored. "
	look(0, "; it was never installed whole, and whether a part of it is in the cluster is not known: ")
	answers = true
	look(leftoversAgain/2, "; it was never installed whole, ")
	look(leftoversAgain, stays)
	look(2*leftoversAgain, stays)
	if said := leftEvents(recorder); said != 1 {
		t.Errorf("%d Events say what stays, want 1", said)
	}
	if err := cl.c.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "restored", Namespace: "default"}}); err != nil {
		t.Fatal(err)
	}
	look(0, stays)
	look(leftoversAgain, "")
	if last := cl.r.leftoversAsked["probe"]; time.Since(last) > time.Minute {
		t.Errorf("the last look was at %s", last)
	}
}

// Whatever cannot be read, a component that never was installed can be turned
// off: it is Skipped at once, and says that it does not know.
func TestReconcile_AComponentThatNeverCameIsSkipped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	t.Cleanup(srv.Close)
	there := goneSource(t) + "/there.yaml"
	for name, tc := range map[string]struct {
		source string
		get    error
		says   string
	}{
		"a source does not come":      {source: srv.URL + "/probe.yaml", says: "HTTP 403"},
		"the cluster does not answer": {source: there, get: errors.New("no answer"), says: "no answer"},
	} {
		t.Run(name, func(t *testing.T) {
			cl := newCluster(t, map[string]k4allv1alpha1.ComponentSpec{"probe": {
				Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1", Source: tc.source, FeatureGate: gateOff,
			}}, map[string]k4allv1alpha1.ComponentStatus{"probe": {State: k4allv1alpha1.ComponentStateFailed}})
			recorder := events.NewFakeRecorder(20)
			cl.r.Recorder = recorder
			cl.r.Client = interceptor.NewClient(cl.c.(client.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if key.Name == "restored" && tc.get != nil {
						return tc.get
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			cl.reconcile()
			st := cl.manifest().Status.Components["probe"]
			if st.State != k4allv1alpha1.ComponentStateSkipped || !strings.Contains(st.Message, "is not known: ") || !strings.Contains(st.Message, tc.says) {
				t.Errorf("%s (%s), want it Skipped with the reason %q", st.State, st.Message, tc.says)
			}
			if said := leftEvents(recorder); said != 0 {
				t.Errorf("%d Events say that something stays", said)
			}
		})
	}
}

// A place of the manifests that hangs does not keep the reads of the cluster
// from an answer, and takes the time of one component for all of them.
func TestLeftBehind_ASourceThatHangs(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	cl := newCluster(t, nil, nil)
	spec := k4allv1alpha1.ComponentSpec{Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1",
		Source: srv.URL + "/hangs.yaml", InlineManifests: []string{unmanagedObject}}
	if err := cl.c.Create(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "restored", Namespace: "default"}}); err != nil {
		t.Fatal(err)
	}
	e := engine.New(cl.c, nil, logr.Discard(), "")
	started := time.Now()
	left, unknown := e.LeftBehind(context.Background(), "probe", spec, started.Add(200*time.Millisecond))
	if len(left) != 1 || unknown == nil {
		t.Errorf("found %v, not known: %v; want the object of the other manifest, and why there can be more", left, unknown)
	}
	if left, unknown := e.LeftBehind(context.Background(), "probe", spec, started); len(left) != 1 || unknown == nil {
		t.Errorf("with no time left: %v, %v", left, unknown)
	}
	if took := time.Since(started); took > 10*time.Second {
		t.Errorf("it took %s", took)
	}
}

// removerHook notes the version its component is removed at.
type removerHook struct {
	hooks.BaseHook
	version *string
}

func (h removerHook) Remove(_ context.Context, spec k4allv1alpha1.ComponentSpec, _ k4allv1alpha1.ClusterConfigSpec) error {
	*h.version = spec.Version
	return nil
}

// A hook that removes its component reads the manifests of the version that is
// installed: the release's next version may have others, or none any more.
func TestReconcile_ARemoverGetsTheInstalledVersion(t *testing.T) {
	cl := newCluster(t, map[string]k4allv1alpha1.ComponentSpec{"probe": {
		Type: k4allv1alpha1.ComponentTypeManifest, Version: "v2", InlineManifests: []string{unmanagedObject}, FeatureGate: gateOff,
	}}, map[string]k4allv1alpha1.ComponentStatus{"probe": {State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: "v1"}})
	version := ""
	cl.r.hookReg = hooks.NewRegistry(cl.c, logr.Discard())
	cl.r.hookReg.Register("probe", removerHook{version: &version})
	cl.reconcile()
	if got := cl.state("probe"); got != k4allv1alpha1.ComponentStateSkipped || version != "v1" {
		t.Errorf("%s, removed at %q, want it Skipped, and removed at v1", got, version)
	}
}
