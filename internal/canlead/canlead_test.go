package canlead

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	authorizationv1 "k8s.io/api/authorization/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/operatorscheme"
)

// shippedCRDs are the CRDs of this version, by kind.
func shippedCRDs(t *testing.T) map[string]*apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", "..", "config", "crd", "bases", "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no CRDs in config/crd/bases (%v)", err)
	}
	crds := map[string]*apiextensionsv1.CustomResourceDefinition{}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		crd := &apiextensionsv1.CustomResourceDefinition{}
		if err := yaml.Unmarshal(raw, crd); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		crds[crd.Spec.Names.Kind] = crd
	}
	return crds
}

func schemaOf(crd *apiextensionsv1.CustomResourceDefinition) *apiextensionsv1.JSONSchemaProps {
	return crd.Spec.Versions[0].Schema.OpenAPIV3Schema
}

// cluster is an API server with the CRDs of this version, and what a test
// takes away from it.
type cluster struct {
	crds map[string]*apiextensionsv1.CustomResourceDefinition
	// denied is the verb and resource that the operator may not do.
	denied string
	// away: the API server does not answer.
	away bool
	// unreadable is the list that cannot be read.
	unreadable string
	asked      []string
	reads      int
}

func (cl *cluster) checker(t *testing.T) *Checker {
	t.Helper()
	s := operatorscheme.New()
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{k4allv1alpha1.GroupVersion})
	objects := make([]client.Object, 0, len(cl.crds))
	for kind, crd := range cl.crds {
		mapper.AddSpecific(k4allv1alpha1.GroupVersion.WithKind(kind), k4allv1alpha1.GroupVersion.WithResource(crd.Spec.Names.Plural),
			k4allv1alpha1.GroupVersion.WithResource(crd.Spec.Names.Singular), meta.RESTScopeRoot)
		objects = append(objects, crd)
	}
	gone := errors.New("connection refused")
	c := fake.NewClientBuilder().WithScheme(s).WithRESTMapper(mapper).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			if cl.away {
				return gone
			}
			review, ok := obj.(*authorizationv1.SelfSubjectAccessReview)
			if !ok {
				t.Errorf("the check writes a %T", obj)
				return nil
			}
			a := review.Spec.ResourceAttributes
			what := strings.TrimSpace(a.Verb + " " + a.Resource + " " + a.Namespace)
			cl.asked = append(cl.asked, what)
			review.Status.Allowed = what != cl.denied
			return nil
		},
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			cl.reads++
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			cl.reads++
			if gvk, _ := c.GroupVersionKindFor(list); cl.unreadable != "" && gvk.Kind == cl.unreadable {
				return errors.New("json: cannot unmarshal string into Go value")
			}
			return c.List(ctx, list, opts...)
		},
	}).Build()
	return &Checker{Reader: c, Writer: c, Mapper: mapper, Scheme: s, Group: k4allv1alpha1.GroupVersion,
		LeaseNamespace: "k4all-operator-system", Log: logr.Discard()}
}

func answer(c *Checker) (int, string) {
	w := httptest.NewRecorder()
	c.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	return w.Code, strings.TrimSpace(w.Body.String())
}

func TestChecker_ReadyWithTheCRDsAndRightsOfThisVersion(t *testing.T) {
	cl := &cluster{crds: shippedCRDs(t)}
	c := cl.checker(t)
	if code, body := answer(c); code != http.StatusServiceUnavailable || body != "the first check is not over yet" {
		t.Errorf("before the first check: %d %q", code, body)
	}
	if !c.try(context.Background()) {
		t.Fatalf("not ready: %s", c.NotReady())
	}
	if code, body := answer(c); code != http.StatusOK || body != "ok" {
		t.Errorf("/readyz: %d %q, want 200 ok", code, body)
	}
	for _, want := range []string{"* *", "get leases k4all-operator-system", "create leases k4all-operator-system", "update leases k4all-operator-system"} {
		if !slices.Contains(cl.asked, want) {
			t.Errorf("the right %q was not asked for; asked: %q", want, cl.asked)
		}
	}

	// Checked once: the probes after it read nothing, and an API server that
	// is away does not take Ready back.
	cl.away = true
	reads, asked := cl.reads, len(cl.asked)
	for range 3 {
		if code, _ := answer(c); code != http.StatusOK {
			t.Errorf("Ready was taken back: %d", code)
		}
	}
	if cl.reads != reads || len(cl.asked) != asked {
		t.Errorf("the probes asked the API server: %d reads and %d questions more", cl.reads-reads, len(cl.asked)-asked)
	}
}

