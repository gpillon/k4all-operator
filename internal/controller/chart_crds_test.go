package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

const (
	routesCRD     = "routes.chartcrds.test"
	extrasCRD     = "extras.chartcrds.test"
	chartCRDsName = "chartcrds"
)

// chartCRD is a CRD of group chartcrds.test as a chart has it. Each version is
// its name and the fields of its spec ("v1 host timeout"), the last one stored.
func chartCRD(kind string, versions ...string) *unstructured.Unstructured {
	all := make([]interface{}, 0, len(versions))
	for i, version := range versions {
		words := strings.Fields(version)
		fields := map[string]interface{}{}
		for _, field := range words[1:] {
			fields[field] = map[string]interface{}{"type": "string"}
		}
		all = append(all, map[string]interface{}{
			"name": words[0], "served": true, "storage": i == len(versions)-1,
			"schema": map[string]interface{}{"openAPIV3Schema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{
				"spec": map[string]interface{}{"type": "object", "properties": fields},
			}}},
		})
	}
	plural := strings.ToLower(kind) + "s"
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
		"metadata": map[string]interface{}{"name": plural + ".chartcrds.test"},
		"spec": map[string]interface{}{
			"group": "chartcrds.test", "scope": "Namespaced", "versions": all,
			"names": map[string]interface{}{"kind": kind, "plural": plural},
		},
	}}
}

