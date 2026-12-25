package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CalicoHook handles post-install logic for Calico:
//   - Puts the pod network of ClusterConfig into the release's Installation
//     CR before it is applied (MutateManifest)
//   - Waits for the Tigera Operator CRDs to become available
//   - Creates the Installation CR with the pod CIDR from ClusterConfig
//   - Creates the APIServer CR
//   - Makes a node's InternalIP Calico's address of the node, once (Sync)
//
// Mirrors the logic from setup-cni-calico.sh (applying calico-resources.yaml).
type CalicoHook struct {
	BaseHook
	client client.Client
	log    logr.Logger
}

func NewCalicoHook(c client.Client, log logr.Logger) *CalicoHook {
	return &CalicoHook{client: c, log: log}
}

func (h *CalicoHook) PostInstall(ctx context.Context, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) error {
	podCIDR := podNetwork(config)

	if err := h.ensureInstallation(ctx, podCIDR); err != nil {
		return fmt.Errorf("ensure Calico Installation: %w", err)
	}

	if err := h.ensureAPIServer(ctx); err != nil {
		return fmt.Errorf("ensure Calico APIServer: %w", err)
	}

	h.log.Info("Calico post-install complete", "podCIDR", podCIDR)
	return nil
}

// calicoIPPools is the ipPools of k4all's Installation: one pool, the
// cluster's pod network. The release's Installation gets it before its apply
// (MutateManifest), and PostInstall writes the same again.
func calicoIPPools(podCIDR string) []interface{} {
	return []interface{}{
		map[string]interface{}{
			"blockSize":     float64(22),
			"cidr":          podCIDR,
			"encapsulation": "VXLANCrossSubnet",
			"natOutgoing":   "Enabled",
			"nodeSelector":  "all()",
		},
	}
}

// MutatesManifest implements ManifestMutator: the Installation.
func (h *CalicoHook) MutatesManifest(obj *unstructured.Unstructured) bool {
	gvk := obj.GroupVersionKind()
	return gvk.Group == "operator.tigera.io" && gvk.Kind == "Installation" && obj.GetName() == "default"
}

// MutateManifest implements ManifestMutator: the release's Installation gets
// the cluster's pool in the place of its own, which has k4all's default pod
// network. Applied as it is, it asked Calico for that network on a cluster
// with another one, until PostInstall wrote the cluster's: some milliseconds,
// but until an apply succeeded where this one failed in between, or where the
// tigera operator wrote back the pools it had just read (k4all-operator#213).
//
// The hash of the component does not cover this: an operator that brings it
// applies nothing again.
func (h *CalicoHook) MutateManifest(_ context.Context, _ k4allv1alpha1.ComponentSpec,
	config k4allv1alpha1.ClusterConfigSpec, desired, _ *unstructured.Unstructured) error {
	if err := unstructured.SetNestedSlice(desired.Object, calicoIPPools(podNetwork(config)), "spec", "calicoNetwork", "ipPools"); err != nil {
		return fmt.Errorf("set the pod network of Calico's Installation: %w", err)
	}
	return nil
}

// ensureInstallation writes the Installation after the apply. Every release
// has one in its manifests, with the same content by then (MutateManifest):
// this is for a ReleaseManifest that has none.
func (h *CalicoHook) ensureInstallation(ctx context.Context, podCIDR string) error {
	installation := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "operator.tigera.io/v1",
			"kind":       "Installation",
			"metadata": map[string]interface{}{
				"name": "default",
			},
			"spec": map[string]interface{}{
				"flexVolumePath": "/opt/libexec/kubernetes/kubelet-plugins/volume/exec/",
				"calicoNetwork": map[string]interface{}{
					"ipPools": calicoIPPools(podCIDR),
				},
			},
		},
	}

	return h.applyWithRetry(ctx, installation, "Installation")
}

func (h *CalicoHook) ensureAPIServer(ctx context.Context) error {
	apiServer := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "operator.tigera.io/v1",
			"kind":       "APIServer",
			"metadata": map[string]interface{}{
				"name": "default",
			},
			"spec": map[string]interface{}{},
		},
	}

	return h.applyWithRetry(ctx, apiServer, "APIServer")
}

// calicoNodeAddressAnnotation, on the Installation, says that k4all set how
// Calico finds a node's address there, and to what. k4all sets it once: from
// then on the method is the admin's, firstFound included.
const calicoNodeAddressAnnotation = "k4all.magesgate.com/node-address-autodetection"

// calicoNodeInternalIP is the method that takes the address Kubernetes has
// for the node (nodeAddressAutodetectionV4.kubernetes).
const calicoNodeInternalIP = "NodeInternalIP"

