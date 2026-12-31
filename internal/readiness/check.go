package readiness

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// checker runs one check.
type checker struct {
	st       *state
	rs       *RuleSet
	o        Options
	done     map[string]bool
	single   bool
	osdHosts int
	modes    map[string]k4allv1alpha1.RemediationMode
	// Evaluation problems, by rule id.
	problems map[string]*Problem
	facts    map[string]Facts

	// Per node: the cost spent, whether the budget is, the namespaces'
	// pods and the facts of the pods the drain moves.
	spent  uint64
	broke  bool
	nsPods map[string][]any
	cur    map[string]Facts
}

// plan is what a pod's drain would do, before anything moves.
type plan struct {
	p *simPod
	// Where it could run now, best first.
	targets []string
	// What each other node fails.
	misfits map[string]misfit
	// Its node selector and required affinity admit this node only.
	pinned bool
	// Its volumes whose PV admits this node only.
	bound []podVolume
	// For a VM: where it could live-migrate and where it would start
	// again, whether it would migrate, and why not.
	migrationTargets, restartTargets []string
	restartMisfits                   map[string]misfit
	canMigrate, migrates             bool
	// The budgets that select it, with this node's arithmetic.
	budgets []*nodeBudget
	// Why the drain leaves it on the node (Stay); "" when it moves it.
	stays string
}

// nodeBudget is a budget's arithmetic for one node's drain.
type nodeBudget struct {
	b *budget
	// The pods here the eviction API checks the budget for.
	here []*simPod
	// Its healthy pods here that the drain leaves on the node: no eviction asks
	// the budget for them, and the reboot stops them together.
	stay []*simPod
	// The pods it expects, but the terminating ones (budget.expected).
	expected int32
	// The budget allows no disruption although every pod it expects is
	// healthy.
	neverAllows bool
	// More pods here than it allows at once, and enough of them come back
	// only here that the rest wait for ever.
	exhausted bool
	// More pods here than it allows at once, all coming back elsewhere.
	sequential bool
	// More pods stay here than it allows to be away.
	overrun bool
	// Pods here that come back only on this node.
	stuck int
}

// node checks the drain and reboot of node name, then moves its pods where
// the drain would send them.
func (c *checker) node(name string) NodeResult {
	c.spent, c.broke, c.nsPods, c.cur = 0, false, map[string][]any{}, map[string]Facts{}
	if c.single {
		return c.singleNode(name)
	}
	res := NodeResult{Name: name}
	var moving []*simPod
	var stays []string
	for _, p := range c.st.onNode(name) {
		switch {
		case p.finished:
		case p.stays:
			stays = append(stays, p.key)
		case p.moves():
			moving = append(moving, p)
		}
	}
	var kept map[string]string
	if c.o.Stay && OnlyControlPlane(c.st.snap.Nodes, name) {
		kept = c.st.staying(name, checkedAt(c.o).Time)
	}
	plans := map[*simPod]*plan{}
	for _, p := range moving {
		plans[p] = c.plan(p, name)
		plans[p].stays = kept[p.key]
	}
	budgets := c.budgets(moving, plans)
	var found []Finding
	superseded := map[string]map[string]bool{}
	for _, p := range moving {
		pl := plans[p]
		f := c.podFacts(p, pl, name)
		c.cur[p.key] = f
		if _, ok := c.facts[p.key]; !ok {
			c.facts[p.key] = f
		}
		if pl.stays != "" && c.o.NoReboot {
			continue // it runs on
		}
		about := c.podFindings(p, pl, name, f)
		if pl.stays != "" {
			about = append(about, c.stayFindings(p, f)...)
		}
		ruleFindings, sup := c.applyRules(p, f, name)
		about = append(about, ruleFindings...)
		for i := range about {
			about[i].Stays = pl.stays != ""
		}
		found = append(found, about...)
		if len(sup) > 0 {
			superseded[p.key] = sup
		}
	}
	found = append(found, c.budgetFindings(budgets, name)...)
	found = append(found, c.etcdAway(name)...)
	if kept != nil && !c.o.NoReboot {
		found = append(found, c.dnsElsewhere(name)...)
	}
	drained := c.drain(name, moving, plans, &res)
	found = append(found, drained...)
	if len(stays) > 0 && !c.o.NoReboot {
		for _, k := range stays {
			found = append(found, Finding{Finding: k4allv1alpha1.Finding{Severity: k4allv1alpha1.FindingInfo,
				Kind: KindStopsAtReboot, Object: podKey(c.st.byKey[k].pod).ref(),
				Message: "stays on the node and stops at its reboot"}, Node: name, Pods: []string{k}})
		}
	}
	found = supersede(found, superseded)
	for i := range found {
		found[i].Node = name
	}
	res.Findings = foldAlways(dedupe(found), name)
	c.acknowledge(res.Findings)
	sortFindings(res.Findings)
	return res
}

