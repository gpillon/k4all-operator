package remediation

import (
	"context"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/readiness"
)

var now = time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)

const ns = "db"

func catalog(t *testing.T) *readiness.RuleSet {
	t.Helper()
	rs, err := readiness.Builtin()
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

// testbed is a fake API server that knows the kinds the primitives change.
type testbed struct {
	t *testing.T
	c client.Client
	a Actuator
}

func newTestbed(t *testing.T, objs ...client.Object) *testbed {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	kinds := append(append([]schema.GroupVersionKind(nil), Kinds...), migrationGVK,
		schema.GroupVersionKind{Group: "autoscaling", Version: "v2", Kind: "HorizontalPodAutoscaler"})
	gvs := make([]schema.GroupVersion, 0, len(kinds))
	for _, gvk := range kinds {
		gvs = append(gvs, gvk.GroupVersion())
	}
	mapper := meta.NewDefaultRESTMapper(gvs)
	for _, gvk := range kinds {
		mapper.Add(gvk, meta.RESTScopeNamespace)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).WithObjects(objs...).Build()
	return &testbed{t: t, c: c, a: Actuator{Client: c, Reader: c}}
}

func (b *testbed) get(gvk schema.GroupVersionKind, name string) *unstructured.Unstructured {
	b.t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: name}, u); err != nil {
		b.t.Fatal(err)
	}
	return u
}

func cnpgCluster(spec map[string]interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"namespace": ns, "name": "app-pg"},
		"spec":     spec,
	}}
	u.SetGroupVersionKind(readiness.CNPGClusterGVK)
	return u
}

func vmObject(spec map[string]interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"namespace": ns, "name": "web-01"},
		"spec":     spec,
	}}
	u.SetGroupVersionKind(readiness.VirtualMachineGVK)
	return u
}

func ref(gvk schema.GroupVersionKind, name string) k4allv1alpha1.ObjectRef {
	return k4allv1alpha1.ObjectRef{Group: gvk.Group, Kind: gvk.Kind, Namespace: ns, Name: name}
}

func request(t *testing.T, id string, target k4allv1alpha1.ObjectRef) Request {
	return Request{Record: k4allv1alpha1.RemediationRecordStatus{ID: ID(id, target, "worker-1", "v2.8.0"), Remediation: id,
		Target: target, Node: "worker-1", Hop: "v2.8.0", By: k4allv1alpha1.RemediationByApproval},
		Entry: catalog(t).Remediation(id), Now: now}
}

func recordsOn(t *testing.T, u *unstructured.Unstructured) []k4allv1alpha1.RemediationRecord {
	t.Helper()
	recs, err := recordsOf(u)
	if err != nil {
		t.Fatal(err)
	}
	return recs
}

