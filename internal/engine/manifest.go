package engine

import (
	"bufio"
	"bytes"
	"context"
	goerrors "errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/egress"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ManifestApplier fetches YAML manifests from URLs and applies them via server-side apply.
type ManifestApplier struct {
	client     client.Client
	log        logr.Logger
	httpClient *http.Client
	egress     *egress.Source
	retries    retries
	kept       keptSources
}

func NewManifestApplier(c client.Client, log logr.Logger) *ManifestApplier {
	return &ManifestApplier{
		client:     c,
		log:        log,
		httpClient: &http.Client{Timeout: 2 * time.Minute},
		retries:    downloadRetries,
	}
}

// through sends the applier's downloads through the proxies of source.
func (m *ManifestApplier) through(source *egress.Source) {
	m.egress, m.httpClient.Transport = source, source.Transport()
}

// ObjectMutator changes objects of a manifest component before their
// server-side apply, knowing what the cluster has: a component hook folds
// ClusterConfig settings into them (VirtHook: the KubeVirt CR), so the
// settings and the manifest are one apply, by one field manager, and an
// apply of the manifest never drops them (spec R3).
type ObjectMutator interface {
	// Mutates tells whether Mutate changes obj, an object of the
	// component's manifests: only those are read from the cluster first.
	Mutates(obj *unstructured.Unstructured) bool
	// Mutate changes desired, the object about to be applied, from live,
	// the object in the cluster (nil: not there yet). spec is the component
	// being applied, its version resolved. The engine does not merge the
	// additive lists (additive_lists.go) of an object Mutate changes: Mutate
	// merges them, with MergeSharedList. It may run more than once for one
	// apply: on a conflict, with a fresh live object.
	Mutate(ctx context.Context, spec k4allv1alpha1.ComponentSpec, desired, live *unstructured.Unstructured) error
}

// Apply server-side applies the objects of the component's manifests, URL
// sources first, then inline manifests, each with the component's patches
// whose target it is folded in (patch_fold.go). mutator, if not nil, changes
// the objects it claims before their apply. It returns the patches whose
// target is in no manifest, for after the apply.
func (m *ManifestApplier) Apply(
	ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, mutator ObjectMutator,
) ([]k4allv1alpha1.ComponentPatch, error) {
	patches, _, err := m.applyObjects(ctx, name, spec, mutator, nil, nil)
	return patches, err
}

// applyObjects is Apply for the objects chosen accepts (OnlyObjects), all of
// them when it is nil. It also names the workloads among the objects it
// applied (workloadsOf), for the rollout that follows. before is asked with all
// of them first (BeforeApply).
func (m *ManifestApplier) applyObjects(
	ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, mutator ObjectMutator,
	chosen func(*unstructured.Unstructured) bool, before LookAhead,
) ([]k4allv1alpha1.ComponentPatch, []k4allv1alpha1.WorkloadReference, error) {
	urls := spec.Sources
	if len(urls) == 0 && spec.Source != "" {
		urls = []string{spec.Source}
	}

	if len(urls) == 0 && len(spec.InlineManifests) == 0 {
		// Its hook renders its objects (k4all-metadata).
		m.log.V(1).Info("no manifests to apply", "component", name)
		return spec.Patches, nil, nil
	}
	// The workloads among the objects applied, for the rollout that follows.
	var applied []unstructured.Unstructured
	patches := newPatchFolder(spec.Patches, m.client.Scheme())
	read := m.sourceReader(ctx, name, spec)
	if before != nil {
		if objects, err := m.applyWrites(spec, urls, read, chosen); err != nil {
			m.log.Info("what the apply would write cannot be read", "component", name, "error", err.Error())
		} else if err := before(ctx, spec, objects); err != nil {
			return nil, nil, err
		}
	}

	// Apply URL-sourced manifests first
	for _, url := range urls {
		m.log.Info("applying manifest", "component", name, "url", url)
		body, err := read(url)
		if err != nil {
			return nil, nil, fmt.Errorf("fetch %s: %w", url, err)
		}
		objects, err := decodeMultiDoc(body)
		if err != nil {
			return nil, nil, fmt.Errorf("fetch %s: %w", url, err)
		}

		for _, obj := range objects {
			if err := prepareObject(&obj, spec, patches); err != nil {
				return nil, nil, fmt.Errorf("%s %s/%s: %w", obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
			}
			if chosen != nil && !chosen(&obj) {
				continue
			}
			if err := m.serverSideApply(ctx, &obj, spec, mutator); err != nil {
				return nil, nil, fmt.Errorf("apply %s %s/%s: %w",
					obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
			}
			if isWorkload(&obj) {
				applied = append(applied, obj)
			}
		}
		// Not before: a source whose objects are refused may be what is
		// wrong, and the next try reads it again.
		m.kept.add(name, spec, url, body)
	}

	// Apply inline manifests (with retry, since CRDs from URL manifests may need time to register)
	for i, raw := range spec.InlineManifests {
		m.log.Info("applying inline manifest", "component", name, "index", i)
		objects, err := decodeMultiDoc([]byte(raw))
		if err != nil {
			return nil, nil, fmt.Errorf("decode inline manifest %d: %w", i, err)
		}

		for _, obj := range objects {
			if err := prepareObject(&obj, spec, patches); err != nil {
				return nil, nil, fmt.Errorf("inline %s %s/%s: %w", obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
			}
			if chosen != nil && !chosen(&obj) {
				continue
			}
			if err := m.serverSideApplyWithRetry(ctx, &obj, spec, mutator); err != nil {
				return nil, nil, fmt.Errorf("apply inline %s %s/%s: %w",
					obj.GetKind(), obj.GetNamespace(), obj.GetName(), err)
			}
			if isWorkload(&obj) {
				applied = append(applied, obj)
			}
		}
	}

	m.kept.forget(name)
	return patches.unfolded(), workloadsOf(applied, spec.Namespace), nil
}

// prepareObject fills in the component's namespace and folds the patches into
// obj, once: the inline manifests' apply is retried with the same object.
func prepareObject(obj *unstructured.Unstructured, spec k4allv1alpha1.ComponentSpec, patches *patchFolder) error {
	manifestNamespace := obj.GetNamespace()
	if spec.Namespace != "" && obj.GetNamespace() == "" && isNamespaced(*obj) {
		obj.SetNamespace(spec.Namespace)
	}
	return patches.fold(obj, manifestNamespace)
}

// sourceReader reads the sources of one apply: what the try before kept of
// them (keptSources), and each of the others once, also when it fails.
func (m *ManifestApplier) sourceReader(
	ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec,
) func(url string) ([]byte, error) {
	type answer struct {
		body []byte
		err  error
	}
	answers := map[string]answer{}
	return func(url string) ([]byte, error) {
		if body, kept := m.kept.get(name, spec, url); kept {
			return body, nil
		}
		a, asked := answers[url]
		if !asked {
			a.body, a.err = m.fetch(ctx, url)
			answers[url] = a
		}
		return a.body, a.err
	}
}

// applyWrites are the objects as applyObjects is about to write them, but for
// what its mutator changes. It folds the patches with a folder of its own: in
// the one of the apply a patch counts as folded once its object is written.
func (m *ManifestApplier) applyWrites(
	spec k4allv1alpha1.ComponentSpec, urls []string, read func(url string) ([]byte, error),
	chosen func(*unstructured.Unstructured) bool,
) ([]unstructured.Unstructured, error) {
	bodies := make([][]byte, 0, len(urls)+len(spec.InlineManifests))
	for _, url := range urls {
		body, err := read(url)
		if err != nil {
			return nil, fmt.Errorf("fetch %s: %w", url, err)
		}
		bodies = append(bodies, body)
	}
	for _, raw := range spec.InlineManifests {
		bodies = append(bodies, []byte(raw))
	}
	patches := newPatchFolder(spec.Patches, m.client.Scheme())
	var writes []unstructured.Unstructured
	for _, body := range bodies {
		objects, err := decodeMultiDoc(body)
		if err != nil {
			return nil, err
		}
		for _, obj := range objects {
			if err := prepareObject(&obj, spec, patches); err != nil {
				return nil, err
			}
			if chosen == nil || chosen(&obj) {
				writes = append(writes, obj)
			}
		}
	}
	return writes, nil
}

func (m *ManifestApplier) serverSideApplyWithRetry(
	ctx context.Context, obj *unstructured.Unstructured, spec k4allv1alpha1.ComponentSpec, mutator ObjectMutator,
) error {
	retryCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()

	for {
		err := m.serverSideApply(retryCtx, obj, spec, mutator)
		if err == nil {
			return nil
		}

		m.log.V(1).Info("retrying inline manifest apply", "kind", obj.GetKind(), "name", obj.GetName(), "error", err)

		select {
		case <-retryCtx.Done():
			return fmt.Errorf("timed out: %w", err)
		case <-ticker.C:
		}
	}
}

// ErrManifestsUnread is what an uninstall wraps that deleted nothing, because
// the manifests that say what to delete cannot be read.
var ErrManifestsUnread = goerrors.New("nothing deleted, as its manifests cannot be read")

// errSourceGone is what a manifest URL that has nothing behind it any more
// wraps: to ask again does not help.
var errSourceGone = goerrors.New("it is gone")

// Delete deletes what Apply wrote (objectsOf), last first. All manifests are
// read before the first deletion: without one of them nothing is deleted
// (ErrManifestsUnread), and the next try finds the component whole. A
// deletion that fails does not stop the others, and is in the error. An
// object that is gone, or whose kind is, needs none.
//
// neverWhole: no apply of the component ever came to its end. A source that
// is gone is why, most often: what the others have is deleted without it.
func (m *ManifestApplier) Delete(ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, neverWhole bool) error {
	var skip func(error) bool
	if neverWhole {
		skip = func(err error) bool {
			gone := goerrors.Is(err, errSourceGone)
			if gone {
				m.log.Info("a source of a component that was never installed is gone: deleting what the others have",
					"component", name, "error", err.Error())
			}
			return gone
		}
	}
	m.kept.forget(name)
	objects, err := m.objectsOf(ctx, spec, skip)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrManifestsUnread, err)
	}
	m.log.Info("deleting manifests", "component", name, "objects", len(objects))
	var failed []error
	for i := len(objects) - 1; i >= 0; i-- {
		obj := &objects[i]
		if err := m.client.Delete(ctx, obj); err != nil && !errors.IsNotFound(err) && !meta.IsNoMatchError(err) {
			failed = append(failed, fmt.Errorf("delete %s %s: %w", obj.GetKind(), client.ObjectKeyFromObject(obj), err))
		}
	}
	return goerrors.Join(failed...)
}

func (m *ManifestApplier) fetchAndDecode(ctx context.Context, url string) ([]unstructured.Unstructured, error) {
	body, err := m.fetch(ctx, url)
	if err != nil {
		return nil, err
	}
	return decodeMultiDoc(body)
}

// fetch reads what is at url, with the applier's retries. The error says
// which way it went when a proxy is set.
func (m *ManifestApplier) fetch(ctx context.Context, url string) (body []byte, err error) {
	err = m.retries.do(ctx, func() error {
		body, err = m.fetchOnce(ctx, url)
		return err
	})
	return body, m.egress.Explain(ctx, url, err)
}

func (m *ManifestApplier) fetchOnce(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
		return io.ReadAll(io.LimitReader(resp.Body, 50<<20))
	case http.StatusNotFound, http.StatusGone:
		return nil, fmt.Errorf("HTTP %d from %s: %w", resp.StatusCode, url, errSourceGone)
	default:
		return nil, newAnswerError(resp, url)
	}
}

func decodeMultiDoc(data []byte) ([]unstructured.Unstructured, error) {
	var result []unstructured.Unstructured
	reader := yaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(data)))

	for {
		doc, err := reader.Read()
		if err != nil {
			if err == io.EOF {
				break
			}
			return nil, err
		}

		doc = bytes.TrimSpace(doc)
		if len(doc) == 0 || string(doc) == "---" {
			continue
		}

		obj := &unstructured.Unstructured{}
		if err := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(doc), 4096).Decode(obj); err != nil {
			if err == io.EOF {
				continue
			}
			return nil, fmt.Errorf("decode YAML document: %w", err)
		}

		if obj.GetKind() == "" {
			continue
		}

		result = append(result, *obj)
	}
	return result, nil
}

