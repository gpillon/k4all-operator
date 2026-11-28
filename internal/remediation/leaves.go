package remediation

import (
	"encoding/json"
	"math"
	"reflect"
	"sort"
	"strings"
)

// A part of an object ({"spec": {...}}), as a record's saved and set keep
// it, is a tree of leaves: the values compare-and-restore looks at one by
// one. In set, null is a leaf k4all removes; a leaf saved lacks was absent.

// leaf is one value of a part, at its path. present false: absent (null
// in set, removed).
type leaf struct {
	path    []string
	value   interface{}
	present bool
}

// leaves are the leaves of part, by path: a map with keys is walked into;
// anything else, an empty map included, is a leaf.
func leaves(part map[string]interface{}) []leaf {
	var out []leaf
	var walk func(prefix []string, m map[string]interface{})
	walk = func(prefix []string, m map[string]interface{}) {
		for k, v := range m {
			path := append(append([]string(nil), prefix...), k)
			if sub, ok := v.(map[string]interface{}); ok && len(sub) > 0 {
				walk(path, sub)
				continue
			}
			out = append(out, leaf{path: path, value: v, present: v != nil})
		}
	}
	walk(nil, part)
	sort.Slice(out, func(i, j int) bool { return strings.Join(out[i].path, ".") < strings.Join(out[j].path, ".") })
	return out
}

// get is the value at path in obj.
func get(obj map[string]interface{}, path []string) (interface{}, bool) {
	var cur interface{} = obj
	for _, k := range path {
		m, ok := cur.(map[string]interface{})
		if !ok {
			return nil, false
		}
		if cur, ok = m[k]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// put sets path in obj to value, making the maps on the way.
func put(obj map[string]interface{}, path []string, value interface{}) {
	m := obj
	for _, k := range path[:len(path)-1] {
		sub, ok := m[k].(map[string]interface{})
		if !ok {
			sub = map[string]interface{}{}
			m[k] = sub
		}
		m = sub
	}
	m[path[len(path)-1]] = value
}

// normalize is v as an unstructured object holds it: a deep copy with
// integral numbers as int64 and the others as float64, whatever decoded it
// (the catalog's YAML gives float64, the API server int64).
func normalize(v interface{}) interface{} {
	switch x := v.(type) {
	case map[string]interface{}:
		out := make(map[string]interface{}, len(x))
		for k, e := range x {
			out[k] = normalize(e)
		}
		return out
	case []interface{}:
		out := make([]interface{}, len(x))
		for i, e := range x {
			out[i] = normalize(e)
		}
		return out
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1<<53 {
			return int64(x)
		}
		return x
	case float32:
		return normalize(float64(x))
	case int:
		return int64(x)
	case int32:
		return int64(x)
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		f, _ := x.Float64()
		return f
	}
	return v
}

func normalizeMap(m map[string]interface{}) map[string]interface{} {
	if m == nil {
		return map[string]interface{}{}
	}
	return normalize(m).(map[string]interface{})
}

func equal(a, b interface{}) bool { return reflect.DeepEqual(normalize(a), normalize(b)) }

// savedOf is what the leaves of set are in live now: the record's saved. A
// leaf live lacks is left out (it was absent).
func savedOf(live, set map[string]interface{}) map[string]interface{} {
	saved := map[string]interface{}{}
	for _, l := range leaves(set) {
		if v, ok := get(live, l.path); ok && v != nil {
			put(saved, l.path, normalize(v))
		}
	}
	return saved
}

// restorePatch is the compare-and-restore of a record on live, as a merge
// patch: each leaf of set that still has k4all's value gets saved's back, or
// is removed when saved lacks it; a map left empty that saved lacks goes too.
// kept are the leaves someone changed since k4all set them: left alone.
func restorePatch(live, set, saved map[string]interface{}) (patch map[string]interface{}, restored, kept []leaf) {
	patch = map[string]interface{}{}
	for _, l := range leaves(set) {
		cur, ok := get(live, l.path)
		ok = ok && cur != nil
		mine := (l.present && ok && equal(cur, l.value)) || (!l.present && !ok)
		if !mine {
			kept = append(kept, l)
			continue
		}
		back, had := get(saved, l.path)
		had = had && back != nil
		put(patch, l.path, normalize(back))
		restored = append(restored, leaf{path: l.path, value: normalize(back), present: had})
	}
	after := normalizeMap(live)
	mergeApply(after, patch)
	for _, l := range restored {
		for depth := len(l.path) - 1; depth > 0; depth-- {
			parent := l.path[:depth]
			v, ok := get(after, parent)
			m, isMap := v.(map[string]interface{})
			if !ok || !isMap || len(m) > 0 {
				break
			}
			if _, inSaved := get(saved, parent); inSaved {
				break
			}
			put(patch, parent, nil)
			mergeApply(after, patch)
		}
	}
	return patch, restored, kept
}

// mergeApply applies a JSON merge patch (RFC 7386) to target.
func mergeApply(target, patch map[string]interface{}) {
	for k, v := range patch {
		if v == nil {
			delete(target, k)
			continue
		}
		sub, isMap := v.(map[string]interface{})
		cur, curMap := target[k].(map[string]interface{})
		if isMap && curMap {
			mergeApply(cur, sub)
			continue
		}
		if isMap {
			fresh := map[string]interface{}{}
			mergeApply(fresh, sub)
			target[k] = fresh
			continue
		}
		target[k] = v
	}
}

// describeLeaves says what leaves are, as Describe does.
func describeLeaves(ls []leaf) string {
	out := make([]string, 0, len(ls))
	for _, l := range ls {
		out = append(out, l.String())
	}
	return strings.Join(out, ", ")
}
