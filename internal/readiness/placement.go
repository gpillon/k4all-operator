package readiness

import (
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
	"k8s.io/klog/v2"

	"github.com/gpillon/k4all-operator/internal/drain"
)

// Placement re-implements the scheduler's filters, without scoring: node
// readiness and cordons, required node affinity and the node selector,
// taints, volume topology, requests (every resource, extended ones too, and
// the pod count), host ports, required pod affinity and anti-affinity, and
// topology spread constraints that do not schedule when unsatisfied. Among
// the nodes that pass, a pod goes to the one with the most free memory.

// misfit is the set of filters a node fails for a pod.
type misfit uint16

const (
	misfitNotReady misfit = 1 << iota
	misfitCordoned
	misfitNodeAffinity
	misfitTaint
	misfitVolume
	misfitResources
	misfitHostPort
	misfitPodAffinity
	misfitPodAntiAffinity
	misfitTopologySpread
)

// unschedulableTaint is the taint a cordon adds.
const unschedulableTaint = "node.kubernetes.io/unschedulable"

// fits tells which filters node fails for p, with the pods where the
// simulation has them now. p leaves its node: it does not count there.
func (st *state) fits(p *simPod, node *corev1.Node) misfit {
	var m misfit
	if !nodeReady(node) {
		m |= misfitNotReady
	}
	if st.cordoned(node) && !tolerates(p.pod.Spec.Tolerations, corev1.Taint{Key: unschedulableTaint, Effect: corev1.TaintEffectNoSchedule}) {
		m |= misfitCordoned
	}
	if !p.affinity.matches(node) {
		m |= misfitNodeAffinity
	}
	for _, t := range node.Spec.Taints {
		if t.Key == unschedulableTaint || (t.Effect != corev1.TaintEffectNoSchedule && t.Effect != corev1.TaintEffectNoExecute) {
			continue
		}
		if !tolerates(p.pod.Spec.Tolerations, t) {
			m |= misfitTaint
			break
		}
	}
	for _, v := range p.volumes {
		if v.affinity != nil && !v.affinity.Match(node) {
			m |= misfitVolume
			break
		}
	}
	if !st.room(p, node.Name) {
		m |= misfitResources
	}
	if st.hostPortTaken(p, node.Name) {
		m |= misfitHostPort
	}
	m |= st.podAffinity(p, node)
	if !st.spreads(p, node) {
		m |= misfitTopologySpread
	}
	return m
}

// cordoned tells whether node is cordoned for good: by its admin, not by a
// drain of the operator or of k4all-upgrade, which uncordons it after its
// reboot.
func (st *state) cordoned(node *corev1.Node) bool {
	_, draining := node.Labels[drain.Label]
	return node.Spec.Unschedulable && !draining
}

func tolerates(tolerations []corev1.Toleration, t corev1.Taint) bool {
	for i := range tolerations {
		if tolerations[i].ToleratesTaint(klog.Background(), &t, false) {
			return true
		}
	}
	return false
}

func nodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// nodeAffinity is a pod's node selector and required node affinity.
type nodeAffinity struct {
	required nodeaffinity.RequiredNodeAffinity
}

func (a nodeAffinity) matches(n *corev1.Node) bool {
	ok, err := a.required.Match(n)
	return ok && err == nil
}

// room tells whether node has the room p requests, every resource and one
// more pod.
func (st *state) room(p *simPod, node string) bool {
	return roomIn(st.nodes[node].Status.Allocatable, st.used[node], st.podCount[node], p.requests)
}

// roomIn tells whether a node with alloc, whose count pods request used,
// has the room for one more pod that requests requests.
func roomIn(alloc, used corev1.ResourceList, count int64, requests corev1.ResourceList) bool {
	if pods, ok := alloc[corev1.ResourcePods]; ok {
		if count+1 > pods.Value() {
			return false
		}
	}
	for name, want := range requests {
		if want.IsZero() || name == corev1.ResourcePods {
			continue
		}
		have, ok := alloc[name]
		if !ok {
			return false
		}
		left := have.DeepCopy()
		if u, ok := used[name]; ok {
			left.Sub(u)
		}
		if left.Cmp(want) < 0 {
			return false
		}
	}
	return true
}

// freeMemory is the memory node has not given to requests.
func (st *state) freeMemory(node string) int64 {
	alloc := st.nodes[node].Status.Allocatable.Memory().Value()
	used := st.used[node][corev1.ResourceMemory]
	return alloc - used.Value()
}

