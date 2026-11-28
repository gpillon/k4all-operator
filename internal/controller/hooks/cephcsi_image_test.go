package hooks

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/operatorscheme"
)

// The cephcsi build of the Ceph CSI drivers (gpillon/k4all#121).

const (
	testCephCSIImage  = "quay.io/cephcsi/cephcsi:v3.18.2"
	testOlderCPUs     = "quay.io/cephcsi/cephcsi:v3.18.2-rocky9"
	testStandardSet   = "k4all-cephcsi-v3.18.2"
	testOlderCPUsSet  = "k4all-cephcsi-v3.18.2-rocky9"
	standardBuild     = k4allv1alpha1.RookCSIImageStandard
	olderCPUsBuild    = k4allv1alpha1.RookCSIImageOlderCPUs
	reasonStandard    = k4allv1alpha1.ReasonCephCSIStandardImage
	reasonOlderCPU    = k4allv1alpha1.ReasonCephCSIOlderCPUNode
	reasonUnknown     = k4allv1alpha1.ReasonCephCSINodeLevelUnknown
	reasonPending     = k4allv1alpha1.ReasonCephCSINodeLevelPending
	reasonOverride    = k4allv1alpha1.ReasonCephCSIOverride
	reasonCompOverrid = k4allv1alpha1.ReasonCephCSIComponentOverride
)

var testNow = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

func level(name, l string) cephCSINode { return cephCSINode{name: name, level: l} }
func proven(name string) cephCSINode   { return cephCSINode{name: name, proven: true} }
func unknown(name string) cephCSINode  { return cephCSINode{name: name} }
func pending(name string) cephCSINode {
	return cephCSINode{name: name, pending: true, readySince: testNow.Add(-time.Minute)}
}

