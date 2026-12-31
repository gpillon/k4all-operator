package readiness

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// podFacts are the Facts of a pod the drain of node moves.
func (c *checker) podFacts(p *simPod, pl *plan, node string) Facts {
	f := Facts{
		"pod":            c.podJSON(p),
		"owner":          p.ownerObj,
		"workload":       c.workloadFacts(p),
		"pdbs":           pdbFacts(pl),
		"volumes":        volumeFacts(p, pl),
		"vmi":            map[string]any{},
		"vm":             map[string]any{},
		"placement":      map[string]any{"restartTargets": strings2any(pl.targets), "pinned": pl.pinned, "stays": pl.stays != ""},
		"namespacePods":  c.namespacePods(p.pod.Namespace),
		"node":           c.nodeFacts(node),
		"cluster":        c.clusterFacts(node),
		"evictionDryRun": map[string]any{},
	}
	if a, ok := c.st.snap.DryRuns[p.key]; ok {
		f["evictionDryRun"] = map[string]any{"code": int64(a.Code), "message": a.Message}
	}
	if v := p.vm; v != nil {
		f["vmi"] = map[string]any{
			"name":                 v.vmi.GetName(),
			"evictionStrategy":     v.strategy,
			"liveMigratable":       v.liveMigratable,
			"liveMigratableReason": v.reason,
			"clipboardHook":        v.clipboard,
			"hostDevices":          strings2any(v.hostDevices),
			"hookSidecars":         orEmpty(v.sidecars),
			"cpuModel":             v.cpuModel,
			"cpuVendor":            cpuVendor(c.st.nodes[p.node]),
			"migrationTargets":     strings2any(pl.migrationTargets),
			"restartTargets":       strings2any(pl.restartTargets),
			"runStrategy":          v.runStrategy,
			"gracePeriodSeconds":   v.grace,
			"migrates":             pl.migrates,
		}
		f["placement"] = map[string]any{"restartTargets": strings2any(pl.restartTargets), "pinned": pl.pinned, "stays": pl.stays != ""}
		if v.vm != nil {
			f["vm"] = v.vm.Object
		}
	}
	return f
}

// podJSON is the pod as JSON, on the node the simulation has it on.
func (c *checker) podJSON(p *simPod) map[string]any {
	if p.json != nil {
		return p.json
	}
	u, err := runtime.DefaultUnstructuredConverter.ToUnstructured(p.pod)
	if err != nil {
		u = map[string]any{}
	}
	u["apiVersion"], u["kind"] = "v1", "Pod"
	if spec, ok := u["spec"].(map[string]any); ok && p.node != p.home {
		spec["nodeName"] = p.node
	}
	p.json = u
	return u
}

func (c *checker) workloadFacts(p *simPod) map[string]any {
	if p.owner == (objKey{}) {
		return map[string]any{}
	}
	pods := c.st.sameOwner(p.owner)
	byNode := map[string]any{}
	ready := int64(0)
	for _, q := range pods {
		n, _ := byNode[q.node].(int64)
		byNode[q.node] = n + 1
		if q.ready() {
			ready++
		}
	}
	replicas := int64(len(pods))
	readyReplicas := ready
	obj := p.ownerObj
	if v, ok, _ := unstructured.NestedInt64(obj, "spec", "replicas"); ok {
		replicas = v
	} else if v, ok, _ := unstructured.NestedInt64(obj, "spec", "instances"); ok {
		replicas = v
	}
	if v, ok, _ := unstructured.NestedInt64(obj, "status", "readyReplicas"); ok {
		readyReplicas = v
	} else if v, ok, _ := unstructured.NestedInt64(obj, "status", "readyInstances"); ok {
		readyReplicas = v
	}
	return map[string]any{
		"kind": p.owner.Kind, "name": p.owner.Name, "replicas": replicas, "readyReplicas": readyReplicas,
		"byNode": byNode, "hpa": c.st.hpaTargets[p.owner], "gitops": gitops(obj),
	}
}

// gitops is the GitOps tool that manages an object, from its tracking
// label or annotation: {tool, app}, or {}.
func gitops(obj map[string]any) map[string]any {
	u := unstructured.Unstructured{Object: obj}
	labels, annotations := u.GetLabels(), u.GetAnnotations()
	if id := annotations["argocd.argoproj.io/tracking-id"]; id != "" {
		app, _, _ := strings.Cut(id, ":")
		return map[string]any{"tool": "argocd", "app": app}
	}
	if app := labels["argocd.argoproj.io/instance"]; app != "" {
		return map[string]any{"tool": "argocd", "app": app}
	}
	for _, k := range []string{"kustomize.toolkit.fluxcd.io/name", "helm.toolkit.fluxcd.io/name"} {
		if app := labels[k]; app != "" {
			return map[string]any{"tool": "flux", "app": app}
		}
	}
	return map[string]any{}
}

