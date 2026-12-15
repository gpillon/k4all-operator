package engine

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chartutil"
)

// Helm v3.22 checks the values against the chart's values.schema.json with
// a library that takes only JSON's Go types (gpillon/k4all-operator#90): the
// values the hooks build ([]string, map[string]string) fail the check, as
// Cilium's pool and devices did. These tests run a small chart whose schema
// has array and object types.

const probeSchema = `{
  "$schema": "http://json-schema.org/draft-07/schema#",
  "type": "object",
  "properties": {
    "devices": {"type": "array", "items": {"type": "string"}},
    "labels": {"type": "object", "additionalProperties": {"type": "string"}},
    "routes": {"type": "array", "items": {"type": "object", "additionalProperties": {"type": "string"}}},
    "ipam": {
      "type": "object",
      "properties": {
        "pool": {"type": ["array", "string"], "items": {"type": "string"}},
        "maskSize": {"type": "integer"}
      }
    },
    "memory": {"type": "integer"},
    "port": {"type": ["string", "integer"]},
    "ratio": {"type": "number"},
    "host": {"type": "string"},
    "enabled": {"type": "boolean"}
  }
}`

// The probe chart renders a list, a large int and a port, as Cilium's
// cilium-config renders its devices and pool.
const probeTemplate = `apiVersion: v1
kind: ConfigMap
metadata:
  name: probe
data:
  devices: {{ join " " .Values.devices | quote }}
  pool: {{ join " " .Values.ipam.pool | quote }}
  memory: {{ .Values.memory | quote }}
  port: {{ .Values.port | quote }}
  labels: {{ .Values.labels | toJson | quote }}
`

func probeChart(version string) *chart.Chart {
	return &chart.Chart{
		Metadata:  &chart.Metadata{APIVersion: chart.APIVersionV2, Name: "probe", Version: version},
		Schema:    []byte(probeSchema),
		Templates: []*chart.File{{Name: "templates/probe.yaml", Data: []byte(probeTemplate)}},
	}
}

// goTypedValues are values as the hooks build them: Go-typed lists and maps
// next to every scalar type.
func goTypedValues() map[string]interface{} {
	return map[string]interface{}{
		"devices": []string{"ovs-bridge", "eth1"},
		"labels":  map[string]string{"k4all-ingress": "traefik"},
		"routes":  []map[string]string{{"to": "198.51.100.0/24"}},
		"ipam": map[string]interface{}{
			"pool":     []string{"10.100.0.0/18"},
			"maskSize": 24,
		},
		"memory":  1000000,
		"port":    int32(6443),
		"ratio":   float32(0.5),
		"host":    "192.0.2.10",
		"enabled": true,
	}
}

func TestNormalizeHelmValues_HelmsSchemaCheckTakesTheGoTypedValues(t *testing.T) {
	ch := probeChart("1.0.0")
	typed := goTypedValues()

	err := chartutil.ValidateAgainstSchema(ch, typed)
	if err == nil {
		t.Fatal("Helm's schema check took Go-typed values: the test no longer shows the bug")
	}
	for _, refused := range []string{
		"'/devices': invalid jsonType []string",
		"'/labels': invalid jsonType map[string]string",
		"'/routes': invalid jsonType []map[string]string",
		"'/ipam/pool': invalid jsonType []string",
	} {
		if !strings.Contains(err.Error(), refused) {
			t.Errorf("the check before the step does not refuse %s:\n%v", refused, err)
		}
	}

	normalized := NormalizeHelmValues(typed)
	if err := chartutil.ValidateAgainstSchema(ch, normalized); err != nil {
		t.Fatalf("the normalized values fail Helm's schema check:\n%v", err)
	}

	want := map[string]interface{}{
		"devices": []interface{}{"ovs-bridge", "eth1"},
		"labels":  map[string]interface{}{"k4all-ingress": "traefik"},
		"routes":  []interface{}{map[string]interface{}{"to": "198.51.100.0/24"}},
		"ipam": map[string]interface{}{
			"pool":     []interface{}{"10.100.0.0/18"},
			"maskSize": 24,
		},
		"memory":  1000000,
		"port":    int32(6443),
		"ratio":   float32(0.5),
		"host":    "192.0.2.10",
		"enabled": true,
	}
	if !reflect.DeepEqual(normalized, want) {
		t.Errorf("normalized = %#v\nwant %#v", normalized, want)
	}
	// The scalars keep their Go types (DeepEqual above compares them too).
	for _, key := range []string{"memory", "port", "ratio", "host", "enabled"} {
		if got, was := reflect.TypeOf(normalized[key]), reflect.TypeOf(typed[key]); got != was {
			t.Errorf("%s is a %v after the step, was a %v", key, got, was)
		}
	}
	// typed itself is left as it is.
	if _, ok := typed["devices"].([]string); !ok {
		t.Errorf("the step changed its input: devices is a %T", typed["devices"])
	}
}

