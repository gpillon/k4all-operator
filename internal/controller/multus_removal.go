package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

// The removal of Multus and OVS CNI: features.ovsCni turned off, or
// multus-cni marked Removed in the release.
//
// Multus's CNI configuration is the first one on each node, and it works only
// while Multus's pod runs there: the token beside it is that pod's, and is
// refused as soon as the pod is deleted. So a node must not have that file
// without Multus, and the order is:
//
//  1. nothing starts while something needs Multus, or a node cannot be
//     reached (multusHolds);
//  2. with Multus running, its file is taken off each node (takeOff), one node
//     first and then the others, and an ordinary pod on the node shows that
//     the CNI alone gives it a network;
//  3. OVS CNI is uninstalled, then Multus's DaemonSet is deleted;
//  4. once Multus's pods are gone each node is looked at again (lastLook): a
//     Multus that started once more right before the end wrote its file again;
//  5. the engine deletes the rest (ServiceAccount, RBAC, the
//     NetworkAttachmentDefinition kind).
//
// All state is in the cluster: the pods of the steps stay, ended, until the
// removal is over, and an operator that restarts goes on from them. They also
// say on which nodes Multus has to write its file again when it is to stay
// after all (Sync): it writes the file when it starts, and only then.
//
// What stays on a node: Multus's and OVS CNI's binaries in /opt/cni/bin, and
// /etc/cni/net.d/multus.d. The runtime ends a pod with the plugin it was
// started with, and Multus's plugin fails without its kubeconfig (not with one
// whose token is refused): without them the pods from before would never end.

const (
	// ovsCNIComponent is OVS CNI in the release.
	ovsCNIComponent = "ovs-cni"
	// multusPodName is the value of the label "name" of Multus's pods, and
	// multusContainer the container that writes the CNI configuration.
	multusPodName   = "multus"
	multusContainer = "kube-multus"

	// multusStepLabel on a pod of the removal is its step.
	multusStepLabel = "k4all.magesgate.com/multus-removal"
	multusTakeOff   = "take-off"
	multusTryPod    = "try-pod"
	multusLastLook  = "last-look"

	// multusPodDeadline is how long a pod of the removal may take, in
	// seconds, its image included.
	multusPodDeadline = int64(180)
	// multusTryAgain is how long after a step failed on a node it is tried
	// again there.
	multusTryAgain = time.Minute
	// multusBackPoll is how soon to look again at a Multus that writes its
	// files again.
	multusBackPoll = 5 * time.Second

	// networkStatusAnnotation is what Multus writes on every pod it gave a
	// network, also on one with the pod network alone.
	networkStatusAnnotation = "k8s.v1.cni.cncf.io/network-status"
)

var multusSteps = []string{multusTakeOff, multusTryPod, multusLastLook}

// cniPluginType is the plugin that each CNI's configuration names first.
var cniPluginType = map[string]string{calicoCNI: "calico", ciliumCNI: "cilium-cni"}

// multusOffScript takes Multus's CNI configuration off a node, and nothing
// else: a file has to have Multus's name and to name Multus's plugin. Cilium
// with cni.exclusive on renames it, so that name goes too. Nothing is deleted
// unless the configuration the runtime takes next is the cluster's CNI's. The
// directory is written to the disk: after a power cut the file must not be
// back. root is "" on a node, a directory in the tests.
func multusOffScript(root, cni string) string {
	return "dir=" + shQuote(root+"/etc/cni/net.d") + "\nwant=" + shQuote(cniPluginType[cni]) + "\ncni=" + shQuote(cni) + `
LC_ALL=C; export LC_ALL
fail() { printf '` + runnerResultMarker + `{"problem":"%s"}\n' "$1"; exit 1; }
names() { grep -Eq "\"type\"[[:space:]]*:[[:space:]]*\"$2\"" "$1"; }
next=
for f in "$dir"/*; do
  case ${f##*/} in
    00-multus.conf|00-multus.conflist) ;;
    *.conf|*.conflist|*.json) next=$f; break ;;
  esac
done
[ -n "$next" ] || fail "/etc/cni/net.d has no CNI configuration but Multus's: without it no pod would start"
names "$next" "$want" ||
  fail "without Multus's the first CNI configuration in /etc/cni/net.d is $(printf %s "${next##*/}" | tr -cd 'A-Za-z0-9._-'), which is not the one of $cni"
for name in 00-multus.conflist 00-multus.conf 00-multus.conflist.cilium_bak 00-multus.conf.cilium_bak; do
  [ -e "$dir/$name" ] || continue
  names "$dir/$name" 'multus(-shim)?' || fail "/etc/cni/net.d/$name is not Multus's configuration: it is left there"
  rm -f "$dir/$name" && [ ! -e "$dir/$name" ] || fail "/etc/cni/net.d/$name cannot be deleted"
done
sync -f "$dir" 2>/dev/null || sync
printf '` + runnerResultMarker + `{"problem":""}\n'
`
}

