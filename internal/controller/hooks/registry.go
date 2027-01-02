package hooks

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/gpillon/k4all-operator/internal/engine"
)

// Hook is called around component installation and removal.
// PreInstall can modify Helm values or prepare the cluster.
// PostInstall runs after the component has been installed/upgraded.
// Cleanup runs when a component is being uninstalled (CNI switch, feature disabled, management=Removed).
type Hook interface {
	PreInstall(ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec, values map[string]interface{}) (map[string]interface{}, error)
	PostInstall(ctx context.Context, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) error
	Cleanup(ctx context.Context, name string, config k4allv1alpha1.ClusterConfigSpec) error
}

// BaseHook provides no-op defaults so hooks only override what they need.
// A hook may also implement engine.VersionReporter (KubeVirt, CDI): the
// reconciler then follows the component's upgrade path from the version it
// reports, and waits on it between steps.
type BaseHook struct{}

func (BaseHook) PreInstall(_ context.Context, _ string, _ k4allv1alpha1.ComponentSpec, _ k4allv1alpha1.ClusterConfigSpec, values map[string]interface{}) (map[string]interface{}, error) {
	return values, nil
}

func (BaseHook) PostInstall(_ context.Context, _ k4allv1alpha1.ComponentSpec, _ k4allv1alpha1.ClusterConfigSpec) error {
	return nil
}

func (BaseHook) Cleanup(_ context.Context, _ string, _ k4allv1alpha1.ClusterConfigSpec) error {
	return nil
}

// Syncer is implemented by a hook that keeps its component in line with the
// cluster between installs (KubeVirt: emulation "auto" follows the nodes).
// The reconciler calls Sync after PostInstall and on every reconcile while
// the component is installed and up to date. A positive duration asks for the
// next reconcile within that time, also with an error. Sync redoes all the
// hook's post-install work: its error goes into the component's message like
// a PostInstall one, and a success clears such a message.
type Syncer interface {
	Sync(ctx context.Context, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) (time.Duration, error)
}

// ValuesRevisioner is implemented by a hook whose PreInstall values, or the
// objects the apply writes (KubeVirt, CDI), change between operator versions
// for the same ClusterConfig. The reconciler adds the revision to the
// component's appliedHash, so a cluster re-applies the component once after
// the operator upgrade instead of keeping what the previous operator applied.
type ValuesRevisioner interface {
	ValuesRevision() string
}

// ClusterInputs is implemented by a hook whose PreInstall values follow the
// cluster, not only the ClusterConfig (ceph-csi-drivers: the cephcsi build
// the nodes' CPUs run). The reconciler calls ClusterInputs at every
// reconcile of the active component and adds what it returns to the
// component's appliedHash: the component is applied again when it changes.
// Empty adds nothing. It reads, and changes nothing in the cluster.
type ClusterInputs interface {
	ClusterInputs(ctx context.Context, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) (string, error)
}

// Noter is implemented by a hook whose installed component has something to
// say that is neither a fault nor a wait (CDI: who can read the password of
// its proxy). The reconciler asks at every reconcile, and puts it after the
// message of an installed component; "" when there is nothing.
type Noter interface {
	Note(ctx context.Context) string
}

// RolloutSkipper is implemented by a hook whose component has workloads
// that do not roll out on every cluster k4all supports (TopoLVM: the
// DaemonSets of its node plugin get ready only on a node that has the volume
// group). The reconciler does not wait for a workload the hook skips: the
// component is Installed when its other workloads are rolled out, and
// nothing says whether the skipped ones run, unless the hook is a
// RolloutReporter too.
type RolloutSkipper interface {
	SkipsRollout(spec k4allv1alpha1.ComponentSpec, workload k4allv1alpha1.WorkloadReference) bool
}