// plan works out where p could go, as things are before the drain.
func (c *checker) plan(p *simPod, node string) *plan {
	st := c.st
	pl := &plan{p: p, misfits: map[string]misfit{}}
	for _, other := range st.nodeNames {
		if other != node {
			pl.misfits[other] = st.fits(p, st.nodes[other])
		}
	}
	pl.targets = st.targets(p, node)
	hasAffinity := len(p.pod.Spec.NodeSelector) > 0 || (p.pod.Spec.Affinity != nil && p.pod.Spec.Affinity.NodeAffinity != nil)
	pl.pinned = hasAffinity && st.admitsOnly(p.affinity.matches, node)
	for _, v := range p.volumes {
		if v.affinity != nil && st.admitsOnly(v.affinity.Match, node) {
			pl.bound = append(pl.bound, v)
		}
	}
	if v := p.vm; v != nil {
		pl.migrationTargets = st.migrationTargets(p)
		pl.restartTargets = st.restartTargets(p)
		pl.restartMisfits = map[string]misfit{}
		fresh := withNodeSelector(p, func(sel map[string]string) {
			for k := range sel {
				if strings.HasPrefix(k, migrationCPUModelLabel) {
					delete(sel, k)
				}
			}
		})
		for _, other := range st.nodeNames {
			if other != node {
				pl.restartMisfits[other] = st.fits(fresh, st.nodes[other])
			}
		}
		pl.canMigrate = v.liveMigratable && !v.clipboard && len(pl.migrationTargets) > 0
		pl.migrates = v.strategy != strategyNone && pl.canMigrate
	}
	return pl
}

// comesBackElsewhere tells whether a pod evicted from its node could run on
// another one.
func (pl *plan) comesBackElsewhere() bool {
	if pl.p.vm != nil {
		return pl.migrates || (pl.p.vm.restarts() && len(pl.restartTargets) > 0)
	}
	return len(pl.targets) > 0 && len(pl.bound) == 0
}

// budgets works out each budget's arithmetic for the drain of the node
// the pods are moving off.
func (c *checker) budgets(moving []*simPod, plans map[*simPod]*plan) []*nodeBudget {
	var out []*nodeBudget
	for _, b := range c.st.budgets {
		if !b.observed() || b.selector == nil {
			continue
		}
		nb := &nodeBudget{b: b}
		for _, p := range moving {
			switch {
			case !b.selects(p) || p.self:
			case plans[p].stays != "":
				if p.running() && p.ready() && !c.o.NoReboot {
					nb.stay = append(nb.stay, p)
				}
			case b.gated(p):
				nb.here = append(nb.here, p)
				if !plans[p].comesBackElsewhere() {
					nb.stuck++
				}
			}
		}
		for _, p := range moving {
			if b.selects(p) {
				plans[p].budgets = append(plans[p].budgets, nb)
			}
		}
		if len(nb.here) == 0 && len(nb.stay) == 0 {
			continue
		}
		s := b.pdb.Status
		k := int32(len(nb.here))
		nb.expected = b.expected(c.st.pods)
		nb.overrun = int32(len(nb.stay)) > s.DisruptionsAllowed
		switch {
		case s.DisruptionsAllowed == 0 && s.CurrentHealthy >= nb.expected:
			nb.neverAllows = true
		case s.DisruptionsAllowed > 0 && k > s.DisruptionsAllowed && int32(nb.stuck) >= s.DisruptionsAllowed:
			nb.exhausted = true
		case s.DisruptionsAllowed > 0 && k > s.DisruptionsAllowed:
			nb.sequential = true
		}
		out = append(out, nb)
	}
	return out
}

