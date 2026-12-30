package controller

import (
	"context"
	goerrors "errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/engine"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Before a component is applied, the nodes load the images that its pods are
// about to restart with (engine.ImageLoader says why and how). The reconcile
// waits for it, as it waits for a step of an upgradePath: nothing else is
// applied meanwhile, so nothing else of k4all's makes a control plane load
// images beside it.
//
// It never holds an update. All the loads of one release have imagesLimit
// together, and what is not loaded then is downloaded by the rollout, as
// without this. The component's message says so until the rollout is over, and
// an Event stays after it.

// imagesLimit is how long the nodes may load images for one release, all
// components together: a third of the 45 minutes that k4all-upgrade gives the
// components of a cluster patch.
const imagesLimit = 15 * time.Minute

// The Events of the images of a component.
const (
	imagesLoadedReason    = "ImagesLoaded"
	imagesNotLoadedReason = "ImagesNotLoaded"
	loadImagesAction      = "LoadImages"
)

// imagesTime is how long the nodes loaded images for a generation of the
// ReleaseManifest, since the operator started.
type imagesTime struct {
	generation int64
	spent      time.Duration
}

// notAppliedNow stops an apply before it wrote anything: what it was for
// changed while the nodes loaded its images.
type notAppliedNow struct{ reason string }

func (n notAppliedNow) Error() string { return "not applied yet: " + n.reason }

// applyWaits tells whether err says that nothing was applied, and that the
// component is to be tried again soon without having failed.
func applyWaits(err error) bool {
	var not notAppliedNow
	return goerrors.Is(err, engine.ErrHelmReleaseBusy) || goerrors.As(err, &not)
}

// removeImageLoads deletes the pods that an operator before this one left when
// it stopped, and those that this one could not delete. The reconcile calls it
// when no component is to be applied any more: until then an apply takes over
// what the operator before began.
func (r *ReleaseReconciler) removeImageLoads(ctx context.Context, log logr.Logger) {
	if r.imageLoadsRemoved {
		return
	}
	if err := engine.RemoveImageLoads(ctx, r.Client, r.reader()); err != nil {
		log.Error(err, "the pods that loaded images are not deleted, the next reconcile tries again")
		return
	}
	r.imageLoadsRemoved = true
}

// imagesFirst is what the apply of the component name asks before it writes
// (engine.BeforeApply). left says afterwards which images are not on their
// nodes, "" when there is nothing to say.
func (r *ReleaseReconciler) imagesFirst(
	log logr.Logger, rm *k4allv1alpha1.ReleaseManifest, pass *passStatus, name string, left *string,
) engine.LookAhead {
	return func(ctx context.Context, spec k4allv1alpha1.ComponentSpec, objects []unstructured.Unstructured) error {
		*left = "" // of a try before
		images, err := r.newImages(ctx, name, spec, objects)
		if err == nil && len(images) == 0 {
			return nil
		}
		var on []string
		began := time.Now()
		not := ""
		if err != nil {
			not = "what runs now cannot be read: " + err.Error()
		} else {
			if r.imagesSpent.generation != rm.Generation {
				r.imagesSpent = imagesTime{generation: rm.Generation}
			}
			r.imageLoadsRemoved = false // the end of the reconcile looks whether one stayed
			loader := &engine.ImageLoader{
				Client: r.Client, Reader: r.reader(), Component: name, Every: r.imagesLook,
				Owner: metav1.NewControllerRef(rm, k4allv1alpha1.GroupVersion.WithKind("ReleaseManifest")),
				GoOn:  func(ctx context.Context) error { return r.stillToApply(ctx, rm) },
				Says:  pass.loads,
			}
			on, not, err = loader.Load(ctx, images, imagesLimit-r.imagesSpent.spent)
			r.imagesSpent.spent += time.Since(began)
			if err != nil {
				return err
			}
		}
		took := time.Since(began).Round(time.Second)
		log.Info("images loaded before the apply", "name", name, "version", spec.Version, "nodes", on, "took", took, "not", not)
		if len(on) > 0 {
			r.event(rm, corev1.EventTypeNormal, imagesLoadedReason, loadImagesAction, name, fmt.Sprintf(
				"%s: the images of %s are on %s before its pods restart, loaded in %s", name, spec.Version, strings.Join(on, ", "), took))
		}
		if not != "" {
			*left = "its images are not on every node before its pods restart, which takes longer there (" + not + ")"
			r.event(rm, corev1.EventTypeWarning, imagesNotLoadedReason, loadImagesAction, name, name+": "+*left)
		}
		return ctx.Err()
	}
}

// newImages are the images that the pods of the component are about to restart
// with: those of its DaemonSets, and those that its hook knows of.
func (r *ReleaseReconciler) newImages(
	ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, objects []unstructured.Unstructured,
) ([]engine.PodImages, error) {
	images, err := engine.NewDaemonSetImages(ctx, r.reader(), objects, spec.Namespace)
	if err != nil {
		return nil, err
	}
	if hook, ok := r.hookReg.Get(name).(hooks.ImagesFirst); ok {
		more, err := hook.NewPodImages(ctx, r.reader(), spec)
		if err != nil {
			return nil, err
		}
		images = append(images, more...)
	}
	return images, nil
}

// stillToApply tells while the nodes load images whether the apply is still to
// come: not when a node upgrade began, which pauses the reconcile, and not when
// the release is another one now.
func (r *ReleaseReconciler) stillToApply(ctx context.Context, rm *k4allv1alpha1.ReleaseManifest) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if upgrading, err := r.nodesUpgrading(ctx); err == nil && upgrading != "" {
		return notAppliedNow{"a node upgrade began: " + upgrading}
	}
	now := &k4allv1alpha1.ReleaseManifest{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(rm), now); err == nil && now.Generation != rm.Generation {
		return notAppliedNow{"the release changed"}
	}
	return nil
}