func pdbFacts(pl *plan) []any {
	out := make([]any, 0, len(pl.budgets))
	for _, nb := range pl.budgets {
		s := nb.b.pdb.Status
		out = append(out, map[string]any{
			"name": nb.b.pdb.Name, "allowed": int64(s.DisruptionsAllowed), "healthy": int64(s.CurrentHealthy),
			"expected": int64(s.ExpectedPods), "desired": int64(s.DesiredHealthy), "here": int64(len(nb.here) + len(nb.stay)),
			"neverAllows": nb.neverAllows, "exhausted": nb.exhausted || (nb.overrun && !nb.neverAllows), "owner": nb.b.owner,
			"rook": nb.b.rook, "allowedWithOneMore": allowedWithOneMore(nb.b.pdb),
		})
	}
	return out
}

func volumeFacts(p *simPod, pl *plan) []any {
	bound := map[string]bool{}
	for _, v := range pl.bound {
		bound[v.claim] = true
	}
	var out []any
	for _, v := range p.volumes {
		if v.claim == "" {
			continue
		}
		out = append(out, map[string]any{
			"claim": v.claim, "storageClass": v.storageClass, "driver": v.driver,
			"accessModes": strings2any(v.accessModes), "nodeBound": bound[v.claim], "shared": v.shared(),
		})
	}
	return orEmpty(out)
}

// namespacePods is a light view of the pods of a namespace, where the
// simulation has them.
func (c *checker) namespacePods(ns string) []any {
	if out, ok := c.nsPods[ns]; ok {
		return out
	}
	out := []any{}
	for _, q := range c.st.pods {
		if q.pod.Namespace != ns || q.finished || q.gone {
			continue
		}
		out = append(out, map[string]any{
			"metadata": map[string]any{"name": q.pod.Name, "labels": stringMap(q.pod.Labels)},
			"node":     q.node, "ready": q.ready() && q.running(),
		})
	}
	c.nsPods[ns] = out
	return out
}

func (c *checker) nodeFacts(name string) map[string]any {
	n := c.st.nodes[name]
	return map[string]any{
		"name": name, "role": n.Annotations[k4allv1alpha1.NodeTypeAnnotation], "single": c.single,
		"ready": nodeReady(n), "done": c.done[name],
	}
}

func (c *checker) clusterFacts(node string) map[string]any {
	st := c.st
	others := int64(0)
	for _, name := range st.nodeNames {
		if n := st.nodes[name]; name != node && nodeReady(n) && !st.cordoned(n) {
			others++
		}
	}
	kv := map[string]any{"installed": st.kubevirt != nil}
	if st.kubevirt != nil {
		s, _, _ := unstructured.NestedString(st.kubevirt, "spec", "configuration", "evictionStrategy")
		kv["evictionStrategy"] = s
	}
	ceph := map[string]any{"present": len(st.snap.CephClusters) > 0, "osdHosts": int64(c.osdHosts)}
	if len(st.snap.CephClusters) > 0 {
		cc := &st.snap.CephClusters[0]
		h, _, _ := unstructured.NestedString(cc.Object, "status", "ceph", "health")
		ceph["health"] = h
		ceph["checks"] = strings2any(cephChecks(cc))
	}
	return map[string]any{"nodes": int64(len(st.nodeNames)), "schedulableOthers": others, "kubevirt": kv, "ceph": ceph}
}

// applyRules evaluates the rules on a pod's facts, and returns their
// findings and the kinds they supersede for the pod.
func (c *checker) applyRules(p *simPod, f Facts, node string) ([]Finding, map[string]bool) {
	var out []Finding
	var sup map[string]bool
	for _, r := range c.rs.Rules {
		if c.broke {
			return out, sup
		}
		match, cost, err := r.when.evalBool(f)
		if c.charge(cost, r, node) {
			return out, sup
		}
		if err != nil {
			c.evalProblem(r.ID, r.File, fmt.Sprintf("when, pod %s: %v", p.key, err))
			continue
		}
		if !match {
			continue
		}
		msg, cost, err := r.message.evalString(f)
		if c.charge(cost, r, node) {
			return out, sup
		}
		if err != nil {
			c.evalProblem(r.ID, r.File, fmt.Sprintf("message, pod %s: %v", p.key, err))
			continue
		}
		ref := c.objectRef(r.Object, p, f)
		fd := finding(r.Severity, r.ID, ref, msg)
		fd.Pods = []string{p.key}
		fd.Remediations = c.offers(r.ID, r.Remediations, f, p, ref)
		out = append(out, fd)
		for _, k := range r.Supersedes {
			if sup == nil {
				sup = map[string]bool{}
			}
			sup[k] = true
		}
	}
	return out, sup
}

