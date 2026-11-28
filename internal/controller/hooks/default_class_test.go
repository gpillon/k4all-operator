package hooks

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/operatorscheme"
)

// topolvmRelease is the topolvm component with the release's values: its
// class is the default (isDefaultClass true).
var topolvmRelease = k4allv1alpha1.ComponentSpec{
	Type: k4allv1alpha1.ComponentTypeHelm, Version: "17.3.1", Namespace: topolvmNamespace,
	Values: &apiextensionsv1.JSON{Raw: []byte(`{"storageClasses":[{"name":"topolvm-provisioner","storageClass":{` +
		`"fsType":"xfs","isDefaultClass":true,"volumeBindingMode":"WaitForFirstConsumer","allowVolumeExpansion":true}}]}`)},
}

// handover is a cluster for the default-class handover: the fake API server
// with topolvm-provisioner as helm made it, the TopoLVM and NFS hooks, and a
// record of every write to a StorageClass with the defaults after it.
type handover struct {
	t      *testing.T
	c      client.Client
	topo   *TopolvmHook
	nfs    *NFSHook
	writes []string
	// applied is what TopoLVM was last applied from: its ValuesState and the
	// ClusterConfig's storage (both in its appliedHash).
	applied string
}

// helmTopolvmClass is topolvm-provisioner as helm makes it with the
// release's values: the default.
func helmTopolvmClass() *storagev1.StorageClass {
	wffc := storagev1.VolumeBindingWaitForFirstConsumer
	return &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{Name: topolvmStorageClass,
			Annotations: map[string]string{defaultClassAnnotation: "true"}},
		Provisioner: "topolvm.io", VolumeBindingMode: &wffc,
	}
}

func newHandover(t *testing.T) *handover {
	t.Helper()
	return newHandoverOn(t, fake.NewClientBuilder().WithScheme(operatorscheme.New()).WithReturnManagedFields().WithObjects(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: topolvmNamespace}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nfsNamespace}},
		helmTopolvmClass(),
	).Build())
}

// newHandoverOn is a handover on base, a cluster with the namespaces and
// topolvm-provisioner.
func newHandoverOn(t *testing.T, base client.WithWatch) *handover {
	t.Helper()
	ho := &handover{t: t}
	record := func(what string) {
		ho.writes = append(ho.writes, what+" -> "+strings.Join(ho.defaults(base), ","))
		if len(ho.defaults(base)) == 0 {
			t.Errorf("no default StorageClass after %s (writes: %v)", what, ho.writes)
		}
	}
	ho.c = interceptor.NewClient(base, interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			if err := c.Apply(ctx, obj, opts...); err != nil {
				return err
			}
			if name, ok := appliedClass(obj); ok {
				record("apply " + name)
			}
			return nil
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if err := c.Delete(ctx, obj, opts...); err != nil {
				return err
			}
			_, typed := obj.(*storagev1.StorageClass)
			if typed || obj.GetObjectKind().GroupVersionKind().Kind == "StorageClass" {
				record("delete " + obj.GetName())
			}
			return nil
		},
	})
	ho.topo = NewTopolvmHook(ho.c, logr.Discard())
	ho.nfs = NewNFSHook(ho.c, logr.Discard())
	ho.nfs.dial = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("no server in tests") }
	return ho
}

// appliedClass is the name of the StorageClass an apply writes.
func appliedClass(obj runtime.ApplyConfiguration) (string, bool) {
	u, ok := obj.(interface{ GetKind() string })
	named, ok2 := obj.(interface{ GetName() string })
	if !ok || !ok2 || u.GetKind() != "StorageClass" {
		return "", false
	}
	return named.GetName(), true
}

// defaults lists, sorted, the default classes of the cluster.
func (ho *handover) defaults(c client.Client) []string {
	list := &storagev1.StorageClassList{}
	if err := c.List(context.Background(), list); err != nil {
		ho.t.Fatal(err)
	}
	var out []string
	for _, sc := range list.Items {
		if sc.Annotations[defaultClassAnnotation] == annotationTrue {
			out = append(out, sc.Name)
		}
	}
	sort.Strings(out)
	return out
}