// RolloutReporter is implemented by a hook whose component is an operator
// that makes the real workloads itself, after the apply (KubeVirt, CDI,
// Calico, nmstate), or what such an operator makes them from
// (ceph-csi-drivers: the apply writes no workload at all), or has workloads
// it skips and still asks something of (TopoLVM). The workloads of the apply
// do not say it all. Once they are
// rolled out, the reconciler asks RolloutWaits at every look: what the
// rollout of version still waits for, "" when it is over, and gone when what
// the operator reads is no longer in the cluster, so that only an apply
// brings it back. c reads the API server, not a cache. RolloutLimit is how
// long after the apply the whole rollout may take before the component is
// Failed, its own workloads included, on a cluster of nodes nodes.
type RolloutReporter interface {
	RolloutWaits(ctx context.Context, c client.Reader, version string) (waits string, gone bool)
	RolloutLimit(nodes int) time.Duration
}

// ImagesFirst is implemented by a hook whose component makes pods restart that
// are in none of its manifests, with an image that the component names
// (rook-ceph: Ceph's own). The nodes of these pods load it before the apply, as
// they do for the component's DaemonSets. spec is the component about to be
// applied; nothing is returned when its pods have the image, or there are none.
// c reads the API server, not a cache.
type ImagesFirst interface {
	NewPodImages(ctx context.Context, c client.Reader, spec k4allv1alpha1.ComponentSpec) ([]engine.PodImages, error)
}

// OtherOperatorsRollout is a RolloutReporter whose component applies no
// workload: what it applies is for the operator of another component, which
// makes them (ceph-csi-drivers: Driver resources, for rook-ceph's ceph-csi
// operator). The reconciler asks its RolloutWaits although the apply has no
// rollout of its own.
type OtherOperatorsRollout interface {
	RolloutReporter
	AwaitsOtherOperator() bool
}

// UpgradeGuard is implemented by a hook whose component must not go to a
// version while something in the cluster is not ready for it (KubeVirt: a
// feature gate that must be off before 1.10). The reconciler asks before every
// apply, each step of an upgradePath included, also of the version that is
// installed already: its rollout may not be over. spec is the component at
// the version about to be applied, installed the one it has ("": not known).
// A non-empty reason refuses the apply: nothing is applied,
// the component stays at the version it has, Failed with the reason, and the
// reconciler asks again at every reconcile. An error refuses it too; a
// Waiting one is no fault: the hook is preparing the step, and the
// reconciler comes back soon.
type UpgradeGuard interface {
	UpgradeBlocked(ctx context.Context, spec k4allv1alpha1.ComponentSpec, installed string,
		config k4allv1alpha1.ClusterConfigSpec) (reason string, err error)
}

// UninstallGuard is implemented by a hook whose component must not be
// uninstalled while something still needs it (Rook: a CephCluster holds
// data, and without the operator its daemons and finalizers are stranded).
// The reconciler asks before every uninstall, whichever the cause: the
// component's feature turned off, a CNI switch, management Removed. A
// non-empty reason refuses it: the component stays installed, its status
// says why, and the reconciler asks again at every reconcile. An error
// refuses it too: the hook cannot tell that it is safe.
type UninstallGuard interface {
	UninstallBlocked(ctx context.Context, name string) (reason string, err error)
}

// SpecUninstallGuard is an UninstallGuard that needs the component's spec
// in the release to tell (Velero: its work is in the component's namespace,
// and only there). The reconciler asks UninstallBlockedFor, with that spec,
// instead of UninstallBlocked; UninstallBlocked answers for a component
// that names no namespace.
type SpecUninstallGuard interface {
	UninstallGuard
	UninstallBlockedFor(ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec) (reason string, err error)
}

// UninstallPreparer is implemented by a hook whose component's operator must
// uninstall what it created before k4all deletes the operator: KubeVirt and
// CDI create CRDs, webhooks and APIServices that are in no manifest, and
// only their operator removes them, when its CR is deleted. The reconciler
// calls PrepareUninstall once the UninstallGuard (if any) lets the uninstall
// start, and at every reconcile after that until it is done:
//   - "" and no error: the operator is done; the engine's uninstall and the
//     Cleanup hook follow, as for any component;
//   - a pending message: the component stays Uninstalling with it, and the
//     reconciler comes back soon; past uninstallWait it is Failed, still
//     with its operator;
//   - an error: the component is Failed, its operator kept, and the next
//     reconcile asks again.
//
// It must not block: it starts the operator's uninstall (deletes the CR) and
// reports how far it got.
type UninstallPreparer interface {
	PrepareUninstall(ctx context.Context, name string) (pending string, err error)
}

