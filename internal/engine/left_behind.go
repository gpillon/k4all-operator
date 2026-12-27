package engine

import (
	"context"
	goerrors "errors"
	"fmt"
	"strings"
	"time"

	"helm.sh/helm/v3/pkg/storage/driver"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// LeftBehind names what this operator wrote for a component whose status says
// no installed version: an install that failed half way left it. Only what
// carries the operator's mark counts: its last write of a Helm release, its
// apply of an object. The mark does not say that the operator made the object:
// it may have applied it over a person's. So the names are for a person to
// read, and nothing is to be deleted for them.
//
// unknown is why there can be more: a source that could not be read before
// readBy, or a cluster that did not answer.
//
// Not told: a static pod (its manifest is on a node), and a binary, which an
// uninstall leaves too.
func (e *Engine) LeftBehind(
	ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, readBy time.Time,
) (left []string, unknown error) {
	switch spec.Type {
	case k4allv1alpha1.ComponentTypeHelm, k4allv1alpha1.ComponentTypeHelmOCI:
		release, err := e.helm.ownRelease(ctx, name, spec.Namespace)
		if release == "" {
			return nil, err
		}
		return []string{release}, nil
	case k4allv1alpha1.ComponentTypeManifest:
		reading, cancel := context.WithDeadline(ctx, readBy)
		defer cancel()
		var unread error
		objects, err := e.manifest.objectsOf(reading, e.specInstalled(reading, name, spec, ""), func(err error) bool {
			unread = err
			return true
		})
		if err != nil { // an inline manifest that is no YAML
			return nil, err
		}
		return e.manifest.ownObjects(ctx, objects, unread)
	}
	return nil, nil
}

// ownRelease names the Helm release when this operator wrote its last
// revision.
func (h *HelmInstaller) ownRelease(ctx context.Context, name, namespace string) (string, error) {
	cfg, err := h.configFor(namespace)
	if err != nil {
		return "", fmt.Errorf("helm action config: %w", err)
	}
	last, err := cfg.Releases.Last(name)
	if goerrors.Is(err, driver.ErrReleaseNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("helm release %s: %w", name, err)
	}
	writer, err := h.revisionWriter(ctx, namespace, last)
	if err != nil {
		return "", fmt.Errorf("tell who wrote revision %d of the Helm release %s: %w", last.Version, name, err)
	}
	if writer == "" || writer != h.fieldManager {
		return "", nil
	}
	return fmt.Sprintf("the Helm release %s/%s", namespace, name), nil
}

// ownObjects names those of objects that this operator applied. unknown is what
// is not known already, or an object that could not be read. A Namespace is not
// named: another component can run in it, and an empty one does no harm.
func (m *ManifestApplier) ownObjects(
	ctx context.Context, objects []unstructured.Unstructured, unknown error,
) ([]string, error) {
	var left []string
	for i := range objects {
		if objects[i].GroupVersionKind().GroupKind() == corev1.SchemeGroupVersion.WithKind("Namespace").GroupKind() {
			continue
		}
		own, err := m.isOwn(ctx, &objects[i])
		if err != nil {
			return left, err // the cluster does not answer: not asked for each of them
		}
		if own {
			left = append(left, fmt.Sprintf("%s %s", objects[i].GetKind(), strings.TrimPrefix(client.ObjectKeyFromObject(&objects[i]).String(), "/")))
		}
	}
	return left, unknown
}

// isOwn tells whether obj is in the cluster and this operator applied it. The
// API server notes no manager for an apply that sets no field: an object with
// no manager at all is taken as the operator's.
func (m *ManifestApplier) isOwn(ctx context.Context, obj *unstructured.Unstructured) (bool, error) {
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(obj.GroupVersionKind())
	err := m.client.Get(ctx, client.ObjectKeyFromObject(obj), live)
	if errors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s %s: %w", obj.GetKind(), client.ObjectKeyFromObject(obj), err)
	}
	managers := live.GetManagedFields()
	for _, entry := range managers {
		if entry.Manager == FieldManager && entry.Operation == metav1.ManagedFieldsOperationApply {
			return true, nil
		}
	}
	return len(managers) == 0, nil
}
