package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The image rule's memory (gpillon/k4all#121): which nodes the standard
// build proved, in which boot, and since when every node has run x86-64-v3
// while the drivers run the older build (the 10-minute hold). The operator
// restarts at every upgrade of its own and on a new leader: forgetting the
// proofs there would make every node of an older release unknown, flip the
// drivers to the older build and roll the plugins at each restart. So the
// memory is kept on the image set the RBD Driver names, a ConfigMap k4all
// owns, read back once by a new operator (loadMemory), and written when it
// changes (saveMemory, and with the image set itself in PreInstall).

const (
	// cephCSIMemoryAnnotation holds the memory on k4all's image set, as JSON
	// (cephCSIMemory).
	cephCSIMemoryAnnotation = "k4all.magesgate.com/cephcsi-memory"
	cephCSIMemoryVersion    = 1
	// cephCSIMemoryMaxNodes bounds the proofs kept: the newest ones, far
	// above the node count of a k4all cluster. About 100 bytes each.
	cephCSIMemoryMaxNodes = 256
)

// cephCSIProof is a node the standard build proved: the boot it ran in, and
// when it first proved it in that boot.
type cephCSIProof struct {
	Boot string    `json:"boot"`
	At   time.Time `json:"at"`
}

// cephCSIMemory is the memory as the annotation holds it.
type cephCSIMemory struct {
	V int `json:"v"`
	// StandardSince is the hold's start; absent when no hold runs.
	StandardSince *time.Time `json:"standardSince,omitempty"`
	// Proven are the proofs, by node name.
	Proven map[string]cephCSIProof `json:"proven,omitempty"`
}

// memory is the hook's memory, at most cephCSIMemoryMaxNodes proofs, the
// newest. The caller holds h.mu.
func (h *CephCSIDriversHook) memory() cephCSIMemory {
	m := cephCSIMemory{V: cephCSIMemoryVersion}
	if !h.standardSince.IsZero() {
		since := h.standardSince.UTC()
		m.StandardSince = &since
	}
	if len(h.proven) == 0 {
		return m
	}
	names := make([]string, 0, len(h.proven))
	for name := range h.proven {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		a, b := h.proven[names[i]], h.proven[names[j]]
		if !a.At.Equal(b.At) {
			return a.At.After(b.At)
		}
		return names[i] < names[j]
	})
	m.Proven = make(map[string]cephCSIProof, min(len(names), cephCSIMemoryMaxNodes))
	for _, name := range names[:min(len(names), cephCSIMemoryMaxNodes)] {
		m.Proven[name] = h.proven[name]
	}
	return m
}

// encode is the annotation's value; the same memory encodes the same.
func (m cephCSIMemory) encode() (string, error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("encode the cephcsi memory: %w", err)
	}
	return string(raw), nil
}

// decodeCephCSIMemory reads the annotation's value; it refuses another
// format version.
func decodeCephCSIMemory(value string) (cephCSIMemory, error) {
	var m cephCSIMemory
	if err := json.Unmarshal([]byte(value), &m); err != nil {
		return m, fmt.Errorf("decode the cephcsi memory: %w", err)
	}
	if m.V != cephCSIMemoryVersion {
		return cephCSIMemory{}, fmt.Errorf("cephcsi memory of format %d, this operator reads %d", m.V, cephCSIMemoryVersion)
	}
	return m, nil
}

// loadMemory reads the memory, once, from k4all's image set in namespace
// that the RBD Driver names; without one (a restart between the image set's
// write and the drivers' apply), from the newest of k4all's image sets. A
// memory it cannot read is left: the rule starts without it, as on a
// cluster that never had one. The caller holds h.mu.
func (h *CephCSIDriversHook) loadMemory(ctx context.Context, namespace string) error {
	if h.loaded {
		return nil
	}
	sets := &corev1.ConfigMapList{}
	if err := h.client.List(ctx, sets, client.InNamespace(namespace),
		client.MatchingLabels{cephCSIImageSetLabel: "true"}); err != nil {
		return fmt.Errorf("list the image sets of %s: %w", namespace, err)
	}
	named, err := h.namedImageSet(ctx, namespace)
	if err != nil {
		return err
	}
	var from *corev1.ConfigMap
	for i := range sets.Items {
		set := &sets.Items[i]
		if _, ok := set.Annotations[cephCSIMemoryAnnotation]; !ok {
			continue
		}
		switch {
		case set.Name == named:
			from = set
		case from != nil && from.Name == named:
		case from == nil || set.CreationTimestamp.After(from.CreationTimestamp.Time):
			from = set
		}
	}
	h.loaded = true
	if from == nil {
		return nil
	}
	m, err := decodeCephCSIMemory(from.Annotations[cephCSIMemoryAnnotation])
	if err != nil {
		h.log.Error(err, "starting without the cephcsi memory", "imageSet", from.Name)
		return nil
	}
	if m.StandardSince != nil {
		h.standardSince = *m.StandardSince
	}
	h.proven = m.Proven
	h.log.Info("cephcsi memory read", "imageSet", from.Name, "proven", len(m.Proven), "standardSince", m.StandardSince)
	return nil
}

// namedImageSet is the image set the RBD Driver names; empty without a
// Driver, or its API.
func (h *CephCSIDriversHook) namedImageSet(ctx context.Context, namespace string) (string, error) {
	driver := &unstructured.Unstructured{}
	driver.SetAPIVersion(csiDriverAPIVersion)
	driver.SetKind(csiDriverKind)
	err := h.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: cephRBDDriver}, driver)
	switch {
	case err == nil:
		name, _, _ := unstructured.NestedString(driver.Object, "spec", "imageSet", "name")
		return name, nil
	case kindNotServed(err):
		return "", nil
	}
	return "", fmt.Errorf("get Driver %s/%s: %w", namespace, cephRBDDriver, err)
}

// saveMemory writes the memory on k4all's image set the RBD Driver named at
// the last read, when it differs from what the set holds; nothing while the
// Driver names none of k4all's.
func (h *CephCSIDriversHook) saveMemory(ctx context.Context, namespace string) error {
	h.mu.Lock()
	name, memory := h.driverSet, h.memory()
	h.mu.Unlock()
	if !isCephCSIImageSet(name) {
		return nil
	}
	want, err := memory.encode()
	if err != nil {
		return err
	}
	set := &corev1.ConfigMap{}
	err = h.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, set)
	switch {
	case apierrors.IsNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("get the image set %s/%s: %w", namespace, name, err)
	case set.Annotations[cephCSIMemoryAnnotation] == want:
		return nil
	}
	return h.applyImageSet(ctx, namespace, name, set.Data[cephCSIPluginKey])
}

// isCephCSIImageSet tells whether name is one of k4all's image sets.
func isCephCSIImageSet(name string) bool {
	return strings.HasPrefix(name, cephCSIImageSetPrefix)
}
