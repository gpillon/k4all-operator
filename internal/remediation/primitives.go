package remediation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	autoscalingv2 "k8s.io/api/autoscaling/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/readiness"
)

// The action primitives: what a catalog entry's action does to its target,
// what it saves, and how it is put back. Every change is one merge patch of
// the target, with the field manager k4all-remediation, that sets the
// change, the label and the record together, under a resourceVersion
// precondition: a concurrent change makes it fail, and the next reconcile
// tries again. The restore is the same for every primitive: compare and
// restore the record's set against its saved, so a record outlives the
// primitive that wrote it.
//
// +kubebuilder:rbac:groups=postgresql.cnpg.io,resources=clusters,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=kubevirt.io,resources=virtualmachines,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=kubevirt.io,resources=virtualmachineinstancemigrations,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=apps,resources=deployments;statefulsets;replicasets,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch

// Action types of the catalog this package implements.
const (
	ActionMergePatch = "MergePatch"
	ActionScale      = "Scale"
	ActionPDBRelax   = "PDBRelax"
	ActionVMStop     = "VMStop"
	ActionVMMigrate  = "VMMigrate"
)

// Kinds are the kinds the primitives change: where the operator looks for
// records, with the label RemediatedLabel. A kind whose CRD is not installed
// has none.
var Kinds = []schema.GroupVersionKind{
	readiness.CNPGClusterGVK,
	readiness.VirtualMachineGVK,
	{Group: "policy", Version: "v1", Kind: "PodDisruptionBudget"},
	{Group: "apps", Version: "v1", Kind: "Deployment"},
	{Group: "apps", Version: "v1", Kind: "StatefulSet"},
	{Group: "apps", Version: "v1", Kind: "ReplicaSet"},
}

// migrationGVK is KubeVirt's live migration, which VMMigrate creates.
var migrationGVK = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachineInstanceMigration"}

// Actuator applies and restores remediations.
type Actuator struct {
	// Client writes the targets, as RemediationFieldManager; its RESTMapper
	// finds their versions.
	Client client.Client
	// Reader reads them past the cache.
	Reader client.Reader
}

// Request is one apply: the record to write (id, remediation, target, node,
// hop, by), its catalog entry, and the facts of its target at this check
// (nil: none).
type Request struct {
	Record k4allv1alpha1.RemediationRecordStatus
	Entry  *readiness.Remediation
	Facts  readiness.Facts
	Now    time.Time
}

// Outcome is what an apply or a restore did.
type Outcome struct {
	// In words, for the record's message.
	Message string
	// Restore: a leaf someone changed since k4all set it was left alone, or
	// the target is gone.
	Superseded bool
	// The target as read before the write, for its Events; nil when gone.
	Target *unstructured.Unstructured
}

// Refused is a primitive that will not change its target: the reason is
// the message of the RemediationFailed finding.
type Refused struct{ Reason string }

func (r Refused) Error() string { return r.Reason }

func refuse(format string, args ...interface{}) error {
	return Refused{Reason: fmt.Sprintf(format, args...)}
}

