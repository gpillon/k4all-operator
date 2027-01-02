package hooks

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
)

const (
	// CloisterBootComponent is the component of cloister-boot-alone.yaml.
	CloisterBootComponent = "cloister-boot"

	// The label of the objects that are the boot server's own.
	cloisterPartLabel = "app.kubernetes.io/component"
	cloisterBootPart  = "boot"
)

// CloisterBootHook installs Cloister's boot server for physical machines,
// with or without hosted clusters. Its manifest, cloister-boot-alone.yaml of
// Cloister's release, is all that the boot server needs in a cluster without
// them: its own objects (cloisterPartLabel), and a controller, a gateway,
// roles and CRDs that cloister-cluster.yaml, the manifest of the component
// cloister, has under the same names with more in them. Cloister's tests hold
// it to that. So:
//
//   - while cloister is on, or off and still installed (a HostedCluster holds
//     it), cloister-boot applies and removes the boot server's own objects;
//   - without cloister it applies and removes all of them.
//
// Neither the hosts, the boot media nor the Secrets of the boot server are in
// a manifest: no way between the two touches them.
type CloisterBootHook struct {
	CloisterHook
}

// NewCloisterBootHook is the hook of the component cloister-boot.
func NewCloisterBootHook(c client.Client, log logr.Logger) *CloisterBootHook {
	return &CloisterBootHook{CloisterHook{client: c, log: log}}
}

// +kubebuilder:rbac:groups=k4all.cloister.magesgate.com,resources=nodeapprovals,verbs=list

// nodeApprovals are the machines that Cloister gives to this cluster itself.
var nodeApprovals = servedKind{kind: "NodeApproval", group: "k4all.cloister.magesgate.com", versions: []string{"v1alpha1"}}

// UninstallBlocked refuses the uninstall while a machine installs itself from
// the boot server: it has fetched its installation, so its disk is erased,
// and without the boot server it never gets to the end.
func (h *CloisterBootHook) UninstallBlocked(ctx context.Context, _ string) (string, error) {
	approvals, err := listServed(ctx, h.client, nodeApprovals)
	if err != nil {
		return "", err
	}
	for i := range approvals {
		fetched, _, _ := unstructured.NestedString(approvals[i].Object, "status", "fetchedAt")
		phase, _, _ := unstructured.NestedString(approvals[i].Object, "status", "phase")
		if fetched == "" || phase == "Installed" || phase == "Failed" {
			continue
		}
		return fmt.Sprintf("a machine installs itself from the boot server (NodeApproval %s/%s), and would be left with an erased disk: "+
			"wait until it is Installed or Failed, or delete the NodeApproval if the machine is off for good",
			approvals[i].GetNamespace(), approvals[i].GetName()), nil
	}
	return "", nil
}

// bootServersOwn tells whether obj is there for the boot server alone.
func bootServersOwn(obj *unstructured.Unstructured) bool {
	return obj.GetLabels()[cloisterPartLabel] == cloisterBootPart
}

// AppliesObject implements ObjectChooser.
func (h *CloisterBootHook) AppliesObject(
	config k4allv1alpha1.ClusterConfigSpec, held HeldFeatures, obj *unstructured.Unstructured,
) bool {
	return bootServersOwn(obj) || !engine.FeatureEnabled(engine.FeatureCloister, config) && !held.Holds(engine.FeatureCloister)
}

// HeldFeaturesUsed implements OverrideMerger: once a held cloister is gone,
// cloister-boot is applied again, whole.
func (h *CloisterBootHook) HeldFeaturesUsed(held HeldFeatures) HeldFeatures {
	if held.Holds(engine.FeatureCloister) {
		return HeldFeatures{engine.FeatureCloister}
	}
	return nil
}

// MergeOverride implements OverrideMerger, as for a hook that is none.
func (h *CloisterBootHook) MergeOverride(_ k4allv1alpha1.ComponentSpec, _ k4allv1alpha1.ClusterConfigSpec, _ HeldFeatures,
	values map[string]interface{}, override k4allv1alpha1.ComponentOverride) (map[string]interface{}, error) {
	return engine.ApplyOverride(values, override)
}