func (c *checker) budgetFindings(budgets []*nodeBudget, node string) []Finding {
	var out []Finding
	for _, nb := range budgets {
		s := nb.b.pdb.Status
		ref := nb.b.key().ref()
		keys := make([]string, 0, len(nb.here))
		for _, p := range nb.here {
			keys = append(keys, p.key)
		}
		switch {
		case nb.neverAllows:
			for _, p := range nb.here {
				f := finding(k4allv1alpha1.FindingBlocks, KindPDBNeverAllows, ref, fmt.Sprintf(
					"allows no disruption of pod %s (%d of %d pods healthy, %d needed): its drain would wait for ever",
					p.key, s.CurrentHealthy, nb.expected, s.DesiredHealthy))
				f.Pods = []string{p.key}
				f.Remediations = c.offers(KindPDBNeverAllows, nil, c.cur[p.key], p, ref)
				out = append(out, f)
			}
		case nb.exhausted:
			f := finding(k4allv1alpha1.FindingBlocks, KindPDBExhausted, ref, fmt.Sprintf(
				"%d of its pods are on %s and it allows %d at a time; %d of them can only come back on this node, "+
					"so after the first evictions the rest would wait for ever",
				len(nb.here), node, s.DisruptionsAllowed, nb.stuck))
			f.Pods = keys
			f.Remediations = c.offers(KindPDBExhausted, nil, c.cur[keys[0]], nb.here[0], ref)
			out = append(out, f)
		case nb.sequential:
			f := finding(k4allv1alpha1.FindingInfo, KindPDBSequential, ref, fmt.Sprintf(
				"%d of its pods are on %s and it allows %d at a time: the drain moves them one by one",
				len(nb.here), node, s.DisruptionsAllowed))
			f.Pods = keys
			out = append(out, f)
		}
		if nb.overrun {
			out = append(out, c.overrun(nb, node)...)
		}
	}
	return out
}

// overrun are the findings about a budget that allows fewer pods away than stay
// on the node. No eviction asks it for them and the drain ends, but the reboot
// stops them all together, and whoever set the budget said that they may not be
// away: the node waits for an answer, as for a budget that holds up a drain. One
// that is short of healthy pods lets go by itself once they are back.
func (c *checker) overrun(nb *nodeBudget, node string) []Finding {
	s, ref := nb.b.pdb.Status, nb.b.key().ref()
	about := func(kind string, pods []*simPod, msg string) Finding {
		f := finding(k4allv1alpha1.FindingBlocks, kind, ref, msg)
		for _, p := range pods {
			f.Pods = append(f.Pods, p.key)
		}
		f.Stays = true
		f.Remediations = c.offers(kind, nil, c.cur[pods[0].key], pods[0], ref)
		return f
	}
	if !nb.neverAllows {
		return []Finding{about(KindPDBExhausted, nb.stay, fmt.Sprintf(
			"%s on %s and %s at its reboot, and it allows %d away now (%d healthy, %d needed)",
			plural(int32(len(nb.stay)), "of its pods stays", "of its pods stay"), node, verb(len(nb.stay), "stops", "stop together"),
			s.DisruptionsAllowed, s.CurrentHealthy, s.DesiredHealthy))}
	}
	var out []Finding
	for _, p := range nb.stay {
		out = append(out, about(KindPDBNeverAllows, []*simPod{p}, fmt.Sprintf(
			"allows no disruption of pod %s (%d of %d pods healthy, %d needed), which stays on %s and stops at its reboot",
			p.key, s.CurrentHealthy, nb.expected, s.DesiredHealthy, node)))
	}
	return out
}

