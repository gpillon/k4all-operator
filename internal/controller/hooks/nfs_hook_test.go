package hooks

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// nfsCRDs are the APIs the NFS hook uses besides Kubernetes' own: CDI's
// StorageProfile, the snapshot class and contents.
var nfsCRDs = []string{
	filepath.Join("testdata", "crds", "cdi.kubevirt.io_storageprofiles.yaml"),
	filepath.Join("testdata", "crds", "snapshot.storage.k8s.io_volumesnapshotclasses.yaml"),
	filepath.Join("testdata", "crds", "snapshot.storage.k8s.io_volumesnapshotcontents.yaml"),
}

var nfsCRDNames = []string{
	"storageprofiles.cdi.kubevirt.io",
	"volumesnapshotclasses.snapshot.storage.k8s.io",
	"volumesnapshotcontents.snapshot.storage.k8s.io",
}

// nfsEnvtest is the package's envtest with the csi-nfs namespace and, for
// the test, the CRDs of nfsCRDs; the test's StorageClasses, PVs and the
// hook's objects are deleted when it ends, then the CRDs.
func nfsEnvtest(t *testing.T) client.Client {
	t.Helper()
	c, cfg := envtestClient(t)
	ctx := context.Background()
	if err := client.IgnoreAlreadyExists(c.Create(ctx,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nfsNamespace}})); err != nil {
		t.Fatal(err)
	}
	opts := envtest.CRDInstallOptions{Paths: nfsCRDs, ErrorIfPathMissing: true}
	if _, err := envtest.InstallCRDs(cfg, opts); err != nil {
		t.Fatalf("install the NFS hook's CRDs: %v", err)
	}
	t.Cleanup(func() {
		for _, kind := range []struct{ apiVersion, kind, namespace string }{
			{"storage.k8s.io/v1", "StorageClass", ""},
			{"v1", "PersistentVolume", ""},
			{"v1", "Secret", nfsNamespace},
			{"v1", "ConfigMap", nfsNamespace},
			{"v1", "PersistentVolumeClaim", nfsNamespace},
			{"v1", "Pod", nfsNamespace},
			{"apps/v1", "Deployment", nfsNamespace},
			{"v1", "Node", ""},
		} {
			items, err := listAll(ctx, c, kind.apiVersion, kind.kind)
			if err != nil {
				t.Errorf("list %ss: %v", kind.kind, err)
			}
			for i := range items {
				obj := &items[i]
				if kind.namespace != "" && obj.GetNamespace() != kind.namespace {
					continue
				}
				if kind.kind == "ConfigMap" && obj.GetName() == "kube-root-ca.crt" {
					continue
				}
				if len(obj.GetFinalizers()) > 0 {
					obj.SetFinalizers(nil)
					_ = c.Update(ctx, obj)
				}
				_ = c.Delete(ctx, obj, client.GracePeriodSeconds(0))
			}
		}
		if err := envtest.UninstallCRDs(cfg, opts); err != nil {
			t.Errorf("uninstall the NFS hook's CRDs: %v", err)
		}
		for _, name := range nfsCRDNames {
			crd := newObject("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", name)
			err := wait.PollUntilContextTimeout(ctx, 100*time.Millisecond, time.Minute, true,
				func(ctx context.Context) (bool, error) {
					return apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(crd), crd)), nil
				})
			if err != nil {
				t.Errorf("CRD %s still there: %v", name, err)
			}
		}
	})
	return c
}

// testNFSHook is an NFS hook on c whose probe finds no server: the probes
// end at once, unreachable, and make nothing.
func testNFSHook(c client.Client) *NFSHook {
	h := NewNFSHook(c, logr.Discard())
	h.dial = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("connection refused")
	}
	return h
}

func syncNFS(t *testing.T, h *NFSHook, config k4allv1alpha1.ClusterConfigSpec) time.Duration {
	t.Helper()
	after, err := h.Sync(context.Background(), k4allv1alpha1.ComponentSpec{}, config)
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	return after
}

