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
// goes through it from then on. An uninstall deletes the DaemonSet, the
// ServiceAccount and the NetworkAttachmentDefinitions, and leaves that file:
// the node then hands every new pod, also one that asks for no secondary
// network, to a Multus the API server no longer knows, and the pod stays in
// ContainerCreating ("error waiting for pod: Unauthorized"). The pods that
// run go on, the node is Ready, every component says Skipped: nobody notices
// before the next pod start (seen on a lab node; an operator up to
// v0.8.0-rc.1 did this in 16 seconds, and with a bridge, an attachment and a
// pod on it still there).
//
// The operator cannot clean a node's directory yet. So it refuses the edit:
// while Multus is installed and the field is off, it works with the field
// on. Multus and OVS CNI stay installed and managed, Cilium keeps
// cni.exclusive off, the ClusterConfig says so in ConditionSecondaryNetworks,
// and the field put back to true ends it. Turning the feature on is never
// refused, nor is the field off on a cluster that has no Multus of k4all's
// (multusInstalled).
//
// A cluster an earlier operator already left that way has no Multus any
// more, and nothing in the API tells it from one that never had the feature:
// the operator says nothing there, and installs nothing.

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
// one the release marks Removed: k4all uninstalls it then, whatever the
// feature says, and a condition that says it stays would not be true.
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

// secondaryNetworksChangeRefusal answers "can k4all carry out this change of
// features.ovsCni.enabled on a running cluster?": "" when it can, else why
// not. It is the one place that decides: what removes Multus from the nodes
// starts where decideOVSCNI asks, once this returns "" for a removal.
//
// Today it refuses the removal, always, and nothing else.
func secondaryNetworksChangeRefusal(installed, wanted bool) string {
	if !installed || wanted {
		return ""
	}
	return "features.ovsCni.enabled cannot be turned off on a running cluster yet: Multus is installed, and removing it " +
		"would leave its CNI configuration on every node, where no new pod could start. Multus and OVS CNI stay installed " +
		"and managed. The removal comes in a later release."
}

// ovsCNIDecision is what the operator does about features.ovsCni.
type ovsCNIDecision struct {
	// enabled is the feature the reconcile works with: the spec's, or on
	// while its removal is refused.
	enabled bool
	// refused is the message of ConditionSecondaryNetworks; "" when the
	// reconcile does what the field says.
	refused string
}

// decideOVSCNI is what the operator does about features.ovsCni: wanted is
// the spec's, installed whether the cluster has Multus.
func decideOVSCNI(wanted, installed bool) ovsCNIDecision {
	why := secondaryNetworksChangeRefusal(installed, wanted)
	if why == "" {
		// The removal starts here, once there is one.
		return ovsCNIDecision{enabled: wanted}
	}
	return ovsCNIDecision{enabled: true, refused: why + " Set the field back to true."}
}

// condition is ConditionSecondaryNetworks, and whether the ClusterConfig
// has it.
func (d ovsCNIDecision) condition(generation int64) (metav1.Condition, bool) {
	if d.refused == "" {
		return metav1.Condition{}, false
	}
	return metav1.Condition{
		Type:               k4allv1alpha1.ConditionSecondaryNetworks,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: generation,
		Reason:             k4allv1alpha1.ReasonRefused,
		Message:            d.refused,
	}, true
}