// reconcile runs what one reconcile of the release does for the two
// components, in order: TopoLVM is applied again (PreInstall, then helm
// writing its chart value) when its appliedHash changes, then each hook's
// Sync. It returns the Waiting reasons.
func (ho *handover) reconcile(config k4allv1alpha1.ClusterConfigSpec, order ...string) []string {
	ho.t.Helper()
	ctx := context.Background()
	var waits []string
	note := func(err error) {
		var w Waiting
		switch {
		case errors.As(err, &w):
			waits = append(waits, w.Reason)
		case err != nil:
			ho.t.Fatalf("hook: %v", err)
		}
	}
	for _, component := range order {
		switch component {
		case "topolvm":
			state, err := ho.topo.ClusterInputs(ctx, topolvmRelease, config)
			if err != nil {
				ho.t.Fatal(err)
			}
			if hash := fmt.Sprintf("%s|%v", state, config.Storage); hash != ho.applied {
				values, err := ho.topo.PreInstall(ctx, "topolvm", topolvmRelease, config, map[string]interface{}{})
				if err != nil {
					ho.t.Fatal(err)
				}
				ho.helmApplies(values)
				ho.applied = hash
			}
			_, err = ho.topo.Sync(ctx, topolvmRelease, config)
			note(err)
		case "nfs":
			_, err := ho.nfs.Sync(ctx, k4allv1alpha1.ComponentSpec{}, config)
			note(err)
		}
	}
	return waits
}

// helmApplies is helm's upgrade of TopoLVM with the hook's values on the
// release's: the class's default annotation from isDefaultClass.
func (ho *handover) helmApplies(values map[string]interface{}) {
	ho.t.Helper()
	isDefault := true
	if classes, ok := values["storageClasses"].([]interface{}); ok {
		for _, c := range classes {
			entry, _ := c.(map[string]interface{})
			class, _ := entry["storageClass"].(map[string]interface{})
			if entry["name"] == topolvmStorageClass {
				isDefault, _ = class["isDefaultClass"].(bool)
			}
		}
	}
	patch := fmt.Sprintf(`{"metadata":{"annotations":{%q:%q}}}`, defaultClassAnnotation, fmt.Sprint(isDefault))
	sc := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: topolvmStorageClass}}
	if err := ho.c.Patch(context.Background(), sc, client.RawPatch(types.MergePatchType, []byte(patch))); err != nil {
		ho.t.Fatal(err)
	}
	ho.writes = append(ho.writes, fmt.Sprintf("helm topolvm-provisioner=%v -> %s", isDefault,
		strings.Join(ho.defaults(ho.c), ",")))
	if len(ho.defaults(ho.c)) == 0 {
		ho.t.Errorf("no default StorageClass after helm (writes: %v)", ho.writes)
	}
}

// settle runs reconciles until the defaults stop changing.
func (ho *handover) settle(config k4allv1alpha1.ClusterConfigSpec, order ...string) []string {
	ho.t.Helper()
	var waits []string
	for range 5 {
		before := ho.defaults(ho.c)
		waits = ho.reconcile(config, order...)
		if slices.Equal(before, ho.defaults(ho.c)) {
			return waits
		}
	}
	ho.t.Fatalf("the defaults never settle: %v", ho.writes)
	return nil
}

// firstWrite is the index of the first write matching prefix, -1 if none.
func (ho *handover) firstWrite(prefix string) int {
	return slices.IndexFunc(ho.writes, func(w string) bool { return strings.HasPrefix(w, prefix) })
}

