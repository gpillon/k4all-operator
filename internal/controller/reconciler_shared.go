package controller

// What the reconcilers share: the watches of kinds served late, the clock
// and the reader past the cache.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// lateWatch keeps the watches of kinds the cluster may serve only after the
// operator started, and may stop serving: nmstate's and Multus's come and go
// with a feature, KubeVirt's when it is installed, or never. Each kind has a
// CustomResourceDefinition. Its watches start when the cluster serves it, end
// when its CustomResourceDefinition is gone, and start again when it is back.
//
// Every CustomResourceDefinition is in the cache for it, with its metadata only.
type lateWatch struct {
	ctrl   controller.Controller
	cache  cache.Cache
	mapper meta.RESTMapper

	mu      sync.Mutex
	watched map[schema.GroupVersionKind]lateKind
}

// lateKind is a kind that is watched: its CustomResourceDefinition, and the
// informer of the cache its handlers are on. The reconcilers share the cache,
// so another one may have stopped the informer.
type lateKind struct {
	crd      string
	informer cache.Informer
}

// set gives the watch its controller, and the manager's cache and mapper.
// The deletion of the CustomResourceDefinition of a watched kind asks for
// requests: the reconcile calls start, which ends the kind's watches.
func (w *lateWatch) set(c controller.Controller, informers cache.Cache, mapper meta.RESTMapper,
	requests func(context.Context) []reconcile.Request) error {
	w.mu.Lock()
	w.ctrl, w.cache, w.mapper = c, informers, mapper
	w.mu.Unlock()
	return c.Watch(source.Kind(informers, newCRDMetadata(),
		handler.TypedEnqueueRequestsFromMapFunc(func(ctx context.Context, _ *metav1.PartialObjectMetadata) []reconcile.Request {
			return requests(ctx)
		}),
		predicate.TypedFuncs[*metav1.PartialObjectMetadata]{
			CreateFunc: func(event.TypedCreateEvent[*metav1.PartialObjectMetadata]) bool { return false },
			UpdateFunc: func(event.TypedUpdateEvent[*metav1.PartialObjectMetadata]) bool { return false },
			DeleteFunc: func(e event.TypedDeleteEvent[*metav1.PartialObjectMetadata]) bool {
				return w.watchesKindOf(e.Object.GetName())
			},
			GenericFunc: func(event.TypedGenericEvent[*metav1.PartialObjectMetadata]) bool { return false },
		}))
}

// running tells whether the watch has a controller: a reconciler the tests
// run without a manager has none, and nothing to watch with.
func (w *lateWatch) running() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ctrl != nil
}

// started tells whether the watches of every kind of gvks run, as the last
// start left them.
func (w *lateWatch) started(gvks ...schema.GroupVersionKind) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, gvk := range gvks {
		if _, ok := w.watched[gvk]; !ok {
			return false
		}
	}
	return true
}

// read runs fn, which reads objects of a kind from the cache, and tells
// whether it did: not while the kind is not watched, or the cache does not
// have its first list yet. Asked then, the cache waits for that list, without
// end when the kind goes before it: a reconcile that waits cannot end the
// watches. Nor do they end while fn runs, which would make a new informer.
// Without a controller the reader is not the cache, and fn always runs.
func (w *lateWatch) read(gvk schema.GroupVersionKind, fn func() error) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ctrl != nil {
		kind, ok := w.watched[gvk]
		if !ok || kind.informer.IsStopped() || !kind.informer.HasSynced() {
			return false, nil
		}
	}
	return true, fn()
}

// watchesKindOf tells whether the kind of a CustomResourceDefinition is
// watched.
func (w *lateWatch) watchesKindOf(crd string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, kind := range w.watched {
		if kind.crd == crd {
			return true
		}
	}
	return false
}

