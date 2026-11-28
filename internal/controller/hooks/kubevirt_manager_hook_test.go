package hooks

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/operatorscheme"
)

var (
	vmGVK    = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachine"}
	imageGVK = schema.GroupVersionKind{Group: "kubevirt-manager.io", Version: "v1", Kind: "Image"}
)

// kubevirtManagerObjects is what kubevirt-manager v1.5.4 (bundled.yaml and
// crd.yaml, the version k4all v2.2-v2.6 pins) creates.
func kubevirtManagerObjects() []client.Object {
	ns := "kubevirt-manager"
	roles := []string{"kubevirt-manager", "kubevirt-manager-kccm", "kubevirt-manager-cas-workload", "kubevirt-manager-cas-management"}
	objs := make([]client.Object, 0, 4+2*len(roles))
	objs = append(objs,
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "kubevirt-manager"}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "kubevirt-manager"}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "kubevirt-manager"}},
		&apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: "images.kubevirt-manager.io"}},
	)
	for _, name := range roles {
		objs = append(objs,
			&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}},
			&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}})
	}
	return objs
}

// priorityClass is one of the two kubevirt-manager ships.
func priorityClass(name string) *unstructured.Unstructured {
	pc := &unstructured.Unstructured{}
	pc.SetAPIVersion("scheduling.k8s.io/v1")
	pc.SetKind("PriorityClass")
	pc.SetName(name)
	return pc
}

// virtualMachine is a VM in ns whose pods run with priorityClass ("" none).
func virtualMachine(ns, name, priorityClass string) *unstructured.Unstructured {
	vm := &unstructured.Unstructured{}
	vm.SetGroupVersionKind(vmGVK)
	vm.SetNamespace(ns)
	vm.SetName(name)
	spec := map[string]interface{}{"domain": map[string]interface{}{}}
	if priorityClass != "" {
		spec["priorityClassName"] = priorityClass
	}
	_ = unstructured.SetNestedMap(vm.Object, map[string]interface{}{"spec": spec}, "spec", "template")
	return vm
}

// kubevirtCluster is a fake cluster that knows KubeVirt's and
// kubevirt-manager's kinds, with objs in it. Its client has the manager's
// scheme (cmd/main.go), plus those kinds as unstructured, as the API server
// serves them: up to v0.6.0 this scheme had apiextensions/v1 and the
// manager's did not, and the image catalog CRD was never deleted (#45).
func kubevirtCluster(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	s := operatorscheme.New()
	for _, gvk := range []schema.GroupVersionKind{vmGVK, imageGVK} {
		s.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		s.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	return fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
}

// removeKubevirtManager runs the removal of kubevirt-manager as the
// reconciler does for management: Removed.
func removeKubevirtManager(t *testing.T, c client.Client) {
	t.Helper()
	hook, ok := NewRegistry(c, logr.Discard()).Get("kubevirt-manager").(Remover)
	if !ok {
		t.Fatal("kubevirt-manager has no hook that removes it")
	}
	if err := hook.Remove(context.Background(), k4allv1alpha1.ComponentSpec{Namespace: "kubevirt-manager"}, k4allv1alpha1.ClusterConfigSpec{}); err != nil {
		t.Fatal(err)
	}
}

func exists(t *testing.T, c client.Client, obj client.Object) bool {
	t.Helper()
	err := c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj)
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return true
}

// Hangar replaces kubevirt-manager (k4all v2.7.0): its console, service and
// cluster-wide roles go; the VMs it made stay as they are.
func TestKubevirtManagerRemoval_DeletesTheConsoleAndKeepsTheVMs(t *testing.T) {
	vm := virtualMachine("production", "web", "")
	c := kubevirtCluster(t, append(kubevirtManagerObjects(), vm)...)

	removeKubevirtManager(t, c)

	for _, obj := range kubevirtManagerObjects() {
		if _, crd := obj.(*apiextensionsv1.CustomResourceDefinition); crd {
			continue // its own test
		}
		if exists(t, c, obj) {
			t.Errorf("%T %s still there", obj, client.ObjectKeyFromObject(obj))
		}
	}
	if !exists(t, c, vm) {
		t.Error("the VM production/web was deleted")
	}
}

