// Package canlead tells whether this operator could lead: what its pod answers
// at /readyz (k4all ADR-0029).
//
// The operator's Deployment is a rolling update of one replica: Kubernetes
// stops the old pod as soon as the new one is Ready. So a new pod is Ready only
// when the cluster has what this version needs. It does not wait for the
// leader's lease, which the old pod holds until then, and it writes nothing.
//
// Once Ready, a pod stays Ready: an API server that is away for a moment (the
// hop of a single control plane) says nothing about the operator.
package canlead

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	authorizationv1 "k8s.io/api/authorization/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// every is the time between two checks until one passes.
	every = 3 * time.Second
	// checkWait bounds one check.
	checkWait = 30 * time.Second
	// fieldsNamed is how many missing fields a reason names.
	fieldsNamed = 5
)

// Checker checks once that this operator could lead, and remembers it.
type Checker struct {
	// Reader reads the API server, past any cache.
	Reader client.Reader
	// Writer asks the API server for this operator's rights: a
	// SelfSubjectAccessReview is a create that stores nothing.
	Writer client.Writer
	Mapper meta.RESTMapper
	Scheme *runtime.Scheme
	// Group is the group and version of the operator's own kinds.
	Group schema.GroupVersion
	// LeaseNamespace is where the leader's lease is; "" when the operator
	// runs without leader election.
	LeaseNamespace string
	Log            logr.Logger

	mu     sync.Mutex
	ready  bool
	reason string
}

// Run checks until one check passes, or ctx ends.
func (c *Checker) Run(ctx context.Context) {
	for {
		if c.try(ctx) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(every):
		}
	}
}

// try checks once and notes the answer. A reason is logged when it is new.
func (c *Checker) try(ctx context.Context) bool {
	checkCtx, cancel := context.WithTimeout(ctx, checkWait)
	defer cancel()
	err := c.check(checkCtx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		c.ready, c.reason = true, ""
		c.Log.Info("ready: this operator could lead")
		return true
	}
	if reason := err.Error(); reason != c.reason {
		c.reason = reason
		c.Log.Info("not ready yet", "reason", reason)
	}
	return false
}

// NotReady is why the operator is not Ready, "" when it is.
func (c *Checker) NotReady() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case c.ready:
		return ""
	case c.reason == "":
		return "the first check is not over yet"
	}
	return c.reason
}

// ServeHTTP answers the readiness probe, with the reason when the operator is
// not Ready. (The manager's own endpoint withholds it.)
func (c *Checker) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if why := c.NotReady(); why != "" {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprintln(w, why)
		return
	}
	_, _ = fmt.Fprintln(w, "ok")
}

// check is one check: the rights first, since without them the rest fails
// with an answer that is harder to read.
func (c *Checker) check(ctx context.Context) error {
	if err := c.rights(ctx); err != nil {
		return err
	}
	for _, kind := range Kinds(c.Scheme, c.Group) {
		if err := c.crd(ctx, kind); err != nil {
			return err
		}
		if err := c.objects(ctx, kind); err != nil {
			return err
		}
	}
	return nil
}

// Kinds are the kinds of gv in s that have objects: those with a list.
func Kinds(s *runtime.Scheme, gv schema.GroupVersion) []string {
	known := s.KnownTypes(gv)
	var kinds []string
	for kind := range known {
		if _, ok := known[kind+"List"]; ok {
			kinds = append(kinds, kind)
		}
	}
	sort.Strings(kinds)
	return kinds
}

// rights asks the API server for what the operator must be allowed to do: to
// take and keep the lease, and everything, because it applies whatever
// manifest a release names (config/rbac/cluster_role.yaml).
func (c *Checker) rights(ctx context.Context) error {
	needed := []authorizationv1.ResourceAttributes{{Verb: "*", Group: "*", Resource: "*"}}
	if c.LeaseNamespace != "" {
		for _, verb := range []string{"get", "create", "update"} {
			needed = append(needed, authorizationv1.ResourceAttributes{
				Verb: verb, Group: "coordination.k8s.io", Resource: "leases", Namespace: c.LeaseNamespace})
		}
	}
	for _, right := range needed {
		review := &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &right}}
		what := fmt.Sprintf("%s %s.%s", right.Verb, right.Resource, right.Group)
		if right.Namespace != "" {
			what += " in the namespace " + right.Namespace
		}
		if err := c.Writer.Create(ctx, review); err != nil {
			return fmt.Errorf("the API server does not say whether this operator may %s: %w", what, err)
		}
		if !review.Status.Allowed {
			why := strings.TrimSpace(review.Status.Reason + " " + review.Status.EvaluationError)
			return fmt.Errorf("a right is missing: %s", strings.TrimSuffix(what+": "+why, ": "))
		}
	}
	return nil
}