// Apply writes the change of req's entry on its target, with the record.
// Applying a record the target carries already writes it again, so that a
// retry after a lost status is a no-op.
func (a Actuator) Apply(ctx context.Context, req Request) (Outcome, error) {
	rec, entry := req.Record, req.Entry
	switch {
	case entry == nil:
		return Outcome{}, refuse("the catalog has no remediation %s", rec.Remediation)
	case !entry.Changes():
		return Outcome{}, refuse("%s changes nothing: it is no change to apply", rec.Remediation)
	}
	obj, err := a.get(ctx, rec.Target)
	if err != nil {
		return Outcome{}, fmt.Errorf("read %s: %w", refName(rec.Target), err)
	}
	list, err := recordsOf(obj)
	if err != nil {
		return Outcome{}, err
	}
	if i := slices.IndexFunc(list, func(r k4allv1alpha1.RemediationRecord) bool { return r.ID == rec.ID }); i >= 0 {
		if entry.Action.Type == ActionVMMigrate {
			if err := a.migrate(ctx, rec, obj); err != nil {
				return Outcome{}, err
			}
		}
		return Outcome{Message: "set " + Describe(list[i].Set), Target: obj}, nil
	}
	var set map[string]interface{}
	switch entry.Action.Type {
	case ActionMergePatch:
		set, err = mergePatchSet(entry)
	case ActionScale:
		set, err = a.scaleSet(ctx, obj, entry)
	case ActionPDBRelax:
		set, err = pdbRelaxSet(obj, req.Facts)
	case ActionVMStop:
		set, err = vmStopSet(obj)
	case ActionVMMigrate:
		set, err = map[string]interface{}{}, vmMigrateCheck(obj)
	default:
		err = refuse("action %s is no primitive of this operator", entry.Action.Type)
	}
	if err != nil {
		return Outcome{}, err
	}
	record := k4allv1alpha1.RemediationRecord{ID: rec.ID, Remediation: rec.Remediation, Node: rec.Node, Hop: rec.Hop,
		At: metav1.NewTime(req.Now.UTC().Truncate(time.Second)), By: rec.By, Saved: savedOf(obj.Object, set), Set: set}
	list = append(list, record)
	value, err := k4allv1alpha1.EncodeRemediationRecords(list)
	if err != nil {
		return Outcome{}, err
	}
	patch := normalizeMap(set)
	patch["metadata"] = map[string]interface{}{
		"resourceVersion": obj.GetResourceVersion(),
		"labels":          map[string]interface{}{k4allv1alpha1.RemediatedLabel: "true"},
		"annotations":     map[string]interface{}{k4allv1alpha1.RemediationsAnnotation: value},
	}
	if err := a.patch(ctx, obj, patch); err != nil {
		return Outcome{}, fmt.Errorf("apply %s to %s: %w", rec.Remediation, refName(rec.Target), err)
	}
	if entry.Action.Type == ActionVMMigrate {
		if err := a.migrate(ctx, rec, obj); err != nil {
			return Outcome{}, err
		}
		return Outcome{Message: "migrating the VM live (migration " + migrationName(rec.ID) + ")", Target: obj}, nil
	}
	return Outcome{Message: "set " + Describe(set), Target: obj}, nil
}

// Ready is the primitive's own readiness of an applied record, besides its
// entry's readyWhen: VMMigrate is ready once its migration Succeeded, and
// failed when the migration failed (creating it again when it is missing).
// The others are ready once written.
func (a Actuator) Ready(ctx context.Context, rec k4allv1alpha1.RemediationRecordStatus, entry *readiness.Remediation) (ready bool, failure string, err error) {
	if entry == nil || entry.Action.Type != ActionVMMigrate {
		return true, "", nil
	}
	m := &unstructured.Unstructured{}
	m.SetGroupVersionKind(migrationGVK)
	err = a.Reader.Get(ctx, types.NamespacedName{Namespace: rec.Target.Namespace, Name: migrationName(rec.ID)}, m)
	switch {
	case apierrors.IsNotFound(err):
		vm, err := a.get(ctx, rec.Target)
		if err != nil {
			return false, "", client.IgnoreNotFound(err)
		}
		return false, "", a.migrate(ctx, rec, vm)
	case err != nil:
		return false, "", err
	}
	switch phase, _, _ := unstructured.NestedString(m.Object, "status", "phase"); phase {
	case "Succeeded":
		return true, "", nil
	case "Failed":
		return false, "the live migration " + migrationName(rec.ID) + " failed: the VM stays where it was", nil
	}
	return false, "", nil
}