func nfsConfig(defaultClass string, names ...string) k4allv1alpha1.ClusterConfigSpec {
	config := k4allv1alpha1.ClusterConfigSpec{Features: k4allv1alpha1.FeaturesConfig{NFS: &k4allv1alpha1.NFSConfig{Enabled: true}}}
	for _, name := range names {
		config.Features.NFS.Classes = append(config.Features.NFS.Classes,
			k4allv1alpha1.NFSClass{Name: name, Server: name + ".example.lan", Share: "/k8s"})
	}
	if defaultClass != "" {
		config.Storage = &k4allv1alpha1.StorageConfig{DefaultClass: defaultClass}
	}
	return config
}

// The handover never leaves the cluster without a default (newHandover
// checks after every write), whichever component the reconcile applies
// first: the named class gets its annotation, and only then TopoLVM's chart
// value goes false; moving or clearing the default, the new one first.
func TestDefaultClassHandover(t *testing.T) {
	for _, order := range [][]string{{"topolvm", "nfs"}, {"nfs", "topolvm"}} {
		t.Run(strings.Join(order, "-then-"), func(t *testing.T) {
			ho := newHandover(t)

			By := func(what string) { ho.writes = append(ho.writes, "== "+what) }
			By("absent")
			ho.settle(nfsConfig("", testClass, "nas2"), order...)
			if got := ho.defaults(ho.c); !slices.Equal(got, []string{topolvmStorageClass}) {
				t.Fatalf("absent: defaults %v, want TopoLVM's alone", got)
			}

			By("set")
			mark := len(ho.writes)
			ho.settle(nfsConfig(testClass, testClass, "nas2"), order...)
			if got := ho.defaults(ho.c); !slices.Equal(got, []string{testClass}) {
				t.Fatalf("set: defaults %v, want nas alone (writes %v)", got, ho.writes)
			}
			set := ho.writes[mark:]
			nasFirst := slices.IndexFunc(set, func(w string) bool { return strings.HasPrefix(w, "apply nas -> nas") })
			topoFalse := slices.IndexFunc(set, func(w string) bool { return strings.HasPrefix(w, "helm topolvm-provisioner=false") })
			if nasFirst < 0 || topoFalse < nasFirst {
				t.Errorf("set: want nas annotated, then TopoLVM's chart value false: %v", set)
			}

			By("moved")
			mark = len(ho.writes)
			ho.settle(nfsConfig("nas2", testClass, "nas2"), order...)
			if got := ho.defaults(ho.c); !slices.Equal(got, []string{"nas2"}) {
				t.Fatalf("moved: defaults %v, want nas2 alone (writes %v)", got, ho.writes)
			}
			moved := ho.writes[mark:]
			if slices.ContainsFunc(moved, func(w string) bool { return strings.HasPrefix(w, "helm topolvm-provisioner=true") }) {
				t.Errorf("moved between NFS classes: TopoLVM was the default again: %v", moved)
			}

			By("cleared")
			mark = len(ho.writes)
			ho.settle(nfsConfig("", testClass, "nas2"), order...)
			if got := ho.defaults(ho.c); !slices.Equal(got, []string{topolvmStorageClass}) {
				t.Fatalf("cleared: defaults %v, want TopoLVM's alone (writes %v)", got, ho.writes)
			}
			cleared := ho.writes[mark:]
			topoTrue := slices.IndexFunc(cleared, func(w string) bool { return strings.HasPrefix(w, "helm topolvm-provisioner=true") })
			nas2Off := slices.IndexFunc(cleared, func(w string) bool {
				return strings.HasPrefix(w, "apply nas2 -> ") && !strings.Contains(w, "nas2,") && !strings.HasSuffix(w, "nas2")
			})
			if topoTrue < 0 || nas2Off < topoTrue {
				t.Errorf("cleared: want TopoLVM's chart value true, then nas2's annotation gone: %v", cleared)
			}
			t.Logf("writes, each with the defaults after it:\n%s", strings.Join(ho.writes, "\n"))
		})
	}
}

