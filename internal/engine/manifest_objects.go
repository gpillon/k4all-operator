package engine

import (
	"context"
	"fmt"
	"runtime"
	"strings"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/egress"
)

// ManifestObjects lists the objects an apply of a manifest component writes,
// as ManifestApplier.Apply reads them: the objects of its sources (Sources,
// or Source) at its version, then those of its inline manifests, each
// namespaced object without a namespace in the component's namespace. For a
// hook that removes its component itself and deletes only some of them (a
// ManifestRemover). Any source or inline manifest that cannot be read fails
// the whole list (ErrManifestsUnread): a partial one must not pass for what
// the component has. The sources are read through the proxies of source.
func ManifestObjects(
	ctx context.Context, source *egress.Source, spec k4allv1alpha1.ComponentSpec,
) ([]unstructured.Unstructured, error) {
	m := NewManifestApplier(nil, logr.Discard())
	m.through(source)
	objects, err := m.objectsOf(ctx, spec, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrManifestsUnread, err)
	}
	return objects, nil
}

// objectsOf is ManifestObjects with the applier's client. A spec whose URLs
// are templated already stays as it is. A source whose error skip accepts is
// left out; nil accepts none.
func (m *ManifestApplier) objectsOf(
	ctx context.Context, spec k4allv1alpha1.ComponentSpec, skip func(error) bool,
) ([]unstructured.Unstructured, error) {
	urls := spec.Sources
	if len(urls) == 0 && spec.Source != "" {
		urls = []string{spec.Source}
	}
	// The URL templating of Engine.templateSpec, which runs before Apply.
	template := strings.NewReplacer("{{ version }}", spec.Version, "{{ arch }}", goArchToK8s(runtime.GOARCH))
	var objects []unstructured.Unstructured
	add := func(objs []unstructured.Unstructured) {
		for _, obj := range objs {
			if spec.Namespace != "" && obj.GetNamespace() == "" && isNamespaced(obj) {
				obj.SetNamespace(spec.Namespace)
			}
			objects = append(objects, obj)
		}
	}
	for _, url := range urls {
		url = template.Replace(url)
		objs, err := m.fetchAndDecode(ctx, url)
		if err != nil && skip != nil && skip(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("fetch %s: %w", url, err)
		}
		add(objs)
	}
	for i, raw := range spec.InlineManifests {
		objs, err := decodeMultiDoc([]byte(raw))
		if err != nil {
			return nil, fmt.Errorf("decode inline manifest %d: %w", i, err)
		}
		add(objs)
	}
	return objects, nil
}
