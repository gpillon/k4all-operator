package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// A change of spec.networking.cni.type on a running cluster
// (gpillon/k4all-operator#145).
//
// The release reconcile used to take the type for what the cluster runs: the
// other CNI's component went out of the release and was uninstalled, and the
// new one was installed in the same pass. Tried on a node, Calico to Cilium
// took the pods' way out with Calico's IPPool before Cilium's chart could be
// pulled, and Cilium to Calico reported both installed while Cilium's CNI
// file, first by name on the node, kept every new pod from starting.
//
// So the reconcile first reads which CNI the cluster has (cniTraces), and
// works with that one, whatever the spec asks for (decideCNI):
//   - nothing of either CNI: a first install. The spec's CNI is installed,
//     as before, by an operator that itself runs on the bridge the host
//     lends from CRI-O;
//   - one CNI, the spec's: nothing special;
//   - one CNI, not the spec's: a switch is asked for. Unless k4all can
//     carry it out (cniSwitchRefusal: not yet), it is refused: the reconcile
//     goes on with the CNI that runs, the other one's components are not
//     installed, and the ClusterConfig says so (ConditionCNISwitch);
//   - one CNI that is being removed (an object of it is being deleted):
//     something began to take it away and did not finish, as an operator
//     before v0.8.0 did when the type changed. Applied again, it would come
//     back next to objects that are going. So its components, the other
//     CNI's and MetalLB are left as they are until nothing of it is left;
//   - both: something began a switch and did not finish it (an operator
//     before v0.8.0, a person). Nothing tells which one carries the pods, so
//     no CNI component and no MetalLB is installed, upgraded or uninstalled
//     until one of the two is gone.
//
// While a switch is refused MetalLB is not uninstalled either: its
// uninstall deletes its CRDs, and the pools of the cluster with them.
//
// What this does not cover: once a person has removed every object of the
// old CNI by hand, the cluster is a first install of the spec's CNI, and
// MetalLB goes with Calico when the spec's is Cilium and the ingress has no
// dedicated address. Its hook refuses that while an object is left that
// k4all did not write (MetalLBHook.UninstallBlocked). MetalLB depends on both
// CNIs in the release, so the uninstall of the old CNI, of which nothing is
// left, is then queued behind it; the new CNI is installed all the same.

// The components of each CNI in a release.
var cniComponents = map[string][]string{
	calicoCNI: {"calico"},
	ciliumCNI: {"cilium", "cilium-cli"},
}

// metallbComponent is MetalLB in a release: it is in or out of it with the
// CNI and the ingress addresses (engine.FilterActiveComponents).
const metallbComponent = "metallb"

// Where each CNI's objects are when its component names no namespace.
const (
	calicoOperatorNamespace = "tigera-operator"
	calicoSystemNamespace   = "calico-system"
	ciliumDefaultNamespace  = "kube-system"
	// ciliumObjectName is the name of Cilium's agents' DaemonSet, and of its
	// Helm release as k4all installs it (the component's name).
	ciliumObjectName    = "cilium"
	ciliumConfigMapName = "cilium-config"
)

// beingDeletedMark ends the name of a trace that is being deleted.
const beingDeletedMark = " (being deleted)"

// calicoInstallationGVK is the object the tigera operator installs Calico
// from, and deletes it with: "default" is the only one it reads.
var calicoInstallationGVK = schema.GroupVersionKind{Group: "operator.tigera.io", Version: "v1", Kind: "Installation"}