// A class that does not exist yet (ceph-rbd before Rook makes it) leaves
// TopoLVM the default, and TopoLVM's message says what it waits for; once
// the class is there the handover runs, with no further change.
func TestDefaultClassHandover_WaitsForTheClass(t *testing.T) {
	ho := newHandover(t)
	config := nfsConfig(cephStorageClassName)
	waits := ho.settle(config, "topolvm", "nfs")
	if got := ho.defaults(ho.c); !slices.Equal(got, []string{topolvmStorageClass}) {
		t.Fatalf("defaults %v, want TopoLVM's while ceph-rbd is not there", got)
	}
	if len(waits) != 1 || !strings.Contains(waits[0], "until StorageClass ceph-rbd exists") {
		t.Errorf("waits %q, want TopoLVM's message about ceph-rbd", waits)
	}

	// Rook's seed: ceph-rbd, as the Rook hook creates it.
	if err := ho.c.Create(context.Background(), cephStorageClass(rookPlan{PoolSize: 3}),
		client.FieldOwner(seedFieldManager)); err != nil {
		t.Fatal(err)
	}
	if waits := ho.settle(config, "topolvm", "nfs"); len(waits) != 0 {
		t.Errorf("waits %q once ceph-rbd exists", waits)
	}
	if got := ho.defaults(ho.c); !slices.Equal(got, []string{cephStorageClassName}) {
		t.Fatalf("defaults %v, want ceph-rbd alone (writes %v)", got, ho.writes)
	}
	cephOn := ho.firstWrite("apply ceph-rbd")
	topoFalse := ho.firstWrite("helm topolvm-provisioner=false")
	if cephOn < 0 || topoFalse < cephOn {
		t.Errorf("want ceph-rbd annotated, then TopoLVM's chart value false: %v", ho.writes)
	}

	// Back to TopoLVM: the annotation k4all put on ceph-rbd goes, after.
	ho.settle(nfsConfig(""), "topolvm", "nfs")
	if got := ho.defaults(ho.c); !slices.Equal(got, []string{topolvmStorageClass}) {
		t.Fatalf("cleared: defaults %v, want TopoLVM's alone (writes %v)", got, ho.writes)
	}
	sc := &storagev1.StorageClass{}
	if err := ho.c.Get(context.Background(), types.NamespacedName{Name: cephStorageClassName}, sc); err != nil {
		t.Fatal(err)
	}
	if _, has := sc.Annotations[defaultClassAnnotation]; has {
		t.Errorf("ceph-rbd annotations %v: want k4all's default annotation removed", sc.Annotations)
	}
	if sc.Annotations["description"] == "" {
		t.Errorf("ceph-rbd annotations %v: the seed's description is gone", sc.Annotations)
	}
}

// With nothing set TopoLVM's values and hash stay as before spec.storage:
// no apply of TopoLVM at the operator upgrade.
func TestTopolvmHook_ValuesAsBeforeWithoutADefaultClass(t *testing.T) {
	ho := newHandover(t)
	state, err := ho.topo.ClusterInputs(context.Background(), topolvmRelease, k4allv1alpha1.ClusterConfigSpec{})
	if err != nil || state != "" {
		t.Errorf("ClusterInputs %q, %v: want empty", state, err)
	}
	values, err := ho.topo.PreInstall(context.Background(), "topolvm", topolvmRelease,
		k4allv1alpha1.ClusterConfigSpec{}, map[string]interface{}{})
	if err != nil {
		t.Fatal(err)
	}
	if len(values) != 0 {
		t.Errorf("PreInstall values %v, want none: the release's apply", values)
	}
}