// Each catalog entry's change and its undo, on a fake target: the change,
// the record and the label in one write; the restore puts the target back
// as it was, record and label gone. Both are idempotent.
func TestApplyAndRestoreEachPrimitive(t *testing.T) {
	cluster := readiness.CNPGClusterGVK
	deployGVK := schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}
	pdbGVK := schema.GroupVersionKind{Group: "policy", Version: "v1", Kind: "PodDisruptionBudget"}
	for _, tc := range []struct {
		id    string
		obj   client.Object
		gvk   schema.GroupVersionKind
		name  string
		facts readiness.Facts
		check func(t *testing.T, applied *unstructured.Unstructured)
	}{
		{id: "cnpg-disable-pdb", obj: cnpgCluster(map[string]interface{}{"instances": int64(1)}), gvk: cluster, name: "app-pg",
			check: func(t *testing.T, u *unstructured.Unstructured) {
				if v, _, _ := unstructured.NestedBool(u.Object, "spec", "enablePDB"); v {
					t.Error("enablePDB still true")
				}
			}},
		{id: "cnpg-maintenance-window", obj: cnpgCluster(map[string]interface{}{"instances": int64(1)}), gvk: cluster, name: "app-pg",
			check: func(t *testing.T, u *unstructured.Unstructured) {
				w, _, _ := unstructured.NestedMap(u.Object, "spec", "nodeMaintenanceWindow")
				if w["inProgress"] != true || w["reusePVC"] != true {
					t.Errorf("window %v", w)
				}
			}},
		{id: "cnpg-add-replica", obj: cnpgCluster(map[string]interface{}{"instances": int64(1)}), gvk: cluster, name: "app-pg",
			check: func(t *testing.T, u *unstructured.Unstructured) {
				if v, _, _ := unstructured.NestedInt64(u.Object, "spec", "instances"); v != 2 {
					t.Errorf("instances %d", v)
				}
			}},
		{id: "vm-stop-start", obj: vmObject(map[string]interface{}{"runStrategy": "Always"}), gvk: readiness.VirtualMachineGVK, name: "web-01",
			check: func(t *testing.T, u *unstructured.Unstructured) {
				if v, _, _ := unstructured.NestedString(u.Object, "spec", "runStrategy"); v != "Halted" {
					t.Errorf("runStrategy %s", v)
				}
			}},
		{id: "vm-stop-start", obj: vmObject(map[string]interface{}{"running": true}), gvk: readiness.VirtualMachineGVK, name: "web-01",
			check: func(t *testing.T, u *unstructured.Unstructured) {
				if v, ok, _ := unstructured.NestedBool(u.Object, "spec", "running"); !ok || v {
					t.Errorf("running %v", v)
				}
				if _, ok, _ := unstructured.NestedString(u.Object, "spec", "runStrategy"); ok {
					t.Error("runStrategy set next to running")
				}
			}},
		{id: "pdb-scale-up", obj: &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web"},
			Spec: appsv1.DeploymentSpec{Replicas: ptr.To(int32(1))}}, gvk: deployGVK, name: "web",
			check: func(t *testing.T, u *unstructured.Unstructured) {
				if v, _, _ := unstructured.NestedInt64(u.Object, "spec", "replicas"); v != 2 {
					t.Errorf("replicas %d", v)
				}
			}},
		{id: "pdb-relax-for-node", obj: &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web"},
			Spec: policyv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(2))}}, gvk: pdbGVK, name: "web",
			facts: readiness.Facts{"pdbs": []interface{}{map[string]interface{}{"name": "web", "here": int64(2)}}},
			check: func(t *testing.T, u *unstructured.Unstructured) {
				if v, _, _ := unstructured.NestedInt64(u.Object, "spec", "maxUnavailable"); v != 2 {
					t.Errorf("maxUnavailable %d", v)
				}
				if _, ok, _ := unstructured.NestedFieldNoCopy(u.Object, "spec", "minAvailable"); ok {
					t.Error("minAvailable still there")
				}
			}},
	} {
		t.Run(tc.id, func(t *testing.T) { applyAndRestore(t, tc.id, tc.obj, tc.gvk, tc.name, tc.facts, tc.check) })
	}
}