// Restore puts back what the record changed on its target, leaf by leaf,
// and removes the record (and the label with the last one). A leaf someone
// changed since is left alone: the outcome is Superseded. A record the
// target no longer carries has nothing to put back; a target that is gone
// is Superseded.
func (a Actuator) Restore(ctx context.Context, rec k4allv1alpha1.RemediationRecordStatus) (Outcome, error) {
	obj, err := a.get(ctx, rec.Target)
	switch {
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		return Outcome{Message: refName(rec.Target) + " is gone: nothing to put back", Superseded: true}, nil
	case err != nil:
		return Outcome{}, fmt.Errorf("read %s: %w", refName(rec.Target), err)
	}
	if isVM(rec.Target) {
		if err := a.dropMigration(ctx, rec); err != nil {
			return Outcome{}, err
		}
	}
	list, err := recordsOf(obj)
	if err != nil {
		return Outcome{}, err
	}
	i := slices.IndexFunc(list, func(r k4allv1alpha1.RemediationRecord) bool { return r.ID == rec.ID })
	if i < 0 {
		return Outcome{Message: "nothing left to put back on " + refName(rec.Target), Target: obj}, nil
	}
	r := list[i]
	patch, restored, kept := restorePatch(obj.Object, r.Set, r.Saved)
	rest := append(list[:i:i], list[i+1:]...)
	md := map[string]interface{}{"resourceVersion": obj.GetResourceVersion()}
	if len(rest) == 0 {
		md["annotations"] = map[string]interface{}{k4allv1alpha1.RemediationsAnnotation: nil}
		md["labels"] = map[string]interface{}{k4allv1alpha1.RemediatedLabel: nil}
	} else {
		value, err := k4allv1alpha1.EncodeRemediationRecords(rest)
		if err != nil {
			return Outcome{}, err
		}
		md["annotations"] = map[string]interface{}{k4allv1alpha1.RemediationsAnnotation: value}
	}
	patch["metadata"] = md
	if err := a.patch(ctx, obj, patch); err != nil {
		return Outcome{}, fmt.Errorf("restore %s on %s: %w", rec.Remediation, refName(rec.Target), err)
	}
	out := Outcome{Message: "put back " + describeLeaves(restored), Target: obj}
	if len(restored) == 0 {
		out.Message = "nothing to put back"
	}
	if len(kept) > 0 {
		out.Superseded = true
		out.Message += "; left alone, changed since k4all set it: " + describeLeaves(kept)
	}
	return out, nil
}

// Read lists the records on the targets: the objects of Kinds with the
// label RemediatedLabel. A record that cannot be read (another format
// version, broken JSON) is left out, named in problems: the operator never
// restores what it cannot read.
func (a Actuator) Read(ctx context.Context) (found []Found, problems []string, err error) {
	for _, gvk := range Kinds {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
		err := a.Reader.List(ctx, list, client.MatchingLabels{k4allv1alpha1.RemediatedLabel: "true"})
		switch {
		case meta.IsNoMatchError(err) || apierrors.IsNotFound(err):
			continue
		case err != nil:
			return nil, nil, fmt.Errorf("list %s with %s: %w", gvk.Kind, k4allv1alpha1.RemediatedLabel, err)
		}
		for i := range list.Items {
			obj := &list.Items[i]
			recs, err := recordsOf(obj)
			if err != nil {
				problems = append(problems, fmt.Sprintf("%s %s: %v", gvk.Kind, refName(refOf(obj)), err))
				continue
			}
			for _, r := range recs {
				found = append(found, Found{Target: refOf(obj), Record: r})
			}
		}
	}
	return found, problems, nil
}

// Exists tells whether the object ref names is there.
func (a Actuator) Exists(ctx context.Context, ref k4allv1alpha1.ObjectRef) (bool, error) {
	_, err := a.get(ctx, ref)
	switch {
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		return false, nil
	case err != nil:
		return false, err
	}
	return true, nil
}

// Object is the object ref names, for Events; nil when it cannot be read.
func (a Actuator) Object(ctx context.Context, ref k4allv1alpha1.ObjectRef) *unstructured.Unstructured {
	obj, err := a.get(ctx, ref)
	if err != nil {
		return nil
	}
	return obj
}