// PostInstall turns bare metal on in Cloister's settings: without it Cloister
// publishes no address of the boot server beside hosted clusters, and no node
// pool takes a machine. The settings may not be there yet; the rest of them
// is the admin's.
func (h *CloisterBootHook) PostInstall(ctx context.Context, _ k4allv1alpha1.ComponentSpec, _ k4allv1alpha1.ClusterConfigSpec) error {
	settings := cloisterSettings()
	if err := unstructured.SetNestedField(settings.Object, true, "spec", "metal", "enabled"); err != nil {
		return err
	}
	if err := h.client.Apply(ctx, client.ApplyConfigurationFromUnstructured(settings),
		client.FieldOwner("k4all-operator"), client.ForceOwnership); err != nil {
		return fmt.Errorf("turn bare metal on in Cloister's settings: %w", err)
	}
	return nil
}

// cloisterSettings is the one CloisterConfig of cloister.magesgate.com.
func cloisterSettings() *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: cloisterGroup, Version: "v1alpha1", Kind: "CloisterConfig"})
	u.SetName("cloister")
	return u
}

// Remove is CloisterHook's, without what cloister still needs: while it is on
// or installed, only the boot server's own objects go, and bare metal goes
// off in Cloister's settings. The certificate that the boot media trust is in
// a Secret the boot server made: it stays, unless the namespace goes.
func (h *CloisterBootHook) Remove(ctx context.Context, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) error {
	beside := engine.FeatureEnabled(engine.FeatureCloister, config)
	if !beside {
		_, cloister, err := componentOfRelease(ctx, h.client, CloisterComponent)
		if err != nil {
			return err
		}
		beside = cloister.State == k4allv1alpha1.ComponentStateInstalled || cloister.InstalledVersion != ""
	}
	if !beside {
		return h.CloisterHook.Remove(ctx, spec, config)
	}
	own := h.keeping(func(obj *unstructured.Unstructured) bool { return !bootServersOwn(obj) })
	if err := own.Remove(ctx, spec, config); err != nil {
		return err
	}
	off := client.RawPatch(types.MergePatchType, []byte(`{"spec":{"metal":{"enabled":false}}}`))
	if err := h.client.Patch(ctx, cloisterSettings(), off); err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return fmt.Errorf("turn bare metal off in Cloister's settings: %w", err)
	}
	return nil
}

// hostedClustersHook is CloisterHook for the component cloister: when hosted
// clusters go and the boot server stays, the removal leaves what the boot
// server needs. cloister-boot is applied next, and makes of those objects its
// own.
type hostedClustersHook struct {
	*CloisterHook
}

// Remove implements Remover. The manifest of cloister-boot that cannot be
// read is an error: nothing is removed then.
func (h hostedClustersHook) Remove(ctx context.Context, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) error {
	if !engine.FeatureEnabled(engine.FeatureCloisterBootServer, config) {
		return h.CloisterHook.Remove(ctx, spec, config)
	}
	boot, _, err := componentOfRelease(ctx, h.client, CloisterBootComponent)
	if err != nil {
		return err
	}
	if boot == nil || boot.Management == k4allv1alpha1.ComponentManagementRemoved {
		return h.CloisterHook.Remove(ctx, spec, config)
	}
	objects, err := engine.ManifestObjects(ctx, DownloadSource(h.client), *boot)
	if err != nil {
		return fmt.Errorf("read what the boot server needs: %w", err)
	}
	needed := make(map[string]bool, len(objects))
	for i := range objects {
		needed[manifestKey(&objects[i])] = true
	}
	return h.keeping(func(obj *unstructured.Unstructured) bool { return needed[manifestKey(obj)] }).Remove(ctx, spec, config)
}

// keeping is the hook for one removal that leaves the objects keeps accepts.
func (h *CloisterHook) keeping(keeps func(obj *unstructured.Unstructured) bool) *CloisterHook {
	one := *h
	one.keeps = keeps
	return &one
}

// manifestKey is what tells two objects of Cloister's manifests apart.
func manifestKey(obj *unstructured.Unstructured) string {
	return obj.GroupVersionKind().GroupKind().String() + " " + obj.GetNamespace() + "/" + obj.GetName()
}

// componentOfRelease is a component of the cluster's release and its status,
// nil when the release has none of that name.
func componentOfRelease(
	ctx context.Context, c client.Client, name string,
) (*k4allv1alpha1.ComponentSpec, k4allv1alpha1.ComponentStatus, error) {
	releases := &k4allv1alpha1.ReleaseManifestList{}
	if err := c.List(ctx, releases); err != nil {
		return nil, k4allv1alpha1.ComponentStatus{}, fmt.Errorf("read the ReleaseManifest: %w", err)
	}
	for i := range releases.Items {
		if spec, ok := releases.Items[i].Spec.Components[name]; ok {
			return &spec, releases.Items[i].Status.Components[name], nil
		}
	}
	return nil, k4allv1alpha1.ComponentStatus{}, nil
}
