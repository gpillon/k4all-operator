package engine

import (
	"reflect"
	"sync"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

const (
	// keptSourceAge is how long a source is kept: a component that stays
	// Failed sees within that time what changed behind its URLs.
	keptSourceAge = 15 * time.Minute
	// keptSourcesSize bounds what is kept for all components: the operator
	// has 256Mi. What does not fit is read again.
	keptSourcesSize = 32 << 20
)

// keptSources holds the sources that the failed apply of a component read
// well, so that its next try does not depend on all of them being served
// again. They are for one spec, the version in it: another one, an apply that
// worked and a force-resync read everything anew.
type keptSources struct {
	mu         sync.Mutex
	components map[string]keptComponent
}

type keptComponent struct {
	spec    *k4allv1alpha1.ComponentSpec
	sources map[string]keptSource // by URL
}

type keptSource struct {
	body []byte
	read time.Time
}

// get returns what is kept of a source for the apply of spec.
func (k *keptSources) get(component string, spec k4allv1alpha1.ComponentSpec, url string) (body []byte, ok bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	source, ok := k.of(component, spec).sources[url]
	return source.body, ok
}

// add keeps a source, unless it is kept already: its age counts from when it
// was read.
func (k *keptSources) add(component string, spec k4allv1alpha1.ComponentSpec, url string, body []byte) {
	k.mu.Lock()
	defer k.mu.Unlock()
	kept := k.of(component, spec)
	size := len(body)
	for _, other := range k.components {
		for _, source := range other.sources {
			size += len(source.body)
		}
	}
	if _, ok := kept.sources[url]; ok || size > keptSourcesSize {
		return
	}
	if kept.sources == nil {
		kept = keptComponent{spec: spec.DeepCopy(), sources: map[string]keptSource{}}
		if k.components == nil {
			k.components = map[string]keptComponent{}
		}
		k.components[component] = kept
	}
	kept.sources[url] = keptSource{body: body, read: time.Now()}
}

// of returns what is kept for the component's spec. It drops what is too old,
// of all components, and what was read for another spec of this one.
func (k *keptSources) of(component string, spec k4allv1alpha1.ComponentSpec) keptComponent {
	for name, kept := range k.components {
		for url, source := range kept.sources {
			if time.Since(source.read) >= keptSourceAge {
				delete(kept.sources, url)
			}
		}
		if len(kept.sources) == 0 || name == component && !reflect.DeepEqual(*kept.spec, spec) {
			delete(k.components, name)
		}
	}
	return k.components[component]
}

// forget drops what is kept for a component.
func (k *keptSources) forget(component string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.components, component)
}

// forgetAll drops everything.
func (k *keptSources) forgetAll() {
	k.mu.Lock()
	defer k.mu.Unlock()
	clear(k.components)
}
