package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/crdcompat"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The CRDs in the crds/ directory of a chart (gpillon/k4all-operator#189).
// Helm creates them at the first install of a release and never looks at them
// again: an upgrade runs the new chart with the CRDs of the first day. So the
// operator applies them itself, before each install and upgrade of the chart:
//
//   - each CRD says in an annotation (crdOfChart) which component wrote it, and
//     from which version of its chart. The same version is not written again,
//     and an older one never: a downgrade leaves the CRDs of the newer chart;
//   - none is deleted, and none loses a version that objects may be stored in:
//     the component fails instead, before anything is written;
//   - a CRD whose versions somebody else wrote is left alone (foreignCRD). So a
//     component that has a CRD in its manifests, which it applies by force
//     (ManifestApplier), wins over a chart that only brings a copy.
//
// CRDs among the templates of a chart are Helm's, and those that a component's
// own operator registers are that operator's: neither is in crds/. A chart that
// updates its CRDs with a Job of its own does it alone (updatesItsCRDs).

const (
	// crdOfChart is the annotation of a CRD that comes from a chart's crds/:
	// the component and the chart's version, "traefik/43.3.1".
	crdOfChart = "k4all.magesgate.com/crd-of-chart"
	// chartCRDFieldManager writes those CRDs. It is not FieldManager, which
	// writes the CRDs that a component has in its manifests.
	chartCRDFieldManager = "k4all-operator-chart-crds"
	// nobody is how the API server calls the owner of an object without field
	// managers, at its first server-side apply: an admin took them away to give
	// the CRD to the operator.
	nobody = "before-first-apply"
	// crdsEstablishedWait is how long the API server may take to serve them.
	crdsEstablishedWait = time.Minute
)

// CRDsLeftAlone calls f before the apply of a Helm component whose chart has
// CRDs that somebody else owns in the cluster, with which ones and whose.
func CRDsLeftAlone(f func(what string)) ReconcileOption {
	return func(o *reconcileOptions) { o.crdsLeftAlone = f }
}

// applyCRDs brings the CRDs of the chart's crds/ into the cluster, and returns
// once they are served. running is the chart version of the release that is
// installed, "" for none. left names the CRDs that somebody else owns.
func (h *HelmInstaller) applyCRDs(
	ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, chartPath string, values map[string]interface{}, running string,
) (left string, err error) {
	crds, version, err := crdsOf(chartPath, values)
	if err != nil || len(crds) == 0 {
		return "", err
	}
	mark := name + "/" + version
	var foreign []string
	var apply, wait []*unstructured.Unstructured
	for _, crd := range crds {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(crd.GroupVersionKind())
		if err := h.client.Get(ctx, client.ObjectKeyFromObject(crd), live); errors.IsNotFound(err) {
			live = nil
		} else if err != nil {
			return "", fmt.Errorf("read the CRD %s: %w", crd.GetName(), err)
		}
		if live != nil {
			if live.GetDeletionTimestamp() != nil {
				return "", fmt.Errorf("the CRD %s is being deleted: the chart is applied when it is gone", crd.GetName())
			}
			owner, err := h.foreignCRD(live, crd, name, spec.Namespace)
			if err != nil {
				return "", err
			}
			if owner != "" {
				foreign = append(foreign, crd.GetName()+" ("+owner+")")
				continue
			}
			has := running
			if _, of, marked := strings.Cut(live.GetAnnotations()[crdOfChart], "/"); marked {
				has = of
			}
			if live.GetAnnotations()[crdOfChart] == mark || newerVersion(has, version) {
				wait = append(wait, live)
				continue
			}
			if err := keepsStoredVersions(live, crd, version); err != nil {
				return "", err
			}
		}
		annotations := crd.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[crdOfChart] = mark
		crd.SetAnnotations(annotations)
		apply = append(apply, crd)
	}
	for _, crd := range apply {
		if err := h.client.Apply(ctx, client.ApplyConfigurationFromUnstructured(crd),
			client.FieldOwner(chartCRDFieldManager), client.ForceOwnership); err != nil {
			return "", fmt.Errorf("apply the CRD %s of chart %s: %w", crd.GetName(), version, err)
		}
	}
	if len(apply) > 0 {
		h.log.Info("CRDs of the chart applied", "name", name, "version", version, "crds", len(apply))
	}
	return someNames(foreign), h.waitEstablished(ctx, append(wait, apply...))
}

