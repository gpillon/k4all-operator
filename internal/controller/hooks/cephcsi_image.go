package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The cephcsi build of the Ceph CSI drivers (gpillon/k4all#121). cephcsi
// v3.18 and later are built on Rocky Linux 10 (x86-64-v3): on an older
// amd64 CPU glibc refuses to start them, and the node's CSI plugins
// crash-loop. Upstream publishes the same version built on Rocky Linux 9 as
// "<tag>-rocky9", for amd64 and arm64. One x86-64-v2 node makes the whole
// cluster take it: a driver's node plugin is one DaemonSet with one image.
//
// The operator writes the chosen reference in a ConfigMap of its own,
// rook-ceph/k4all-cephcsi-<tag> (key plugin), and names it as the imageSet
// of the RBD and CephFS Drivers (values drivers.<name>.imageSet.name of
// ceph-csi-drivers). A Driver's image set wins key by key over the
// OperatorConfig's, and a change of it is a change of the Driver, which
// ceph-csi-operator v1.1.0 watches: the plugins re-render without a restart
// of its controller. Rook's reset of a stale v3.17 image touches only its own
// ConfigMap. The sidecars keep their defaults.

const (
	// CephCSIDriversComponent is the component of the Ceph CSI drivers.
	CephCSIDriversComponent = "ceph-csi-drivers"
	// cephCSIImageSetPrefix starts the names of the image-set ConfigMaps
	// k4all owns, followed by the plugin image's tag.
	cephCSIImageSetPrefix = "k4all-cephcsi-"
	// cephCSIImageSetLabel marks them, so the stale ones are found.
	cephCSIImageSetLabel = "k4all.magesgate.com/cephcsi-image-set"
	cephCSIPluginKey     = "plugin"
	// defaultCephCSIImage is the standard build of a ceph-csi-drivers
	// component without an image.
	defaultCephCSIImage = "quay.io/cephcsi/cephcsi:v3.18.2"
	// olderCPUsTagSuffix makes the standard tag the one of the build for
	// CPUs below x86-64-v3.
	olderCPUsTagSuffix = "-rocky9"

	csiDriverAPIVersion = "csi.ceph.io/v1"
	csiDriverKind       = "Driver"
)

// The image rule's timers.
const (
	// cephCSIProvenAfter: a container of the standard build Ready on a node
	// for this long proves the node runs x86-64-v3 (glibc aborts the process
	// at its start below it).
	cephCSIProvenAfter = 2 * time.Minute
	// cephCSIPendingFor: a node that turned Ready less than this long ago and
	// has not reported its level yet is waited for.
	cephCSIPendingFor = 5 * time.Minute
	// cephCSIStandardAfter: the build for older CPUs goes back to the
	// standard one only once every node has run x86-64-v3 for this long,
	// so a node that reboots or rejoins does not flip the cluster.
	cephCSIStandardAfter = 10 * time.Minute
	// cephCSIRecheck is how soon the rule runs again while a timer runs.
	cephCSIRecheck = 30 * time.Second
	// cephCSINodesInLine is how many nodes a message names.
	cephCSINodesInLine = 5
)

// CephCSIImage is the cephcsi build k4all gives the Ceph CSI drivers, and
// why: the RookCSIImage condition.
type CephCSIImage struct {
	// Variant is RookCSIImageStandard or RookCSIImageOlderCPUs; empty when
	// k4all sets no image (a componentOverride sets one).
	Variant string
	// Image is the plugin image of Variant.
	Image string
	// ImageSet is the ConfigMap k4all writes Image in and the Drivers name.
	ImageSet string
	// Wait: no driver runs yet and a node has not reported its level: the
	// drivers are installed once it has, or once it has been Ready for 5
	// minutes.
	Wait bool
	// The RookCSIImage condition.
	Status  metav1.ConditionStatus
	Reason  string
	Message string
	// RecheckAfter is how soon the choice may change with no change of the
	// cluster (a pending node, the 10-minute hold); 0 when it cannot.
	RecheckAfter time.Duration
}

// cephCSINode is what the rule knows of an amd64 node's CPU.
type cephCSINode struct {
	name string
	// level is the node's annotation, "v1" to "v4"; empty without a valid one.
	level string
	// proven: no level, but the standard build ran on the node.
	proven bool
	// pending: no level, not proven, and Ready for less than 5 minutes.
	pending bool
	// readySince is when the node turned Ready, for a pending node.
	readySince time.Time
}

func (n cephCSINode) belowV3() bool { return n.level == "v1" || n.level == "v2" }

func (n cephCSINode) atLeastV3() bool { return n.level == "v3" || n.level == "v4" || n.proven }

// cephCSIOverride is a componentOverride that sets the cephcsi image.
type cephCSIOverride struct {
	// where names the override's value, for the message.
	where string
	// image is the plugin image it sets; empty when it cannot be read.
	image string
}

// cephCSIInputs is what the image rule decides from.
type cephCSIInputs struct {
	// variant is features.rook.csi.imageVariant; empty is Auto.
	variant string
	// image is the release's standard build (the component's image).
	image    string
	override *cephCSIOverride
	// nodes are the amd64 nodes.
	nodes []cephCSINode
	// current is the build the RBD Driver runs: RookCSIImageStandard or
	// RookCSIImageOlderCPUs; empty while there is no Driver.
	current string
}

// chooseCephCSIImage is the image rule, for the whole cluster:
//
//  0. a componentOverride sets the image: k4all sets none (ComponentOverride);
//  1. imageVariant Standard or OlderCPUs: that build (Override), False if
//     Standard while a node reports a level below x86-64-v3;
//  2. Auto, per amd64 node: its annotation; else proven by the standard
//     build Ready on it for 2 minutes; else pending if it turned Ready less
//     than 5 minutes ago; else unknown;
//  3. a node below v3, or unknown: OlderCPUs (OlderCPUNode, NodeLevelUnknown),
//     at once;
//  4. every node v3 or later or proven, none pending: Standard
//     (StandardImage); from OlderCPUs only once this has held for 10
//     minutes (standardSince), NodeLevelPending meanwhile;
//  5. otherwise (a node pending): the build the drivers run now; with no
//     driver yet, the install waits (NodeLevelPending).
//
// No arm64 node takes part: both builds run on any arm64 CPU.
// standardSince is when step 4 started to hold while the drivers ran the
// older build; the rule updates it.
func chooseCephCSIImage(in cephCSIInputs, now time.Time, standardSince *time.Time) CephCSIImage {
	if in.override != nil {
		auto := in
		auto.override, auto.variant = nil, ""
		since := *standardSince
		choice := chooseCephCSIImage(auto, now, &since)
		return overriddenCephCSIImage(in, choice)
	}
	switch in.variant {
	case k4allv1alpha1.RookCSIImageStandard, k4allv1alpha1.RookCSIImageOlderCPUs:
		*standardSince = time.Time{}
		return forcedCephCSIImage(in)
	}

	var below, unknown, pending []cephCSINode
	for _, n := range in.nodes {
		switch {
		case n.belowV3():
			below = append(below, n)
		case n.atLeastV3():
		case n.pending:
			pending = append(pending, n)
		default:
			unknown = append(unknown, n)
		}
	}
	older := cephCSIBuild(in.image, k4allv1alpha1.RookCSIImageOlderCPUs)
	standard := cephCSIBuild(in.image, k4allv1alpha1.RookCSIImageStandard)
	switch {
	case len(below) > 0:
		*standardSince = time.Time{}
		older.Reason = k4allv1alpha1.ReasonCephCSIOlderCPUNode
		older.Message = older.describe() + ": " + nodeList(below, func(n cephCSINode) string {
			return fmt.Sprintf("node %s reports x86-64-%s", n.name, n.level)
		})
		return older
	case len(unknown) > 0:
		*standardSince = time.Time{}
		older.Reason = k4allv1alpha1.ReasonCephCSINodeLevelUnknown
		older.Message = older.describe() + ": " + nodeList(unknown, func(n cephCSINode) string {
			return "node " + n.name
		}) + " reports no x86-64 level (a release before v2.7.2, or a node k4all did not install) " +
			"and has not run the standard build"
		return older
	case len(pending) == 0:
		standard.Reason = k4allv1alpha1.ReasonCephCSIStandardImage
		standard.Message = standard.describe() + ": every amd64 node runs x86-64-v3 or later"
		if len(in.nodes) == 0 {
			standard.Message = standard.describe() + ": no node is amd64"
		}
		if in.current != k4allv1alpha1.RookCSIImageOlderCPUs {
			*standardSince = time.Time{}
			return standard
		}
		if standardSince.IsZero() {
			*standardSince = now
		}
		if switchAt := standardSince.Add(cephCSIStandardAfter); now.Before(switchAt) {
			older.Reason = k4allv1alpha1.ReasonCephCSINodeLevelPending
			older.Message = fmt.Sprintf("%s, kept: every amd64 node runs x86-64-v3 or later since %s, "+
				"and the drivers move to the standard build once that has held for %s, at %s",
				older.describe(), standardSince.UTC().Format(time.RFC3339), cephCSIStandardAfter,
				switchAt.UTC().Format(time.RFC3339))
			older.RecheckAfter = min(switchAt.Sub(now), cephCSIRecheck)
			return older
		}
		// Kept until the Driver runs the standard build (current): the
		// PreInstall of this same switch reads the rule again.
		return standard
	}

	*standardSince = time.Time{}
	waiting := nodeList(pending, func(n cephCSINode) string {
		return fmt.Sprintf("node %s (Ready since %s)", n.name, n.readySince.UTC().Format(time.RFC3339))
	})
	switch in.current {
	case "":
		wait := CephCSIImage{
			Wait: true, Status: metav1.ConditionTrue, Reason: k4allv1alpha1.ReasonCephCSINodeLevelPending,
			Message: fmt.Sprintf("the Ceph CSI drivers wait for %s to report its x86-64 level, "+
				"at most %s after it turned Ready", waiting, cephCSIPendingFor),
			RecheckAfter: cephCSIRecheck,
		}
		return wait
	case k4allv1alpha1.RookCSIImageOlderCPUs:
		older.Reason = k4allv1alpha1.ReasonCephCSINodeLevelPending
		older.Message = older.describe() + ", kept while " + waiting + " has not reported its x86-64 level"
		older.RecheckAfter = cephCSIRecheck
		return older
	default:
		standard.Reason = k4allv1alpha1.ReasonCephCSINodeLevelPending
		standard.Message = standard.describe() + ", kept while " + waiting + " has not reported its x86-64 level"
		standard.RecheckAfter = cephCSIRecheck
		return standard
	}
}

// forcedCephCSIImage is the build imageVariant forces: True, or False when
// it is the standard one and a node reports a level below x86-64-v3.
func forcedCephCSIImage(in cephCSIInputs) CephCSIImage {
	choice := cephCSIBuild(in.image, in.variant)
	choice.Reason = k4allv1alpha1.ReasonCephCSIOverride
	choice.Message = choice.describe() + ", as features.rook.csi.imageVariant sets"
	if below := nodesBelowV3(in.nodes); in.variant == k4allv1alpha1.RookCSIImageStandard && len(below) > 0 {
		choice.Status = metav1.ConditionFalse
		choice.Message += ", but " + below + ": the standard build needs x86-64-v3, and its CSI plugins cannot start there"
	}
	return choice
}

// overriddenCephCSIImage is the choice while a componentOverride sets the
// image: k4all sets none, and says what Auto would choose instead (auto).
// False when the override's image is a standard build and a node reports a
// level below x86-64-v3.
func overriddenCephCSIImage(in cephCSIInputs, auto CephCSIImage) CephCSIImage {
	choice := CephCSIImage{Status: metav1.ConditionTrue, Reason: k4allv1alpha1.ReasonCephCSIComponentOverride}
	set := "sets the cephcsi image"
	if in.override.image != "" {
		set = "names " + in.override.image
	}
	choice.Message = fmt.Sprintf("k4all sets no cephcsi image: componentOverrides %s %s", in.override.where, set)
	switch auto.Image {
	case "":
		choice.Message += "; Auto would wait for a node to report its x86-64 level"
	case in.override.image:
		choice.Message += fmt.Sprintf("; Auto would choose %s too: you can drop the override", auto.Image)
	default:
		choice.Message += fmt.Sprintf("; Auto would choose %s", auto.Image)
	}
	if below := nodesBelowV3(in.nodes); standardCephCSIImage(in.override.image) && below != "" {
		choice.Status = metav1.ConditionFalse
		choice.Message += "; " + below + ": the standard build needs x86-64-v3, and its CSI plugins cannot start there"
	}
	return choice
}

// cephCSIBuild is variant's build of the release's standard image, True,
// with no reason yet.
func cephCSIBuild(image, variant string) CephCSIImage {
	ref := image
	if variant == k4allv1alpha1.RookCSIImageOlderCPUs {
		ref = olderCPUsImage(image)
	}
	return CephCSIImage{
		Variant:  variant,
		Image:    ref,
		ImageSet: cephCSIImageSetName(ref),
		Status:   metav1.ConditionTrue,
	}
}

// describe says which build the choice is, in words.
func (c CephCSIImage) describe() string {
	build := "the standard build"
	if c.Variant == k4allv1alpha1.RookCSIImageOlderCPUs {
		build = "the build for CPUs below x86-64-v3"
	}
	return fmt.Sprintf("cephcsi %s, %s", imageTag(c.Image), build)
}

// nodesBelowV3 names the nodes that report a level below x86-64-v3, as
// "node X reports x86-64-v2"; empty when none does.
func nodesBelowV3(nodes []cephCSINode) string {
	var below []cephCSINode
	for _, n := range nodes {
		if n.belowV3() {
			below = append(below, n)
		}
	}
	if len(below) == 0 {
		return ""
	}
	return nodeList(below, func(n cephCSINode) string {
		return fmt.Sprintf("node %s reports x86-64-%s", n.name, n.level)
	})
}

// nodeList names nodes, by name, at most cephCSINodesInLine of them.
func nodeList(nodes []cephCSINode, say func(cephCSINode) string) string {
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].name < nodes[j].name })
	parts := make([]string, 0, min(len(nodes), cephCSINodesInLine+1))
	for i, n := range nodes {
		if i == cephCSINodesInLine {
			parts = append(parts, fmt.Sprintf("and %d more", len(nodes)-i))
			break
		}
		parts = append(parts, say(n))
	}
	return strings.Join(parts, ", ")
}