// cniTraces is what the cluster has of each CNI, read from the API server:
// the objects that install the CNI and run its agents on the nodes, each
// named for the messages. A CNI without an entry has none of them.
//
//   - Calico: the Installation "default", the namespace calico-system (its
//     agents, made by the tigera operator from the Installation) and the
//     namespace of the tigera operator;
//   - Cilium, in its component's namespace: the agents' DaemonSet, the
//     ConfigMap cilium-config they read, and the Helm release.
//
// An object that is being deleted counts: a CNI that is half removed (an
// Installation that waits on its finalizers, a namespace that does not
// empty) is still on the cluster, and its agents may still run. So a CNI
// counts as gone only when nothing of it is left, which is what makes room
// for another one. The components' status in the ReleaseManifest is not
// read here: it says what the operator did last, and an operator before
// v0.8.0 wrote Skipped the second it began to delete a CNI.
//
// What this cannot see is the node: a CNI's files in /etc/cni/net.d and its
// interfaces stay after its objects are gone, until the node is cleaned and
// rebooted. CRDs and their objects (CiliumNode, Calico's IPPool) are no
// trace either: every uninstall leaves some.
func cniTraces(ctx context.Context, c client.Reader, components map[string]k4allv1alpha1.ComponentSpec) (map[string][]string, error) {
	traces := map[string][]string{}
	look := func(cni, what string, obj client.Object, key types.NamespacedName) error {
		err := c.Get(ctx, key, obj)
		switch {
		case apierrors.IsNotFound(err), meta.IsNoMatchError(err):
			return nil
		case err != nil:
			return fmt.Errorf("read %s: %w", what, err)
		}
		if obj.GetDeletionTimestamp() != nil {
			what += beingDeletedMark
		}
		traces[cni] = append(traces[cni], what)
		return nil
	}

	installation := &unstructured.Unstructured{}
	installation.SetGroupVersionKind(calicoInstallationGVK)
	if err := look(calicoCNI, "Installation default", installation, types.NamespacedName{Name: "default"}); err != nil {
		return nil, err
	}
	calicoNamespaces := []string{calicoSystemNamespace, calicoOperatorNamespace}
	if ns := components[calicoCNI].Namespace; ns != "" && ns != calicoOperatorNamespace {
		calicoNamespaces = append(calicoNamespaces, ns)
	}
	for _, ns := range calicoNamespaces {
		if err := look(calicoCNI, "namespace "+ns, &corev1.Namespace{}, types.NamespacedName{Name: ns}); err != nil {
			return nil, err
		}
	}

	ns := components[ciliumCNI].Namespace
	if ns == "" {
		ns = ciliumDefaultNamespace
	}
	if err := look(ciliumCNI, fmt.Sprintf("DaemonSet %s/%s", ns, ciliumObjectName), &appsv1.DaemonSet{},
		types.NamespacedName{Namespace: ns, Name: ciliumObjectName}); err != nil {
		return nil, err
	}
	if err := look(ciliumCNI, fmt.Sprintf("ConfigMap %s/%s", ns, ciliumConfigMapName), &corev1.ConfigMap{},
		types.NamespacedName{Namespace: ns, Name: ciliumConfigMapName}); err != nil {
		return nil, err
	}
	// Helm keeps a release as Secrets it labels: their metadata is enough.
	releases := &metav1.PartialObjectMetadataList{}
	releases.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("SecretList"))
	if err := c.List(ctx, releases, client.InNamespace(ns),
		client.MatchingLabels{"owner": "helm", "name": ciliumObjectName}, client.Limit(1)); err != nil {
		return nil, fmt.Errorf("list the Helm release %s/%s: %w", ns, ciliumObjectName, err)
	}
	if len(releases.Items) > 0 {
		traces[ciliumCNI] = append(traces[ciliumCNI], fmt.Sprintf("Helm release %s/%s", ns, ciliumObjectName))
	}
	return traces, nil
}

// cniSwitchRefusal answers "can k4all carry out this switch of the CNI on a
// running cluster?": "" when it can, else why not. It is the one place
// that decides: the procedure of a switch (a stop of the cluster: the old
// CNI goes in order, every node is cleaned and rebooted, then the new one
// comes) starts where decideCNI asks, once this returns "".
//
// Today it always refuses, in both directions.
func cniSwitchRefusal(from, to string) string {
	return fmt.Sprintf("k4all-operator has no procedure to change the CNI of a running cluster: what %s leaves on "+
		"every node (its CNI file, its interfaces, its rules) stays until the node is cleaned and rebooted, and with "+
		"it the pods get no network from %s", from, to)
}

// cniDecision is what a release reconcile does about the CNI.
type cniDecision struct {
	// wanted is spec.networking.cni.type.
	wanted string
	// traces is what the cluster has of each CNI (cniTraces).
	traces map[string][]string
	// effective is the CNI the reconcile works with: the one that runs, or
	// the wanted one when nothing runs yet.
	effective string
	// refused is the message of ConditionCNISwitch: why the reconcile does
	// not give the cluster the CNI the spec asks for, and what to do. ""
	// when the spec is what runs, or a first install.
	refused string
	// held are the CNI components this reconcile does not install, upgrade
	// or uninstall, with what their status says.
	held map[string]heldComponent
	// secondary is what the reconcile does about features.ovsCni, which
	// installs Multus next to the CNI (ovs_cni_change.go).
	secondary ovsCNIDecision
}