// stayFindings are what a pod that the drain leaves on the node adds to
// podFindings: it stops at the reboot, and perhaps with less time than it asks.
func (c *checker) stayFindings(p *simPod, f Facts) []Finding {
	stops := finding(k4allv1alpha1.FindingInfo, KindStopsAtReboot, podKey(p.pod).ref(), "stays on the node and stops at its reboot")
	stops.Pods = []string{p.key}
	out := []Finding{stops}
	if g, limit := grace(p.pod), c.o.PodStopMaxSeconds; g > limit {
		out = append(out, c.shortStop(p, f, g, limit))
	}
	return out
}

// shortStop says that a pod which stops at the reboot asks for more time (g, in
// seconds) than the reboot gives it (limit).
func (c *checker) shortStop(p *simPod, facts Facts, g, limit int64) Finding {
	ref, msg := podKey(p.pod).ref(), "the pod asks %d s to stop; at the reboot it gets %d s"
	if p.vm != nil {
		ref, msg = p.vm.key.ref(), "the VM asks %d s to shut down (its grace period and KubeVirt's margin); at the reboot it gets %d s"
	}
	f := finding(k4allv1alpha1.FindingDisrupts, KindSingleNodeShortStop, ref, fmt.Sprintf(msg, g, limit))
	f.Pods = []string{p.key}
	f.Remediations = c.offers(KindSingleNodeShortStop, nil, facts, p, ref)
	return f
}

// dnsElsewhere says that the only control plane has no Ready pod of the
// cluster's DNS to keep, when the cluster has one elsewhere.
func (c *checker) dnsElsewhere(node string) []Finding {
	elsewhere := false
	for _, p := range c.st.pods {
		if !p.isDNS() || !p.scheduled() || !p.ready() {
			continue
		}
		if p.node == node {
			return nil
		}
		elsewhere = true
	}
	if !elsewhere {
		return nil
	}
	return []Finding{finding(k4allv1alpha1.FindingInfo, KindDNSElsewhere, nodeRef(node),
		"no Ready pod of the cluster's DNS is on this node: after its reboot its pods find no name until another node answers")}
}