// UninstallCanceler is an UninstallPreparer whose work can be taken back at
// any point (Multus). A component that is wanted again while it is
// Uninstalling is applied at once, and the hook's Sync puts back what
// PrepareUninstall took away; the others finish the uninstall first.
type UninstallCanceler interface {
	UninstallPreparer
	CancelsUninstall()
}

// UninstallOnly is implemented by a hook that takes no part in the apply of
// its component (Multus): the component's appliedHash is the one it has
// without a hook, so an operator that brings the hook applies nothing again.
type UninstallOnly interface {
	UninstallOnly()
}

// Remover is implemented by a hook that removes its component itself: once
// the UninstallGuard and the UninstallPreparer (if any) let the uninstall go
// on, the reconciler calls Remove instead of deleting every object the
// component's manifests list (kubevirt-manager: VMs name its
// PriorityClasses, and its CRD holds the user's objects). Cleanup still runs
// after it.
type Remover interface {
	Remove(ctx context.Context, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) error
}

// ManifestRemover is a Remover that reads the component's manifests to know
// what to delete (engine.ManifestObjects). The reconciler asks first whether
// they can be read, as it does before the engine deletes: without them the
// component is kept, and says why.
type ManifestRemover interface {
	Remover
	RemovesByManifests()
}

// RemovedSweeper is implemented by a Remover whose removal an earlier
// operator could not finish: kubevirt-manager's empty image catalog CRD,
// which operators up to v0.6.0 left (#45). The reconciler calls
// SweepRemoved for the component already Removed, once per operator start;
// it deletes, best effort and only logged, what Remove would delete now,
// with the same checks. It returns the CRDs it deleted, each with why it
// could: the reconciler records an Event for each on the ReleaseManifest.
type RemovedSweeper interface {
	SweepRemoved(ctx context.Context) []SweptCRD
}

// SweptCRD is a CRD a SweepRemoved deleted, and why it was safe to
// ("no Image left").
type SweptCRD struct {
	Name   string
	Reason string
}

// ValuesSettings is implemented by a hook whose component's Helm values
// k4all sets from ClusterConfig fields of its own (Cilium:
// networking.cni.cilium). When a takeover would drop such a value
// (ValuesDropRefused), the reconciler names that field next to it: the admin
// keeps the value by setting the field, which componentOverrides would
// otherwise fight.
type ValuesSettings interface {
	// ValuesSetting is the ClusterConfig field, from spec, that sets the
	// Helm value at path (dotted, as engine.ValuesDropError.Paths); ""
	// when none does.
	ValuesSetting(path string) string
}

// HeldFeatures are the feature gates the ClusterConfig turns off while
// components of theirs are still installed: their uninstall refused (VMs, a
// CephCluster), queued or not over yet (gpillon/k4all#96). Sorted.
type HeldFeatures []string

// Holds tells whether gate is one of the held features.
func (h HeldFeatures) Holds(gate string) bool {
	return slices.Contains(h, gate)
}

// OverrideMerger is implemented by a hook that layers its component's
// ClusterConfig componentOverride on the PreInstall values itself, instead
// of the plain deep merge, where a list of the override replaces the
// release's list (headlamp: plugin lists merge by name). The reconciler calls
// it on every apply, with an empty override when the ClusterConfig has none,
// and the features held at that reconcile.
type OverrideMerger interface {
	MergeOverride(spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec, held HeldFeatures,
		values map[string]interface{}, override k4allv1alpha1.ComponentOverride) (map[string]interface{}, error)
	// HeldFeaturesUsed are the features of held that MergeOverride's values
	// depend on (Headlamp: those with a console). The reconciler puts them
	// in the component's appliedHash: it is applied again when they change.
	HeldFeaturesUsed(held HeldFeatures) HeldFeatures
}