// start makes the watches of each kind of gvks what the cluster serves now:
// it ends those of a kind that is gone, and starts those of a kind that is
// served and not watched; sources makes them, from the cache and the kind.
// It tells whether every kind is watched. A kind whose watches do not all
// start is tried again at the next call, and its error returned.
//
// The informer of a kind that is gone is removed here, in the reconcile, and
// not when the event comes: a reconcile that reads the kind from the cache at
// that moment would make a new informer, and wait for it for ever.
func (w *lateWatch) start(ctx context.Context, sources func(cache.Cache, schema.GroupVersionKind) []source.Source,
	gvks ...schema.GroupVersionKind) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ctrl == nil {
		return false, nil
	}
	if w.watched == nil {
		w.watched = map[schema.GroupVersionKind]lateKind{}
	}
	all := true
	var errs []error
	for _, gvk := range gvks {
		if err := w.startKind(ctx, sources, gvk); err != nil {
			all = false
			errs = append(errs, fmt.Errorf("watch %s: %w", gvk.Kind, err))
			continue
		}
		if _, ok := w.watched[gvk]; !ok {
			all = false
		}
	}
	return all, errors.Join(errs...)
}

// startKind is start for one kind.
func (w *lateWatch) startKind(ctx context.Context, sources func(cache.Cache, schema.GroupVersionKind) []source.Source,
	gvk schema.GroupVersionKind) error {
	obj := newKind(gvk)
	kind, watched := w.watched[gvk]
	if watched {
		there, err := w.crdThere(ctx, kind.crd)
		switch {
		case err != nil:
			return err
		case there && !kind.informer.IsStopped():
			return nil
		case !there:
			if err := w.cache.RemoveInformer(ctx, obj); err != nil {
				return err
			}
		}
		delete(w.watched, gvk)
		if !there {
			return nil
		}
	}
	crd, err := kindServed(w.mapper, gvk)
	if err != nil || crd == "" {
		return err
	}
	// The mapper remembers a kind that is gone.
	if there, err := w.crdThere(ctx, crd); err != nil || !there {
		return err
	}
	informer, err := w.cache.GetInformer(ctx, obj, cache.BlockUntilSynced(false))
	if err != nil {
		return err
	}
	for _, src := range sources(w.cache, gvk) {
		if err := w.ctrl.Watch(src); err != nil {
			return err
		}
	}
	w.watched[gvk] = lateKind{crd: crd, informer: informer}
	return nil
}

// crdThere tells whether the cluster has a CustomResourceDefinition, from the
// cache.
func (w *lateWatch) crdThere(ctx context.Context, name string) (bool, error) {
	err := w.cache.Get(ctx, client.ObjectKey{Name: name}, newCRDMetadata())
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

// newKind is an empty object of a kind, as the cache keeps the late kinds.
func newKind(gvk schema.GroupVersionKind) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	return obj
}

// newCRDMetadata is an empty CustomResourceDefinition of which only the
// metadata is read and kept.
func newCRDMetadata() *metav1.PartialObjectMetadata {
	crd := &metav1.PartialObjectMetadata{}
	crd.SetGroupVersionKind(schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"})
	return crd
}

// kindServed is the name of the CustomResourceDefinition of a kind the
// cluster serves, "" when it does not serve it. A mapper that found a kind
// once says so for ever.
func kindServed(mapper meta.RESTMapper, gvk schema.GroupVersionKind) (string, error) {
	if mapper == nil {
		return "", nil
	}
	mapping, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if err != nil {
		if meta.IsNoMatchError(err) {
			return "", nil
		}
		return "", err
	}
	return mapping.Resource.GroupResource().String(), nil
}

// clockNow is a reconciler's time: its Now, which the tests set, or the
// clock's.
func clockNow(now func() time.Time) time.Time {
	if now != nil {
		return now()
	}
	return time.Now()
}

// uncached is a reconciler's reader past the cache: its APIReader, or its
// client when it has none (the tests).
func uncached(api client.Reader, c client.Client) client.Reader {
	if api != nil {
		return api
	}
	return c
}
