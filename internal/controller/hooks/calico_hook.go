package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CalicoHook handles post-install logic for Calico:
//   - Puts the pod network of ClusterConfig into the release's Installation
//     CR before it is applied, or the pools that Calico has (MutateManifest)
//   - Waits for the Tigera Operator CRDs to become available
//   - Creates the Installation CR with the pod CIDR from ClusterConfig, and
//     the APIServer CR, where the release has none (PostInstall)
//   - Makes a node's InternalIP Calico's address of the node, once: in the
//     Installation as it is created, or in the one that is there (Sync)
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

// PostInstall makes sure that there is an Installation with a pool, and an
// APIServer. Every release of k4all has both in its manifests, and the
// Installation has the cluster's pool by the time it is applied
// (MutateManifest): there is nothing to write then.
//
// What is there stays, whatever it holds. PostInstall does not only follow an
// apply: it runs again after a Sync that failed, so one short fault of the
// API server is enough. The whole list of pools written then took the pool
// of an admin out of it, and the tigera operator deletes such a pool with the
// pods in it (k4all-operator#214).
func (h *CalicoHook) PostInstall(ctx context.Context, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) error {
	podCIDR := podNetwork(config)

	if err := h.ensureInstallation(ctx, podCIDR); err != nil {
		return fmt.Errorf("ensure Calico Installation: %w", err)
	}

	if err := h.ensureAPIServer(ctx); err != nil {
		return fmt.Errorf("ensure Calico APIServer: %w", err)
	}

	h.log.Info("Calico post-install complete")
	return nil
}

// calicoIPPools is the ipPools of k4all's Installation: one pool, the
// cluster's pod network. An Installation without a list gets it before its
// apply (MutateManifest), or in PostInstall where the release has none.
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
// That is for a new Calico. An Installation that is there keeps its list of
// pools, an empty one too: from the install on it is the admin's. The tigera
// operator deletes a pool that leaves the list, with the network of the pods
// in it, and each apply of Calico did that to a second pool, or to the only
// one after a move to another (k4all-operator#214). So a later change of
// spec.cluster.podNetwork moves no pool, as with Cilium (ReadCiliumIPAM).
//
// The Installation also says from its first moment how Calico finds a node's
// address (keepOrSetNodeAddress).
//
// The hash of the component does not cover this: an operator that brings it
// applies nothing again.
func (h *CalicoHook) MutateManifest(_ context.Context, _ k4allv1alpha1.ComponentSpec,
	config k4allv1alpha1.ClusterConfigSpec, desired, live *unstructured.Unstructured) error {
	path := []string{"spec", "calicoNetwork", "ipPools"}
	pools := calicoIPPools(podNetwork(config))
	if live != nil {
		have, found, err := unstructured.NestedSlice(live.Object, path...)
		if err != nil {
			return fmt.Errorf("read the pools of Calico's Installation: %w", err)
		}
		if found {
			pools = have
		}
	}
	if err := unstructured.SetNestedSlice(desired.Object, pools, path...); err != nil {
		return fmt.Errorf("set the pools of Calico's Installation: %w", err)
	}
	return keepOrSetNodeAddress(desired, live)
}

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

	return h.createOrFillIn(ctx, installation)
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

	return h.createOrFillIn(ctx, apiServer)
}

// calicoNodeAddressAnnotation, on the Installation, says that k4all set how
// Calico finds a node's address there, and to what. k4all sets it once: from
// then on the method is the admin's, firstFound included.
const calicoNodeAddressAnnotation = "k4all.magesgate.com/node-address-autodetection"

// calicoNodeInternalIP is the method that takes the address Kubernetes has
// for the node (nodeAddressAutodetectionV4.kubernetes).
const calicoNodeInternalIP = "NodeInternalIP"

// calicoNodeAddressPath is where the Installation has the method.
var calicoNodeAddressPath = []string{"spec", "calicoNetwork", "nodeAddressAutodetectionV4"}

