package hooks

import (
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// Values the NFS tests give entries.
const (
	testClass       = "nas"
	reclaimRetain   = "Retain"
	reclaimDelete   = "Delete"
	onDeleteArchive = "archive"
	nfs42           = "4.2"
	cloneCopy       = "copy"
)

// nasEntry is the ticket's example entry, every field left to its default.
func nasEntry() k4allv1alpha1.NFSClass {
	return k4allv1alpha1.NFSClass{Name: testClass, Server: "nas.example.lan", Share: "/mnt/tank/k8s"}
}

// The class's mount options are the NFS version (4.1 when absent), hard,
// then the entry's own; its parameters name the Secret that gives the
// controller the same options.
func TestNFSStorageClass_MountOptionsAndParameters(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version string
		extra   []string
		want    []string
	}{
		{"absent version", "", nil, []string{"nfsvers=4.1", "hard"}},
		{nfs42, nfs42, nil, []string{"nfsvers=4.2", "hard"}},
		{"4.0 and extras", "4.0", []string{"noatime", "rsize=1048576"}, []string{"nfsvers=4.0", "hard", "noatime", "rsize=1048576"}},
	} {
		e := nasEntry()
		e.NFSVersion, e.MountOptions = tc.version, tc.extra
		sc := nfsStorageClass(e, false)
		if !reflect.DeepEqual(sc.MountOptions, tc.want) {
			t.Errorf("%s: mountOptions %v, want %v", tc.name, sc.MountOptions, tc.want)
		}
		secret := nfsSecret(e)
		if got, want := string(secret.Data["mountOptions"]), strings.Join(tc.want, ","); got != want {
			t.Errorf("%s: Secret mountOptions %q, want %q", tc.name, got, want)
		}
	}

	e := nasEntry()
	sc := nfsStorageClass(e, false)
	wantParams := map[string]string{
		"server":           "nas.example.lan",
		"share":            "/mnt/tank/k8s",
		"onDelete":         "delete",
		"mountPermissions": "0",
		"csi.storage.k8s.io/provisioner-secret-name":      "nas-mount-options",
		"csi.storage.k8s.io/provisioner-secret-namespace": "csi-nfs",
	}
	if !reflect.DeepEqual(sc.Parameters, wantParams) {
		t.Errorf("parameters %v, want %v (no subDir when absent: the driver's default)", sc.Parameters, wantParams)
	}
	e.SubDir = "${pvc.metadata.namespace}/${pvc.metadata.name}-${pv.metadata.name}"
	e.OnDelete, e.MountPermissions = onDeleteArchive, "0770"
	sc = nfsStorageClass(e, false)
	if sc.Parameters["subDir"] != e.SubDir || sc.Parameters["onDelete"] != onDeleteArchive || sc.Parameters["mountPermissions"] != "0770" {
		t.Errorf("parameters %v: want the entry's subDir, onDelete and mountPermissions", sc.Parameters)
	}

	if sc.Provisioner != "nfs.csi.k8s.io" || *sc.VolumeBindingMode != "Immediate" || !*sc.AllowVolumeExpansion ||
		*sc.ReclaimPolicy != corev1.PersistentVolumeReclaimDelete {
		t.Errorf("provisioner %s, binding %s, expansion %v, reclaim %s: want nfs.csi.k8s.io, Immediate, true, Delete",
			sc.Provisioner, *sc.VolumeBindingMode, *sc.AllowVolumeExpansion, *sc.ReclaimPolicy)
	}
	e.ReclaimPolicy = reclaimRetain
	if got := *nfsStorageClass(e, false).ReclaimPolicy; got != corev1.PersistentVolumeReclaimRetain {
		t.Errorf("reclaimPolicy %s, want Retain", got)
	}
}