func (m *ManifestApplier) serverSideApply(
	ctx context.Context, obj *unstructured.Unstructured, spec k4allv1alpha1.ComponentSpec, mutator ObjectMutator,
) error {
	obj.SetManagedFields(nil)
	if err := blockUninstallIfWorkloadsExist(obj); err != nil {
		return fmt.Errorf("%s %s: set spec.uninstallStrategy: %w", obj.GetKind(), obj.GetName(), err)
	}
	stripEmptyFields(obj)
	mutates := mutator != nil && mutator.Mutates(obj)
	if !mutates && len(additiveListsOf(obj)) == 0 {
		return m.apply(ctx, obj)
	}

	// Lists the admins add to (additive_lists.go), and the settings a hook
	// folds in, are merged with the object as read, in the one apply. The
	// apply is conditional on that resourceVersion: a change made in between
	// makes it fail with a conflict, and the merge starts again from a fresh
	// read.
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		desired := obj.DeepCopy()
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(obj.GroupVersionKind())
		switch err := m.client.Get(ctx, client.ObjectKeyFromObject(obj), live); {
		case errors.IsNotFound(err), meta.IsNoMatchError(err):
			live = nil // a fresh install: upstream's lists as they are
		case err != nil:
			return fmt.Errorf("read the live %s: %w", obj.GetKind(), err)
		default:
			desired.SetResourceVersion(live.GetResourceVersion())
		}
		if mutates {
			if err := mutator.Mutate(ctx, spec, desired, live); err != nil {
				return err
			}
		} else if err := KeepLiveEntries(desired, live); err != nil {
			return err
		}
		return m.apply(ctx, desired)
	})
}

