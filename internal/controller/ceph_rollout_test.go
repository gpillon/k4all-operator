package controller

import (
	"context"
	"reflect"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
	"github.com/gpillon/k4all-operator/internal/readiness"
)

// Rook writes its version and Ceph's on the Deployment of each daemon
// (seen on a lab cluster: rook-ceph-osd-1 with v1.21.4 and 20.2.5-0 next to
// v1.21.5 and 20.2.6-0).
func TestCephRollout_ReadsTheDaemonsThatRookHasNotReplaced(t *testing.T) {
	at := time.Date(2026, 12, 26, 23, 47, 8, 0, time.UTC)
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	s.AddKnownTypeWithName(readiness.CephClusterGVK, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(readiness.CephClusterGVK.GroupVersion().WithKind("CephClusterList"), &unstructured.UnstructuredList{})
	const ns = "rook-ceph"
	cluster := func(phase string, changed time.Time) client.Object {
		u := &unstructured.Unstructured{Object: map[string]interface{}{
			"spec":   map[string]interface{}{"cephVersion": map[string]interface{}{"image": "quay.io:443/ceph/ceph:v20.2.6@sha256:0123"}},
			"status": map[string]interface{}{"phase": phase},
		}}
		u.SetGroupVersionKind(readiness.CephClusterGVK)
		u.SetName(ns)
		u.SetNamespace(ns)
		written, status := metav1.NewTime(changed), metav1.NewTime(at.Add(time.Hour))
		fields := metav1.NewFieldsV1("{}")
		u.SetManagedFields([]metav1.ManagedFieldsEntry{
			{Manager: "k4all-operator", Operation: metav1.ManagedFieldsOperationApply, APIVersion: "ceph.rook.io/v1", Time: &written, FieldsType: "FieldsV1", FieldsV1: fields},
			{Manager: "rook", Operation: metav1.ManagedFieldsOperationUpdate, APIVersion: "ceph.rook.io/v1", Time: &status, FieldsType: "FieldsV1", FieldsV1: fields, Subresource: "status"},
		})
		return u
	}
	deployment := func(name, app, rook, ceph string) client.Object {
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns,
			Labels: map[string]string{"app": app, rookVersionLabel: rook, cephVersionLabel: ceph}}}
	}
	rook := func(image string, changed time.Time) client.Object {
		written, status, fields := metav1.NewTime(changed), metav1.NewTime(at.Add(time.Hour)), metav1.NewFieldsV1("{}")
		return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: rookOperatorApp, Namespace: ns, ManagedFields: []metav1.ManagedFieldsEntry{
			{Manager: "helm", Operation: metav1.ManagedFieldsOperationUpdate, APIVersion: "apps/v1", Time: &written, FieldsType: "FieldsV1", FieldsV1: fields},
			{Manager: "kube-controller-manager", Operation: metav1.ManagedFieldsOperationUpdate, APIVersion: "apps/v1", Time: &status, FieldsType: "FieldsV1", FieldsV1: fields, Subresource: "status"},
		}},
			Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Image: image}}}}}}
	}
	pod := func(name, app string, made time.Time) client.Object {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{"app": app}, CreationTimestamp: metav1.NewTime(made)}}
	}
	canary := pod("mon-d-canary", "rook-ceph-mon", at.Add(time.Minute))
	canary.SetLabels(map[string]string{"app": "rook-ceph-mon", monCanaryLabel: "true"})
	daemons := []client.Object{
		deployment("rook-ceph-mon-a", "rook-ceph-mon", "v1.21.5", "20.2.6-0"),
		deployment("rook-ceph-osd-1", "rook-ceph-osd", "v1.21.4", "20.2.5-0"),
		deployment("rook-ceph-mon-b", "rook-ceph-mon", "v1.21.5", "20.2.5-0"),
		deployment("rook-ceph-exporter-n1", "rook-ceph-exporter", "v1.21.4", "20.2.5-0"),
		pod("mon-a", "rook-ceph-mon", at.Add(-time.Minute)), pod("osd-1", "rook-ceph-osd", at.Add(-time.Hour)),
		pod("exporter", "rook-ceph-exporter", at.Add(time.Minute)),
		canary,
	}
	old := []string{"rook-ceph-mon-b", "rook-ceph-osd-1"}
	with := func(objs ...client.Object) []client.Object { return append(objs, daemons...) }
	for name, c := range map[string]struct {
		objs []client.Object
		want *clusterupgrade.CephRollout
	}{
		"no CephCluster": {daemons, nil},
		"between two daemons": {with(cluster("Progressing", at.Add(-2*time.Hour)), rook("docker.io/rook/ceph:v1.21.5", at.Add(-time.Hour))),
			&clusterupgrade.CephRollout{Progressing: true, Old: old, Changed: at.Add(-time.Hour), Replaced: at.Add(-time.Minute)}},
		"Rook has just started": {with(cluster("Ready", at.Add(-2*time.Hour)), rook("docker.io/rook/ceph:v1.21.5", at.Add(-time.Hour)), pod("rook", rookOperatorApp, at)),
			&clusterupgrade.CephRollout{Old: old, Changed: at.Add(-time.Hour), Replaced: at}},
		"only the CephCluster has changed": {with(cluster("Ready", at), rook("docker.io/rook/ceph:v1.21.5", at.Add(-time.Hour))),
			&clusterupgrade.CephRollout{Old: old, Changed: at, Replaced: at.Add(-time.Minute)}},
		"an image of Rook without a version": {with(cluster("Ready", at.Add(-time.Hour)), rook("registry.example.com/rook:master", at.Add(-time.Hour))),
			&clusterupgrade.CephRollout{Old: old, Changed: at.Add(-time.Hour), Replaced: at.Add(-time.Minute)}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := cephRollout(context.Background(), fake.NewClientBuilder().WithScheme(s).WithReturnManagedFields().WithObjects(c.objs...).Build())
			if err != nil {
				t.Fatal(err)
			}
			if got != nil {
				got.Changed, got.Replaced = got.Changed.UTC(), got.Replaced.UTC()
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("%+v, want %+v", got, c.want)
			}
		})
	}
}

// Every cluster without Rook has no such kind.
func TestCephRollout_WithoutTheKind(t *testing.T) {
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return &meta.NoKindMatchError{GroupKind: readiness.CephClusterGVK.GroupKind()}
		},
	}).Build()
	if got, err := cephRollout(context.Background(), c); got != nil || err != nil {
		t.Errorf("%+v, %v", got, err)
	}
}

func TestImageVersion(t *testing.T) {
	for image, want := range map[string]string{
		"docker.io/rook/ceph:v1.21.5":                     "1.21.5",
		"quay.io/ceph/ceph:v20.2.6-20261110@sha256:01234": "20.2.6",
		"registry.example.com:5000/ceph/ceph":             "",
		"quay.io/ceph/ceph:v20":                           "",
		"quay.io/ceph/ceph@sha256:01234":                  "",
		"":                                                "",
	} {
		if got := imageVersion(image); got != want {
			t.Errorf("imageVersion(%q) = %q, want %q", image, got, want)
		}
	}
}