// someNames names nodes or objects for a message, at most bridgeUsersNamed.
func someNames(names []string, one, many string) string {
	list := one
	if len(names) > 1 {
		list = many
	}
	list += " " + strings.Join(names[:min(len(names), bridgeUsersNamed)], ", ")
	if more := len(names) - bridgeUsersNamed; more > 0 {
		list += fmt.Sprintf(" and %d more", more)
	}
	return list
}

// asksMultus tells whether a pod that has not ended asked Multus for a
// network, or OVS CNI for a bridge.
func asksMultus(pod *corev1.Pod) bool {
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return false
	}
	networks := strings.TrimSpace(pod.Annotations[podNetworksAnnotation])
	return networks != "" && networks != "[]" ||
		strings.TrimSpace(pod.Annotations[podDefaultNetworkAnnotation]) != "" || len(podBridges(pod)) > 0
}

// multusHolds is why Multus must stay now, "" when it may go:
//   - a pod that has not ended, or a VirtualMachine, running or not, that asks
//     for a secondary network: it would come back without it;
//   - a NetworkAttachmentDefinition that k4all did not make: the removal
//     deletes the kind, and nobody would make it again. One that k4all made
//     for a ClusterNetwork does not hold: k4all makes it again when the
//     feature is on, and until then the ClusterNetwork says that it waits;
//   - a node that is not Ready: its files cannot be reached, and it would come
//     back with Multus's and without Multus.
//
// Pods come from the cache, the rest from the API server. An error: it cannot
// be told, and nothing may be removed.
func multusHolds(ctx context.Context, cached, api client.Reader) (string, error) {
	pods := &corev1.PodList{}
	if err := cached.List(ctx, pods, client.UnsafeDisableDeepCopy); err != nil {
		return "", fmt.Errorf("list Pods: %w", err)
	}
	nodes := &corev1.NodeList{}
	if err := api.List(ctx, nodes); err != nil {
		return "", fmt.Errorf("list Nodes: %w", err)
	}
	kinds := &NetworkReconciler{APIReader: api}
	nads, err := kinds.listKind(ctx, nadGVK, nadCRDName)
	if err != nil {
		return "", err
	}
	vms, err := kinds.listKind(ctx, vmGVK, vmCRDName)
	if err != nil {
		return "", err
	}
	var parts []string
	hold := func(names []string, one, many, why string) {
		if len(names) > 0 {
			sort.Strings(names)
			parts = append(parts, someNames(names, one, many)+" "+why)
		}
	}
	var asking, down []string
	for i := range pods.Items {
		if asksMultus(&pods.Items[i]) {
			asking = append(asking, pods.Items[i].Namespace+"/"+pods.Items[i].Name)
		}
	}
	hold(asking, "the pod", "the pods", "with a secondary network")
	hold(namesOf(vms, func(vm *unstructured.Unstructured) bool { return len(machineAttachments(vm)) > 0 }),
		"the VirtualMachine", "the VirtualMachines", "with a secondary network")
	hold(namesOf(nads, func(nad *unstructured.Unstructured) bool {
		return nad.GetLabels()[k4allv1alpha1.NetworkManagedByLabel] != labelTrue
	}), "the NetworkAttachmentDefinition", "the NetworkAttachmentDefinitions", "that k4all did not make and the removal would delete")
	for i := range nodes.Items {
		if !nodeReady(&nodes.Items[i]) {
			down = append(down, nodes.Items[i].Name)
		}
	}
	hold(down, "the node", "the nodes", "not Ready, where Multus's CNI configuration cannot be deleted now: without Multus "+
		"no pod would start there later (delete the Node when the machine does not come back)")
	return strings.Join(parts, "; "), nil
}

