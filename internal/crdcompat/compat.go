// Package crdcompat tells whether the CRDs of a k4all-operator release are an
// additive change of the CRDs of the release before (k4all ADR-0001, as
// amended for k4all v2.7.2). An additive change adds optional fields, enum
// values, status fields, condition types or new kinds, and nothing else: a
// new field has no CRD default, and new validation covers only new fields,
// so every object that exists today stays valid at its next write. Such a
// change may ship in a k4all patch; any other CRD change ships in a minor,
// with an acknowledgement (acknowledgements.yaml) that names it.
package crdcompat

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
)

// Violation is one CRD change that is not additive.
type Violation struct {
	// CRD is the CRD's name (plural.group).
	CRD string
	// Version is the API version the change is in; empty for a change of
	// the CRD itself.
	Version string
	// Path is the field, as .spec.a.b, [*] for list items and {*} for map
	// values; empty for a change of the CRD or of a version.
	Path string
	// Reason says what changed.
	Reason string
}

func (v Violation) String() string {
	if v.Version == "" && v.Path == "" {
		return v.CRD + ": " + v.Reason
	}
	return v.CRD + " " + v.Change()
}

// Change is the change without the CRD's name, as an acknowledgement names
// it: "v1alpha1 .spec.a: the field is removed".
func (v Violation) Change() string {
	where := strings.TrimSpace(v.Version + " " + v.Path)
	if where == "" {
		return v.Reason
	}
	return where + ": " + v.Reason
}

// Compare returns each change from prev to next that is not additive,
// sorted. A CRD only in next is a new kind, which is additive.
func Compare(prev, next []apiextensionsv1.CustomResourceDefinition) []Violation {
	byName := map[string]*apiextensionsv1.CustomResourceDefinition{}
	for i := range next {
		byName[next[i].Name] = &next[i]
	}
	c := &comparison{}
	for i := range prev {
		o := &prev[i]
		n, ok := byName[o.Name]
		if !ok {
			c.add(o.Name, "", "", "the CRD is removed")
			continue
		}
		c.crd(o, n)
	}
	sort.SliceStable(c.out, func(i, j int) bool { return c.out[i].String() < c.out[j].String() })
	return c.out
}

type comparison struct {
	out []Violation
}

func (c *comparison) add(crd, version, path, format string, args ...any) {
	c.out = append(c.out, Violation{CRD: crd, Version: version, Path: path, Reason: fmt.Sprintf(format, args...)})
}

func (c *comparison) crd(o, n *apiextensionsv1.CustomResourceDefinition) {
	name := o.Name
	if o.Spec.Group != n.Spec.Group {
		c.add(name, "", "", "the group %q becomes %q", o.Spec.Group, n.Spec.Group)
	}
	if o.Spec.Scope != n.Spec.Scope {
		c.add(name, "", "", "the scope %s becomes %s", o.Spec.Scope, n.Spec.Scope)
	}
	on, nn := o.Spec.Names, n.Spec.Names
	if on.Kind != nn.Kind || on.ListKind != nn.ListKind || on.Plural != nn.Plural || on.Singular != nn.Singular {
		c.add(name, "", "", "the names change (kind %s/%s, plural %s/%s)", on.Kind, nn.Kind, on.Plural, nn.Plural)
	}
	if o.Spec.PreserveUnknownFields != n.Spec.PreserveUnknownFields {
		c.add(name, "", "", "spec.preserveUnknownFields becomes %t", n.Spec.PreserveUnknownFields)
	}
	if !reflect.DeepEqual(o.Spec.Conversion, n.Spec.Conversion) {
		c.add(name, "", "", "the conversion changes")
	}

	newVersions := map[string]*apiextensionsv1.CustomResourceDefinitionVersion{}
	for i := range n.Spec.Versions {
		newVersions[n.Spec.Versions[i].Name] = &n.Spec.Versions[i]
	}
	oldVersions := map[string]bool{}
	for i := range o.Spec.Versions {
		ov := &o.Spec.Versions[i]
		oldVersions[ov.Name] = true
		nv, ok := newVersions[ov.Name]
		switch {
		case !ok && ov.Served:
			c.add(name, ov.Name, "", "the served version is removed")
			continue
		case !ok:
			continue
		case ov.Served && !nv.Served:
			c.add(name, ov.Name, "", "the version is no longer served")
		}
		if ov.Storage != nv.Storage {
			c.add(name, ov.Name, "", "the stored version changes (storage %t becomes %t)", ov.Storage, nv.Storage)
		}
		if !reflect.DeepEqual(ov.Subresources, nv.Subresources) {
			c.add(name, ov.Name, "", "the subresources change")
		}
		var os, ns *apiextensionsv1.JSONSchemaProps
		if ov.Schema != nil {
			os = ov.Schema.OpenAPIV3Schema
		}
		if nv.Schema != nil {
			ns = nv.Schema.OpenAPIV3Schema
		}
		switch {
		case os == nil && ns == nil:
		case os == nil:
			c.add(name, ov.Name, "", "a schema is added to a version that had none")
		case ns == nil:
			c.add(name, ov.Name, "", "the schema is removed")
		default:
			s := schemas{c: c, crd: name, version: ov.Name}
			s.compare("", os, ns)
		}
	}
	for _, nv := range n.Spec.Versions {
		if !oldVersions[nv.Name] {
			c.add(name, nv.Name, "", "a new version (a new version and its conversion ship in a minor)")
		}
	}
}