// Through the operator's own install and upgrade, on Helm's in-memory
// storage: both pass the chart's schema check with the hooks' Go types, and
// an int renders as an int.
func TestHelmInstallOrUpgrade_GoTypedValuesPassTheChartsSchema(t *testing.T) {
	h := helmWith(t)
	cfg := testConfig(t, h)
	spec := k4allv1alpha1.ComponentSpec{Type: k4allv1alpha1.ComponentTypeHelm, Namespace: "probe"}

	for i, version := range []string{"1.0.0", "1.0.1"} {
		spec.Version = version
		if err := h.installOrUpgrade(context.Background(), cfg, "probe", spec, probeChart(version), goTypedValues(), false); err != nil {
			t.Fatalf("step %d (chart %s): %v", i+1, version, err)
		}
		rel, err := cfg.Releases.Last("probe")
		if err != nil {
			t.Fatal(err)
		}
		if rel.Version != i+1 || rel.Chart.Metadata.Version != version {
			t.Fatalf("last revision %d runs chart %s, want revision %d with %s",
				rel.Version, rel.Chart.Metadata.Version, i+1, version)
		}
		for _, line := range []string{
			`devices: "ovs-bridge eth1"`,
			`pool: "10.100.0.0/18"`,
			`memory: "1000000"`,
			`port: "6443"`,
			`labels: "{\"k4all-ingress\":\"traefik\"}"`,
		} {
			if !strings.Contains(rel.Manifest, line) {
				t.Errorf("revision %d renders no %s:\n%s", rel.Version, line, rel.Manifest)
			}
		}
	}
}

type probeMode string

type probePort int32

func TestNormalizeHelmValues_EdgeCases(t *testing.T) {
	host := "192.0.2.10"
	enabled := false
	var noPointer *string
	var noList []string
	var noMap map[string]string
	in := map[string]interface{}{
		"nil":           nil,
		"emptyList":     []string{},
		"nilList":       noList,
		"nilMap":        noMap,
		"emptyMap":      map[string]string{},
		"array":         [2]int{1, 2},
		"pointer":       &host,
		"boolPointer":   &enabled,
		"nilPointer":    noPointer,
		"namedString":   probeMode("strict"),
		"namedNumber":   probePort(6443),
		"namedKeys":     map[probeMode]int{"a": 1},
		"intKeys":       map[int]string{1: "a"},
		"jsonNumber":    json.Number("1000000"),
		"float64":       1e6,
		"uint64":        uint64(1),
		"nested":        []interface{}{[]string{"a"}, map[string][]int{"b": {1}}},
		"alreadyJSON":   map[string]interface{}{"list": []interface{}{"x"}},
		"interfaceList": []interface{}{nil, true},
	}
	got := NormalizeHelmValues(in)

	want := map[string]interface{}{
		"nil":           nil,
		"emptyList":     []interface{}{},
		"nilList":       []interface{}(nil),
		"nilMap":        map[string]interface{}(nil),
		"emptyMap":      map[string]interface{}{},
		"array":         []interface{}{1, 2},
		"pointer":       "192.0.2.10",
		"boolPointer":   false,
		"nilPointer":    nil,
		"namedString":   "strict",
		"namedNumber":   int32(6443),
		"namedKeys":     map[string]interface{}{"a": 1},
		"intKeys":       map[int]string{1: "a"}, // not a JSON object: Helm's check names it
		"jsonNumber":    json.Number("1000000"),
		"float64":       1e6,
		"uint64":        uint64(1),
		"nested":        []interface{}{[]interface{}{"a"}, map[string]interface{}{"b": []interface{}{1}}},
		"alreadyJSON":   map[string]interface{}{"list": []interface{}{"x"}},
		"interfaceList": []interface{}{nil, true},
	}
	if !reflect.DeepEqual(got, want) {
		for k := range want {
			if !reflect.DeepEqual(got[k], want[k]) {
				t.Errorf("%s = %#v, want %#v", k, got[k], want[k])
			}
		}
	}
	// A nil list stays a list Helm reads as set (it does not fall back to
	// the chart's default), an empty list stays empty, not nil.
	if l, ok := got["emptyList"].([]interface{}); !ok || l == nil {
		t.Errorf("emptyList = %#v, want an empty, non-nil []interface{}", got["emptyList"])
	}
	if _, ok := got["nilList"].([]interface{}); !ok {
		t.Errorf("nilList = %#v, want a nil []interface{}", got["nilList"])
	}

	if NormalizeHelmValues(nil) != nil {
		t.Error("nil values are not nil after the step")
	}
	if got := NormalizeHelmValues(map[string]interface{}{}); got == nil || len(got) != 0 {
		t.Errorf("empty values = %#v, want an empty map", got)
	}
}

