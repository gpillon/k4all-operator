package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/repo"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// gpillon/k4all-operator#176: Cilium's cilium-operator on a cluster of one
// node, where a change of its pod never rolled out.

const (
	ciliumOperatorName = "cilium-operator"
	ciliumTestChart    = "cilium"
)

// ciliumChartRepo serves a chart with cilium-operator as the Cilium chart
// renders it (1.19.11 and 1.20.5, templates/cilium-operator/deployment.yaml):
// two replicas by default, which may lack one of them; with one replica, a
// rolling update that may lack it. Its image tag is the chart's version.
func ciliumChartRepo(t *testing.T, versions ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, version := range versions {
		ch := &chart.Chart{
			Metadata: &chart.Metadata{APIVersion: chart.APIVersionV2, Name: ciliumTestChart, Version: version},
			Raw:      []*chart.File{{Name: chartutil.ValuesfileName, Data: []byte("operator:\n  replicas: 2\n")}},
			Templates: []*chart.File{{Name: "templates/deployment.yaml", Data: []byte(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: ` + ciliumOperatorName + `
spec:
  replicas: {{ .Values.operator.replicas }}
  strategy:
    type: RollingUpdate
    rollingUpdate:
      maxSurge: 25%
      maxUnavailable: {{ if eq (.Values.operator.replicas | toString) "1" }}100%{{ else }}50%{{ end }}
  selector:
    matchLabels:
      io.cilium/app: operator
  template:
    metadata:
      labels:
        io.cilium/app: operator
    spec:
      containers:
        - name: cilium-operator
          image: registry.example/operator:{{ .Chart.Version }}
`)}},
		}
		if _, err := chartutil.Save(ch, dir); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	t.Cleanup(srv.Close)
	index, err := repo.IndexDirectory(dir, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := index.WriteFile(filepath.Join(dir, "index.yaml"), 0o644); err != nil {
		t.Fatal(err)
	}
	return srv.URL
}

// oneNode is the node of a cluster of one node, as cilium-operator sees it:
// the chart keeps its pods on different nodes, so one pod runs there, of the
// image runs, and every other is Pending.
type oneNode struct{ runs string }

// sync is what the Deployment controller makes of cilium-operator on that
// node. A pod of another image takes the node only once the old pod is
// gone, and the controller removes an available old pod only while more
// pods are available than the Deployment must keep (its replicas less
// maxUnavailable). With two replicas that may lack one, the one pod that
// runs is the one it must keep: it stays, the new pods stay Pending, and the
// Deployment has one replica more than it asks for, for good.
func (n *oneNode) sync(t *testing.T, c client.Client, key types.NamespacedName) {
	t.Helper()
	ctx := context.Background()
	d := &appsv1.Deployment{}
	if err := c.Get(ctx, key, d); err != nil {
		t.Fatal(err)
	}
	replicas := ptr.Deref(d.Spec.Replicas, 1)
	mayLack, err := intstr.GetScaledValueFromIntOrPercent(d.Spec.Strategy.RollingUpdate.MaxUnavailable, int(replicas), false)
	if err != nil {
		t.Fatal(err)
	}
	image := d.Spec.Template.Spec.Containers[0].Image
	d.Status = appsv1.DeploymentStatus{
		ObservedGeneration: d.Generation, Replicas: replicas, UpdatedReplicas: replicas, ReadyReplicas: 1, AvailableReplicas: 1,
	}
	if mustKeep := int(replicas) - mayLack; n.runs != "" && n.runs != image && mustKeep >= 1 {
		d.Status.Replicas = replicas + 1 // the old pod, which stays
	} else {
		n.runs = image
	}
	if err := c.Status().Update(ctx, d); err != nil {
		t.Fatal(err)
	}
}

// Cilium on a cluster of one node, with the hook's values: one
// cilium-operator replica, so a change of the chart rolls out and Cilium is
// Installed. With a second node the chart's two replicas are back, and one
// again when the cluster is back to one node. With two replicas on one node
// (an override here, every cluster before this fix) the same change never
// rolls out, and the component says which Deployment it waits for.
func TestReconcile_CiliumOperatorRollsOutOnOneNode(t *testing.T) {
	spec := k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeHelm, Namespace: takeoverNamespace, Version: "1.0.0",
		Repo: ciliumChartRepo(t, "1.0.0", "1.1.0", "1.2.0"), Chart: ciliumTestChart,
	}
	c, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{"cilium": spec})
	ctx := context.Background()
	ensureNamespace(t, c, takeoverNamespace)
	key := types.NamespacedName{Namespace: takeoverNamespace, Name: ciliumOperatorName}
	// kube-proxy runs: the hook then needs no API server endpoint to read.
	kubeProxy := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "kube-proxy"},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"k8s-app": "kube-proxy"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"k8s-app": "kube-proxy"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "kube-proxy", Image: "registry.example/kube-proxy"}}},
			},
		},
	}
	if err := c.Create(ctx, kubeProxy); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = action.NewUninstall(helmAs(t, r.RestConfig, "k4all-operator-test")).Run("cilium")
		_ = c.Delete(ctx, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}})
		_ = c.Delete(ctx, kubeProxy)
		_ = os.RemoveAll(filepath.Join(os.TempDir(), "k4all-helm-cache", ciliumTestChart))
	})
	setConfig := func(change func(*k4allv1alpha1.ClusterConfigSpec)) {
		t.Helper()
		cc := &k4allv1alpha1.ClusterConfig{}
		if err := c.Get(ctx, types.NamespacedName{Name: "k4all-cluster-config"}, cc); err != nil {
			t.Fatal(err)
		}
		change(&cc.Spec)
		if err := c.Update(ctx, cc); err != nil {
			t.Fatal(err)
		}
	}
	setConfig(func(s *k4allv1alpha1.ClusterConfigSpec) { s.Networking.CNI.Type = "cilium" })
	setVersion := func(version string) {
		t.Helper()
		rm := releaseOf(t, c)
		spec.Version = version
		rm.Spec.Components["cilium"] = spec
		if err := c.Update(ctx, rm); err != nil {
			t.Fatal(err)
		}
	}
	operator := func() *appsv1.Deployment {
		t.Helper()
		d := &appsv1.Deployment{}
		if err := c.Get(ctx, key, d); err != nil {
			t.Fatal(err)
		}
		return d
	}
	// expectApplied: Cilium was applied with replicas and an image tag.
	expectApplied := func(when string, replicas int32, mayLack, version string) {
		t.Helper()
		d := operator()
		if got := ptr.Deref(d.Spec.Replicas, 0); got != replicas || d.Spec.Strategy.RollingUpdate.MaxUnavailable.String() != mayLack ||
			d.Spec.Template.Spec.Containers[0].Image != "registry.example/operator:"+version {
			t.Fatalf("%s: cilium-operator has %d replicas, maxUnavailable %s, image %s; want %d, %s, chart %s (%s)", when, got,
				d.Spec.Strategy.RollingUpdate.MaxUnavailable, d.Spec.Template.Spec.Containers[0].Image, replicas, mayLack, version,
				componentOf(t, c, "cilium").Message)
		}
	}
	expectInstalled := func(when, version string) {
		t.Helper()
		reconcileRelease(t, r)
		if st := componentOf(t, c, "cilium"); st.State != k4allv1alpha1.ComponentStateInstalled || st.InstalledVersion != version {
			t.Fatalf("%s: %s at %q (%s), want Installed at %s", when, st.State, st.InstalledVersion, st.Message, version)
		}
	}
	node := &oneNode{}

	// One node: one replica, and the old pod may go first.
	nodeOnEnvtest(t, c, "first", corev1.ConditionTrue)
	reconcileRelease(t, r)
	expectApplied("one node", 1, "100%", "1.0.0")
	node.sync(t, c, key)
	expectInstalled("one node", "1.0.0")

	// A change of the chart rolls out.
	setVersion("1.1.0")
	reconcileRelease(t, r)
	expectApplied("one node, the chart changed", 1, "100%", "1.1.0")
	node.sync(t, c, key)
	expectInstalled("one node, the chart changed", "1.1.0")
	if node.runs != "registry.example/operator:1.1.0" {
		t.Fatalf("the node runs %s after the change", node.runs)
	}

	// A second node joins: Cilium is applied again, with the chart's two
	// replicas. Each has its node.
	second := nodeOnEnvtest(t, c, "second", corev1.ConditionTrue)
	reconcileRelease(t, r)
	expectApplied("two nodes", 2, "50%", "1.1.0")
	rollOut(t, c, key)
	expectInstalled("two nodes", "1.1.0")

	// Back to one node: one replica again.
	if err := c.Delete(ctx, second); err != nil {
		t.Fatal(err)
	}
	reconcileRelease(t, r)
	expectApplied("one node again", 1, "100%", "1.1.0")
	node.sync(t, c, key)
	expectInstalled("one node again", "1.1.0")

	// The chart's two replicas on one node, as every cluster of one node had
	// them: one runs, which is enough. A change of the chart then never
	// rolls out, and the component says so.
	setConfig(func(s *k4allv1alpha1.ClusterConfigSpec) {
		s.ComponentOverrides = map[string]k4allv1alpha1.ComponentOverride{"cilium": {
			Values: &apiextensionsv1.JSON{Raw: []byte(`{"operator":{"replicas":2}}`)}}}
	})
	reconcileRelease(t, r)
	expectApplied("two replicas on one node", 2, "50%", "1.1.0")
	node.sync(t, c, key)
	expectInstalled("two replicas on one node", "1.1.0")

	setVersion("1.2.0")
	reconcileRelease(t, r)
	expectApplied("two replicas on one node, the chart changed", 2, "50%", "1.2.0")
	node.sync(t, c, key)
	reconcileRelease(t, r)
	st := componentOf(t, c, "cilium")
	if st.State != k4allv1alpha1.ComponentStateInstalling ||
		!strings.Contains(st.Message, "deployment "+key.Namespace+"/"+ciliumOperatorName+": old replicas not terminated yet: 1") {
		t.Fatalf("two replicas on one node, the chart changed: %s (%s), want Installing, waiting for the old cilium-operator to go",
			st.State, st.Message)
	}
	if node.runs != "registry.example/operator:1.1.0" {
		t.Fatalf("the node runs %s: the old pod should have stayed", node.runs)
	}
}