// podFindings are the built-in findings of a pod the drain moves, but for
// those that need to know where the drain sends it (drain).
func (c *checker) podFindings(p *simPod, pl *plan, node string, f Facts) []Finding {
	st := c.st
	one := func(sev k4allv1alpha1.FindingSeverity, kind string, ref k4allv1alpha1.ObjectRef, msg string) Finding {
		out := finding(sev, kind, ref, msg)
		out.Pods = []string{p.key}
		out.Remediations = c.offers(kind, nil, f, p, ref)
		return out
	}
	switch {
	case p.self && pl.stays != "":
		return []Finding{one(k4allv1alpha1.FindingInfo, KindOperatorHere, podKey(p.pod).ref(),
			"the operator's own pod: it stays, since it can do nothing without the API of this node, and goes on when the node is back")}
	case p.self:
		return []Finding{one(k4allv1alpha1.FindingInfo, KindOperatorHere, podKey(p.pod).ref(),
			"the operator's own pod: it drains this node last and moves itself last")}
	case p.bare && pl.stays != "":
		return nil // the kubelet starts it again
	case p.bare:
		f := one(k4allv1alpha1.FindingBlocks, KindBarePod, podKey(p.pod).ref(),
			"declares no controller: a drain would delete it for good, and nothing recreates it; "+
				"delete it, or recreate it under a controller")
		f.UID, f.Created = p.pod.UID, p.pod.CreationTimestamp.Time
		return []Finding{f}
	case p.vm != nil:
		v := p.vm
		if (v.strategy == strategyLiveMigrate || v.strategy == strategyExternal) && !pl.canMigrate {
			then := "KubeVirt refuses its eviction for ever"
			if pl.stays != "" {
				then = "it stays on " + node + " and shuts down at its reboot"
			}
			msg := fmt.Sprintf("eviction strategy %s, but it cannot migrate live: %s; %s", v.strategy, c.whyNoMigration(pl), then)
			if v.lost() {
				msg += ", and nothing makes it again once it stops"
			}
			return []Finding{v.about(one(k4allv1alpha1.FindingBlocks, KindVMNotMigratable, v.key.ref(), msg))}
		}
		return nil
	}
	var out []Finding
	ownerRef := podKey(p.pod).ref()
	if p.owner != (objKey{}) {
		ownerRef = p.owner.ref()
	}
	for _, v := range pl.bound {
		ref := k4allv1alpha1.ObjectRef{Kind: "PersistentVolumeClaim", Namespace: p.pod.Namespace, Name: v.claim}
		msg := "pod %s waits for its volume until %s is back: the volume (%s) admits only this node"
		if pl.stays != "" {
			msg = "pod %s stays on %s and is down for its reboot: the volume (%s) admits only this node"
		}
		out = append(out, one(k4allv1alpha1.FindingDisrupts, KindNodeBoundVolume, ref, fmt.Sprintf(msg, p.key, node, volumeWhat(v))))
	}
	allHere := c.allReplicasHere(p, node) && len(st.budgetsOf(p)) == 0
	switch {
	case len(pl.bound) > 0:
	case pl.pinned:
		out = append(out, one(k4allv1alpha1.FindingDisrupts, KindPinnedToNode, ownerRef, fmt.Sprintf(
			"pod %s is pinned to %s (node selector or required affinity): it is down until the node is back", p.key, node)))
	case pl.stays != "" && (len(pl.targets) > 0 || !allHere): // stayFindings says so
	case len(pl.targets) == 0 && allHere:
		out = append(out, one(k4allv1alpha1.FindingDisrupts, KindNoRoomElsewhere, ownerRef, fmt.Sprintf(
			"every replica is on %s and no other node fits pod %s (%s): it is down until the node is back",
			node, p.key, misfitText(pl.misfits))))
	case allHere:
		out = append(out, one(k4allv1alpha1.FindingInfo, KindAllReplicasHere, ownerRef,
			"every replica is here and no budget covers it: down while it restarts elsewhere"))
	}
	for _, v := range p.volumes {
		if v.emptyDir && pl.stays == "" {
			out = append(out, one(k4allv1alpha1.FindingInfo, KindEmptyDir, podKey(p.pod).ref(),
				"its emptyDir volumes are lost with the eviction"))
			break
		}
	}
	return out
}

// allReplicasHere tells whether every pod of p's owner is on node.
func (c *checker) allReplicasHere(p *simPod, node string) bool {
	if p.owner == (objKey{}) {
		return false
	}
	for _, q := range c.st.sameOwner(p.owner) {
		if q.node != node {
			return false
		}
	}
	return true
}

func (c *checker) whyNoMigration(pl *plan) string {
	v := pl.p.vm
	switch {
	case !v.liveMigratable && v.reason != "":
		return "LiveMigratable is False (" + v.reason + ")"
	case !v.liveMigratable:
		return "KubeVirt does not report it LiveMigratable"
	case v.clipboard:
		return "it has Hangar's clipboard hook, which QEMU cannot migrate (it goes at the VM's next power cycle)"
	}
	return "no other node has a compatible CPU and room for it (" + misfitText(pl.misfits) + ")"
}

// drain moves the pods of node where its drain sends them, in priority
// order, and gives the findings that depend on it: VM shutdowns and
// capacity, and the pods it may preempt elsewhere (preemptions). Pods with
// nowhere to go stay: they run again once the node is back.
func (c *checker) drain(node string, moving []*simPod, plans map[*simPod]*plan, res *NodeResult) []Finding {
	st := c.st
	free := c.freeElsewhere(node)
	order := append([]*simPod(nil), moving...)
	sort.SliceStable(order, func(i, j int) bool {
		pi, pj := priority(order[i].pod), priority(order[j].pod)
		if pi != pj {
			return pi > pj
		}
		return order[i].key < order[j].key
	})
	out := c.preemptions(slices.DeleteFunc(slices.Clone(order), func(p *simPod) bool { return plans[p].stays != "" }), plans)
	var short []*simPod
	asked := corev1.ResourceList{}
	for _, p := range order {
		pl := plans[p]
		switch {
		case p.bare || pl.stays != "" && c.o.NoReboot:
			continue
		case p.vm != nil:
			out = append(out, c.drainVM(p, pl, node, res)...)
			continue
		}
		if pl.stays != "" || len(pl.bound) > 0 || len(pl.targets) == 0 {
			continue
		}
		add(asked, p.requests)
		if t := st.targets(p, node); len(t) > 0 {
			st.move(p, t[0])
		} else {
			short = append(short, p)
		}
	}
	if f, ok := c.capacity(node, short, asked, free); ok {
		out = append(out, f)
	}
	return out
}