// Sync implements Syncer: Calico's address of a node becomes the node's
// InternalIP, on a new cluster and on one that runs already
// (k4all-operator#209).
//
// k4all named no method before v0.8.2, and the tigera operator writes its
// default into the Installation then: firstFound, the first address on the
// newest interface, looked for again every minute. So a ClusterNetwork with
// nodeAccess, or a new NIC, took the pods' traffic between nodes with it.
//
// Only an Installation with no method, or with firstFound, is changed, and
// only once (calicoNodeAddressAnnotation). Any other method is an admin's,
// and so is firstFound false or an empty one: Calico then looks for no
// address. The change rolls calico-node, one node at a time.
//
// It is here and not in PostInstall with a values revision: that applies the
// whole component again on every cluster, its manifests fetched from the
// internet, for one field.
func (h *CalicoHook) Sync(ctx context.Context, _ k4allv1alpha1.ComponentSpec, _ k4allv1alpha1.ClusterConfigSpec) (time.Duration, error) {
	installation, found, err := getOperatorCR(ctx, h.client, "operator.tigera.io/v1", "Installation",
		types.NamespacedName{Name: "default"})
	if err != nil || !found || installation.GetDeletionTimestamp() != nil {
		return 0, err
	}
	if _, done := installation.GetAnnotations()[calicoNodeAddressAnnotation]; done {
		return 0, nil
	}
	path := []string{"spec", "calicoNetwork", "nodeAddressAutodetectionV4"}
	_, set, _ := unstructured.NestedFieldNoCopy(installation.Object, path...)
	firstFound, _, _ := unstructured.NestedBool(installation.Object, append(path, "firstFound")...)
	if set && !firstFound {
		return 0, nil
	}
	// One method at most is valid: firstFound goes in the same patch, also
	// when it is not there yet (the tigera operator may write it meanwhile).
	patch, err := json.Marshal(map[string]interface{}{
		"metadata": map[string]interface{}{
			"annotations": map[string]interface{}{calicoNodeAddressAnnotation: calicoNodeInternalIP},
		},
		"spec": map[string]interface{}{
			"calicoNetwork": map[string]interface{}{
				"nodeAddressAutodetectionV4": map[string]interface{}{
					"firstFound": nil,
					"kubernetes": calicoNodeInternalIP,
				},
			},
		},
	})
	if err != nil {
		return 0, err
	}
	if err := h.client.Patch(ctx, installation, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return 0, fmt.Errorf("set Calico's address of the nodes to their InternalIP: %w", err)
	}
	h.log.Info("Calico takes each node's InternalIP as its address, calico-node rolls out", "firstFoundBefore", firstFound)
	return 0, nil
}

// Cleanup removes Calico CRs so the Tigera operator can tear down child resources.
func (h *CalicoHook) Cleanup(ctx context.Context, name string, config k4allv1alpha1.ClusterConfigSpec) error {
	h.log.Info("cleaning up calico custom resources")

	toDelete := []struct {
		apiVersion, kind, name string
	}{
		{"operator.tigera.io/v1", "APIServer", "default"},
		{"operator.tigera.io/v1", "Installation", "default"},
	}

	for _, res := range toDelete {
		obj := &unstructured.Unstructured{}
		obj.SetAPIVersion(res.apiVersion)
		obj.SetKind(res.kind)
		obj.SetName(res.name)
		if err := h.client.Delete(ctx, obj); err != nil {
			h.log.V(1).Info("calico cleanup delete", "kind", res.kind, "name", res.name, "error", err)
		} else {
			h.log.Info("deleted calico resource", "kind", res.kind, "name", res.name)
		}
	}

	return nil
}

func (h *CalicoHook) applyWithRetry(ctx context.Context, obj *unstructured.Unstructured, kind string) error {
	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		patchData, err := json.Marshal(obj.Object)
		if err != nil {
			return err
		}

		existing := obj.DeepCopy()
		key := types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}
		getErr := h.client.Get(waitCtx, key, existing)

		if getErr != nil {
			// CRD might not be registered yet; try creating and retry on failure
			if createErr := h.client.Create(waitCtx, obj.DeepCopy()); createErr != nil {
				h.log.V(1).Info("retrying create (CRD may not be ready)", "kind", kind, "error", createErr)
				select {
				case <-waitCtx.Done():
					return fmt.Errorf("timed out creating %s: last error: %w", kind, createErr)
				case <-ticker.C:
					continue
				}
			}
			h.log.Info("created resource", "kind", kind, "name", obj.GetName())
			return nil
		}

		// Resource exists, patch it
		return h.client.Patch(waitCtx, existing, client.RawPatch(types.MergePatchType, patchData))
	}
}
