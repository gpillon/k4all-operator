package crdcompat

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

// The fixtures change the CRDs of v0.6.1, the release v0.7.0 compares with.
const fixtureRelease = "v0.6.1"

const (
	clusterConfigs   = "clusterconfigs.k4all.magesgate.com"
	clusterUpgrades  = "clusterupgrades.k4all.magesgate.com"
	releaseManifests = "releasemanifests.k4all.magesgate.com"
)

// fixture is a set of CRDs as JSON objects, changed field by field.
type fixture struct {
	t    *testing.T
	crds []map[string]any
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	crds, err := CRDsAt(root, fixtureRelease, "config/crd/bases")
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t}
	for _, crd := range crds {
		raw, err := json.Marshal(crd)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		f.crds = append(f.crds, m)
	}
	return f
}

func (f *fixture) CRDs() []apiextensionsv1.CustomResourceDefinition {
	f.t.Helper()
	crds := make([]apiextensionsv1.CustomResourceDefinition, 0, len(f.crds))
	for _, m := range f.crds {
		raw, err := json.Marshal(m)
		if err != nil {
			f.t.Fatal(err)
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := json.Unmarshal(raw, &crd); err != nil {
			f.t.Fatal(err)
		}
		crds = append(crds, crd)
	}
	return crds
}

func (f *fixture) crd(name string) map[string]any {
	f.t.Helper()
	for _, m := range f.crds {
		if m["metadata"].(map[string]any)["name"] == name {
			return m
		}
	}
	f.t.Fatalf("no CRD %s", name)
	return nil
}

// versions are the CRD's versions.
func (f *fixture) versions(crd string) []any {
	return f.crd(crd)["spec"].(map[string]any)["versions"].([]any)
}

var pathPart = regexp.MustCompile(`\.([^.\[{]+)|\[\*\]|\{\*\}`)

// schema is the schema of the first version at path: .a.b, [*] for list
// items, {*} for map values.
func (f *fixture) schema(crd, path string) map[string]any {
	f.t.Helper()
	s := f.versions(crd)[0].(map[string]any)["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)
	for _, part := range pathPart.FindAllStringSubmatch(path, -1) {
		var next any
		switch part[0] {
		case "[*]":
			next = s["items"]
		case "{*}":
			next = s["additionalProperties"]
		default:
			props, _ := s["properties"].(map[string]any)
			next = props[part[1]]
		}
		m, ok := next.(map[string]any)
		if !ok {
			f.t.Fatalf("%s: no schema at %s of %s", crd, part[0], path)
		}
		s = m
	}
	return s
}

// set sets keywords (name, value, ...) of the schema at path.
func (f *fixture) set(crd, path string, kv ...any) *fixture {
	s := f.schema(crd, path)
	for i := 0; i < len(kv); i += 2 {
		s[kv[i].(string)] = kv[i+1]
	}
	return f
}

// field adds the field name, of the schema given, to the object at path.
func (f *fixture) field(crd, path, name string, schema map[string]any) {
	f.t.Helper()
	s := f.schema(crd, path)
	props, _ := s["properties"].(map[string]any)
	if props == nil {
		props = map[string]any{}
		s["properties"] = props
	}
	if _, ok := props[name]; ok {
		f.t.Fatalf("%s %s already has %s", crd, path, name)
	}
	props[name] = schema
}

func (f *fixture) drop(crd, path, name string) *fixture {
	delete(f.schema(crd, path)["properties"].(map[string]any), name)
	return f
}

func str() map[string]any     { return map[string]any{"type": "string"} }
func boolean() map[string]any { return map[string]any{"type": "boolean"} }

func object(props map[string]any, kv ...any) map[string]any {
	o := map[string]any{"type": "object", "properties": props}
	for i := 0; i < len(kv); i += 2 {
		o[kv[i].(string)] = kv[i+1]
	}
	return o
}

func list(items map[string]any) map[string]any {
	return map[string]any{"type": "array", "items": items}
}

func vals(v ...string) []any {
	out := make([]any, len(v))
	for i, s := range v {
		out[i] = s
	}
	return out
}

func rule(r string) []any { return []any{map[string]any{"rule": r, "message": "a rule"}} }

func reasons(vs []Violation) string {
	out := make([]string, len(vs))
	for i, v := range vs {
		out[i] = v.String()
	}
	return strings.Join(out, "\n")
}

func TestCompare_TheSameCRDsAreAdditive(t *testing.T) {
	f := newFixture(t)
	if vs := Compare(f.CRDs(), f.CRDs()); len(vs) != 0 {
		t.Fatalf("violations:\n%s", reasons(vs))
	}
}

// Acceptance: a removed field fails.
func TestCompare_ARemovedFieldFails(t *testing.T) {
	f := newFixture(t)
	prev := f.CRDs()
	next := f.drop(clusterConfigs, ".spec.features.rook", "smallCluster").CRDs()
	vs := Compare(prev, next)
	if len(vs) != 1 || vs[0].Path != ".spec.features.rook.smallCluster" || vs[0].Reason != "the field is removed" {
		t.Fatalf("violations:\n%s", reasons(vs))
	}
}

// Acceptance: a tighter pattern of an existing field fails.
func TestCompare_ATighterPatternFails(t *testing.T) {
	f := newFixture(t)
	prev := f.CRDs()
	// targetRelease no longer takes a prerelease (v2.7.2-rc.1).
	next := f.set(clusterUpgrades, ".spec.targetRelease", "pattern", `^(v[0-9]+\.[0-9]+\.[0-9]+)?$`).CRDs()
	vs := Compare(prev, next)
	if len(vs) != 1 || vs[0].Path != ".spec.targetRelease" || !strings.Contains(vs[0].Reason, "the pattern") {
		t.Fatalf("violations:\n%s", reasons(vs))
	}
}

// Acceptance: the CRD changes of v0.7.0 (k4all v2.7.2 spec §3.2), in the
// shapes approved, are additive.
func TestCompare_TheV070AdditionsAreAdditive(t *testing.T) {
	f := newFixture(t)
	prev := f.CRDs()

	// Upgrade readiness: remediations, approvals, blockers, readiness.
	f.field(clusterConfigs, ".spec", "upgrades", object(map[string]any{
		"remediations": map[string]any{"type": "object", "additionalProperties": object(map[string]any{
			"mode": map[string]any{"type": "string", "enum": vals("Ask", "Auto", "Off")},
		})},
	}))
	f.field(clusterUpgrades, ".spec", "approvals", list(object(map[string]any{
		"node": str(), "remediation": str(),
	}, "required", vals("node", "remediation"))))
	f.field(clusterUpgrades, ".spec.drain", "confirmDisruptions", boolean())
	f.field(clusterUpgrades, ".status", "readiness", object(map[string]any{"ready": boolean(), "message": str()}))
	f.field(clusterUpgrades, ".status.nodes[*]", "blockers", list(object(map[string]any{
		"kind": str(), "name": str(), "message": str(),
	}, "required", vals("kind", "name"))))
	f.field(clusterUpgrades, ".status", "remediations", list(object(map[string]any{"name": str(), "phase": str()})))
	reason := f.schema(clusterUpgrades, ".status.nodes[*].reason")
	reason["enum"] = append(reason["enum"].([]any), vals("DrainBlocked", "WaitingForApproval", "Remediating",
		"Restoring", "RestoreFailed")...)

	// NFS StorageClasses: the server and share of a class never change.
	f.field(clusterConfigs, ".spec.features", "nfs", object(map[string]any{
		"enabled": boolean(),
		"classes": map[string]any{
			"type": "array", "x-kubernetes-list-type": "map", "x-kubernetes-list-map-keys": vals("name"),
			"items": object(map[string]any{
				"name": str(), "server": str(), "share": str(),
				"mountOptions": list(str()),
			}, "required", vals("name", "server", "share"),
				"x-kubernetes-validations", rule("self.server == oldSelf.server && self.share == oldSelf.share")),
		},
	}))
	f.field(clusterConfigs, ".spec", "storage", object(map[string]any{"defaultClass": str()}))
	f.field(clusterConfigs, ".status.features", "nfs", object(map[string]any{"ready": boolean(), "message": str()}))

	// Rook: named devices, exclusive with the existing deviceFilter (a new
	// rule on an existing object, which can fail only when nodes is set).
	f.field(clusterConfigs, ".spec.features.rook.storage", "nodes", list(object(map[string]any{
		"name": str(), "devices": list(str()),
	}, "required", vals("name"))))
	f.set(clusterConfigs, ".spec.features.rook.storage",
		"x-kubernetes-validations", rule("!(has(self.deviceFilter) && has(self.nodes))"))
	f.field(clusterConfigs, ".spec.features.rook", "csi", object(map[string]any{
		"imageVariant": map[string]any{"type": "string", "enum": vals("Default", "Compatible")},
	}))
	f.field(clusterConfigs, ".spec.features.rook", "monitoring", object(map[string]any{"enabled": boolean()}))
	f.field(clusterConfigs, ".spec.features.rook", "filesystem", object(map[string]any{"enabled": boolean()}))

	// The Hangar guest bridge.
	f.field(clusterConfigs, ".spec.features.virt.hangar", "guestBridge", boolean())

	if vs := Compare(prev, f.CRDs()); len(vs) != 0 {
		t.Fatalf("violations:\n%s", reasons(vs))
	}
}

// What only loosens validation, documents, or says what was the default, is
// additive too.
func TestCompare_LooserValidationIsAdditive(t *testing.T) {
	f := newFixture(t)
	prev := f.CRDs()
	smallCluster := f.schema(clusterConfigs, ".spec.features.rook.smallCluster")
	smallCluster["enum"] = append(smallCluster["enum"].([]any), "Ask")
	smallCluster["description"] = "reworded"
	delete(f.schema(clusterUpgrades, ".spec.targetRelease"), "pattern")
	f.set(clusterConfigs, ".spec.nodes.kubelet.maxPods", "maximum", 2000, "minimum", 1)
	f.set(clusterConfigs, ".spec.networking.cni", "required", []any{})
	f.set(clusterConfigs, ".spec.features.virt.kubevirt", "x-kubernetes-validations", []any{})
	f.set(clusterConfigs, ".spec.componentOverrides{*}.helmArgs", "x-kubernetes-list-type", "atomic")
	if vs := Compare(prev, f.CRDs()); len(vs) != 0 {
		t.Fatalf("violations:\n%s", reasons(vs))
	}
}

func TestCompare_WhatIsNotAdditiveFails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(f *fixture)
		want   string
	}{
		{"a new required field", func(f *fixture) {
			f.field(clusterConfigs, ".spec.features.virt.hangar", "guestBridge", boolean())
			f.set(clusterConfigs, ".spec.features.virt.hangar", "required", vals("guestBridge"))
		}, ".spec.features.virt.hangar.guestBridge: the field is required now"},
		{"an existing field required", func(f *fixture) {
			f.set(clusterConfigs, ".spec.features.rook", "required", vals("enabled"))
		}, ".spec.features.rook.enabled: the field is required now"},
		{"a type", func(f *fixture) {
			f.set(clusterConfigs, ".spec.nodes.kubelet.maxPods", "type", "string")
		}, `.spec.nodes.kubelet.maxPods: the type "integer" becomes "string"`},
		{"a format", func(f *fixture) {
			f.set(clusterConfigs, ".spec.nodes.kubelet.maxPods", "format", "int64")
		}, `.spec.nodes.kubelet.maxPods: the format "int32" becomes "int64"`},
		{"a removed enum value", func(f *fixture) {
			f.set(clusterConfigs, ".spec.features.rook.smallCluster", "enum", vals("Refuse"))
		}, `.spec.features.rook.smallCluster: the enum value "Allow" is removed`},
		{"a renamed enum value", func(f *fixture) {
			f.set(clusterConfigs, ".spec.features.rook.smallCluster", "enum", vals("Refuse", "Permit"))
		}, `.spec.features.rook.smallCluster: the enum value "Allow" is removed`},
		{"a removed status enum value", func(f *fixture) {
			f.set(clusterUpgrades, ".status.phase", "enum", vals("Idle", "Paused", "Progressing", "Succeeded"))
		}, `.status.phase: the enum value "Failed" is removed`},
		{"a new enum on an existing field", func(f *fixture) {
			f.set(clusterConfigs, ".spec.cluster.podNetwork", "enum", vals("10.244.0.0/16"))
		}, ".spec.cluster.podNetwork: a new enum on an existing field"},
		{"a new pattern on an existing field", func(f *fixture) {
			f.set(clusterConfigs, ".spec.cluster.podNetwork", "pattern", "^[0-9./]+$")
		}, ".spec.cluster.podNetwork: a new pattern"},
		{"a new maxLength", func(f *fixture) {
			f.set(clusterConfigs, ".spec.cluster.customApiEndPoint", "maxLength", 253)
		}, ".spec.cluster.customApiEndPoint: maxLength none becomes 253"},
		{"a higher minimum", func(f *fixture) {
			f.set(clusterConfigs, ".spec.nodes.kubelet.maxPods", "minimum", 20)
		}, ".spec.nodes.kubelet.maxPods: minimum 10 becomes 20"},
		{"a lower maximum", func(f *fixture) {
			f.set(clusterConfigs, ".spec.nodes.kubelet.maxPods", "maximum", 500)
		}, ".spec.nodes.kubelet.maxPods: maximum 1000 becomes 500"},
		{"a new CEL rule on an existing field", func(f *fixture) {
			f.set(clusterConfigs, ".spec.features.rook.storage", "x-kubernetes-validations",
				rule(`!has(self.deviceFilter) || self.deviceFilter.startsWith("^")`))
		}, ".spec.features.rook.storage: a new CEL rule"},
		{"a changed CEL rule", func(f *fixture) {
			rules := f.schema(clusterConfigs, ".spec.features.virt.kubevirt")["x-kubernetes-validations"].([]any)
			r := rules[0].(map[string]any)
			r["rule"] = r["rule"].(string) + " && true"
		}, ".spec.features.virt.kubevirt: a new CEL rule"},
		{"a CEL rule that reads a new field under an existing one", func(f *fixture) {
			f.field(clusterConfigs, ".spec.features.rook.storage", "nodes", list(str()))
			f.set(clusterConfigs, ".spec.features.rook", "x-kubernetes-validations",
				rule("!has(self.storage) || !(has(self.storage.deviceFilter) && has(self.storage.nodes))"))
		}, ".spec.features.rook: a new CEL rule"},
		{"a CEL rule that fails without the new field", func(f *fixture) {
			f.field(clusterConfigs, ".spec.features.rook.storage", "nodes", list(str()))
			f.set(clusterConfigs, ".spec.features.rook.storage", "x-kubernetes-validations",
				rule("self.nodes.size() > 0"))
		}, ".spec.features.rook.storage: a new CEL rule"},
		{"a new CRD default on an existing field", func(f *fixture) {
			f.set(clusterConfigs, ".spec.features.virt.enabled", "default", false)
		}, ".spec.features.virt.enabled: a new CRD default false"},
		{"a changed CRD default", func(f *fixture) {
			f.set(clusterConfigs, ".spec.cluster.ha.type", "default", "kubevip")
		}, `.spec.cluster.ha.type: the CRD default "none" becomes "kubevip"`},
		{"a new field with a CRD default", func(f *fixture) {
			f.field(clusterConfigs, ".spec.features.virt.hangar", "guestBridge", map[string]any{
				"type": "boolean", "default": true})
		}, ".spec.features.virt.hangar.guestBridge: a new field with a CRD default true"},
		{"a CRD default inside a new field", func(f *fixture) {
			f.field(clusterConfigs, ".spec", "upgrades", object(map[string]any{
				"mode": map[string]any{"type": "string", "default": "Ask"}}))
		}, `.spec.upgrades.mode: a new field with a CRD default "Ask"`},
		{"a list type", func(f *fixture) {
			delete(f.schema(clusterConfigs, ".spec.features.virt.kubevirt.featureGates"), "x-kubernetes-list-type")
		}, `.spec.features.virt.kubevirt.featureGates: x-kubernetes-list-type set becomes atomic`},
		{"unknown fields pruned", func(f *fixture) {
			delete(f.schema(releaseManifests, ".spec.components{*}.values"), "x-kubernetes-preserve-unknown-fields")
		}, ".spec.components{*}.values: x-kubernetes-preserve-unknown-fields is dropped"},
		{"a removed field in a map's values", func(f *fixture) {
			f.drop(releaseManifests, ".spec.components{*}", "versionUrl")
		}, ".spec.components{*}.versionUrl: the field is removed"},
		{"a removed field of list items", func(f *fixture) {
			f.drop(clusterUpgrades, ".status.nodes[*]", "hostPhase")
		}, ".status.nodes[*].hostPhase: the field is removed"},
		{"a new stored version", func(f *fixture) {
			spec := f.crd(clusterUpgrades)["spec"].(map[string]any)
			v1 := f.versions(clusterUpgrades)[0].(map[string]any)
			raw, _ := json.Marshal(v1)
			var v2 map[string]any
			_ = json.Unmarshal(raw, &v2)
			v2["name"] = "v1beta1"
			v1["storage"] = false
			spec["versions"] = append(spec["versions"].([]any), v2)
		}, "v1alpha1: the stored version changes"},
		{"a version no longer served", func(f *fixture) {
			f.versions(clusterUpgrades)[0].(map[string]any)["served"] = false
		}, "v1alpha1: the version is no longer served"},
		{"a removed CRD", func(f *fixture) {
			f.crds = f.crds[1:]
		}, ": the CRD is removed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			prev := f.CRDs()
			tc.change(f)
			vs := Compare(prev, f.CRDs())
			if !strings.Contains(reasons(vs), tc.want) {
				t.Fatalf("violations:\n%s\nwant one with %q", reasons(vs), tc.want)
			}
		})
	}
}

