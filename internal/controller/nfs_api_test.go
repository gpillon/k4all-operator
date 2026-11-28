package controller

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The API of NFS StorageClasses (gpillon/k4all-operator#63): optional, no
// CRD default; the ticket's example is the API.
var v272NFSClusterConf = filepath.Join("testdata", "clusterconfig", "v2.7.2-nfs.yaml")

var (
	nfsPath     = []string{"spec", "features", "nfs"}
	storagePath = []string{"spec", "storage"}
)

// The ticket's ClusterConfig is stored as sent, and reaches Go code in the
// fields it names, absent ones absent (the hook's defaults, not the CRD's).
func TestNFSAPI_ExampleDecodes(t *testing.T) {
	c := envtestClient(t)
	sent := clusterConfigFile(t, v272NFSClusterConf, "nfs-api-example")
	createWithStatus(t, c, sent)

	got := readBack(t, c, sent)
	sameFields(t, "NFS ClusterConfig", got, sent, "spec")
	sameFields(t, "NFS ClusterConfig", got, sent, "status")

	typed := &k4allv1alpha1.ClusterConfig{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: sent.GetName()}, typed); err != nil {
		t.Fatal(err)
	}
	nfs := typed.Spec.Features.NFS
	if nfs == nil || !nfs.Enabled || len(nfs.Classes) != 2 {
		t.Fatalf("spec.features.nfs decoded %+v", nfs)
	}
	backup := nfs.Classes[1]
	if !equality.Semantic.DeepEqual(backup, k4allv1alpha1.NFSClass{Name: "backup", Server: "192.0.2.10", Share: "/export/backup"}) {
		t.Errorf("an entry with only its name, server and share decoded %+v, want no field filled in", backup)
	}
	if typed.Spec.Storage == nil || typed.Spec.Storage.DefaultClass != "nas" {
		t.Errorf("spec.storage decoded %+v", typed.Spec.Storage)
	}
	st := typed.Status.Features.NFS
	if st == nil || len(st.Classes) != 2 || st.Classes[0].Probe == nil || st.Classes[0].Probe.Owners != k4allv1alpha1.NFSOwnersNumeric ||
		st.Classes[1].InSpec || st.Classes[1].PersistentVolumes != 3 {
		t.Errorf("status.features.nfs decoded %s", asYAML(st))
	}
}

// The v2.7.0 example, written back by a Go client of v0.7.0, grows no nfs
// or storage key: both are pointers.
func TestNFSAPI_GoClientAddsNoNFSKey(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()
	sent := clusterConfigFile(t, v270Example, "nfs-api-v270")
	createWithStatus(t, c, sent)
	typed := &k4allv1alpha1.ClusterConfig{}
	if err := c.Get(ctx, client.ObjectKey{Name: sent.GetName()}, typed); err != nil {
		t.Fatal(err)
	}
	if typed.Spec.Features.NFS != nil || typed.Spec.Storage != nil {
		t.Errorf("nfs %v, storage %v: want none", typed.Spec.Features.NFS, typed.Spec.Storage)
	}
	if err := c.Update(ctx, typed); err != nil {
		t.Fatal(err)
	}
	got := readBack(t, c, sent)
	for _, path := range [][]string{nfsPath, storagePath, {"status", "features", "nfs"}} {
		if v, found, _ := unstructured.NestedFieldNoCopy(got.Object, path...); found {
			t.Errorf("a Go client update wrote %s: %v", strings.Join(path, "."), v)
		}
	}
}

// nfsClass is an entry with fields set on top of name, server and share.
func nfsClass(name, server string, fields ...interface{}) map[string]interface{} {
	c := map[string]interface{}{"name": name, "server": server, "share": "/k8s"}
	for i := 0; i+1 < len(fields); i += 2 {
		c[fields[i].(string)] = fields[i+1]
	}
	return c
}

func nfsField(classes ...interface{}) apiField {
	return apiField{nfsPath, map[string]interface{}{"enabled": true, "classes": classes}}
}

