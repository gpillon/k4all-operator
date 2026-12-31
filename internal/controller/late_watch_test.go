package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/testcrd"
)

// watchCalls counts the lists and watches of a manager's informers, by
// resource. An informer's list names a resourceVersion; a reconciler's own
// does not, and does not count.
type watchCalls struct {
	mu   sync.Mutex
	seen map[string]int
	// refused is a resource whose informers get no answer but an error.
	refused string
}

func (w *watchCalls) config(cfg *rest.Config) *rest.Config {
	w.seen = map[string]int{}
	cfg = rest.CopyConfig(cfg)
	cfg.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return roundTripper(func(req *http.Request) (*http.Response, error) {
			if req.URL.Query().Get("watch") != "" || req.URL.Query().Has("resourceVersion") {
				resource := req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]
				w.mu.Lock()
				w.seen[resource]++
				refused := w.refused == resource
				w.mu.Unlock()
				if refused {
					return nil, errors.New("storage is (re)initializing")
				}
			}
			return next.RoundTrip(req)
		})
	})
	return cfg
}

func (w *watchCalls) of(resource string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.seen[resource]
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// startManager runs a manager until the test ends.
func startManager(t *testing.T, cfg *rest.Config, setup func(ctrl.Manager)) {
	t.Helper()
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: gateScheme(t), Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: ctrlConfigSkipNameValidation(),
	})
	if err != nil {
		t.Fatal(err)
	}
	setup(mgr)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("manager: %v", err)
		}
	})
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	if err := wait.PollUntilContextTimeout(context.Background(), 50*time.Millisecond, 30*time.Second, true,
		func(context.Context) (bool, error) { return cond(), nil }); err != nil {
		t.Fatalf("not within 30 s: %s", what)
	}
}

// lateCRDs installs the CRDs of a testdata/crds file; the function it returns
// takes them away, and waits until they are gone.
func lateCRDs(t *testing.T, file string) (remove func()) {
	t.Helper()
	opts := envtest.CRDInstallOptions{Paths: []string{"testdata/crds/" + file}, ErrorIfPathMissing: true}
	if _, err := envtest.InstallCRDs(envtestConfig(t), opts); err != nil {
		t.Fatalf("install %s: %v", file, err)
	}
	return func() {
		t.Helper()
		if err := testcrd.Uninstall(t, envtestConfig(t), opts, 30*time.Second); err != nil {
			t.Fatalf("uninstall %s: %v", file, err)
		}
	}
}

// watchesOf is a controller with a lateWatch for one kind, and the names its
// events brought.
type watchesOf struct {
	late lateWatch
	gvk  schema.GroupVersionKind
	mu   sync.Mutex
	came map[string]bool
}

func (r *watchesOf) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Name != "" {
		r.mu.Lock()
		r.came[req.Name] = true
		r.mu.Unlock()
	}
	_, err := r.late.start(ctx, func(c cache.Cache, gvk schema.GroupVersionKind) []source.Source {
		return []source.Source{source.Kind(c, newKind(gvk), &handler.TypedEnqueueRequestForObject[*unstructured.Unstructured]{})}
	}, r.gvk)
	return ctrl.Result{RequeueAfter: 100 * time.Millisecond}, err
}

func (r *watchesOf) saw(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.came[name]
}

func (r *watchesOf) setup(t *testing.T, mgr ctrl.Manager, name string) {
	t.Helper()
	all := func(context.Context) []reconcile.Request { return []reconcile.Request{{}} }
	start := make(chan event.GenericEvent, 1)
	start <- event.GenericEvent{Object: &corev1.Node{}}
	c, err := ctrl.NewControllerManagedBy(mgr).Named(name).WatchesRawSource(source.Channel(start,
		handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request { return all(ctx) }))).Build(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.late.set(c, mgr.GetCache(), mgr.GetRESTMapper(), all); err != nil {
		t.Fatal(err)
	}
}

// A kind whose CustomResourceDefinition goes is not listed or watched any
// more, and is watched again when it is back: for two controllers on the one
// informer the cache has of the kind, as the NodeNetworkStates have. Twice, as
// a feature can be turned off again.
func TestLateWatch_EndsWithItsKindAndStartsAgain(t *testing.T) {
	const nads = "network-attachment-definitions"
	c := envtestClient(t)
	calls := &watchCalls{}
	one := &watchesOf{gvk: nadGVK, came: map[string]bool{}}
	two := &watchesOf{gvk: nadGVK, came: map[string]bool{}}
	cfg := calls.config(envtestConfig(t))
	var shared cache.Cache
	startManager(t, cfg, func(mgr ctrl.Manager) {
		shared = mgr.GetCache()
		one.setup(t, mgr, "late-one")
		two.setup(t, mgr, "late-two")
	})
	for round := range 2 {
		remove := lateCRDs(t, "multus.yaml")
		name := fmt.Sprintf("round-%d", round)
		brings := func(name string) {
			t.Helper()
			nad := newKind(nadGVK)
			nad.SetNamespace("default")
			nad.SetName(name)
			eventually(t, "the kind is served", func() bool {
				err := c.Create(context.Background(), nad)
				return err == nil || apierrors.IsAlreadyExists(err)
			})
			eventually(t, "both controllers have the event of "+name, func() bool { return one.saw(name) && two.saw(name) })
		}
		brings(name)
		// Another reconciler was late to see that the kind had gone, and
		// stopped the informer of a kind that is back.
		if err := shared.RemoveInformer(context.Background(), newKind(nadGVK)); err != nil {
			t.Fatal(err)
		}
		brings(name + "-again")

		remove()
		eventually(t, "both controllers end their watches", func() bool {
			return !one.late.started(nadGVK) && !two.late.started(nadGVK)
		})
		// What was under way ends. An informer that goes on asks again after 1, 2 and 4 s.
		time.Sleep(500 * time.Millisecond)
		before := calls.of(nads)
		if before == 0 {
			t.Fatal("the test did not see the watch of the kind")
		}
		time.Sleep(4 * time.Second)
		if after := calls.of(nads); after != before {
			t.Fatalf("round %d: %d calls for a kind that is gone", round, after-before)
		}
	}
}

