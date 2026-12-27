package hooks

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/operatorscheme"
)

// metalLBCRDs are the CRDs of the MetalLB k4all ships.
func metalLBCRDs(t *testing.T) []*apiextensionsv1.CustomResourceDefinition {
	t.Helper()
	opts := envtest.CRDInstallOptions{ErrorIfPathMissing: true,
		Paths: []string{filepath.Join("..", "testdata", "crds", "metallb.yaml")}}
	if err := envtest.ReadCRDFiles(&opts); err != nil {
		t.Fatal(err)
	}
	return opts.CRDs
}

// metalLBObject is an object of a kind of MetalLB's, in the version its CRD
// stores.
func metalLBObject(kind, namespace, name string) *unstructured.Unstructured {
	version := "v1beta1"
	if kind == "BGPPeer" {
		version = "v1beta2"
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: "metallb.io", Version: version, Kind: kind})
	u.SetNamespace(namespace)
	u.SetName(name)
	return u
}

// ownMetalLBObjects are what k4all writes for the ingress's dedicated IPs.
func ownMetalLBObjects() []client.Object {
	return []client.Object{
		metalLBObject("IPAddressPool", "metallb-system", "k4all-ingress-pool"),
		metalLBObject("L2Advertisement", "metallb-system", "k4all-l2adv"),
	}
}

// metalLBUninstallBlocked asks MetalLB's guard on a cluster with objs.
func metalLBUninstallBlocked(t *testing.T, funcs interceptor.Funcs, objs ...client.Object) (string, error) {
	t.Helper()
	base := fake.NewClientBuilder().WithScheme(operatorscheme.New()).WithObjects(objs...).Build()
	hook := NewRegistry(interceptor.NewClient(base, funcs), logr.Discard()).Get("metallb")
	guard, ok := hook.(UninstallGuard)
	if !ok {
		t.Fatal("the metallb hook is not an UninstallGuard: its uninstall deletes the admin's address pools")
	}
	return guard.UninstallBlocked(context.Background(), "metallb")
}

// gpillon/k4all-operator#177: an object of any kind an admin configures
// MetalLB with holds the uninstall. What MetalLB reports itself does not: it
// is there for every Service MetalLB announces, Traefik's too.
func TestMetalLBGuard_EveryKindAnAdminWrites(t *testing.T) {
	reports := []string{"ConfigurationState", "ServiceBGPStatus", "ServiceL2Status"}
	crds := metalLBCRDs(t)
	if len(crds) != 9 {
		t.Fatalf("%d CRDs, want the 9 of MetalLB v0.16.2", len(crds))
	}
	for _, crd := range crds {
		kind := crd.Spec.Names.Kind
		t.Run(kind, func(t *testing.T) {
			// Not MetalLB's namespace: the CRD goes for the whole cluster.
			reason, err := metalLBUninstallBlocked(t, interceptor.Funcs{},
				append(ownMetalLBObjects(), metalLBObject(kind, "network", "lan"))...)
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains(reports, kind) {
				if reason != "" {
					t.Errorf("refused for MetalLB's own report: %s", reason)
				}
				return
			}
			if !strings.HasPrefix(reason, "1 "+kind+" (network/lan) exists: delete it or set metallb Unmanaged first (spec.components.metallb.management in the ReleaseManifest)") {
				t.Errorf("reason %q, want it to name the object and the ways on", reason)
			}
		})
	}
	// The guard asks for each of them in a version its CRD serves, by the
	// CRD's name.
	for _, kind := range metalLBKinds {
		i := slices.IndexFunc(crds, func(crd *apiextensionsv1.CustomResourceDefinition) bool { return crd.Name == kind.crd })
		if i < 0 || crds[i].Spec.Names.ListKind != kind.list.Kind ||
			!slices.ContainsFunc(crds[i].Spec.Versions, func(v apiextensionsv1.CustomResourceDefinitionVersion) bool {
				return v.Served && v.Name == kind.list.Version
			}) {
			t.Errorf("%s in %s is not a list MetalLB's CRD %s serves", kind.list.Kind, kind.list.Version, kind.crd)
		}
	}
}

// Only the two objects k4all writes are its own: the kind, the namespace and
// the name.
func TestMetalLBGuard_WhatIsK4alls(t *testing.T) {
	if reason, err := metalLBUninstallBlocked(t, interceptor.Funcs{}); err != nil || reason != "" {
		t.Errorf("nothing there: refused (%q, %v)", reason, err)
	}
	if reason, err := metalLBUninstallBlocked(t, interceptor.Funcs{}, ownMetalLBObjects()...); err != nil || reason != "" {
		t.Errorf("k4all's own pool and advertisement: refused (%q, %v)", reason, err)
	}
	for _, obj := range []*unstructured.Unstructured{
		metalLBObject("IPAddressPool", "network", "k4all-ingress-pool"),
		metalLBObject("IPAddressPool", "metallb-system", "k4all-l2adv"),
		metalLBObject("L2Advertisement", "metallb-system", "k4all-ingress-pool"),
		metalLBObject("BGPAdvertisement", "metallb-system", "k4all-l2adv"),
	} {
		what := obj.GetKind() + " " + obj.GetNamespace() + "/" + obj.GetName()
		if reason, err := metalLBUninstallBlocked(t, interceptor.Funcs{}, append(ownMetalLBObjects(), obj)...); err != nil || reason == "" {
			t.Errorf("%s: let through (%v)", what, err)
		}
	}
}