// charge counts cost against the node's budget, and tells whether the
// budget is spent: the rest of the node's evaluations are skipped.
func (c *checker) charge(cost uint64, r *Rule, node string) bool {
	c.spent += cost
	if c.spent <= c.o.NodeBudget {
		return false
	}
	c.broke = true
	c.evalProblem(r.ID, r.File, fmt.Sprintf("the rules of node %s went over their cost budget (%d): the rest of them were skipped",
		node, c.o.NodeBudget))
	return true
}

func (c *checker) evalProblem(id, file, msg string) {
	if c.o.Log.GetSink() != nil {
		c.o.Log.Info("readiness rule evaluation failed", "rule", id, "file", file, "error", msg)
	}
	if _, ok := c.problems[id]; ok {
		return
	}
	c.problems[id] = &Problem{ID: id, File: file, Reason: k4allv1alpha1.ReasonRuleEvaluationError, Message: msg}
}

// objectRef is the object a rule's object, or a remediation's target, names.
func (c *checker) objectRef(fact string, p *simPod, f Facts) k4allv1alpha1.ObjectRef {
	switch fact {
	case factOwner:
		if p.owner != (objKey{}) {
			return p.owner.ref()
		}
	case factVM:
		if p.vm != nil {
			return p.vm.key.ref()
		}
	case factPDB:
		if ref, ok := firstPDB(f); ok {
			return k4allv1alpha1.ObjectRef{Group: "policy", Kind: "PodDisruptionBudget", Namespace: p.pod.Namespace, Name: ref}
		}
	}
	return podKey(p.pod).ref()
}

// firstPDB is the name of the budget a finding is most likely about: the
// first that never allows, or is exhausted, else the first.
func firstPDB(f Facts) (string, bool) {
	list, _ := f["pdbs"].([]any)
	for _, b := range list {
		m, _ := b.(map[string]any)
		if m["neverAllows"] == true || m["exhausted"] == true {
			name, _ := m["name"].(string)
			return name, true
		}
	}
	if len(list) > 0 {
		m, _ := list[0].(map[string]any)
		name, _ := m["name"].(string)
		return name, true
	}
	return "", false
}

// offers are the remediations a finding of kind offers: the rule's own, in
// order, then the catalog entries for kind; each only when its offerWhen
// holds.
func (c *checker) offers(kind string, own []string, f Facts, p *simPod, object k4allv1alpha1.ObjectRef) []k4allv1alpha1.RemediationOption {
	var out []k4allv1alpha1.RemediationOption
	seen := map[string]bool{}
	offer := func(r *Remediation) {
		if r == nil || seen[r.ID] {
			return
		}
		seen[r.ID] = true
		if !c.offerable(r, kind, f, object) {
			return
		}
		target := object
		if r.Target != factObject {
			target = c.objectRef(r.Target, p, f)
		}
		out = append(out, c.option(r, target))
	}
	for _, id := range own {
		offer(c.rs.Remediation(id))
	}
	for _, r := range c.rs.Remediations {
		if contains(r.For, kind) {
			offer(r)
		}
	}
	return out
}

// offerable tells whether r's offerWhen holds on f (true without one); an
// evaluation that fails offers nothing and names the entry.
func (c *checker) offerable(r *Remediation, kind string, f Facts, object k4allv1alpha1.ObjectRef) bool {
	if r.OfferWhenCond == nil {
		return true
	}
	ok, cost, err := r.OfferWhenCond.expr.evalBool(f)
	c.spent += cost
	if err != nil {
		c.evalProblem(r.ID, r.File, fmt.Sprintf("offerWhen, %s %s: %v", kind, object.Name, err))
		return false
	}
	return ok
}

// mode is a catalog entry's mode: the ClusterConfig's, unless auto on an
// entry that does not allow it; else its default.
func (c *checker) mode(r *Remediation) k4allv1alpha1.RemediationMode {
	if m, ok := c.modes[r.ID]; ok && (m != k4allv1alpha1.RemediationModeAuto || r.AutoAllowed) &&
		(m == k4allv1alpha1.RemediationModeAuto || m == k4allv1alpha1.RemediationModeAsk || m == k4allv1alpha1.RemediationModeOff) {
		return m
	}
	return r.DefaultMode
}

// ExpectedDenial tells whether message, a denied eviction of the pod whose
// facts are f, is a denial a rule expects: a webhook that denies on purpose
// (KubeVirt's evacuation). Such a denial is no blocker.
func (rs *RuleSet) ExpectedDenial(f Facts, message string) bool {
	for _, r := range rs.Rules {
		if r.ExpectedDenial == "" || !strings.Contains(message, r.ExpectedDenial) {
			continue
		}
		if ok, _, err := r.when.evalBool(f); err == nil && ok {
			return true
		}
	}
	return false
}

func strings2any(in []string) []any {
	out := make([]any, 0, len(in))
	for _, s := range in {
		out = append(out, s)
	}
	return out
}

func stringMap(in map[string]string) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func orEmpty(in []any) []any {
	if in == nil {
		return []any{}
	}
	return in
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
