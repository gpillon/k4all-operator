package readiness

import (
	"fmt"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The remediations' side of a check: the options a finding offers (their
// mode, and a note on objects GitOps manages), the answer that changes
// nothing (acknowledge), Ceph's health gate, and the facts a remediation's
// conditions read once it is applied.

// Catalog ids the operator itself refers to.
const (
	// AcknowledgeID changes nothing: the answer is the approval. Every
	// finding that blocks or disrupts a drain without an option of its own
	// offers it, so that it can always be answered (an Accept goes on).
	AcknowledgeID = "acknowledge"
	// CephWaitHealthID waits for Ceph's health: it is never forced. An
	// Accept of it for one node lets that node go on a HEALTH_WARN outside
	// the allowlist.
	CephWaitHealthID = "ceph-wait-health"
)

// Action types that change nothing: their entries are answers or gates,
// never applied, and they leave no record.
const (
	ActionAcknowledge = "Acknowledge"
	ActionWaitFor     = "WaitFor"
)

// Changes tells whether the entry's action changes an object: neither an
// answer (Acknowledge) nor a gate (WaitFor).
func (r *Remediation) Changes() bool {
	return r != nil && r.Action.Type != ActionAcknowledge && r.Action.Type != ActionWaitFor
}

// option is the option r offers for target: its mode in effect, risk and
// summary. auto is never in effect on a target GitOps manages (Argo CD,
// Flux): its sync may revert the change, so the option says so and asks.
func (c *checker) option(r *Remediation, target k4allv1alpha1.ObjectRef) k4allv1alpha1.RemediationOption {
	o := k4allv1alpha1.RemediationOption{Remediation: r.ID, Target: target, Mode: c.mode(r), Risk: r.Risk, Summary: r.Summary}
	if note := gitopsNote(gitops(c.st.object(target))); note != "" && r.Changes() {
		if o.Mode == k4allv1alpha1.RemediationModeAuto {
			o.Mode = k4allv1alpha1.RemediationModeAsk
		}
		o.Summary = cutMessage(strings.TrimPrefix(o.Summary+"; "+note, "; "))
	}
	return o
}

// gitopsNote is what an option says of a target GitOps manages; "" for
// none.
func gitopsNote(g map[string]any) string {
	tool, _ := g["tool"].(string)
	app, _ := g["app"].(string)
	switch tool {
	case "argocd":
		return "managed by Argo CD app " + app + ": pause its sync or apply the fix in Git"
	case "flux":
		return "managed by Flux " + app + ": suspend it or apply the fix in Git"
	}
	return ""
}

// acknowledge gives each finding that blocks or disrupts the node, and has
// no option, the catalog's acknowledge: an Accept of it goes on with the
// disruption (with drain.confirmDisruptions, the answer the node waits
// for).
func (c *checker) acknowledge(fs []Finding) {
	entry := c.rs.Remediation(AcknowledgeID)
	if entry == nil {
		return
	}
	for i := range fs {
		if fs[i].Severity == k4allv1alpha1.FindingInfo || len(fs[i].Remediations) > 0 {
			continue
		}
		fs[i].Remediations = []k4allv1alpha1.RemediationOption{c.option(entry, fs[i].Object)}
	}
}

// cephOffers are the options of Ceph's health gate on a HEALTH_WARN outside
// the allowlist: the catalog entries for CephNotHealthy, on the CephCluster.
func (c *checker) cephOffers(ref k4allv1alpha1.ObjectRef) []k4allv1alpha1.RemediationOption {
	var out []k4allv1alpha1.RemediationOption
	for _, r := range c.rs.Remediations {
		if contains(r.For, KindCephNotHealthy) {
			out = append(out, c.option(r, ref))
		}
	}
	return out
}

// UnknownModes is the ClusterConfig condition UnknownRemediation of the
// modes of spec.upgrades.remediations: the ids the catalog does not have
// (reason UnknownId) and auto on an entry it does not mark autoAllowed
// (AutoNotAllowed), each read as the entry's default. UnknownId wins when
// both are there. False when every mode counts.
func (rs *RuleSet) UnknownModes(modes map[string]k4allv1alpha1.RemediationMode) (reason, message string, unknown bool) {
	var ids, auto []string
	for id, m := range modes {
		r := rs.Remediation(id)
		switch {
		case r == nil:
			ids = append(ids, id)
		case m == k4allv1alpha1.RemediationModeAuto && !r.AutoAllowed:
			auto = append(auto, id)
		}
	}
	sort.Strings(ids)
	sort.Strings(auto)
	var parts []string
	if len(ids) > 0 {
		reason = k4allv1alpha1.ReasonUnknownRemediationID
		parts = append(parts, "no remediation of the catalog has the id "+strings.Join(ids, ", ")+": ignored")
	}
	if len(auto) > 0 {
		if reason == "" {
			reason = k4allv1alpha1.ReasonAutoNotAllowed
		}
		parts = append(parts, "auto is not allowed for "+strings.Join(auto, ", ")+": read as its default")
	}
	return reason, strings.Join(parts, "; "), len(parts) > 0
}

// object is the object ref names as the snapshot has it, as JSON; nil when
// the check did not read it.
func (st *state) object(ref k4allv1alpha1.ObjectRef) map[string]any {
	if st == nil {
		return nil
	}
	is := func(namespace, name string) bool { return namespace == ref.Namespace && name == ref.Name }
	toJSON := func(obj runtime.Object, apiVersion, kind string) map[string]any {
		u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		if err != nil {
			return nil
		}
		u["apiVersion"], u["kind"] = apiVersion, kind
		return u
	}
	switch (schema.GroupKind{Group: ref.Group, Kind: ref.Kind}) {
	case schema.GroupKind{Kind: "Pod"}:
		if p := st.byKey[ref.Namespace+"/"+ref.Name]; p != nil {
			return toJSON(p.pod, "v1", "Pod")
		}
		return nil
	case schema.GroupKind{Group: "policy", Kind: "PodDisruptionBudget"}:
		for _, b := range st.budgets {
			if is(b.pdb.Namespace, b.pdb.Name) {
				return toJSON(b.pdb, "policy/v1", "PodDisruptionBudget")
			}
		}
		return nil
	case schema.GroupKind{Kind: "PersistentVolumeClaim"}:
		if pvc := st.pvcs[ref.Namespace+"/"+ref.Name]; pvc != nil {
			return toJSON(pvc, "v1", "PersistentVolumeClaim")
		}
		return nil
	case schema.GroupKind{Kind: "Node"}:
		if n := st.nodes[ref.Name]; n != nil {
			return toJSON(n, "v1", "Node")
		}
		return nil
	}
	if obj, ok := st.objects[objKey{Group: ref.Group, Kind: ref.Kind, Namespace: ref.Namespace, Name: ref.Name}]; ok {
		return obj
	}
	for _, list := range [][]unstructured.Unstructured{st.snap.CephClusters, st.snap.CephBlockPools, st.snap.KubeVirts} {
		for i := range list {
			u := &list[i]
			if gk := u.GroupVersionKind().GroupKind(); gk.Group == ref.Group && gk.Kind == ref.Kind && is(u.GetNamespace(), u.GetName()) {
				return u.Object
			}
		}
	}
	return nil
}

// TargetFacts are the facts a remediation's conditions (readyWhen,
// restoreWhen, restoredWhen) and its action read for target, the object it
// changes for the drain of node: the facts of a pod the target is about at
// this check (its owner or VM is the target, a budget of it is, or it is the
// target), one on node first; else the target's own: owner, and vm for a
// VirtualMachine, the object as the snapshot has it, namespacePods where the
// pods run, cluster as for a pod on node, the others empty. node.done is
// done: whether node is done with the record's hop, which the check's own
// Done may not say (a record of an earlier hop). False when the check knows
// nothing of target.
func (r *Result) TargetFacts(target k4allv1alpha1.ObjectRef, node string, done bool) (Facts, bool) {
	if r == nil || r.st == nil {
		return nil, false
	}
	var pick Facts
	for _, key := range sortedKeys(r.facts) {
		f := r.facts[key]
		if !factsAbout(f, key, target) {
			continue
		}
		if pick == nil || (factsNode(f) == node && factsNode(pick) != node) {
			pick = f
		}
	}
	obj := r.st.object(target)
	if pick == nil && obj == nil {
		return nil, false
	}
	out := Facts{}
	if pick != nil {
		for k, v := range pick {
			out[k] = v
		}
	} else {
		c := &checker{st: r.st, done: r.done, single: r.single, osdHosts: r.osdHosts}
		vm := map[string]any{}
		if isVM(target) && target.Kind == VirtualMachineGVK.Kind {
			vm = obj
		}
		out = Facts{
			"pod": map[string]any{}, "owner": obj, "workload": map[string]any{}, "pdbs": []any{},
			"volumes": []any{}, "vmi": map[string]any{}, "vm": vm,
			"placement":      map[string]any{"restartTargets": []any{}, "pinned": false, "stays": false},
			"namespacePods":  r.namespacePodsAsRead(target.Namespace),
			"cluster":        c.clusterFacts(node),
			"evictionDryRun": map[string]any{},
		}
	}
	nf := map[string]any{"name": node, "role": "", "single": r.single, "ready": false, "done": done}
	if n := r.st.nodes[node]; n != nil {
		nf["role"], nf["ready"] = n.Annotations[k4allv1alpha1.NodeTypeAnnotation], nodeReady(n)
	}
	out["node"] = nf
	return out, true
}

// namespacePodsAsRead is the light view of a namespace's pods where they
// run, not where the check's simulated drains moved them.
func (r *Result) namespacePodsAsRead(ns string) []any {
	out := []any{}
	for _, q := range r.st.pods {
		if q.pod.Namespace != ns || q.finished {
			continue
		}
		out = append(out, map[string]any{
			"metadata": map[string]any{"name": q.pod.Name, "labels": stringMap(q.pod.Labels)},
			"node":     q.home, "ready": q.ready() && q.running(),
		})
	}
	return out
}

// factsAbout tells whether f, the facts of pod (namespace/name), are about
// target: the pod is the target, or its owner, its VM or one of its
// budgets is.
func factsAbout(f Facts, pod string, target k4allv1alpha1.ObjectRef) bool {
	switch (schema.GroupKind{Group: target.Group, Kind: target.Kind}) {
	case schema.GroupKind{Kind: "Pod"}:
		return pod == target.Namespace+"/"+target.Name
	case schema.GroupKind{Group: "policy", Kind: "PodDisruptionBudget"}:
		if ns, _, _ := strings.Cut(pod, "/"); ns != target.Namespace {
			return false
		}
		list, _ := f["pdbs"].([]any)
		for _, b := range list {
			if m, _ := b.(map[string]any); m["name"] == target.Name {
				return true
			}
		}
		return false
	}
	for _, key := range []string{"owner", "vm"} {
		if obj, ok := f[key].(map[string]any); ok && refersTo(obj, target) {
			return true
		}
	}
	return false
}

func refersTo(obj map[string]any, target k4allv1alpha1.ObjectRef) bool {
	u := unstructured.Unstructured{Object: obj}
	gv, err := schema.ParseGroupVersion(u.GetAPIVersion())
	return err == nil && gv.Group == target.Group && u.GetKind() == target.Kind &&
		u.GetNamespace() == target.Namespace && u.GetName() == target.Name
}

func factsNode(f Facts) string {
	n, _ := f["node"].(map[string]any)
	name, _ := n["name"].(string)
	return name
}

// OptionText names an option in messages: "<remediation> on <namespace>/<name>".
func OptionText(o k4allv1alpha1.RemediationOption) string {
	return fmt.Sprintf("%s on %s", o.Remediation, objectName(o.Target))
}

// GitOps names the GitOps tool that manages obj (argocd or flux) and its
// application, from its tracking label or annotation; "" when none does.
func GitOps(obj map[string]any) (tool, app string) {
	g := gitops(obj)
	tool, _ = g["tool"].(string)
	app, _ = g["app"].(string)
	return tool, app
}