// olderCPUsImage is the reference of the build for CPUs below x86-64-v3:
// the standard tag with -rocky9 appended. A reference without a tag (a
// digest) stays as it is: it names one build.
func olderCPUsImage(image string) string {
	if imageTag(image) == "" || strings.HasSuffix(image, olderCPUsTagSuffix) {
		return image
	}
	return image + olderCPUsTagSuffix
}

// imageTag is the tag of an image reference; empty when it has none.
func imageTag(ref string) string {
	if at := strings.Index(ref, "@"); at >= 0 {
		ref = ref[:at]
	}
	colon := strings.LastIndex(ref, ":")
	if colon < 0 || strings.Contains(ref[colon:], "/") {
		return ""
	}
	return ref[colon+1:]
}

// imageSetNameInvalid are the characters a tag may have and a ConfigMap
// name may not.
var imageSetNameInvalid = regexp.MustCompile(`[^a-z0-9.-]`)

// cephCSIImageSetName is the name of the image-set ConfigMap of image:
// k4all-cephcsi-<tag>, the tag in the characters a name allows.
func cephCSIImageSetName(image string) string {
	tag := imageTag(image)
	if tag == "" {
		tag = "untagged"
	}
	return cephCSIImageSetPrefix + strings.Trim(imageSetNameInvalid.ReplaceAllString(strings.ToLower(tag), "-"), ".-")
}

