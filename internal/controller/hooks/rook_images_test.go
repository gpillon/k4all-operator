package hooks

import (
	"context"
	"slices"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// gpillon/k4all#401: Ceph's image is on the nodes of its daemons before Rook
// stops the first of them. In a cluster that k4all did not make, the image is
// its admin's.
func TestRookHook_CephsNewImageIsForTheNodesOfItsDaemons(t *testing.T) {
	const was, next = "quay.io/ceph/ceph:v1", "quay.io/ceph/ceph:v2"
	daemon := func(name, node, image string) client.Object {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: rookNamespace, Name: name},
			Spec:       corev1.PodSpec{NodeName: node, HostNetwork: true, Containers: []corev1.Container{{Image: image}}},
			Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		}
	}
	for name, tc := range map[string]struct {
		how, image string
		want       []string
	}{
		"a new image":        {seedCreated, next, []string{"n1", "n2"}},
		"the same image":     {seedCreated, was, nil},
		"an admin's cluster": {seedFound, next, nil},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := &unstructured.Unstructured{Object: map[string]interface{}{
				"metadata": map[string]interface{}{"namespace": rookNamespace, "name": cephClusterName},
				"spec":     map[string]interface{}{"cephVersion": map[string]interface{}{"image": was}},
			}}
			cluster.SetAPIVersion(cephAPIVersion)
			cluster.SetKind(cephClusterKind)
			c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(cluster,
				&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: rookNamespace, Name: seedRecordName},
					Data: map[string]string{seedKey(cephClusterKind, cephClusterName): tc.how + " 2026-01-01T00:00:00Z"}},
				daemon("mon-a", "n1", was), daemon("osd-0", "n1", was), daemon("osd-1", "n2", was), daemon("csi", "n3", "cephcsi"),
			).Build()
			got, err := NewRookHook(c, logr.Discard()).NewPodImages(context.Background(), c, k4allv1alpha1.ComponentSpec{Image: tc.image})
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == nil {
				if len(got) != 0 {
					t.Errorf("got %+v, want nothing to load", got)
				}
				return
			}
			if len(got) != 1 || !slices.Equal(got[0].Nodes, tc.want) || !slices.Equal(got[0].Images, []string{tc.image}) || !got[0].HostNetwork {
				t.Errorf("got %+v, want %s on %v", got, tc.image, tc.want)
			}
		})
	}
}
