package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// What uses a bridge that is being deleted. A NetworkBridge is not removed
// from the nodes while something is on it:
//
//   - a ClusterNetwork (planWorld's networksOn);
//   - a NetworkAttachmentDefinition that k4all did not make, whose config
//     names the bridge: the ones an admin writes by hand;
//   - a pod attached through a NetworkAttachmentDefinition that names the
//     bridge, k4all's or not. The pod of a running VM (virt-launcher) is one;
//   - a VirtualMachine whose spec names such an attachment, running or not.
//
// Removing the bridge under them leaves their interface dead, and it does not
// come back with the bridge: the pod must be made again.
//
// The cost: nothing is read for a bridge that is not being deleted. For one
// that is, the NetworkAttachmentDefinitions are listed once; the pods (from
// the cache, not copied) and the VirtualMachines only when an attachment
// names the bridge. While a bridge is held it is looked at again every
// bridgeInUsePoll: the pods and the VirtualMachines are not watched for it.

const (
	// podNetworksAnnotation is how a pod asks Multus for its attachments;
	// KubeVirt writes it on the pod of a VM.
	podNetworksAnnotation = "k8s.v1.cni.cncf.io/networks"
	// podDefaultNetworkAnnotation on a pod names the attachment Multus gives
	// it in place of the cluster's pod network.
	podDefaultNetworkAnnotation = "v1.multus-cni.io/default-network"
	// ovsCNIResourcePrefix, before a bridge's name, is the resource ovs-cni
	// offers for it: an attachment can name its bridge by it alone.
	ovsCNIResourcePrefix = "ovs-cni.network.kubevirt.io/"
	// bridgeInUseCondition is True on a NetworkBridge that is being deleted
	// and stays because something uses it; its message lists what.
	bridgeInUseCondition = k4allv1alpha1.NetworkBridgeConditionInUse
	// bridgeInUseReason is the reason of that condition and of its Event.
	bridgeInUseReason = k4allv1alpha1.NetworkBridgeInUseReason
	// networkInUseCondition is True on a ClusterNetwork that is being
	// deleted while pods are attached through its attachments;
	// networkInUseReason is its reason and its Event's.
	networkInUseCondition = k4allv1alpha1.ClusterNetworkConditionInUse
	networkInUseReason    = k4allv1alpha1.ClusterNetworkInUseReason
	// attachmentInUseReason is the reason of the Event of a network with an
	// attachment that its spec does not ask for (attachmentsHeldMessage).
	attachmentInUseReason = "AttachmentInUse"
	// bridgeUsersNamed is how many users the message names: the rest is
	// counted.
	bridgeUsersNamed = 10
	// bridgeInUsePoll is how soon a bridge that is held is looked at again.
	bridgeInUsePoll = time.Minute
)

// bridgeUse is what uses a bridge besides the ClusterNetworks on it, each as
// namespace/name, sorted.
type bridgeUse struct {
	// attachments are the NetworkAttachmentDefinitions k4all did not make.
	attachments []string
	machines    []string
	pods        []string
}

func (u bridgeUse) any() bool {
	return len(u.attachments)+len(u.machines)+len(u.pods) > 0
}