func mountOptions(opts ...interface{}) apiField {
	return nfsField(nfsClass("nas", "nas.example.lan", "mountOptions", opts))
}

func subDir(dir string) apiField {
	return nfsField(nfsClass("nas", "nas.example.lan", "subDir", dir))
}

// The API server refuses the entries the hook could not make a class of,
// and accepts the valid counterpart of each.
func TestNFSAPI_Validation(t *testing.T) {
	c := envtestClient(t)
	newConfig := func() *unstructured.Unstructured {
		obj := minimalClusterConfig("")
		obj.SetGenerateName("nfs-api-")
		return obj
	}
	long := strings.Repeat("a", 64)
	checkAPICases(t, c, newConfig, []apiCase{
		{name: "an entry", field: nfsField(nfsClass("nas", "nas.example.lan"))},
		{name: "an IPv4 server", field: nfsField(nfsClass("nas", "192.0.2.10"))},
		{name: "an IPv6 server", field: nfsField(nfsClass("nas", "2001:db8::10"))},
		{name: "two entries, one server", field: nfsField(nfsClass("nas", "nas.example.lan"),
			map[string]interface{}{"name": "nas-vms", "server": "nas.example.lan", "share": "/vms"})},
		{name: "two entries of one name", field: nfsField(nfsClass("nas", "nas.example.lan"), nfsClass("nas", "other.example.lan")),
			refused: "Duplicate value"},
		{name: "named topolvm-provisioner", field: nfsField(nfsClass("topolvm-provisioner", "nas.example.lan")),
			refused: "k4all's other classes"},
		{name: "named ceph-rbd", field: nfsField(nfsClass("ceph-rbd", "nas.example.lan")), refused: "k4all's other classes"},
		{name: "named ceph-cephfs", field: nfsField(nfsClass("ceph-cephfs", "nas.example.lan")), refused: "k4all's other classes"},
		{name: "a name in capitals", field: nfsField(nfsClass("NAS", "nas.example.lan")), refused: "should match"},
		{name: "a name with a dot", field: nfsField(nfsClass("nas.lan", "nas.example.lan")), refused: "should match"},
		{name: "a name of 63", field: nfsField(nfsClass(long[:63], "nas.example.lan"))},
		{name: "a name of 64", field: nfsField(nfsClass(long, "nas.example.lan")), refused: "Too long"},
		{name: "no server", field: nfsField(map[string]interface{}{"name": "nas", "share": "/k8s"}), refused: "Required value"},
		{name: "a server with a space", field: nfsField(nfsClass("nas", "nas example")), refused: "should match"},
		{name: "a share not from /", field: nfsField(map[string]interface{}{"name": "nas", "server": "nas", "share": "k8s"}),
			refused: "should match"},
		{name: "33 entries", field: nfsField(manyClasses(33)...), refused: "must have at most 32 items"},
		{name: "32 entries", field: nfsField(manyClasses(32)...)},

		{name: "nfsVersion 4.2", field: nfsField(nfsClass("nas", "nas", "nfsVersion", "4.2"))},
		{name: "nfsVersion 3", field: nfsField(nfsClass("nas", "nas", "nfsVersion", "3")), refused: "Unsupported value"},
		{name: "mount options", field: mountOptions("noatime", "rsize=1048576", "sec=sys")},
		{name: "two options in one item", field: mountOptions("noatime,nodiratime"), refused: "no comma"},
		{name: "nfsvers=", field: mountOptions("nfsvers=4.2"), refused: "set by nfsVersion"},
		{name: "vers=", field: mountOptions("vers=3"), refused: "set by nfsVersion"},
		{name: "sec=krb5", field: mountOptions("sec=krb5"), refused: "Kerberos"},
		{name: "sec=krb5p", field: mountOptions("sec=krb5p"), refused: "Kerberos"},
		{name: "sec=sys:krb5i", field: mountOptions("sec=sys:krb5i"), refused: "Kerberos"},
		{name: "context=", field: mountOptions(`context="system_u:object_r:container_file_t:s0"`), refused: "context= is not supported"},
		{name: "an empty option", field: mountOptions(""), refused: "should be at least 1 chars long"},

		{name: "subDir by namespace and claim", field: subDir("${pvc.metadata.namespace}/${pvc.metadata.name}")},
		{name: "subDir by volume", field: subDir("k8s/${pv.metadata.name}")},
		{name: "subDir, the ticket's", field: subDir("${pvc.metadata.namespace}/${pvc.metadata.name}-${pv.metadata.name}")},
		{name: "subDir by claim alone", field: subDir("${pvc.metadata.name}"), refused: "one folder per volume"},
		{name: "subDir with no variable", field: subDir("shared"), refused: "one folder per volume"},
		{name: "subDir with another variable", field: subDir("${pvc.metadata.uid}/${pv.metadata.name}"),
			refused: "knows only"},

		{name: "reclaimPolicy Retain", field: nfsField(nfsClass("nas", "nas", "reclaimPolicy", "Retain"))},
		{name: "reclaimPolicy Recycle", field: nfsField(nfsClass("nas", "nas", "reclaimPolicy", "Recycle")), refused: "Unsupported value"},
		{name: "onDelete archive", field: nfsField(nfsClass("nas", "nas", "onDelete", "archive"))},
		{name: "onDelete Delete", field: nfsField(nfsClass("nas", "nas", "onDelete", "Delete")), refused: "Unsupported value"},
		{name: "mountPermissions 0777", field: nfsField(nfsClass("nas", "nas", "mountPermissions", "0777"))},
		{name: "mountPermissions 0888", field: nfsField(nfsClass("nas", "nas", "mountPermissions", "0888")), refused: "should match"},
		{name: "cloneStrategy csi-clone", field: nfsField(nfsClass("nas", "nas", "cloneStrategy", "csi-clone"))},
		{name: "cloneStrategy snapshot", field: nfsField(nfsClass("nas", "nas", "cloneStrategy", "snapshot")), refused: "Unsupported value"},
		{name: "one defaultForVMs", field: nfsField(nfsClass("a", "nas", "defaultForVMs", true), nfsClass("b", "nas", "defaultForVMs", false))},
		{name: "two defaultForVMs", field: nfsField(nfsClass("a", "nas", "defaultForVMs", true), nfsClass("b", "nas", "defaultForVMs", true)),
			refused: "at most one class can be defaultForVMs"},
	})

	withDefault := func(name string, classes ...interface{}) func() *unstructured.Unstructured {
		return func() *unstructured.Unstructured {
			obj := newConfig()
			if len(classes) > 0 {
				if err := unstructured.SetNestedField(obj.Object, map[string]interface{}{"enabled": true, "classes": classes},
					nfsPath...); err != nil {
					t.Fatal(err)
				}
			}
			if err := unstructured.SetNestedField(obj.Object, name, append(storagePath, "defaultClass")...); err != nil {
				t.Fatal(err)
			}
			return obj
		}
	}
	nas := nfsClass("nas", "nas.example.lan")
	for _, tc := range []struct {
		name, defaultClass string
		classes            []interface{}
		refused            bool
	}{
		{"empty", "", nil, false},
		{"topolvm-provisioner", "topolvm-provisioner", nil, false},
		{"ceph-rbd", "ceph-rbd", nil, false},
		{"an entry", "nas", []interface{}{nas}, false},
		{"ceph-cephfs", "ceph-cephfs", nil, true},
		{"a class that is no entry", "standard", []interface{}{nas}, true},
		{"an entry without nfs", "nas", nil, true},
	} {
		t.Run("defaultClass "+tc.name, func(t *testing.T) {
			obj := withDefault(tc.defaultClass, tc.classes...)()
			err := c.Create(context.Background(), obj)
			if err == nil {
				_ = c.Delete(context.Background(), obj)
			}
			switch {
			case tc.refused && (err == nil || !strings.Contains(err.Error(), "storage.defaultClass is topolvm-provisioner")):
				t.Errorf("defaultClass %q: err = %v, want refused", tc.defaultClass, err)
			case !tc.refused && err != nil:
				t.Errorf("defaultClass %q: refused (%v), want accepted", tc.defaultClass, err)
			}
		})
	}
}