// cephCSITag is a cephcsi tag: vMAJOR.MINOR.PATCH and a suffix.
var cephCSITag = regexp.MustCompile(`^v?(\d+)\.(\d+)(?:\.\d+)?(.*)$`)

// standardCephCSIImage tells whether ref is a cephcsi image of the standard
// build of v3.18 or later, the first built on Rocky Linux 10: one that
// needs x86-64-v3 on amd64, and runs only there. Not a -rocky9 tag, a
// release before v3.18 (CentOS Stream 9), or a reference without a tag.
func standardCephCSIImage(ref string) bool {
	name := ref
	if at := strings.Index(name, "@"); at >= 0 {
		name = name[:at]
	}
	tag := imageTag(name)
	if tag == "" {
		return false
	}
	repo := strings.TrimSuffix(name, ":"+tag)
	if repo != "cephcsi" && !strings.HasSuffix(repo, "/cephcsi") {
		return false
	}
	m := cephCSITag.FindStringSubmatch(tag)
	if m == nil || strings.Contains(m[3], "rocky9") {
		return false
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	return major > 3 || (major == 3 && minor >= 18)
}

// cephCSIImageOf is the standard build of the component: its image, or
// the default.
func cephCSIImageOf(spec k4allv1alpha1.ComponentSpec) string {
	if spec.Image != "" {
		return spec.Image
	}
	return defaultCephCSIImage
}

// cephCSINamespace is the namespace of the drivers and their image sets.
func cephCSINamespace(spec k4allv1alpha1.ComponentSpec) string {
	if spec.Namespace != "" {
		return spec.Namespace
	}
	return rookNamespace
}

// Image is the cephcsi build of the drivers now, for the ClusterConfig's
// RookCSIImage condition and the values: the image rule (chooseCephCSIImage)
// over what the cluster has.
func (h *CephCSIDriversHook) Image(
	ctx context.Context, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
) (CephCSIImage, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := h.loadMemory(ctx, cephCSINamespace(spec)); err != nil {
		return CephCSIImage{}, err
	}
	in, err := h.cephCSIInputs(ctx, spec, config)
	if err != nil {
		return CephCSIImage{}, err
	}
	return chooseCephCSIImage(in, h.clock(), &h.standardSince), nil
}

func (h *CephCSIDriversHook) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// cephCSIInputs reads what the image rule decides from: the ClusterConfig,
// the amd64 nodes, the cephcsi containers Ready on them, and the RBD Driver.
func (h *CephCSIDriversHook) cephCSIInputs(
	ctx context.Context, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
) (cephCSIInputs, error) {
	namespace := cephCSINamespace(spec)
	in := cephCSIInputs{image: cephCSIImageOf(spec)}
	if rook := config.Features.Rook; rook != nil && rook.CSI != nil {
		in.variant = rook.CSI.ImageVariant
	}
	override, err := h.cephCSIOverride(ctx, namespace, config)
	if err != nil {
		return in, err
	}
	in.override = override

	nodes := &corev1.NodeList{}
	if err := h.client.List(ctx, nodes); err != nil {
		return in, fmt.Errorf("list nodes: %w", err)
	}
	pods := &corev1.PodList{}
	if err := h.client.List(ctx, pods, client.InNamespace(namespace)); err != nil {
		return in, fmt.Errorf("list the pods of %s: %w", namespace, err)
	}
	now := h.clock()
	h.rememberProven(nodes.Items, provenNodes(pods.Items, now), now)
	for _, node := range nodes.Items {
		if arch := node.Labels[corev1.LabelArchStable]; arch != "" && arch != "amd64" {
			continue
		}
		proof, proven := h.proven[node.Name]
		in.nodes = append(in.nodes, classifyCephCSINode(node, proven && proof.Boot == node.Status.NodeInfo.BootID, now))
	}

	in.current, err = h.currentCephCSIBuild(ctx, namespace)
	return in, err
}

// rememberProven keeps, for each node of nodes, the boot it was proven in
// (provenNow, or an earlier read of this boot), and forgets the nodes the
// cluster no longer has. A node stays proven while it runs the boot it was
// proven in: its CSI plugin restarts with every roll of the drivers, and a
// node proven a minute ago must not turn unknown for the two minutes its new
// plugin needs to prove it again (a flip to the older build, for the roll
// the standard build itself started). A new boot may have another CPU (a VM
// moved to another host): the node has to be proven again, and is pending
// meanwhile. A proof keeps the time it was first made in that boot. Kept on
// the image set too (cephcsi_memory.go): an operator restart keeps it.
func (h *CephCSIDriversHook) rememberProven(nodes []corev1.Node, provenNow map[string]bool, now time.Time) {
	known := make(map[string]cephCSIProof, len(nodes))
	for _, node := range nodes {
		boot := node.Status.NodeInfo.BootID
		was, ok := h.proven[node.Name]
		switch {
		case ok && was.Boot == boot:
			known[node.Name] = was
		case provenNow[node.Name]:
			known[node.Name] = cephCSIProof{Boot: boot, At: now.UTC().Truncate(time.Second)}
		}
	}
	h.proven = known
}

// classifyCephCSINode is what the rule knows of an amd64 node: its level
// annotation when valid; else proven when the standard build ran on it;
// else pending while it turned Ready less than cephCSIPendingFor ago.
func classifyCephCSINode(node corev1.Node, proven bool, now time.Time) cephCSINode {
	n := cephCSINode{name: node.Name}
	switch level := node.Annotations[k4allv1alpha1.NodeX86LevelAnnotation]; level {
	case "v1", "v2", "v3", "v4":
		n.level = level
		return n
	}
	if proven {
		n.proven = true
		return n
	}
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue &&
			now.Sub(cond.LastTransitionTime.Time) < cephCSIPendingFor {
			n.pending, n.readySince = true, cond.LastTransitionTime.Time
		}
	}
	return n
}