func (a Actuator) get(ctx context.Context, ref k4allv1alpha1.ObjectRef) (*unstructured.Unstructured, error) {
	m, err := a.Client.RESTMapper().RESTMapping(schema.GroupKind{Group: ref.Group, Kind: ref.Kind})
	if err != nil {
		return nil, err
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(m.GroupVersionKind)
	if err := a.Reader.Get(ctx, types.NamespacedName{Namespace: ref.Namespace, Name: ref.Name}, obj); err != nil {
		return nil, err
	}
	return obj, nil
}

func (a Actuator) patch(ctx context.Context, obj *unstructured.Unstructured, patch map[string]interface{}) error {
	data, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	target := &unstructured.Unstructured{}
	target.SetGroupVersionKind(obj.GroupVersionKind())
	target.SetNamespace(obj.GetNamespace())
	target.SetName(obj.GetName())
	return a.Client.Patch(ctx, target, client.RawPatch(types.MergePatchType, data),
		client.FieldOwner(k4allv1alpha1.RemediationFieldManager))
}

// recordsOf are the records obj carries.
func recordsOf(obj *unstructured.Unstructured) ([]k4allv1alpha1.RemediationRecord, error) {
	value, ok := obj.GetAnnotations()[k4allv1alpha1.RemediationsAnnotation]
	if !ok || value == "" {
		return nil, nil
	}
	return k4allv1alpha1.DecodeRemediationRecords(value)
}

// mergePatchSet is a MergePatch entry's set. It never touches metadata:
// the record's own label and annotation are the primitive's.
func mergePatchSet(entry *readiness.Remediation) (map[string]interface{}, error) {
	set, ok := entry.Action.Params["set"].(map[string]interface{})
	if !ok || len(set) == 0 {
		return nil, refuse("%s: a MergePatch needs set", entry.ID)
	}
	for _, k := range []string{"metadata", "apiVersion", "kind"} {
		if _, ok := set[k]; ok {
			return nil, refuse("%s: a MergePatch may not change %s (only the record's own label and annotation)", entry.ID, k)
		}
	}
	return normalizeMap(set), nil
}

// scaleSet adds the entry's replicas (1 when not set) to a Deployment,
// StatefulSet or ReplicaSet that nothing else sizes: no controller above it,
// no HPA, no GitOps.
func (a Actuator) scaleSet(ctx context.Context, obj *unstructured.Unstructured, entry *readiness.Remediation) (map[string]interface{}, error) {
	gvk := obj.GroupVersionKind()
	if gvk.Group != "apps" || !slices.Contains([]string{"Deployment", "StatefulSet", "ReplicaSet"}, gvk.Kind) {
		return nil, refuse("Scale changes a Deployment, StatefulSet or ReplicaSet, not a %s", gvk.Kind)
	}
	if c := metav1.GetControllerOf(obj); c != nil {
		return nil, refuse("%s %s controls %s and would undo a new replica count", c.Kind, c.Name, refName(refOf(obj)))
	}
	if tool, app := readiness.GitOps(obj.Object); tool != "" {
		return nil, refuse("%s is managed by %s %s, which would undo a new replica count", refName(refOf(obj)), tool, app)
	}
	hpas := &autoscalingv2.HorizontalPodAutoscalerList{}
	if err := a.Reader.List(ctx, hpas, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil, fmt.Errorf("list the HorizontalPodAutoscalers of %s: %w", obj.GetNamespace(), err)
	}
	for _, h := range hpas.Items {
		ref := h.Spec.ScaleTargetRef
		gv, _ := schema.ParseGroupVersion(ref.APIVersion)
		if gv.Group == gvk.Group && ref.Kind == gvk.Kind && ref.Name == obj.GetName() {
			return nil, refuse("HorizontalPodAutoscaler %s sets the replicas of %s", h.Name, refName(refOf(obj)))
		}
	}
	replicas, found, _ := unstructured.NestedInt64(obj.Object, "spec", "replicas")
	if !found {
		replicas = 1
	}
	n := int64(1)
	if v, ok := normalize(entry.Action.Params["replicas"]).(int64); ok && v > 0 {
		n = v
	}
	return map[string]interface{}{"spec": map[string]interface{}{"replicas": replicas + n}}, nil
}

// pdbRelaxSet lets a budget with no owner have as many pods unavailable as
// it has on the node (the facts' pdbs[].here), for the node's hop:
// maxUnavailable that number, minAvailable gone. Never a budget with an
// owner: its operator would set it back.
func pdbRelaxSet(obj *unstructured.Unstructured, facts readiness.Facts) (map[string]interface{}, error) {
	if obj.GroupVersionKind().GroupKind() != (schema.GroupKind{Group: "policy", Kind: "PodDisruptionBudget"}) {
		return nil, refuse("PDBRelax changes a PodDisruptionBudget, not a %s", obj.GetKind())
	}
	if owners := obj.GetOwnerReferences(); len(owners) > 0 {
		return nil, refuse("%s %s owns budget %s and would set it back", owners[0].Kind, owners[0].Name, refName(refOf(obj)))
	}
	here := int64(0)
	list, _ := facts["pdbs"].([]interface{})
	for _, b := range list {
		if m, _ := b.(map[string]interface{}); m["name"] == obj.GetName() {
			here, _ = normalize(m["here"]).(int64)
		}
	}
	if here < 1 {
		return nil, refuse("cannot tell the pods of budget %s on the node", refName(refOf(obj)))
	}
	return map[string]interface{}{"spec": map[string]interface{}{"maxUnavailable": here, "minAvailable": nil}}, nil
}

// vmStopSet stops a VirtualMachine cleanly: runStrategy Halted (KubeVirt
// refuses a VM that sets both running and runStrategy, so one that still
// uses running gets running false). Only a VM KubeVirt keeps running by
// itself, which starts again once the saved value is back.
func vmStopSet(obj *unstructured.Unstructured) (map[string]interface{}, error) {
	if !isVM(refOf(obj)) {
		return nil, refuse("VMStop changes a VirtualMachine, not a %s", obj.GetKind())
	}
	strategy, _, _ := unstructured.NestedString(obj.Object, "spec", "runStrategy")
	running, _, _ := unstructured.NestedBool(obj.Object, "spec", "running")
	switch {
	case strategy == "Always" || strategy == "RerunOnFailure":
		return map[string]interface{}{"spec": map[string]interface{}{"runStrategy": "Halted"}}, nil
	case strategy != "":
		return nil, refuse("VM %s has runStrategy %s: it would not start again by itself", refName(refOf(obj)), strategy)
	case running:
		return map[string]interface{}{"spec": map[string]interface{}{"running": false}}, nil
	}
	return nil, refuse("VM %s is not running", refName(refOf(obj)))
}

func vmMigrateCheck(obj *unstructured.Unstructured) error {
	if !isVM(refOf(obj)) {
		return refuse("VMMigrate moves a VirtualMachine, not a %s", obj.GetKind())
	}
	return nil
}

// migrationName is the name of the live migration a VMMigrate record
// creates.
func migrationName(id string) string { return "k4all-" + id }

// migrate creates the record's live migration of the VM, once.
func (a Actuator) migrate(ctx context.Context, rec k4allv1alpha1.RemediationRecordStatus, vm *unstructured.Unstructured) error {
	m := &unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"namespace": vm.GetNamespace(), "name": migrationName(rec.ID),
			"labels": map[string]interface{}{"app.kubernetes.io/managed-by": "k4all-operator"}},
		"spec": map[string]interface{}{"vmiName": vm.GetName()},
	}}
	m.SetGroupVersionKind(migrationGVK)
	if err := a.Client.Create(ctx, m, client.FieldOwner(k4allv1alpha1.RemediationFieldManager)); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create the live migration of VM %s: %w", refName(rec.Target), err)
	}
	return nil
}