// The rule as a table: the build, the reason and the condition's status
// for what the cluster has.
func TestChooseCephCSIImage(t *testing.T) {
	for _, tc := range []struct {
		name     string
		in       cephCSIInputs
		variant  string
		reason   string
		status   metav1.ConditionStatus
		wait     bool
		fragment string
	}{
		{name: "every node v3",
			in:      cephCSIInputs{nodes: []cephCSINode{level("a", "v3"), level("b", "v4"), level("c", "v3")}, current: standardBuild},
			variant: standardBuild, reason: reasonStandard, status: metav1.ConditionTrue,
			fragment: "cephcsi v3.18.2, the standard build: every amd64 node runs x86-64-v3 or later"},
		{name: "one node v2",
			in:      cephCSIInputs{nodes: []cephCSINode{level("a", "v3"), level("kube-worker-x7k2p", "v2")}, current: standardBuild},
			variant: olderCPUsBuild, reason: reasonOlderCPU, status: metav1.ConditionTrue,
			fragment: "cephcsi v3.18.2-rocky9, the build for CPUs below x86-64-v3: node kube-worker-x7k2p reports x86-64-v2"},
		{name: "a node on a release before v2.7.2",
			in:      cephCSIInputs{nodes: []cephCSINode{level("a", "v3"), unknown("old")}, current: standardBuild},
			variant: olderCPUsBuild, reason: reasonUnknown, status: metav1.ConditionTrue,
			fragment: "node old reports no x86-64 level"},
		{name: "a node on a release before v2.7.2, proven by its running plugin",
			in:      cephCSIInputs{nodes: []cephCSINode{level("a", "v3"), proven("old")}, current: standardBuild},
			variant: standardBuild, reason: reasonStandard, status: metav1.ConditionTrue},
		{name: "a v2.7.1 cluster at its first v0.7.0 sync: every node proven, the operator's default build",
			in:      cephCSIInputs{nodes: []cephCSINode{proven("a"), proven("b"), proven("c")}, current: standardBuild},
			variant: standardBuild, reason: reasonStandard, status: metav1.ConditionTrue},
		{name: "a node that just joined a standard cluster",
			in:      cephCSIInputs{nodes: []cephCSINode{level("a", "v3"), pending("new")}, current: standardBuild},
			variant: standardBuild, reason: reasonPending, status: metav1.ConditionTrue,
			fragment: "cephcsi v3.18.2, the standard build, kept while node new (Ready since 2026-11-28T11:59:00Z) has not reported"},
		{name: "a node that just joined a cluster of the older build",
			in:      cephCSIInputs{nodes: []cephCSINode{level("a", "v2"), pending("new")}, current: olderCPUsBuild},
			variant: olderCPUsBuild, reason: reasonOlderCPU, status: metav1.ConditionTrue},
		{name: "a pending node on a cluster whose drivers run the older build",
			in:      cephCSIInputs{nodes: []cephCSINode{level("a", "v3"), pending("new")}, current: olderCPUsBuild},
			variant: olderCPUsBuild, reason: reasonPending, status: metav1.ConditionTrue, fragment: "kept while node new"},
		{name: "no driver yet, a node pending: the install waits",
			in:   cephCSIInputs{nodes: []cephCSINode{pending("bootstrap")}},
			wait: true, reason: reasonPending, status: metav1.ConditionTrue,
			fragment: "the Ceph CSI drivers wait for node bootstrap (Ready since 2026-11-28T11:59:00Z) to report its x86-64 level, at most 5m0s"},
		{name: "no driver yet, a pending node next to a v2 one: no wait",
			in:      cephCSIInputs{nodes: []cephCSINode{pending("bootstrap"), level("b", "v2")}},
			variant: olderCPUsBuild, reason: reasonOlderCPU, status: metav1.ConditionTrue},
		{name: "fresh install on a v3 node", in: cephCSIInputs{nodes: []cephCSINode{level("bootstrap", "v3")}},
			variant: standardBuild, reason: reasonStandard, status: metav1.ConditionTrue},
		{name: "arm64 only", in: cephCSIInputs{current: standardBuild},
			variant: standardBuild, reason: reasonStandard, status: metav1.ConditionTrue, fragment: "no node is amd64"},
		{name: "mixed arm64 and a v2 amd64 node: only the amd64 node takes part",
			in:      cephCSIInputs{nodes: []cephCSINode{level("amd", "v2")}, current: standardBuild},
			variant: olderCPUsBuild, reason: reasonOlderCPU, status: metav1.ConditionTrue},
		{name: "Standard forced on a v2 node",
			in:      cephCSIInputs{variant: standardBuild, nodes: []cephCSINode{level("a", "v3"), level("old-cpu", "v2")}},
			variant: standardBuild, reason: reasonOverride, status: metav1.ConditionFalse,
			fragment: "as features.rook.csi.imageVariant sets, but node old-cpu reports x86-64-v2: the standard build needs x86-64-v3"},
		{name: "Standard forced on v3 nodes",
			in:      cephCSIInputs{variant: standardBuild, nodes: []cephCSINode{level("a", "v3")}},
			variant: standardBuild, reason: reasonOverride, status: metav1.ConditionTrue},
		{name: "OlderCPUs forced on v3 nodes",
			in:      cephCSIInputs{variant: olderCPUsBuild, nodes: []cephCSINode{level("a", "v3")}},
			variant: olderCPUsBuild, reason: reasonOverride, status: metav1.ConditionTrue,
			fragment: "cephcsi v3.18.2-rocky9, the build for CPUs below x86-64-v3, as features.rook.csi.imageVariant sets"},
		{name: "Auto set: the rule",
			in:      cephCSIInputs{variant: k4allv1alpha1.RookCSIImageAuto, nodes: []cephCSINode{level("a", "v2")}},
			variant: olderCPUsBuild, reason: reasonOlderCPU, status: metav1.ConditionTrue},
		{name: "a component override that names what Auto would choose",
			in: cephCSIInputs{nodes: []cephCSINode{level("a", "v2")}, current: standardBuild,
				override: &cephCSIOverride{where: "rook-ceph.values.csi.cephcsi", image: testOlderCPUs}},
			reason: reasonCompOverrid, status: metav1.ConditionTrue,
			fragment: "k4all sets no cephcsi image: componentOverrides rook-ceph.values.csi.cephcsi names " +
				testOlderCPUs + "; Auto would choose " + testOlderCPUs + " too: you can drop the override"},
		{name: "a component override of another image",
			in: cephCSIInputs{nodes: []cephCSINode{level("a", "v3")}, current: standardBuild,
				override: &cephCSIOverride{where: "rook-ceph.values.csi.cephcsi", image: testOlderCPUs}},
			reason: reasonCompOverrid, status: metav1.ConditionTrue, fragment: "; Auto would choose " + testCephCSIImage},
		{name: "a component override of the standard build on a v2 node",
			in: cephCSIInputs{nodes: []cephCSINode{level("a", "v2")}, current: standardBuild,
				override: &cephCSIOverride{where: "ceph-csi-drivers.values.drivers.rbd.imageSet", image: "quay.io/cephcsi/cephcsi:v3.18.1"}},
			reason: reasonCompOverrid, status: metav1.ConditionFalse, fragment: "node a reports x86-64-v2"},
		{name: "a component override whose image cannot be read",
			in: cephCSIInputs{nodes: []cephCSINode{level("a", "v3")},
				override: &cephCSIOverride{where: "ceph-csi-drivers.values.drivers.rbd.imageSet"}},
			reason: reasonCompOverrid, status: metav1.ConditionTrue,
			fragment: "componentOverrides ceph-csi-drivers.values.drivers.rbd.imageSet sets the cephcsi image"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.in.image = testCephCSIImage
			var since time.Time
			got := chooseCephCSIImage(tc.in, testNow, &since)
			if got.Variant != tc.variant || got.Reason != tc.reason || got.Status != tc.status || got.Wait != tc.wait {
				t.Errorf("got %s (%s, %s, wait %t), want %s (%s, %s, wait %t): %s", got.Variant, got.Reason, got.Status,
					got.Wait, tc.variant, tc.reason, tc.status, tc.wait, got.Message)
			}
			want := map[string][2]string{
				standardBuild:  {testCephCSIImage, testStandardSet},
				olderCPUsBuild: {testOlderCPUs, testOlderCPUsSet},
			}[tc.variant]
			if got.Image != want[0] || got.ImageSet != want[1] {
				t.Errorf("image %q in %q, want %q in %q", got.Image, got.ImageSet, want[0], want[1])
			}
			if !strings.Contains(got.Message, tc.fragment) {
				t.Errorf("message %q\nlacks %q", got.Message, tc.fragment)
			}
		})
	}
}

