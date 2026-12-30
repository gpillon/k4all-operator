package hooks

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// +kubebuilder:rbac:groups=cloister.magesgate.com,resources=hostedclusters;hosts;bootmedia,verbs=list
// +kubebuilder:rbac:groups=cloister.magesgate.com,resources=cloisterconfigs,verbs=create;patch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters,verbs=list
// +kubebuilder:rbac:groups=kamaji.clastix.io,resources=tenantcontrolplanes,verbs=list

// Cloister runs Kubernetes clusters inside this one. k4all installs it as
// two components of the gate cloister, from the files of its GitHub
// Release: the engine (Cluster API's core, its kubeadm bootstrap provider
// and Kamaji), then Cloister itself on top of it. The boot server for
// physical machines is a third one, with a gate of its own (CloisterBootHook).
const (
	// CloisterEngineComponent is the component of cloister-engine.yaml.
	CloisterEngineComponent = "cloister-engine"
	// CloisterComponent is the component of cloister-cluster.yaml.
	CloisterComponent = "cloister"

	cloisterGroup = "cloister.magesgate.com"
)

// hostedClusterKinds hold Cloister: a HostedCluster's control plane, etcd
// and nodes run on without it, but nothing scales, repairs, upgrades or
// deletes them any more (its finalizer is Cloister's).
var hostedClusterKinds = []servedKind{
	{kind: "HostedCluster", group: cloisterGroup, versions: []string{"v1alpha1"}},
}

// cloisterEngineKinds hold the engine: what Cloister makes of each
// HostedCluster, and the clusters somebody runs on Cluster API or Kamaji
// without Cloister.
var cloisterEngineKinds = []servedKind{
	{kind: "Cluster", group: "cluster.x-k8s.io", versions: []string{"v1beta2", "v1beta1"}},
	{kind: "TenantControlPlane", group: "kamaji.clastix.io", versions: []string{"v1alpha1"}},
}

// cloisterNamespacedKinds are the objects of Cloister's admins in its
// namespace: the physical machines they registered, and the boot media those
// start from. They keep the namespace (Remove). A Host has a finalizer of
// Cloister's, so without Cloister the namespace would never go.
var cloisterNamespacedKinds = []servedKind{
	{kind: "Host", group: cloisterGroup, versions: []string{"v1alpha1"}},
	{kind: "BootMedia", group: cloisterGroup, versions: []string{"v1alpha1"}},
}

// CloisterHook guards and removes one of Cloister's two components. Both
// have the gate cloister, so while one refuses its uninstall both stay, and
// Cloister goes before the engine it depends on.
type CloisterHook struct {
	BaseHook
	client client.Client
	log    logr.Logger
	// heldBy are the kinds whose objects refuse the uninstall.
	heldBy []servedKind
	// keeps tells whether a removal leaves obj in the cluster, for a component
	// that shares it (cloister_boot_hook.go). nil: none does.
	keeps func(obj *unstructured.Unstructured) bool
}

// NewCloisterHook is the hook of the component cloister.
func NewCloisterHook(c client.Client, log logr.Logger) *CloisterHook {
	return &CloisterHook{client: c, log: log, heldBy: hostedClusterKinds}
}

// NewCloisterEngineHook is the hook of the component cloister-engine.
func NewCloisterEngineHook(c client.Client, log logr.Logger) *CloisterHook {
	return &CloisterHook{client: c, log: log, heldBy: cloisterEngineKinds}
}

// clustersNamed is how many clusters a refusal names; the rest are counted.
const clustersNamed = 5