var imagesCRD = &apiextensionsv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: "images.kubevirt-manager.io"}}

// kubevirt-manager's image catalog (CRD images.kubevirt-manager.io) goes with
// it when nobody put an image in it.
func TestKubevirtManagerRemoval_DeletesAnEmptyImageCatalog(t *testing.T) {
	c := kubevirtCluster(t, kubevirtManagerObjects()...)

	removeKubevirtManager(t, c)

	if exists(t, c, imagesCRD.DeepCopy()) {
		t.Error("CRD images.kubevirt-manager.io kept with no image in it")
	}
}

// Images in the catalog are the user's: deleting the CRD would delete them.
func TestKubevirtManagerRemoval_KeepsAnImageCatalogWithImages(t *testing.T) {
	image := &unstructured.Unstructured{}
	image.SetGroupVersionKind(imageGVK)
	image.SetNamespace("default")
	image.SetName("fedora-cloud")
	c := kubevirtCluster(t, append(kubevirtManagerObjects(), image)...)

	removeKubevirtManager(t, c)

	if !exists(t, c, imagesCRD.DeepCopy()) {
		t.Error("CRD images.kubevirt-manager.io deleted with the image default/fedora-cloud in it")
	}
	if !exists(t, c, image) {
		t.Error("image default/fedora-cloud deleted")
	}
}

// logLines is a logger that keeps each Info line it is given, as its
// message followed by its key/value pairs.
func logLines() (logr.Logger, *[]string) {
	var lines []string
	return funcr.New(func(prefix, args string) {
		lines = append(lines, prefix+" "+args)
	}, funcr.Options{}), &lines
}

// sweepCatalog runs kubevirt-manager's sweep of an already Removed
// component on c, as the reconciler does at the operator's start.
func sweepCatalog(t *testing.T, c client.Client) ([]SweptCRD, []string) {
	t.Helper()
	log, lines := logLines()
	h := NewKubevirtManagerHook(c, log)
	return h.SweepRemoved(context.Background()), *lines
}

// crdDeletedLines are the lines of lines that say a CRD was deleted.
func crdDeletedLines(lines []string) []string {
	var deleted []string
	for _, l := range lines {
		if strings.Contains(l, `"msg"="CRD deleted"`) {
			deleted = append(deleted, l)
		}
	}
	return deleted
}

// The sweep says what it deleted: one Info line naming the CRD and why, and
// the CRD for the reconciler's Event (#51). Support can tell when it went.
func TestKubevirtManagerSweep_LogsTheCRDItDeletes(t *testing.T) {
	c := kubevirtCluster(t, imagesCRD.DeepCopy())

	swept, lines := sweepCatalog(t, c)

	if exists(t, c, imagesCRD.DeepCopy()) {
		t.Fatal("CRD images.kubevirt-manager.io kept with no image in it")
	}
	want := []SweptCRD{{Name: "images.kubevirt-manager.io", Reason: "no Image left"}}
	if !reflect.DeepEqual(swept, want) {
		t.Errorf("swept %+v, want %+v", swept, want)
	}
	deleted := crdDeletedLines(lines)
	if len(deleted) != 1 {
		t.Fatalf("%d \"CRD deleted\" lines, want one; log: %q", len(deleted), lines)
	}
	for _, kv := range []string{`"crd"="images.kubevirt-manager.io"`, `"reason"="no Image left"`} {
		if !strings.Contains(deleted[0], kv) {
			t.Errorf("the line %q does not say %s", deleted[0], kv)
		}
	}
}

// A sweep that deletes nothing says nothing was deleted: the catalog holds
// an image, or the CRD is gone already.
func TestKubevirtManagerSweep_SaysNothingWhenItDeletesNothing(t *testing.T) {
	image := &unstructured.Unstructured{}
	image.SetGroupVersionKind(imageGVK)
	image.SetNamespace("default")
	image.SetName("fedora-cloud")
	for name, c := range map[string]client.Client{
		"with an image": kubevirtCluster(t, imagesCRD.DeepCopy(), image),
		"CRD gone":      kubevirtCluster(t),
	} {
		t.Run(name, func(t *testing.T) {
			swept, lines := sweepCatalog(t, c)

			if len(swept) != 0 {
				t.Errorf("swept %+v, want nothing", swept)
			}
			if deleted := crdDeletedLines(lines); len(deleted) != 0 {
				t.Errorf("logged %q with nothing deleted", deleted)
			}
		})
	}
}