// keepOrSetNodeAddress gives desired, an Installation about to be applied, the
// method that takes a node's InternalIP when there is none in the cluster
// (live is nil). Written after the create, it met the default of the tigera
// operator, which patches firstFound into the object as it read it before: an
// Installation with both is not valid, and no calico-node is made
// (k4all-operator#300).
//
// The method and the annotation of an Installation that is there stay: an
// apply that leaves out what an apply wrote takes it away. A method in the
// release's own manifest is applied as it is.
func keepOrSetNodeAddress(desired, live *unstructured.Unstructured) error {
	_, named, err := unstructured.NestedMap(desired.Object, calicoNodeAddressPath...)
	if err != nil {
		return fmt.Errorf("read the node address method of the release's Installation: %w", err)
	}
	if live == nil {
		if named {
			return nil
		}
		return setNodeInternalIP(desired)
	}
	if value, done := live.GetAnnotations()[calicoNodeAddressAnnotation]; done {
		annotate(desired, calicoNodeAddressAnnotation, value)
	}
	have, found, err := unstructured.NestedMap(live.Object, calicoNodeAddressPath...)
	if err != nil {
		return fmt.Errorf("read the node address method of Calico's Installation: %w", err)
	}
	if named || !found {
		return nil
	}
	if firstFoundBesideAnother(have) {
		delete(have, "firstFound")
	}
	return unstructured.SetNestedMap(desired.Object, have, calicoNodeAddressPath...)
}

// setNodeInternalIP makes the node's InternalIP the method of installation,
// one that is not in the cluster yet, and says that k4all did it.
func setNodeInternalIP(installation *unstructured.Unstructured) error {
	annotate(installation, calicoNodeAddressAnnotation, calicoNodeInternalIP)
	return unstructured.SetNestedMap(installation.Object,
		map[string]interface{}{"kubernetes": calicoNodeInternalIP}, calicoNodeAddressPath...)
}

func annotate(obj *unstructured.Unstructured, name, value string) {
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[name] = value
	obj.SetAnnotations(annotations)
}

// firstFoundBesideAnother tells whether method, a nodeAddressAutodetectionV4,
// has the tigera operator's default next to a method that somebody named.
func firstFoundBesideAnother(method map[string]interface{}) bool {
	if firstFound, _ := method["firstFound"].(bool); !firstFound {
		return false
	}
	for _, value := range method {
		switch v := value.(type) {
		case string:
			if v != "" {
				return true
			}
		case []interface{}: // cidrs
			if len(v) > 0 {
				return true
			}
		}
	}
	return false
}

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
// firstFound next to another method is taken away whenever it is seen: Calico
// takes neither then. It is the default, written over a method that came in
// between, by an operator before this one too (k4all-operator#300). The tigera
// operator writes its default only where there is no method, so it does not
// come back.
//
// It is here and not in PostInstall with a values revision: that applies the
// whole component again on every cluster, its manifests fetched from the
// internet, for one field.
func (h *CalicoHook) Sync(ctx context.Context, _ k4allv1alpha1.ComponentSpec, _ k4allv1alpha1.ClusterConfigSpec) (time.Duration, error) {
	// A conflict: written since the read, so look again at what it has.
	return 0, retry.RetryOnConflict(retry.DefaultBackoff, func() error { return h.syncNodeAddress(ctx) })
}

func (h *CalicoHook) syncNodeAddress(ctx context.Context) error {
	installation, found, err := getOperatorCR(ctx, h.client, "operator.tigera.io/v1", "Installation",
		types.NamespacedName{Name: "default"})
	if err != nil || !found || installation.GetDeletionTimestamp() != nil {
		return err
	}
	method, set, _ := unstructured.NestedMap(installation.Object, calicoNodeAddressPath...)
	firstFound, _ := method["firstFound"].(bool)
	_, done := installation.GetAnnotations()[calicoNodeAddressAnnotation]

	// One method at most is valid, so firstFound goes in every patch. And
	// what was read must still be there: a method of an admin may come in
	// between.
	metadata := map[string]interface{}{"resourceVersion": installation.GetResourceVersion()}
	methodPatch := map[string]interface{}{"firstFound": nil}
	message := "Calico's default is taken away from beside the node address method that was set"
	if !firstFoundBesideAnother(method) {
		if done || (set && !firstFound) {
			return nil
		}
		metadata["annotations"] = map[string]interface{}{calicoNodeAddressAnnotation: calicoNodeInternalIP}
		methodPatch["kubernetes"] = calicoNodeInternalIP
		message = "Calico takes each node's InternalIP as its address, calico-node rolls out"
	}
	patch, err := json.Marshal(map[string]interface{}{
		"metadata": metadata,
		"spec": map[string]interface{}{
			"calicoNetwork": map[string]interface{}{"nodeAddressAutodetectionV4": methodPatch},
		},
	})
	if err != nil {
		return err
	}
	if err := h.client.Patch(ctx, installation, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("set Calico's address of the nodes: %w", err)
	}
	h.log.Info(message, "before", method)
	return nil
}

