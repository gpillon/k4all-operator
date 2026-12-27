package engine

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

const secondManifest = `apiVersion: v1
kind: ConfigMap
metadata:
  name: from-second
`

// deleteBed is a component of two sources and an inline manifest, all of it
// in the cluster. down: the second source answers 503. refuse: what the API
// server answers to the deletion of a name.
type deleteBed struct {
	c       client.Client
	m       *ManifestApplier
	spec    k4allv1alpha1.ComponentSpec
	down    bool
	refuse  map[string]error
	deleted []string
}

func newDeleteBed(t *testing.T) *deleteBed {
	t.Helper()
	b := &deleteBed{refuse: map[string]error{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/first.yaml":
			_, _ = w.Write([]byte(sourceManifest))
		case b.down:
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			_, _ = w.Write([]byte(secondManifest))
		}
	}))
	t.Cleanup(srv.Close)
	in := func(name string) metav1.ObjectMeta { return metav1.ObjectMeta{Namespace: "probe-system", Name: name} }
	b.c = fake.NewClientBuilder().WithObjects(
		&corev1.ServiceAccount{ObjectMeta: in("from-source")}, &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "from-source"}},
		&corev1.ConfigMap{ObjectMeta: in("from-second")}, &corev1.ConfigMap{ObjectMeta: in("inline")},
	).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if err := b.refuse[obj.GetName()]; err != nil {
				return err
			}
			err := c.Delete(ctx, obj, opts...)
			if err == nil {
				b.deleted = append(b.deleted, obj.GetObjectKind().GroupVersionKind().Kind+" "+obj.GetName())
			}
			return err
		},
	}).Build()
	b.m = NewManifestApplier(b.c, logr.Discard())
	b.m.retries = retries{} // the source that is down is asked once
	b.spec = k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1", Namespace: "probe-system",
		Sources:         []string{srv.URL + "/first.yaml", srv.URL + "/second.yaml"},
		InlineManifests: []string{"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: inline\n"},
	}
	return b
}

func (b *deleteBed) delete() error {
	b.deleted = nil
	return b.m.Delete(context.Background(), "probe", b.spec, false)
}

// left are the names of the component's ConfigMaps still in the cluster.
func (b *deleteBed) left(t *testing.T) []string {
	t.Helper()
	list := &corev1.ConfigMapList{}
	if err := b.c.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(list.Items))
	for _, cm := range list.Items {
		names = append(names, cm.Name)
	}
	sort.Strings(names)
	return names
}

// k4all-operator#251: an uninstall whose manifests could not be fetched said
// that it was done. Nothing is deleted then, and the next try deletes all of
// it, in the reverse order of the apply. The objects without a namespace are
// in the component's, those of a source too.
func TestManifestDelete_NothingWithoutAllItsManifests(t *testing.T) {
	b := newDeleteBed(t)
	b.down = true
	err := b.delete()
	if err == nil || !strings.Contains(err.Error(), "nothing deleted") || !strings.Contains(err.Error(), "/second.yaml: HTTP 503") {
		t.Errorf("Delete = %v, want the source that does not answer", err)
	}
	if len(b.deleted) != 0 {
		t.Errorf("deleted %v without the second source", b.deleted)
	}

	b.down = false
	if err := b.delete(); err != nil {
		t.Fatalf("Delete = %v once the source answers", err)
	}
	if want := []string{"ConfigMap inline", "ConfigMap from-second", "ClusterRole from-source", "ServiceAccount from-source"}; !reflect.DeepEqual(b.deleted, want) {
		t.Errorf("deleted %v, want %v", b.deleted, want)
	}
	if err := b.delete(); err != nil {
		t.Errorf("Delete = %v with nothing left, want no error", err)
	}
}

// A deletion that the API server refuses is in the error, and stops none of
// the others. A kind that is not there any more is no failure.
func TestManifestDelete_ARefusedDeletionIsReported(t *testing.T) {
	b := newDeleteBed(t)
	b.refuse["inline"] = apierrors.NewInternalError(errors.New("failed calling webhook"))
	b.refuse["from-source"] = &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "example.com", Kind: "Gone"}}
	err := b.delete()
	if err == nil || !strings.Contains(err.Error(), "delete ConfigMap probe-system/inline: ") || strings.Contains(err.Error(), "from-source") {
		t.Errorf("Delete = %v, want the refused ConfigMap alone", err)
	}
	if got := b.left(t); !reflect.DeepEqual(got, []string{"inline"}) {
		t.Errorf("ConfigMaps left %v, want the refused one alone", got)
	}
	delete(b.refuse, "inline")
	if err := b.delete(); err != nil {
		t.Errorf("Delete = %v at the next try", err)
	}
	if got := b.left(t); len(got) != 0 {
		t.Errorf("ConfigMaps left %v", got)
	}
}