// namesOf are the objects that match, as namespace/name.
func namesOf(objects []unstructured.Unstructured, match func(*unstructured.Unstructured) bool) []string {
	var out []string
	for i := range objects {
		if match(&objects[i]) {
			out = append(out, objects[i].GetNamespace()+"/"+objects[i].GetName())
		}
	}
	return out
}

// multusHook is the hook of multus-cni: what its apply needs
// (hooks.MultusHook), and its removal.
type multusHook struct {
	*hooks.MultusHook
	*multusRemoval
}

// ovsCNIHook is the hook of ovs-cni: the same removal, and nothing for the
// apply.
type ovsCNIHook struct {
	uninstallOnly
	*multusRemoval
}

// uninstallOnly is a hook without a part in the apply.
type uninstallOnly struct{ hooks.BaseHook }

// UninstallOnly implements hooks.UninstallOnly: an apply of the component is
// the same with its hook and without.
func (uninstallOnly) UninstallOnly() {}

// multusRemoval removes Multus from the nodes before the engine removes it
// from the cluster, whatever asked for the removal, and brings its files back
// when the removal is taken back. It is a part of the hook of multus-cni and
// of the one of ovs-cni, which goes once the nodes are done.
type multusRemoval struct {
	component string
	client    client.Client
	reader    client.Reader
	runner    *NodeRunner
	log       logr.Logger
	now       func() time.Time // time.Now when nil
}

// CancelsUninstall implements hooks.UninstallCanceler: until the last step
// Multus is there, and an apply brings back what is not. Sync does the nodes.
func (h *multusRemoval) CancelsUninstall() {}

// registerMultusHooks gives Multus and OVS CNI their hook.
func (r *ReleaseReconciler) registerMultusHooks() {
	log := r.Log.WithName("hook-multus")
	removal := func(component string) *multusRemoval {
		return &multusRemoval{component: component, client: r.Client, reader: r.reader(), runner: r.Runner, log: log}
	}
	r.hookReg.Register(multusComponent, multusHook{hooks.NewMultusHook(r.Client, log), removal(multusComponent)})
	r.hookReg.Register(ovsCNIComponent, ovsCNIHook{multusRemoval: removal(ovsCNIComponent)})
}

// withMultus tells whether OVS CNI is uninstalled because the feature is off,
// which takes Multus too. One that is marked Removed alone leaves Multus.
func (h *multusRemoval) withMultus(ctx context.Context) (bool, error) {
	config, err := h.config(ctx)
	if err != nil || config.Spec.Features.OVSCNI.Enabled {
		return false, err
	}
	releases := &k4allv1alpha1.ReleaseManifestList{}
	if err := h.reader.List(ctx, releases); err != nil {
		return false, fmt.Errorf("list ReleaseManifests: %w", err)
	}
	for i := range releases.Items {
		if installed, err := multusInstalled(ctx, h.reader, &releases.Items[i]); err != nil || installed {
			return installed, err
		}
	}
	return false, nil
}

func (h *multusRemoval) config(ctx context.Context) (*k4allv1alpha1.ClusterConfig, error) {
	list := &k4allv1alpha1.ClusterConfigList{}
	if err := h.reader.List(ctx, list); err != nil {
		return nil, fmt.Errorf("list ClusterConfigs: %w", err)
	}
	if len(list.Items) == 0 {
		return nil, fmt.Errorf("no ClusterConfig found")
	}
	return &list.Items[0], nil
}