// The reconcilers of the operator with their own kinds: those of nmstate, of
// Multus and of KubeVirt. Each kind is watched, is left alone while it is
// gone, and is watched again.
func TestLateWatch_TheReconcilersFollowTheirKinds(t *testing.T) {
	c := envtestClient(t)
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "late-watch"}}
	createAll(t, c, node)
	calls := &watchCalls{}
	startManager(t, calls.config(envtestConfig(t)), func(mgr ctrl.Manager) {
		if err := (&NetworkReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader()}).SetupWithManager(mgr); err != nil {
			t.Fatal(err)
		}
		if err := (&NodeConfigReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(), Log: logr.Discard(),
			APIReader: mgr.GetAPIReader()}).SetupWithManager(mgr); err != nil {
			t.Fatal(err)
		}
		if err := (&MetadataReconciler{Client: mgr.GetClient(), Reader: mgr.GetCache(), APIReader: mgr.GetAPIReader(),
			Recorder: events.NewFakeRecorder(100), Log: logr.Discard(), APIPollInterval: 200 * time.Millisecond,
			Settings: func(context.Context) (hooks.MetadataSettings, error) {
				return hooks.MetadataSettings{}, nil
			}}).SetupWithManager(mgr); err != nil {
			t.Fatal(err)
		}
	})
	kinds := []string{"nodenetworkconfigurationpolicies", "nodenetworkconfigurationenactments", "nodenetworkstates",
		"network-attachment-definitions", "virtualmachines"}
	count := func() map[string]int {
		n := map[string]int{}
		for _, kind := range kinds {
			n[kind] = calls.of(kind)
		}
		return n
	}
	gone := count()
	for round := range 2 {
		removes := []func(){lateCRDs(t, "nmstate.yaml"), lateCRDs(t, "multus.yaml"), lateCRDs(t, "kubevirt-cdi-workloads.yaml")}
		// The reconcilers look for a kind that is not there once a minute, and
		// at every change of a node.
		tick := 0
		eventually(t, fmt.Sprintf("round %d: every kind is watched", round), func() bool {
			tick++
			if tick%10 == 1 {
				patch := client.MergeFrom(node.DeepCopy())
				node.Labels = map[string]string{"late-watch": fmt.Sprintf("%d-%d", round, tick)}
				if err := c.Patch(context.Background(), node, patch); err != nil {
					t.Fatal(err)
				}
			}
			for kind, n := range count() {
				if n <= gone[kind] {
					return false
				}
			}
			return true
		})
		for _, remove := range removes {
			remove()
		}
		time.Sleep(time.Second)
		gone = count()
		time.Sleep(4 * time.Second)
		for kind, n := range count() {
			if n != gone[kind] {
				t.Errorf("round %d: %d calls for %s, which are gone", round, n-gone[kind], kind)
			}
		}
	}
}

// KubeVirt's VirtualMachine goes before the cache has its first list, as when
// the API server does not serve a new kind yet: the metadata controller does
// not wait for that list, and ends the watch.
func TestLateWatch_EndsForAKindThatWasNeverListed(t *testing.T) {
	const vms = "virtualmachines"
	calls := &watchCalls{refused: vms}
	startManager(t, calls.config(envtestConfig(t)), func(mgr ctrl.Manager) {
		if err := (&MetadataReconciler{Client: mgr.GetClient(), Reader: mgr.GetCache(), APIReader: mgr.GetAPIReader(),
			Recorder: events.NewFakeRecorder(100), Log: logr.Discard(), APIPollInterval: 200 * time.Millisecond,
			Settings: func(context.Context) (hooks.MetadataSettings, error) {
				return hooks.MetadataSettings{}, nil
			}}).SetupWithManager(mgr); err != nil {
			t.Fatal(err)
		}
	})
	remove := lateCRDs(t, "kubevirt-cdi-workloads.yaml")
	eventually(t, "the kind is watched", func() bool { return calls.of(vms) > 0 })
	remove()
	time.Sleep(time.Second)
	gone := calls.of(vms)
	time.Sleep(4 * time.Second)
	if n := calls.of(vms) - gone; n != 0 {
		t.Errorf("%d calls for a kind that is gone", n)
	}
}
