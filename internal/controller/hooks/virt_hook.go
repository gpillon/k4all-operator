package hooks

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// VirtHook folds the ClusterConfig's KubeVirt settings into the KubeVirt CR
// at its apply (ManifestMutator, virt_settings.go), keeps KubeVirt's
// software emulation in line with the ClusterConfig (Sync, virt_emulation.go)
// and reports the KubeVirt version that runs.
type VirtHook struct {
	BaseHook
	client client.Client
	log    logr.Logger
	now    func() time.Time

	// streak is what the nodes have reported about KVM over consecutive
	// Syncs, and since when. It lives in memory: an operator restart starts
	// it again, which only delays a change.
	mu     sync.Mutex
	streak kvmStreak
}

func NewVirtHook(c client.Client, log logr.Logger) *VirtHook {
	return &VirtHook{client: c, log: log, now: time.Now}
}

var kubeVirtKey = types.NamespacedName{Name: "kubevirt", Namespace: "kubevirt"}

// virtApplyRevision changes whenever the KubeVirt and CDI CRs are applied
// otherwise for the same ClusterConfig. 1: with spec.uninstallStrategy
// BlockUninstallIfWorkloadsExist (k4all-operator v0.5.7). CDI's CR is still
// applied as v0.5.7 applied it.
const virtApplyRevision = "1"

// kubeVirtApplyRevision is virtApplyRevision for the KubeVirt CR alone. 2:
// without upstream's empty fields, and with the features.virt.kubevirt
// settings and their gate merge (k4all-operator v0.6.0). With no settings,
// the re-apply changes no field KubeVirt reads: virt-operator does not roll
// its infra for it.
const kubeVirtApplyRevision = "2"

// ValuesRevision implements ValuesRevisioner: every cluster applies
// KubeVirt again once after the operator upgrade.
func (h *VirtHook) ValuesRevision() string { return kubeVirtApplyRevision }

const kubeVirtAPIVersion, kubeVirtKind = "kubevirt.io/v1", "KubeVirt"

// RunningVersion reads the KubeVirt CR: virt-operator reports there the
// version it runs and the one it is rolling out.
func (h *VirtHook) RunningVersion(ctx context.Context) (string, bool, error) {
	return operatorCRVersion(ctx, h.client, kubeVirtAPIVersion, kubeVirtKind, kubeVirtKey,
		"observedKubeVirtVersion", "targetKubeVirtVersion")
}

// TargetVersion implements engine.TargetReporter.
func (h *VirtHook) TargetVersion(ctx context.Context) (string, error) {
	return operatorCRTarget(ctx, h.client, kubeVirtAPIVersion, kubeVirtKind, kubeVirtKey, "targetKubeVirtVersion")
}

// VersionPinned implements engine.VersionPinner: spec.imageTag of the KubeVirt
// CR, which no apply of ours writes.
func (h *VirtHook) VersionPinned(ctx context.Context) bool {
	cr, found, err := getOperatorCR(ctx, h.client, kubeVirtAPIVersion, kubeVirtKind, kubeVirtKey)
	return err == nil && found && pinnedVersion(cr) != ""
}

// RolloutWaits and RolloutLimit implement RolloutReporter: virt-operator
// replaces virt-api, virt-controller and then virt-handler, one node after
// the other, once it runs itself. It counts the virt-handler of a node that
// is down as missing, and calls nothing ready until that node is back. As for
// any DaemonSet (engine.RolloutStatus), the nodes that are up are enough here.
func (h *VirtHook) RolloutWaits(ctx context.Context, c client.Reader, version string) (string, bool) {
	waits, gone := operatorCRWaits(ctx, c, kubeVirtAPIVersion, kubeVirtKind, kubeVirtKey,
		"observedKubeVirtVersion", "targetKubeVirtVersion", version)
	if waits == "" || gone {
		return waits, gone
	}
	if down, err := engine.SomeNodeDown(ctx, c); err == nil && down && kubeVirtRunsOnNodesUp(ctx, c, version) {
		return "", false
	}
	return waits, false
}

// kubeVirtWorkloads are the workloads every KubeVirt has.
var kubeVirtWorkloads = []k4allv1alpha1.WorkloadReference{
	{Kind: "Deployment", Namespace: kubeVirtKey.Namespace, Name: "virt-api"},
	{Kind: "Deployment", Namespace: kubeVirtKey.Namespace, Name: "virt-controller"},
	{Kind: daemonSetKind, Namespace: kubeVirtKey.Namespace, Name: "virt-handler"},
}

// The annotations virt-operator writes on each workload: the version it is
// of, and the generation of the KubeVirt CR it was made from.
const (
	kubeVirtVersionAnnotation    = "kubevirt.io/install-strategy-version"
	kubeVirtGenerationAnnotation = "kubevirt.io/generation"
)

// kubeVirtRunsOnNodesUp tells whether virt-operator has written version and
// the CR as it is now to KubeVirt's workloads, and they are rolled out on
// the nodes that are up.
func kubeVirtRunsOnNodesUp(ctx context.Context, c client.Reader, version string) bool {
	cr, found, err := getOperatorCR(ctx, c, kubeVirtAPIVersion, kubeVirtKind, kubeVirtKey)
	if err != nil || !found {
		return false
	}
	for _, w := range kubeVirtWorkloads {
		o := &metav1.PartialObjectMetadata{}
		o.SetGroupVersionKind(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: w.Kind})
		if err := c.Get(ctx, client.ObjectKey{Namespace: w.Namespace, Name: w.Name}, o); err != nil {
			return false
		}
		if order, ok := engine.CompareVersions(o.Annotations[kubeVirtVersionAnnotation], version); !ok || order != 0 ||
			o.Annotations[kubeVirtGenerationAnnotation] != strconv.FormatInt(cr.GetGeneration(), 10) {
			return false
		}
	}
	done, _, _ := engine.RolloutStatus(ctx, c, kubeVirtWorkloads)
	return done
}

func (h *VirtHook) RolloutLimit(int) time.Duration { return 30 * time.Minute }