// UninstallBlocked implements hooks.UninstallGuard. With the feature off
// decideOVSCNI has asked the same already; this is for multus-cni marked
// Removed.
func (h *multusRemoval) UninstallBlocked(ctx context.Context, _ string) (string, error) {
	if h.component == ovsCNIComponent {
		if with, err := h.withMultus(ctx); err != nil || !with {
			return "", err
		}
	}
	return multusHolds(ctx, h.client, h.reader)
}

// PrepareUninstall implements hooks.UninstallPreparer: the next step of the
// removal (see the top of the file). For OVS CNI it ends when every node is
// done, for Multus when nothing of it is left on the nodes and its DaemonSet is
// gone. It says which node is not done.
func (h *multusRemoval) PrepareUninstall(ctx context.Context, _ string) (string, error) {
	if h.component == ovsCNIComponent {
		if with, err := h.withMultus(ctx); err != nil || !with {
			return "", err
		}
	}
	if h.runner == nil {
		return "", fmt.Errorf("the operator has no way to run a script on the nodes: Multus stays")
	}
	w, err := h.look(ctx)
	if err != nil {
		return "", err
	}
	if w.daemonSet == nil {
		return h.lastLook(ctx, w)
	}
	// Asked at every step: what came since the start stops it before Multus
	// is gone.
	if holds, err := multusHolds(ctx, h.client, h.reader); err != nil || holds != "" {
		return holdsPrefix(holds), err
	}
	if pending, err := h.takeOff(ctx, w); err != nil || pending != "" || h.component == ovsCNIComponent {
		return pending, err
	}
	h.log.Info("no node has Multus's CNI configuration: deleting Multus's DaemonSet", "nodes", len(w.nodes))
	err = h.client.Delete(ctx, w.daemonSet, client.PropagationPolicy(metav1.DeletePropagationBackground),
		client.Preconditions{UID: &w.daemonSet.UID})
	if client.IgnoreNotFound(err) != nil {
		return "", fmt.Errorf("delete the DaemonSet %s/%s: %w", metav1.NamespaceSystem, multusDaemonSet, err)
	}
	return "no node has Multus's CNI configuration any more: Multus's pods are being deleted", nil
}

func holdsPrefix(holds string) string {
	if holds == "" {
		return ""
	}
	return "Multus stays for now, because of " + holds
}

// multusWorld is what a step of the removal starts from.
type multusWorld struct {
	cni string
	// daemonSet is Multus's; nil when it is gone or being deleted.
	daemonSet *appsv1.DaemonSet
	nodes     []corev1.Node
	// multus are Multus's pods by node, steps the removal's by step and node.
	multus map[string][]corev1.Pod
	steps  map[string]map[string]*corev1.Pod
}

// look reads the cluster, past the cache.
func (h *multusRemoval) look(ctx context.Context) (*multusWorld, error) {
	config, err := h.config(ctx)
	if err != nil {
		return nil, err
	}
	w := &multusWorld{cni: runningCNI(config), multus: map[string][]corev1.Pod{}, steps: map[string]map[string]*corev1.Pod{}}
	ds := &appsv1.DaemonSet{}
	err = h.reader.Get(ctx, types.NamespacedName{Namespace: metav1.NamespaceSystem, Name: multusDaemonSet}, ds)
	switch {
	case err == nil && ds.DeletionTimestamp.IsZero():
		w.daemonSet = ds
	case client.IgnoreNotFound(err) != nil:
		return nil, fmt.Errorf("read the DaemonSet %s/%s: %w", metav1.NamespaceSystem, multusDaemonSet, err)
	}
	nodes := &corev1.NodeList{}
	if err := h.reader.List(ctx, nodes); err != nil {
		return nil, fmt.Errorf("list Nodes: %w", err)
	}
	w.nodes = nodes.Items
	slices.SortFunc(w.nodes, func(a, b corev1.Node) int { return strings.Compare(a.Name, b.Name) })
	pods := &corev1.PodList{}
	if err := h.reader.List(ctx, pods, client.InNamespace(metav1.NamespaceSystem), client.MatchingLabels{"name": multusPodName}); err != nil {
		return nil, fmt.Errorf("list the pods of Multus: %w", err)
	}
	for _, pod := range pods.Items {
		if owner := metav1.GetControllerOf(&pod); owner != nil && owner.Kind == "DaemonSet" && owner.Name == multusDaemonSet {
			w.multus[pod.Spec.NodeName] = append(w.multus[pod.Spec.NodeName], pod)
		}
	}
	steps := &corev1.PodList{}
	if err := h.reader.List(ctx, steps, client.InNamespace(h.runner.Namespace), client.HasLabels{multusStepLabel}); err != nil {
		return nil, fmt.Errorf("list the pods of Multus's removal: %w", err)
	}
	for i := range steps.Items {
		pod := &steps.Items[i]
		step := pod.Labels[multusStepLabel]
		if w.steps[step] == nil {
			w.steps[step] = map[string]*corev1.Pod{}
		}
		w.steps[step][pod.Spec.NodeName] = pod
	}
	return w, nil
}