// kubevirt-manager's VM form sets priorityClassName to one of its two
// PriorityClasses. Without it a VM that names it can no longer start, nor
// move to another host (the new pod is refused): a class still named by a
// VM or a pod stays; an unused one goes.
func TestKubevirtManagerRemoval_KeepsThePriorityClassesVMsUse(t *testing.T) {
	stopped := virtualMachine("production", "db", "vm-standard")
	launcher := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "lab", Name: "virt-launcher-batch-x"},
		Spec:       corev1.PodSpec{PriorityClassName: "vm-preemptible", Containers: []corev1.Container{{Name: "compute", Image: "x"}}},
	}
	c := kubevirtCluster(t, append(kubevirtManagerObjects(),
		priorityClass("vm-standard"), priorityClass("vm-preemptible"), stopped, launcher)...)

	removeKubevirtManager(t, c)

	for _, name := range []string{"vm-standard", "vm-preemptible"} {
		if !exists(t, c, priorityClass(name)) {
			t.Errorf("PriorityClass %s deleted while in use", name)
		}
	}
}

func TestKubevirtManagerRemoval_DeletesUnusedPriorityClasses(t *testing.T) {
	c := kubevirtCluster(t, append(kubevirtManagerObjects(),
		priorityClass("vm-standard"), priorityClass("vm-preemptible"), virtualMachine("production", "web", ""))...)

	removeKubevirtManager(t, c)

	for _, name := range []string{"vm-standard", "vm-preemptible"} {
		if exists(t, c, priorityClass(name)) {
			t.Errorf("PriorityClass %s kept with nothing using it", name)
		}
	}
}

// kubevirtManagerNamespaceLeft is the namespace of kubevirt-manager as the
// removal finds it: its console, what Kubernetes puts in every namespace,
// and the console's pod that the garbage collector removes after it.
func kubevirtManagerNamespaceLeft(t *testing.T, c client.Client, ns string) {
	t.Helper()
	ctx := context.Background()
	owner := []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "gone", UID: "gone-uid"}}
	objs := []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "kubevirt-manager"}},
		&corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "kubevirt-manager"},
			Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 8080}}},
		},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "kube-root-ca.crt"}},
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "default"}},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "kubevirt-manager-x", OwnerReferences: owner},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "kubevirtmgr", Image: "x"}}},
		},
	}
	for _, o := range objs {
		if err := c.Create(ctx, o); err != nil {
			t.Fatalf("create %T %s: %v", o, o.GetName(), err)
		}
	}
}

func TestKubevirtManagerRemoval_DeletesTheNamespaceItLeaves(t *testing.T) {
	c, cfg := envtestClient(t)
	ns := envtestNamespace("kubevirt-manager-left")
	kubevirtManagerNamespaceLeft(t, c, ns)
	h := &KubevirtManagerHook{client: c, log: logr.Discard(), restConfig: cfg, namespace: ns,
		settle: 2 * time.Second, poll: 200 * time.Millisecond}

	if err := h.Remove(context.Background(), k4allv1alpha1.ComponentSpec{}, k4allv1alpha1.ClusterConfigSpec{}); err != nil {
		t.Fatal(err)
	}
	if !deleting(t, c, ns) {
		t.Errorf("namespace %s kept, holding only what kubevirt-manager left", ns)
	}
}

