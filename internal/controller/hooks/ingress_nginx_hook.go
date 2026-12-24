package hooks

import (
	"context"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// IngressNginxHook cleans up after ingress-nginx, k4all's ingress controller
// before v2.4.0: no release installs it any more.
type IngressNginxHook struct {
	BaseHook
	client client.Client
	log    logr.Logger
	// restConfig reaches the API server directly, for the namespace check.
	restConfig *rest.Config
	// namespace of the release, ingress-nginx; set apart only by tests.
	namespace string
	// How long and how often the namespace check waits for what the
	// uninstall is still deleting; 0 means the defaults (tests shorten them).
	settle, poll time.Duration
}

func NewIngressNginxHook(c client.Client, log logr.Logger) *IngressNginxHook {
	return &IngressNginxHook{client: c, log: log}
}

// ingressNginxNamespace is where the ingress-nginx release lives.
const ingressNginxNamespace = "ingress-nginx"

// What ingress-nginx leaves outside its Helm release: the certificate the
// admission certgen Job writes, and the controller's leader-election Lease.
var ingressNginxLeftovers = []client.Object{
	&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "ingress-nginx-admission"}},
	&coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Name: "ingress-nginx-leader"}},
}

// Cleanup runs after helm uninstall (management Removed, k4all v2.4.0). It
// deletes what ingress-nginx left outside its release, then its namespace if
// nothing else is in it once what the uninstall deletes is gone (up to 30
// seconds). All best effort, only logged: an error here would
// leave ingress-nginx Failed and stop the host's sync.
func (h *IngressNginxHook) Cleanup(ctx context.Context, _ string, _ k4allv1alpha1.ClusterConfigSpec) error {
	ns := h.namespace
	if ns == "" {
		ns = ingressNginxNamespace
	}
	for _, o := range ingressNginxLeftovers {
		obj := o.DeepCopyObject().(client.Object)
		obj.SetNamespace(ns)
		if err := h.client.Delete(ctx, obj); err != nil && !errors.IsNotFound(err) {
			h.log.Info("cannot delete an ingress-nginx leftover", "namespace", ns, "name", obj.GetName(), "error", err.Error())
		}
	}
	deleteNamespaceIfEmpty(ctx, h.client, h.restConfig, h.log, ns, h.settle, h.poll)
	return nil
}

// CleanIngressNginxNamespace does what Cleanup does after the uninstall, for
// a cluster where ingress-nginx is already gone (the ClusterConfig
// migration ingress-nginx-namespace). Best effort, only logged; without cfg
// it only deletes the known leftovers.
func CleanIngressNginxNamespace(ctx context.Context, c client.Client, cfg *rest.Config, log logr.Logger) {
	h := &IngressNginxHook{client: c, log: log, restConfig: cfg}
	_ = h.Cleanup(ctx, "ingress-nginx", k4allv1alpha1.ClusterConfigSpec{})
}