// multusSince is when Multus last started on a node, by the node's clock; zero
// when it does not run there.
func (w *multusWorld) multusSince(node string) time.Time {
	var since time.Time
	for _, pod := range w.multus[node] {
		for _, c := range pod.Status.ContainerStatuses {
			if c.Name == multusContainer && c.State.Running != nil && c.State.Running.StartedAt.After(since) {
				since = c.State.Running.StartedAt.Time
			}
		}
	}
	return since
}

// takeOff takes Multus's file off every node while Multus runs: "" when all
// are done, else which are not, and why. The first node goes alone: if new
// pods do not start there, they still do on all the others.
func (h *multusRemoval) takeOff(ctx context.Context, w *multusWorld) (string, error) {
	// Of a removal that was taken back at its last step.
	for _, pod := range w.steps[multusLastLook] {
		if err := h.drop(ctx, pod); err != nil {
			return "", err
		}
	}
	var open []string
	for i := range w.nodes {
		why, err := h.takeOffNode(ctx, w, &w.nodes[i])
		if err != nil {
			return "", err
		}
		if why == "" {
			continue
		}
		open = append(open, w.nodes[i].Name+": "+why)
		if len(open) > i { // none is done yet
			for _, later := range w.nodes[i+1:] {
				if try := w.steps[multusTryPod][later.Name]; try == nil || try.Status.Phase != corev1.PodSucceeded {
					open = append(open, later.Name+": after "+w.nodes[i].Name)
				}
			}
			break
		}
	}
	if len(open) == 0 {
		return "", nil
	}
	return openNodes("Multus stays until its CNI configuration is off every node", open), nil
}

// openNodes ends a message with the nodes that are not done.
func openNodes(what string, open []string) string {
	named := open[:min(len(open), bridgeUsersNamed)]
	message := fmt.Sprintf("%s, not done on %s", what, strings.Join(named, "; "))
	if more := len(open) - len(named); more > 0 {
		message += fmt.Sprintf("; and %d more", more)
	}
	return message
}

// takeOffNode is takeOff on one node: "" when it is done.
func (h *multusRemoval) takeOffNode(ctx context.Context, w *multusWorld, node *corev1.Node) (string, error) {
	off, try := w.steps[multusTakeOff][node.Name], w.steps[multusTryPod][node.Name]
	why, err := h.script(ctx, w, node, multusTakeOff)
	if err != nil || why != "" {
		return why, err
	}
	// A Multus that started since has written the file again. In the same
	// second counts: the clock tells no more.
	if since := w.multusSince(node.Name); !since.IsZero() && !since.Before(endedAt(off)) {
		for _, pod := range []*corev1.Pod{off, try} {
			if err := h.drop(ctx, pod); err != nil {
				return "", err
			}
		}
		return "Multus started again and wrote its CNI configuration again", nil
	}
	switch {
	case try == nil:
		return "a new pod tries the network without Multus", h.start(ctx, w, node, multusTryPod)
	case try.DeletionTimestamp != nil:
		return "a pod that tried the network is being deleted", nil
	case try.Status.Phase == corev1.PodSucceeded && try.Annotations[networkStatusAnnotation] != "":
		return "a new pod still went through Multus", h.drop(ctx, try)
	case try.Status.Phase == corev1.PodSucceeded:
		return "", nil
	case try.Status.Phase == corev1.PodFailed:
		return "a new pod did not get a network without Multus: " + strings.TrimSpace(try.Status.Reason+" "+try.Status.Message),
			h.dropLater(ctx, try)
	}
	return "a new pod without Multus has not ended: " + podWaitingReason(try), nil
}

