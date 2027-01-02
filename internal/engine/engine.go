package engine

import (
	"context"
	"encoding/json"
	goerrors "errors"
	"fmt"
	"runtime"
	"strings"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/egress"
	"helm.sh/helm/v3/pkg/strvals"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Engine orchestrates component installation using type-specific sub-engines.
type Engine struct {
	client     client.Client
	restConfig *rest.Config
	log        logr.Logger

	helm      *HelmInstaller
	manifest  *ManifestApplier
	binary    *BinaryInstaller
	staticPod *StaticPodManager
	patcher   *PatchApplier
	resolver  *VersionResolver
}

// Option tunes an Engine.
type Option func(*Engine)

// Through sends the engine's downloads through the proxies of source: those
// of its own process, and those of the Jobs that it makes.
func Through(source *egress.Source) Option {
	return func(e *Engine) {
		e.manifest.through(source)
		e.resolver.through(source)
		e.helm.egress, e.binary.egress = source, source
	}
}

// New returns an Engine. Without the option Through its own downloads take
// the proxies of the environment.
func New(c client.Client, restConfig *rest.Config, log logr.Logger, toolsImage string, opts ...Option) *Engine {
	e := &Engine{
		client:     c,
		restConfig: restConfig,
		log:        log,
		helm:       NewHelmInstaller(restConfig, log.WithName("helm")),
		manifest:   NewManifestApplier(c, log.WithName("manifest")),
		binary:     NewBinaryInstaller(c, log.WithName("binary"), toolsImage),
		staticPod:  NewStaticPodManager(c, log.WithName("static-pod"), toolsImage),
		patcher:    NewPatchApplier(c, log.WithName("patch")),
		resolver:   NewVersionResolver(log.WithName("resolver")),
	}
	for _, opt := range opts {
		opt(e)
	}
	e.helm.client = c
	return e
}

// ReconcileOption tunes a single ReconcileComponent call.
type ReconcileOption func(*reconcileOptions)

type reconcileOptions struct {
	waitUntilReady  bool
	mutator         ObjectMutator
	allowValuesDrop func(revision int) bool
	chosen          func(*unstructured.Unstructured) bool
	beforeApply     LookAhead
	crdsLeftAlone   func(what string)
}

// OnlyObjects makes a manifest component's apply leave out the objects that
// chosen refuses: another component has them (cloister-boot beside
// cloister). They are neither applied nor waited for. nil refuses none.
func OnlyObjects(chosen func(*unstructured.Unstructured) bool) ReconcileOption {
	return func(o *reconcileOptions) { o.chosen = chosen }
}

// WaitUntilReady makes Helm components return only once their resources are
// ready, so the next upgradePath step starts from a healthy release.
func WaitUntilReady() ReconcileOption {
	return func(o *reconcileOptions) { o.waitUntilReady = true }
}

// MutateObjects makes a manifest component's apply pass its objects through
// m before applying them (ObjectMutator). nil changes nothing.
func MutateObjects(m ObjectMutator) ReconcileOption {
	return func(o *reconcileOptions) { o.mutator = m }
}

// ReconcileComponent installs or upgrades a single component.
// It resolves version templates, dispatches to the appropriate installer,
// and applies the patches the installer has not applied: all of them after
// a Helm install, those whose target is in no manifest after a manifest
// apply.
//
// An apply without an error is not yet an installed component. When the
// apply wrote workloads (workloadsOf), the status it returns is Installing
// and names them in Rollout: the caller sets it Installed once RolloutStatus
// says they are rolled out. With no workload it is Installed at once.
func (e *Engine) ReconcileComponent(
	ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, extraValues map[string]interface{},
	opts ...ReconcileOption,
) (*k4allv1alpha1.ComponentStatus, error) {
	var o reconcileOptions
	for _, opt := range opts {
		opt(&o)
	}
	log := e.log.WithValues("component", name, "type", spec.Type)
	st := &k4allv1alpha1.ComponentStatus{
		State:              k4allv1alpha1.ComponentStateInstalling,
		LastTransitionTime: metav1.Now(),
	}

	resolvedVersion, err := e.resolver.Resolve(ctx, spec)
	if err != nil {
		st.State = k4allv1alpha1.ComponentStateFailed
		st.Message = fmt.Sprintf("version resolution failed: %v", err)
		return st, err
	}
	spec = e.templateSpec(spec, resolvedVersion)
	log.Info("resolved component", "version", resolvedVersion)

	values, err := e.mergeValues(ctx, spec, extraValues)
	if err != nil {
		st.State = k4allv1alpha1.ComponentStateFailed
		st.Message = fmt.Sprintf("values merge failed: %v", err)
		return st, err
	}

	// The patches applied after the install: for a manifest component, those
	// whose target is in none of its manifests (the others are folded into
	// its objects before their apply, patch_fold.go).
	patches := spec.Patches
	var workloads []k4allv1alpha1.WorkloadReference
	switch spec.Type {
	case k4allv1alpha1.ComponentTypeHelm, k4allv1alpha1.ComponentTypeHelmOCI:
		workloads, err = e.helm.Reconcile(ctx, name, spec, values, o.waitUntilReady, o.allowValuesDrop, o.beforeApply, o.crdsLeftAlone)
	case k4allv1alpha1.ComponentTypeManifest:
		patches, workloads, err = e.manifest.applyObjects(ctx, name, spec, o.mutator, o.chosen, o.beforeApply)
	case k4allv1alpha1.ComponentTypeBinary:
		err = e.binary.Install(ctx, name, spec)
	case k4allv1alpha1.ComponentTypeStaticPod:
		if err = e.staticPod.Reconcile(ctx, name, spec); goerrors.Is(err, errForeignManifest) {
			return st, staticPodResult(st, name, err)
		}
	default:
		err = fmt.Errorf("unsupported component type: %s", spec.Type)
	}

	if err != nil {
		st.State = k4allv1alpha1.ComponentStateFailed
		st.Message = err.Error()
		return st, err
	}

	if len(patches) > 0 {
		if patchErr := e.patcher.ApplyAll(ctx, patches); patchErr != nil {
			st.State = k4allv1alpha1.ComponentStateFailed
			st.Message = fmt.Sprintf("patch failed: %v", patchErr)
			return st, patchErr
		}
	}

	st.InstalledVersion = resolvedVersion
	if len(workloads) > 0 {
		st.Message = AppliedMessage
		// From the end of the apply: a Helm step that waits may take minutes.
		st.Rollout = &k4allv1alpha1.ComponentRollout{Since: metav1.Now(), Workloads: workloads}
		return st, nil
	}
	st.State = k4allv1alpha1.ComponentStateInstalled
	st.Message = InstalledMessage
	return st, nil
}

// ForgetDownloads makes the next try of every component read its manifests
// anew, also those that its last, failed try could read (keptSources): what a
// force-resync asks for.
func (e *Engine) ForgetDownloads() {
	e.manifest.kept.forgetAll()
}

// InstalledMessage is the message of a component that is installed: applied
// without errors, and its workloads rolled out.
const InstalledMessage = "installed successfully"

// AppliedMessage is the message of a component applied without errors
// whose workloads nobody has looked at yet.
const AppliedMessage = "applied, its workloads are not checked yet"

// UninstallComponent removes a previously installed component.
// It resolves version templates before dispatching so that manifest URLs
// containing {{ version }} are expanded correctly.
func (e *Engine) UninstallComponent(ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, installedVersion string) error {
	spec = e.specInstalled(ctx, name, spec, installedVersion)
	switch spec.Type {
	case k4allv1alpha1.ComponentTypeHelm, k4allv1alpha1.ComponentTypeHelmOCI:
		return e.helm.Uninstall(ctx, name, spec.Namespace)
	case k4allv1alpha1.ComponentTypeManifest:
		return e.manifest.Delete(ctx, name, spec, installedVersion == "")
	case k4allv1alpha1.ComponentTypeBinary:
		return nil // binaries left on disk; cleaned up on OS upgrade
	case k4allv1alpha1.ComponentTypeStaticPod:
		return e.staticPod.Remove(ctx, name, spec)
	default:
		return fmt.Errorf("unsupported component type for uninstall: %s", spec.Type)
	}
}

// CanUninstall tells why UninstallComponent could not know what to delete:
// the manifests of a manifest component cannot be read. nil when it could.
func (e *Engine) CanUninstall(ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, installedVersion string) error {
	if spec.Type != k4allv1alpha1.ComponentTypeManifest {
		return nil
	}
	_, err := e.manifest.objectsOf(ctx, e.specInstalled(ctx, name, spec, installedVersion), nil)
	return err
}

// specInstalled is spec, templated for the version that is installed, or for
// the one it asks for when none is known.
func (e *Engine) specInstalled(
	ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, installedVersion string,
) k4allv1alpha1.ComponentSpec {
	version := installedVersion
	if version == "" {
		resolved, err := e.resolver.Resolve(ctx, spec)
		if err != nil {
			e.log.V(1).Info("version resolution failed during uninstall, using spec.Version as-is", "component", name, "error", err)
			version = spec.Version
		} else {
			version = resolved
		}
	}
	return e.templateSpec(spec, version)
}

// ErrNoVersionYet is what a VersionReporter wraps when the component's
// operator has its CR but has not reported a version on it yet (it is still
// starting, or scaled to 0).
var ErrNoVersionYet = goerrors.New("reports no version yet")

// VersionReporter tells which version of a component runs in the cluster.
type VersionReporter interface {
	// RunningVersion returns the version the component runs, "" when it is
	// not installed, and whether it has finished rolling that version out.
	RunningVersion(ctx context.Context) (version string, ready bool, err error)
}

// TargetReporter is a VersionReporter that also tells which version the
// component rolls out, "" when nothing says so: until that runs everywhere,
// RunningVersion is still the one before it.
type TargetReporter interface {
	TargetVersion(ctx context.Context) (string, error)
}

// VersionPinner is a VersionReporter whose component a person can pin to a
// version in the cluster: an apply then changes the component's operator, and
// not the version that the component runs.
type VersionPinner interface {
	VersionPinned(ctx context.Context) bool
}

// helmReleaseReporter reports the chart version of a Helm component's release.
type helmReleaseReporter struct {
	helm            *HelmInstaller
	name, namespace string
}

func (r helmReleaseReporter) RunningVersion(ctx context.Context) (string, bool, error) {
	return r.helm.RunningVersion(ctx, r.name, r.namespace)
}

// HelmReleaseReporter returns what reports the version a Helm component
// runs, from its Helm release; nil for the other component types.
func (e *Engine) HelmReleaseReporter(name string, spec k4allv1alpha1.ComponentSpec) VersionReporter {
	switch spec.Type {
	case k4allv1alpha1.ComponentTypeHelm, k4allv1alpha1.ComponentTypeHelmOCI:
		return helmReleaseReporter{helm: e.helm, name: name, namespace: spec.Namespace}
	}
	return nil
}

// IsInstalled checks whether a component is already installed at the given version.
func (e *Engine) IsInstalled(ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, currentStatus *k4allv1alpha1.ComponentStatus) bool {
	if currentStatus == nil {
		return false
	}
	if currentStatus.State != k4allv1alpha1.ComponentStateInstalled {
		return false
	}
	resolvedVersion, err := e.resolver.Resolve(ctx, spec)
	if err != nil {
		return false
	}
	return currentStatus.InstalledVersion == resolvedVersion
}

func (e *Engine) templateSpec(spec k4allv1alpha1.ComponentSpec, version string) k4allv1alpha1.ComponentSpec {
	templates := []string{"{{ version }}", version}
	// The Job that installs a binary fills in the architecture of its own
	// node (forNodeArch): it can be another one than the operator's.
	if spec.Type != k4allv1alpha1.ComponentTypeBinary {
		templates = append(templates, archTemplate, goArchToK8s(runtime.GOARCH))
	}
	replacer := strings.NewReplacer(templates...)

	spec.Version = version
	spec.Source = replacer.Replace(spec.Source)
	spec.Image = replacer.Replace(spec.Image)
	for i, s := range spec.Sources {
		spec.Sources[i] = replacer.Replace(s)
	}
	return spec
}

func (e *Engine) mergeValues(ctx context.Context, spec k4allv1alpha1.ComponentSpec, extra map[string]interface{}) (map[string]interface{}, error) {
	merged := make(map[string]interface{})

	if spec.Values != nil && spec.Values.Raw != nil {
		if err := json.Unmarshal(spec.Values.Raw, &merged); err != nil {
			return nil, fmt.Errorf("unmarshal inline values: %w", err)
		}
	}

	for _, ref := range spec.ValuesFrom {
		refValues, err := e.loadValuesFrom(ctx, ref, spec.Namespace)
		if err != nil {
			return nil, fmt.Errorf("load values from %s/%s: %w", ref.Kind, ref.Name, err)
		}
		merged = mergeMaps(merged, refValues)
	}

	for _, arg := range spec.HelmArgs {
		if err := applySetArg(merged, arg); err != nil {
			e.log.V(1).Info("skipping unparseable helmArg", "arg", arg, "err", err)
		}
	}

	if extra != nil {
		merged = mergeMaps(merged, extra)
	}
	return merged, nil
}

func (e *Engine) loadValuesFrom(ctx context.Context, ref k4allv1alpha1.ValuesReference, defaultNs string) (map[string]interface{}, error) {
	ns := ref.Namespace
	if ns == "" {
		ns = defaultNs
	}
	key := ref.ValuesKey
	if key == "" {
		key = "values.yaml"
	}

	switch ref.Kind {
	case "ConfigMap":
		obj := &unstructured.Unstructured{}
		obj.SetAPIVersion("v1")
		obj.SetKind("ConfigMap")
		if err := e.client.Get(ctx, client.ObjectKey{Namespace: ns, Name: ref.Name}, obj); err != nil {
			return nil, err
		}
		data, ok := obj.Object["data"].(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("ConfigMap %s/%s has no data", ns, ref.Name)
		}
		raw, ok := data[key].(string)
		if !ok {
			return nil, fmt.Errorf("ConfigMap %s/%s missing key %s", ns, ref.Name, key)
		}
		values := make(map[string]interface{})
		if err := json.Unmarshal([]byte(raw), &values); err != nil {
			return values, nil // try as-is if not JSON (could be YAML handled elsewhere)
		}
		return values, nil
	case "Secret":
		return nil, fmt.Errorf("secret values loading not yet implemented")
	}
	return nil, fmt.Errorf("unsupported ValuesFrom kind: %s", ref.Kind)
}

func goArchToK8s(goarch string) string {
	switch goarch {
	case "amd64":
		return "amd64"
	case "arm64":
		return "arm64"
	default:
		return goarch
	}
}

// ApplyOverride layers a ClusterConfig componentOverride on top of values:
// its values are deep-merged, then its helmArgs are applied like `helm --set`.
func ApplyOverride(values map[string]interface{}, override k4allv1alpha1.ComponentOverride) (map[string]interface{}, error) {
	if values == nil {
		values = make(map[string]interface{})
	}
	if override.Values != nil && len(override.Values.Raw) > 0 {
		overlay := make(map[string]interface{})
		if err := json.Unmarshal(override.Values.Raw, &overlay); err != nil {
			return nil, fmt.Errorf("unmarshal componentOverrides values: %w", err)
		}
		values = mergeMaps(values, overlay)
	}
	for _, arg := range override.HelmArgs {
		if err := applySetArg(values, arg); err != nil {
			return nil, fmt.Errorf("componentOverrides helmArg %q: %w", arg, err)
		}
	}
	return values, nil
}

func mergeMaps(base, overlay map[string]interface{}) map[string]interface{} {
	result := make(map[string]interface{}, len(base))
	for k, v := range base {
		result[k] = v
	}
	for k, v := range overlay {
		if baseMap, ok := result[k].(map[string]interface{}); ok {
			if overlayMap, ok := v.(map[string]interface{}); ok {
				result[k] = mergeMaps(baseMap, overlayMap)
				continue
			}
		}
		result[k] = v
	}
	return result
}

// applySetArg applies one "--set key=value" argument with Helm's own parser,
// so types (bools, numbers), lists and escaped commas match `helm --set`.
func applySetArg(values map[string]interface{}, arg string) error {
	arg = strings.TrimPrefix(arg, "--set ")
	arg = strings.TrimPrefix(arg, "--set=")
	return strvals.ParseInto(arg, values)
}

// SetReadyCondition sets or updates the Ready condition on a ReleaseManifest.
func SetReadyCondition(rm *k4allv1alpha1.ReleaseManifest, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&rm.Status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             status,
		ObservedGeneration: rm.Generation,
		Reason:             reason,
		Message:            message,
	})
}