// drainVM moves, shuts down or leaves the VM of launcher pod p.
func (c *checker) drainVM(p *simPod, pl *plan, node string, res *NodeResult) []Finding {
	st, v := c.st, p.vm
	if pl.migrates {
		if t := st.migrationTargets(p); len(t) > 0 {
			st.move(p, t[0])
		}
		return nil
	}
	if (v.strategy == strategyLiveMigrate || v.strategy == strategyExternal) && !pl.canMigrate {
		return nil // VMNotMigratable: the drain cannot move it
	}
	p.shutdowns++
	what := "the drain"
	if pl.stays != "" {
		what = "the reboot"
	}
	msg := what + " shuts the VM down"
	if p.shutdowns > 1 {
		msg += fmt.Sprintf(" for the %s time in this hop", ordinal(p.shutdowns))
	}
	if v.strategy == strategyIfPossible {
		msg += " (it cannot migrate live: " + c.whyNoMigration(pl) + ")"
	}
	res.VMShutdowns = append(res.VMShutdowns, v.key.String())
	severity := k4allv1alpha1.FindingDisrupts
	switch {
	case v.vm == nil:
		msg += "; it stays off: no VirtualMachine starts it again"
		if ref := metav1.GetControllerOfNoCopy(v.vmi); ref != nil && ref.Kind != VirtualMachineGVK.Kind {
			msg = what + " shuts the VM down, and its " + ref.Kind + " makes another"
		}
		if v.lost() {
			severity, msg = k4allv1alpha1.FindingBlocks, c.lostMessage(pl)
		}
		st.leave(p)
		p.gone = true
	case !v.restarts():
		msg += "; it stays off (runStrategy " + v.runStrategy + ")"
		st.leave(p)
		p.gone = true
	case pl.stays != "":
		msg += "; it starts again when " + node + " is back"
		res.VMsDownUntilNodeBack = append(res.VMsDownUntilNodeBack, v.key.String())
	default:
		if t := st.restartTargets(p); len(t) > 0 {
			msg += "; it starts again at once on " + t[0]
			if from, to := cpuVendor(st.nodes[node]), cpuVendor(st.nodes[t[0]]); from != "" && to != "" && from != to {
				msg += fmt.Sprintf(", on an %s CPU (it ran on %s)", to, from)
			}
			st.move(p, t[0])
		} else {
			msg += "; it starts again only when " + node + " is back: " + c.whyNoRestart(pl)
			res.VMsDownUntilNodeBack = append(res.VMsDownUntilNodeBack, v.key.String())
		}
	}
	f := v.about(finding(severity, KindVMShutdown, v.key.ref(), msg))
	f.Pods = []string{p.key}
	f.Remediations = c.offers(KindVMShutdown, nil, c.cur[p.key], p, v.key.ref())
	return []Finding{f}
}

// lostMessage says that the drain loses the VM for good, and what to do
// instead: k4all migrates the VMs of a VirtualMachine only.
func (c *checker) lostMessage(pl *plan) string {
	lost := "a drain would shut the VM down for good: no VirtualMachine and no other controller makes it again; "
	if pl.stays != "" {
		lost = "the reboot would shut the VM down for good: no VirtualMachine and no other controller makes it again; "
	}
	if pl.canMigrate {
		return lost + "migrate it live, stop it yourself, or accept that it is lost"
	}
	return lost + "stop it yourself, or accept that it is lost (it cannot migrate live: " + c.whyNoMigration(pl) + ")"
}

