package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
)

// k4all-operator#251: the feature is turned off while the place of its
// manifests does not answer. The component said Skipped with all of it in the
// cluster; it says that it is still there, and why, until the uninstall is
// done. An upgrade does not wait for that.
func TestReconcile_AnUninstallWithoutItsManifestsIsNotDone(t *testing.T) {
	const version = "v1.2.0"
	down := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if down {
			w.WriteHeader(http.StatusForbidden) // the engine waits and asks again after a 5xx
			return
		}
		_, _ = w.Write([]byte(unmanagedObject))
	}))
	t.Cleanup(srv.Close)
	for name, tc := range map[string]struct {
		gate       string
		management k4allv1alpha1.ComponentManagement
		done       k4allv1alpha1.ComponentState
	}{
		"its feature is off": {gate: "rook", done: k4allv1alpha1.ComponentStateSkipped},
		"it is Removed":      {management: k4allv1alpha1.ComponentManagementRemoved, done: k4allv1alpha1.ComponentStateRemoved},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			down = true
			cl := newCluster(t,
				map[string]k4allv1alpha1.ComponentSpec{"probe": {
					Type: k4allv1alpha1.ComponentTypeManifest, Version: version, Source: srv.URL + "/probe.yaml",
					FeatureGate: tc.gate, Management: tc.management,
				}},
				map[string]k4allv1alpha1.ComponentStatus{"probe": {
					State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: version,
				}},
			)
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "restored", Namespace: "default"}}
			if err := cl.c.Create(ctx, cm); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				cl.reconcile()
				st := cl.manifest().Status.Components["probe"]
				if st.State != k4allv1alpha1.ComponentStateInstalled || !strings.HasPrefix(st.Message, uninstallRefusedPrefix) ||
					!strings.Contains(st.Message, "HTTP 403") || !strings.Contains(st.Message, "set probe Unmanaged") || st.InstalledVersion != version {
					t.Fatalf("%s at %q (%s), want it Installed, with what does not answer and the way out", st.State, st.InstalledVersion, st.Message)
				}
				ready := meta.FindStatusCondition(cl.manifest().Status.Conditions, "Ready")
				if ready.Status != metav1.ConditionFalse || ready.Reason != uninstallRefusedReason || clusterupgrade.ManifestUnsettled(ready.Reason) {
					t.Fatalf("Ready is %s, %s: want it False, for a reason that holds no upgrade", ready.Status, ready.Reason)
				}
			}
			down = false
			cl.reconcile()
			if st := cl.manifest().Status.Components["probe"]; st.State != tc.done {
				t.Errorf("%s (%s) once the manifests are there, want %s", st.State, st.Message, tc.done)
			}
			if err := cl.c.Get(ctx, client.ObjectKeyFromObject(cm), cm); !apierrors.IsNotFound(err) {
				t.Errorf("the component's object: %v, want it deleted", err)
			}
		})
	}
}

// goneSource serves unmanagedObject at /there.yaml, and answers 404 for the
// rest: a place that a project took away.
func goneSource(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/there.yaml" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(unmanagedObject))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// A component that was never installed, as one of its sources is gone for
// good, can still be removed: what the other source has goes. Nothing would
// ever end that uninstall otherwise.
func TestReconcile_AComponentThatNeverInstalledIsRemoved(t *testing.T) {
	url := goneSource(t)
	cl := newCluster(t, map[string]k4allv1alpha1.ComponentSpec{"probe": {
		Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1", Sources: []string{url + "/there.yaml", url + "/gone.yaml"},
	}}, nil)
	object := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "restored", Namespace: "default"}}
	cl.reconcile()
	if err := cl.c.Get(context.Background(), client.ObjectKeyFromObject(object), object); err != nil || cl.state("probe") != k4allv1alpha1.ComponentStateFailed {
		t.Fatalf("%s, its first source's object: %v; want it Failed with a part of it in the cluster", cl.state("probe"), err)
	}
	cl.updateSpec("probe", func(s *k4allv1alpha1.ComponentSpec) { s.Management = k4allv1alpha1.ComponentManagementRemoved })
	cl.reconcile()
	if st := cl.manifest().Status.Components["probe"]; st.State != k4allv1alpha1.ComponentStateRemoved {
		t.Errorf("%s (%s), want it Removed", st.State, st.Message)
	}
	if err := cl.c.Get(context.Background(), client.ObjectKeyFromObject(object), object); !apierrors.IsNotFound(err) {
		t.Errorf("the object of the source that is there: %v, want it deleted", err)
	}
}