// provenNodes are the nodes where a container of a standard cephcsi build
// (standardCephCSIImage) has been Ready, running, for cephCSIProvenAfter:
// the node's CPU runs x86-64-v3 or later.
func provenNodes(pods []corev1.Pod, now time.Time) map[string]bool {
	proven := map[string]bool{}
	for _, pod := range pods {
		if pod.Spec.NodeName == "" {
			continue
		}
		images := make(map[string]string, len(pod.Spec.Containers))
		for _, c := range pod.Spec.Containers {
			images[c.Name] = c.Image
		}
		for _, st := range pod.Status.ContainerStatuses {
			running := st.State.Running
			if st.Ready && running != nil && standardCephCSIImage(images[st.Name]) &&
				now.Sub(running.StartedAt.Time) >= cephCSIProvenAfter {
				proven[pod.Spec.NodeName] = true
			}
		}
	}
	return proven
}

// currentCephCSIBuild is the build the RBD Driver runs: the older one when
// it names a k4all image set of a -rocky9 tag, else the standard one (an
// image set of another, or none: ceph-csi-operator's own default is a
// standard build). Empty while there is no Driver, or not its API yet.
func (h *CephCSIDriversHook) currentCephCSIBuild(ctx context.Context, namespace string) (string, error) {
	h.driverSet = ""
	driver := &unstructured.Unstructured{}
	driver.SetAPIVersion(csiDriverAPIVersion)
	driver.SetKind(csiDriverKind)
	err := h.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: cephRBDDriver}, driver)
	switch {
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("get Driver %s/%s: %w", namespace, cephRBDDriver, err)
	}
	name, _, _ := unstructured.NestedString(driver.Object, "spec", "imageSet", "name")
	h.driverSet = name
	if strings.HasPrefix(name, cephCSIImageSetPrefix) && strings.HasSuffix(name, olderCPUsTagSuffix) {
		return k4allv1alpha1.RookCSIImageOlderCPUs, nil
	}
	return k4allv1alpha1.RookCSIImageStandard, nil
}