// FieldManager is the field manager of every write of the operator: its
// server-side applies, and its creates, updates and patches through the
// manager's client (spec R3, §16.2). Consoles tell what k4all owns from it.
// The CRDs of a chart's crds/ have one of their own (chartCRDFieldManager).
const FieldManager = "k4all-operator"

// apply server-side applies obj as the k4all-operator, taking over the fields
// it sets from any other manager.
func (m *ManifestApplier) apply(ctx context.Context, obj *unstructured.Unstructured) error {
	return m.client.Apply(ctx, client.ApplyConfigurationFromUnstructured(obj),
		client.FieldOwner(FieldManager),
		client.ForceOwnership,
	)
}

// isNamespaced returns true for resources that are typically namespaced.
// For a fully correct check, we'd need a RESTMapper, but this heuristic
// covers the common cluster-scoped kinds.
func isNamespaced(obj unstructured.Unstructured) bool {
	kind := obj.GetKind()
	clusterScoped := map[string]bool{
		"Namespace":                      true,
		"Node":                           true,
		"PersistentVolume":               true,
		"ClusterRole":                    true,
		"ClusterRoleBinding":             true,
		"CustomResourceDefinition":       true,
		"MutatingWebhookConfiguration":   true,
		"ValidatingWebhookConfiguration": true,
		"APIService":                     true,
		"PriorityClass":                  true,
		"StorageClass":                   true,
		"CSIDriver":                      true,
		"CSINode":                        true,
		"VolumeAttachment":               true,
		"IngressClass":                   true,
	}
	return !clusterScoped[kind]
}

// WaitForResource polls until a resource exists or context is cancelled.
func WaitForResource(ctx context.Context, c client.Client, gvk, namespacedName types.NamespacedName, obj *unstructured.Unstructured) error {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			err := c.Get(ctx, namespacedName, obj)
			if err == nil {
				return nil
			}
			if !errors.IsNotFound(err) {
				return err
			}
		}
	}
}
