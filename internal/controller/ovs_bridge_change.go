package controller

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/go-logr/logr"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// A change of spec.features.ovsBridge.enabled on a running cluster
// (gpillon/k4all-operator#145).
//
// The field used to be read as it is, by two readers:
//   - the NodeConfig reconcile, which writes each node the policy that moves
//     its address onto ovs-bridge. Off to on, every node got its policy at
//     once: no order, no wait for one node before the next, no confirmation
//     and no way back. On to off, nothing was removed;
//   - Cilium's values, which name ovs-bridge among its devices. On to off,
//     the name went while the nodes' addresses stayed on the bridge: an
//     agent that starts then finds no device and stops.
//
// The field now only says what the cluster is installed with. The operator
// notes that once on the ClusterConfig (OVSBridgeInstalledAnnotation), and
// both readers work with the note: an edit of the field afterwards changes
// nothing on the nodes, in either direction, and the ClusterConfig says that
// it is refused (ConditionMainBridge). The bridge on the nodes' main
// interface belongs to the Network page of the console (a NetworkBridge).
//
// One thing still reads the field: a node that has no policy gets one only
// when the note says "installed with the bridge" and the field is on too.
// The note can be true for a cluster that comes from an older operator with
// the field off, from one policy left on one node; the nodes that have none
// (they joined since, their bridge was removed by hand) must not get a
// bridge from the operator's upgrade.
//
// docs/cni-and-main-bridge.md says the same for an admin, with how to
// correct a note that is wrong.

// ovsBridgeNoted reads the note of features.ovsBridge.enabled as the cluster
// was installed; noted is false without one, or with a value that is
// neither "true" nor "false".
func ovsBridgeNoted(config *k4allv1alpha1.ClusterConfig) (installed, noted bool) {
	switch config.Annotations[k4allv1alpha1.OVSBridgeInstalledAnnotation] {
	case strconv.FormatBool(true):
		return true, true
	case strconv.FormatBool(false):
		return false, true
	}
	return false, false
}

// ovsBridgeInstalled says whether the cluster has the OVS bridge of
// features.ovsBridge: the note on the ClusterConfig, or, while it has none
// (a first install, a cluster that comes from an operator before v0.8.0),
// what the note will be: the field, or true when a node already has a
// policy of k4all for the bridge whatever the field says (the field was
// turned off under an operator that removed nothing).
//
// Once the network reconciler decided about the NetworkBridge of the main
// interface (MainBridgeSeededAnnotation, network_main_bridge.go), what it
// decided is the reference: the bridge is a NetworkBridge from then on, which
// the admin changes and removes on the Network page without touching the
// field, and without a refusal. The field stays what the install started
// with, and an edit of it is refused as before.
func ovsBridgeInstalled(ctx context.Context, c client.Reader, config *k4allv1alpha1.ClusterConfig) (bool, error) {
	if seeded, decided := mainBridgeSeeded(config); decided {
		return seeded, nil
	}
	if installed, noted := ovsBridgeNoted(config); noted {
		return installed, nil
	}
	if config.Spec.Features.OVSBridge.Enabled {
		return true, nil
	}
	return hasOVSBridgePolicies(ctx, c)
}

// hasOVSBridgePolicies tells whether some node has k4all's
// NodeNetworkConfigurationPolicy for ovs-bridge (nncpName); false on a
// cluster without nmstate.
func hasOVSBridgePolicies(ctx context.Context, c client.Reader) (bool, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(nncpGVK.GroupVersion().WithKind(nncpGVK.Kind + "List"))
	if err := c.List(ctx, list, client.MatchingLabels{managedByLabel: managedByK4all}); err != nil {
		if isNoMatchError(err) {
			return false, nil
		}
		return false, fmt.Errorf("list the NodeNetworkConfigurationPolicies of the OVS bridge: %w", err)
	}
	for i := range list.Items {
		if strings.HasPrefix(list.Items[i].GetName(), nncpName("")) {
			return true, nil
		}
	}
	return false, nil
}

// mainBridgeChangeRefusal answers "can k4all carry out this change of
// features.ovsBridge.enabled on a running cluster?": "" when it can, else
// why not, and where the bridge is changed in its place. It is the one
// place that decides: what takes the bridge of the install over, or gives
// the nodes' addresses back to their uplinks, starts where decideOVSBridge
// asks, once this returns "".
//
// Today it always refuses, in both directions: off to on would move every
// node's address onto a bridge at once, and nothing removes the bridge of
// the install yet.
func mainBridgeChangeRefusal(from, to bool) string {
	if from == to {
		return ""
	}
	return "features.ovsBridge.enabled only says what the install started with. " +
		"Change the bridge on the main interface on the Network page."
}

// ovsBridgeDecision is what the operator does about features.ovsBridge.
type ovsBridgeDecision struct {
	// wanted is spec.features.ovsBridge.enabled.
	wanted bool
	// installed is what the cluster has (ovsBridgeInstalled), and what the
	// operator works with.
	installed bool
	// refused is the message of ConditionMainBridge; "" when the field
	// is what the cluster has.
	refused string
}

// decideOVSBridge is what the operator does about features.ovsBridge:
// wanted is the spec's, installed what the cluster has.
func decideOVSBridge(wanted, installed bool) ovsBridgeDecision {
	d := ovsBridgeDecision{wanted: wanted, installed: installed}
	if wanted == installed {
		return d
	}
	why := mainBridgeChangeRefusal(installed, wanted)
	if why == "" {
		// The procedure of the change starts here, once there is one.
		return d
	}
	d.refused = fmt.Sprintf("%s Set the field back to %t.", why, installed)
	return d
}

// condition is ConditionMainBridge, and whether the ClusterConfig has
// it.
func (d ovsBridgeDecision) condition(generation int64) (metav1.Condition, bool) {
	if d.refused == "" {
		return metav1.Condition{}, false
	}
	return metav1.Condition{
		Type:               k4allv1alpha1.ConditionMainBridge,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: generation,
		Reason:             k4allv1alpha1.ReasonRefused,
		Message:            d.refused,
	}, true
}

// noteOVSBridge writes, on a ClusterConfig that has none, the note of
// features.ovsBridge.enabled as the cluster has it (ovsBridgeInstalled),
// and decides what the operator does about the field. It runs before
// anything else of a release reconcile, also while the reconcile is paused
// for a node upgrade: an edit of the field made later is then a change.
// An error: the cluster could not be read or written, and the reconcile
// comes back.
func (r *ReleaseReconciler) noteOVSBridge(ctx context.Context, log logr.Logger, config *k4allv1alpha1.ClusterConfig) (ovsBridgeDecision, error) {
	installed, err := ovsBridgeInstalled(ctx, r.reader(), config)
	if err != nil {
		return ovsBridgeDecision{}, err
	}
	if _, noted := ovsBridgeNoted(config); !noted {
		base := config.DeepCopy()
		if config.Annotations == nil {
			config.Annotations = map[string]string{}
		}
		config.Annotations[k4allv1alpha1.OVSBridgeInstalledAnnotation] = strconv.FormatBool(installed)
		// config comes back as the API server has it now: the migrations
		// that follow update it.
		if err := r.Patch(ctx, config, client.MergeFrom(base)); err != nil {
			return ovsBridgeDecision{}, fmt.Errorf("note features.ovsBridge on the ClusterConfig: %w", err)
		}
		log.Info("noted features.ovsBridge as the cluster has it", "installed", installed,
			"annotation", k4allv1alpha1.OVSBridgeInstalledAnnotation)
	}
	return decideOVSBridge(config.Spec.Features.OVSBridge.Enabled, installed), nil
}