// lastLook looks at every node once Multus's pods are gone: "" when none has
// its file.
func (h *multusRemoval) lastLook(ctx context.Context, w *multusWorld) (string, error) {
	var open []string
	for i := range w.nodes {
		if len(w.multus[w.nodes[i].Name]) > 0 {
			open = append(open, w.nodes[i].Name+": Multus's pod has not ended"+notReadyNote(&w.nodes[i]))
		}
	}
	if len(open) > 0 {
		return openNodes("Multus's pods are being deleted", open), nil
	}
	for i := range w.nodes {
		why, err := h.script(ctx, w, &w.nodes[i], multusLastLook)
		if err != nil {
			return "", err
		}
		if why != "" {
			open = append(open, w.nodes[i].Name+": "+why)
		}
	}
	if len(open) == 0 {
		return "", nil
	}
	return openNodes("Multus is gone, and each node is looked at once more for its CNI configuration", open), nil
}

func notReadyNote(node *corev1.Node) string {
	if nodeReady(node) {
		return ""
	}
	return " (the node is not Ready)"
}

// script runs multusOffScript on a node as a step: "" once it ended well.
func (h *multusRemoval) script(ctx context.Context, w *multusWorld, node *corev1.Node, step string) (string, error) {
	pod := w.steps[step][node.Name]
	switch {
	case pod == nil:
		return "its CNI configurations are being looked at" + notReadyNote(node), h.start(ctx, w, node, step)
	case pod.DeletionTimestamp != nil:
		return "a pod of the step before is being deleted" + notReadyNote(node), nil
	case pod.Status.Phase == corev1.PodSucceeded:
		return "", nil
	}
	out := h.runner.outcome(ctx, pod)
	if !out.ended {
		if out.why == "" {
			out.why = "its CNI configurations are being looked at"
		}
		return out.why + notReadyNote(node), nil
	}
	var report struct {
		Problem string `json:"problem"`
	}
	if out.result != "" && json.Unmarshal([]byte(out.result), &report) == nil && report.Problem != "" {
		out.why = report.Problem
	}
	return out.why + notReadyNote(node), h.dropLater(ctx, pod)
}

// start makes the pod of a step on a node.
func (h *multusRemoval) start(ctx context.Context, w *multusWorld, node *corev1.Node, step string) error {
	pod := h.runner.pod(multusStepPodName(step, node.Name), node, multusOffScript("", w.cni),
		map[string]string{multusStepLabel: step, runnerNodeLabel: shortName(node.Name)}, multusPodDeadline)
	if step == multusTryPod {
		// As any pod of the cluster: a network of its own, and no rights.
		pod.Spec.HostNetwork, pod.Spec.HostPID = false, false
		pod.Spec.AutomountServiceAccountToken = ptr.To(false)
		c := &pod.Spec.Containers[0]
		c.Command, c.Env = []string{"/bin/true"}, nil
		c.SecurityContext = &corev1.SecurityContext{AllowPrivilegeEscalation: ptr.To(false), RunAsNonRoot: ptr.To(true),
			RunAsUser: ptr.To(int64(65534)), Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}}
	}
	if err := h.client.Create(ctx, pod); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create the pod %s: %w", pod.Name, err)
	}
	return nil
}

func multusStepPodName(step, node string) string {
	return shortName("k4all-multus-" + step + "-" + node)
}