// kubevirt-manager reads optional ConfigMaps and a Secret the user creates in
// its namespace (auth-config, oauth-config, auth-secret, prometheus-config):
// they and their namespace stay.
func TestKubevirtManagerRemoval_KeepsANamespaceWithTheUsersObjects(t *testing.T) {
	c, cfg := envtestClient(t)
	ns := envtestNamespace("kubevirt-manager-configured")
	kubevirtManagerNamespaceLeft(t, c, ns)
	mine := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "auth-config"}}
	if err := c.Create(context.Background(), mine); err != nil {
		t.Fatal(err)
	}
	h := &KubevirtManagerHook{client: c, log: logr.Discard(), restConfig: cfg, namespace: ns,
		settle: time.Second, poll: 200 * time.Millisecond}

	if err := h.Remove(context.Background(), k4allv1alpha1.ComponentSpec{}, k4allv1alpha1.ClusterConfigSpec{}); err != nil {
		t.Fatal(err)
	}
	if deleting(t, c, ns) {
		t.Errorf("namespace %s deleted with ConfigMap auth-config in it", ns)
	}
	if !exists(t, c, mine) {
		t.Error("ConfigMap auth-config deleted")
	}
}

// legacyIngress is the Ingress k4all 1.x wrote for kubevirt-manager
// (virt-ingress-routes.yaml), as migration 1 left it: class traefik, two
// hosts, each routed to the console's Service.
func legacyIngress(ns string) *networkingv1.Ingress {
	traefik := "traefik"
	prefix := networkingv1.PathTypePrefix
	rule := func(host string) networkingv1.IngressRule {
		return networkingv1.IngressRule{Host: host, IngressRuleValue: networkingv1.IngressRuleValue{
			HTTP: &networkingv1.HTTPIngressRuleValue{Paths: []networkingv1.HTTPIngressPath{{
				Path: "/", PathType: &prefix,
				Backend: networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{
					Name: "kubevirt-manager", Port: networkingv1.ServiceBackendPort{Number: 8080},
				}},
			}}},
		}}
	}
	return &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns, Name: "kubevirt-manager",
			Annotations: map[string]string{"k4all.magesgate.com/migrated-from-class": "nginx"},
		},
		Spec: networkingv1.IngressSpec{
			IngressClassName: &traefik,
			Rules:            []networkingv1.IngressRule{rule("kubevirt.192.0.2.10.nip.io"), rule("kubevirt.node.example.com")},
		},
	}
}

// withBackend is ing with one more path, to the Service service.
func withBackend(ing *networkingv1.Ingress, service string) *networkingv1.Ingress {
	ing = ing.DeepCopy()
	path := ing.Spec.Rules[0].HTTP.Paths[0]
	path.Path = "/" + service
	path.Backend = networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{
		Name: service, Port: networkingv1.ServiceBackendPort{Number: 80},
	}}
	ing.Spec.Rules[0].HTTP.Paths = append(ing.Spec.Rules[0].HTTP.Paths, path)
	return ing
}

// On a cluster restored from 1.x the namespace also holds the Ingress 1.x
// wrote. Once the console's Service is gone its hosts answer 404, and it
// kept the namespace: it goes with the console (#53). An Ingress that routes
// anywhere else, or has another name, is the user's and stays.
func TestKubevirtManagerRemoval_DeletesTheIngress1xWrote(t *testing.T) {
	ns := "kubevirt-manager"
	renamed := legacyIngress(ns)
	renamed.Name = "my-console"
	defaultOnly := legacyIngress(ns)
	defaultOnly.Spec.Rules = nil
	defaultOnly.Spec.DefaultBackend = &networkingv1.IngressBackend{Service: &networkingv1.IngressServiceBackend{
		Name: "kubevirt-manager", Port: networkingv1.ServiceBackendPort{Number: 8080},
	}}
	toResource := withBackend(legacyIngress(ns), "x")
	toResource.Spec.Rules[0].HTTP.Paths[1].Backend = networkingv1.IngressBackend{
		Resource: &corev1.TypedLocalObjectReference{Kind: "StorageBucket", Name: "assets"},
	}
	noBackend := legacyIngress(ns)
	noBackend.Spec.Rules = nil
	for name, tc := range map[string]struct {
		ingress *networkingv1.Ingress
		deleted bool
	}{
		"the 1.x Ingress":            {legacyIngress(ns), true},
		"its default backend only":   {defaultOnly, true},
		"another Service too":        {withBackend(legacyIngress(ns), "grafana"), false},
		"a resource backend too":     {toResource, false},
		"no backend":                 {noBackend, false},
		"another name, same backend": {renamed, false},
	} {
		t.Run(name, func(t *testing.T) {
			c := kubevirtCluster(t, append(kubevirtManagerObjects(), tc.ingress)...)

			removeKubevirtManager(t, c)

			if got := !exists(t, c, tc.ingress.DeepCopy()); got != tc.deleted {
				t.Errorf("Ingress %s/%s deleted: %v, want %v", ns, tc.ingress.Name, got, tc.deleted)
			}
		})
	}
}