func (st *state) hostPortTaken(p *simPod, node string) bool {
	if len(p.hostPorts) == 0 {
		return false
	}
	for _, q := range st.onNode(node) {
		if q.key == p.key || !q.scheduled() {
			continue
		}
		for _, hp := range q.hostPorts {
			for _, want := range p.hostPorts {
				if hp == want {
					return true
				}
			}
		}
	}
	return false
}

// hostPort is a container's host port and protocol.
type hostPort struct {
	port     int32
	protocol corev1.Protocol
}

func hostPorts(pod *corev1.Pod) []hostPort {
	var out []hostPort
	for _, c := range pod.Spec.Containers {
		for _, port := range c.Ports {
			if port.HostPort > 0 {
				proto := port.Protocol
				if proto == "" {
					proto = corev1.ProtocolTCP
				}
				out = append(out, hostPort{port.HostPort, proto})
			}
		}
	}
	return out
}

// podAffinity checks p's required pod affinity and anti-affinity on node,
// and the required anti-affinity of the pods already there against p.
func (st *state) podAffinity(p *simPod, node *corev1.Node) misfit {
	var m misfit
	aff := p.pod.Spec.Affinity
	if aff != nil && aff.PodAffinity != nil {
		for _, term := range aff.PodAffinity.RequiredDuringSchedulingIgnoredDuringExecution {
			if !st.affinityTermMet(p, term, node) {
				m |= misfitPodAffinity
				break
			}
		}
	}
	if aff != nil && aff.PodAntiAffinity != nil {
		for _, term := range aff.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution {
			if st.termMatchesInDomain(p, p.pod.Namespace, term, node) {
				m |= misfitPodAntiAffinity
				break
			}
		}
	}
	if m&misfitPodAntiAffinity == 0 && st.antiAffinityAgainst(p, node) {
		m |= misfitPodAntiAffinity
	}
	return m
}

// affinityTermMet: a pod the term selects runs in node's topology domain;
// or none runs anywhere and p selects itself (the first of a group). Here
// and below, a finished pod does not count, as for the scheduler.
func (st *state) affinityTermMet(p *simPod, term corev1.PodAffinityTerm, node *corev1.Node) bool {
	if st.termMatchesInDomain(p, p.pod.Namespace, term, node) {
		return true
	}
	sel, err := metav1.LabelSelectorAsSelector(term.LabelSelector)
	if err != nil {
		return false
	}
	for _, q := range st.pods {
		if q.key != p.key && q.scheduled() && termNamespaces(term, p.pod.Namespace, q.pod.Namespace) && sel.Matches(labels.Set(q.pod.Labels)) {
			return false
		}
	}
	return sel.Matches(labels.Set(p.pod.Labels))
}

// termMatchesInDomain tells whether a pod other than p that term (of a pod
// in namespace ns) selects runs on a node in node's domain of the term's
// topology key. A node without that key is in no domain.
func (st *state) termMatchesInDomain(p *simPod, ns string, term corev1.PodAffinityTerm, node *corev1.Node) bool {
	value, ok := node.Labels[term.TopologyKey]
	if !ok {
		return false
	}
	sel, err := metav1.LabelSelectorAsSelector(term.LabelSelector)
	if err != nil {
		return false
	}
	for _, q := range st.pods {
		if q.key == p.key || !q.scheduled() || !termNamespaces(term, ns, q.pod.Namespace) || !sel.Matches(labels.Set(q.pod.Labels)) {
			continue
		}
		if n := st.nodes[q.node]; n != nil && n.Labels[term.TopologyKey] == value {
			return true
		}
	}
	return false
}

// antiAffinityAgainst tells whether a pod in node's domains has a required
// anti-affinity term that selects p.
func (st *state) antiAffinityAgainst(p *simPod, node *corev1.Node) bool {
	for _, q := range st.antiAffine {
		if q.key == p.key || !q.scheduled() {
			continue
		}
		qNode := st.nodes[q.node]
		if qNode == nil {
			continue
		}
		for _, term := range q.pod.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution {
			value, ok := node.Labels[term.TopologyKey]
			if !ok || qNode.Labels[term.TopologyKey] != value || !termNamespaces(term, q.pod.Namespace, p.pod.Namespace) {
				continue
			}
			if sel, err := metav1.LabelSelectorAsSelector(term.LabelSelector); err == nil && sel.Matches(labels.Set(p.pod.Labels)) {
				return true
			}
		}
	}
	return false
}