// cephCSIOverride is the componentOverride that sets the cephcsi image, and
// the image it sets when it can be read; nil when none does:
//   - rook-ceph's csi.cephcsi, which Rook renders into its image set;
//   - an imageSet of a driver of ceph-csi-drivers, or of the OperatorConfig's
//     driverSpecDefaults: a ConfigMap whose plugin key names the image.
func (h *CephCSIDriversHook) cephCSIOverride(
	ctx context.Context, namespace string, config k4allv1alpha1.ClusterConfigSpec,
) (*cephCSIOverride, error) {
	if values := componentOverrideValues(config, rookCephComponent); values != nil {
		if cephcsi, found, _ := unstructured.NestedMap(values, "csi", "cephcsi"); found {
			repo, _, _ := unstructured.NestedString(cephcsi, "repository")
			tag, _, _ := unstructured.NestedString(cephcsi, "tag")
			override := &cephCSIOverride{where: rookCephComponent + ".values.csi.cephcsi"}
			if repo != "" && tag != "" {
				override.image = repo + ":" + tag
			}
			return override, nil
		}
	}
	values := componentOverrideValues(config, CephCSIDriversComponent)
	if values == nil {
		return nil, nil
	}
	var where, setName string
	if name, found, _ := unstructured.NestedString(values, "operatorConfig", "driverSpecDefaults", "imageSet", "name"); found {
		where, setName = CephCSIDriversComponent+".values.operatorConfig.driverSpecDefaults.imageSet", name
	}
	drivers, _, _ := unstructured.NestedMap(values, "drivers")
	names := make([]string, 0, len(drivers))
	for name := range drivers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, driver := range names {
		if name, found, _ := unstructured.NestedString(drivers, driver, "imageSet", "name"); found {
			where, setName = CephCSIDriversComponent+".values.drivers."+driver+".imageSet", name
			break
		}
	}
	if where == "" {
		return nil, nil
	}
	override := &cephCSIOverride{where: where}
	set := &corev1.ConfigMap{}
	err := h.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: setName}, set)
	switch {
	case err == nil:
		override.image = set.Data[cephCSIPluginKey]
	case !apierrors.IsNotFound(err):
		return nil, fmt.Errorf("get the image set %s/%s: %w", namespace, setName, err)
	}
	return override, nil
}