// schemas compares the schemas of one version.
type schemas struct {
	c       *comparison
	crd     string
	version string
}

func (s schemas) add(path, format string, args ...any) {
	s.c.add(s.crd, s.version, path, format, args...)
}

// compare checks the field at path, in both releases, and the fields under
// it.
func (s schemas) compare(path string, o, n *apiextensionsv1.JSONSchemaProps) {
	at := path
	if at == "" {
		at = "."
	}
	s.kind(at, o, n)
	s.defaults(at, o, n)
	s.validation(at, o, n)
	s.fields(path, o, n)
}

// kind checks what the field is: its type and format, and how lists and
// maps merge.
func (s schemas) kind(at string, o, n *apiextensionsv1.JSONSchemaProps) {
	if o.Type != n.Type {
		s.add(at, "the type %q becomes %q", o.Type, n.Type)
	}
	if o.Format != n.Format {
		s.add(at, "the format %q becomes %q", o.Format, n.Format)
	}
	if o.XIntOrString != n.XIntOrString {
		s.add(at, "x-kubernetes-int-or-string becomes %t", n.XIntOrString)
	}
	if o.XEmbeddedResource != n.XEmbeddedResource {
		s.add(at, "x-kubernetes-embedded-resource becomes %t", n.XEmbeddedResource)
	}
	if o.Nullable && !n.Nullable {
		s.add(at, "it is no longer nullable")
	}
	if isTrue(o.XPreserveUnknownFields) && !isTrue(n.XPreserveUnknownFields) {
		s.add(at, "x-kubernetes-preserve-unknown-fields is dropped: unknown fields would be pruned")
	}
	// A list is atomic and an object granular when they do not say.
	if ol, nl := orDefault(o.XListType, "atomic"), orDefault(n.XListType, "atomic"); o.Type == "array" && ol != nl {
		s.add(at, "x-kubernetes-list-type %s becomes %s", ol, nl)
	}
	if !slices.Equal(o.XListMapKeys, n.XListMapKeys) {
		s.add(at, "x-kubernetes-list-map-keys %v become %v", o.XListMapKeys, n.XListMapKeys)
	}
	if om, nm := orDefault(o.XMapType, "granular"), orDefault(n.XMapType, "granular"); o.Type == "object" && om != nm {
		s.add(at, "x-kubernetes-map-type %s becomes %s", om, nm)
	}
}

// defaults checks that an existing field keeps its CRD default, or its
// lack of one.
func (s schemas) defaults(at string, o, n *apiextensionsv1.JSONSchemaProps) {
	switch od, nd := jsonValue(o.Default), jsonValue(n.Default); {
	case o.Default == nil && n.Default != nil:
		s.add(at, "a new CRD default %s on an existing field", n.Default.Raw)
	case o.Default != nil && n.Default == nil:
		s.add(at, "the CRD default %s is removed", o.Default.Raw)
	case !reflect.DeepEqual(od, nd):
		s.add(at, "the CRD default %s becomes %s", o.Default.Raw, n.Default.Raw)
	}
}