// An installed component whose source is gone for good stays, and with it
// the others of its feature; each says why. Set Unmanaged, as the message
// says, it lets the others go.
func TestReconcile_ASourceThatIsGoneHasAWayOut(t *testing.T) {
	url := goneSource(t)
	in := k4allv1alpha1.ComponentStatus{State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: "v1"}
	cl := newCluster(t, map[string]k4allv1alpha1.ComponentSpec{
		"probe": {Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1", Sources: []string{url + "/gone.yaml"}, FeatureGate: "velero", DependsOn: []string{"base"}},
		"base":  {Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1", Sources: []string{url + "/there.yaml"}, FeatureGate: "velero"},
	}, map[string]k4allv1alpha1.ComponentStatus{"probe": in, "base": in})
	object := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "restored", Namespace: "default"}}
	if err := cl.c.Create(context.Background(), object); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		cl.reconcile()
	}
	for name, st := range cl.manifest().Status.Components {
		if st.State != k4allv1alpha1.ComponentStateInstalled || !strings.HasPrefix(st.Message, uninstallRefusedPrefix) ||
			!strings.Contains(st.Message, "/gone.yaml: HTTP 404") || !strings.Contains(st.Message, "set probe Unmanaged") {
			t.Errorf("%s: %s (%s), want it kept, with the source that is gone and the way out", name, st.State, st.Message)
		}
	}
	cl.updateSpec("probe", func(s *k4allv1alpha1.ComponentSpec) { s.Management = k4allv1alpha1.ComponentManagementUnmanaged })
	cl.reconcile()
	if st := cl.manifest().Status.Components["base"]; st.State != k4allv1alpha1.ComponentStateSkipped {
		t.Errorf("base is %s (%s) with probe Unmanaged, want it uninstalled", st.State, st.Message)
	}
	if err := cl.c.Get(context.Background(), client.ObjectKeyFromObject(object), object); !apierrors.IsNotFound(err) {
		t.Errorf("base's object: %v, want it deleted", err)
	}
}

// "Nothing deleted" is true of the cleanup hook too: nmstate's deletes its
// CRDs, and with them the network policies and what the nodes report. Also
// when an earlier try of the uninstall failed, and the operator is not asked
// again whether it may be uninstalled.
func TestReconcile_NothingIsCleanedUpWithoutTheManifests(t *testing.T) {
	url := goneSource(t)
	for name, st := range map[string]k4allv1alpha1.ComponentStatus{
		"installed":       {State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: "v1"},
		"a try failed":    {State: k4allv1alpha1.ComponentStateFailed, InstalledVersion: "v1", Message: removalFailedPrefix + "uninstall: timeout"},
		"never installed": {State: k4allv1alpha1.ComponentStateFailed, Message: "a source did not answer"},
	} {
		t.Run(name, func(t *testing.T) {
			cl := newCluster(t, map[string]k4allv1alpha1.ComponentSpec{"nmstate": {
				Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1", Sources: []string{url + "/gone.yaml"},
				Management: k4allv1alpha1.ComponentManagementRemoved,
			}}, map[string]k4allv1alpha1.ComponentStatus{"nmstate": st})
			crd := &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: "nodenetworkconfigurationpolicies.nmstate.io"}}
			if err := cl.c.Create(context.Background(), crd); err != nil {
				t.Fatal(err)
			}
			cl.reconcile()
			after := cl.manifest().Status.Components["nmstate"]
			err := cl.c.Get(context.Background(), client.ObjectKeyFromObject(crd), crd)
			if st.InstalledVersion == "" {
				if after.State != k4allv1alpha1.ComponentStateRemoved {
					t.Errorf("%s (%s), want it Removed", after.State, after.Message)
				}
				return
			}
			if err != nil {
				t.Errorf("the CRD: %v, want it left (%s)", err, after.Message)
			}
			if !strings.Contains(after.Message, "Unmanaged") {
				t.Errorf("%s (%s), want the way out", after.State, after.Message)
			}
		})
	}
}

// An upgrade of the component failed, as its new version's source is gone,
// and then its feature goes off: it still runs, and is uninstalled. It was
// Skipped with all of it in the cluster.
func TestReconcile_AFailedUpgradeIsStillUninstalled(t *testing.T) {
	url := goneSource(t)
	cl := newCluster(t, map[string]k4allv1alpha1.ComponentSpec{"probe": {
		Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1", Sources: []string{url + "/there.yaml"},
	}}, nil)
	cl.reconcile()
	cl.updateSpec("probe", func(s *k4allv1alpha1.ComponentSpec) { s.Version, s.Sources = "v2", []string{url + "/v2.yaml"} })
	cl.reconcile()
	if st := cl.manifest().Status.Components["probe"]; st.State != k4allv1alpha1.ComponentStateFailed {
		t.Fatalf("%s (%s), want the upgrade Failed", st.State, st.Message)
	}
	cl.updateSpec("probe", func(s *k4allv1alpha1.ComponentSpec) { s.FeatureGate = "velero" })
	cl.reconcile()
	object := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "restored", Namespace: "default"}}
	err := cl.c.Get(context.Background(), client.ObjectKeyFromObject(object), object)
	if st := cl.manifest().Status.Components["probe"]; (st.State == k4allv1alpha1.ComponentStateSkipped) != apierrors.IsNotFound(err) {
		t.Errorf("%s (%s), and its object in the cluster: %v", st.State, st.Message, err)
	}
}