func TestMetalLBGuard_TheReasonNamesTheObjectsAndTheWaysOn(t *testing.T) {
	reason, err := metalLBUninstallBlocked(t, interceptor.Funcs{}, append(ownMetalLBObjects(),
		metalLBObject("IPAddressPool", "metallb-system", "vms"), metalLBObject("IPAddressPool", "metallb-system", "lan"),
		metalLBObject("L2Advertisement", "metallb-system", "lan"))...)
	want := "2 IPAddressPools (metallb-system/lan, metallb-system/vms) and 1 L2Advertisement (metallb-system/lan) exist: " +
		"delete them or set metallb Unmanaged first (spec.components.metallb.management in the ReleaseManifest). The uninstall deletes MetalLB's CRDs with every object of theirs, " +
		"also what k4all did not make. On Cilium, a dedicated IP on the ingress (spec.ingress.traefik.dedicatedIP) " +
		"keeps MetalLB too"
	if err != nil || reason != want {
		t.Errorf("reason %q, %v\nwant   %q", reason, err, want)
	}
}

// With management Removed only the ways on that work there are offered.
func TestMetalLBGuard_RemovedOffersNoDedicatedIP(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(operatorscheme.New()).
		WithObjects(metalLBObject("IPAddressPool", "metallb-system", "lan")).Build()
	guard, ok := NewRegistry(c, logr.Discard()).Get("metallb").(SpecUninstallGuard)
	if !ok {
		t.Fatal("the metallb hook does not read the component's management")
	}
	for management, want := range map[k4allv1alpha1.ComponentManagement]bool{
		"": true, k4allv1alpha1.ComponentManagementManaged: true, k4allv1alpha1.ComponentManagementRemoved: false,
	} {
		reason, err := guard.UninstallBlockedFor(context.Background(), "metallb", k4allv1alpha1.ComponentSpec{Management: management})
		if err != nil || !strings.Contains(reason, "set metallb Unmanaged") || strings.Contains(reason, "dedicated IP") != want {
			t.Errorf("management %q: %q, %v; want a dedicated IP offered: %t", management, reason, err, want)
		}
	}
}

// A list that fails is never read as "nothing there": the guard cannot tell,
// and the reconciler refuses.
func TestMetalLBGuard_AListThatFails(t *testing.T) {
	away := errors.New("the API server is away")
	noSuchKind := apierrors.NewGenericServerResponse(http.StatusNotFound, "get",
		schema.GroupResource{Group: "metallb.io", Resource: "ipaddresspools"}, "", "", 0, false)
	crd := &apiextensionsv1.CustomResourceDefinition{}
	crd.Name = "ipaddresspools.metallb.io"

	listFails := func(kind string, err error) interceptor.Funcs {
		return interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if list.GetObjectKind().GroupVersionKind().Kind == kind+"List" {
				return err
			}
			return c.List(ctx, list, opts...)
		}}
	}
	for _, kind := range metalLBKinds {
		if reason, err := metalLBUninstallBlocked(t, listFails(kind.one, away)); !errors.Is(err, away) {
			t.Errorf("the list of %s fails: %q, %v, want the error", kind.many, reason, err)
		}
	}

	// "No such kind" counts only when the CRD is not there.
	if reason, err := metalLBUninstallBlocked(t, listFails("IPAddressPool", noSuchKind), crd); err == nil ||
		!strings.Contains(err.Error(), "though the CRD ipaddresspools.metallb.io is there") {
		t.Errorf("the kind is not served and its CRD is there: %q, %v, want an error", reason, err)
	}
	unreadable := listFails("IPAddressPool", noSuchKind)
	unreadable.Get = func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return away
	}
	if reason, err := metalLBUninstallBlocked(t, unreadable); err == nil || !strings.Contains(err.Error(), away.Error()) {
		t.Errorf("the kind is not served and its CRD cannot be read: %q, %v, want an error", reason, err)
	}

	// Without its CRD a kind has no object, and the other kinds are still
	// looked at.
	reason, err := metalLBUninstallBlocked(t, listFails("IPAddressPool", noSuchKind),
		metalLBObject("BGPPeer", "metallb-system", "router"))
	if err != nil || !strings.HasPrefix(reason, "1 BGPPeer (metallb-system/router) exists") {
		t.Errorf("a CRD that is not there, and a BGPPeer: %q, %v, want the refusal for the BGPPeer", reason, err)
	}
}
