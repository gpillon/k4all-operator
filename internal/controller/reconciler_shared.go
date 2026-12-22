package controller

// What the reconcilers share: the watches of kinds served late, the clock
// and the reader past the cache.

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// lateWatch starts the watches of kinds the cluster may serve only after
// the operator started: nmstate's and Multus's come with a feature,
// KubeVirt's when it is installed, or never. Each kind's watches start
// once, when the cluster serves it.
type lateWatch struct {
	ctrl   controller.Controller
	cache  cache.Cache
	mapper meta.RESTMapper

	mu      sync.Mutex
	watched map[schema.GroupVersionKind]bool
}

// set gives the watch its controller, and the manager's cache and mapper.
func (w *lateWatch) set(c controller.Controller, informers cache.Cache, mapper meta.RESTMapper) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.ctrl, w.cache, w.mapper = c, informers, mapper
}

// running tells whether the watch has a controller: a reconciler the tests
// run without a manager has none, and nothing to watch with.
func (w *lateWatch) running() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ctrl != nil
}

// started tells whether the watches of every kind of gvks run.
func (w *lateWatch) started(gvks ...schema.GroupVersionKind) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, gvk := range gvks {
		if !w.watched[gvk] {
			return false
		}
	}
	return true
}

// start starts the watches of each kind of gvks the cluster serves now and
// that is not watched yet; sources makes them, from the cache and the kind.
// It tells whether every kind is watched. A kind whose watches do not all
// start is tried again at the next call, and its error returned.
func (w *lateWatch) start(sources func(cache.Cache, schema.GroupVersionKind) []source.Source,
	gvks ...schema.GroupVersionKind) (bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ctrl == nil {
		return false, nil
	}
	if w.watched == nil {
		w.watched = map[schema.GroupVersionKind]bool{}
	}
	all := true
	var errs []error
	for _, gvk := range gvks {
		if w.watched[gvk] {
			continue
		}
		served, err := kindServed(w.mapper, gvk)
		if err != nil || !served {
			all = false
			errs = append(errs, err)
			continue
		}
		for _, src := range sources(w.cache, gvk) {
			if err = w.ctrl.Watch(src); err != nil {
				break
			}
		}
		if err != nil {
			all = false
			errs = append(errs, fmt.Errorf("watch %s: %w", gvk.Kind, err))
			continue
		}
		w.watched[gvk] = true
	}
	return all, errors.Join(errs...)
}

// kindServed tells whether the cluster serves a kind now.
func kindServed(mapper meta.RESTMapper, gvk schema.GroupVersionKind) (bool, error) {
	if mapper == nil {
		return false, nil
	}
	if _, err := mapper.RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
		if meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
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