// The DaemonSet of Calico's agent, which the tigera operator makes from the
// Installation, and its container.
const (
	calicoNamespace     = "calico-system"
	calicoNodeDaemonSet = "calico-node"
)

// RolloutWaits and RolloutLimit implement RolloutReporter: the tigera
// operator replaces calico-node, one node after the other, once it runs
// itself. The tag of calico-node's image is Calico's version; an image with
// none (an ImageSet names digests) is not compared.
//
// The Installation's status.calicoVersion is not the sign: the tigera operator
// writes it only while everything of Calico is available, so never while a
// node is down. Without an Installation there is nothing to wait for.
func (h *CalicoHook) RolloutWaits(ctx context.Context, c client.Reader, version string) (string, bool) {
	_, found, err := getOperatorCR(ctx, c, "operator.tigera.io/v1", "Installation", types.NamespacedName{Name: "default"})
	if err != nil {
		return err.Error(), false
	}
	if !found {
		return "", false
	}
	return madeDaemonSetWaits(ctx, c, calicoNamespace, calicoNodeDaemonSet, func(pods corev1.PodSpec) string {
		for _, container := range pods.Containers {
			tag := imageTag(container.Image)
			if order, ok := engine.CompareVersions(tag, version); ok && order < 0 && container.Name == calicoNodeDaemonSet {
				return fmt.Sprintf("it is of %s, and its operator is rolling out %s", tag, version)
			}
		}
		return ""
	}, false), false
}

// RolloutLimit is 30 minutes, and a minute more for each node over 20: the
// pods are replaced one node after the other. It ends at the 45 minutes that
// k4all-upgrade waits for all components (componentsTimeoutMinutes).
func (h *CalicoHook) RolloutLimit(nodes int) time.Duration {
	return min(30*time.Minute+time.Duration(max(nodes-20, 0))*time.Minute, 45*time.Minute)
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

// createOrFillIn creates obj, or gives the object that is there the fields of
// obj it does not have (missingFields). It tries again for a while: the CRD
// may not be registered yet.
func (h *CalicoHook) createOrFillIn(ctx context.Context, obj *unstructured.Unstructured) error {
	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	kind, name := obj.GetKind(), obj.GetName()
	for {
		live, found, err := getOperatorCR(waitCtx, h.client, obj.GetAPIVersion(), kind, client.ObjectKeyFromObject(obj))
		switch {
		case err != nil:
			// Not known whether it is there: read again.
		case found:
			err := h.fillIn(waitCtx, obj, live)
			if apierrors.IsConflict(err) {
				continue // written since the read: look again at what it has
			}
			return err
		default:
			created := obj.DeepCopy()
			if h.MutatesManifest(created) {
				// Not in obj: fillIn would add it to another method.
				if err := setNodeInternalIP(created); err != nil {
					return err
				}
			}
			if err = h.client.Create(waitCtx, created); err == nil {
				h.log.Info("created resource", "kind", kind, "name", name)
				return nil
			}
		}
		h.log.V(1).Info("retrying (CRD may not be ready)", "kind", kind, "error", err)
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("timed out creating %s: last error: %w", kind, err)
		case <-ticker.C:
		}
	}
}

// fillIn writes the fields of obj that live does not have; nothing when it
// has them all, or is being deleted. The write is refused with a conflict
// when live is not the last version any more: the tigera operator writes its
// defaults, pools included, into an Installation without them.
func (h *CalicoHook) fillIn(ctx context.Context, obj, live *unstructured.Unstructured) error {
	fields := missingFields(obj.Object, live.Object)
	if len(fields) == 0 || live.GetDeletionTimestamp() != nil {
		return nil
	}
	fields["metadata"] = map[string]interface{}{"resourceVersion": live.GetResourceVersion()}
	patch, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	return h.client.Patch(ctx, live, client.RawPatch(types.MergePatchType, patch))
}

// missingFields are the fields of want that live does not have, as a merge
// patch. A field that is there is not in it, whatever its value: an empty
// list too.
func missingFields(want, live map[string]interface{}) map[string]interface{} {
	missing := map[string]interface{}{}
	for name, value := range want {
		have := live[name]
		if have == nil {
			missing[name] = value
			continue
		}
		wantFields, isObject := value.(map[string]interface{})
		haveFields, both := have.(map[string]interface{})
		if !isObject || !both {
			continue
		}
		if fields := missingFields(wantFields, haveFields); len(fields) > 0 {
			missing[name] = fields
		}
	}
	return missing
}