// The namespace of a cluster restored from 1.x: what the removal finds, and
// the 1.x Ingress. With the Ingress gone nothing is left, and the namespace
// goes; with an Ingress of the user's it stays.
func TestKubevirtManagerRemoval_DeletesTheNamespaceThe1xIngressKept(t *testing.T) {
	for name, tc := range map[string]struct {
		users   bool
		emptied bool
	}{
		"only the 1.x Ingress":         {users: false, emptied: true},
		"and an Ingress of the user's": {users: true, emptied: false},
	} {
		t.Run(name, func(t *testing.T) {
			c, cfg := envtestClient(t)
			ns := envtestNamespace("kubevirt-manager-1x")
			kubevirtManagerNamespaceLeft(t, c, ns)
			legacy := legacyIngress(ns)
			objs := []client.Object{legacy}
			mine := withBackend(legacyIngress(ns), "grafana")
			mine.Name = "grafana"
			if tc.users {
				objs = append(objs, mine)
			}
			for _, o := range objs {
				if err := c.Create(context.Background(), o); err != nil {
					t.Fatal(err)
				}
			}
			h := &KubevirtManagerHook{client: c, log: logr.Discard(), restConfig: cfg, namespace: ns,
				settle: time.Second, poll: 200 * time.Millisecond}

			if err := h.Remove(context.Background(), k4allv1alpha1.ComponentSpec{}, k4allv1alpha1.ClusterConfigSpec{}); err != nil {
				t.Fatal(err)
			}
			if exists(t, c, legacy.DeepCopy()) {
				t.Errorf("the 1.x Ingress %s/kubevirt-manager kept", ns)
			}
			if got := deleting(t, c, ns); got != tc.emptied {
				t.Errorf("namespace %s deleted: %v, want %v", ns, got, tc.emptied)
			}
			if tc.users && !exists(t, c, mine.DeepCopy()) {
				t.Errorf("the user's Ingress %s/grafana deleted", ns)
			}
		})
	}
}

// kubevirt-manager Removed by v0.6.0 or v0.6.1 on a cluster restored from
// 1.x: Remove does not run again, and the 1.x Ingress kept the namespace.
// The sweep at the operator's start deletes both (#53).
func TestKubevirtManagerSweep_DeletesThe1xIngressAndItsNamespace(t *testing.T) {
	c, cfg := envtestClient(t)
	ns := envtestNamespace("kubevirt-manager-swept")
	ctx := context.Background()
	for _, o := range []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "kube-root-ca.crt"}},
		legacyIngress(ns),
	} {
		if err := c.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	h := &KubevirtManagerHook{client: c, log: logr.Discard(), restConfig: cfg, namespace: ns,
		settle: time.Second, poll: 200 * time.Millisecond}

	h.SweepRemoved(ctx)

	if exists(t, c, legacyIngress(ns)) {
		t.Errorf("the 1.x Ingress %s/kubevirt-manager kept", ns)
	}
	if !deleting(t, c, ns) {
		t.Errorf("namespace %s kept, holding nothing", ns)
	}
}

// Most clusters: Remove deleted the namespace. The sweep does not look in it.
func TestKubevirtManagerSweep_NoNamespaceNothingToDo(t *testing.T) {
	c := kubevirtCluster(t)
	reads := 0
	h := NewKubevirtManagerHook(interceptor.NewClient(c.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*networkingv1.Ingress); ok {
				reads++
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	}), logr.Discard())

	h.SweepRemoved(context.Background())

	if reads != 0 {
		t.Errorf("the sweep read the Ingress %d times with no namespace", reads)
	}
}