// withEntries is an nfs ClusterConfig with these classes.
func withEntries(entries ...k4allv1alpha1.NFSClass) k4allv1alpha1.ClusterConfigSpec {
	return k4allv1alpha1.ClusterConfigSpec{Features: k4allv1alpha1.FeaturesConfig{
		NFS: &k4allv1alpha1.NFSConfig{Enabled: true, Classes: entries},
	}}
}

func getClass(t *testing.T, c client.Client, name string) *unstructured.Unstructured {
	t.Helper()
	return getObject(t, c, "storage.k8s.io/v1", "StorageClass", "", name)
}

func classMountOptions(t *testing.T, sc *unstructured.Unstructured) []string {
	t.Helper()
	opts, _, _ := unstructured.NestedStringSlice(sc.Object, "mountOptions")
	return opts
}

func secretOptions(t *testing.T, c client.Client, entry string) string {
	t.Helper()
	s := &corev1.Secret{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: nfsNamespace, Name: entry + "-mount-options"}, s); err != nil {
		t.Fatalf("get the Secret of %s: %v", entry, err)
	}
	return string(s.Data["mountOptions"])
}

// appliers lists the managers that applied obj.
func appliers(obj client.Object) []string {
	var out []string
	for _, e := range obj.GetManagedFields() {
		if e.Operation == metav1.ManagedFieldsOperationApply {
			out = append(out, e.Manager)
		}
	}
	return out
}

// The class and the Secret belong to k4all-operator, every field: one
// changed by hand comes back at the next Sync, in place.
func TestNFSHook_OwnsTheClassAndTheSecret(t *testing.T) {
	c := nfsEnvtest(t)
	h := testNFSHook(c)
	config := withEntries(nasEntry())
	syncNFS(t, h, config)

	sc := getClass(t, c, testClass)
	if got := appliers(sc); !slices.Equal(got, []string{"k4all-operator"}) {
		t.Errorf("StorageClass applied by %v, want k4all-operator", got)
	}
	secret := getObject(t, c, "v1", "Secret", nfsNamespace, "nas-mount-options")
	if got := appliers(secret); !slices.Equal(got, []string{"k4all-operator"}) {
		t.Errorf("Secret applied by %v, want k4all-operator", got)
	}
	if got := secretOptions(t, c, testClass); got != "nfsvers=4.1,hard" {
		t.Errorf("Secret mountOptions %q, want nfsvers=4.1,hard", got)
	}
	uid := sc.GetUID()

	// kubectl edit: other mount options, another description.
	edited := sc.DeepCopy()
	edited.Object["mountOptions"] = []interface{}{"nfsvers=3", "soft"}
	edited.SetAnnotations(map[string]string{"description": "edited", k4allv1alpha1.NFSClassAnnotation: testClass})
	edited.SetLabels(map[string]string{componentLabel: NFSComponent})
	if err := c.Update(context.Background(), edited, client.FieldOwner("kubectl-edit")); err != nil {
		t.Fatal(err)
	}
	syncNFS(t, h, config)
	sc = getClass(t, c, testClass)
	if got := classMountOptions(t, sc); !slices.Equal(got, []string{"nfsvers=4.1", "hard"}) {
		t.Errorf("mountOptions %v after Sync, want k4all's back", got)
	}
	if got := sc.GetAnnotations()["description"]; !strings.HasPrefix(got, "NFS on nas.example.lan") {
		t.Errorf("description %q after Sync, want k4all's back", got)
	}
	if sc.GetUID() != uid {
		t.Error("the class was recreated for a mutable field")
	}
}

// cdiProfile creates the StorageProfile CDI makes for a class, with spec.
func cdiProfile(t *testing.T, c client.Client, name string, spec map[string]interface{}) {
	t.Helper()
	p := newObject(storageProfileAPIVersion, storageProfileKind, "", name)
	p.Object["spec"] = spec
	if err := c.Create(context.Background(), p); err != nil {
		t.Fatalf("CDI: create the StorageProfile %s: %v", name, err)
	}
}