// applyAndRestore applies remediation id to obj (gvk, name), checks the
// change, the record and the label, applies again (nothing changes), then
// restores it: the spec as it was, no record, no label; twice.
func applyAndRestore(t *testing.T, id string, obj client.Object, gvk schema.GroupVersionKind, name string,
	facts readiness.Facts, check func(t *testing.T, applied *unstructured.Unstructured)) {
	b := newTestbed(t, obj)
	before := b.get(gvk, name)
	req := request(t, id, ref(gvk, name))
	req.Facts = facts
	out, err := b.a.Apply(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.Message, "set ") {
		t.Errorf("message %q", out.Message)
	}
	applied := b.get(gvk, name)
	check(t, applied)
	if applied.GetLabels()[k4allv1alpha1.RemediatedLabel] != "true" {
		t.Error("no remediated label")
	}
	recs := recordsOn(t, applied)
	if len(recs) != 1 || recs[0].ID != req.Record.ID || recs[0].By != k4allv1alpha1.RemediationByApproval || !recs[0].At.Equal(&metav1.Time{Time: now}) {
		t.Fatalf("records %+v", recs)
	}

	// Again: nothing changes.
	if _, err := b.a.Apply(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if again := b.get(gvk, name); len(recordsOn(t, again)) != 1 || again.GetResourceVersion() != applied.GetResourceVersion() {
		t.Errorf("a second apply wrote again: %v", recordsOn(t, again))
	}

	out, err = b.a.Restore(context.Background(), req.Record)
	if err != nil {
		t.Fatal(err)
	}
	if out.Superseded || !strings.HasPrefix(out.Message, "put back") {
		t.Errorf("restore %+v", out)
	}
	after := b.get(gvk, name)
	if !equal(after.Object["spec"], before.Object["spec"]) {
		t.Errorf("spec after the restore %v, before %v", after.Object["spec"], before.Object["spec"])
	}
	if _, ok := after.GetLabels()[k4allv1alpha1.RemediatedLabel]; ok {
		t.Error("label left")
	}
	if _, ok := after.GetAnnotations()[k4allv1alpha1.RemediationsAnnotation]; ok {
		t.Error("annotation left")
	}
	out, err = b.a.Restore(context.Background(), req.Record)
	if err != nil || out.Superseded || !strings.Contains(out.Message, "nothing left") {
		t.Errorf("second restore %+v %v", out, err)
	}
}

// A leaf someone changed since k4all set it is left alone: Superseded.
// The others still come back.
func TestRestoreLeavesAChangedLeafAlone(t *testing.T) {
	b := newTestbed(t, cnpgCluster(map[string]interface{}{"instances": int64(1),
		"nodeMaintenanceWindow": map[string]interface{}{"inProgress": false, "reusePVC": false}}))
	req := request(t, "cnpg-maintenance-window", ref(readiness.CNPGClusterGVK, "app-pg"))
	if _, err := b.a.Apply(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	u := b.get(readiness.CNPGClusterGVK, "app-pg")
	_ = unstructured.SetNestedField(u.Object, false, "spec", "nodeMaintenanceWindow", "inProgress")
	if err := b.c.Update(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	out, err := b.a.Restore(context.Background(), req.Record)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Superseded || !strings.Contains(out.Message, "spec.nodeMaintenanceWindow.inProgress") {
		t.Errorf("restore %+v", out)
	}
	w, _, _ := unstructured.NestedMap(b.get(readiness.CNPGClusterGVK, "app-pg").Object, "spec", "nodeMaintenanceWindow")
	if w["inProgress"] != false || w["reusePVC"] != false {
		t.Errorf("window %v: reusePVC back to false, inProgress as the admin left it", w)
	}
}

// A change made meanwhile makes the write fail (resourceVersion): the next
// reconcile tries again on what it reads then.
func TestApplyFailsOnAConcurrentChange(t *testing.T) {
	b := newTestbed(t, cnpgCluster(map[string]interface{}{"instances": int64(1)}))
	stale := b.get(readiness.CNPGClusterGVK, "app-pg")
	fresh := stale.DeepCopy()
	_ = unstructured.SetNestedField(fresh.Object, int64(3), "spec", "instances")
	if err := b.c.Update(context.Background(), fresh); err != nil {
		t.Fatal(err)
	}
	patch := map[string]interface{}{"spec": map[string]interface{}{"enablePDB": false},
		"metadata": map[string]interface{}{"resourceVersion": stale.GetResourceVersion()}}
	if err := b.a.patch(context.Background(), stale, patch); err == nil {
		t.Error("a patch with a stale resourceVersion went through")
	}
}

func TestPrimitivesRefuse(t *testing.T) {
	deploy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web"}, Spec: appsv1.DeploymentSpec{Replicas: ptr.To(int32(1))}}
	deployRef := k4allv1alpha1.ObjectRef{Group: "apps", Kind: "Deployment", Namespace: ns, Name: "web"}
	pdbRef := k4allv1alpha1.ObjectRef{Group: "policy", Kind: "PodDisruptionBudget", Namespace: ns, Name: "web"}
	hpa := &autoscalingv2.HorizontalPodAutoscaler{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web"},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{
			APIVersion: "apps/v1", Kind: "Deployment", Name: "web"}, MaxReplicas: 3}}
	owned := &policyv1.PodDisruptionBudget{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web", OwnerReferences: []metav1.OwnerReference{{
		APIVersion: "ceph.rook.io/v1", Kind: "CephCluster", Name: "rook-ceph", UID: "u1", Controller: ptr.To(true)}}}}
	ownedDeploy := deploy.DeepCopy()
	ownedDeploy.OwnerReferences = []metav1.OwnerReference{{APIVersion: "example.com/v1", Kind: "Shop", Name: "shop", UID: "u2", Controller: ptr.To(true)}}

	for name, tc := range map[string]struct {
		objs   []client.Object
		id     string
		target k4allv1alpha1.ObjectRef
		entry  *readiness.Remediation
		want   string
	}{
		"Scale with an HPA":        {objs: []client.Object{deploy, hpa}, id: "pdb-scale-up", target: deployRef, want: "HorizontalPodAutoscaler web"},
		"Scale under a controller": {objs: []client.Object{ownedDeploy}, id: "pdb-scale-up", target: deployRef, want: "Shop shop controls"},
		"PDBRelax with an owner":   {objs: []client.Object{owned}, id: "pdb-relax-for-node", target: pdbRef, want: "CephCluster rook-ceph owns"},
		"VMStop on a Manual VM": {objs: []client.Object{vmObject(map[string]interface{}{"runStrategy": "Manual"})}, id: "vm-stop-start",
			target: ref(readiness.VirtualMachineGVK, "web-01"), want: "would not start again"},
		"MergePatch on metadata": {objs: []client.Object{deploy}, id: "relabel", target: deployRef,
			entry: loadEntry(t, "relabel", `{type: MergePatch, set: {metadata: {labels: {a: b}}}}`), want: "may not change metadata"},
		"an answer": {objs: []client.Object{deploy}, id: "acknowledge", target: deployRef, want: "changes nothing"},
	} {
		t.Run(name, func(t *testing.T) {
			b := newTestbed(t, tc.objs...)
			req := request(t, tc.id, tc.target)
			if tc.entry != nil {
				req.Entry = tc.entry
			}
			before := b.get(schema.GroupVersionKind{Group: tc.target.Group, Version: versionOf(tc.target), Kind: tc.target.Kind}, tc.target.Name)
			_, err := b.a.Apply(context.Background(), req)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !IsRefused(err) {
				t.Fatalf("err %v, want a refusal saying %q", err, tc.want)
			}
			after := b.get(schema.GroupVersionKind{Group: tc.target.Group, Version: versionOf(tc.target), Kind: tc.target.Kind}, tc.target.Name)
			if after.GetResourceVersion() != before.GetResourceVersion() {
				t.Error("the target was written")
			}
		})
	}
}