// attachmentBridges are the bridges a NetworkAttachmentDefinition names: the
// bridge of its CNI configuration (of each plugin, when it is a list), its
// master (macvlan, ipvlan and vlan sit on an interface: on the bridge's own,
// which has the bridge's name), and the one of its ovs-cni resource.
func attachmentBridges(nad *unstructured.Unstructured) []string {
	var out []string
	add := func(name string) {
		if name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	if resource, ok := strings.CutPrefix(nad.GetAnnotations()[nadResourceAnnotation], ovsCNIResourcePrefix); ok {
		add(resource)
	}
	raw, _, _ := unstructured.NestedString(nad.Object, "spec", "config")
	// Field by field: a field of a type nobody expects (a master that is a
	// number, plugins that are no list) hides none of the others.
	var config map[string]interface{}
	if json.Unmarshal([]byte(raw), &config) != nil {
		return out
	}
	named := func(plugin map[string]interface{}) {
		for _, key := range []string{"bridge", "master"} {
			if name, ok := plugin[key].(string); ok {
				add(name)
			}
		}
	}
	named(config)
	plugins, _ := config["plugins"].([]interface{})
	for _, p := range plugins {
		if plugin, ok := p.(map[string]interface{}); ok {
			named(plugin)
		}
	}
	return out
}

// attachmentRef is the namespace/name of the attachment a pod or a VM names:
// "name" (in namespace), "namespace/name", with or without "@interface".
// White space around each part does not count, as for Multus.
func attachmentRef(ref, namespace string) string {
	ref, _, _ = strings.Cut(ref, "@")
	name := strings.TrimSpace(ref)
	if in, rest, has := strings.Cut(ref, "/"); has {
		namespace, name = strings.TrimSpace(in), strings.TrimSpace(rest)
	}
	if name == "" {
		return ""
	}
	return namespace + "/" + name
}

// multusNamespace is Multus's own namespace: where it looks for the
// attachment a pod names, without a namespace, in place of the cluster's pod
// network. It is Multus's default, and where k4all runs it.
const multusNamespace = metav1.NamespaceSystem

// podAttachments are the attachments a pod asked Multus for, as
// namespace/name: its annotation is a JSON list, or names with commas; and
// the one it asked for in place of the cluster's pod network. A name without
// a namespace is in the pod's own. For the one in place of the pod network
// Multus looks in its own namespace instead: both count here, which can only
// hold more.
func podAttachments(pod *corev1.Pod) []string {
	instead := pod.Annotations[podDefaultNetworkAnnotation]
	out := namedAttachments(instead, pod.Namespace)
	for _, ref := range namedAttachments(instead, multusNamespace) {
		if !slices.Contains(out, ref) {
			out = append(out, ref)
		}
	}
	return append(out, namedAttachments(pod.Annotations[podNetworksAnnotation], pod.Namespace)...)
}

// namedAttachments are the attachments an annotation of a pod names, as
// namespace/name: a JSON list, or names with commas. A name without a
// namespace is in namespace.
func namedAttachments(raw, namespace string) []string {
	var out []string
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return out
	}
	if strings.HasPrefix(raw, "[") {
		var list []struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		}
		if json.Unmarshal([]byte(raw), &list) != nil {
			return out
		}
		for _, item := range list {
			in := item.Namespace
			if in == "" {
				in = namespace
			}
			if ref := attachmentRef(item.Name, in); ref != "" {
				out = append(out, ref)
			}
		}
		return out
	}
	for _, item := range strings.Split(raw, ",") {
		if ref := attachmentRef(item, namespace); ref != "" {
			out = append(out, ref)
		}
	}
	return out
}

// machineAttachments are the attachments a VirtualMachine's spec names, as
// namespace/name.
func machineAttachments(vm *unstructured.Unstructured) []string {
	networks, _, _ := unstructured.NestedSlice(vm.Object, "spec", "template", "spec", "networks")
	var out []string
	for _, n := range networks {
		network, _ := n.(map[string]interface{})
		name, _, _ := unstructured.NestedString(network, "multus", "networkName")
		if ref := attachmentRef(name, vm.GetNamespace()); ref != "" {
			out = append(out, ref)
		}
	}
	return out
}

// podBridges are the bridges whose ovs-cni resource a pod asks for. It stays
// on the pod when the attachment is deleted: the one thing that still says
// which bridge such a pod is on. Few pods have it: only those whose spec asks
// for it, or a cluster with a webhook that adds it from the attachment's
// resource name. KubeVirt does not put it on the pod of a VM (seen on
// v1.9.1), so a VM is seen by its pod's networks annotation only.
func podBridges(pod *corev1.Pod) []string {
	var out []string
	for _, containers := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for i := range containers {
			for _, resources := range []corev1.ResourceList{containers[i].Resources.Requests, containers[i].Resources.Limits} {
				for name := range resources {
					if bridge, ok := strings.CutPrefix(string(name), ovsCNIResourcePrefix); ok && bridge != "" && !slices.Contains(out, bridge) {
						out = append(out, bridge)
					}
				}
			}
		}
	}
	return out
}