func profileSpec(t *testing.T, c client.Client, name string) map[string]interface{} {
	t.Helper()
	p := getObject(t, c, storageProfileAPIVersion, storageProfileKind, "", name)
	spec, _, _ := unstructured.NestedMap(p.Object, "spec")
	return spec
}

func savedProfileExists(t *testing.T, c client.Client, entry string) bool {
	t.Helper()
	u, err := getUnstructured(context.Background(), c, "v1", "ConfigMap", nfsNamespace, entry+"-storageprofile-saved")
	if err != nil {
		t.Fatal(err)
	}
	return u != nil
}

// A change of subDir, reclaimPolicy, onDelete or mountPermissions recreates
// the class (immutable parameters, reclaimPolicy); each time the spec the
// admin gave its StorageProfile is saved, and put back on the empty profile
// CDI makes for the new class.
func TestNFSHook_RecreatesTheClassAndKeepsItsStorageProfile(t *testing.T) {
	c := nfsEnvtest(t)
	h := testNFSHook(c)
	e := nasEntry()
	syncNFS(t, h, withEntries(e))
	cdiProfile(t, c, testClass, adminProfileSpec)

	for _, step := range []struct {
		name   string
		change func(*k4allv1alpha1.NFSClass)
		check  func(*unstructured.Unstructured) bool
	}{
		{"subDir", func(e *k4allv1alpha1.NFSClass) { e.SubDir = "${pvc.metadata.namespace}/${pvc.metadata.name}" },
			func(sc *unstructured.Unstructured) bool {
				v, _, _ := unstructured.NestedString(sc.Object, "parameters", "subDir")
				return v == "${pvc.metadata.namespace}/${pvc.metadata.name}"
			}},
		{"reclaimPolicy", func(e *k4allv1alpha1.NFSClass) { e.ReclaimPolicy = reclaimRetain },
			func(sc *unstructured.Unstructured) bool {
				v, _, _ := unstructured.NestedString(sc.Object, "reclaimPolicy")
				return v == reclaimRetain
			}},
		{"onDelete", func(e *k4allv1alpha1.NFSClass) { e.OnDelete = onDeleteArchive },
			func(sc *unstructured.Unstructured) bool {
				v, _, _ := unstructured.NestedString(sc.Object, "parameters", "onDelete")
				return v == onDeleteArchive
			}},
		{"mountPermissions", func(e *k4allv1alpha1.NFSClass) { e.MountPermissions = "0775" },
			func(sc *unstructured.Unstructured) bool {
				v, _, _ := unstructured.NestedString(sc.Object, "parameters", "mountPermissions")
				return v == "0775"
			}},
	} {
		uid := getClass(t, c, testClass).GetUID()
		step.change(&e)
		syncNFS(t, h, withEntries(e))

		sc := getClass(t, c, testClass)
		if sc.GetUID() == uid || !step.check(sc) {
			t.Fatalf("%s: class uid %s (was %s), want a new class with the change", step.name, sc.GetUID(), uid)
		}
		if !savedProfileExists(t, c, testClass) {
			t.Fatalf("%s: the StorageProfile spec is not saved", step.name)
		}
		// CDI deletes the profile of the class that went, and makes an
		// empty one for the new class.
		deleteObject(t, c, newObject(storageProfileAPIVersion, storageProfileKind, "", testClass))
		cdiProfile(t, c, testClass, map[string]interface{}{})
		syncNFS(t, h, withEntries(e))
		if got := profileSpec(t, c, testClass); !reflect.DeepEqual(got, adminProfileSpec) {
			t.Errorf("%s: StorageProfile spec %v, want the admin's %v back", step.name, got, adminProfileSpec)
		}
		if savedProfileExists(t, c, testClass) {
			t.Errorf("%s: the saved spec is kept after the restore", step.name)
		}
	}
}