// On a real API server, a watch on StorageClasses sees every state the
// handover goes through: never one without a default, from absent to set,
// moved, cleared, and to ceph-rbd and back.
func TestDefaultClassHandover_AWatchNeverSeesZeroDefaults(t *testing.T) {
	nfsEnvtest(t)
	_, cfg := envtestClient(t)
	base, err := client.NewWithWatch(cfg, client.Options{Scheme: operatorscheme.New()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := client.IgnoreAlreadyExists(base.Create(ctx,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: topolvmNamespace}})); err != nil {
		t.Fatal(err)
	}
	if err := base.Create(ctx, helmTopolvmClass()); err != nil {
		t.Fatal(err)
	}

	w, err := base.Watch(ctx, &storagev1.StorageClassList{})
	if err != nil {
		t.Fatal(err)
	}
	type seen struct {
		events  int
		zero    []string
		history []string
	}
	results := make(chan seen, 1)
	const marker = "zz-watch-end"
	go func() {
		defaults := map[string]bool{}
		var s seen
		for ev := range w.ResultChan() {
			sc, ok := ev.Object.(*storagev1.StorageClass)
			if !ok {
				continue
			}
			if sc.Name == marker {
				break
			}
			s.events++
			if ev.Type == "DELETED" {
				delete(defaults, sc.Name)
			} else {
				defaults[sc.Name] = sc.Annotations[defaultClassAnnotation] == "true"
			}
			var on []string
			for name, isDefault := range defaults {
				if isDefault {
					on = append(on, name)
				}
			}
			sort.Strings(on)
			step := fmt.Sprintf("%s %s -> %v", ev.Type, sc.Name, on)
			s.history = append(s.history, step)
			if len(on) == 0 {
				s.zero = append(s.zero, step)
			}
		}
		results <- s
	}()

	ho := newHandoverOn(t, base)
	order := []string{"topolvm", "nfs"}
	ho.settle(nfsConfig("", testClass, "nas2"), order...)
	ho.settle(nfsConfig(testClass, testClass, "nas2"), order...)
	ho.settle(nfsConfig("nas2", testClass, "nas2"), order...)
	ho.settle(nfsConfig("", testClass, "nas2"), order...)
	if err := base.Create(ctx, cephStorageClass(rookPlan{PoolSize: 3}), client.FieldOwner(seedFieldManager)); err != nil {
		t.Fatal(err)
	}
	ho.settle(nfsConfig(cephStorageClassName, testClass, "nas2"), order...)
	ho.settle(nfsConfig("", testClass, "nas2"), order...)
	if got := ho.defaults(base); !slices.Equal(got, []string{topolvmStorageClass}) {
		t.Errorf("defaults at the end %v, want TopoLVM's alone", got)
	}

	// The watch has seen every write once it sees one made after them.
	if err := base.Create(ctx, &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: marker},
		Provisioner: "example.com/none"}); err != nil {
		t.Fatal(err)
	}
	var s seen
	select {
	case s = <-results:
	case <-time.After(2 * time.Minute):
		t.Fatal("the watch never saw the last write")
	}
	w.Stop()
	if s.events == 0 {
		t.Fatal("the watch saw nothing")
	}
	if len(s.zero) > 0 {
		t.Errorf("the watch saw no default StorageClass at %v\nhistory:\n%s", s.zero, strings.Join(s.history, "\n"))
	}
}

// The default entry removed in the same change that clears the default:
// its class goes only once TopoLVM is the default again.
func TestDefaultClassHandover_RemovedWithTheDefault(t *testing.T) {
	for _, order := range [][]string{{"topolvm", "nfs"}, {"nfs", "topolvm"}} {
		t.Run(strings.Join(order, "-then-"), func(t *testing.T) {
			ho := newHandover(t)
			ho.settle(nfsConfig(testClass, testClass), order...)
			ho.settle(nfsConfig(""), order...)
			if got := ho.defaults(ho.c); !slices.Equal(got, []string{topolvmStorageClass}) {
				t.Fatalf("defaults %v, want TopoLVM's alone (writes %v)", got, ho.writes)
			}
			if i, j := ho.firstWrite("helm topolvm-provisioner=true -> nas,"), ho.firstWrite("delete nas"); j < 0 || i < 0 || j < i {
				t.Errorf("want TopoLVM the default again, then nas deleted: %v", ho.writes)
			}
		})
	}
}