// Back to the standard build only once every node has run x86-64-v3 for 10
// minutes: the older build stays meanwhile, and the hold starts again when
// a node stops being v3 before the 10 minutes are over. The switch itself
// does not restart the hold: the PreInstall of the same apply reads the
// rule again before the Driver has moved.
func TestChooseCephCSIImage_BackToStandardAfterTenMinutes(t *testing.T) {
	v3 := cephCSIInputs{image: testCephCSIImage, nodes: []cephCSINode{level("a", "v3")}, current: olderCPUsBuild}
	var since time.Time
	at := func(d time.Duration, in cephCSIInputs) CephCSIImage {
		return chooseCephCSIImage(in, testNow.Add(d), &since)
	}

	if got := at(0, v3); got.Variant != olderCPUsBuild || got.Reason != reasonPending || got.RecheckAfter == 0 {
		t.Fatalf("at once: %s (%s), want the older build kept, pending, with a recheck: %s", got.Variant, got.Reason, got.Message)
	} else if !strings.Contains(got.Message, "at 2026-11-28T12:10:00Z") {
		t.Errorf("message %q lacks when the switch comes", got.Message)
	}
	if got := at(9*time.Minute, v3); got.Variant != olderCPUsBuild {
		t.Fatalf("after 9 minutes: %s, want the older build", got.Variant)
	}
	unknownAgain := v3
	unknownAgain.nodes = []cephCSINode{level("a", "v3"), unknown("rejoined")}
	if got := at(9*time.Minute+30*time.Second, unknownAgain); got.Variant != olderCPUsBuild || got.Reason != reasonUnknown {
		t.Fatalf("a node unknown again: %s (%s)", got.Variant, got.Reason)
	}
	if got := at(11*time.Minute, v3); got.Variant != olderCPUsBuild {
		t.Fatalf("11 minutes, the hold starting again: %s, want the older build", got.Variant)
	}
	if got := at(20*time.Minute+59*time.Second, v3); got.Variant != olderCPUsBuild {
		t.Fatalf("9m59s into the new hold: %s, want the older build", got.Variant)
	}
	if got := at(21*time.Minute, v3); got.Variant != standardBuild || got.Reason != reasonStandard {
		t.Fatalf("10 minutes into the new hold: %s (%s), want the standard build", got.Variant, got.Reason)
	}
	if got := at(21*time.Minute+time.Second, v3); got.Variant != standardBuild {
		t.Fatalf("the PreInstall of the switch: %s, want the standard build still", got.Variant)
	}
	switched := v3
	switched.current = standardBuild
	if got := at(20*time.Minute, switched); got.Variant != standardBuild || !since.IsZero() {
		t.Fatalf("after the switch: %s, hold since %v; want the standard build and no hold", got.Variant, since)
	}
}