// pv creates a PersistentVolume of the driver, of class, with the mount
// options it was provisioned with, bound to ns/claim.
func pv(t *testing.T, c client.Client, name, class, ns, claim string, mountOptions ...string) *corev1.PersistentVolume {
	t.Helper()
	v := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{
			Capacity:         corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			StorageClassName: class,
			MountOptions:     mountOptions,
			ClaimRef:         &corev1.ObjectReference{Namespace: ns, Name: claim},
			PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{
				Driver: nfsDriver, VolumeHandle: "nas.example.lan#/mnt/tank/k8s#" + name + "##",
			}},
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete,
		},
	}
	if err := c.Create(context.Background(), v); err != nil {
		t.Fatalf("create PersistentVolume %s: %v", name, err)
	}
	return v
}

// deletePV deletes a PersistentVolume, with the pv-protection finalizer the
// API server put on it (envtest has no controller to remove it).
func deletePV(t *testing.T, c client.Client, name string) {
	t.Helper()
	ctx := context.Background()
	v := &corev1.PersistentVolume{}
	if err := c.Get(ctx, types.NamespacedName{Name: name}, v); err != nil {
		t.Fatal(err)
	}
	v.Finalizers = nil
	if err := c.Update(ctx, v); err != nil {
		t.Fatal(err)
	}
	deleteObject(t, c, v)
	isGone(t, c, &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name}})
}

func readStatus(t *testing.T, c client.Client, config k4allv1alpha1.ClusterConfigSpec,
	previous *k4allv1alpha1.NFSStatus) *k4allv1alpha1.NFSStatus {
	t.Helper()
	st, err := ReadNFSStatus(context.Background(), c, config, previous)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func classStatus(st *k4allv1alpha1.NFSStatus, name string) *k4allv1alpha1.NFSClassStatus {
	if st == nil {
		return nil
	}
	for i := range st.Classes {
		if st.Classes[i].Name == name {
			return &st.Classes[i]
		}
	}
	return nil
}

// An NFS version or mount option change patches the class and the Secret in
// place, for new volumes: a volume made before keeps its options, and the
// status counts it.
func TestNFSHook_PatchesTheMountOptionsInPlace(t *testing.T) {
	c := nfsEnvtest(t)
	h := testNFSHook(c)
	e := nasEntry()
	syncNFS(t, h, withEntries(e))
	uid := getClass(t, c, testClass).GetUID()
	pv(t, c, "pvc-old", testClass, "shop", "data", "nfsvers=4.1", "hard")

	e.NFSVersion, e.MountOptions = nfs42, []string{"noatime"}
	syncNFS(t, h, withEntries(e))
	sc := getClass(t, c, testClass)
	if sc.GetUID() != uid {
		t.Error("the class was recreated for its mount options")
	}
	if got := classMountOptions(t, sc); !slices.Equal(got, []string{"nfsvers=4.2", "hard", "noatime"}) {
		t.Errorf("class mountOptions %v", got)
	}
	if got := secretOptions(t, c, testClass); got != "nfsvers=4.2,hard,noatime" {
		t.Errorf("Secret mountOptions %q", got)
	}
	pv(t, c, "pvc-new", testClass, "shop", "logs", "nfsvers=4.2", "hard", "noatime")

	nas := classStatus(readStatus(t, c, withEntries(e), nil), testClass)
	if nas == nil || nas.StorageClass != testClass || !nas.InSpec || nas.PersistentVolumes != 2 || nas.PersistentVolumesOtherOptions != 1 {
		t.Errorf("status %+v: want class nas in spec, 2 volumes, 1 with other options", nas)
	}
}

// consoleClass is a StorageClass a console made for the driver (Hangar's
// datastore copy of a class).
func consoleClass(t *testing.T, c client.Client, name string) {
	t.Helper()
	sc := &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: name},
		Provisioner: nfsDriver,
		Parameters:  map[string]string{"server": "nas.example.lan", "share": "/vms"},
	}
	if err := c.Create(context.Background(), sc, client.FieldOwner("hangar")); err != nil {
		t.Fatal(err)
	}
}