// The class and the Secret carry k4all's marks; the annotations follow the
// default class, defaultForVMs and cloneStrategy (only when set).
func TestNFSStorageClass_MarksAndAnnotations(t *testing.T) {
	e := nasEntry()
	sc := nfsStorageClass(e, false)
	if sc.Labels["k4all.magesgate.com/component"] != "csi-driver-nfs" || sc.Annotations["k4all.magesgate.com/nfs-class"] != testClass {
		t.Errorf("labels %v, annotations %v: want k4all's marks", sc.Labels, sc.Annotations)
	}
	want := map[string]string{
		"k4all.magesgate.com/nfs-class":                  testClass,
		"storageclass.kubernetes.io/is-default-class":    "false",
		"storageclass.kubevirt.io/is-default-virt-class": "false",
		"description": "NFS on nas.example.lan:/mnt/tank/k8s (shared: VMs can live-migrate)",
	}
	if !reflect.DeepEqual(sc.Annotations, want) {
		t.Errorf("annotations %v, want %v", sc.Annotations, want)
	}
	e.DefaultForVMs, e.CloneStrategy = true, "csi-clone"
	sc = nfsStorageClass(e, true)
	for k, v := range map[string]string{
		"storageclass.kubernetes.io/is-default-class":    "true",
		"storageclass.kubevirt.io/is-default-virt-class": "true",
		"cdi.kubevirt.io/clone-strategy":                 "csi-clone",
	} {
		if sc.Annotations[k] != v {
			t.Errorf("annotation %s = %q, want %q", k, sc.Annotations[k], v)
		}
	}
	secret := nfsSecret(e)
	if secret.Name != "nas-mount-options" || secret.Namespace != "csi-nfs" || !isNFSObject(secret, testClass) {
		t.Errorf("Secret %s/%s marks %v %v: want csi-nfs/nas-mount-options with k4all's marks",
			secret.Namespace, secret.Name, secret.Labels, secret.Annotations)
	}
}