// A value whose list is shared with the caller is copied, not changed in
// place: the hooks keep their values.
func TestNormalizeHelmValues_LeavesItsInputAlone(t *testing.T) {
	inner := map[string]interface{}{"devices": []string{"eth1"}}
	list := []interface{}{map[string]string{"a": "b"}}
	in := map[string]interface{}{"inner": inner, "list": list}

	out := NormalizeHelmValues(in)
	out["inner"].(map[string]interface{})["devices"] = "changed"
	out["list"].([]interface{})[0] = "changed"

	if _, ok := inner["devices"].([]string); !ok {
		t.Errorf("inner devices = %#v, want the []string it was", inner["devices"])
	}
	if _, ok := list[0].(map[string]string); !ok {
		t.Errorf("list[0] = %#v, want the map[string]string it was", list[0])
	}
}

// selectorTemplate renders the chart's nodeSelector when it has one, as
// Velero's chart does for its server.
const selectorTemplate = `apiVersion: v1
kind: ConfigMap
metadata:
  name: selector
data:
  image: {{ .Values.image | quote }}
  {{- with .Values.nodeSelector }}
  nodeSelector: {{ toJson . | quote }}
  {{- end }}
`

// Each upgrade hands Helm the operator's values whole (no ReuseValues): a
// value the last apply set and this one does not is gone from the release,
// with no null to clear it (the velero hook's amd64 nodeSelector on a
// cluster that turned arm64-only).
func TestHelmInstallOrUpgrade_AValueNoLongerSetIsGone(t *testing.T) {
	h := helmWith(t)
	cfg := testConfig(t, h)
	spec := k4allv1alpha1.ComponentSpec{Type: k4allv1alpha1.ComponentTypeHelm, Namespace: "probe", Version: "1.0.0"}
	ch := &chart.Chart{
		Metadata:  &chart.Metadata{APIVersion: chart.APIVersionV2, Name: "selector", Version: "1.0.0"},
		Templates: []*chart.File{{Name: "templates/selector.yaml", Data: []byte(selectorTemplate)}},
	}
	for i, step := range []struct {
		values   map[string]interface{}
		selector bool
	}{
		{map[string]interface{}{"image": "velero", "nodeSelector": map[string]interface{}{"kubernetes.io/arch": "amd64"}}, true},
		{map[string]interface{}{"image": "velero"}, false},
	} {
		if err := h.installOrUpgrade(context.Background(), cfg, "selector", spec, ch, step.values, false); err != nil {
			t.Fatalf("step %d: %v", i+1, err)
		}
		rel, err := cfg.Releases.Last("selector")
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(rel.Manifest, "kubernetes.io/arch"); got != step.selector {
			t.Errorf("revision %d renders the amd64 selector %v, want %v:\n%s", rel.Version, got, step.selector, rel.Manifest)
		}
	}
}