func TestChecker_NotReadySaysWhy(t *testing.T) {
	for _, tc := range []struct {
		name string
		with func(cl *cluster)
		want []string
	}{
		{"a field of this version is not in the CRD",
			func(cl *cluster) {
				delete(schemaOf(cl.crds["ReleaseManifest"]).Properties["status"].Properties, "operator")
			},
			[]string{"releasemanifests.k4all.magesgate.com is older than this operator", ".status.operator"}},
		{"many fields are missing",
			func(cl *cluster) {
				root := schemaOf(cl.crds["ClusterUpgrade"])
				spec := root.Properties["status"]
				spec.Properties = nil
				root.Properties["status"] = spec
			},
			[]string{"clusterupgrades.k4all.magesgate.com is older", " and ", " more"}},
		{"a CRD is missing",
			func(cl *cluster) { delete(cl.crds, "ClusterConfig") },
			[]string{"does not serve ClusterConfig"}},
		{"the version is not served",
			func(cl *cluster) { cl.crds["ClusterConfig"].Spec.Versions[0].Served = false },
			[]string{"clusterconfigs.k4all.magesgate.com does not serve v1alpha1"}},
		{"the lease may not be taken",
			func(cl *cluster) { cl.denied = "update leases k4all-operator-system" },
			[]string{"a right is missing: update leases.coordination.k8s.io in the namespace k4all-operator-system"}},
		{"not everything may be done",
			func(cl *cluster) { cl.denied = "* *" },
			[]string{"a right is missing: * *.*"}},
		{"an object cannot be read",
			func(cl *cluster) { cl.unreadable = "ClusterUpgradeList" },
			[]string{"read the objects of the kind ClusterUpgrade", "cannot unmarshal"}},
		{"the API server is away",
			func(cl *cluster) { cl.away = true },
			[]string{"does not say whether this operator may", "connection refused"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cl := &cluster{crds: shippedCRDs(t)}
			tc.with(cl)
			c := cl.checker(t)
			if c.try(context.Background()) {
				t.Fatal("ready")
			}
			code, body := answer(c)
			if code != http.StatusServiceUnavailable {
				t.Errorf("/readyz: %d, want 503", code)
			}
			for _, want := range tc.want {
				if !strings.Contains(body, want) {
					t.Errorf("/readyz says %q, want %q in it", body, want)
				}
			}
		})
	}
}

// An operator that went back runs with the CRDs of the later version: they
// have fields that it does not know.
func TestChecker_ReadyWithTheCRDsOfALaterVersion(t *testing.T) {
	cl := &cluster{crds: shippedCRDs(t)}
	for _, crd := range cl.crds {
		schemaOf(crd).Properties["later"] = apiextensionsv1.JSONSchemaProps{Type: "string"}
	}
	if c := cl.checker(t); !c.try(context.Background()) {
		t.Errorf("not ready: %s", c.NotReady())
	}
}

// Every field of the Go types is in the CRDs of the same version, as deep as
// they go: the check looks at each of them.
func TestMissingFields_SeesNestedFields(t *testing.T) {
	crd := shippedCRDs(t)["ReleaseManifest"]
	if missing := MissingFields(&k4allv1alpha1.ReleaseManifest{}, schemaOf(crd)); len(missing) > 0 {
		t.Fatalf("missing in the CRD of this version: %v", missing)
	}
	component := schemaOf(crd).Properties["status"].Properties["components"].AdditionalProperties.Schema
	delete(component.Properties["rollout"].Properties["workloads"].Items.Schema.Properties, "kind")
	want := []string{".status.components.*.rollout.workloads[].kind"}
	if missing := MissingFields(&k4allv1alpha1.ReleaseManifest{}, schemaOf(crd)); !slices.Equal(missing, want) {
		t.Errorf("missing %v, want %v", missing, want)
	}
}

func TestKinds_AreTheOperatorsOwn(t *testing.T) {
	kinds := Kinds(operatorscheme.New(), k4allv1alpha1.GroupVersion)
	crds := shippedCRDs(t)
	if len(kinds) != len(crds) {
		t.Errorf("kinds %v, and there are %d CRDs", kinds, len(crds))
	}
	for _, kind := range kinds {
		if crds[kind] == nil {
			t.Errorf("%s has no CRD", kind)
		}
	}
}