// The image references and the names of their image sets.
func TestCephCSIImageNames(t *testing.T) {
	for ref, want := range map[string][2]string{
		"quay.io/cephcsi/cephcsi:v3.18.2":         {"quay.io/cephcsi/cephcsi:v3.18.2-rocky9", "k4all-cephcsi-v3.18.2"},
		"quay.io/cephcsi/cephcsi:v3.18.2-rocky9":  {"quay.io/cephcsi/cephcsi:v3.18.2-rocky9", "k4all-cephcsi-v3.18.2-rocky9"},
		"registry.local:5000/cephcsi:V3_19_0":     {"registry.local:5000/cephcsi:V3_19_0-rocky9", "k4all-cephcsi-v3-19-0"},
		"quay.io/cephcsi/cephcsi@sha256:55eac6e7": {"quay.io/cephcsi/cephcsi@sha256:55eac6e7", "k4all-cephcsi-untagged"},
	} {
		if got := olderCPUsImage(ref); got != want[0] {
			t.Errorf("olderCPUsImage(%q) = %q, want %q", ref, got, want[0])
		}
		if got := cephCSIImageSetName(ref); got != want[1] {
			t.Errorf("cephCSIImageSetName(%q) = %q, want %q", ref, got, want[1])
		}
	}
	for ref, standard := range map[string]bool{
		"quay.io/cephcsi/cephcsi:v3.18.1":                    true,
		"quay.io/cephcsi/cephcsi:v3.18.2":                    true,
		"quay.io/cephcsi/cephcsi:v3.19.0":                    true,
		"quay.io/cephcsi/cephcsi:v3.18.2@sha256:55eac6e7":    true,
		"quay.io/cephcsi/cephcsi:v3.18.2-rocky9":             false,
		"quay.io/cephcsi/cephcsi:v3.17.0":                    false,
		"quay.io/cephcsi/cephcsi:canary":                     false,
		"quay.io/cephcsi/cephcsi@sha256:55eac6e7":            false,
		"registry.k8s.io/sig-storage/csi-provisioner:v6.0.0": false,
	} {
		if got := standardCephCSIImage(ref); got != standard {
			t.Errorf("standardCephCSIImage(%q) = %t, want %t", ref, got, standard)
		}
	}
}

// amd64Node is a Ready amd64 node, Ready since readySince, with level as
// its x86-64 annotation ("" for none), in boot boot.
func amd64Node(name, level string, readySince time.Time, boot string) *corev1.Node {
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{corev1.LabelArchStable: "amd64"}},
		Status: corev1.NodeStatus{
			NodeInfo: corev1.NodeSystemInfo{BootID: boot},
			Conditions: []corev1.NodeCondition{{
				Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(readySince),
			}},
		},
	}
	if level != "" {
		node.Annotations = map[string]string{k4allv1alpha1.NodeX86LevelAnnotation: level}
	}
	return node
}

