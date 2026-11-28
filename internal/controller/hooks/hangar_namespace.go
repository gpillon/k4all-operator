package hooks

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// hangarBundles are Hangar's bundles in hangar-system that k4all installs as
// components (hangar-node-agent, hangar-guest-bridge), by the label
// app.kubernetes.io/name of their objects. They share their Namespace object,
// and only it: removing one keeps the namespace while the other has objects
// in it (Hangar's README, "Cluster objects for distributions").
var hangarBundles = []string{hangarNodeAgentLabel, hangarGuestBridgeLabel}

// hangarBundleResources are where the bundles' objects in the namespace are:
// those of their manifests, and those their pods create (the guest bridge's
// Secret and Lease). Not pods, Endpoints or EndpointSlices: they go with
// their owner, and the endpoints controller copies a Service's labels.
var hangarBundleResources = []schema.GroupVersionResource{
	{Version: "v1", Resource: "serviceaccounts"},
	{Version: "v1", Resource: "configmaps"},
	{Version: "v1", Resource: "secrets"},
	{Version: "v1", Resource: "services"},
	{Group: "apps", Version: "v1", Resource: "daemonsets"},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"},
	{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"},
	{Group: "coordination.k8s.io", Version: "v1", Resource: "leases"},
}

// deleteHangarNamespace deletes ns, the namespace the removal of the Hangar
// bundle removed leaves, unless another Hangar bundle still has objects in
// it; then as deleteNamespaceIfEmpty, which keeps it too while anything else
// nobody cleans up is in it (hangar-passthrough, an admin's RoleBinding).
// Best effort, only logged; without cfg it does nothing.
func deleteHangarNamespace(ctx context.Context, c client.Client, cfg *rest.Config, log logr.Logger,
	ns, removed string, settle, poll time.Duration) {
	if cfg == nil {
		return
	}
	others, err := otherHangarBundleObjects(ctx, cfg, ns, removed)
	switch {
	case err != nil:
		log.Info("namespace kept: cannot tell whether another Hangar bundle is in it", "namespace", ns, "error", err.Error())
		return
	case len(others) > 0:
		log.Info("namespace kept: another Hangar bundle is installed in it", "namespace", ns, "objects", others)
		return
	}
	deleteNamespaceIfEmpty(ctx, c, cfg, log, ns, settle, poll)
}

// otherHangarBundleObjects lists, as "<resource>/<name>", the objects in ns
// of the Hangar bundles but removed, as namespaceLeftovers counts them: not
// those being deleted, or owned by another object. It reads the API server
// directly (metadata-only lists), and no discovery: the guest bridge's
// APIService, unavailable, makes discovery fail.
func otherHangarBundleObjects(ctx context.Context, cfg *rest.Config, ns, removed string) ([]string, error) {
	others := slices.DeleteFunc(slices.Clone(hangarBundles), func(b string) bool { return b == removed })
	if len(others) == 0 {
		return nil, nil
	}
	meta, err := metadata.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	selector := fmt.Sprintf("app.kubernetes.io/name in (%s)", strings.Join(others, ","))
	var left []string
	for _, gvr := range hangarBundleResources {
		objs, err := meta.Resource(gvr).Namespace(ns).List(ctx, metav1.ListOptions{LabelSelector: selector})
		if apierrors.IsNotFound(err) {
			continue // not served: nothing of that kind
		}
		if err != nil {
			return nil, fmt.Errorf("list %s in %s: %w", gvr.Resource, ns, err)
		}
		for _, o := range objs.Items {
			if o.DeletionTimestamp != nil || len(o.OwnerReferences) > 0 {
				continue
			}
			left = append(left, gvr.Resource+"/"+o.Name)
		}
	}
	return left, nil
}
