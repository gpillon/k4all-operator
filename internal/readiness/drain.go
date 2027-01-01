package readiness

import (
	"slices"
	"sort"
	"strings"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/drain"
)

// What a check means for a drain: what holds a node before its cordon, the
// refused evictions of a drain as findings, and the Node annotation
// drain-readiness. The ClusterUpgrade and the node-settings rollout use them
// alike.

// KindCNPGSingleInstance is the rule of rules/cnpg.yaml whose finding is a
// budget that never allows a disruption, in the drain's words.
const KindCNPGSingleInstance = "CNPGSingleInstance"

// kubeVirtMoves are the denials of KubeVirt's eviction webhook that say no
// more than that the VM is on its way: the drain waits for the pod, as for
// one that is terminating. They are the same in KubeVirt 1.9 and 1.10
// (pod-eviction-admitter.go).
var kubeVirtMoves = []string{
	// Its VM migrates already.
	"Evacuation in progress",
	// The VM runs in another pod: it has just left this one, or migrates
	// into it (k4all-operator#185).
	"Eviction request for target Pod",
	// The pod of a disk that was added while the VM ran. It goes with the
	// VM's own pod, whose eviction says so when the VM cannot move.
	"cannot evict hotplug pod",
}

// kubeVirtMovesIt tells whether message is one of kubeVirtMoves.
func kubeVirtMovesIt(message string) bool {
	return slices.ContainsFunc(kubeVirtMoves, func(denial string) bool { return strings.Contains(message, denial) })
}

// Hold is what holds a node before its cordon.
type Hold struct {
	// The findings that hold it, Blocks first, at most MaxFindings: the
	// node's status blockers.
	Blockers []k4allv1alpha1.Finding
	// Why the node is not cordoned (drain.HeldMessage): the budgets and the
	// pods that declare no controller in BlockedMessage's words, which the
	// k4all addon 0.2.1 parses, after the messages of the other findings.
	Message string
	// Only Disrupts findings hold it (drain.confirmDisruptions): it waits
	// for an answer, nothing blocks it.
	Waiting bool
	// Only the cluster's findings hold it (Ceph not healthy, a node not
	// Ready), none of its own.
	ClusterOnly bool
}

// Holds tells whether anything holds the node.
func (h Hold) Holds() bool { return len(h.Blockers) > 0 }

// Hold is what holds node before its cordon (Holding): nothing for a node
// the check did not look at, or a single node, which is not drained.
func (r *Result) Hold(node string, confirmDisruptions bool) Hold {
	if r == nil {
		return Hold{}
	}
	if n := r.Node(node); n == nil || n.Single {
		return Hold{}
	}
	return r.HoldOf(r.Holding(node, confirmDisruptions))
}

// HoldOf is the Hold of the findings held, some of Holding's: those that
// still hold the node once the answers are counted (OP-06).
func (r *Result) HoldOf(held []Finding) Hold {
	if len(held) == 0 {
		return Hold{}
	}
	held = append([]Finding(nil), held...)
	sort.SliceStable(held, func(i, j int) bool {
		return severityRank[held[i].Severity] < severityRank[held[j].Severity]
	})
	h := Hold{Waiting: true, ClusterOnly: true}
	var blockers []drain.Blocker
	var bare, others []string
	for _, f := range held {
		if f.Severity == k4allv1alpha1.FindingBlocks {
			h.Waiting = false
		}
		if f.Node != "" {
			h.ClusterOnly = false
		}
		if len(h.Blockers) < MaxFindings {
			h.Blockers = append(h.Blockers, f.Finding)
		}
		switch {
		case f.Stays: // the drain ends, so BlockedMessage's words are not true
			others = append(others, k4allv1alpha1.DrainReadinessLine(f.Finding))
		case f.Kind == KindPDBNeverAllows && len(f.Pods) > 0:
			for _, p := range f.Pods {
				blockers = append(blockers, drain.Blocker{PDB: objectName(f.Object), Pod: p})
			}
		case f.Kind == KindCNPGSingleInstance && len(f.Pods) > 0:
			for _, p := range f.Pods {
				blockers = append(blockers, drain.Blocker{PDB: r.neverAllowing(p, f.Object), Pod: p})
			}
		case f.Kind == KindBarePod && len(f.Pods) > 0:
			bare = append(bare, f.Pods...)
		default:
			others = append(others, k4allv1alpha1.DrainReadinessLine(f.Finding))
		}
	}
	h.Message = drain.HeldMessage(uniqBlockers(blockers), uniq(bare), others)
	return h
}

// neverAllowing names the budget (namespace/name) that never allows the
// disruption of pod: the first of its facts that never allows, or else the
// one CloudNativePG gives the primary of cluster (<cluster>-primary).
func (r *Result) neverAllowing(pod string, cluster k4allv1alpha1.ObjectRef) string {
	namespace, _, _ := strings.Cut(pod, "/")
	if r == nil {
		return cluster.Namespace + "/" + cluster.Name + "-primary"
	}
	if f, ok := r.Facts(pod); ok {
		list, _ := f["pdbs"].([]any)
		for _, b := range list {
			m, _ := b.(map[string]any)
			if name, _ := m["name"].(string); name != "" && m["neverAllows"] == true {
				return namespace + "/" + name
			}
		}
	}
	return cluster.Namespace + "/" + cluster.Name + "-primary"
}

func uniqBlockers(in []drain.Blocker) []drain.Blocker {
	seen := map[drain.Blocker]bool{}
	var out []drain.Blocker
	for _, b := range in {
		if !seen[b] {
			seen[b] = true
			out = append(out, b)
		}
	}
	return out
}