// bridgeUsers is what uses each of bridges, from the cluster's
// NetworkAttachmentDefinitions, pods and VirtualMachines. A pod that has
// ended uses nothing. A pod is on a bridge through an attachment that names
// it, or because it asks for the bridge's ovs-cni resource, with or without
// an attachment.
func bridgeUsers(bridges []string, nads []unstructured.Unstructured, pods []corev1.Pod, vms []unstructured.Unstructured) map[string]bridgeUse {
	out := map[string]bridgeUse{}
	// through: the bridges of each attachment, by namespace/name.
	through := map[string][]string{}
	for i := range nads {
		nad := &nads[i]
		key := nad.GetNamespace() + "/" + nad.GetName()
		for _, bridge := range attachmentBridges(nad) {
			if !slices.Contains(bridges, bridge) {
				continue
			}
			through[key] = append(through[key], bridge)
			if nad.GetLabels()[k4allv1alpha1.NetworkManagedByLabel] != labelTrue {
				use := out[bridge]
				use.attachments = append(use.attachments, key)
				out[bridge] = use
			}
		}
	}
	on := func(refs []string, more ...string) []string {
		var found []string
		for _, ref := range refs {
			for _, bridge := range through[ref] {
				if !slices.Contains(found, bridge) {
					found = append(found, bridge)
				}
			}
		}
		for _, bridge := range more {
			if slices.Contains(bridges, bridge) && !slices.Contains(found, bridge) {
				found = append(found, bridge)
			}
		}
		return found
	}
	for i := range pods {
		pod := &pods[i]
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		for _, bridge := range on(podAttachments(pod), podBridges(pod)...) {
			use := out[bridge]
			use.pods = append(use.pods, pod.Namespace+"/"+pod.Name)
			out[bridge] = use
		}
	}
	for i := range vms {
		vm := &vms[i]
		for _, bridge := range on(machineAttachments(vm)) {
			use := out[bridge]
			use.machines = append(use.machines, vm.GetNamespace()+"/"+vm.GetName())
			out[bridge] = use
		}
	}
	for bridge, use := range out {
		sort.Strings(use.attachments)
		sort.Strings(use.machines)
		sort.Strings(use.pods)
		out[bridge] = use
	}
	return out
}

// networkUsers are the pods that hold each of networks, as namespace/name,
// sorted: those that have not ended and that asked Multus for an attachment
// k4all made for the network. The pod of a VM is one. Deleting the network
// would delete that attachment under them, and with it the one thing that
// says which bridge they are on.
func networkUsers(networks []string, nads []unstructured.Unstructured, pods []corev1.Pod) map[string][]string {
	// of: the network of each of k4all's attachments, by namespace/name.
	of := map[string]string{}
	for i := range nads {
		nad := &nads[i]
		network := nad.GetLabels()[networkNameLabel]
		if nad.GetLabels()[k4allv1alpha1.NetworkManagedByLabel] == labelTrue && slices.Contains(networks, network) {
			of[nad.GetNamespace()+"/"+nad.GetName()] = network
		}
	}
	out := map[string][]string{}
	if len(of) == 0 {
		return out
	}
	for i := range pods {
		pod := &pods[i]
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		name := pod.Namespace + "/" + pod.Name
		for _, ref := range podAttachments(pod) {
			if network, ok := of[ref]; ok && !slices.Contains(out[network], name) {
				out[network] = append(out[network], name)
			}
		}
	}
	for network := range out {
		sort.Strings(out[network])
	}
	return out
}

// attachmentUsers are the pods that have not ended and the VirtualMachines,
// running or not, that name each attachment, both by namespace/name: the pods
// first, sorted.
func attachmentUsers(pods []corev1.Pod, vms []unstructured.Unstructured) map[string][]string {
	onPods, onVMs := map[string][]string{}, map[string][]string{}
	add := func(to map[string][]string, refs []string, user string) {
		for _, ref := range refs {
			if !slices.Contains(to[ref], user) {
				to[ref] = append(to[ref], user)
			}
		}
	}
	for i := range pods {
		if phase := pods[i].Status.Phase; phase != corev1.PodSucceeded && phase != corev1.PodFailed {
			add(onPods, podAttachments(&pods[i]), "the pod "+pods[i].Namespace+"/"+pods[i].Name)
		}
	}
	for i := range vms {
		add(onVMs, machineAttachments(&vms[i]), "the VirtualMachine "+vms[i].GetNamespace()+"/"+vms[i].GetName())
	}
	for ref := range onPods {
		sort.Strings(onPods[ref])
	}
	for ref, names := range onVMs {
		sort.Strings(names)
		onPods[ref] = append(onPods[ref], names...)
	}
	return onPods
}

