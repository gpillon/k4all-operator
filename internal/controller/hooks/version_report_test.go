package hooks

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/gpillon/k4all-operator/internal/engine"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestVirtHook_NoKubeVirtCRIsNotInstalled(t *testing.T) {
	h := NewVirtHook(fake.NewClientBuilder().Build(), logr.Discard())

	version, ready, err := h.RunningVersion(context.Background())

	if err != nil || version != "" || ready {
		t.Fatalf("got (%q, %t, %v), want (\"\", false, nil): KubeVirt is not installed", version, ready, err)
	}
}

// kubeVirtCR is the KubeVirt CR as virt-operator reports it: observed is the
// version it runs, target the one it is rolling out.
func kubeVirtCR(observed, target string, conditions map[string]string) client.Object {
	cr := &unstructured.Unstructured{}
	cr.SetAPIVersion("kubevirt.io/v1")
	cr.SetKind("KubeVirt")
	cr.SetNamespace("kubevirt")
	cr.SetName("kubevirt")
	conds := make([]interface{}, 0, len(conditions))
	for typ, status := range conditions {
		conds = append(conds, map[string]interface{}{"type": typ, "status": status})
	}
	cr.Object["status"] = map[string]interface{}{
		"observedKubeVirtVersion": observed,
		"targetKubeVirtVersion":   target,
		"phase":                   "Deployed",
		"conditions":              conds,
	}
	return cr
}

func TestVirtHook_ReportsTheVersionVirtOperatorRuns(t *testing.T) {
	cr := kubeVirtCR("v1.7.0", "v1.7.0", map[string]string{"Available": "True", "Progressing": "False", "Degraded": "False"})
	h := NewVirtHook(fake.NewClientBuilder().WithObjects(cr).Build(), logr.Discard())

	version, ready, err := h.RunningVersion(context.Background())

	if err != nil || version != "v1.7.0" || !ready {
		t.Fatalf("got (%q, %t, %v), want (\"v1.7.0\", true, nil)", version, ready, err)
	}
}

func TestVirtHook_IsNotReadyWhileAVersionRollsOut(t *testing.T) {
	cr := kubeVirtCR("v1.7.0", "v1.7.4", map[string]string{"Available": "True", "Progressing": "True", "Degraded": "False"})
	h := NewVirtHook(fake.NewClientBuilder().WithObjects(cr).Build(), logr.Discard())

	version, ready, err := h.RunningVersion(context.Background())

	if err != nil || version != "v1.7.0" || ready {
		t.Fatalf("got (%q, %t, %v), want (\"v1.7.0\", false, nil): v1.7.4 is rolling out", version, ready, err)
	}
}

// k4all-operator#201: a version that a person applied is the target long
// before it is the one that runs.
func TestTargetVersion_IsTheOneThatRollsOut(t *testing.T) {
	cdi := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": cdiAPIVersion, "kind": cdiKind, "metadata": map[string]interface{}{"name": cdiKey.Name},
		"status": map[string]interface{}{"observedVersion": "v1.65.0", "targetVersion": "v1.66.1"},
	}}
	c := fake.NewClientBuilder().WithObjects(kubeVirtCR("v1.7.0", "v1.7.4", nil), cdi).Build()
	none := fake.NewClientBuilder().Build()
	for name, tc := range map[string]struct {
		reporter engine.TargetReporter
		want     string
	}{
		"KubeVirt":    {NewVirtHook(c, logr.Discard()), "v1.7.4"},
		"CDI":         {NewCDIHook(c, logr.Discard()), "v1.66.1"},
		"no KubeVirt": {NewVirtHook(none, logr.Discard()), ""},
		"no CDI":      {NewCDIHook(none, logr.Discard()), ""},
	} {
		if got, err := tc.reporter.TargetVersion(context.Background()); err != nil || got != tc.want {
			t.Errorf("%s: %q, %v, want %q", name, got, err, tc.want)
		}
	}
}

