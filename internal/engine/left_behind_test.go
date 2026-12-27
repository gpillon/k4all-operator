package engine

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"helm.sh/helm/v3/pkg/release"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// A Helm release that a failed first install left is the operator's to
// delete; one that a person installed, and that it never upgraded, is not.
func TestOwnRelease(t *testing.T) {
	failed := certManagerRelease(1, "v1.14.5", release.StatusFailed)
	for name, tc := range map[string]struct {
		revisions []*release.Release
		writer    string
		err       error
		want      string
	}{
		"no release":                          {},
		"the operator's failed install":       {revisions: []*release.Release{failed}, writer: "manager", want: "the Helm release cert-manager/cert-manager"},
		"a person's release":                  {revisions: []*release.Release{certManagerRelease(3, "v1.14.5", release.StatusDeployed)}, writer: "helm"},
		"a release of which nobody can tell":  {revisions: []*release.Release{failed}},
		"the cluster does not say who did it": {revisions: []*release.Release{failed}, err: errors.New("no answer")},
	} {
		t.Run(name, func(t *testing.T) {
			h := helmWith(t, tc.revisions...)
			h.fieldManager = "manager"
			h.revisionWriter = func(context.Context, string, *release.Release) (string, error) { return tc.writer, tc.err }
			got, err := h.ownRelease(context.Background(), "cert-manager", "cert-manager")
			if got != tc.want || !errors.Is(err, tc.err) {
				t.Errorf("(%q, %v), want (%q, %v)", got, err, tc.want, tc.err)
			}
		})
	}
}

// Only what the operator applied is its own: by its mark, or an object that
// nobody left a mark on, as an apply with no field at all does.
func TestIsOwn(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	m := &ManifestApplier{client: fake.NewClientBuilder().WithScheme(scheme).WithReturnManagedFields().Build(), log: logr.Discard()}
	object := func(name string, data map[string]interface{}) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{Object: map[string]interface{}{}}
		obj.SetAPIVersion("v1")
		obj.SetKind("ConfigMap")
		obj.SetNamespace("default")
		obj.SetName(name)
		if data != nil {
			obj.Object["data"] = data
		}
		return obj
	}
	data := map[string]interface{}{"k": "v"}
	for _, obj := range []*unstructured.Unstructured{object("applied", data), object("applied-bare", nil)} {
		if err := m.apply(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.client.Create(ctx, object("a-persons", data), client.FieldOwner("kubectl-create")); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"applied": true, "applied-bare": true, "a-persons": false, "not-there": false} {
		if got, err := m.isOwn(ctx, object(name, nil)); got != want || err != nil {
			t.Errorf("isOwn(%s) = (%t, %v), want %t", name, got, err, want)
		}
	}
}
