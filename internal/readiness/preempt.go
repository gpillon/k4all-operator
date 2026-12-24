package readiness

import (
	"fmt"
	"slices"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// Preemption (#118). A pod the drain evicts runs again on a node whose
// filters admit it; when none of them has the room, the scheduler preempts
// lower-priority pods on one. The drain's simulation places the pods one by
// one where they fit, highest priority first (drain), but the scheduler
// places them in the order they come back: the pods that move with a pod can
// fill its node first, and the pod then preempts what runs there.
//
// For a pod, not a VM's launcher, with a single node that its filters admit
// (room aside), the check plays that worst case before anything moves: every
// other pod that moves, and that the node's filters admit, lands there first
// while it fits, highest priority first, or only those of lower priority
// than the pod do; then the pod comes. When it does not fit, its victims are those of kube-scheduler's default preemption
// (SelectVictimsOnNode): every pod of lower priority off the node, then back
// one by one while the pod still fits, those whose budget their preemption
// would break first (the pods of a budget that move are not healthy yet),
// then the most important first (higher priority, then older; what lands
// with the drain is newer than what ran there). The victims
// that ran there before the drain are Disrupts Capacity findings: one per VM,
// about the VM, and one about the node for the other pods. A pod with two
// nodes or more is left out: the pods that fill one leave room on the other.

// preemptions are the findings about the pods that the pods moving may
// preempt on other nodes. It reads the state before anything moves.
func (c *checker) preemptions(moving []*simPod, plans map[*simPod]*plan) []Finding {
	ev := c.st.evicted(moving, plans)
	var out []Finding
	for _, p := range moving {
		pl := plans[p]
		if p.bare || p.vm != nil || len(pl.bound) > 0 || neverPreempts(p.pod) {
			continue
		}
		if target, ok := pl.onlyNode(); ok {
			out = append(out, c.st.preempts(p, target, ev)...)
		}
	}
	return out
}

// evictions are the drain's evictions when a pod it moves comes back: every
// pod that moves is evicted, and none of them is back yet.
type evictions struct {
	moving []*simPod
	plans  map[*simPod]*plan
	// The disruptions each budget allows then: its pods that move no longer
	// count healthy (the disruption controller's arithmetic).
	allowed map[*budget]int32
}

func (st *state) evicted(moving []*simPod, plans map[*simPod]*plan) *evictions {
	ev := &evictions{moving: moving, plans: plans, allowed: map[*budget]int32{}}
	for _, b := range st.budgets {
		n := b.pdb.Status.DisruptionsAllowed
		for _, q := range moving {
			if b.selects(q) && q.running() && q.ready() {
				n--
			}
		}
		ev.allowed[b] = max(n, 0)
	}
	return ev
}

func neverPreempts(p *corev1.Pod) bool {
	return p.Spec.PreemptionPolicy != nil && *p.Spec.PreemptionPolicy == corev1.PreemptNever
}

// onlyNode is the only node, other than the pod's, whose filters admit it
// with room or without.
func (pl *plan) onlyNode() (string, bool) {
	only := ""
	for name, m := range pl.misfits {
		if m&^misfitResources != 0 {
			continue
		}
		if only != "" {
			return "", false
		}
		only = name
	}
	return only, only != ""
}

// landsOn tells whether the drain may send the plan's pod to node: a VM
// where it migrates or starts again, another pod where the node's filters
// admit it, room aside.
func (pl *plan) landsOn(node string) bool {
	if v := pl.p.vm; v != nil {
		switch {
		case pl.migrates:
			return contains(pl.migrationTargets, node)
		case (v.strategy == strategyLiveMigrate || v.strategy == strategyExternal) && !pl.canMigrate:
			return false
		case v.restarts():
			return contains(pl.restartTargets, node)
		}
		return false
	}
	return !pl.p.bare && len(pl.bound) == 0 && pl.misfits[node]&^misfitResources == 0
}

// occupant is a pod on the node a pod would preempt on.
type occupant struct {
	p *simPod
	// It lands with the drain: newer than every pod that ran there.
	lands bool
}

// load is what a node's pods request, and their count.
type load struct {
	alloc corev1.ResourceList
	used  corev1.ResourceList
	count int64
}

func (l *load) fits(p *simPod) bool { return roomIn(l.alloc, l.used, l.count, p.requests) }

func (l *load) put(p *simPod) {
	add(l.used, p.requests)
	l.count++
}

func (l *load) take(p *simPod) {
	for name, q := range p.requests {
		u := l.used[name]
		u.Sub(q)
		if u.Sign() < 0 {
			u = resource.Quantity{}
		}
		l.used[name] = u
	}
	l.count--
}

// preempts are the findings about the pods that p, which can go to target
// only, may preempt there: when every other pod that moves there lands
// first, or only those of lower priority (the others come after it; else
// they may leave no room that a preemption could make).
func (st *state) preempts(p *simPod, target string, ev *evictions) []Finding {
	prio := priority(p.pod)
	var there []occupant
	lower := false
	for _, q := range st.onNode(target) {
		if !q.scheduled() {
			continue
		}
		there = append(there, occupant{p: q})
		lower = lower || priority(q.pod) < prio
	}
	if !lower {
		return nil
	}
	var first, lowerFirst []*simPod
	for _, q := range ev.moving {
		if q != p && ev.plans[q].landsOn(target) {
			first = append(first, q)
			if priority(q.pod) < prio {
				lowerFirst = append(lowerFirst, q)
			}
		}
	}
	victims := st.victims(p, target, there, first, ev.allowed)
	for _, v := range st.victims(p, target, there, lowerFirst, ev.allowed) {
		if !slices.Contains(victims, v) {
			victims = append(victims, v)
		}
	}
	return preemptionFindings(p, target, victims, st.room(p, target))
}

// victims are the pods there, on target, that p preempts when the pods
// first land there before it, highest priority first, each while it fits,
// and the budgets allow what allowed says: none when p fits, or when
// preempting cannot make its room.
func (st *state) victims(p *simPod, target string, there []occupant, first []*simPod, allowed map[*budget]int32) []*simPod {
	prio := priority(p.pod)
	l := &load{alloc: st.nodes[target].Status.Allocatable, used: corev1.ResourceList{}, count: st.podCount[target]}
	add(l.used, st.used[target])
	first = append([]*simPod(nil), first...)
	sort.SliceStable(first, func(i, j int) bool {
		a, b := first[i], first[j]
		if pa, pb := priority(a.pod), priority(b.pod); pa != pb {
			return pa > pb
		}
		if ma, mb := a.requests.Memory(), b.requests.Memory(); ma.Cmp(*mb) != 0 {
			return ma.Cmp(*mb) > 0
		}
		return a.key < b.key
	})
	there = append([]occupant(nil), there...)
	for _, q := range first {
		if l.fits(q) {
			l.put(q)
			there = append(there, occupant{p: q, lands: true})
		}
	}
	if l.fits(p) {
		return nil
	}
	var candidates []occupant
	for _, o := range there {
		if priority(o.p.pod) < prio {
			candidates = append(candidates, o)
			l.take(o.p)
		}
	}
	if !l.fits(p) {
		return nil
	}
	sort.SliceStable(candidates, func(i, j int) bool { return moreImportant(candidates[i], candidates[j]) })
	protected := st.protected(candidates, allowed)
	var victims []*simPod
	reprieve := func(o occupant) {
		l.put(o.p)
		if !l.fits(p) {
			l.take(o.p)
			if !o.lands && o.p.pod.DeletionTimestamp == nil {
				victims = append(victims, o.p)
			}
		}
	}
	for _, budgeted := range []bool{true, false} {
		for _, o := range candidates {
			if protected[o.p] == budgeted {
				reprieve(o)
			}
		}
	}
	return victims
}

// moreImportant is kube-scheduler's MoreImportantPod: higher priority, then
// started earlier. What lands with the drain starts after every pod that
// ran there.
func moreImportant(a, b occupant) bool {
	if pa, pb := priority(a.p.pod), priority(b.p.pod); pa != pb {
		return pa > pb
	}
	if a.lands != b.lands {
		return b.lands
	}
	if ta, tb := started(a.p.pod), started(b.p.pod); !ta.Equal(tb) {
		return ta.Before(tb)
	}
	return a.p.key < b.p.key
}

func started(p *corev1.Pod) time.Time {
	if p.Status.StartTime != nil {
		return p.Status.StartTime.Time
	}
	return p.CreationTimestamp.Time
}

// protected are the occupants, in the order given, whose preemption would
// break a budget that allows what allowed says: kube-scheduler reprieves
// them first (filterPodsWithPDBViolation).
func (st *state) protected(occupants []occupant, allowed map[*budget]int32) map[*simPod]bool {
	left := map[*budget]int32{}
	out := map[*simPod]bool{}
	for _, o := range occupants {
		for _, b := range st.budgets {
			if !b.selects(o.p) || b.selector.Empty() {
				continue
			}
			if _, done := b.pdb.Status.DisruptedPods[o.p.pod.Name]; done {
				continue
			}
			n, seen := left[b]
			if !seen {
				n = allowed[b]
			}
			left[b] = n - 1
			if n-1 < 0 {
				out[o.p] = true
			}
		}
	}
	return out
}

// preemptionFindings are the Disrupts Capacity findings about the victims
// of p on target: one per VM, about the VM, and one about target for the
// other pods. Nothing gives a preempted VM its room back when the drained
// node returns: p stays where it went, and the finding says so (k4all#226).
func preemptionFindings(p *simPod, target string, victims []*simPod, roomNow bool) []Finding {
	why := "the pods that move with it can fill " + target + " first"
	if !roomNow {
		why = target + " has no room for it now"
	}
	var out []Finding
	var pods []string
	for _, v := range victims {
		if v.vm == nil {
			pods = append(pods, v.key)
			continue
		}
		f := finding(k4allv1alpha1.FindingDisrupts, KindCapacity, v.vm.key.ref(), fmt.Sprintf(
			"the drain may preempt VM %s on %s: pod %s has no other node, and %s; the VM then stays down until room frees on %s, also after the drained node is back",
			v.vm.key, target, p.key, why, target))
		f.Pods = []string{p.key}
		out = append(out, f)
	}
	if len(pods) > 0 {
		sort.Strings(pods)
		f := finding(k4allv1alpha1.FindingDisrupts, KindCapacity, nodeRef(target), fmt.Sprintf(
			"the drain may preempt %s on %s: pod %s has no other node, and %s",
			verb(len(pods), "pod ", "pods ")+nameSome(pods), target, p.key, why))
		f.Pods = []string{p.key}
		out = append(out, f)
	}
	return out
}