// cephCSIPlugin is a node plugin pod of image on node, its plugin container
// Ready since started.
func cephCSIPlugin(name, node, image string, started time.Time) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: rookNamespace, Name: name},
		Spec: corev1.PodSpec{NodeName: node, Containers: []corev1.Container{
			{Name: "csi-rbdplugin", Image: image},
			{Name: "driver-registrar", Image: "registry.k8s.io/sig-storage/csi-node-driver-registrar:v2.15.0"},
		}},
		Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
			Name: "csi-rbdplugin", Ready: true,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(started)}},
		}}},
	}
}

// cephCSIHook is the ceph-csi-drivers hook over a fake cluster of objects,
// its clock at *now.
func cephCSIHook(t *testing.T, now *time.Time, objects ...client.Object) (*CephCSIDriversHook, client.Client) {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(operatorscheme.New()).WithObjects(objects...).Build()
	h := NewCephCSIDriversHook(c, logr.Discard())
	h.now = func() time.Time { return *now }
	return h, c
}

var cephCSISpec = k4allv1alpha1.ComponentSpec{
	Type: k4allv1alpha1.ComponentTypeHelm, Version: "1.1.0", Chart: "ceph-csi-drivers",
	Namespace: rookNamespace, Image: testCephCSIImage, FeatureGate: "rook",
}

// What the hook reads of the cluster: the level annotations of the amd64
// nodes only; a node with none is proven by a standard build Ready on it for
// 2 minutes (and stays proven in that boot, through a roll of its plugin),
// pending while it turned Ready less than 5 minutes ago, unknown after.
func TestCephCSIImage_FromTheCluster(t *testing.T) {
	now := testNow
	old := testNow.Add(-time.Hour)
	arm := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "arm", Labels: map[string]string{corev1.LabelArchStable: "arm64"}}}
	h, c := cephCSIHook(t, &now,
		amd64Node("v3-node", "v3", old, "b1"),
		amd64Node("old-release", "", old, "b2"),
		amd64Node("garbage", "x86-64-v3", old, "b3"),
		arm,
		cephCSIPlugin("plugin-old", "old-release", "quay.io/cephcsi/cephcsi:v3.18.1", testNow.Add(-90*time.Second)),
		cephCSIPlugin("plugin-garbage", "garbage", "quay.io/cephcsi/cephcsi:v3.18.1", testNow.Add(-10*time.Minute)),
	)
	ctx := context.Background()
	image := func() CephCSIImage {
		t.Helper()
		got, err := h.Image(ctx, cephCSISpec, k4allv1alpha1.ClusterConfigSpec{})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	// old-release's plugin has run for 90 s only: not proven yet.
	if got := image(); got.Variant != olderCPUsBuild || !strings.Contains(got.Message, "node old-release reports no x86-64 level") ||
		strings.Contains(got.Message, "garbage") || strings.Contains(got.Message, "arm") {
		t.Fatalf("before 2 minutes: %s (%s): %s", got.Variant, got.Reason, got.Message)
	}
	now = testNow.Add(31 * time.Second)
	if got := image(); got.Variant != standardBuild || got.Reason != reasonStandard {
		t.Fatalf("proven after 2 minutes: %s (%s): %s", got.Variant, got.Reason, got.Message)
	}

	// The drivers roll: the new plugin has run for seconds, the node stays
	// proven in its boot.
	for _, name := range []string{"plugin-old", "plugin-garbage"} {
		if err := c.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: rookNamespace, Name: name}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Create(ctx, cephCSIPlugin("plugin-new", "old-release", testCephCSIImage, now.Add(-5*time.Second))); err != nil {
		t.Fatal(err)
	}
	if got := image(); got.Variant != standardBuild {
		t.Fatalf("through the roll of the plugins: %s (%s): %s", got.Variant, got.Reason, got.Message)
	}

	// A new boot: proven again only by a plugin of that boot; pending for 5
	// minutes after it turned Ready (with no Driver here, the install
	// waits), unknown after.
	if err := c.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: rookNamespace, Name: "plugin-new"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "old-release"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, amd64Node("old-release", "", now.Add(-time.Minute), "b2-next")); err != nil {
		t.Fatal(err)
	}
	if got := image(); !got.Wait || got.Reason != reasonPending || !strings.Contains(got.Message, "node old-release") {
		t.Fatalf("after a reboot: %s (%s, wait %t): %s", got.Variant, got.Reason, got.Wait, got.Message)
	}
	now = now.Add(5 * time.Minute)
	if got := image(); got.Variant != olderCPUsBuild || got.Reason != reasonUnknown {
		t.Fatalf("5 minutes after the reboot, no level, no plugin in this boot: %s (%s): %s",
			got.Variant, got.Reason, got.Message)
	}
}