// chartWithCRDs is a chart with crds in its crds/ and one ConfigMap.
func chartWithCRDs(t *testing.T, version string, crds ...*unstructured.Unstructured) *chart.Chart {
	t.Helper()
	ch := &chart.Chart{
		Metadata: &chart.Metadata{APIVersion: chart.APIVersionV2, Name: chartCRDsName, Version: version},
		Templates: []*chart.File{{Name: "templates/config.yaml", Data: []byte(
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: chartcrds\ndata:\n  version: {{ .Chart.Version }}\n")}},
	}
	for _, crd := range crds {
		data, err := yaml.Marshal(crd.Object)
		if err != nil {
			t.Fatal(err)
		}
		ch.Files = append(ch.Files, &chart.File{Name: "crds/" + crd.GetName() + ".yaml", Data: data})
	}
	return ch
}

// crdCluster is envtest without the CRDs and the release of these tests, also
// at the end.
func crdCluster(t *testing.T) client.Client {
	t.Helper()
	cfg := envtestConfig(t)
	c, err := client.New(cfg, client.Options{Scheme: gateScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	ensureNamespace(t, c, takeoverNamespace)
	clean := func() {
		_, _ = action.NewUninstall(helmAs(t, cfg, "k4all-operator-test")).Run(chartCRDsName)
		for _, crd := range []*unstructured.Unstructured{chartCRD("Route"), chartCRD("Extra")} {
			_ = c.Delete(context.Background(), crd)
			for i := 0; !apierrors.IsNotFound(c.Get(context.Background(), client.ObjectKeyFromObject(crd), crd)); i++ {
				if i == 100 {
					t.Fatalf("%s is not gone", crd.GetName())
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
	}
	clean()
	t.Cleanup(clean)
	return c
}

// applyChart applies the component at version from the charts, and returns
// what it says of the CRDs that it leaves alone.
func applyChart(t *testing.T, c client.Client, version string, values string, opts []engine.ReconcileOption, charts ...*chart.Chart) (left string, err error) {
	t.Helper()
	spec := k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeHelm, Namespace: takeoverNamespace, Version: version,
		Repo: serveCharts(t, charts...), Chart: chartCRDsName,
	}
	extra := map[string]interface{}{}
	if values != "" {
		if err := json.Unmarshal([]byte(values), &extra); err != nil {
			t.Fatal(err)
		}
	}
	opts = append(opts, engine.CRDsLeftAlone(func(what string) { left = what }),
		engine.AllowValuesDrop(func(int) bool { return true }))
	_, err = engine.New(c, envtestConfig(t), logr.Discard(), "").ReconcileComponent(context.Background(), chartCRDsName, spec, extra, opts...)
	return left, err
}

// crdFields are the versions of the CRD in the cluster with their fields, as
// chartCRD takes them.
func crdFields(t *testing.T, c client.Client, name string) (versions []string, crd *unstructured.Unstructured) {
	t.Helper()
	crd = chartCRD("Route")
	if err := c.Get(context.Background(), client.ObjectKey{Name: name}, crd); err != nil {
		t.Fatal(err)
	}
	all, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
	for _, v := range all {
		version := v.(map[string]interface{})
		fields, _, _ := unstructured.NestedMap(version, "schema", "openAPIV3Schema", "properties", "spec", "properties")
		words := []string{}
		for field := range fields {
			words = append(words, field)
		}
		slices.Sort(words)
		versions = append(versions, strings.Join(append([]string{version["name"].(string)}, words...), " "))
	}
	return versions, crd
}

func wantFields(t *testing.T, c client.Client, name string, want ...string) *unstructured.Unstructured {
	t.Helper()
	got, crd := crdFields(t, c, name)
	if !slices.Equal(got, want) {
		t.Errorf("%s has %q, want %q", name, got, want)
	}
	return crd
}

// installedByHelm is a cluster that an operator without applyCRDs installed:
// Helm put the CRDs of the chart there, once.
func installedByHelm(t *testing.T, ch *chart.Chart) client.Client {
	t.Helper()
	c := crdCluster(t)
	install := action.NewInstall(helmAs(t, envtestConfig(t), "k4all-operator-test"))
	install.ReleaseName, install.Namespace = chartCRDsName, takeoverNamespace
	if _, err := install.Run(ch, nil); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestChartCRDs_AnUpgradeBringsThemToAClusterThatExists(t *testing.T) {
	old := chartWithCRDs(t, "1.0.0", chartCRD("Route", "v1 host"))
	next := chartWithCRDs(t, "1.1.0", chartCRD("Route", "v1 host timeout"), chartCRD("Extra", "v1 size"))
	// An object of a kind that is new in the chart: the look ahead can only
	// render it when the CRD is there.
	next.Templates = append(next.Templates, &chart.File{Name: "templates/extra.yaml", Data: []byte(
		"apiVersion: chartcrds.test/v1\nkind: Extra\nmetadata:\n  name: probe\nspec:\n  size: big\n")})
	c := installedByHelm(t, old)

	var rendered []string
	look := engine.BeforeApply(func(_ context.Context, _ k4allv1alpha1.ComponentSpec, objects []unstructured.Unstructured) error {
		for _, obj := range objects {
			rendered = append(rendered, obj.GetKind())
		}
		return nil
	})
	left, err := applyChart(t, c, "1.1.0", "", []engine.ReconcileOption{look}, old, next)
	if err != nil || left != "" {
		t.Fatalf("left %q, error %v", left, err)
	}
	route := wantFields(t, c, routesCRD, "v1 host timeout")
	extra := wantFields(t, c, extrasCRD, "v1 size")
	if !slices.Contains(rendered, "Extra") {
		t.Errorf("the look ahead saw %v, want the object of the new kind too", rendered)
	}

	// The same chart again, with other values: no CRD is written.
	if _, err := applyChart(t, c, "1.1.0", `{"a":"b"}`, nil, old, next); err != nil {
		t.Fatal(err)
	}
	for _, crd := range []*unstructured.Unstructured{route, extra} {
		if _, now := crdFields(t, c, crd.GetName()); now.GetResourceVersion() != crd.GetResourceVersion() {
			t.Errorf("%s was written again", crd.GetName())
		}
	}

	// A downgrade leaves those of the newer chart.
	if _, err := applyChart(t, c, "1.0.0", "", nil, old, next); err != nil {
		t.Fatal(err)
	}
	wantFields(t, c, routesCRD, "v1 host timeout")
}

// An operator without applyCRDs ran the newer chart: the CRDs do not say from
// which chart they are, the release does.
func TestChartCRDs_ADowngradeLeavesCRDsWithoutAMark(t *testing.T) {
	c := installedByHelm(t, chartWithCRDs(t, "1.1.0", chartCRD("Route", "v1 host timeout")))
	if _, err := applyChart(t, c, "1.0.0", "", nil, chartWithCRDs(t, "1.0.0", chartCRD("Route", "v1 host"))); err != nil {
		t.Fatal(err)
	}
	wantFields(t, c, routesCRD, "v1 host timeout")
}

// CRDs stay when a component is turned off: turned on again with a newer
// chart, it gets the newer ones.
func TestChartCRDs_AFirstInstallUpdatesThoseThatWereLeft(t *testing.T) {
	c := crdCluster(t)
	if err := c.Create(context.Background(), chartCRD("Route", "v1 host"), client.FieldOwner("helm")); err != nil {
		t.Fatal(err)
	}
	if _, err := applyChart(t, c, "1.1.0", "", nil, chartWithCRDs(t, "1.1.0", chartCRD("Route", "v1 host timeout"))); err != nil {
		t.Fatal(err)
	}
	wantFields(t, c, routesCRD, "v1 host timeout")
}

func TestChartCRDs_WhoOwnsACRD(t *testing.T) {
	for name, tc := range map[string]struct {
		manager     string
		annotations map[string]string
		fields      string
		left        string // "" when the chart's CRD takes its place
	}{
		"the helm command":           {manager: "helm", fields: "v1 host"},
		"kubectl, of upstream":       {manager: "kubectl-client-side-apply", fields: "v1 host"},
		"kubectl, with an own field": {manager: "kubectl-edit", fields: "v1 host mine", left: "changed with kubectl-edit"},
		"GitOps":                     {manager: "argocd-controller", fields: "v1 host", left: "written by argocd-controller"},
		"a component's manifests":    {manager: engine.FieldManager, fields: "v1 host", left: "another component of k4all"},
		"another chart of k4all": {manager: "k4all-operator-chart-crds", fields: "v1 host", left: "component other",
			annotations: map[string]string{"k4all.magesgate.com/crd-of-chart": "other/1.0.0"}},
		"another Helm release": {manager: "helm", fields: "v1 host", left: "Helm release web/mine",
			annotations: map[string]string{"meta.helm.sh/release-name": "mine", "meta.helm.sh/release-namespace": "web"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := crdCluster(t)
			crd := chartCRD("Route", tc.fields)
			crd.SetAnnotations(tc.annotations)
			if err := c.Create(context.Background(), crd, client.FieldOwner(tc.manager)); err != nil {
				t.Fatal(err)
			}
			left, err := applyChart(t, c, "1.1.0", "", nil, chartWithCRDs(t, "1.1.0", chartCRD("Route", "v1 host timeout")))
			if err != nil {
				t.Fatal(err)
			}
			if tc.left == "" {
				wantFields(t, c, routesCRD, "v1 host timeout")
				if left != "" {
					t.Errorf("says %q of a CRD that it takes over", left)
				}
				return
			}
			wantFields(t, c, routesCRD, tc.fields)
			if want := fmt.Sprintf("%s (%s)", routesCRD, tc.left); left != want {
				t.Errorf("says %q, want %q", left, want)
			}
		})
	}
}

// The way of docs/chart-crds.md to give a CRD to the operator, also when it is
// the same as the chart's at first.
func TestChartCRDs_ACRDCanBeGivenToTheOperator(t *testing.T) {
	c := crdCluster(t)
	crd := chartCRD("Route", "v1 host")
	if err := c.Create(context.Background(), crd, client.FieldOwner("argocd-controller")); err != nil {
		t.Fatal(err)
	}
	if err := c.Patch(context.Background(), crd, client.RawPatch(types.JSONPatchType,
		[]byte(`[{"op":"replace","path":"/metadata/managedFields","value":[{}]}]`)), client.FieldOwner("kubectl-patch")); err != nil {
		t.Fatal(err)
	}
	old := chartWithCRDs(t, "1.0.0", chartCRD("Route", "v1 host"))
	next := chartWithCRDs(t, "1.1.0", chartCRD("Route", "v1 host timeout"))
	for _, version := range []string{"1.0.0", "1.1.0"} {
		if left, err := applyChart(t, c, version, "", nil, old, next); err != nil || left != "" {
			t.Fatalf("%s: left %q, error %v", version, left, err)
		}
	}
	wantFields(t, c, routesCRD, "v1 host timeout")
}

func TestChartCRDs_AStoredVersionIsNeverTakenAway(t *testing.T) {
	old := chartWithCRDs(t, "1.0.0", chartCRD("Route", "v1alpha1 host"))
	next := chartWithCRDs(t, "2.0.0", chartCRD("Extra", "v1 size"), chartCRD("Route", "v1 host"))
	c := installedByHelm(t, old)

	_, err := applyChart(t, c, "2.0.0", "", nil, old, next)
	if err == nil || !strings.Contains(err.Error(), routesCRD+" of chart 2.0.0 has no v1alpha1") ||
		!strings.Contains(err.Error(), "status.storedVersions") {
		t.Fatalf("error %v, want one that names the CRD, the version and what to do", err)
	}
	wantFields(t, c, routesCRD, "v1alpha1 host")
	extra := chartCRD("Extra")
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(extra), extra); !apierrors.IsNotFound(err) {
		t.Errorf("%s: %v, want nothing written", extrasCRD, err)
	}
	if rel, err := helmAs(t, envtestConfig(t), "k4all-operator-test").Releases.Last(chartCRDsName); err != nil || rel.Chart.Metadata.Version != "1.0.0" {
		t.Errorf("the release is %+v (%v), want it as it was", rel, err)
	}
}

// Velero's chart: its Job brings the CRDs of the image, newer than those in crds/.
func TestChartCRDs_AChartThatUpdatesThemItselfIsLeftToIt(t *testing.T) {
	old := chartWithCRDs(t, "1.0.0", chartCRD("Route", "v1 host"))
	next := chartWithCRDs(t, "1.1.0", chartCRD("Route", "v1 host timeout"))
	c := installedByHelm(t, old)
	if left, err := applyChart(t, c, "1.1.0", `{"upgradeCRDs":true}`, nil, old, next); err != nil || left != "" {
		t.Fatalf("left %q, error %v", left, err)
	}
	wantFields(t, c, routesCRD, "v1 host")
}

// The release goes on with the CRD as it is, and an Event says whose it is.
func TestReconcile_SaysWhichCRDsOfAChartItLeavesAlone(t *testing.T) {
	c := crdCluster(t)
	if err := c.Create(context.Background(), chartCRD("Route", "v1 host"), client.FieldOwner("argocd-controller")); err != nil {
		t.Fatal(err)
	}
	_, r := releaseOnEnvtest(t, map[string]k4allv1alpha1.ComponentSpec{chartCRDsName: {
		Type: k4allv1alpha1.ComponentTypeHelm, Namespace: takeoverNamespace, Version: "1.1.0", Chart: chartCRDsName,
		Repo: serveCharts(t, chartWithCRDs(t, "1.1.0", chartCRD("Route", "v1 host timeout"))),
	}})
	recorder := events.NewFakeRecorder(20)
	r.Recorder = recorder

	reconcileProbe(t, r)

	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: "k4all"}, rm); err != nil {
		t.Fatal(err)
	}
	if st := rm.Status.Components[chartCRDsName]; st.State != k4allv1alpha1.ComponentStateInstalled {
		t.Errorf("%s (%s), want Installed", st.State, st.Message)
	}
	for {
		select {
		case event := <-recorder.Events:
			if strings.Contains(event, "Warning "+crdsLeftAloneReason) && strings.Contains(event, routesCRD+" (written by argocd-controller)") {
				return
			}
		default:
			t.Fatal("no Event names the CRD and its owner")
		}
	}
}
