package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// k4all-operator#251: the feature is turned off while the place of its
// manifests does not answer. The component said Skipped with all of it in the
// cluster; it is Failed until the uninstall is done.
func TestReconcile_AnUninstallWithoutItsManifestsIsNotDone(t *testing.T) {
	const version = "v1.2.0"
	down := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if down {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(unmanagedObject))
	}))
	t.Cleanup(srv.Close)
	for name, tc := range map[string]struct {
		gate       string
		management k4allv1alpha1.ComponentManagement
		failed     string
		done       k4allv1alpha1.ComponentState
	}{
		"its feature is off": {gate: "rook", failed: uninstallFailedPrefix, done: k4allv1alpha1.ComponentStateSkipped},
		"it is Removed":      {management: k4allv1alpha1.ComponentManagementRemoved, failed: "removal failed", done: k4allv1alpha1.ComponentStateRemoved},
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
				if st.State != k4allv1alpha1.ComponentStateFailed || !strings.HasPrefix(st.Message, tc.failed) ||
					!strings.Contains(st.Message, "HTTP 502") || st.InstalledVersion != version {
					t.Fatalf("%s at %q (%s), want Failed with what does not answer", st.State, st.InstalledVersion, st.Message)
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

// k4all-operator#253: a static pod whose manifest on the node is someone
// else's was Installed, "installed successfully". It is Unmanaged, and to
// remove it is refused (#104).
func TestReconcile_AForeignStaticPodIsUnmanaged(t *testing.T) {
	cl := newCluster(t, map[string]k4allv1alpha1.ComponentSpec{"vip": {
		Type: k4allv1alpha1.ComponentTypeStaticPod, Version: "v1", Image: "example.com/vip:v1",
	}}, nil)
	jobs := 0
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
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: "foreign-manifest\n"}},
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
}