// A change of subDir, reclaimPolicy, onDelete or mountPermissions recreates
// the class (immutable fields); the others patch it in place; an absent
// field against its default changes nothing.
func TestPlanNFSClass(t *testing.T) {
	base := nasEntry()
	live := nfsStorageClass(base, false)
	for _, tc := range []struct {
		name   string
		change func(*k4allv1alpha1.NFSClass)
		isDef  bool
		want   nfsChange
	}{
		{"nothing", func(*k4allv1alpha1.NFSClass) {}, false, nfsNone},
		{"subDir", func(e *k4allv1alpha1.NFSClass) { e.SubDir = "${pv.metadata.name}" }, false, nfsRecreate},
		{"reclaimPolicy", func(e *k4allv1alpha1.NFSClass) { e.ReclaimPolicy = reclaimRetain }, false, nfsRecreate},
		{"onDelete", func(e *k4allv1alpha1.NFSClass) { e.OnDelete = "retain" }, false, nfsRecreate},
		{"mountPermissions", func(e *k4allv1alpha1.NFSClass) { e.MountPermissions = "0777" }, false, nfsRecreate},
		{"nfsVersion", func(e *k4allv1alpha1.NFSClass) { e.NFSVersion = nfs42 }, false, nfsPatch},
		{"mountOptions", func(e *k4allv1alpha1.NFSClass) { e.MountOptions = []string{"noatime"} }, false, nfsPatch},
		{"defaultForVMs", func(e *k4allv1alpha1.NFSClass) { e.DefaultForVMs = true }, false, nfsPatch},
		{"cloneStrategy", func(e *k4allv1alpha1.NFSClass) { e.CloneStrategy = cloneCopy }, false, nfsPatch},
		{"default class", func(*k4allv1alpha1.NFSClass) {}, true, nfsPatch},
		// Absent fields against their defaults, written out.
		{"nfsVersion 4.1", func(e *k4allv1alpha1.NFSClass) { e.NFSVersion = "4.1" }, false, nfsNone},
		{"reclaimPolicy Delete", func(e *k4allv1alpha1.NFSClass) { e.ReclaimPolicy = reclaimDelete }, false, nfsNone},
		{"onDelete delete", func(e *k4allv1alpha1.NFSClass) { e.OnDelete = "delete" }, false, nfsNone},
		{"mountPermissions 0", func(e *k4allv1alpha1.NFSClass) { e.MountPermissions = "0" }, false, nfsNone},
		{"cloneStrategy empty", func(e *k4allv1alpha1.NFSClass) { e.CloneStrategy = "" }, false, nfsNone},
	} {
		e := base
		tc.change(&e)
		if got := planNFSClass(live, nfsStorageClass(e, tc.isDef), false); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
	if got := planNFSClass(nil, live, false); got != nfsCreate {
		t.Errorf("no class: %s, want create", got)
	}

	// A clone strategy dropped from the entry: removed when k4all wrote it,
	// left when someone else set it.
	withClone := base
	withClone.CloneStrategy = cloneCopy
	liveClone := nfsStorageClass(withClone, false)
	if got := planNFSClass(liveClone, live, true); got != nfsPatch {
		t.Errorf("clone strategy k4all wrote, then dropped: %s, want patch", got)
	}
	if got := planNFSClass(liveClone, live, false); got != nfsNone {
		t.Errorf("clone strategy someone else set: %s, want none", got)
	}

	// A label or an annotation changed by hand comes back.
	byHand := nfsStorageClass(base, false)
	byHand.Annotations["description"] = "edited"
	if got := planNFSClass(byHand, live, false); got != nfsPatch {
		t.Errorf("description edited by hand: %s, want patch", got)
	}
}

// The probe runs again when the volumes are made or mounted differently,
// not for an annotation.
func TestNFSProbeHash(t *testing.T) {
	base := nasEntry()
	h := nfsProbeHash(base)
	same := base
	same.DefaultForVMs, same.CloneStrategy, same.NFSVersion = true, cloneCopy, "4.1"
	if nfsProbeHash(same) != h {
		t.Error("the hash changes with defaultForVMs, cloneStrategy or the default version")
	}
	for name, change := range map[string]func(*k4allv1alpha1.NFSClass){
		"nfsVersion":    func(e *k4allv1alpha1.NFSClass) { e.NFSVersion = nfs42 },
		"mountOptions":  func(e *k4allv1alpha1.NFSClass) { e.MountOptions = []string{"noatime"} },
		"subDir":        func(e *k4allv1alpha1.NFSClass) { e.SubDir = "${pv.metadata.name}" },
		"reclaimPolicy": func(e *k4allv1alpha1.NFSClass) { e.ReclaimPolicy = reclaimRetain },
		"onDelete":      func(e *k4allv1alpha1.NFSClass) { e.OnDelete = "retain" },
	} {
		e := base
		change(&e)
		if nfsProbeHash(e) == h {
			t.Errorf("%s: the hash stays, want a new probe", name)
		}
	}
}

// nfsPV is a PersistentVolume of driver, of class, bound to ns/claim.
func nfsPV(name, driver, class, ns, claim string) unstructured.Unstructured {
	spec := map[string]interface{}{
		"csi":              map[string]interface{}{"driver": driver, "volumeHandle": "nas#/k8s#" + name + "##"},
		"storageClassName": class,
	}
	if claim != "" {
		spec["claimRef"] = map[string]interface{}{"namespace": ns, "name": claim}
	}
	return unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "PersistentVolume",
		"metadata": map[string]interface{}{"name": name},
		"spec":     spec,
	}}
}

func snapshotContent(name, driver, ns, snapshot string) unstructured.Unstructured {
	return unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "snapshot.storage.k8s.io/v1", "kind": "VolumeSnapshotContent",
		"metadata": map[string]interface{}{"name": name},
		"spec": map[string]interface{}{
			"driver":            driver,
			"volumeSnapshotRef": map[string]interface{}{"namespace": ns, "name": snapshot},
		},
	}}
}