// networkInUseMessage says why a network that is being deleted stays: the
// pods attached through its attachments, at most bridgeUsersNamed by name.
// "" when none is.
func networkInUseMessage(pods []string) string {
	if len(pods) == 0 {
		return ""
	}
	named := pods[:min(len(pods), bridgeUsersNamed)]
	kind, verb := "pods", "are attached to it"
	if len(pods) == 1 {
		kind, verb = "pod", "is attached to it"
	}
	list := fmt.Sprintf("the %s %s", kind, strings.Join(named, ", "))
	if len(named) < len(pods) {
		list += fmt.Sprintf(" and %d more", len(pods)-len(named))
	}
	return "the network is not removed: " + list + " " + verb + "; delete them, or take them off the network, first" + heldDeleteNote
}

// attachmentsHeldMessage says why a network has attachments that its spec does
// not ask for: what uses them, by namespace.
func attachmentsHeldMessage(users map[string][]string) string {
	namespaces := sortedKeys(users)
	var names []string
	for _, ns := range namespaces {
		names = append(names, users[ns]...)
	}
	list := strings.Join(names[:min(len(names), bridgeUsersNamed)], ", ")
	if more := len(names) - bridgeUsersNamed; more > 0 {
		list += fmt.Sprintf(" and %d more", more)
	}
	return fmt.Sprintf("workloadAccess does not ask for the attachment in %s any more, and it stays while it is used by %s",
		strings.Join(namespaces, ", "), list)
}

// inUseMessage says why a bridge that is being deleted stays: what is on it,
// at most bridgeUsersNamed by name and the rest counted. "" when nothing is.
func inUseMessage(networks []string, use bridgeUse) string {
	left := bridgeUsersNamed
	// some names what is left to name of a kind, and counts the rest.
	some := func(names []string, one, many string) string {
		named := names[:min(len(names), left)]
		left -= len(named)
		kind := many
		if len(names) == 1 {
			kind = one
		}
		switch {
		case len(named) == 0:
			return fmt.Sprintf("%d %s", len(names), kind)
		case len(named) < len(names):
			return fmt.Sprintf("the %s %s and %d more", kind, strings.Join(named, ", "), len(names)-len(named))
		}
		return fmt.Sprintf("the %s %s", kind, strings.Join(named, ", "))
	}
	// verb is the verb of one user, or of several.
	verb := func(names []string, one, many string) string {
		if len(names) == 1 {
			return one
		}
		return many
	}
	var parts []string
	if len(networks) > 0 {
		networks = slices.Sorted(slices.Values(networks))
		// The words a bridge with networks on it always had.
		parts = append(parts, "it has "+some(networks, "networks", "networks")+" on it")
	}
	if names := use.attachments; len(names) > 0 {
		parts = append(parts, some(names, "NetworkAttachmentDefinition", "NetworkAttachmentDefinitions")+", which k4all did not make, "+
			verb(names, "names it", "name it"))
	}
	if names := use.machines; len(names) > 0 {
		parts = append(parts, some(names, "VirtualMachine", "VirtualMachines")+" "+verb(names, "attaches to it", "attach to it"))
	}
	if names := use.pods; len(names) > 0 {
		parts = append(parts, some(names, "pod", "pods")+" "+verb(names, "is attached to it", "are attached to it"))
	}
	if len(parts) == 0 {
		return ""
	}
	// In any order: a network that is deleted before its pods waits for
	// them, and holds the bridge meanwhile (networkUsers).
	end := "delete them first"
	if len(use.machines)+len(use.pods) > 0 {
		end = "delete them, or take them off the bridge, first"
	}
	return "the bridge is not removed: " + strings.Join(parts, "; ") + "; " + end + heldDeleteNote
}

// heldDeleteNote ends the message of a bridge that is held: its delete is not
// refused, it waits.
const heldDeleteNote = ". The delete waits for that, and cannot be taken back"