// Removing an entry deletes its class and Secret, k4all's only; its volumes
// keep it in the status, not in spec, until they are gone.
func TestNFSHook_RemovesOnlyItsOwnClasses(t *testing.T) {
	c := nfsEnvtest(t)
	h := testNFSHook(c)
	nas2 := k4allv1alpha1.NFSClass{Name: "nas2", Server: "nas2.example.lan", Share: "/k8s"}
	both := withEntries(nasEntry(), nas2)
	syncNFS(t, h, both)
	consoleClass(t, c, "hangar-datastore")
	pv(t, c, "pvc-nas2", "nas2", "shop", "data", "nfsvers=4.1", "hard")
	previous := readStatus(t, c, both, nil)

	one := withEntries(nasEntry())
	syncNFS(t, h, one)
	for _, gone := range []*unstructured.Unstructured{
		newObject("storage.k8s.io/v1", "StorageClass", "", "nas2"),
		newObject("v1", "Secret", nfsNamespace, "nas2-mount-options"),
	} {
		isGone(t, c, gone)
	}
	getClass(t, c, testClass)
	getClass(t, c, "hangar-datastore")

	st := readStatus(t, c, one, previous)
	if got := classStatus(st, "nas2"); got == nil || got.InSpec || got.StorageClass != "" || got.PersistentVolumes != 1 {
		t.Errorf("nas2 status %+v: want out of spec, no class, 1 volume", got)
	}
	deletePV(t, c, "pvc-nas2")
	if got := classStatus(readStatus(t, c, one, st), "nas2"); got != nil {
		t.Errorf("nas2 status %+v once its volumes are gone, want none", got)
	}
}

// A StorageClass of an entry's name that k4all did not make is never taken
// over: the entry is skipped, and the error says why.
func TestNFSHook_DoesNotTakeOverAClass(t *testing.T) {
	c := nfsEnvtest(t)
	h := testNFSHook(c)
	consoleClass(t, c, testClass)
	_, err := h.Sync(context.Background(), k4allv1alpha1.ComponentSpec{}, withEntries(nasEntry()))
	if err == nil || !strings.Contains(err.Error(), "StorageClass nas exists and k4all did not make it") {
		t.Errorf("Sync: %v, want the entry skipped", err)
	}
	sc := getClass(t, c, testClass)
	if got := appliers(sc); len(got) != 0 {
		t.Errorf("class applied by %v, want left as the console made it", got)
	}
	if _, err := getUnstructured(context.Background(), c, "v1", "Secret", nfsNamespace, "nas-mount-options"); err != nil {
		t.Fatal(err)
	}
	if got := classStatus(readStatus(t, c, withEntries(nasEntry()), nil), testClass); got == nil || got.StorageClass != "" {
		t.Errorf("status %+v: want no class of k4all's", got)
	}
}