func (c *checker) whyNoRestart(pl *plan) string {
	all := func(m misfit) bool {
		if len(pl.restartMisfits) == 0 {
			return false
		}
		for _, got := range pl.restartMisfits {
			if got&m == 0 {
				return false
			}
		}
		return true
	}
	switch {
	case len(pl.bound) > 0:
		return "its disk (" + volumeWhat(pl.bound[0]) + ") admits only this node"
	case all(misfitResources) && len(pl.p.vm.hostDevices) > 0:
		return "no other node has a free " + strings.Join(pl.p.vm.hostDevices, ", ") + " or the room"
	case all(misfitResources):
		return "no other node has the room"
	case pl.pinned:
		return "its node selector admits only this node"
	}
	return "no other node fits it (" + misfitText(pl.restartMisfits) + ")"
}

// freeElsewhere is what the nodes other than node, that take pods, have
// not given to requests.
func (c *checker) freeElsewhere(node string) corev1.ResourceList {
	st := c.st
	out := corev1.ResourceList{}
	for _, name := range st.nodeNames {
		n := st.nodes[name]
		if name == node || !nodeReady(n) || st.cordoned(n) {
			continue
		}
		for r, q := range n.Status.Allocatable {
			left := q.DeepCopy()
			if u, ok := st.used[name][r]; ok {
				left.Sub(u)
			}
			cur := out[r]
			cur.Add(left)
			out[r] = cur
		}
	}
	return out
}

// capacity is the Capacity finding of a drain: Disrupts when pods that fit
// elsewhere one by one find no room once the others have moved, Info when
// what moves takes more than 80% of the cpu or memory the other nodes have
// free.
func (c *checker) capacity(node string, short []*simPod, asked, free corev1.ResourceList) (Finding, bool) {
	ref := nodeRef(node)
	if len(short) > 0 {
		need := corev1.ResourceList{}
		keys := make([]string, 0, len(short))
		for _, p := range short {
			add(need, p.requests)
			keys = append(keys, p.key)
		}
		f := finding(k4allv1alpha1.FindingDisrupts, KindCapacity, ref, fmt.Sprintf(
			"%s no room on the other nodes once the rest has moved (asking %s), and %s for %s to be back: %s",
			plural(int32(len(short)), "pod finds", "pods find"), resourcesText(need), verb(len(short), "waits", "wait"),
			node, nameSome(keys)))
		f.Pods = keys
		return f, true
	}
	for _, r := range []corev1.ResourceName{corev1.ResourceMemory, corev1.ResourceCPU} {
		want, have := asked[r], free[r]
		if have.Sign() > 0 && want.AsApproximateFloat64() > 0.8*have.AsApproximateFloat64() {
			return finding(k4allv1alpha1.FindingInfo, KindCapacity, ref, fmt.Sprintf(
				"what moves asks %s of the %s the other nodes have free", quantityText(r, want), quantityText(r, have))), true
		}
	}
	return Finding{}, false
}