// crdsOf are the CRDs in the crds/ of the chart and of the subcharts that
// values turn on, and the chart's version: none when the chart updates them
// itself. It loads the chart anew, as Helm changes the one it renders.
func crdsOf(chartPath string, values map[string]interface{}) ([]*unstructured.Unstructured, string, error) {
	ch, err := loader.Load(chartPath)
	if err != nil {
		return nil, "", err
	}
	version := ch.Metadata.Version
	if len(ch.CRDObjects()) == 0 || updatesItsCRDs(ch, values) {
		return nil, version, nil
	}
	if err := chartutil.ProcessDependenciesWithMerge(ch, NormalizeHelmValues(values)); err != nil {
		return nil, "", fmt.Errorf("the subcharts of chart %s: %w", ch.Name(), err)
	}
	var crds []*unstructured.Unstructured
	for _, file := range ch.CRDObjects() {
		objects, err := decodeMultiDoc(file.File.Data)
		if err != nil {
			return nil, "", fmt.Errorf("%s of chart %s: %w", file.Filename, ch.Name(), err)
		}
		for i := range objects {
			if objects[i].GetKind() != "CustomResourceDefinition" {
				continue // Helm's, at the first install
			}
			delete(objects[i].Object, "status")
			crds = append(crds, &objects[i])
		}
	}
	return crds, version, nil
}

// updatesItsCRDs tells whether the chart has a Job of its own that brings the
// CRDs before each upgrade: Velero's, on with the value upgradeCRDs. They are
// those of the image that the values name, and crds/ may hold older ones.
func updatesItsCRDs(ch *chart.Chart, values map[string]interface{}) bool {
	all, err := chartutil.CoalesceValues(ch, NormalizeHelmValues(values))
	return err == nil && all["upgradeCRDs"] == true
}

// foreignCRD names who owns live, when that is neither this component's chart
// nor Helm nor a person whose CRD the chart's one only adds to; "" otherwise.
// Who wrote spec.versions, where the schemas are, owns a CRD.
func (h *HelmInstaller) foreignCRD(live, next *unstructured.Unstructured, name, namespace string) (string, error) {
	annotations := live.GetAnnotations()
	if component, _, marked := strings.Cut(annotations[crdOfChart], "/"); marked && component != name {
		return "component " + component, nil
	}
	if release := annotations["meta.helm.sh/release-name"]; release != "" {
		if in := annotations["meta.helm.sh/release-namespace"]; release != name || in != namespace {
			return "Helm release " + in + "/" + release, nil
		}
	}
	for _, manager := range versionsWrittenBy(live) {
		switch {
		case slices.Contains([]string{chartCRDFieldManager, "helm", h.fieldManager, filepath.Base(os.Args[0]), nobody}, manager):
			// The operator's, or Helm's at the first install: the helm command
			// writes as "helm", and Helm in the operator as its binary.
		case strings.HasPrefix(manager, "kubectl"):
			// By hand: a newer CRD of upstream's is as good as Helm's. One with
			// a field that the chart has not is an own one.
			adds, err := onlyAdds(live, next)
			if err != nil {
				return "", err
			}
			if !adds {
				return "changed with " + manager, nil
			}
		case manager == FieldManager:
			return "another component of k4all", nil
		default:
			return "written by " + manager, nil
		}
	}
	return "", nil
}