// crd checks that the cluster's CRD of kind has every field this operator
// knows. A CRD of a later version has them too: an operator that went back
// keeps the newer CRDs, and is Ready with them.
func (c *Checker) crd(ctx context.Context, kind string) error {
	mapping, err := c.Mapper.RESTMapping(c.Group.WithKind(kind).GroupKind(), c.Group.Version)
	if err != nil {
		return fmt.Errorf("the API server does not serve %s %s: %w", kind, c.Group, err)
	}
	name := mapping.Resource.Resource + "." + c.Group.Group
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := c.Reader.Get(ctx, client.ObjectKey{Name: name}, crd); err != nil {
		return fmt.Errorf("read the CRD %s: %w", name, err)
	}
	i := slices.IndexFunc(crd.Spec.Versions, func(v apiextensionsv1.CustomResourceDefinitionVersion) bool {
		return v.Name == c.Group.Version && v.Served
	})
	if i < 0 {
		return fmt.Errorf("the CRD %s does not serve %s", name, c.Group.Version)
	}
	known, err := c.Scheme.New(c.Group.WithKind(kind))
	if err != nil {
		return err
	}
	if s := crd.Spec.Versions[i].Schema; s != nil {
		if missing := MissingFields(known, s.OpenAPIV3Schema); len(missing) > 0 {
			more := ""
			if n := len(missing) - fieldsNamed; n > 0 {
				missing, more = missing[:fieldsNamed], fmt.Sprintf(" and %d more", n)
			}
			return fmt.Errorf("the CRD %s is older than this operator: it does not have %s%s",
				name, strings.Join(missing, ", "), more)
		}
	}
	return nil
}

// objects reads every object of kind into this operator's types.
func (c *Checker) objects(ctx context.Context, kind string) error {
	obj, err := c.Scheme.New(c.Group.WithKind(kind + "List"))
	if err != nil {
		return err
	}
	list, ok := obj.(client.ObjectList)
	if !ok {
		return fmt.Errorf("%sList is no list", kind)
	}
	if err := c.Reader.List(ctx, list); err != nil {
		return fmt.Errorf("read the objects of the kind %s: %w", kind, err)
	}
	return nil
}

var jsonMarshaler = reflect.TypeFor[json.Marshaler]()

// MissingFields are the fields that obj, a pointer to a Go type of the API,
// has and the CRD's schema s does not: the API server would drop them.
func MissingFields(obj any, s *apiextensionsv1.JSONSchemaProps) []string {
	var missing []string
	t := reflect.TypeOf(obj).Elem()
	for i := range t.NumField() {
		f := t.Field(i)
		// apiVersion, kind and metadata are the API server's own.
		if name, _ := jsonName(f); name == "" || name == "metadata" {
			continue
		}
		missing = append(missing, missingField(f, s, "")...)
	}
	return missing
}

func missingField(f reflect.StructField, s *apiextensionsv1.JSONSchemaProps, at string) []string {
	name, inline := jsonName(f)
	if inline {
		return missingIn(f.Type, s, at)
	}
	if name == "" {
		return nil
	}
	property, ok := s.Properties[name]
	if !ok {
		return []string{at + "." + name}
	}
	return missingIn(f.Type, &property, at+"."+name)
}

// missingIn is MissingFields of a value of type t at the path at.
func missingIn(t reflect.Type, s *apiextensionsv1.JSONSchemaProps, at string) []string {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	// A type that writes itself (a time, a quantity, free JSON) is one value.
	if t.Implements(jsonMarshaler) || reflect.PointerTo(t).Implements(jsonMarshaler) {
		return nil
	}
	if s.XPreserveUnknownFields != nil && *s.XPreserveUnknownFields {
		return nil
	}
	switch t.Kind() {
	case reflect.Struct:
		var missing []string
		for i := range t.NumField() {
			missing = append(missing, missingField(t.Field(i), s, at)...)
		}
		return missing
	case reflect.Slice, reflect.Array:
		if s.Items != nil && s.Items.Schema != nil {
			return missingIn(t.Elem(), s.Items.Schema, at+"[]")
		}
	case reflect.Map:
		if s.AdditionalProperties != nil && s.AdditionalProperties.Schema != nil {
			return missingIn(t.Elem(), s.AdditionalProperties.Schema, at+".*")
		}
	}
	return nil
}

// jsonName is the name of f in JSON; "" when it is not in it, or when its
// fields are its parent's (inline).
func jsonName(f reflect.StructField) (name string, inline bool) {
	name, options, _ := strings.Cut(f.Tag.Get("json"), ",")
	switch {
	case !f.IsExported() || name == "-":
		return "", false
	case name == "" && (f.Anonymous || slices.Contains(strings.Split(options, ","), "inline")):
		return "", true
	case name == "":
		return f.Name, false
	}
	return name, false
}