// rookCephComponent is the component of Rook's operator.
const rookCephComponent = "rook-ceph"

// componentOverrideValues are the values of the ClusterConfig's
// componentOverride of component; nil without any.
func componentOverrideValues(config k4allv1alpha1.ClusterConfigSpec, component string) map[string]interface{} {
	override, ok := config.ComponentOverrides[component]
	if !ok || override.Values == nil {
		return nil
	}
	values := map[string]interface{}{}
	if err := json.Unmarshal(override.Values.Raw, &values); err != nil {
		return nil
	}
	return values
}

// ClusterInputs names the image set the drivers must name, whether the CephFS
// driver runs, and the lease of the controllers (shortLeaseWanted): the
// component is applied again when the image rule chooses another build, the
// CephFS driver comes or goes, or the cluster gets a second node. Empty while
// k4all sets none of them.
func (h *CephCSIDriversHook) ClusterInputs(
	ctx context.Context, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
) (string, error) {
	image, err := h.Image(ctx, spec, config)
	if err != nil {
		return "", err
	}
	cephFS, err := h.cephFSDriverWanted(ctx, config)
	if err != nil {
		return "", err
	}
	var inputs []string
	if image.Variant != "" {
		inputs = append(inputs, "cephcsi="+image.ImageSet)
	}
	if cephFS {
		inputs = append(inputs, "cephfs=on")
	}
	short, err := h.shortLeaseWanted(ctx)
	if err != nil {
		return "", err
	}
	if short {
		inputs = append(inputs, fmt.Sprintf("lease=%d/%d/%d", cephCSILeaseSeconds, cephCSIRenewSeconds, cephCSIRetrySeconds))
	}
	return strings.Join(inputs, ";"), nil
}