// fields compares the fields, list items and map values under path: none
// removed, none newly required, the new ones checked as such.
func (s schemas) fields(path string, o, n *apiextensionsv1.JSONSchemaProps) {
	at := path
	if at == "" {
		at = "."
	}
	for _, k := range sortedKeys(o.Properties) {
		op := o.Properties[k]
		np, ok := n.Properties[k]
		if !ok {
			s.add(path+"."+k, "the field is removed")
			continue
		}
		s.compare(path+"."+k, &op, &np)
	}
	for _, k := range sortedKeys(n.Properties) {
		if _, ok := o.Properties[k]; !ok {
			np := n.Properties[k]
			s.added(path+"."+k, &np)
		}
	}
	for _, r := range n.Required {
		if !slices.Contains(o.Required, r) {
			s.add(path+"."+r, "the field is required now")
		}
	}
	switch {
	case o.Items != nil && o.Items.Schema != nil && n.Items != nil && n.Items.Schema != nil:
		s.compare(path+"[*]", o.Items.Schema, n.Items.Schema)
	case o.Items != nil && (n.Items == nil || !reflect.DeepEqual(o.Items, n.Items)):
		s.add(at, "the items schema changes")
	case o.Items == nil && n.Items != nil:
		s.add(at, "an items schema is added")
	}
	oa, na := o.AdditionalProperties, n.AdditionalProperties
	switch {
	case oa != nil && oa.Schema != nil && na != nil && na.Schema != nil:
		s.compare(path+"{*}", oa.Schema, na.Schema)
	case oa != nil && (oa.Allows || oa.Schema != nil) && (na == nil || (!na.Allows && na.Schema == nil)):
		s.add(at, "additionalProperties are no longer allowed")
	case oa == nil && na != nil && na.Schema != nil:
		s.add(at, "the object becomes a map")
	}
}

// validation checks that the validation of an existing field is not
// tighter.
func (s schemas) validation(at string, o, n *apiextensionsv1.JSONSchemaProps) {
	if len(o.Enum) > 0 {
		for _, v := range o.Enum {
			if !slices.ContainsFunc(n.Enum, func(e apiextensionsv1.JSON) bool { return sameJSON(e, v) }) {
				s.add(at, "the enum value %s is removed (or renamed)", v.Raw)
			}
		}
	} else if len(n.Enum) > 0 {
		s.add(at, "a new enum on an existing field")
	}
	if n.Pattern != "" && n.Pattern != o.Pattern {
		if o.Pattern == "" {
			s.add(at, "a new pattern %q on an existing field", n.Pattern)
		} else {
			s.add(at, "the pattern %q becomes %q", o.Pattern, n.Pattern)
		}
	}
	for _, b := range []struct {
		name string
		o, n *int64
		max  bool
	}{
		{"maxLength", o.MaxLength, n.MaxLength, true},
		{"minLength", o.MinLength, n.MinLength, false},
		{"maxItems", o.MaxItems, n.MaxItems, true},
		{"minItems", o.MinItems, n.MinItems, false},
		{"maxProperties", o.MaxProperties, n.MaxProperties, true},
		{"minProperties", o.MinProperties, n.MinProperties, false},
	} {
		if tighterInt(b.o, b.n, b.max) {
			s.add(at, "%s %s becomes %s", b.name, intString(b.o), intString(b.n))
		}
	}
	if tighterBound(o.Maximum, n.Maximum, o.ExclusiveMaximum, n.ExclusiveMaximum, true) {
		s.add(at, "maximum %s becomes %s", floatString(o.Maximum, o.ExclusiveMaximum), floatString(n.Maximum, n.ExclusiveMaximum))
	}
	if tighterBound(o.Minimum, n.Minimum, o.ExclusiveMinimum, n.ExclusiveMinimum, false) {
		s.add(at, "minimum %s becomes %s", floatString(o.Minimum, o.ExclusiveMinimum), floatString(n.Minimum, n.ExclusiveMinimum))
	}
	if n.MultipleOf != nil && (o.MultipleOf == nil || *o.MultipleOf != *n.MultipleOf) {
		s.add(at, "multipleOf %s becomes %v", floatString(o.MultipleOf, false), *n.MultipleOf)
	}
	if !o.UniqueItems && n.UniqueItems {
		s.add(at, "uniqueItems is set")
	}
	for _, x := range []struct {
		name string
		o, n any
		set  bool
	}{
		{"allOf", o.AllOf, n.AllOf, len(n.AllOf) > 0},
		{"anyOf", o.AnyOf, n.AnyOf, len(n.AnyOf) > 0},
		{"oneOf", o.OneOf, n.OneOf, len(n.OneOf) > 0},
		{"not", o.Not, n.Not, n.Not != nil},
	} {
		if x.set && !reflect.DeepEqual(x.o, x.n) {
			s.add(at, "%s changes", x.name)
		}
	}
	for _, r := range n.XValidations {
		if slices.ContainsFunc(o.XValidations, func(v apiextensionsv1.ValidationRule) bool { return v.Rule == r.Rule }) {
			continue
		}
		if err := failsOnlyWithNewFields(r.Rule, o, n); err != nil {
			s.add(at, "a new CEL rule %q on an existing field: %v", r.Rule, err)
		}
	}
}

