package hooks

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// +kubebuilder:rbac:groups=apiregistration.k8s.io,resources=apiservices,verbs=get;list;create;patch;delete
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;delete

// HangarGuestBridgeHook removes Hangar's guest bridge (features.virt.hangar.
// guestBridge false, or virt off), and says in the component's status when
// its APIService stays unavailable.
//
// The bridge serves the aggregated API subresources.hangar.magesgate.com
// (the Guest and Files tabs) from a DaemonSet in hangar-system. An APIService
// whose server is gone makes the cluster's API discovery incomplete: kubectl
// warns, and namespace deletions wait. So the removal deletes the APIService
// first, then the bundle's other objects but its Namespace, which it shares
// with the node agent (hangar-node-agent), then what the bridge created
// itself; the namespace goes once neither bundle has objects in it.
//
// The bridge sets the APIService's caBundle to its own CA (a merge patch, as
// its own field manager). The bundle has none, so k4all's server-side apply
// never owns the field and leaves it as the bridge set it.
type HangarGuestBridgeHook struct {
	BaseHook
	client client.Client
	log    logr.Logger
	// restConfig reaches the API server directly, for the namespace check.
	restConfig *rest.Config
	// How long and how often the namespace check waits for what the removal
	// is still deleting; 0 means the defaults (tests shorten them).
	settle, poll time.Duration
	now          func() time.Time
}

func NewHangarGuestBridgeHook(c client.Client, log logr.Logger) *HangarGuestBridgeHook {
	return &HangarGuestBridgeHook{client: c, log: log, now: time.Now}
}

const (
	// hangarGuestBridgeLabel is the label app.kubernetes.io/name of the
	// bridge's objects, but its Namespace.
	hangarGuestBridgeLabel = "hangar-guest-bridge"
	// hangarGuestBridgeAPIService is the bridge's APIService.
	hangarGuestBridgeAPIService = "v1alpha1.subresources.hangar.magesgate.com"
	// The Secret of the bridge's CA and serving certificate, and the Lease
	// whose holder renews them: the bridge creates both in its namespace,
	// with its label, and no manifest lists them.
	hangarGuestBridgeTLSSecret = "hangar-guest-bridge-tls"
	hangarGuestBridgeLease     = "hangar-guest-bridge"
	// guestBridgeUnavailableAfter is how long the APIService may be
	// unavailable before the component's status says so: on a fresh install
	// it is, until a bridge pod is ready (its image pulled, its certificate
	// made).
	guestBridgeUnavailableAfter = 10 * time.Minute
)

var apiServiceGVK = schema.GroupVersionKind{Group: "apiregistration.k8s.io", Version: "v1", Kind: "APIService"}

// RemovesByManifests implements ManifestRemover.
func (h *HangarGuestBridgeHook) RemovesByManifests() {}

// Remove deletes the APIServices of the bridge's manifest (the release's
// file at the component's version) and waits for them to be gone; then the
// manifest's other objects but its Namespace; then the bridge's certificate
// Secret and Lease in the namespace of its DaemonSet, after its Role and
// ServiceAccount, so a pod on its way out cannot create them again; then the
// namespace, unless the node agent has objects in it or anything else k4all
// did not create is left in it (deleteHangarNamespace). Without the manifest
// it deletes nothing and fails, and an APIService still there (a finalizer)
// fails it before anything else goes: the component stays, and the next
// reconcile tries again.
func (h *HangarGuestBridgeHook) Remove(ctx context.Context, spec k4allv1alpha1.ComponentSpec, _ k4allv1alpha1.ClusterConfigSpec) error {
	objects, err := engine.ManifestObjects(ctx, DownloadSource(h.client), spec)
	if err != nil {
		return fmt.Errorf("read the guest bridge's manifest: %w", err)
	}
	if err := deleteAPIServices(ctx, h.client, objects, "the guest bridge"); err != nil {
		return err
	}
	var namespaces, bridgeNamespaces []string
	var errs []error
	for i := len(objects) - 1; i >= 0; i-- {
		obj := &objects[i]
		switch obj.GetKind() {
		case kindNamespace:
			namespaces = append(namespaces, obj.GetName())
			continue
		case apiServiceGVK.Kind:
			continue // deleted first
		case daemonSetKind:
			if !slices.Contains(bridgeNamespaces, obj.GetNamespace()) {
				bridgeNamespaces = append(bridgeNamespaces, obj.GetNamespace())
			}
		}
		err := h.client.Delete(ctx, obj, client.PropagationPolicy(metav1.DeletePropagationBackground))
		if err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("delete %s %s/%s: %w", obj.GetKind(), obj.GetNamespace(), obj.GetName(), err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for _, ns := range bridgeNamespaces {
		for kind, obj := range map[string]client.Object{
			"Secret": &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: hangarGuestBridgeTLSSecret}},
			"Lease":  &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: hangarGuestBridgeLease}},
		} {
			if err := h.client.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
				errs = append(errs, fmt.Errorf("delete %s %s/%s: %w", kind, ns, obj.GetName(), err))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for _, ns := range namespaces {
		deleteHangarNamespace(ctx, h.client, h.restConfig, h.log, ns, hangarGuestBridgeLabel, h.settle, h.poll)
	}
	return nil
}

