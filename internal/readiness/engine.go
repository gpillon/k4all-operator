package readiness

import (
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// Options are a check's inputs besides the snapshot.
type Options struct {
	// The release checked, and the hops of the path to it: every hop drains
	// and reboots every node.
	Release string
	Hops    int32
	// The Kubernetes version of Release, "" when not known.
	Kubernetes string
	// The nodes to check, in upgrade order. Empty: every node not in Done,
	// bootstrap, control planes, workers, then the others, the node that
	// runs the operator last among its role's, then by name (as the
	// ClusterUpgrade goes).
	Order []string
	// The nodes done with the current hop (node.done in the facts).
	Done []string
	// The operator's own pod, namespace/name.
	Self string
	// When the check ran.
	Now time.Time
	// The snapshot's DryRuns were sent for this check.
	DryRun bool
	// NoReboot: the drain is followed by a restart of kubelet, not a reboot
	// (a node-settings step that drains and restarts): the pods that stay
	// on the node keep running (no StopsAtReboot).
	NoReboot bool
	// Stay: the drain of the only control plane leaves what no other node can
	// take there (Stay). Without it every node's drain moves all its pods.
	Stay bool
	// The longest a pod may take to stop at a single node's reboot
	// (k4all-upgrade's podStopMaxSeconds); 0 is DefaultPodStopMaxSeconds.
	PodStopMaxSeconds int64
	// ClusterOnly: the check is for a cluster patch alone, a manifest sync
	// that cordons, drains and reboots no node (k4all#300). No node is
	// checked: the result has the cluster findings only, in the words of a
	// sync, and the report says hops: 0.
	ClusterOnly bool
	// The cost the rules may spend on one node; 0 is DefaultNodeBudget.
	NodeBudget uint64
	// Where evaluation errors are logged.
	Log logr.Logger
}

// DefaultPodStopMaxSeconds is k4all-upgrade's default podStopMaxSeconds:
// at a single node's reboot each pod gets its own grace period, at least
// 30 s and at most this.
const DefaultPodStopMaxSeconds = 300

// Finding is a finding with what the drain and the remediations need beyond
// the report.
type Finding struct {
	k4allv1alpha1.Finding
	// The node whose drain or reboot it is about; empty for the cluster.
	Node string
	// The pods it is about (namespace/name).
	Pods []string
	// Stays: about a pod that the drain leaves on the node (Options.Stay), which
	// stops at the reboot. No budget is asked for it.
	Stays bool
	// When the object with the finding's UID was made: its Accept is for that
	// one and not for the next one of its name.
	Created time.Time
}

// NodeResult is one node's part of a check.
type NodeResult struct {
	Name string
	// The cluster has this node only: it is not drained.
	Single bool
	// Every finding, Blocks first (the report keeps at most
	// MaxFindings).
	Findings []Finding
	// The VMs the node's drain or reboot shuts down, and those of them that
	// start again only when the node is back (namespace/name).
	VMShutdowns, VMsDownUntilNodeBack []string
}

// Result is a check's outcome.
type Result struct {
	// The ClusterUpgrade's status.readiness: capped, counted, with its
	// headline.
	Report k4allv1alpha1.ReadinessReport
	// Every finding about the cluster.
	Cluster []Finding
	// Every node checked, in upgrade order.
	Nodes []NodeResult
	// The rules that did not compile, and those whose evaluation failed
	// (one entry per rule): the condition RulesInvalid.
	Problems []Problem
	// The check was for a cluster patch alone (Options.ClusterOnly): no node
	// was checked, and its verdict is ClusterReadiness.
	ClusterOnly bool

	facts map[string]Facts
	// What TargetFacts builds the facts of an object from: the snapshot as
	// read (st.snap), the nodes done, whether the cluster has one node.
	st       *state
	done     map[string]bool
	single   bool
	osdHosts int
}

// Node is the result of node name; nil when it was not checked.
func (r *Result) Node(name string) *NodeResult {
	for i := range r.Nodes {
		if r.Nodes[i].Name == name {
			return &r.Nodes[i]
		}
	}
	return nil
}

// Holding are the findings that hold node name before its cordon: the
// cluster's and the node's Blocks, and with confirmDisruptions its Disrupts
// too.
func (r *Result) Holding(name string, confirmDisruptions bool) []Finding {
	var out []Finding
	for _, f := range r.Cluster {
		if f.Severity == k4allv1alpha1.FindingBlocks {
			out = append(out, f)
		}
	}
	if n := r.Node(name); n != nil {
		for _, f := range n.Findings {
			if f.Severity == k4allv1alpha1.FindingBlocks || (confirmDisruptions && f.Severity == k4allv1alpha1.FindingDisrupts) {
				out = append(out, f)
			}
		}
	}
	return out
}

// Facts are the facts of a pod (namespace/name) at the check of the node it
// runs on now, before any simulated drain moves it: what a remediation's
// condition reads. The first node's are exact; later nodes' are an estimate.
func (r *Result) Facts(pod string) (Facts, bool) {
	f, ok := r.facts[pod]
	return f, ok
}

// RulesInvalid is the condition RulesInvalid: true with its reason
// (CompileError before EvaluationError) and a message naming the rules.
func (r *Result) RulesInvalid() (reason, message string, invalid bool) {
	if len(r.Problems) == 0 {
		return "", "", false
	}
	reason = k4allv1alpha1.ReasonRuleEvaluationError
	var compile, eval []string
	for _, p := range r.Problems {
		if p.Reason == k4allv1alpha1.ReasonRuleCompileError {
			reason = k4allv1alpha1.ReasonRuleCompileError
			compile = append(compile, p.String())
		} else {
			eval = append(eval, p.String())
		}
	}
	var parts []string
	if len(compile) > 0 {
		parts = append(parts, "skipped, they do not compile: "+strings.Join(compile, "; "))
	}
	if len(eval) > 0 {
		parts = append(parts, "failed, no finding for those objects: "+strings.Join(eval, "; "))
	}
	return reason, strings.Join(parts, "; "), true
}

// Evaluate checks every node of o.Order (or all of them) on the snapshot,
// in order, and simulates each drain and reboot before the next. It reads
// the snapshot only. A nil rs runs the built-in findings only.
func Evaluate(s *Snapshot, rs *RuleSet, o Options) *Result {
	if rs == nil {
		rs = &RuleSet{}
	}
	if o.PodStopMaxSeconds <= 0 {
		o.PodStopMaxSeconds = DefaultPodStopMaxSeconds
	}
	if o.NodeBudget == 0 {
		o.NodeBudget = DefaultNodeBudget
	}
	if o.ClusterOnly {
		o.Hops = 0
	} else if o.Hops < 1 {
		o.Hops = 1
	}
	st := newState(s, o.Self)
	c := &checker{st: st, rs: rs, o: o, done: map[string]bool{}, problems: map[string]*Problem{},
		facts: map[string]Facts{}, modes: modes(s)}
	for _, n := range o.Done {
		c.done[n] = true
	}
	c.single = len(st.nodeNames) == 1
	c.osdHosts = osdHosts(st)

	res := &Result{facts: c.facts, st: st, done: c.done, single: c.single, osdHosts: c.osdHosts, ClusterOnly: o.ClusterOnly}
	res.Cluster = c.clusterFindings()
	if !o.ClusterOnly {
		for _, name := range c.order() {
			res.Nodes = append(res.Nodes, c.node(name))
		}
	}
	res.Problems = append(res.Problems, rs.Problems...)
	for _, id := range sortedKeys(c.problems) {
		res.Problems = append(res.Problems, *c.problems[id])
	}
	res.Report = report(res, o)
	return res
}

// roleOrder is the order of the roles in an upgrade (the node-type
// annotation); other nodes go after.
var roleOrder = map[string]int{"bootstrap": 0, "control": 1, "worker": 2}

// order is o.Order, or every node not done in upgrade order.
func (c *checker) order() []string {
	if len(c.o.Order) > 0 {
		out := make([]string, 0, len(c.o.Order))
		for _, n := range c.o.Order {
			if c.st.nodes[n] != nil {
				out = append(out, n)
			}
		}
		return out
	}
	selfNode := ""
	if p := c.st.byKey[c.o.Self]; p != nil {
		selfNode = p.node
	}
	rank := func(n string) int {
		if r, ok := roleOrder[c.st.nodes[n].Annotations[k4allv1alpha1.NodeTypeAnnotation]]; ok {
			return r
		}
		return len(roleOrder)
	}
	var out []string
	for _, n := range c.st.nodeNames {
		if !c.done[n] {
			out = append(out, n)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if rank(out[i]) != rank(out[j]) {
			return rank(out[i]) < rank(out[j])
		}
		if (out[i] == selfNode) != (out[j] == selfNode) {
			return out[j] == selfNode
		}
		return out[i] < out[j]
	})
	return out
}

// modes are the remediation modes of the ClusterConfig.
func modes(s *Snapshot) map[string]k4allv1alpha1.RemediationMode {
	if s.ClusterConfig == nil || s.ClusterConfig.Spec.Upgrades == nil {
		return nil
	}
	return s.ClusterConfig.Spec.Upgrades.Remediations
}

// osdHosts counts the nodes with a running Ceph OSD.
func osdHosts(st *state) int {
	hosts := map[string]bool{}
	for _, p := range st.pods {
		if p.pod.Labels["app"] == "rook-ceph-osd" && p.running() && p.node != "" {
			hosts[p.node] = true
		}
	}
	return len(hosts)
}

// acknowledgeSyncSummary is what the acknowledge option says before the sync
// of a cluster patch, where nothing is drained.
const acknowledgeSyncSummary = "changes nothing; the disruption happens as reported"

// clusterFindings are the findings about the whole cluster: nodes not
// Ready, the kubelets of external nodes, budgets short of healthy pods, Ceph's health and pools. For a
// cluster patch alone (Options.ClusterOnly) a budget short of healthy pods
// is no finding, since no node waits for it, and Ceph's findings say what a
// sync does: it reboots no node, and it can restart Ceph's daemons. The
// findings that disrupt then offer the catalog's acknowledge, as a node's
// do, so that the cluster step can wait for an answer to them.
func (c *checker) clusterFindings() []Finding {
	var out []Finding
	for _, name := range c.st.nodeNames {
		if !nodeReady(c.st.nodes[name]) {
			out = append(out, finding(k4allv1alpha1.FindingBlocks, KindNodeNotReady, nodeRef(name),
				"node "+name+" is not Ready: the upgrade waits for it"))
		}
	}
	out = append(out, externalKubelets(c.st.snap.Nodes, c.o.Kubernetes)...)
	for _, b := range c.st.budgets {
		p := b.pdb
		if !c.o.ClusterOnly && b.observed() && p.Status.CurrentHealthy < p.Status.DesiredHealthy {
			out = append(out, finding(k4allv1alpha1.FindingInfo, KindPDBShort, b.key().ref(),
				pdbShortMessage(p.Status.CurrentHealthy, p.Status.DesiredHealthy)))
		}
	}
	out = append(out, cephGate(c.st.snap, c.rs.CephHealthAllowlist, c.cephOffers, c.o.ClusterOnly, c.single)...)
	pools := cephPools(c.st.snap, c.osdHosts, c.o.ClusterOnly)
	if c.o.ClusterOnly {
		// The answer the cluster step waits for with drain.confirmDisruptions.
		// The catalog's summary speaks of what a drain deletes.
		c.acknowledge(pools)
		for i := range pools {
			for j := range pools[i].Remediations {
				pools[i].Remediations[j].Summary = acknowledgeSyncSummary
			}
		}
	}
	out = append(append(out, pools...), rookStalls(c.st.snap)...)
	sortFindings(out)
	return out
}

func nodeRef(name string) k4allv1alpha1.ObjectRef {
	return k4allv1alpha1.ObjectRef{Kind: "Node", Name: name}
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// checkedAt is the check's time, or now.
func checkedAt(o Options) metav1.Time {
	if o.Now.IsZero() {
		return metav1.Now()
	}
	return metav1.NewTime(o.Now)
}

// grace is the seconds a pod asks to stop: its terminationGracePeriodSeconds
// (for a launcher, the VMI's and KubeVirt's margin), 30 when unset.
func grace(p *corev1.Pod) int64 {
	if p.Spec.TerminationGracePeriodSeconds != nil {
		return *p.Spec.TerminationGracePeriodSeconds
	}
	return corev1.DefaultTerminationGracePeriodSeconds
}