func TestFailsOnlyWithNewFields(t *testing.T) {
	o := &apiextensionsv1.JSONSchemaProps{Type: "object", Properties: map[string]apiextensionsv1.JSONSchemaProps{
		"deviceFilter": {Type: "string"},
	}}
	n := o.DeepCopy()
	n.Properties["nodes"] = apiextensionsv1.JSONSchemaProps{Type: "array"}
	for _, tc := range []struct {
		rule string
		ok   bool
	}{
		{"!(has(self.deviceFilter) && has(self.nodes))", true},
		{"!has(self.nodes) || !has(self.deviceFilter)", true},
		{"has(self.nodes) ? self.nodes.size() > 0 && !has(self.deviceFilter) : true", true},
		{"!has(self.nodes) || self.nodes.all(n, n != '')", true},
		{"self.nodes.size() > 0", false},
		{"has(self.nodes)", false},
		{"has(self.deviceFilter)", false},
		{"!has(self.deviceFilter) || self.deviceFilter != ''", false},
		{"self == oldSelf", false},
		{"!has(self.nodes) || self.nodes == oldSelf.nodes", true},
		{"self.", false},
	} {
		err := failsOnlyWithNewFields(tc.rule, o, n)
		if (err == nil) != tc.ok {
			t.Errorf("%s: err %v, want ok %v", tc.rule, err, tc.ok)
		}
	}
}
