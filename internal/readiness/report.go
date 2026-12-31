package readiness

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The report's limits.
const (
	// MaxFindings is the most findings the report keeps per node, and for
	// the cluster. Over it, Info findings are folded by kind, then Info
	// findings are left out, then Disrupts; Blocks always stay.
	MaxFindings = 50
	// MaxMessage is the most characters of a finding's message.
	MaxMessage = 256
)

func finding(sev k4allv1alpha1.FindingSeverity, kind string, ref k4allv1alpha1.ObjectRef, msg string) Finding {
	return Finding{Finding: k4allv1alpha1.Finding{Severity: sev, Kind: kind, Object: ref, Message: cutMessage(msg)}}
}

// cutMessage cuts msg to MaxMessage characters, the last one an ellipsis.
func cutMessage(msg string) string {
	if utf8.RuneCountInString(msg) <= MaxMessage {
		return msg
	}
	r := []rune(msg)
	return string(r[:MaxMessage-1]) + "…"
}

var severityRank = map[k4allv1alpha1.FindingSeverity]int{
	k4allv1alpha1.FindingBlocks: 0, k4allv1alpha1.FindingDisrupts: 1, k4allv1alpha1.FindingInfo: 2,
}

// sortFindings orders findings Blocks first, then by kind, VMs first, and
// object.
func sortFindings(fs []Finding) {
	sort.SliceStable(fs, func(i, j int) bool {
		a, b := fs[i], fs[j]
		if severityRank[a.Severity] != severityRank[b.Severity] {
			return severityRank[a.Severity] < severityRank[b.Severity]
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if av, bv := isVM(a.Object), isVM(b.Object); av != bv {
			return av
		}
		return refText(a.Object) < refText(b.Object)
	})
}

func isVM(r k4allv1alpha1.ObjectRef) bool {
	return r.Group == VirtualMachineGVK.Group && (r.Kind == VirtualMachineGVK.Kind || r.Kind == VirtualMachineInstanceGVK.Kind)
}

func refText(r k4allv1alpha1.ObjectRef) string {
	return r.Group + "/" + r.Kind + "/" + r.Namespace + "/" + r.Name
}

// supersede drops each finding about a pod whose rules superseded its kind.
// A finding about several pods is dropped when every one of them superseded
// it.
func supersede(fs []Finding, superseded map[string]map[string]bool) []Finding {
	if len(superseded) == 0 {
		return fs
	}
	out := fs[:0]
	for _, f := range fs {
		drop := len(f.Pods) > 0
		for _, p := range f.Pods {
			if !superseded[p][f.Kind] {
				drop = false
				break
			}
		}
		if !drop {
			out = append(out, f)
		}
	}
	return out
}

// dedupe merges the findings of the same kind about the same object (the
// replicas of one workload pinned here), keeping the first message.
func dedupe(fs []Finding) []Finding {
	type key struct {
		kind string
		ref  k4allv1alpha1.ObjectRef
	}
	at := map[key]int{}
	out := make([]Finding, 0, len(fs))
	for _, f := range fs {
		k := key{f.Kind, f.Object}
		if i, ok := at[k]; ok {
			for _, p := range f.Pods {
				if !contains(out[i].Pods, p) {
					out[i].Pods = append(out[i].Pods, p)
				}
			}
			continue
		}
		at[k] = len(out)
		out = append(out, f)
	}
	return out
}

// foldAlways folds the findings of the kinds that are always folded into
// one finding per kind.
func foldAlways(fs []Finding, node string) []Finding {
	return fold(fs, node, func(f Finding) bool { return foldedKinds[f.Kind] })
}

// fold folds the Info findings that which picks into one per kind, about
// node (or, for the cluster, the first finding's object), with the count.
func fold(fs []Finding, node string, which func(Finding) bool) []Finding {
	groups := map[string][]Finding{}
	var kinds []string
	out := make([]Finding, 0, len(fs))
	for _, f := range fs {
		if f.Severity != k4allv1alpha1.FindingInfo || !which(f) {
			out = append(out, f)
			continue
		}
		if _, ok := groups[f.Kind]; !ok {
			kinds = append(kinds, f.Kind)
		}
		groups[f.Kind] = append(groups[f.Kind], f)
	}
	for _, kind := range kinds {
		g := groups[kind]
		if len(g) == 1 && !foldedKinds[kind] {
			out = append(out, g[0])
			continue
		}
		folded := Finding{Finding: k4allv1alpha1.Finding{Severity: k4allv1alpha1.FindingInfo, Kind: kind},
			Node: g[0].Node}
		folded.Object = g[0].Object
		if node != "" {
			folded.Object = nodeRef(node)
		}
		names := make([]string, 0, len(g))
		count := int32(0)
		for _, f := range g {
			names = append(names, objectName(f.Object))
			count += max(f.Count, 1)
			folded.Pods = append(folded.Pods, f.Pods...)
		}
		folded.Count = count
		folded.Message = cutMessage(foldMessage(kind, g[0].Message, names, count))
		if kind == KindStopsAtReboot && slices.ContainsFunc(g, func(f Finding) bool { return f.Stays }) {
			folded.Message = cutMessage(plural(count, "pod stays on the node and stops", "pods stay on the node and stop") +
				" at its reboot (DaemonSets, static pods, and what no other node can take): " + nameSome(names))
		}
		out = append(out, folded)
	}
	return out
}

func objectName(r k4allv1alpha1.ObjectRef) string {
	if r.Namespace == "" {
		return r.Name
	}
	return r.Namespace + "/" + r.Name
}

func foldMessage(kind, first string, names []string, count int32) string {
	switch kind {
	case KindAllReplicasHere:
		return plural(count, "workload has", "workloads have") + " every replica here and no budget, down while it restarts elsewhere: " +
			nameSome(names)
	case KindEmptyDir:
		return plural(count, "pod loses its", "pods lose their") + " emptyDir volumes with the eviction: " + nameSome(names)
	case KindStopsAtReboot:
		return plural(count, "DaemonSet or static pod stays", "DaemonSet and static pods stay") +
			" on the node and stop at its reboot: " + nameSome(names)
	}
	return fmt.Sprintf("%s, as %s: %s", plural(count, "finding", "findings"), nameSome(names), first)
}

// capped keeps at most MaxFindings of fs: over it, Info is folded by kind,
// then Info is left out, then Disrupts, from the end. It returns what it
// kept, sorted, and how many findings it left out (folded ones by their
// count).
func capped(fs []Finding, node string) ([]Finding, int32) {
	out := append([]Finding(nil), fs...)
	sortFindings(out)
	if len(out) <= MaxFindings {
		return out, 0
	}
	out = fold(out, node, func(Finding) bool { return true })
	sortFindings(out)
	var left int32
	for _, sev := range []k4allv1alpha1.FindingSeverity{k4allv1alpha1.FindingInfo, k4allv1alpha1.FindingDisrupts} {
		for len(out) > MaxFindings {
			i := lastOf(out, sev)
			if i < 0 {
				break
			}
			left += max(out[i].Count, 1)
			out = append(out[:i], out[i+1:]...)
		}
	}
	return out, left
}

func lastOf(fs []Finding, sev k4allv1alpha1.FindingSeverity) int {
	for i := len(fs) - 1; i >= 0; i-- {
		if fs[i].Severity == sev {
			return i
		}
	}
	return -1
}

// summary counts findings: Info folded ones by their count.
func summary(fs []Finding) k4allv1alpha1.ReadinessSummary {
	var s k4allv1alpha1.ReadinessSummary
	for _, f := range fs {
		switch f.Severity {
		case k4allv1alpha1.FindingBlocks:
			s.Blocks++
		case k4allv1alpha1.FindingDisrupts:
			s.Disrupts++
		case k4allv1alpha1.FindingInfo:
			s.Info += max(f.Count, 1)
		}
	}
	return s
}

func apiFindings(fs []Finding) []k4allv1alpha1.Finding {
	if len(fs) == 0 {
		return nil
	}
	out := make([]k4allv1alpha1.Finding, 0, len(fs))
	for _, f := range fs {
		out = append(out, f.Finding)
	}
	return out
}

// report is the readiness report of a result.
func report(res *Result, o Options) k4allv1alpha1.ReadinessReport {
	r := k4allv1alpha1.ReadinessReport{CheckedAt: checkedAt(o), Release: o.Release, Hops: o.Hops, DryRun: o.DryRun}
	cluster, _ := capped(res.Cluster, "")
	r.Cluster = apiFindings(cluster)
	total := summary(res.Cluster)
	shut, down := map[string]bool{}, map[string]bool{}
	for _, n := range res.Nodes {
		kept, truncated := capped(n.Findings, n.Name)
		s := summary(n.Findings)
		s.VMShutdowns = int32(len(uniq(n.VMShutdowns)))
		s.VMsDownUntilNodeBack = int32(len(uniq(n.VMsDownUntilNodeBack)))
		r.Nodes = append(r.Nodes, k4allv1alpha1.NodeReadiness{Name: n.Name, Summary: s,
			Findings: apiFindings(kept), Truncated: truncated})
		total.Blocks += s.Blocks
		total.Disrupts += s.Disrupts
		total.Info += s.Info
		for _, vm := range n.VMShutdowns {
			shut[vm] = true
		}
		for _, vm := range n.VMsDownUntilNodeBack {
			down[vm] = true
		}
	}
	total.VMShutdowns, total.VMsDownUntilNodeBack = int32(len(shut)), int32(len(down))
	r.Summary = total
	r.Message = headline(res, total, o.Hops)
	return r
}

func uniq(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// headline is the report in one sentence, e.g. "1 thing will stop the
// upgrade; 10 VMs will shut down, 7 of them until their node is back".
func headline(res *Result, s k4allv1alpha1.ReadinessSummary, hops int32) string {
	var parts []string
	switch s.Blocks {
	case 0:
		parts = append(parts, "nothing will stop the upgrade")
	case 1:
		parts = append(parts, "1 thing will stop the upgrade")
	default:
		parts = append(parts, fmt.Sprintf("%d things will stop the upgrade", s.Blocks))
	}
	perHop := ""
	if hops > 1 {
		perHop = " per hop"
	}
	if s.VMShutdowns > 0 {
		vms := plural(s.VMShutdowns, "VM", "VMs") + " will shut down" + perHop
		if s.VMsDownUntilNodeBack > 0 {
			vms += fmt.Sprintf(", %d of them until their node is back", s.VMsDownUntilNodeBack)
		}
		parts = append(parts, vms)
	}
	other := s.Disrupts
	for _, n := range res.Nodes {
		for _, f := range n.Findings {
			if f.Kind == KindVMShutdown && f.Severity == k4allv1alpha1.FindingDisrupts {
				other--
			}
		}
	}
	if other > 0 {
		parts = append(parts, plural(other, "other finding disrupts", "other findings disrupt")+" workloads"+perHop)
	}
	return strings.Join(parts, "; ")
}

func plural(n int32, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

func pdbShortMessage(healthy, desired int32) string {
	return fmt.Sprintf("%d of %d healthy pods it needs: the next node waits for it (drain.settleMinutes)", healthy, desired)
}
