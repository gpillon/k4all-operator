package hooks

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type NMStateHook struct {
	BaseHook
	client client.Client
	log    logr.Logger
}

func NewNMStateHook(c client.Client, log logr.Logger) *NMStateHook {
	return &NMStateHook{client: c, log: log}
}

var nmstateCRDs = []string{
	"nodenetworkconfigurationenactments.nmstate.io",
	"nodenetworkconfigurationpolicies.nmstate.io",
	"nodenetworkstates.nmstate.io",
	"nmstates.nmstate.io",
}

// nmstate's operator, and the DaemonSet it makes from the NMState resource:
// the handler, which writes the network of each node.
const (
	nmstateNamespace      = "nmstate"
	nmstateOperator       = "nmstate-operator"
	nmstateHandler        = "nmstate-handler"
	nmstateHandlerImageAt = "RELATED_IMAGE_HANDLER_IMAGE"
)

// RolloutWaits and RolloutLimit implement RolloutReporter: the handler is
// there, with the image that its operator was given for it, and is rolled out.
//
// The conditions of the NMState resource are not the sign: they name neither a
// version nor a generation, so right after an update they are still those of
// the version before. Without the resource there is nothing to wait for. A
// node without NetworkManager's D-Bus socket cannot start the handler, and is
// not waited for (engine.OnlyVolumesMissing).
func (h *NMStateHook) RolloutWaits(ctx context.Context, c client.Reader, _ string) (string, bool) {
	_, found, err := getOperatorCR(ctx, c, "nmstate.io/v1", "NMState", types.NamespacedName{Name: "nmstate"})
	if err != nil {
		return err.Error(), false
	}
	if !found {
		return "", false
	}
	operator := &appsv1.Deployment{}
	key := types.NamespacedName{Namespace: nmstateNamespace, Name: nmstateOperator}
	if err := c.Get(ctx, key, operator); client.IgnoreNotFound(err) != nil {
		return fmt.Sprintf("the operator of nmstate cannot be read: %v", err), false
	}
	image := ""
	for _, container := range operator.Spec.Template.Spec.Containers {
		for _, env := range container.Env {
			if env.Name == nmstateHandlerImageAt {
				image = env.Value
			}
		}
	}
	return madeDaemonSetWaits(ctx, c, nmstateNamespace, nmstateHandler, wantsImage(image), true), false
}

func (h *NMStateHook) RolloutLimit(int) time.Duration { return 10 * time.Minute }

func (h *NMStateHook) Cleanup(ctx context.Context, name string, config k4allv1alpha1.ClusterConfigSpec) error {
	h.log.Info("cleaning up nmstate resources")

	// Delete the NMState CR first so the operator can teardown child resources.
	nmstateCR := &unstructured.Unstructured{}
	nmstateCR.SetAPIVersion("nmstate.io/v1")
	nmstateCR.SetKind("NMState")
	nmstateCR.SetName("nmstate")
	if err := h.client.Delete(ctx, nmstateCR); err != nil {
		if !errors.IsNotFound(err) {
			h.log.V(1).Info("nmstate CR delete (best-effort)", "error", err)
		}
	} else {
		h.log.Info("deleted NMState CR")
	}

	// Clean up leftover CRDs that the operator sometimes leaves behind.
	for _, crdName := range nmstateCRDs {
		obj := &unstructured.Unstructured{}
		obj.SetAPIVersion("apiextensions.k8s.io/v1")
		obj.SetKind("CustomResourceDefinition")
		obj.SetName(crdName)
		if err := h.client.Delete(ctx, obj); err != nil {
			if !errors.IsNotFound(err) {
				h.log.V(1).Info("nmstate CRD delete (best-effort)", "crd", crdName, "error", err)
			}
		} else {
			h.log.Info("deleted nmstate CRD", "crd", crdName)
		}
	}

	return nil
}
