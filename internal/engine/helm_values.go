package engine

import (
	"encoding/json"
	"reflect"
)

// Helm v3.18 and later check a chart's values against its values.schema.json
// with a JSON-schema library that takes values as encoding/json decodes them:
// a list is a []interface{}, an object a map[string]interface{}, a leaf a
// bool, a string, a number (any of Go's int, uint and float types, or a
// json.Number) or nil. Any other Go type fails the check, whatever the
// schema says ("invalid jsonType []string"); Helm v3.17 marshalled the
// values to JSON first, so the operator's hooks built them with Go types
// ([]string, map[string]string) and went unnoticed until v0.7.0 moved to
// Helm v3.22 (gpillon/k4all-operator#90: Cilium's pool and devices).
// NormalizeHelmValues is the one step before every Helm install and
// upgrade, so no hook has to know.

// NormalizeHelmValues returns a copy of values in the types Helm's schema
// check takes, values itself left as it is:
//   - a slice or an array of any element type is a []interface{} (a nil
//     slice a nil []interface{}, so Helm still reads the key as set);
//   - a map with string keys is a map[string]interface{};
//   - a pointer or an interface is the value it points at, nil when nil;
//   - a value of a named bool, string or number type (type Mode string)
//     is the same value in its predeclared type;
//   - every other leaf stays as it is, with its type. No JSON round-trip:
//     an int stays an int, which a template renders as 1000000, where a
//     float64 renders as 1e+06.
//
// A map with other keys, a struct or a channel stays as it is, and Helm's
// check names it.
func NormalizeHelmValues(values map[string]interface{}) map[string]interface{} {
	if values == nil {
		return nil
	}
	return normalizeHelmMap(values)
}

func normalizeHelmMap(m map[string]interface{}) map[string]interface{} {
	if m == nil {
		return nil
	}
	out := make(map[string]interface{}, len(m))
	for k, v := range m {
		out[k] = normalizeHelmValue(v)
	}
	return out
}

func normalizeHelmValue(v interface{}) interface{} {
	switch t := v.(type) {
	case nil, bool, string, json.Number,
		int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return v
	case map[string]interface{}:
		return normalizeHelmMap(t)
	case []interface{}:
		if t == nil {
			return t
		}
		out := make([]interface{}, len(t))
		for i, e := range t {
			out[i] = normalizeHelmValue(e)
		}
		return out
	}
	return normalizeHelmReflect(reflect.ValueOf(v))
}

func normalizeHelmReflect(rv reflect.Value) interface{} {
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface:
		if rv.IsNil() {
			return nil
		}
		return normalizeHelmValue(rv.Elem().Interface())
	case reflect.Slice:
		if rv.IsNil() {
			return []interface{}(nil)
		}
		return normalizeHelmList(rv)
	case reflect.Array:
		return normalizeHelmList(rv)
	case reflect.Map:
		if rv.Type().Key().Kind() != reflect.String {
			return rv.Interface()
		}
		if rv.IsNil() {
			return map[string]interface{}(nil)
		}
		out := make(map[string]interface{}, rv.Len())
		for it := rv.MapRange(); it.Next(); {
			out[it.Key().String()] = normalizeHelmValue(it.Value().Interface())
		}
		return out
	case reflect.Bool:
		return rv.Bool()
	case reflect.String:
		return rv.String()
	case reflect.Int:
		return int(rv.Int())
	case reflect.Int8:
		return int8(rv.Int())
	case reflect.Int16:
		return int16(rv.Int())
	case reflect.Int32:
		return int32(rv.Int())
	case reflect.Int64:
		return rv.Int()
	case reflect.Uint:
		return uint(rv.Uint())
	case reflect.Uint8:
		return uint8(rv.Uint())
	case reflect.Uint16:
		return uint16(rv.Uint())
	case reflect.Uint32:
		return uint32(rv.Uint())
	case reflect.Uint64:
		return rv.Uint()
	case reflect.Float32:
		return float32(rv.Float())
	case reflect.Float64:
		return rv.Float()
	}
	return rv.Interface()
}

func normalizeHelmList(rv reflect.Value) []interface{} {
	out := make([]interface{}, rv.Len())
	for i := range out {
		out[i] = normalizeHelmValue(rv.Index(i).Interface())
	}
	return out
}