// PreInstall turns the CephFS driver on while it is wanted
// (cephFSDriverWanted), writes the image-set ConfigMap of the build the
// image rule chooses, and names it as the imageSet of the RBD and CephFS
// drivers (a driver that is off renders no Driver, and ignores it). It
// waits (Waiting) while no driver runs and a node has not reported its level
// yet. A componentOverride that sets the image: no image set. With more than
// one node the controllers get k4all's lease (cephCSILeaseValues).
func (h *CephCSIDriversHook) PreInstall(
	ctx context.Context, _ string, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
	values map[string]interface{},
) (map[string]interface{}, error) {
	image, err := h.Image(ctx, spec, config)
	switch {
	case err != nil:
		return nil, err
	case image.Wait:
		return nil, Waiting{Reason: image.Message}
	}
	cephFS, err := h.cephFSDriverWanted(ctx, config)
	if err != nil {
		return nil, err
	}
	if cephFS {
		cephFSDriverValues(values)
	}
	short, err := h.shortLeaseWanted(ctx)
	if err != nil {
		return nil, err
	}
	if short {
		cephCSILeaseValues(values)
	}
	if image.Variant == "" {
		return values, nil
	}
	if err := h.applyImageSet(ctx, cephCSINamespace(spec), image.ImageSet, image.Image); err != nil {
		return nil, err
	}
	for _, driver := range []string{"rbd", "cephfs"} {
		nested(values, "drivers", driver, "imageSet")["name"] = image.ImageSet
	}
	h.log.Info("cephcsi build", "variant", image.Variant, "image", image.Image, "reason", image.Reason)
	return values, nil
}