// noKubeVirtCRD is a fake API server without the KubeVirt CRD.
func noKubeVirtCRD() client.Client {
	return fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "kubevirt.io", Kind: "KubeVirt"}}
		},
	}).Build()
}

// Before KubeVirt is ever installed its CRD does not exist either.
func TestVirtHook_NoKubeVirtCRDIsNotInstalled(t *testing.T) {
	h := NewVirtHook(noKubeVirtCRD(), logr.Discard())

	version, ready, err := h.RunningVersion(context.Background())

	if err != nil || version != "" || ready {
		t.Fatalf("got (%q, %t, %v), want (\"\", false, nil): KubeVirt is not installed", version, ready, err)
	}
}

// The reconciler finds the reporters through the registry.
func TestRegistry_KubeVirtAndCDIReportTheirVersion(t *testing.T) {
	cdi := &unstructured.Unstructured{}
	cdi.SetAPIVersion("cdi.kubevirt.io/v1beta1")
	cdi.SetKind("CDI")
	cdi.SetName("cdi")
	cdi.Object["status"] = map[string]interface{}{
		"observedVersion": "v1.64.0", "targetVersion": "v1.64.0", "phase": "Deployed",
		"conditions": []interface{}{map[string]interface{}{"type": "Available", "status": "True"}},
	}
	kv := kubeVirtCR("v1.7.0", "v1.7.0", map[string]string{"Available": "True"})
	reg := NewRegistry(fake.NewClientBuilder().WithObjects(cdi, kv).Build(), logr.Discard())

	for name, want := range map[string]string{"cdi": "v1.64.0", "kubevirt": "v1.7.0"} {
		reporter, ok := reg.Get(name).(engine.VersionReporter)
		if !ok {
			t.Errorf("%s: no VersionReporter hook", name)
			continue
		}
		version, ready, err := reporter.RunningVersion(context.Background())
		if err != nil || version != want || !ready {
			t.Errorf("%s: got (%q, %t, %v), want (%q, true, nil)", name, version, ready, err, want)
		}
	}
}

// A CR virt-operator has not reported on (it is scaled to 0, or has not run
// yet) says nothing of what runs: that is not "not installed".
func TestVirtHook_ACRWithoutAnObservedVersionCannotTell(t *testing.T) {
	cr := kubeVirtCR("", "", nil)
	h := NewVirtHook(fake.NewClientBuilder().WithObjects(cr).Build(), logr.Discard())

	version, _, err := h.RunningVersion(context.Background())

	if err == nil {
		t.Fatalf("got version %q and no error, want an error: the CR reports no version", version)
	}
	// The reconciler waits on this one instead of failing the component
	// (gpillon/k4all#81): on a fresh install the CR exists before its
	// operator has reported on it.
	if !errors.Is(err, engine.ErrNoVersionYet) {
		t.Errorf("error %q does not wrap engine.ErrNoVersionYet", err)
	}
}

func TestCDIHook_ACRWithoutAnObservedVersionCannotTell(t *testing.T) {
	cdi := &unstructured.Unstructured{}
	cdi.SetAPIVersion("cdi.kubevirt.io/v1beta1")
	cdi.SetKind("CDI")
	cdi.SetName("cdi")
	h := NewCDIHook(fake.NewClientBuilder().WithObjects(cdi).Build(), logr.Discard())

	_, _, err := h.RunningVersion(context.Background())

	if !errors.Is(err, engine.ErrNoVersionYet) {
		t.Fatalf("error %v does not wrap engine.ErrNoVersionYet", err)
	}
}