// UninstallBlocked refuses the uninstall while a cluster of heldBy exists, in
// any namespace, one being deleted included: its deletion needs the
// component. Empty once none is left, or the cluster does not serve their
// APIs.
func (h *CloisterHook) UninstallBlocked(ctx context.Context, name string) (string, error) {
	held, err := h.objects(ctx, h.heldBy, "")
	if err != nil || len(held) == 0 {
		return "", err
	}
	verb := "exists"
	if len(held) > 1 {
		verb = "exist"
	}
	if len(held) > clustersNamed {
		held = append(held[:clustersNamed:clustersNamed], fmt.Sprintf("%d more", len(held)-clustersNamed))
	}
	return fmt.Sprintf("%s %s, and uninstalling %s would leave control planes and nodes running with nothing to "+
		"manage or delete them: turn Cloister back on, or delete the clusters first, hosted clusters in Cloister "+
		"(that destroys them, with their data)", strings.Join(held, ", "), verb, name), nil
}

// objects lists the objects of kinds as "<kind> <namespace>/<name>", in
// namespace, or in all of them when it is empty.
func (h *CloisterHook) objects(ctx context.Context, kinds []servedKind, namespace string) ([]string, error) {
	var found []string
	for _, kind := range kinds {
		items, err := listServed(ctx, h.client, kind)
		if err != nil {
			return nil, err
		}
		for i := range items {
			if namespace != "" && items[i].GetNamespace() != namespace {
				continue
			}
			found = append(found, kind.kind+" "+strings.TrimPrefix(items[i].GetNamespace()+"/"+items[i].GetName(), "/"))
		}
	}
	return found, nil
}

// RemovesByManifests implements ManifestRemover.
func (h *CloisterHook) RemovesByManifests() {}

// Remove deletes the objects of the component's manifest (the release's file
// at the component's version), the last first, but keeps:
//   - the CRDs, as Helm keeps a chart's and the snapshot controller's hook
//     its own: deleting them would delete every object of theirs, a
//     HostedCluster made since UninstallBlocked looked included, and Cluster
//     API's may have been there before k4all;
//   - a namespace that holds objects of Cloister's admins
//     (cloisterNamespacedKinds), with what is left in it;
//   - what another component of Cloister needs (keeps).
//
// The APIServices go before everything else, as the guest bridge's: without
// the server behind one, the cluster's API discovery is incomplete. Without
// the manifest it deletes nothing and fails, and the next reconcile tries
// again. The reconciler calls it once UninstallBlocked lets the uninstall go
// on.
func (h *CloisterHook) Remove(ctx context.Context, spec k4allv1alpha1.ComponentSpec, _ k4allv1alpha1.ClusterConfigSpec) error {
	objects, err := engine.ManifestObjects(ctx, DownloadSource(h.client), spec)
	if err != nil {
		return fmt.Errorf("read the component's manifest: %w", err)
	}
	if h.keeps != nil {
		objects = slices.DeleteFunc(objects, func(obj unstructured.Unstructured) bool { return h.keeps(&obj) })
	}
	if err := deleteAPIServices(ctx, h.client, objects, "Cloister"); err != nil {
		return err
	}
	var errs []error
	for i := len(objects) - 1; i >= 0; i-- {
		obj := &objects[i]
		switch obj.GetKind() {
		case apiServiceGVK.Kind:
			continue // deleted first
		case "CustomResourceDefinition":
			continue
		case kindNamespace:
			kept, err := h.objects(ctx, cloisterNamespacedKinds, obj.GetName())
			if err != nil {
				errs = append(errs, fmt.Errorf("cannot tell whether namespace %s may go: %w", obj.GetName(), err))
				continue
			}
			if len(kept) > 0 {
				h.log.Info("namespace kept: it holds objects of Cloister's admins", "namespace", obj.GetName(), "objects", kept)
				continue
			}
		}
		err := h.client.Delete(ctx, obj, client.PropagationPolicy(metav1.DeletePropagationBackground))
		if err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
			errs = append(errs, fmt.Errorf("delete %s %s/%s: %w", obj.GetKind(), obj.GetNamespace(), obj.GetName(), err))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	h.log.Info("removed; its CRDs kept, with their objects")
	return nil
}