func versionOf(ref k4allv1alpha1.ObjectRef) string {
	for _, gvk := range Kinds {
		if gvk.Group == ref.Group && gvk.Kind == ref.Kind {
			return gvk.Version
		}
	}
	return "v1"
}

// loadEntry is a catalog entry from a rule file of its own.
func loadEntry(t *testing.T, id, action string) *readiness.Remediation {
	t.Helper()
	rs, err := readiness.Load(fstest.MapFS{"x.yaml": {Data: []byte("apiVersion: drain-rules.k4all.magesgate.com/v1\nremediations:\n" +
		"  - {id: " + id + ", title: x, risk: None, defaultMode: ask, target: owner, action: " + action + "}\n")}})
	if err != nil {
		t.Fatal(err)
	}
	return rs.Remediation(id)
}

// VMMigrate leaves a record and a live migration; it is ready once the
// migration Succeeded, failed when it failed; the restore deletes the
// migration k4all created.
func TestVMMigrate(t *testing.T) {
	b := newTestbed(t, vmObject(map[string]interface{}{"runStrategy": "Always"}))
	req := request(t, "vm-migrate-first", ref(readiness.VirtualMachineGVK, "web-01"))
	if _, err := b.a.Apply(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	m := b.get(migrationGVK, migrationName(req.Record.ID))
	if vmi, _, _ := unstructured.NestedString(m.Object, "spec", "vmiName"); vmi != "web-01" {
		t.Errorf("vmiName %s", vmi)
	}
	for _, tc := range []struct {
		phase   string
		ready   bool
		failure bool
	}{{"Running", false, false}, {"Succeeded", true, false}, {"Failed", false, true}} {
		_ = unstructured.SetNestedField(m.Object, tc.phase, "status", "phase")
		if err := b.c.Update(context.Background(), m); err != nil {
			t.Fatal(err)
		}
		m = b.get(migrationGVK, migrationName(req.Record.ID))
		ready, failure, err := b.a.Ready(context.Background(), req.Record, req.Entry)
		if err != nil || ready != tc.ready || (failure != "") != tc.failure {
			t.Errorf("%s: ready %v, failure %q, %v", tc.phase, ready, failure, err)
		}
	}
	if _, err := b.a.Restore(context.Background(), req.Record); err != nil {
		t.Fatal(err)
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(migrationGVK)
	if err := b.c.Get(context.Background(), types.NamespacedName{Namespace: ns, Name: migrationName(req.Record.ID)}, u); err == nil {
		t.Error("the migration is left")
	}
	if len(recordsOn(t, b.get(readiness.VirtualMachineGVK, "web-01"))) != 0 {
		t.Error("the record is left")
	}
}

// The status is rebuilt from the records on the targets: a lost status, a
// new leader or a recreated ClusterUpgrade finds them all.
func TestReadAndRebuild(t *testing.T) {
	b := newTestbed(t, cnpgCluster(map[string]interface{}{"instances": int64(1)}), vmObject(map[string]interface{}{"runStrategy": "Always"}))
	pg := request(t, "cnpg-maintenance-window", ref(readiness.CNPGClusterGVK, "app-pg"))
	vm := request(t, "vm-stop-start", ref(readiness.VirtualMachineGVK, "web-01"))
	vm.Record.By = k4allv1alpha1.RemediationByAuto
	vm.Now = now.Add(time.Minute)
	for _, req := range []Request{pg, vm} {
		if _, err := b.a.Apply(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	}
	found, problems, err := b.a.Read(context.Background())
	if err != nil || len(problems) > 0 {
		t.Fatal(err, problems)
	}
	if len(found) != 2 {
		t.Fatalf("found %+v", found)
	}
	got := Rebuild(nil, found, nil)
	if len(got) != 2 || got[0].ID != pg.Record.ID || got[1].ID != vm.Record.ID {
		t.Fatalf("rebuilt %+v", got)
	}
	for _, r := range got {
		if !r.OnTarget || r.Phase != k4allv1alpha1.RemediationApplying || r.Node != "worker-1" || r.Hop != "v2.8.0" || r.AppliedAt == nil {
			t.Errorf("%+v", r)
		}
	}
	if got[0].By != k4allv1alpha1.RemediationByApproval || got[1].By != k4allv1alpha1.RemediationByAuto {
		t.Errorf("by %s, %s", got[0].By, got[1].By)
	}
	if !strings.Contains(got[0].Message, "spec.nodeMaintenanceWindow.inProgress=true") {
		t.Errorf("message %q", got[0].Message)
	}

	// The previous status's phase stays while the change is on; a record
	// it lists that is not on a target stays, not on target.
	previous := []k4allv1alpha1.RemediationRecordStatus{
		{ID: pg.Record.ID, Phase: k4allv1alpha1.RemediationApplied, Message: "ready"},
		{ID: "rm-gone", Phase: k4allv1alpha1.RemediationRestoring},
	}
	got = Rebuild(previous, found, nil)
	if len(got) != 3 || got[0].Phase != k4allv1alpha1.RemediationApplied || got[0].Message != "ready" {
		t.Errorf("rebuilt %+v", got)
	}
	if last := got[2]; last.ID != "rm-gone" || last.OnTarget {
		t.Errorf("not on target %+v", last)
	}
}

// A v1 record without by, as the approved example writes it, reads back:
// by approval when an Apply approval of this upgrade answers it, else auto.
func TestRebuildReadsAV1RecordWithoutBy(t *testing.T) {
	value := `[{"v":1,"id":"rm-4c1f9a","remediation":"cnpg-maintenance-window","node":"worker-1",` +
		`"hop":"v2.8.0","at":"2026-11-24T01:20:00Z",` +
		`"saved":{"spec":{"nodeMaintenanceWindow":{"inProgress":false,"reusePVC":true}}},` +
		`"set":{"spec":{"nodeMaintenanceWindow":{"inProgress":true,"reusePVC":true}}}}]`
	u := cnpgCluster(map[string]interface{}{"instances": int64(1),
		"nodeMaintenanceWindow": map[string]interface{}{"inProgress": true, "reusePVC": true}})
	u.SetLabels(map[string]string{k4allv1alpha1.RemediatedLabel: "true"})
	u.SetAnnotations(map[string]string{k4allv1alpha1.RemediationsAnnotation: value})
	b := newTestbed(t, u)
	found, _, err := b.a.Read(context.Background())
	if err != nil || len(found) != 1 {
		t.Fatal(found, err)
	}
	target := ref(readiness.CNPGClusterGVK, "app-pg")
	approval := k4allv1alpha1.RemediationApproval{Remediation: "cnpg-maintenance-window", Target: target, Release: "v2.8.0"}
	if got := Rebuild(nil, found, UpgradeApprovals([]k4allv1alpha1.RemediationApproval{approval}, "v2.8.0")); got[0].By != k4allv1alpha1.RemediationByApproval {
		t.Errorf("by %s, want approval", got[0].By)
	}
	if got := Rebuild(nil, found, UpgradeApprovals([]k4allv1alpha1.RemediationApproval{approval}, "v2.9.0")); got[0].By != k4allv1alpha1.RemediationByAuto {
		t.Errorf("by %s, want auto (the approval is for another release)", got[0].By)
	}

	// And it restores as any other: inProgress back, reusePVC as saved.
	out, err := b.a.Restore(context.Background(), found[0].statusOf())
	if err != nil {
		t.Fatal(err)
	}
	if out.Superseded {
		t.Errorf("%+v", out)
	}
	w, _, _ := unstructured.NestedMap(b.get(readiness.CNPGClusterGVK, "app-pg").Object, "spec", "nodeMaintenanceWindow")
	if w["inProgress"] != false || w["reusePVC"] != true {
		t.Errorf("window %v", w)
	}
}

func (f Found) statusOf() k4allv1alpha1.RemediationRecordStatus {
	return k4allv1alpha1.RemediationRecordStatus{ID: f.Record.ID, Remediation: f.Record.Remediation, Target: f.Target,
		Node: f.Record.Node, Hop: f.Record.Hop}
}

// A record of another format version is never restored: it is named, and
// left alone.
func TestReadSkipsARecordItCannotRead(t *testing.T) {
	u := cnpgCluster(map[string]interface{}{})
	u.SetLabels(map[string]string{k4allv1alpha1.RemediatedLabel: "true"})
	u.SetAnnotations(map[string]string{k4allv1alpha1.RemediationsAnnotation: `[{"v":2,"id":"rm-x"}]`})
	b := newTestbed(t, u)
	found, problems, err := b.a.Read(context.Background())
	if err != nil || len(found) != 0 || len(problems) != 1 {
		t.Errorf("found %v, problems %v, %v", found, problems, err)
	}
}

func TestIDIsStable(t *testing.T) {
	target := ref(readiness.CNPGClusterGVK, "app-pg")
	a, b := ID("cnpg-maintenance-window", target, "worker-1", "v2.8.0"), ID("cnpg-maintenance-window", target, "worker-1", "v2.8.0")
	if a != b || !strings.HasPrefix(a, "rm-") || len(a) != 13 {
		t.Errorf("%s %s", a, b)
	}
	if a == ID("cnpg-maintenance-window", target, "worker-2", "v2.8.0") || a == ID("cnpg-maintenance-window", target, "worker-1", "v2.9.0") {
		t.Error("the id does not depend on the node and the hop")
	}
}

// A retry applied the fix again and its status was not read (its write was
// lost, or the cache is behind): the record on the target is newer than the
// one that failed. It is not taken for the change that failed, which is put
// back.
func TestRebuildReadsARetryAsApplying(t *testing.T) {
	b := newTestbed(t, cnpgCluster(map[string]interface{}{"instances": int64(1)}))
	req := request(t, "cnpg-maintenance-window", ref(readiness.CNPGClusterGVK, "app-pg"))
	if _, err := b.a.Apply(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	found, _, err := b.a.Read(context.Background())
	if err != nil || len(found) != 1 {
		t.Fatal(found, err)
	}
	for name, tc := range map[string]struct {
		failed time.Time
		want   k4allv1alpha1.RemediationPhase
	}{
		"the change that failed": {found[0].Record.At.Time, k4allv1alpha1.RemediationFailed},
		"applied since":          {found[0].Record.At.Add(-11 * time.Minute), k4allv1alpha1.RemediationApplying},
	} {
		at := metav1.NewTime(tc.failed)
		previous := req.Record
		previous.Phase, previous.Message, previous.AppliedAt = k4allv1alpha1.RemediationFailed, ApplyFailedPrefix+"not ready", &at
		got := Rebuild([]k4allv1alpha1.RemediationRecordStatus{previous}, found, nil)
		if len(got) != 1 || got[0].Phase != tc.want || strings.HasPrefix(got[0].Message, ApplyFailedPrefix) != (tc.want == previous.Phase) {
			t.Errorf("%s: %+v, want %s", name, got, tc.want)
		}
	}
}