// k4all-operator#253: a static pod whose manifest on the node is someone
// else's was Installed, "installed successfully". It is Unmanaged, and to
// remove it is refused (#104).
func TestReconcile_AForeignStaticPodIsUnmanaged(t *testing.T) {
	cl := newCluster(t, map[string]k4allv1alpha1.ComponentSpec{"vip": {
		Type: k4allv1alpha1.ComponentTypeStaticPod, Version: "v1", Image: "example.com/vip:v1",
	}}, nil)
	jobs, mark := 0, "foreign-manifest\n"
	cl.r.Client = interceptor.NewClient(cl.c.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			job, ok := obj.(*batchv1.Job)
			if !ok {
				return c.Create(ctx, obj, opts...)
			}
			jobs++
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
			if err := c.Create(ctx, job, opts...); err != nil {
				return err
			}
			return c.Create(ctx, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: job.Namespace, Name: job.Name, Labels: map[string]string{"job-name": job.Name}},
				Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: mark}},
				}}},
			})
		},
	})
	for range 2 {
		cl.reconcile()
		st := cl.manifest().Status.Components["vip"]
		if st.State != k4allv1alpha1.ComponentStateUnmanaged || !strings.Contains(st.Message, "not written by the k4all-operator") || st.Rollout != nil {
			t.Fatalf("%s (%s), want Unmanaged with why", st.State, st.Message)
		}
	}
	if jobs != 1 {
		t.Errorf("%d jobs on the node, want one", jobs)
	}
	cl.updateSpec("vip", func(s *k4allv1alpha1.ComponentSpec) { s.Management = k4allv1alpha1.ComponentManagementRemoved })
	cl.reconcile()
	if st := cl.manifest().Status.Components["vip"]; st.State != k4allv1alpha1.ComponentStateUnmanaged ||
		!strings.HasPrefix(st.Message, uninstallRefusedPrefix) {
		t.Errorf("%s (%s) when it is to be removed, want the refusal", st.State, st.Message)
	}

	// The manifest is taken away on the node, and the component asked for
	// again as its message says: the operator writes its own.
	mark = ""
	cl.updateSpec("vip", func(s *k4allv1alpha1.ComponentSpec) { s.Management = "" })
	cl.reconcile()
	rm := cl.manifest()
	if st := rm.Status.Components["vip"]; !strings.Contains(st.Message, ForceResyncAnnotation+"=vip") {
		t.Errorf("%s (%s), want how to have the operator's own", st.State, st.Message)
	}
	rm.Annotations = map[string]string{ForceResyncAnnotation: "vip"}
	if err := cl.c.Update(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		cl.reconcile()
	}
	if cl.state("vip") == k4allv1alpha1.ComponentStateUnmanaged || jobs != 2 {
		t.Errorf("%s after %d jobs, want a second one that wrote the manifest", cl.state("vip"), jobs)
	}
}

// A component whose hook deletes it by its manifests is kept as any other
// when they are gone, and says why. It was Failed at every try, and held a
// cluster patch.
func TestReconcile_ARemoverWithoutItsManifestsKeepsItsComponent(t *testing.T) {
	for _, name := range []string{"cloister", "hangar-node-agent", "hangar-guest-bridge"} {
		t.Run(name, func(t *testing.T) {
			cl := newCluster(t, map[string]k4allv1alpha1.ComponentSpec{name: {
				Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1", Source: goneSource(t) + "/gone.yaml",
				Management: k4allv1alpha1.ComponentManagementRemoved,
			}}, map[string]k4allv1alpha1.ComponentStatus{name: {State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: "v1"}})
			for range 2 {
				cl.reconcile()
			}
			st := cl.manifest().Status.Components[name]
			if st.State != k4allv1alpha1.ComponentStateInstalled || !strings.HasPrefix(st.Message, uninstallRefusedPrefix) ||
				!strings.Contains(st.Message, "HTTP 404") || !strings.Contains(st.Message, "set "+name+" Unmanaged") {
				t.Errorf("%s (%s), want it Installed, with the reason and the way out", st.State, st.Message)
			}
		})
	}
}