// singleNode is the check of a cluster's only node: it is not drained,
// nothing blocks, every pod stops at the reboot with its own grace period up
// to PodStopMaxSeconds, and every VM shuts down.
func (c *checker) singleNode(name string) NodeResult {
	res := NodeResult{Name: name, Single: true}
	limit := c.o.PodStopMaxSeconds
	var vms, pods []Finding
	for _, p := range c.st.onNode(name) {
		if p.finished {
			continue
		}
		facts := c.podFacts(p, c.plan(p, name), name)
		if _, ok := c.facts[p.key]; !ok {
			c.facts[p.key] = facts
		}
		g := grace(p.pod)
		if v := p.vm; v != nil {
			res.VMShutdowns = append(res.VMShutdowns, v.key.String())
			msg := "the reboot shuts the VM down; it starts again when the node is back"
			if !v.restarts() {
				msg = "the reboot shuts the VM down, and it stays off"
				if v.runStrategy != "" {
					msg += " (runStrategy " + v.runStrategy + ")"
				}
			} else {
				res.VMsDownUntilNodeBack = append(res.VMsDownUntilNodeBack, v.key.String())
			}
			f := finding(k4allv1alpha1.FindingDisrupts, KindVMShutdown, v.key.ref(), msg)
			f.Pods = []string{p.key}
			f.Remediations = c.offers(KindVMShutdown, nil, facts, p, v.key.ref())
			vms = append(vms, f)
			if g > limit {
				vms = append(vms, c.shortStop(p, facts, g, limit))
			}
			continue
		}
		if g > limit {
			pods = append(pods, c.shortStop(p, facts, g, limit))
		}
	}
	res.Findings = append(vms, pods...)
	short := false
	for _, f := range res.Findings {
		if f.Kind == KindSingleNodeShortStop {
			short = true
		}
	}
	if !short {
		res.Findings = append(res.Findings, finding(k4allv1alpha1.FindingInfo, KindSingleNodeShortStop, nodeRef(name), fmt.Sprintf(
			"a single node is not drained: at its reboot every pod stops with the time it asks, %d s at most", limit)))
	}
	for i := range res.Findings {
		res.Findings[i].Node = name
	}
	c.acknowledge(res.Findings)
	sortFindings(res.Findings)
	return res
}

func priority(p *corev1.Pod) int32 {
	if p.Spec.Priority != nil {
		return *p.Spec.Priority
	}
	return 0
}

func add(to, more corev1.ResourceList) {
	for r, q := range more {
		cur := to[r]
		cur.Add(q)
		to[r] = cur
	}
}

func resourcesText(l corev1.ResourceList) string {
	names := make([]string, 0, len(l))
	for r, q := range l {
		if !q.IsZero() && r != corev1.ResourcePods {
			names = append(names, string(r))
		}
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, r := range names {
		parts = append(parts, quantityText(corev1.ResourceName(r), l[corev1.ResourceName(r)]))
	}
	if len(parts) == 0 {
		return "nothing"
	}
	return strings.Join(parts, ", ")
}

func volumeWhat(v podVolume) string {
	parts := []string{"claim " + v.claim}
	if v.storageClass != "" {
		parts = append(parts, "class "+v.storageClass)
	}
	if v.driver != "" {
		parts = append(parts, "driver "+v.driver)
	}
	return strings.Join(parts, ", ")
}

// misfitText says what the other nodes fail, most common first.
func misfitText(m map[string]misfit) string {
	names := []struct {
		m    misfit
		text string
	}{
		{misfitNotReady, "not Ready"}, {misfitCordoned, "cordoned"}, {misfitNodeAffinity, "node selector or affinity"},
		{misfitTaint, "taints"}, {misfitVolume, "volume topology"}, {misfitResources, "room"},
		{misfitHostPort, "host ports"}, {misfitPodAffinity, "pod affinity"}, {misfitPodAntiAffinity, "pod anti-affinity"},
		{misfitTopologySpread, "topology spread"},
	}
	type count struct {
		text string
		n    int
	}
	var counts []count
	for _, n := range names {
		k := 0
		for _, got := range m {
			if got&n.m != 0 {
				k++
			}
		}
		if k > 0 {
			counts = append(counts, count{n.text, k})
		}
	}
	if len(counts) == 0 {
		return "no other node"
	}
	sort.SliceStable(counts, func(i, j int) bool { return counts[i].n > counts[j].n })
	parts := make([]string, 0, len(counts))
	for _, x := range counts {
		parts = append(parts, fmt.Sprintf("%s on %d", x.text, x.n))
	}
	return strings.Join(parts, ", ")
}

// verb is one for 1, else many.
func verb(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func ordinal(n int) string {
	switch n {
	case 2:
		return "second"
	case 3:
		return "third"
	}
	return fmt.Sprintf("%dth", n)
}

// nameSome names up to three of names and counts the rest.
func nameSome(names []string) string {
	if len(names) <= 3 {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:3], ", "), len(names)-3)
}