// ObjectChooser is implemented by a hook whose manifest component shares
// objects with another one, and leaves them to it while that one is
// installed (cloister-boot and cloister). The reconciler asks at every apply
// of the component; HeldFeaturesUsed must name the held features the answer
// follows, so that the component is applied again when they change.
type ObjectChooser interface {
	OverrideMerger
	// AppliesObject tells whether the component's apply writes obj, an object
	// of its manifests.
	AppliesObject(config k4allv1alpha1.ClusterConfigSpec, held HeldFeatures, obj *unstructured.Unstructured) bool
}

// ChosenObjects is the component's hook as an ObjectChooser, for
// engine.OnlyObjects. nil when the hook is none: all objects are applied.
func ChosenObjects(hook Hook, config k4allv1alpha1.ClusterConfigSpec, held HeldFeatures) func(*unstructured.Unstructured) bool {
	chooser, ok := hook.(ObjectChooser)
	if !ok {
		return nil
	}
	return func(obj *unstructured.Unstructured) bool { return chooser.AppliesObject(config, held, obj) }
}

// ManifestMutator is implemented by a hook that folds ClusterConfig settings
// into objects of its manifest component before their server-side apply
// (VirtHook: feature gates and vmStateStorageClass into the KubeVirt CR):
// one apply by one field manager, which no later apply of the manifest
// undoes (spec R3). The reconciler hands it to the engine at every apply of
// the component (ObjectMutator).
type ManifestMutator interface {
	// MutatesManifest tells whether MutateManifest changes obj, an object of
	// the component's manifests: only those are read from the cluster first.
	MutatesManifest(obj *unstructured.Unstructured) bool
	// MutateManifest changes desired, the object about to be applied, from
	// config and live, the object in the cluster (nil: not there yet). spec
	// is the component being applied, its version resolved. The object's
	// additive lists are its to merge (engine.ObjectMutator).
	MutateManifest(ctx context.Context, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
		desired, live *unstructured.Unstructured) error
}

// ObjectMutator is what the engine's apply of a component passes its objects
// through: the component's hook as a ManifestMutator, with config at hand.
// nil when the hook is none.
func ObjectMutator(hook Hook, config k4allv1alpha1.ClusterConfigSpec) engine.ObjectMutator {
	m, ok := hook.(ManifestMutator)
	if !ok {
		return nil
	}
	return manifestMutator{m: m, config: config}
}

type manifestMutator struct {
	m      ManifestMutator
	config k4allv1alpha1.ClusterConfigSpec
}

func (a manifestMutator) Mutates(obj *unstructured.Unstructured) bool {
	return a.m.MutatesManifest(obj)
}

func (a manifestMutator) Mutate(
	ctx context.Context, spec k4allv1alpha1.ComponentSpec, desired, live *unstructured.Unstructured,
) error {
	return a.m.MutateManifest(ctx, spec, a.config, desired, live)
}

// Registry maps component names to their hooks.
type Registry struct {
	hooks map[string]Hook
}

// Option configures a Registry.
type Option func(*options)

type options struct {
	restConfig *rest.Config
	recorder   events.EventRecorder
	toolsImage string
	apiReader  client.Reader
}

// WithAPIReader reads past the cache, for a hook that reads what an apply
// wrote a moment before: Cilium its cilium-config. The client when nil.
func WithAPIReader(reader client.Reader) Option {
	return func(o *options) { o.apiReader = reader }
}

// WithRestConfig lets hooks read the API server directly, e.g. to tell
// whether a namespace a removed component left is empty.
func WithRestConfig(cfg *rest.Config) Option {
	return func(o *options) { o.restConfig = cfg }
}

// WithEventRecorder lets hooks record Events (events.k8s.io/v1) on the
// objects they look after: Cilium on its cilium-config. None when nil.
func WithEventRecorder(rec events.EventRecorder) Option {
	return func(o *options) { o.recorder = rec }
}