// drop deletes a pod of the removal: the step is done again there.
func (h *multusRemoval) drop(ctx context.Context, pod *corev1.Pod) error {
	if pod == nil || pod.DeletionTimestamp != nil {
		return nil
	}
	if err := h.client.Delete(ctx, pod, client.Preconditions{UID: &pod.UID}); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("delete the pod %s: %w", pod.Name, err)
	}
	return nil
}

// dropLater is drop for a step that failed: after multusTryAgain, not at once.
func (h *multusRemoval) dropLater(ctx context.Context, pod *corev1.Pod) error {
	if clockNow(h.now).Sub(endedAt(pod)) < multusTryAgain {
		return nil
	}
	return h.drop(ctx, pod)
}

// endedAt is when the script of an ended pod was over, by its node's clock;
// when the node does not say, when the pod was made.
func endedAt(pod *corev1.Pod) time.Time {
	for _, c := range pod.Status.ContainerStatuses {
		if t := c.State.Terminated; t != nil && !t.FinishedAt.IsZero() {
			return t.FinishedAt.Time
		}
	}
	return pod.CreationTimestamp.Time
}

// Cleanup deletes the pods of the removal once Multus is uninstalled.
func (h *multusRemoval) Cleanup(ctx context.Context, _ string, _ k4allv1alpha1.ClusterConfigSpec) error {
	if h.component != multusComponent || h.runner == nil {
		return nil
	}
	for _, step := range multusSteps {
		if err := h.runner.deletePods(ctx, map[string]string{multusStepLabel: step}); err != nil {
			return fmt.Errorf("delete the pods of Multus's removal: %w", err)
		}
	}
	return nil
}

// Sync implements hooks.Syncer, for a Multus that is to stay after its removal
// began: where a pod of the removal took the file away, Multus is restarted,
// after that pod ended, and writes it again. The pod is deleted once Multus has
// started after it, so an operator that restarts goes on. Restarting Multus
// interrupts no pod.
func (h *multusRemoval) Sync(ctx context.Context, _ k4allv1alpha1.ComponentSpec, _ k4allv1alpha1.ClusterConfigSpec) (time.Duration, error) {
	if h.component != multusComponent || h.runner == nil {
		return 0, nil
	}
	w, err := h.look(ctx)
	if err != nil {
		return multusBackPoll, err
	}
	for _, pod := range w.steps[multusTryPod] {
		if err := h.drop(ctx, pod); err != nil {
			return multusBackPoll, err
		}
	}
	var open []string
	for _, step := range []string{multusTakeOff, multusLastLook} {
		for node, pod := range w.steps[step] {
			back, err := h.putBack(ctx, w, node, pod)
			if err != nil {
				return multusBackPoll, err
			}
			if !back && !slices.Contains(open, node) {
				open = append(open, node)
			}
		}
	}
	if len(open) == 0 {
		return 0, nil
	}
	sort.Strings(open)
	return multusBackPoll, hooks.Waiting{Reason: "Multus writes its CNI configuration again on " +
		someNames(open, "the node", "the nodes") + ": until then a new pod there gets no secondary network"}
}

// putBack has Multus write its file again on the node of a pod that took it
// away, and tells whether it has.
func (h *multusRemoval) putBack(ctx context.Context, w *multusWorld, node string, pod *corev1.Pod) (bool, error) {
	if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
		return false, nil // it may still take the file away: it ends by itself
	}
	since := w.multusSince(node)
	if since.After(endedAt(pod)) {
		return true, h.drop(ctx, pod)
	}
	if since.IsZero() {
		return false, nil // it writes the file when it starts
	}
	for i := range w.multus[node] {
		old := &w.multus[node][i]
		if old.DeletionTimestamp != nil {
			continue
		}
		h.log.Info("restarting Multus, which writes its CNI configuration at its start: its removal was taken back",
			"node", node, "pod", old.Name)
		if err := h.drop(ctx, old); err != nil {
			return false, fmt.Errorf("restart Multus: %w", err)
		}
	}
	return false, nil
}