// heldComponent is a component the reconcile leaves as it is.
type heldComponent struct {
	message string
	// notInstalled: the cluster has nothing of it, so its status is Skipped;
	// otherwise it keeps the state it has.
	notInstalled bool
}

// cniSwitchRefusedPrefix starts the message of a CNI component that is not
// installed because the switch to its CNI is refused; cniHeldPrefix, of a
// component left as it is while the spec's CNI is not what runs.
const (
	cniSwitchRefusedPrefix = "CNI switch refused: "
	cniHeldPrefix          = "left as it is: "
)

// running are the CNIs the cluster has something of, sorted.
func (d cniDecision) running() []string {
	names := make([]string, 0, len(d.traces))
	for name, found := range d.traces {
		if len(found) > 0 {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// active is status.activeCNI: the CNI the cluster has, "none" with nothing
// of either, "mixed" with objects of both.
func (d cniDecision) active() string {
	switch running := d.running(); len(running) {
	case 0:
		return k4allv1alpha1.ActiveCNINone
	case 1:
		return running[0]
	}
	return k4allv1alpha1.ActiveCNIMixed
}

// found lists what the cluster has of a CNI, for a message.
func (d cniDecision) found(cni string) string {
	return strings.Join(d.traces[cni], ", ")
}

// leaving tells whether something of the CNI is being deleted: it is half
// removed, by this operator never (it uninstalls no CNI that runs).
func (d cniDecision) leaving(cni string) bool {
	for _, what := range d.traces[cni] {
		if strings.HasSuffix(what, beingDeletedMark) {
			return true
		}
	}
	return false
}

// freeze holds as they are the components of the CNIs named, and MetalLB:
// none is installed, upgraded or uninstalled.
func (d cniDecision) freeze(cnis ...string) {
	for _, cni := range cnis {
		for _, name := range cniComponents[cni] {
			d.held[name] = heldComponent{message: cniHeldPrefix + d.refused}
		}
	}
	d.held[metallbComponent] = heldComponent{message: cniHeldPrefix + d.refused}
}

// notInstalled holds the components of a CNI the cluster has nothing of:
// they are not installed.
func (d cniDecision) notInstalled(cni string) {
	for _, name := range cniComponents[cni] {
		d.held[name] = heldComponent{message: cniSwitchRefusedPrefix + d.refused, notInstalled: true}
	}
}

// cniDocs is where the messages send the admin for the steps by hand.
const cniDocs = "docs/cni-and-main-bridge.md in gpillon/k4all-operator"

// decideCNI is what a release reconcile does about the CNI: wanted is the
// spec's, traces what the cluster has (cniTraces).
func decideCNI(wanted string, traces map[string][]string) cniDecision {
	d := cniDecision{wanted: wanted, traces: traces, effective: wanted, held: map[string]heldComponent{}}
	running := d.running()
	switch {
	case len(running) == 0:
		// A first install.
	case len(running) > 1:
		each := make([]string, 0, len(running))
		for _, cni := range running {
			each = append(each, fmt.Sprintf("%s (%s)", cni, d.found(cni)))
		}
		d.refused = fmt.Sprintf("the cluster has objects of two CNIs: %s. Nothing tells k4all-operator which one "+
			"carries the pods, so it installs, upgrades and uninstalls neither, and leaves MetalLB as it is. Keep "+
			"spec.networking.cni.type on the CNI the pods run on, and delete what is left of the other one (%s): "+
			"k4all-operator goes on when the cluster has objects of one CNI only.", strings.Join(each, " and "), cniDocs)
		d.freeze(running...)
	case d.leaving(running[0]):
		from := running[0]
		// Whatever follows, the reconcile works with the CNI the cluster has.
		d.effective = from
		// The engine takes a component's status for what is installed: a
		// CNI that says Installed is not applied again when its objects are
		// gone, unless a person asks for it.
		after := fmt.Sprintf("then it installs %s, as on a new cluster", wanted)
		if wanted == from {
			after = fmt.Sprintf("to have %s installed again then, annotate the ReleaseManifest with %s=%s",
				from, ForceResyncAnnotation, from)
		}
		d.refused = fmt.Sprintf("the cluster's %s is half removed (%s): something began to delete it, and "+
			"k4all-operator cannot tell what (an operator before v0.8.0 did when spec.networking.cni.type was "+
			"changed). spec.networking.cni.type asks for %s. k4all-operator does not apply %s again, installs no "+
			"other CNI and leaves MetalLB as it is, until nothing of %s is left: %s. An object that is being "+
			"deleted cannot be kept: see %s for how to finish the removal by hand, and what every node needs "+
			"before another CNI can run.",
			from, d.found(from), wanted, from, from, after, cniDocs)
		d.freeze(from)
		if wanted != from {
			d.notInstalled(wanted)
		}
	case running[0] == wanted:
		// The cluster runs what the spec asks for.
	default:
		from := running[0]
		// Whatever follows, the reconcile works with the CNI that runs.
		d.effective = from
		why := cniSwitchRefusal(from, wanted)
		if why == "" {
			// The procedure of the switch starts here, once there is one.
			return d
		}
		d.refused = fmt.Sprintf("spec.networking.cni.type asks for %s, and the cluster runs %s (%s): the switch is "+
			"refused. %s. k4all-operator uninstalled nothing of %s, and %s is not installed. Set "+
			"spec.networking.cni.type back to %s.",
			wanted, from, d.found(from), why, from, wanted, from)
		d.notInstalled(wanted)
	}
	return d
}

// holdMetalLB keeps MetalLB installed while the spec's CNI is not what
// runs, when the reconcile would uninstall it (it is out of active, and its
// status says it is there): a refused switch takes nothing away. With two
// CNIs, or one that is half removed, MetalLB is held already (freeze).
func (d cniDecision) holdMetalLB(rm *k4allv1alpha1.ReleaseManifest, active map[string]k4allv1alpha1.ComponentSpec) {
	if d.refused == "" {
		return
	}
	if _, isHeld := d.held[metallbComponent]; isHeld {
		return
	}
	if _, isActive := active[metallbComponent]; isActive {
		return
	}
	switch rm.Status.Components[metallbComponent].State {
	case "", k4allv1alpha1.ComponentStateSkipped, k4allv1alpha1.ComponentStateUnmanaged:
		return
	}
	d.held[metallbComponent] = heldComponent{message: cniHeldPrefix + "MetalLB is not uninstalled while " +
		"spec.networking.cni.type is not the CNI the cluster runs (see the ClusterConfig's " +
		k4allv1alpha1.ConditionCNISwitch + " condition)"}
}

// heldForCNI are the components left as they are for the CNI, sorted: the
// ReleaseManifest is not Ready while there are some (setReadySummary).
func heldForCNI(rm *k4allv1alpha1.ReleaseManifest) []string {
	var names []string
	for name, st := range rm.Status.Components {
		if strings.HasPrefix(st.Message, cniHeldPrefix) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// heldStatus is the status of a held component after prev.
func heldStatus(prev k4allv1alpha1.ComponentStatus, held heldComponent) k4allv1alpha1.ComponentStatus {
	st := prev
	if held.notInstalled {
		st = k4allv1alpha1.ComponentStatus{}
	}
	if st.State == "" {
		st.State = k4allv1alpha1.ComponentStateSkipped
	}
	st.Message = held.message
	st.LastTransitionTime = prev.LastTransitionTime
	if st.State != prev.State || st.LastTransitionTime.IsZero() {
		st.LastTransitionTime = metav1.Now()
	}
	return st
}

// condition is ConditionCNISwitch, and whether the ClusterConfig has it.
func (d cniDecision) condition(generation int64) (metav1.Condition, bool) {
	if d.refused == "" {
		return metav1.Condition{}, false
	}
	return metav1.Condition{
		Type:               k4allv1alpha1.ConditionCNISwitch,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: generation,
		Reason:             k4allv1alpha1.ReasonRefused,
		Message:            d.refused,
	}, true
}

// readCNI reads what the cluster has of each CNI and decides what the
// reconcile does about it. An error: the cluster could not be read, and
// nothing may be installed or uninstalled on a guess.
func (r *ReleaseReconciler) readCNI(
	ctx context.Context, rm *k4allv1alpha1.ReleaseManifest, config *k4allv1alpha1.ClusterConfig,
) (cniDecision, error) {
	traces, err := cniTraces(ctx, r.reader(), rm.Spec.Components)
	if err != nil {
		return cniDecision{}, fmt.Errorf("cannot tell which CNI the cluster runs: %w", err)
	}
	return decideCNI(config.Spec.Networking.CNI.Type, traces), nil
}

// activeForCluster reads which CNI the cluster runs, makes config.Spec the
// spec as the cluster has it, and returns the components the reconcile
// installs and keeps up to date, with what it decided about the CNI.
//
// From then on config.Spec names the CNI that runs, the OVS bridge of the
// install (bridge) and a Multus that something still needs (decideOVSCNI),
// whatever was asked for since: components, hooks and status all read it.
// It is never written back: the ClusterConfig's status is patched on its
// own.
//
// A component the decision holds (cniDecision.held) is not among the active
// ones: it is neither installed nor upgraded, and reconcileInactiveComponents
// does not uninstall it.
func (r *ReleaseReconciler) activeForCluster(
	ctx context.Context, rm *k4allv1alpha1.ReleaseManifest, config *k4allv1alpha1.ClusterConfig, bridge ovsBridgeDecision,
) (map[string]k4allv1alpha1.ComponentSpec, cniDecision, error) {
	cni, err := r.readCNI(ctx, rm, config)
	if err != nil {
		return nil, cniDecision{}, err
	}
	multus, err := multusInstalled(ctx, r.reader(), rm)
	if err != nil {
		return nil, cniDecision{}, err
	}
	holds := ""
	if multus && !config.Spec.Features.OVSCNI.Enabled {
		if holds, err = multusHolds(ctx, r.Client, r.reader()); err != nil {
			return nil, cniDecision{}, fmt.Errorf("cannot tell whether Multus may be removed: %w", err)
		}
	}
	cni.secondary = decideOVSCNI(config.Spec.Features.OVSCNI.Enabled, multus, holds)
	config.Spec.Networking.CNI.Type = cni.effective
	config.Spec.Features.OVSBridge.Enabled = bridge.installed
	config.Spec.Features.OVSCNI.Enabled = cni.secondary.enabled

	active := engine.FilterActiveComponents(rm.Spec.Components, config.Spec)
	cni.holdMetalLB(rm, active)
	for name := range cni.held {
		delete(active, name)
	}
	return active, cni, nil
}

// keptOutOfRelease tells whether a component's message says that it was
// kept as it is though it was out of the release: its uninstall refused or
// queued, or held for the CNI.
func keptOutOfRelease(message string) bool {
	return strings.HasPrefix(message, uninstallRefusedPrefix) ||
		strings.HasPrefix(message, uninstallQueuedPrefix) ||
		strings.HasPrefix(message, cniHeldPrefix)
}

// activeCNIAfter is status.activeCNI once the reconcile is over: what the
// cluster ran when it started, or, when it had no CNI then, what it has now
// (a first install has just applied one). A read that fails leaves what the
// status had.
func (r *ReleaseReconciler) activeCNIAfter(
	ctx context.Context, rm *k4allv1alpha1.ReleaseManifest, d cniDecision, previous string,
) string {
	if len(d.running()) > 0 {
		return d.active()
	}
	traces, err := cniTraces(ctx, r.reader(), rm.Spec.Components)
	if err != nil {
		r.Log.Error(err, "cannot tell which CNI the cluster runs now: status.activeCNI kept as it was")
		return previous
	}
	return cniDecision{traces: traces}.active()
}

// runningCNI is the CNI the cluster runs, for what works with the CNI
// outside the release reconcile: status.activeCNI when it names one (the
// release reconcile reads it from the cluster), else the spec's: no CNI is
// installed yet, the cluster has two, or no release reconcile has written
// the status. A switch that is refused does not change it.
func runningCNI(config *k4allv1alpha1.ClusterConfig) string {
	switch active := config.Status.ActiveCNI; active {
	case calicoCNI, ciliumCNI:
		return active
	}
	return config.Spec.Networking.CNI.Type
}