// WithToolsImage is the image of the operator's helper pods (--tools-image),
// which the NFS probe runs.
func WithToolsImage(image string) Option {
	return func(o *options) { o.toolsImage = image }
}

// NewRegistry has the hooks of this package. The one of Multus is a part of
// another, which the release controller registers (MultusHook).
func NewRegistry(c client.Client, log logr.Logger, opts ...Option) *Registry {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	r := &Registry{
		hooks: make(map[string]Hook),
	}
	r.Register("kubevirt", NewVirtHook(c, log.WithName("hook-virt")))
	r.Register("cdi", NewCDIHook(c, log.WithName("hook-cdi")))
	cilium := NewCiliumHook(c, log.WithName("hook-cilium"))
	cilium.recorder, cilium.reader = o.recorder, o.apiReader
	r.Register("cilium", cilium)
	r.Register("headlamp", NewHeadlampHook(c, log.WithName("hook-headlamp")))
	nginx := NewIngressNginxHook(c, log.WithName("hook-ingress-nginx"))
	nginx.restConfig = o.restConfig
	r.Register("ingress-nginx", nginx)
	r.Register("traefik", NewTraefikHook(c, log.WithName("hook-traefik")))
	r.Register("metallb", NewMetalLBHook(c, log.WithName("hook-metallb")))
	r.Register("topolvm", NewTopolvmHook(c, log.WithName("hook-topolvm")))
	r.Register("calico", NewCalicoHook(c, log.WithName("hook-calico")))
	r.Register("nmstate", NewNMStateHook(c, log.WithName("hook-nmstate")))
	kvm := NewKubevirtManagerHook(c, log.WithName("hook-kubevirt-manager"))
	kvm.restConfig = o.restConfig
	r.Register("kubevirt-manager", kvm)
	agent := NewHangarNodeAgentHook(c, log.WithName("hook-hangar-node-agent"))
	agent.restConfig = o.restConfig
	r.Register("hangar-node-agent", agent)
	bridge := NewHangarGuestBridgeHook(c, log.WithName("hook-hangar-guest-bridge"))
	bridge.restConfig = o.restConfig
	r.Register("hangar-guest-bridge", bridge)
	r.Register("rook-ceph", NewRookHook(c, log.WithName("hook-rook")))
	r.Register(CephCSIDriversComponent, NewCephCSIDriversHook(c, log.WithName("hook-ceph-csi-drivers")))
	r.Register("snapshot-controller", NewSnapshotControllerHook(c, log.WithName("hook-snapshot-controller")))
	nfs := NewNFSHook(c, log.WithName("hook-nfs"))
	if o.toolsImage != "" {
		nfs.toolsImage = o.toolsImage
	}
	r.Register(NFSComponent, nfs)
	r.Register(VeleroComponent, NewVeleroHook(c, log.WithName("hook-velero")))
	r.Register(CloisterEngineComponent, NewCloisterEngineHook(c, log.WithName("hook-cloister-engine")))
	r.Register(CloisterComponent, hostedClustersHook{NewCloisterHook(c, log.WithName("hook-cloister"))})
	r.Register(CloisterBootComponent, NewCloisterBootHook(c, log.WithName("hook-cloister-boot")))
	md := NewMetadataHook(c, log.WithName("hook-metadata"))
	md.restConfig = o.restConfig
	r.Register(MetadataComponent, md)
	return r
}

// Register sets the hook of a component. A component has one hook: a second
// one would take the place of the first without a word, so it panics.
func (r *Registry) Register(componentName string, h Hook) {
	if first, ok := r.hooks[componentName]; ok {
		panic(fmt.Sprintf("component %s has a hook (%T) and gets a second one (%T): make them one", componentName, first, h))
	}
	r.hooks[componentName] = h
}

// Replace sets the hook of a component in the place of the one it has, for
// the tests.
func (r *Registry) Replace(componentName string, h Hook) {
	r.hooks[componentName] = h
}

// Get returns the hook for a component, or nil if none exists.
func (r *Registry) Get(componentName string) Hook {
	if r == nil {
		return nil
	}
	return r.hooks[componentName]
}
