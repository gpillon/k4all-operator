package controller

import (
	"context"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// loginIsClusterAdmin asks the API server whether the dashboard login,
// the token of ServiceAccount headlamp/headlamp-admin, may do anything.
func loginIsClusterAdmin(t *testing.T, c client.Client) bool {
	t.Helper()
	sar := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
		User:   "system:serviceaccount:headlamp:headlamp-admin",
		Groups: []string{"system:serviceaccounts", "system:serviceaccounts:headlamp", "system:authenticated"},
		ResourceAttributes: &authorizationv1.ResourceAttributes{
			Verb: "delete", Resource: "nodes", Name: "any",
		},
	}}
	if err := c.Create(context.Background(), sar); err != nil {
		t.Fatal(err)
	}
	return sar.Status.Allowed
}

// The Helm step of Headlamp fails (here its chart cannot be fetched), as a
// failed or partial upgrade does: PostInstall does not run. The login token
// keeps cluster-admin all the same, through k4all-headlamp-admin, which
// PreInstall wrote before the Helm step (#64).
func TestReconcile_TheHeadlampLoginKeepsItsRightsWhenTheHelmStepFails(t *testing.T) {
	spec := k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeHelm, Namespace: "headlamp", Version: "0.46.0",
		Repo: "http://127.0.0.1:1", Chart: "headlamp",
	}
	c, r := componentOnEnvtest(t, "headlamp", spec, k4allv1alpha1.ComponentStatus{})
	t.Cleanup(func() {
		_ = c.Delete(context.Background(), &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "k4all-headlamp-admin"}})
	})
	if loginIsClusterAdmin(t, c) {
		t.Fatal("the login is cluster-admin before the reconcile: the test proves nothing")
	}

	reconcileProbe(t, r)

	if st := componentStatus(t, c, "headlamp"); st.State != k4allv1alpha1.ComponentStateFailed {
		t.Fatalf("headlamp %s (%s), want Failed: its Helm step cannot succeed here", st.State, st.Message)
	}
	if !loginIsClusterAdmin(t, c) {
		t.Error("the login headlamp/headlamp-admin is not cluster-admin after a failed Helm step")
	}
}