func manyClasses(n int) []interface{} {
	out := make([]interface{}, 0, n)
	for i := range n {
		out = append(out, nfsClass("nas-"+strings.Repeat("x", i%3)+string(rune('a'+i%26))+string(rune('a'+i/26)), "nas"))
	}
	return out
}

// server and share cannot change: the API server correlates the entries by
// name, so a change of either in an entry is refused, other fields of the
// entry and a new entry with another server are not. The entry that is the
// default cannot be removed.
func TestNFSAPI_ServerAndShareAreImmutable(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()
	obj := minimalClusterConfig("nfs-api-immutable")
	set := func(classes ...interface{}) {
		t.Helper()
		if err := unstructured.SetNestedField(obj.Object, map[string]interface{}{"enabled": true, "classes": classes}, nfsPath...); err != nil {
			t.Fatal(err)
		}
	}
	set(nfsClass("nas", "nas.example.lan"))
	createClusterConfig(t, c, obj)

	update := func(what string, wantRefused string, change func()) {
		t.Helper()
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatal(err)
		}
		change()
		err := c.Update(ctx, obj)
		switch {
		case wantRefused == "" && err != nil:
			t.Errorf("%s: refused (%v), want accepted", what, err)
		case wantRefused != "" && (err == nil || !strings.Contains(err.Error(), wantRefused)):
			t.Errorf("%s: err = %v, want refused with %q", what, err, wantRefused)
		}
	}
	const immutable = "server and share cannot change: add a new entry"
	update("another server", immutable, func() { set(nfsClass("nas", "nas2.example.lan")) })
	update("another share", immutable, func() {
		set(map[string]interface{}{"name": "nas", "server": "nas.example.lan", "share": "/other"})
	})
	update("other fields of the entry", "", func() {
		set(nfsClass("nas", "nas.example.lan", "nfsVersion", "4.2", "mountOptions", []interface{}{"noatime"},
			"subDir", "${pv.metadata.name}", "reclaimPolicy", "Retain", "onDelete", "retain", "mountPermissions", "0770",
			"defaultForVMs", true, "cloneStrategy", "copy"))
	})
	update("a new entry on another server", "", func() {
		set(nfsClass("nas", "nas.example.lan"), nfsClass("nas2", "nas2.example.lan"))
	})
	update("the default made nas2", "", func() {
		if err := unstructured.SetNestedField(obj.Object, "nas2", append(storagePath, "defaultClass")...); err != nil {
			t.Fatal(err)
		}
	})
	update("the default entry removed", "storage.defaultClass is topolvm-provisioner", func() {
		set(nfsClass("nas", "nas.example.lan"))
	})
	update("an entry removed, then added back with another server", "", func() {
		set(nfsClass("nas2", "nas2.example.lan"))
	})
	update("added back", "", func() {
		set(nfsClass("nas2", "nas2.example.lan"), nfsClass("nas", "nas3.example.lan"))
	})

	typed := &k4allv1alpha1.ClusterConfig{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(obj), typed); err != nil {
		t.Fatal(err)
	}
	want := []k4allv1alpha1.NFSClass{
		{Name: "nas2", Server: "nas2.example.lan", Share: "/k8s"},
		{Name: "nas", Server: "nas3.example.lan", Share: "/k8s"},
	}
	if !equality.Semantic.DeepEqual(typed.Spec.Features.NFS.Classes, want) {
		t.Errorf("classes %s", asYAML(typed.Spec.Features.NFS.Classes))
	}
}