// deleteAPIServices deletes the APIServices of objects, the manifest of what
// is removed, and fails while one is still there: discovery must never point
// at a Service that is going away.
func deleteAPIServices(ctx context.Context, c client.Client, objects []unstructured.Unstructured, removed string) error {
	for i := range objects {
		obj := &objects[i]
		if obj.GroupVersionKind().GroupKind() != apiServiceGVK.GroupKind() {
			continue
		}
		err := c.Delete(ctx, obj)
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("delete APIService %s: %w", obj.GetName(), err)
		}
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(obj.GroupVersionKind())
		switch err := c.Get(ctx, client.ObjectKeyFromObject(obj), live); {
		case apierrors.IsNotFound(err):
		case err != nil:
			return fmt.Errorf("read APIService %s: %w", obj.GetName(), err)
		default:
			return fmt.Errorf("APIService %s is still being deleted (finalizers %v): %s's other objects go once it is gone",
				obj.GetName(), live.GetFinalizers(), removed)
		}
	}
	return nil
}

// Sync says in the component's status that the bridge's APIService is
// unavailable, once it has not been Available for
// guestBridgeUnavailableAfter (since its Available condition last changed,
// or since it was created when it has none yet), and asks to run again when
// that time comes. A failure is its message, which the next Sync that finds
// it Available clears. An APIService that is not there reports nothing.
func (h *HangarGuestBridgeHook) Sync(ctx context.Context, _ k4allv1alpha1.ComponentSpec, _ k4allv1alpha1.ClusterConfigSpec) (time.Duration, error) {
	as := &unstructured.Unstructured{}
	as.SetGroupVersionKind(apiServiceGVK)
	err := h.client.Get(ctx, client.ObjectKey{Name: hangarGuestBridgeAPIService}, as)
	switch {
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		return 0, nil
	case err != nil:
		return 0, fmt.Errorf("read APIService %s: %w", hangarGuestBridgeAPIService, err)
	}
	available := apiServiceCondition(as, "Available")
	if available.Status == metav1.ConditionTrue {
		return 0, nil
	}
	since := available.LastTransitionTime.Time
	if since.IsZero() {
		since = as.GetCreationTimestamp().Time
	}
	down := h.now().Sub(since)
	if down < guestBridgeUnavailableAfter {
		return guestBridgeUnavailableAfter - down, nil
	}
	why := ""
	if available.Reason != "" {
		why = fmt.Sprintf(" (%s: %s)", available.Reason, available.Message)
	}
	server := ""
	if ns, name := apiServiceBackend(as); name != "" {
		server = fmt.Sprintf("; see the pods behind Service %s/%s", ns, name)
	}
	return 0, fmt.Errorf("APIService %s unavailable for %s%s: the cluster's API discovery is incomplete until it is back%s",
		hangarGuestBridgeAPIService, minutes(down), why, server)
}

// apiServiceCondition is the condition of type t of an APIService; one with
// an empty status when it has none.
func apiServiceCondition(as *unstructured.Unstructured, t string) metav1.Condition {
	conditions, _, _ := unstructured.NestedSlice(as.Object, "status", "conditions")
	for _, raw := range conditions {
		c, ok := raw.(map[string]interface{})
		if !ok || c["type"] != t {
			continue
		}
		cond := metav1.Condition{Type: t}
		cond.Status = metav1.ConditionStatus(stringField(c, "status"))
		cond.Reason = stringField(c, "reason")
		cond.Message = stringField(c, "message")
		if at, err := time.Parse(time.RFC3339, stringField(c, "lastTransitionTime")); err == nil {
			cond.LastTransitionTime = metav1.NewTime(at)
		}
		return cond
	}
	return metav1.Condition{Type: t}
}

func stringField(m map[string]interface{}, key string) string {
	s, _ := m[key].(string)
	return s
}

// apiServiceBackend is the Service an APIService sends its calls to.
func apiServiceBackend(as *unstructured.Unstructured) (namespace, name string) {
	namespace, _, _ = unstructured.NestedString(as.Object, "spec", "service", "namespace")
	name, _, _ = unstructured.NestedString(as.Object, "spec", "service", "name")
	return namespace, name
}

// minutes writes d to the minute: 12m, 1h5m.
func minutes(d time.Duration) string {
	s := d.Truncate(time.Minute).String()
	return strings.TrimSuffix(s, "0s")
}