// heldRevertNote is added for a new bridge nobody confirmed, which the
// operator deleted to undo it: while it is held it stays Reverting, and that
// state holds every upgrade and CNI switch. heldNetworkRevertNote is the same
// for a new network.
const (
	heldRevertNote        = ". The bridge was not confirmed and is being undone: until it is gone, upgrades and CNI switches wait"
	heldNetworkRevertNote = ". The network was not confirmed and is being undone: until it is gone, upgrades and CNI switches wait"
)

// The CRDs of the kinds a bridge's users are read from.
const (
	nadCRDName = "network-attachment-definitions.k8s.cni.cncf.io"
	vmCRDName  = "virtualmachines.kubevirt.io"
)

// kindAbsent tells whether the cluster does not have a kind at all: its
// CustomResourceDefinition is not there. A list that answers "no such kind"
// does not say so by itself: an API server, or the operator's own discovery,
// that is still starting answers the same while the kind exists, and reading
// that as "nothing uses the bridge" would remove a bridge that is held. A CRD
// that is there, or that cannot be read, is an error: the bridge stays.
func (r *NetworkReconciler) kindAbsent(ctx context.Context, crd string, listErr error) (bool, error) {
	found := &metav1.PartialObjectMetadata{}
	found.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
	switch err := r.reader().Get(ctx, types.NamespacedName{Name: crd}, found); {
	case apierrors.IsNotFound(err):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("%w; and whether the cluster has the kind cannot be read (CustomResourceDefinition %s): %v", listErr, crd, err)
	}
	return false, fmt.Errorf("%w, though the cluster has the kind (CustomResourceDefinition %s)", listErr, crd)
}

// listKind lists every object of a kind whose CustomResourceDefinition is crd:
// none, and no error, on a cluster without the kind (kindAbsent).
func (r *NetworkReconciler) listKind(ctx context.Context, gvk schema.GroupVersionKind, crd string) ([]unstructured.Unstructured, error) {
	l := &unstructured.UnstructuredList{}
	l.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	failed := r.reader().List(ctx, l)
	if failed == nil {
		return l.Items, nil
	}
	err := fmt.Errorf("list %s: %w", gvk.Kind, failed)
	if isNoMatchError(failed) || apierrors.IsNotFound(failed) {
		// Absent: no error, and nothing of the kind. Else the error that
		// says why this is no cluster without the kind.
		_, err = r.kindAbsent(ctx, crd, err)
	}
	return nil, err
}

// readBridgeUse reads what uses the bridges and the networks that are being
// deleted, into the world: nothing is read while none is. A cluster without Multus's kind
// has no attachment, and one without KubeVirt's no VirtualMachine: that is no
// error (kindAbsent). Any other read that fails is one: the reconcile ends
// there, nothing is written, and the bridges stay.
func (r *NetworkReconciler) readBridgeUse(ctx context.Context, w *networkWorld) error {
	var deleting []string
	for i := range w.bridges {
		if !w.bridges[i].DeletionTimestamp.IsZero() {
			deleting = append(deleting, w.bridges[i].Name)
		}
	}
	var deletingNetworks []string
	for i := range w.networks {
		if !w.networks[i].DeletionTimestamp.IsZero() {
			deletingNetworks = append(deletingNetworks, w.networks[i].Name)
		}
	}
	if len(deleting)+len(deletingNetworks) == 0 {
		return nil
	}
	nads, err := r.listKind(ctx, nadGVK, nadCRDName)
	if err != nil {
		return err
	}
	// Every pod of the cluster, as the cache has them: they are read, not
	// kept.
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.UnsafeDisableDeepCopy); err != nil {
		return fmt.Errorf("list Pods: %w", err)
	}
	w.networkUse = networkUsers(deletingNetworks, nads, pods.Items)
	if len(deleting) == 0 {
		return nil
	}
	// A VirtualMachine names its bridge through an attachment only.
	var vms []unstructured.Unstructured
	if slices.ContainsFunc(nads, func(nad unstructured.Unstructured) bool {
		return slices.ContainsFunc(attachmentBridges(&nad), func(bridge string) bool { return slices.Contains(deleting, bridge) })
	}) {
		if vms, err = r.listKind(ctx, vmGVK, vmCRDName); err != nil {
			return err
		}
	}
	w.inUse = bridgeUsers(deleting, nads, pods.Items, vms)
	return nil
}