// applyImageSet writes the image-set ConfigMap name, for the plugin image,
// with the image rule's memory, as k4all-operator. Unchanged, it writes
// nothing.
func (h *CephCSIDriversHook) applyImageSet(ctx context.Context, namespace, name, image string) error {
	h.mu.Lock()
	memory, err := h.memory().encode()
	h.mu.Unlock()
	if err != nil {
		return err
	}
	set := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]interface{}{
			"name":        name,
			"namespace":   namespace,
			"annotations": map[string]interface{}{cephCSIMemoryAnnotation: memory},
			"labels": map[string]interface{}{
				"app.kubernetes.io/managed-by": "k4all-operator",
				cephCSIImageSetLabel:           "true",
			},
		},
		"data": map[string]interface{}{cephCSIPluginKey: image},
	}}
	if err := h.client.Apply(ctx, client.ApplyConfigurationFromUnstructured(set),
		client.FieldOwner(ownedFieldManager), client.ForceOwnership); err != nil {
		return fmt.Errorf("apply the image set %s/%s: %w", namespace, name, err)
	}
	return nil
}

// Sync keeps the image rule's memory on the image set the RBD Driver names
// (saveMemory), deletes the image sets of k4all that no Driver names any
// more, but the one of the build chosen now, and comes back while a timer of
// the rule runs (a pending node, the 10-minute hold).
func (h *CephCSIDriversHook) Sync(
	ctx context.Context, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
) (time.Duration, error) {
	image, err := h.Image(ctx, spec, config)
	if err != nil {
		return cephCSIRecheck, err
	}
	if err := h.saveMemory(ctx, cephCSINamespace(spec)); err != nil {
		return cephCSIRecheck, err
	}
	return image.RecheckAfter, h.deleteStaleImageSets(ctx, cephCSINamespace(spec), image.ImageSet)
}

// Cleanup deletes k4all's image sets with the drivers.
func (h *CephCSIDriversHook) Cleanup(ctx context.Context, _ string, _ k4allv1alpha1.ClusterConfigSpec) error {
	return h.deleteStaleImageSets(ctx, rookNamespace, "")
}

// deleteStaleImageSets deletes k4all's image sets in namespace that no
// Driver names, keep excepted.
func (h *CephCSIDriversHook) deleteStaleImageSets(ctx context.Context, namespace, keep string) error {
	sets := &corev1.ConfigMapList{}
	if err := h.client.List(ctx, sets, client.InNamespace(namespace),
		client.MatchingLabels{cephCSIImageSetLabel: "true"}); err != nil {
		return fmt.Errorf("list the image sets of %s: %w", namespace, err)
	}
	if len(sets.Items) == 0 {
		return nil
	}
	named := map[string]bool{keep: true}
	drivers := &unstructured.UnstructuredList{}
	drivers.SetAPIVersion(csiDriverAPIVersion)
	drivers.SetKind(csiDriverKind + "List")
	switch err := h.client.List(ctx, drivers, client.InNamespace(namespace)); {
	case err != nil && !kindNotServed(err):
		return fmt.Errorf("list the Drivers of %s: %w", namespace, err)
	case err == nil:
		for _, d := range drivers.Items {
			name, _, _ := unstructured.NestedString(d.Object, "spec", "imageSet", "name")
			named[name] = true
		}
	}
	for i := range sets.Items {
		set := &sets.Items[i]
		if named[set.Name] || !strings.HasPrefix(set.Name, cephCSIImageSetPrefix) {
			continue
		}
		h.log.Info("deleting an image set no Driver names", "name", set.Name)
		if err := h.client.Delete(ctx, set); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete the image set %s/%s: %w", namespace, set.Name, err)
		}
	}
	return nil
}
