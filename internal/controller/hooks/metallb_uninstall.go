package hooks

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// MetalLB's uninstall deletes the objects of its manifest, its CRDs among
// them, and every address pool, advertisement and BGP object of the cluster
// goes with those. On Cilium an edit of the ingress alone starts it: k4all
// runs MetalLB there only for the ingress's dedicated IPs
// (engine.MetalLBWanted). So MetalLB stays while an object is left that k4all
// did not write (gpillon/k4all-operator#177).

// The objects k4all writes, in metalLBNamespace (PostInstall).
const (
	ingressPoolName          = "k4all-ingress-pool" // an IPAddressPool
	ingressAdvertisementName = "k4all-l2adv"        // an L2Advertisement
)

// metalLBKind is a kind an admin configures MetalLB with.
type metalLBKind struct {
	workloadKind
	crd string
}

// metalLBKinds are the kinds of MetalLB's CRDs that hold configuration. The
// others are what MetalLB reports, and writes itself while it runs:
// ConfigurationState, ServiceL2Status and ServiceBGPStatus. They hold nothing.
var metalLBKinds = []metalLBKind{
	{workloadKind{metalLBList("v1beta1", "IPAddressPool"), "IPAddressPool", "IPAddressPools"}, "ipaddresspools.metallb.io"},
	{workloadKind{metalLBList("v1beta1", "L2Advertisement"), "L2Advertisement", "L2Advertisements"}, "l2advertisements.metallb.io"},
	{workloadKind{metalLBList("v1beta1", "BGPAdvertisement"), "BGPAdvertisement", "BGPAdvertisements"}, "bgpadvertisements.metallb.io"},
	{workloadKind{metalLBList("v1beta2", "BGPPeer"), "BGPPeer", "BGPPeers"}, "bgppeers.metallb.io"},
	{workloadKind{metalLBList("v1beta1", "BFDProfile"), "BFDProfile", "BFDProfiles"}, "bfdprofiles.metallb.io"},
	{workloadKind{metalLBList("v1beta1", "Community"), "Community", "Communities"}, "communities.metallb.io"},
}

func metalLBList(version, kind string) schema.GroupVersionKind {
	return schema.GroupVersionKind{Group: "metallb.io", Version: version, Kind: kind + "List"}
}

// UninstallBlocked is UninstallBlockedFor a metallb component whose
// management is not known.
func (h *MetalLBHook) UninstallBlocked(ctx context.Context, name string) (string, error) {
	return h.UninstallBlockedFor(ctx, name, k4allv1alpha1.ComponentSpec{})
}

// UninstallBlockedFor refuses the uninstall of MetalLB while an object of
// metalLBKinds exists that k4all did not write, in any namespace: the CRDs
// go for the whole cluster. k4all's own pool and advertisement stay with
// MetalLB then, as they are: the pool gives an address only to a Service that
// asks for that one (ensureIPAddressPool), and none does once the ingress has
// let it go. The reason offers a dedicated IP as a way on, unless spec has
// management Removed, where it changes nothing.
func (h *MetalLBHook) UninstallBlockedFor(ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec) (string, error) {
	found := make([]workloadsFound, 0, len(metalLBKinds))
	for _, kind := range metalLBKinds {
		names, err := h.notWrittenByK4all(ctx, kind)
		if err != nil {
			return "", err
		}
		found = append(found, workloadsFound{kind.workloadKind, names})
	}
	reason := refusal(name, found)
	if reason == "" {
		return "", nil
	}
	reason += ". The uninstall deletes MetalLB's CRDs with every object of theirs, also what k4all did not make"
	if spec.Management != k4allv1alpha1.ComponentManagementRemoved {
		reason += ". On Cilium, a dedicated IP on the ingress (spec.ingress.traefik.dedicatedIP) keeps MetalLB too"
	}
	return reason, nil
}

// notWrittenByK4all lists the objects of kind that k4all did not write, as
// namespace/name. A kind whose CRD is not there has none.
func (h *MetalLBHook) notWrittenByK4all(ctx context.Context, kind metalLBKind) ([]string, error) {
	objs := &unstructured.UnstructuredList{}
	objs.SetGroupVersionKind(kind.list)
	err := h.client.List(ctx, objs)
	if kindNotServed(err) {
		return nil, h.withoutCRD(ctx, kind.crd, err)
	}
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", kind.one, err)
	}
	var names []string
	for i := range objs.Items {
		namespace, name := objs.Items[i].GetNamespace(), objs.Items[i].GetName()
		own := namespace == metalLBNamespace &&
			(kind.one == "IPAddressPool" && name == ingressPoolName ||
				kind.one == "L2Advertisement" && name == ingressAdvertisementName)
		if !own {
			names = append(names, namespace+"/"+name)
		}
	}
	return names, nil
}

// withoutCRD is nil when the CRD is not on the cluster, and an error when it
// is, or cannot be read. A List that answers "no such kind" does not say so by
// itself: discovery that is still starting answers the same, and so does a
// MetalLB that serves the kind in another version only, while the admin's
// objects are there.
func (h *MetalLBHook) withoutCRD(ctx context.Context, name string, listErr error) error {
	crd := &unstructured.Unstructured{}
	crd.SetAPIVersion("apiextensions.k8s.io/v1")
	crd.SetKind("CustomResourceDefinition")
	switch err := h.client.Get(ctx, types.NamespacedName{Name: name}, crd); {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("%w; and whether the CRD %s is there cannot be read: %v", listErr, name, err)
	}
	return fmt.Errorf("%w, though the CRD %s is there", listErr, name)
}