// versionsWrittenBy are the field managers of the CRD's spec.versions.
func versionsWrittenBy(crd *unstructured.Unstructured) []string {
	var managers []string
	for _, entry := range crd.GetManagedFields() {
		var fields struct {
			Spec map[string]json.RawMessage `json:"f:spec"`
		}
		if entry.FieldsV1 == nil || json.Unmarshal(entry.FieldsV1.GetRawBytes(), &fields) != nil {
			continue
		}
		if _, writes := fields.Spec["f:versions"]; writes {
			managers = append(managers, entry.Manager)
		}
	}
	return managers
}

// onlyAdds tells whether next has all that live has.
func onlyAdds(live, next *unstructured.Unstructured) (bool, error) {
	var crds [2]apiextensionsv1.CustomResourceDefinition
	for i, obj := range []*unstructured.Unstructured{live, next} {
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &crds[i]); err != nil {
			return false, fmt.Errorf("the CRD %s: %w", obj.GetName(), err)
		}
		apiextensionsv1.SetDefaults_CustomResourceDefinition(&crds[i])
		apiextensionsv1.SetDefaults_CustomResourceDefinitionSpec(&crds[i].Spec)
	}
	return len(crdcompat.Compare(crds[:1], crds[1:])) == 0, nil
}

// newerVersion tells whether chart version a is newer than b. Of a version that
// cannot be read nothing is known.
func newerVersion(a, b string) bool {
	va, errA := semver.NewVersion(a)
	vb, errB := semver.NewVersion(b)
	return errA == nil && errB == nil && va.GreaterThan(vb)
}

// keepsStoredVersions refuses a CRD without a version that objects may still be
// stored in. The API server refuses it too, in words that do not help.
func keepsStoredVersions(live, next *unstructured.Unstructured, chartVersion string) error {
	stored, _, _ := unstructured.NestedStringSlice(live.Object, "status", "storedVersions")
	versions, _, _ := unstructured.NestedSlice(next.Object, "spec", "versions")
	storage := ""
	for _, v := range versions {
		version, _ := v.(map[string]interface{})
		served, _ := version["name"].(string)
		stored = slices.DeleteFunc(stored, func(s string) bool { return s == served })
		if version["storage"] == true {
			storage = served
		}
	}
	if len(stored) == 0 {
		return nil
	}
	gone := strings.Join(stored, ", ")
	return fmt.Errorf("the CRD %[1]s of chart %[2]s has no %[3]s, and objects may still be stored in it: nothing is applied. "+
		"Write every object of %[1]s once more in a version that both have (the chart stores %[4]s), "+
		"then take %[3]s out of status.storedVersions of the CRD", next.GetName(), chartVersion, gone, cmp.Or(storage, "another one"))
}

// waitEstablished returns once the API server serves the CRDs.
func (h *HelmInstaller) waitEstablished(ctx context.Context, crds []*unstructured.Unstructured) error {
	until := time.Now().Add(h.crdsWait)
	for {
		var not []string
		crds = slices.DeleteFunc(crds, func(crd *unstructured.Unstructured) bool {
			established, why := crdEstablished(crd)
			if !established {
				not = append(not, crd.GetName()+why)
			}
			return established
		})
		if len(crds) == 0 {
			return nil
		}
		if !time.Now().Before(until) {
			return fmt.Errorf("the API server does not serve the CRDs of the chart after %s: %s", h.crdsWait, strings.Join(not, ", "))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(time.Second, h.crdsWait)):
		}
		for _, crd := range crds {
			if err := h.client.Get(ctx, client.ObjectKeyFromObject(crd), crd); err != nil {
				return fmt.Errorf("read the CRD %s: %w", crd.GetName(), err)
			}
		}
	}
}

// crdEstablished tells whether crd is served, and why not when it says so.
func crdEstablished(crd *unstructured.Unstructured) (established bool, why string) {
	conditions, _, _ := unstructured.NestedSlice(crd.Object, "status", "conditions")
	for _, c := range conditions {
		condition, _ := c.(map[string]interface{})
		switch {
		case condition["type"] == "Established" && condition["status"] == "True":
			established = true
		case condition["type"] == "NamesAccepted" && condition["status"] == "False":
			why = fmt.Sprintf(" (%v)", condition["message"])
		}
	}
	return established, why
}