// What RolloutWaits says of the KubeVirt CR in each state of an update to
// v1.10.0. The first one is the moment after the apply: virt-operator has
// not seen the new version, and the CR still says that all is well.
func TestVirtHook_RolloutWaits(t *testing.T) {
	ready := map[string]string{"Available": "True", "Progressing": "False", "Degraded": "False"}
	moving := map[string]string{"Available": "True", "Progressing": "True", "Degraded": "False"}
	generations := func(o client.Object, generation, observed int64) client.Object {
		o.SetGeneration(generation)
		_ = unstructured.SetNestedField(o.(*unstructured.Unstructured).Object, observed, "status", "observedGeneration")
		return o
	}
	pinned := func(o client.Object, tag string) client.Object {
		_ = unstructured.SetNestedField(o.(*unstructured.Unstructured).Object, tag, "spec", "imageTag")
		return o
	}
	for name, c := range map[string]struct {
		cr    client.Object
		waits string
		gone  bool
	}{
		"right after the apply":      {kubeVirtCR("v1.9.4", "v1.9.4", ready), "KubeVirt runs v1.9.4, and its operator is rolling out v1.10.0", false},
		"while it rolls out":         {kubeVirtCR("v1.9.4", "v1.10.0", moving), "KubeVirt runs v1.9.4, and its operator is rolling out v1.10.0", false},
		"the version runs, not all":  {kubeVirtCR("v1.10.0", "v1.10.0", moving), "the operator of KubeVirt is still rolling out its workloads", false},
		"a change of the CR":         {generations(kubeVirtCR("v1.10.0", "v1.10.0", ready), 4, 3), "the operator of KubeVirt has not finished with the last change of its resource", false},
		"over":                       {generations(kubeVirtCR("v1.10.0", "v1.10.0", ready), 4, 4), "", false},
		"over, no generation":        {kubeVirtCR("v1.10.0", "v1.10.0", ready), "", false},
		"a person pins an older one": {pinned(kubeVirtCR("v1.9.4", "v1.9.4", ready), "v1.9.4"), "", false},
		"a newer version":            {kubeVirtCR("v1.10.1", "v1.10.1", ready), "", false},
		"a new install":              {kubeVirtCR("", "v1.10.0", nil), "KubeVirt is being installed: its operator has not reported a version yet", false},
		"no CR":                      {nil, "the KubeVirt resource kubevirt is not in the cluster", true},
	} {
		t.Run(name, func(t *testing.T) {
			b := fake.NewClientBuilder()
			if c.cr != nil {
				b = b.WithObjects(c.cr)
			}
			waits, gone := (&VirtHook{}).RolloutWaits(context.Background(), b.Build(), "v1.10.0")
			if waits != c.waits || gone != c.gone {
				t.Errorf("got (%q, %t), want (%q, %t)", waits, gone, c.waits, c.gone)
			}
		})
	}
}

