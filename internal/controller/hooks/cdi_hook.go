package hooks

import (
	"context"
	"errors"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// cdiWaitRequeue is how soon Sync runs again while the upload proxy's route
// waits on CDI or Traefik (Waiting): on a new cluster, cdi-operator creates
// the proxy's Service shortly after the component is applied.
const cdiWaitRequeue = 30 * time.Second

const cdiAPIVersion, cdiKind = "cdi.kubevirt.io/v1beta1", "CDI"

var cdiKey = types.NamespacedName{Name: "cdi"}

// CDIHook lets the reconciler follow CDI's upgradePath: CDI, like KubeVirt,
// upgrades one minor version at a time. It also publishes CDI's upload proxy
// through k4all's ingress (syncUploadRoute).
type CDIHook struct {
	BaseHook
	client client.Client
	log    logr.Logger
}

func NewCDIHook(c client.Client, log logr.Logger) *CDIHook {
	return &CDIHook{client: c, log: log}
}

// ValuesRevision implements ValuesRevisioner: every cluster applies CDI
// again once after the operator upgrade (virtApplyRevision).
func (h *CDIHook) ValuesRevision() string { return virtApplyRevision }

// RunningVersion reads the CDI CR, where cdi-operator reports the version it
// runs and the one it is rolling out.
func (h *CDIHook) RunningVersion(ctx context.Context) (string, bool, error) {
	return operatorCRVersion(ctx, h.client, cdiAPIVersion, cdiKind, cdiKey, "observedVersion", "targetVersion")
}

// TargetVersion implements engine.TargetReporter.
func (h *CDIHook) TargetVersion(ctx context.Context) (string, error) {
	return operatorCRTarget(ctx, h.client, cdiAPIVersion, cdiKind, cdiKey, "targetVersion")
}

// RolloutWaits and RolloutLimit implement RolloutReporter: cdi-operator
// replaces the apiserver, the controller and the upload proxy once it runs
// itself.
func (h *CDIHook) RolloutWaits(ctx context.Context, c client.Reader, version string) (string, bool) {
	return operatorCRWaits(ctx, c, cdiAPIVersion, cdiKind, cdiKey, "observedVersion", "targetVersion", version)
}

func (h *CDIHook) RolloutLimit(int) time.Duration { return 15 * time.Minute }

// Sync implements Syncer: at every reconcile of the installed CDI it keeps
// the upload proxy published (syncUploadRoute), so a cluster where CDI was
// installed before the operator did it gets the route without applying CDI
// again, and the route follows the ingress domain.
func (h *CDIHook) Sync(ctx context.Context, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) (time.Duration, error) {
	err := h.syncUploadRoute(ctx, cdiNamespace(spec), config)
	var waiting Waiting
	if errors.As(err, &waiting) {
		return cdiWaitRequeue, err
	}
	return 0, err
}

// Cleanup removes the upload proxy's route when CDI is uninstalled, in case
// CDI's namespace outlives it. The hook knows only the default namespace
// here: in another one, the namespace's deletion removes the route.
func (h *CDIHook) Cleanup(ctx context.Context, _ string, _ k4allv1alpha1.ClusterConfigSpec) error {
	return h.removeUploadRoute(ctx, cdiDefaultNamespace)
}