// The guard counts every volume of nfs.csi.k8s.io, a console class's too,
// and the driver's snapshot contents; not the probe's volume, nor another
// driver's.
func TestNFSVolumesBlock(t *testing.T) {
	pvs := []unstructured.Unstructured{
		nfsPV("pvc-1", "nfs.csi.k8s.io", testClass, "shop", "data"),
		nfsPV("pvc-2", "nfs.csi.k8s.io", "hangar-datastore", "vms", "disk-0"), // a console's class
		nfsPV("pvc-3", "nfs.csi.k8s.io", testClass, "csi-nfs", "k4all-nfs-probe-nas"),
		nfsPV("pvc-4", "topolvm.io", "topolvm-provisioner", "shop", "cache"),
	}
	contents := []unstructured.Unstructured{
		snapshotContent("snapcontent-1", "nfs.csi.k8s.io", "shop", "data-snap"),
		snapshotContent("snapcontent-2", "rook-ceph.rbd.csi.ceph.com", "vms", "disk-snap"),
	}
	got := nfsVolumesBlock(pvs, contents)
	want := "2 PersistentVolumes and 1 VolumeSnapshotContent of nfs.csi.k8s.io exist " +
		"(shop/data, vms/disk-0, snapshot shop/data-snap): without the driver their pods cannot mount " +
		"and their deletes never finish; delete them first"
	if got != want {
		t.Errorf("refusal:\n%s\nwant:\n%s", got, want)
	}
	if got := nfsVolumesBlock(pvs[2:], contents[1:]); got != "" {
		t.Errorf("only the probe's volume and other drivers': %q, want no refusal", got)
	}
	one := nfsVolumesBlock(pvs[:1], nil)
	if !strings.HasPrefix(one, "1 PersistentVolume of nfs.csi.k8s.io exists (shop/data)") {
		t.Errorf("one volume: %q", one)
	}
	many := make([]unstructured.Unstructured, 0, 7)
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		many = append(many, nfsPV("pvc-"+name, "nfs.csi.k8s.io", testClass, "ns", name))
	}
	if got := nfsVolumesBlock(many, nil); !strings.Contains(got, "(ns/a, ns/b, ns/c, ns/d, ns/e, 2 more)") {
		t.Errorf("seven volumes: %q, want five named and 2 more", got)
	}
}