// A node that is down keeps virt-operator from calling anything ready. The
// rollout is over all the same when virt-operator has written the version to
// its workloads and the nodes that are up run them.
func TestVirtHook_RolloutWaitsForNoNodeThatIsDown(t *testing.T) {
	const waits = "KubeVirt runs v1.9.4, and its operator is rolling out v1.10.0"
	node := func(name string, ready corev1.ConditionStatus) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}}}}
	}
	objectMeta := func(name, version, generation string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: "kubevirt", Name: name, UID: types.UID(name), Labels: map[string]string{"kubevirt.io": name},
			Annotations: map[string]string{"kubevirt.io/install-strategy-version": version, "kubevirt.io/generation": generation}}
	}
	deployment := func(name, version, generation string) *appsv1.Deployment {
		return &appsv1.Deployment{ObjectMeta: objectMeta(name, version, generation), Spec: appsv1.DeploymentSpec{Replicas: ptr.To(int32(1))},
			Status: appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}}
	}
	for name, c := range map[string]struct {
		second     corev1.ConditionStatus // Ready of node-2
		version    string                 // of virt-handler
		generation string                 // of virt-handler
		waits      string
	}{
		"a node is down":                     {corev1.ConditionUnknown, "v1.10.0", "4", ""},
		"no node is down":                    {corev1.ConditionTrue, "v1.10.0", "4", waits},
		"virt-handler is of the old version": {corev1.ConditionUnknown, "v1.9.4", "4", waits},
		"virt-handler is of the old CR":      {corev1.ConditionUnknown, "v1.10.0", "3", waits},
	} {
		t.Run(name, func(t *testing.T) {
			cr := kubeVirtCR("v1.9.4", "v1.10.0", map[string]string{"Available": "True", "Progressing": "True"})
			cr.SetGeneration(4)
			handler := &appsv1.DaemonSet{ObjectMeta: objectMeta("virt-handler", c.version, c.generation),
				Spec:   appsv1.DaemonSetSpec{Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubevirt.io": "virt-handler"}}},
				Status: appsv1.DaemonSetStatus{DesiredNumberScheduled: 2, UpdatedNumberScheduled: 1, NumberReady: 1, NumberAvailable: 1}}
			revision := &appsv1.ControllerRevision{ObjectMeta: objectMeta("virt-handler-2", "", ""), Revision: 2}
			revision.Labels = map[string]string{"kubevirt.io": "virt-handler", appsv1.DefaultDaemonSetUniqueLabelKey: "new"}
			owner := []metav1.OwnerReference{*metav1.NewControllerRef(handler, appsv1.SchemeGroupVersion.WithKind("DaemonSet"))}
			revision.OwnerReferences = owner
			pod := func(node, revision string, ready corev1.ConditionStatus) *corev1.Pod {
				return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "kubevirt", Name: "virt-handler-" + node, OwnerReferences: owner,
					Labels: map[string]string{"kubevirt.io": "virt-handler", appsv1.DefaultDaemonSetUniqueLabelKey: revision}},
					Spec: corev1.PodSpec{NodeName: node},
					Status: corev1.PodStatus{Phase: corev1.PodRunning,
						Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}}}}
			}
			cl := fake.NewClientBuilder().WithObjects(cr, node("node-1", corev1.ConditionTrue), node("node-2", c.second),
				deployment("virt-api", "v1.10.0", "4"), deployment("virt-controller", "v1.10.0", "4"), handler, revision,
				pod("node-1", "new", corev1.ConditionTrue), pod("node-2", "old", corev1.ConditionFalse)).Build()
			if got, gone := (&VirtHook{}).RolloutWaits(context.Background(), cl, "v1.10.0"); got != c.waits || gone {
				t.Errorf("got (%q, %t), want %q", got, gone, c.waits)
			}
		})
	}
}

// CDI has the same fields under other names, and no observedGeneration.
func TestCDIHook_RolloutWaits(t *testing.T) {
	cr := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "cdi.kubevirt.io/v1beta1", "kind": "CDI", "metadata": map[string]interface{}{"name": "cdi"},
		"status": map[string]interface{}{"observedVersion": "v1.64.0", "targetVersion": "v1.65.0", "conditions": []interface{}{
			map[string]interface{}{"type": "Available", "status": "True"}}},
	}}
	c, h := fake.NewClientBuilder().WithObjects(cr).Build(), &CDIHook{}
	if waits, _ := h.RolloutWaits(context.Background(), c, "v1.65.0"); waits != "CDI runs v1.64.0, and its operator is rolling out v1.65.0" {
		t.Errorf("while it rolls out: %q", waits)
	}
	if waits, _ := h.RolloutWaits(context.Background(), c, "v1.64.0"); waits != "the operator of CDI is still rolling out its workloads" {
		t.Errorf("target and observed differ: %q", waits)
	}
}

// A person pins KubeVirt in its CR: an apply does not change what runs.
func TestVirtHook_VersionPinned(t *testing.T) {
	pinned := kubeVirtCR("v1.8.0", "v1.8.0", nil).(*unstructured.Unstructured)
	pinned.Object["spec"] = map[string]interface{}{"imageTag": "v1.8.0"}
	for name, tc := range map[string]struct {
		objects []client.Object
		want    bool
	}{
		"pinned":      {[]client.Object{pinned}, true},
		"not pinned":  {[]client.Object{kubeVirtCR("v1.8.0", "v1.8.0", nil)}, false},
		"no KubeVirt": {nil, false},
	} {
		h := NewVirtHook(fake.NewClientBuilder().WithObjects(tc.objects...).Build(), logr.Discard())
		if got := h.VersionPinned(context.Background()); got != tc.want {
			t.Errorf("%s: %t, want %t", name, got, tc.want)
		}
	}
}