// dropMigration deletes the live migration a VMMigrate record created, if
// there is one: k4all deletes only what it created.
func (a Actuator) dropMigration(ctx context.Context, rec k4allv1alpha1.RemediationRecordStatus) error {
	m := &unstructured.Unstructured{}
	m.SetGroupVersionKind(migrationGVK)
	m.SetNamespace(rec.Target.Namespace)
	m.SetName(migrationName(rec.ID))
	err := a.Client.Delete(ctx, m)
	if err == nil || apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil
	}
	return fmt.Errorf("delete the live migration %s: %w", m.GetName(), err)
}

func isVM(ref k4allv1alpha1.ObjectRef) bool {
	return ref.Group == readiness.VirtualMachineGVK.Group && ref.Kind == readiness.VirtualMachineGVK.Kind
}

func refOf(obj *unstructured.Unstructured) k4allv1alpha1.ObjectRef {
	gvk := obj.GroupVersionKind()
	return k4allv1alpha1.ObjectRef{Group: gvk.Group, Kind: gvk.Kind, Namespace: obj.GetNamespace(), Name: obj.GetName()}
}

func refName(ref k4allv1alpha1.ObjectRef) string {
	name := ref.Name
	if ref.Namespace != "" {
		name = ref.Namespace + "/" + name
	}
	return ref.Kind + " " + name
}

// IsRefused tells whether err is a primitive's refusal, or the API server's
// (forbidden, invalid): no retry changes it.
func IsRefused(err error) bool {
	var r Refused
	return errors.As(err, &r) || apierrors.IsForbidden(err) || apierrors.IsInvalid(err) || apierrors.IsNotFound(err) ||
		meta.IsNoMatchError(err)
}