// termNamespaces tells whether a term of a pod in ns applies to a pod in
// other. A namespace selector cannot be read without the namespaces' labels:
// an empty one selects every namespace, any other is read as ns.
func termNamespaces(term corev1.PodAffinityTerm, ns, other string) bool {
	if term.NamespaceSelector != nil && len(term.NamespaceSelector.MatchLabels) == 0 && len(term.NamespaceSelector.MatchExpressions) == 0 {
		return true
	}
	if len(term.Namespaces) == 0 {
		return other == ns
	}
	for _, n := range term.Namespaces {
		if n == other {
			return true
		}
	}
	return false
}

// spreads checks p's topology spread constraints with DoNotSchedule: the
// domains are those of the nodes p's node affinity admits.
func (st *state) spreads(p *simPod, node *corev1.Node) bool {
	for _, c := range p.pod.Spec.TopologySpreadConstraints {
		if c.WhenUnsatisfiable != corev1.DoNotSchedule {
			continue
		}
		value, ok := node.Labels[c.TopologyKey]
		if !ok {
			return false
		}
		sel, err := metav1.LabelSelectorAsSelector(c.LabelSelector)
		if err != nil {
			continue
		}
		if len(c.MatchLabelKeys) > 0 {
			req := labels.Set{}
			for _, k := range c.MatchLabelKeys {
				if v, ok := p.pod.Labels[k]; ok {
					req[k] = v
				}
			}
			if r, err := labels.ValidatedSelectorFromSet(req); err == nil {
				reqs, _ := r.Requirements()
				sel = sel.Add(reqs...)
			}
		}
		honor := c.NodeAffinityPolicy == nil || *c.NodeAffinityPolicy == corev1.NodeInclusionPolicyHonor
		counts := map[string]int{}
		for _, n := range st.nodes {
			if v, ok := n.Labels[c.TopologyKey]; ok && (!honor || p.affinity.matches(n)) {
				counts[v] = 0
			}
		}
		for _, q := range st.pods {
			if q.key == p.key || !q.scheduled() || q.pod.Namespace != p.pod.Namespace || !sel.Matches(labels.Set(q.pod.Labels)) {
				continue
			}
			if n := st.nodes[q.node]; n != nil {
				if v, ok := n.Labels[c.TopologyKey]; ok {
					if _, counted := counts[v]; counted {
						counts[v]++
					}
				}
			}
		}
		lowest := -1
		for _, n := range counts {
			if lowest < 0 || n < lowest {
				lowest = n
			}
		}
		if lowest < 0 {
			lowest = 0
		}
		if counts[value]+1-lowest > int(c.MaxSkew) {
			return false
		}
	}
	return true
}

// targets are the nodes other than from where p could run now, best first
// (most free memory, then by name).
func (st *state) targets(p *simPod, from string) []string {
	var out []string
	for _, name := range st.nodeNames {
		if name == from {
			continue
		}
		if st.fits(p, st.nodes[name]) == 0 {
			out = append(out, name)
		}
	}
	st.byFreeMemory(out)
	return out
}

func (st *state) byFreeMemory(names []string) {
	sort.SliceStable(names, func(i, j int) bool {
		a, b := st.freeMemory(names[i]), st.freeMemory(names[j])
		if a != b {
			return a > b
		}
		return names[i] < names[j]
	})
}

// admitsOnly tells whether a node selector admits node and no other node of
// the cluster.
func (st *state) admitsOnly(match func(*corev1.Node) bool, node string) bool {
	if n := st.nodes[node]; n == nil || !match(n) {
		return false
	}
	for _, name := range st.nodeNames {
		if name != node && match(st.nodes[name]) {
			return false
		}
	}
	return true
}

// quantityText writes q for a message: memory and other byte sizes in
// binary units, the rest as Kubernetes writes them.
func quantityText(name corev1.ResourceName, q resource.Quantity) string {
	if name == corev1.ResourceMemory || name == corev1.ResourceEphemeralStorage || strings.HasPrefix(string(name), "hugepages-") {
		const gi = 1 << 30
		const mi = 1 << 20
		v := q.Value()
		switch {
		case v >= gi:
			return trimFloat(float64(v)/gi) + " GiB"
		case v >= mi:
			return trimFloat(float64(v)/mi) + " MiB"
		}
	}
	if name == corev1.ResourceCPU {
		return trimFloat(float64(q.MilliValue())/1000) + " CPU"
	}
	return q.String() + " " + string(name)
}

func trimFloat(f float64) string {
	return strings.TrimSuffix(strconv.FormatFloat(f, 'f', 1, 64), ".0")
}