// EvictionRefused are the evictions the API server refused during the drain
// of node, as findings of kind EvictionRefused (Blocks): the budget the API
// server names, else the pod, with the refusal's message and the
// remediations the node's findings about that pod offer. r is a check of
// node (nil: none ran). A refusal a rule expects (KubeVirt's evacuation of a
// VM that migrates), and one of KubeVirt's for a VM that is on its way
// (kubeVirtMoves), are no blockers: the drain waits for them.
func (r *Result) EvictionRefused(node string, refused []drain.Refusal, rs *RuleSet) []k4allv1alpha1.Finding {
	var found []Finding
	if r != nil {
		if n := r.Node(node); n != nil {
			found = n.Findings
		}
	}
	var out []k4allv1alpha1.Finding
	seen := map[string]bool{}
	for _, ref := range refused {
		if seen[ref.Pod] || kubeVirtMovesIt(ref.Message) {
			continue
		}
		seen[ref.Pod] = true
		if r != nil && rs != nil {
			if facts, ok := r.Facts(ref.Pod); ok && rs.ExpectedDenial(facts, ref.Message) {
				continue
			}
		}
		namespace, name, _ := strings.Cut(ref.Pod, "/")
		object := k4allv1alpha1.ObjectRef{Kind: "Pod", Namespace: namespace, Name: name}
		if ns, pdb, ok := strings.Cut(ref.PDB, "/"); ok {
			object = k4allv1alpha1.ObjectRef{Group: "policy", Kind: "PodDisruptionBudget", Namespace: ns, Name: pdb}
		}
		f := k4allv1alpha1.Finding{Severity: k4allv1alpha1.FindingBlocks, Kind: KindEvictionRefused, Object: object}
		msg := "the eviction of pod " + ref.Pod + " is refused: " + ref.Why
		var kinds []string
		offered := map[string]bool{}
		for _, nf := range found {
			if nf.Severity == k4allv1alpha1.FindingInfo || !contains(nf.Pods, ref.Pod) {
				continue
			}
			if !contains(kinds, nf.Kind) {
				kinds = append(kinds, nf.Kind)
			}
			for _, o := range nf.Remediations {
				key := o.Remediation + " " + refText(o.Target)
				if !offered[key] {
					offered[key] = true
					f.Remediations = append(f.Remediations, o)
				}
			}
		}
		if len(kinds) > 0 {
			msg += " (" + strings.Join(kinds, ", ") + ")"
		}
		f.Message = cutMessage(msg)
		out = append(out, f)
	}
	sort.SliceStable(out, func(i, j int) bool { return refText(out[i].Object) < refText(out[j].Object) })
	return out
}

// ClusterReadiness is the verdict of a check for a cluster patch alone
// (Options.ClusterOnly), as the annotation drain-readiness says it on the
// sync node: the cluster's Blocks and Disrupts findings and the first
// messages, Blocks first, for the cluster patch's version. Nothing of a
// node's drain is in it. False for any other check.
func (r *Result) ClusterReadiness() (k4allv1alpha1.DrainReadiness, bool) {
	if r == nil || !r.ClusterOnly {
		return k4allv1alpha1.DrainReadiness{}, false
	}
	d := k4allv1alpha1.DrainReadiness{V: k4allv1alpha1.DrainReadinessFormat, At: r.Report.CheckedAt,
		Release: r.Report.Release, First: []string{}}
	var blocks, disrupts []string
	for _, f := range r.Cluster {
		switch f.Severity {
		case k4allv1alpha1.FindingBlocks:
			d.Blocks++
			blocks = append(blocks, k4allv1alpha1.DrainReadinessLine(f.Finding))
		case k4allv1alpha1.FindingDisrupts:
			d.Disrupts++
			disrupts = append(disrupts, k4allv1alpha1.DrainReadinessLine(f.Finding))
		}
	}
	for _, line := range append(blocks, disrupts...) {
		if len(d.First) == k4allv1alpha1.DrainReadinessMaxMessages {
			break
		}
		d.First = append(d.First, line)
	}
	return d, true
}

// DrainReadiness is node's part of the check as the Node annotation
// drain-readiness says it: the Blocks findings of the node and the
// cluster's, the node's Disrupts, and the first messages, Blocks first.
// False when the check did not look at node.
func (r *Result) DrainReadiness(node string) (k4allv1alpha1.DrainReadiness, bool) {
	if r == nil {
		return k4allv1alpha1.DrainReadiness{}, false
	}
	n := r.Node(node)
	if n == nil {
		return k4allv1alpha1.DrainReadiness{}, false
	}
	d := k4allv1alpha1.DrainReadiness{V: k4allv1alpha1.DrainReadinessFormat, At: r.Report.CheckedAt,
		Release: r.Report.Release, First: []string{}}
	var blocks, disrupts []string
	for _, f := range r.Cluster {
		if f.Severity == k4allv1alpha1.FindingBlocks {
			d.Blocks++
			blocks = append(blocks, k4allv1alpha1.DrainReadinessLine(f.Finding))
		}
	}
	for _, f := range n.Findings {
		switch f.Severity {
		case k4allv1alpha1.FindingBlocks:
			d.Blocks++
			blocks = append(blocks, k4allv1alpha1.DrainReadinessLine(f.Finding))
		case k4allv1alpha1.FindingDisrupts:
			d.Disrupts++
			disrupts = append(disrupts, k4allv1alpha1.DrainReadinessLine(f.Finding))
		}
	}
	for _, line := range append(blocks, disrupts...) {
		if len(d.First) == k4allv1alpha1.DrainReadinessMaxMessages {
			break
		}
		d.First = append(d.First, line)
	}
	return d, true
}