// added checks a field that next adds at path: it may have no CRD default,
// nor may any field under it. Its validation, required fields and CEL
// rules are its own: they apply only when it is set.
func (s schemas) added(path string, n *apiextensionsv1.JSONSchemaProps) {
	if n.Default != nil {
		s.add(path, "a new field with a CRD default %s: leaving it out must keep the behaviour of the release before", n.Default.Raw)
	}
	for _, k := range sortedKeys(n.Properties) {
		p := n.Properties[k]
		s.added(path+"."+k, &p)
	}
	if n.Items != nil && n.Items.Schema != nil {
		s.added(path+"[*]", n.Items.Schema)
	}
	if n.AdditionalProperties != nil && n.AdditionalProperties.Schema != nil {
		s.added(path+"{*}", n.AdditionalProperties.Schema)
	}
}

func sortedKeys(m map[string]apiextensionsv1.JSONSchemaProps) []string {
	return slices.Sorted(maps.Keys(m))
}

func isTrue(b *bool) bool { return b != nil && *b }

func orDefault(p *string, def string) string {
	if p == nil || *p == "" {
		return def
	}
	return *p
}

// jsonValue is the decoded value of a JSON, for comparing two defaults or
// enum values as values, not as text.
func jsonValue(j *apiextensionsv1.JSON) any {
	if j == nil {
		return nil
	}
	var v any
	if err := json.Unmarshal(j.Raw, &v); err != nil {
		return string(j.Raw)
	}
	return v
}

func sameJSON(a, b apiextensionsv1.JSON) bool {
	return reflect.DeepEqual(jsonValue(&a), jsonValue(&b))
}

// tighterInt tells whether the bound n is tighter than o: a lower maximum
// or a higher minimum, or one where there was none. A minimum of zero
// tightens nothing.
func tighterInt(o, n *int64, isMax bool) bool {
	if n == nil {
		return false
	}
	if isMax {
		return o == nil || *n < *o
	}
	var old int64
	if o != nil {
		old = *o
	}
	return *n > old
}

func tighterBound(o, n *float64, oExclusive, nExclusive, isMax bool) bool {
	if n == nil {
		return false
	}
	if o == nil {
		return true
	}
	if *n == *o {
		return nExclusive && !oExclusive
	}
	if isMax {
		return *n < *o
	}
	return *n > *o
}

func intString(p *int64) string {
	if p == nil {
		return "none"
	}
	return fmt.Sprint(*p)
}

func floatString(p *float64, exclusive bool) string {
	if p == nil {
		return "none"
	}
	if exclusive {
		return fmt.Sprintf("%v (exclusive)", *p)
	}
	return fmt.Sprint(*p)
}
