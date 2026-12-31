package controller

import (
	"context"
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// features.ovsCni turned off on a running cluster.
//
// The feature installs Multus and OVS CNI. Multus's pod writes its CNI
// configuration into /etc/cni/net.d of its node, first in the directory, with
// the token of its ServiceAccount beside it, and every pod start on the node
// goes through it from then on, also of a pod that asks for no secondary
// network. That file without Multus stops every new pod of the node
// ("error waiting for pod: Unauthorized"), while the pods that run go on and
// the node is Ready.
//
// So the operator removes Multus only after its file is off every node
// (multus_removal.go), and starts only when nothing needs Multus and every
// node can be reached (multusHolds). Until then it refuses the edit: it works
// with the field on, Multus and OVS CNI stay installed and managed, and the
// ClusterConfig says why in ConditionSecondaryNetworks. It asks again at every
// reconcile, also once the removal has begun: what comes to need Multus before
// it is gone stops the removal, and Multus writes its files again. Turning the
// feature on is never refused, nor is the field off on a cluster that has no
// Multus of k4all's (multusInstalled).
//
// A cluster that an operator before v0.8.0 left without Multus and with its
// file on the nodes cannot be told in the API from one that never had the
// feature: the operator says nothing there, and installs nothing.

const (
	// multusComponent is Multus in the release, and multusDaemonSet its
	// DaemonSet, as its published manifest names it.
	multusComponent = "multus-cni"
	multusDaemonSet = "kube-multus-ds"
)

// multusInstalled tells whether the cluster has a Multus that k4all would
// uninstall with the feature: the release lists it as k4all's to manage, its
// DaemonSet is there (one that is being deleted too), and it is k4all's: the
// release says that k4all installed it, or the DaemonSet has fields k4all
// applied.
//
// The DaemonSet has to be there. Without it no Multus runs, and whatever its
// pods left on the nodes is dead already; and a cluster whose feature is off
// and that has no DaemonSet must never get Multus again from this rule,
// whatever a stale status says (an operator that stopped between the
// uninstall and its status). A Multus somebody else installed, or one the
// release leaves to the admin (Unmanaged), is not k4all's to keep. Nor is
// one the release marks Removed: that is asked for whatever the feature says,
// and the component says itself what holds it (multusRemoval.UninstallBlocked).
func multusInstalled(ctx context.Context, c client.Reader, rm *k4allv1alpha1.ReleaseManifest) (bool, error) {
	spec, listed := rm.Spec.Components[multusComponent]
	status := rm.Status.Components[multusComponent]
	if !listed || spec.Management == k4allv1alpha1.ComponentManagementUnmanaged ||
		spec.Management == k4allv1alpha1.ComponentManagementRemoved || status.State == k4allv1alpha1.ComponentStateUnmanaged {
		return false, nil
	}
	ds := &appsv1.DaemonSet{}
	err := c.Get(ctx, types.NamespacedName{Namespace: metav1.NamespaceSystem, Name: multusDaemonSet}, ds)
	switch {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("cannot tell whether Multus is installed: read the DaemonSet %s/%s: %w",
			metav1.NamespaceSystem, multusDaemonSet, err)
	}
	return status.State == k4allv1alpha1.ComponentStateInstalled ||
		slices.ContainsFunc(ds.ManagedFields, func(m metav1.ManagedFieldsEntry) bool {
			return m.Manager == engine.FieldManager && m.Subresource == ""
		}), nil
}

// ovsCNIDecision is what the operator does about features.ovsCni.
type ovsCNIDecision struct {
	// enabled is the feature the reconcile works with: the spec's, or on
	// while its removal is refused.
	enabled bool
	// refused is the message of ConditionSecondaryNetworks while something
	// needs Multus, and removing while Multus is being removed; "" when the
	// cluster has what the field says.
	refused, removing string
}

// decideOVSCNI is what the operator does about features.ovsCni: wanted is
// the spec's, installed whether the cluster has Multus, holds why Multus must
// stay (multusHolds).
func decideOVSCNI(wanted, installed bool, holds string) ovsCNIDecision {
	if wanted || !installed || holds == "" {
		return ovsCNIDecision{enabled: wanted}
	}
	return ovsCNIDecision{enabled: true, refused: "features.ovsCni.enabled is false, and Multus and OVS CNI stay installed and " +
		"managed because of " + holds + ". k4all-operator removes them as soon as nothing holds them. To keep them, set the " +
		"field back to true."}
}

// multusRemoving is what the components say while Multus is removed: which
// nodes are not done. OVS CNI goes with Multus only when the feature is off.
func multusRemoving(rm *k4allv1alpha1.ReleaseManifest, enabled bool) string {
	for _, name := range []string{ovsCNIComponent, multusComponent} {
		if st := rm.Status.Components[name]; uninstallUnfinished(st) && (name == multusComponent || !enabled) {
			return "Multus and OVS CNI are being removed: " + st.Message
		}
	}
	return ""
}

// condition is ConditionSecondaryNetworks, and whether the ClusterConfig
// has it.
func (d ovsCNIDecision) condition(generation int64) (metav1.Condition, bool) {
	reason, message := k4allv1alpha1.ReasonRefused, d.refused
	if message == "" {
		reason, message = k4allv1alpha1.ReasonRemoving, d.removing
	}
	if message == "" {
		return metav1.Condition{}, false
	}
	return metav1.Condition{
		Type:               k4allv1alpha1.ConditionSecondaryNetworks,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: generation,
		Reason:             reason,
		Message:            message,
	}, true
}