// What each server setup reports, as the pods print it (GNU coreutils of
// the tools image), and the result.
func TestProbeOutcome(t *testing.T) {
	ok := func(node, owner, context string) probeOutput {
		return probeOutput{Node: node, Create: "ok", Chown: "ok", Owner: owner, Context: context, Remove: "ok"}
	}
	read := func(node, owner, context string) *probeOutput {
		return &probeOutput{Node: node, Owner: owner, Context: context, Remove: "ok"}
	}
	const unlabeled = "system_u:object_r:nfs_t:s0"
	for _, tc := range []struct {
		name         string
		first        probeOutput
		second       *probeOutput
		owners       string
		labeled      bool
		message      string // a part of it
		emptyMessage bool
	}{
		{name: "numeric, two nodes", first: ok("a", "4242:4243", unlabeled), second: read("b", "4242:4243", unlabeled),
			owners: "numeric", emptyMessage: true},
		{name: "numeric, one node, no SELinux", first: ok("a", "4242:4243", "?"), owners: "numeric", emptyMessage: true},
		{name: "names: EINVAL", first: probeOutput{Node: "a", Create: "ok",
			Chown: "chown: changing ownership of '/probe/k4all-nfs-probe': Invalid argument", Owner: "0:0", Context: unlabeled},
			second: read("b", "0:0", unlabeled), owners: "names", message: "Invalid argument"},
		{name: "names: nobody on the second node", first: ok("a", "4242:4243", unlabeled),
			second: read("b", "65534:65534", unlabeled), owners: "names", message: "reads back as 65534:65534 on b"},
		{name: "names: nobody 99", first: ok("a", "99:99", unlabeled), owners: "names", message: "99:99"},
		{name: "squashed", first: probeOutput{Node: "a", Create: "ok",
			Chown: "chown: changing ownership of '/probe/k4all-nfs-probe': Operation not permitted",
			Owner: "65534:65534", Context: unlabeled}, second: read("b", "65534:65534", unlabeled),
			owners: "squashed", message: "root is squashed"},
		{name: "broken: EPERM, another owner", first: probeOutput{Node: "a", Create: "ok",
			Chown: "chown: changing ownership of '/probe/k4all-nfs-probe': Operation not permitted",
			Owner: "1024:100", Context: unlabeled}, owners: "broken", message: "the file belongs to 1024:100"},
		{name: "broken: cannot create", first: probeOutput{Node: "a",
			Create: "touch: cannot touch '/probe/k4all-nfs-probe': Permission denied"},
			owners: "broken", message: "could not create a file: touch"},
		{name: "broken: another owner", first: ok("a", "4242:4243", unlabeled), second: read("b", "1000:1000", unlabeled),
			owners: "broken", message: "reads back as 1000:1000 on b"},
		{name: "broken: the second node cannot read", first: ok("a", "4242:4243", unlabeled),
			second: read("b", "stat: cannot statx '/probe/k4all-nfs-probe': No such file or directory", "?"),
			owners: "broken", message: "the probe pod on b could not read the file"},
		{name: "broken: the pod gave no report", first: probeOutput{Node: "a", Fault: "ImagePullBackOff"},
			owners: "broken", message: "ImagePullBackOff"},
		{name: "labeled NFS", first: ok("a", "4242:4243", "system_u:object_r:container_file_t:s0:c1,c2"),
			second: read("b", "4242:4243", "system_u:object_r:container_file_t:s0:c1,c2"),
			owners: "numeric", labeled: true, message: "exports SELinux labels"},
		{name: "labeled NFS, the second pod relabelled out", first: ok("a", "4242:4243", "system_u:object_r:container_file_t:s0:c1,c2"),
			second: read("b", "stat: cannot statx '/probe/k4all-nfs-probe': Permission denied", ""),
			owners: "numeric", labeled: true, message: "the probe pod on b could not read the file"},
		{name: "remove failed", first: ok("a", "4242:4243", unlabeled),
			second: &probeOutput{Node: "b", Owner: "4242:4243", Remove: "rm: cannot remove: Permission denied"},
			owners: "numeric", message: "could not remove its file on b"},
	} {
		owners, labeled, message := probeOutcome(tc.first, tc.second)
		if owners != tc.owners || labeled != tc.labeled {
			t.Errorf("%s: owners %q labeledNFS %v, want %q %v (message %q)", tc.name, owners, labeled, tc.owners, tc.labeled, message)
		}
		if tc.emptyMessage && message != "" {
			t.Errorf("%s: message %q, want none", tc.name, message)
		}
		if !strings.Contains(message, tc.message) {
			t.Errorf("%s: message %q, want it to say %q", tc.name, message, tc.message)
		}
		// Only the parts that say something are joined (the v2.7.2 VM round:
		// a labeled export's message began with "; ").
		if strings.HasPrefix(message, "; ") || strings.HasSuffix(message, "; ") || strings.Contains(message, "; ; ") {
			t.Errorf("%s: message %q joins an empty part", tc.name, message)
		}
	}
	labeled := "system_u:object_r:container_file_t:s0:c1,c2"
	_, _, message := probeOutcome(ok("a", "4242:4243", labeled), read("b", "4242:4243", labeled))
	if want := "the server exports SELinux labels (" + labeled + " on a): volumes shared by several pods break there; " +
		"use NFS 4.1"; message != want {
		t.Errorf("labeled NFS: message %q, want %q", message, want)
	}
}

// The pods' termination message, as the script writes it.
func TestParseProbeOutput(t *testing.T) {
	got := parseProbeOutput("create=ok\nchown=chown: changing ownership of 'x': Invalid argument\n" +
		"owner=0:0\ncontext=?\nremove=ok\n")
	want := probeOutput{Create: "ok", Chown: "chown: changing ownership of 'x': Invalid argument",
		Owner: "0:0", Context: "?", Remove: "ok"}
	if got != want {
		t.Errorf("parsed %+v, want %+v", got, want)
	}
}