// The driver stays while a volume of it exists, a console class's too, or a
// snapshot content; the probe's volume only holds the uninstall until the
// driver deleted it. Cleanup then deletes only what k4all made.
func TestNFSHook_GuardsTheUninstallAndCleansUp(t *testing.T) {
	c := nfsEnvtest(t)
	h := testNFSHook(c)
	syncNFS(t, h, withEntries(nasEntry()))
	consoleClass(t, c, "hangar-datastore")
	pv(t, c, "pvc-1", testClass, "shop", "data")
	pv(t, c, "pvc-2", "hangar-datastore", "vms", "disk-0")
	probePV := pv(t, c, "pvc-probe", testClass, nfsNamespace, "k4all-nfs-probe-nas")
	vsc := newObject(snapshotAPIVersion, "VolumeSnapshotContent", "", "snapcontent-1")
	vsc.Object["spec"] = map[string]interface{}{
		"driver": nfsDriver, "deletionPolicy": reclaimDelete,
		"source":            map[string]interface{}{"volumeHandle": "nas#/k8s#pvc-1##"},
		"volumeSnapshotRef": map[string]interface{}{"namespace": "shop", "name": "data-snap"},
	}
	if err := c.Create(context.Background(), vsc); err != nil {
		t.Fatal(err)
	}

	reason, err := h.UninstallBlocked(context.Background(), NFSComponent)
	if err != nil {
		t.Fatal(err)
	}
	want := "2 PersistentVolumes and 1 VolumeSnapshotContent of nfs.csi.k8s.io exist (shop/data, vms/disk-0, snapshot shop/data-snap)"
	if !strings.HasPrefix(reason, want) {
		t.Errorf("refusal %q, want it to start with %q", reason, want)
	}
	deletePV(t, c, "pvc-1")
	deletePV(t, c, "pvc-2")
	deleteObject(t, c, vsc)
	// The probe's volume, kept by a class that retains: set to Delete.
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(probePV), probePV); err != nil {
		t.Fatal(err)
	}
	probePV.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimRetain
	if err := c.Update(context.Background(), probePV); err != nil {
		t.Fatal(err)
	}
	reason, err = h.UninstallBlocked(context.Background(), NFSComponent)
	if err != nil || !strings.Contains(reason, "the NFS probe's PersistentVolume pvc-probe is being deleted") {
		t.Errorf("refusal %q, %v: want it to wait for the probe's volume", reason, err)
	}
	got := &corev1.PersistentVolume{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: "pvc-probe"}, got); err != nil {
		t.Fatal(err)
	}
	if got.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimDelete {
		t.Errorf("probe volume reclaim %s, want Delete", got.Spec.PersistentVolumeReclaimPolicy)
	}
	deletePV(t, c, "pvc-probe")
	if reason, err := h.UninstallBlocked(context.Background(), NFSComponent); reason != "" || err != nil {
		t.Errorf("refusal %q, %v once nothing is left", reason, err)
	}

	if err := h.Cleanup(context.Background(), NFSComponent, withEntries(nasEntry())); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []*unstructured.Unstructured{
		newObject("storage.k8s.io/v1", "StorageClass", "", testClass),
		newObject("v1", "Secret", nfsNamespace, "nas-mount-options"),
		newObject(snapshotAPIVersion, snapshotClassKind, "", nfsSnapshotClassName),
		newObject("v1", "ConfigMap", nfsNamespace, nfsStateConfigMap),
	} {
		isGone(t, c, gone)
	}
	getClass(t, c, "hangar-datastore")
}

// The VolumeSnapshotClass nfs is created once, as a seed: an admin's change
// stays, and one the admin deleted is not created again.
func TestNFSHook_SeedsTheVolumeSnapshotClassOnce(t *testing.T) {
	c := nfsEnvtest(t)
	h := testNFSHook(c)
	syncNFS(t, h, withEntries())
	vsc := getObject(t, c, snapshotAPIVersion, snapshotClassKind, "", nfsSnapshotClassName)
	isSeed(t, vsc)
	if driver, _, _ := unstructured.NestedString(vsc.Object, "driver"); driver != nfsDriver {
		t.Errorf("driver %q", driver)
	}
	if policy, _, _ := unstructured.NestedString(vsc.Object, "deletionPolicy"); policy != reclaimDelete {
		t.Errorf("deletionPolicy %q", policy)
	}
	if labels := vsc.GetLabels(); labels[veleroSnapshotClassLabel] != annotationTrue || labels[componentLabel] != NFSComponent {
		t.Errorf("labels %v, want Velero's and the hook's component label", labels)
	}

	vsc.Object["deletionPolicy"] = reclaimRetain
	if err := c.Update(context.Background(), vsc, client.FieldOwner("kubectl-edit")); err != nil {
		t.Fatal(err)
	}
	syncNFS(t, h, withEntries())
	vsc = getObject(t, c, snapshotAPIVersion, snapshotClassKind, "", nfsSnapshotClassName)
	if policy, _, _ := unstructured.NestedString(vsc.Object, "deletionPolicy"); policy != reclaimRetain {
		t.Errorf("deletionPolicy %q after Sync, want the admin's Retain", policy)
	}

	deleteObject(t, c, vsc)
	syncNFS(t, h, withEntries())
	isGone(t, c, newObject(snapshotAPIVersion, snapshotClassKind, "", nfsSnapshotClassName))
}
