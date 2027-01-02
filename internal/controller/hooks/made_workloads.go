package hooks

import (
	"context"
	"fmt"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// What a RolloutReporter reads where the custom resource does not say which
// version runs, or says nothing while a node is down: the workload itself. It
// has to be there, to have the pods of the version that was applied, and to be
// rolled out (engine.RolloutStatus).

// volumeWait is how long a pod may wait for the volumes of its node before
// the node counts as one that does not have them.
const volumeWait = 2 * time.Minute

// runWait is how long the containers of a pod that is not ready must run,
// while a node is down, before the pod counts as one that runs: longer than
// one that its liveness probe ends lives.
const runWait = 90 * time.Second

// stalePods says what the pods of a workload still have of the version
// before, "" when they are of the one that was applied.
type stalePods func(corev1.PodSpec) string

// madeDaemonSetWaits says what a DaemonSet that a component's operator makes
// still waits for, "" when nothing.
//
// While a node is down, its pod is left out, and the pods of the nodes that
// are up have to run, ready or not (engine.RunsOnNodesUp). A node that is
// down can still hold up the others: it is the one pod that may be
// unavailable, and no other one is replaced. The component is then late, and
// Failed after its limit, until the node is back or its Node is deleted.
//
// volumesMayMiss: a node that does not have what the pod mounts from it is
// allowed (engine.OnlyVolumesMissing).
func madeDaemonSetWaits(ctx context.Context, c client.Reader, namespace, name string, stale stalePods, volumesMayMiss bool) string {
	d := &appsv1.DaemonSet{}
	err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, d)
	waits := madeWaits(ctx, c, engine.DaemonSetKind, namespace, name, err, d.Spec.Template.Spec, stale)
	switch {
	case waits.what == "" || !waits.rollsOut:
		return waits.what
	case engine.RunsOnNodesUp(ctx, c, d, runWait), volumesMayMiss && engine.OnlyVolumesMissing(ctx, c, d, volumeWait):
		return ""
	}
	if down, err := engine.SomeNodeDown(ctx, c); err == nil && down {
		return waits.what + downNote
	}
	return waits.what
}

// downNote ends the message of a rollout that waits while a node is down.
const downNote = ". A node that is down can hold up the pods of the others: bring it back, or delete its Node if it is gone for good"

// madeDeploymentWaits is madeDaemonSetWaits of a Deployment. While every node
// is cordoned no pod of it can be replaced, and it is not waited for.
func madeDeploymentWaits(ctx context.Context, c client.Reader, namespace, name string, stale stalePods) string {
	d := &appsv1.Deployment{}
	err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, d)
	waits := madeWaits(ctx, c, "Deployment", namespace, name, err, d.Spec.Template.Spec, stale)
	if waits.rollsOut && !engine.SomeNodeTakesPods(ctx, c) {
		return ""
	}
	return waits.what
}

// madeWorkload is what one look at a workload saw: what it waits for, and
// whether that is only its rollout.
type madeWorkload struct {
	what     string
	rollsOut bool
}

func madeWaits(
	ctx context.Context, c client.Reader, kind, namespace, name string, readErr error, pods corev1.PodSpec, stale stalePods,
) madeWorkload {
	what := fmt.Sprintf("%s %s/%s: ", strings.ToLower(kind), namespace, name)
	switch {
	case apierrors.IsNotFound(readErr):
		return madeWorkload{what: what + "its operator has not made it yet"}
	case readErr != nil:
		return madeWorkload{what: what + fmt.Sprintf("it cannot be read: %v", readErr)}
	}
	if old := stale(pods); old != "" {
		return madeWorkload{what: what + old}
	}
	_, waits, _ := engine.RolloutStatus(ctx, c, []k4allv1alpha1.WorkloadReference{{Kind: kind, Namespace: namespace, Name: name}})
	return madeWorkload{what: waits, rollsOut: waits != ""}
}

// wantsImage is the stalePods of a workload one of whose containers has to
// run image; "" (not known) asks nothing.
func wantsImage(image string) stalePods {
	return func(pods corev1.PodSpec) string {
		if image == "" {
			return ""
		}
		for _, container := range pods.Containers {
			if container.Image == image {
				return ""
			}
		}
		return "its operator has not given it the image " + image + " yet"
	}
}