// The component overrides that set the image: rook-ceph's csi.cephcsi (the
// #121 workaround) and an imageSet of a driver, whose ConfigMap names it.
func TestCephCSIImage_ComponentOverrides(t *testing.T) {
	now := testNow
	h, _ := cephCSIHook(t, &now,
		amd64Node("a", "v2", testNow.Add(-time.Hour), "b"),
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: rookNamespace, Name: "my-images"},
			Data:       map[string]string{"plugin": testOlderCPUs},
		},
	)
	for name, tc := range map[string]struct {
		component, values, fragment string
	}{
		"rook-ceph's csi.cephcsi": {"rook-ceph",
			`{"csi":{"cephcsi":{"repository":"quay.io/cephcsi/cephcsi","tag":"v3.18.2-rocky9"}}}`,
			"componentOverrides rook-ceph.values.csi.cephcsi names " + testOlderCPUs + "; Auto would choose " +
				testOlderCPUs + " too: you can drop the override"},
		"a driver's imageSet": {"ceph-csi-drivers", `{"drivers":{"rbd":{"imageSet":{"name":"my-images"}}}}`,
			"componentOverrides ceph-csi-drivers.values.drivers.rbd.imageSet names " + testOlderCPUs},
		"the OperatorConfig's imageSet": {"ceph-csi-drivers",
			`{"operatorConfig":{"driverSpecDefaults":{"imageSet":{"name":"no-such-set"}}}}`,
			"componentOverrides ceph-csi-drivers.values.operatorConfig.driverSpecDefaults.imageSet sets the cephcsi image"},
	} {
		t.Run(name, func(t *testing.T) {
			config := k4allv1alpha1.ClusterConfigSpec{ComponentOverrides: map[string]k4allv1alpha1.ComponentOverride{
				tc.component: {Values: &apiextensionsv1.JSON{Raw: []byte(tc.values)}},
			}}
			got, err := h.Image(context.Background(), cephCSISpec, config)
			if err != nil {
				t.Fatal(err)
			}
			if got.Variant != "" || got.Reason != reasonCompOverrid || !strings.Contains(got.Message, tc.fragment) {
				t.Errorf("%q (%s): %s\nwant k4all setting none, with %q", got.Variant, got.Reason, got.Message, tc.fragment)
			}
		})
	}

	// Other values of the components set no image.
	config := k4allv1alpha1.ClusterConfigSpec{ComponentOverrides: map[string]k4allv1alpha1.ComponentOverride{
		"rook-ceph":        {Values: &apiextensionsv1.JSON{Raw: []byte(`{"csi":{"enableRbdDriver":true}}`)}},
		"ceph-csi-drivers": {Values: &apiextensionsv1.JSON{Raw: []byte(`{"drivers":{"cephfs":{"enabled":true}}}`)}},
	}}
	if got, err := h.Image(context.Background(), cephCSISpec, config); err != nil || got.Variant != olderCPUsBuild {
		t.Errorf("other override values: %+v, %v; want the rule's choice", got, err)
	}
}
