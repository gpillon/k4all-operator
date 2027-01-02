package controller

import (
	"fmt"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

// The rollout of the nodes' NNCPs: one node at a time, workers first, then
// the control planes, the bootstrap node last, so a change that cuts a node
// off cuts off the least needed one. The first failure stops it: the other
// nodes keep what they have, and the failed hash is not tried again until
// the bridges or the networks change. nmstate puts a failed node back by
// itself (its checkpoint).
//
// A node never holds the others for good:
//   - a node that is not ready is passed by: it gets what it should once it
//     is back, in its turn;
//   - a node nmstate has not reported holds the nodes after it in the order,
//     until nmstate had the time to report it (networkReportTimeout), then
//     it is passed by;
//   - a node that stops answering while nmstate applies its change, or whose
//     apply nmstate does not finish in time (networkApplyTimeout), stops the
//     rollout as a failure does: the change may have cut it off. The rollout
//     settles there, and a change nobody confirms is undone.
//
// An apply that fails is not over at once: nmstate tries it again by itself,
// a few times (enactmentState). The node is at work until nmstate gives up or
// networkRetriesTimeout is over, and holds the others like any apply. When
// its change is another one meanwhile (it was corrected, or taken back), its
// NNCP is written again between two tries, if it is the node's turn
// (replaces).
//
// nmstate runs a node's NNCP when its handler starts, unless it has applied
// it already (kubernetes-nmstate since v0.87.1; an older one runs it again), so
// a node that was passed by would come back with the NNCP of an old spec,
// outside the order and maybe while another node applies. Such an NNCP is
// parked: its nodeSelector matches no node, which changes nothing anywhere, and
// what it remembers stays. The node gets the current one in its turn, as any
// other.
// (Writing the current one at once would have the node apply it outside its
// turn; holding the others until it is back could hold them for ever.) An
// NNCP that is up to date stays as it is: run again, it changes nothing.
//
// It stays too when somebody gave a bridge that k4all did not make another
// uplink by hand, and it names the old one (k4all-operator#290). nmstate has
// applied it, and leaves it alone; written again, it would be applied for
// nothing. The NNCP of the next change names the uplink the node has then.
//
// No node gives its address to a bridge while the API VIP could not follow
// the address of a control plane that is to do the same (vipStays): half of
// the nodes moved is worse than none. Other changes go on.
//
// Under Cilium, a bridge takes a node's address once the node's agent knows
// the bridge (hooks/cilium_restart.go). That is a step of the node's own turn
// (ciliumTurn), after the node's other changes: k4all restarts the agent, and
// the address moves once the new one is ready. No node's address begins to
// move, and k4all restarts no agent, while the agent of a node that is ready
// is away or their DaemonSet is rolled out, whoever does that
// (hooks.CiliumAgents.Away): the node waits, and goes on by itself. (k4all
// cannot keep somebody else from restarting an agent once an address moves.)
// An address that goes back waits for that too, but not for good. A node that
// waits for Cilium holds the nodes after it, whoever must act; an agent k4all
// restarted that does not come back stops the rollout, with the address where
// it was.
//
// After a bridge left Cilium's devices, because no node has it any more, the
// agents that have not read that are restarted too (afterRemoval): one node
// at a time, in the same order, and only as the last thing, once no node has
// a change to take or waits for anything.
//
// A failure does not hold the undoing of a change nobody confirmed: a node
// whose whole change is that goes past it, one node at a time. It goes past a
// node that waits for Cilium too: that may take an admin.

// The state of a node's NNCP, as its enactment says.
const (
	// nncpNone: the node has no NNCP of k4all.
	nncpNone = ""
	// nncpProgressing: nmstate has not finished (or not started) the
	// NNCP as it is now.
	nncpProgressing = "Progressing"
	nncpAvailable   = "Available"
	nncpFailing     = "Failing"
	// nncpParked: the NNCP matches no node, until the node's turn comes.
	nncpParked = "Parked"
)

// How long nmstate may take on a node before the rollout stops waiting for
// it.
const (
	// networkApplyTimeout: an NNCP nmstate has not finished applying (or not
	// started) after this long stops the rollout. Well above nmstate's own
	// apply: its probes and its rollback take a few minutes at most.
	networkApplyTimeout = 10 * time.Minute
	// networkRetriesTimeout: the same, from the write of the NNCP too, once a
	// try of it failed and nmstate goes on trying. Its five tries took 16
	// minutes in a lab, where nmstate's DNS probe failed each time.
	networkRetriesTimeout = 30 * time.Minute
	// networkReportTimeout: a node that has been ready this long without a
	// NodeNetworkState is passed by: nmstate does not run there. One whose
	// reports leave out the ports of a bridge for this long stops the rollout.
	networkReportTimeout = 10 * time.Minute
)

// applyTimeout is how long nmstate may take to finish an NNCP; retries: a try
// of it failed, and nmstate goes on trying.
func applyTimeout(retries bool) time.Duration {
	if retries {
		return networkRetriesTimeout
	}
	return networkApplyTimeout
}

// rolloutNode is a node as the rollout sees it.
type rolloutNode struct {
	name string
	// kind is worker, control or bootstrap.
	kind string
	// ready: the node's Ready condition is True.
	ready bool
	// waiting: the node has no plan yet (nmstate has not reported it); it
	// holds the nodes after it until it is overdue.
	waiting bool
	// overdue: nmstate had the time to report a waiting node, or to finish
	// the NNCP of the node, and did not.
	overdue bool
	// wantHash names what the node should have; wanted is false when its
	// NNCP would say nothing: no interface to make, none left to remove.
	wantHash string
	wanted   bool
	// unsure names what should go and may be on the node though its report
	// does not list it (nodePlan.unsure): the node is not written, nor its
	// NNCP removed, on such a report.
	unsure string
	// stuck: there is nothing to write, and what should go stays on the node
	// (nodePlan.stuck). Its NNCP stays too, or the next reconcile would know
	// nothing of it.
	stuck bool
	// The node's NNCP: the hash it was written for, and how its apply went
	// (nncpNone when it has none).
	nncpHash  string
	nncpState string
	// undoes: the NNCP removes an interface the plan keeps (nodeNNCP.undoes),
	// or the NNCP that comes after it is due (nodeNNCP.followsUp). It is
	// written again though its hash is the plan's.
	undoes bool
	// ownPort names the bridges the NNCP only gave a port of their own name,
	// when nmstate applied it and the node has not reported that port
	// (nodeNNCP.waitsForOwnPort): the node's step is not over.
	ownPort string
	// portless names the bridges whose ports the node's report leaves out
	// (nodePlan.portless): the node is not written on it. portlessLong: its
	// reports do for longer than networkReportTimeout. missedUplink: the NICs
	// that are looked for (nodePlan.missedUplink).
	portless     string
	missedUplink string
	portlessLong bool
	// message is nmstate's, for an apply that failed; retries: nmstate goes
	// on trying it (nodeNNCP.retries). betweenTries: it waits for its next
	// try, and neither its NNCP nor the node's plan moves an address.
	// tries: how many of its tries failed.
	message      string
	retries      bool
	betweenTries bool
	tries        int64
	// revertOnly: all the node's change puts back what nobody confirmed. It
	// goes past a failure on another node, one node at a time.
	revertOnly bool
	// pastBusy: such a change that also goes past what keeps the nodes busy
	// (undoPasses).
	pastBusy bool
	// refused says why the node's change was not made at all: the API VIP
	// could not follow the node's address.
	refused string
	// denied is why the API server refused this write of the node when it was
	// last tried, at deniedAt; "" when it did not (NetworkReconciler.refusals).
	denied   string
	deniedAt time.Time
	// takes: a bridge takes the node's addresses in this change.
	takes bool
	// gives: a bridge gives them back.
	gives bool
	// vipStays says why the API VIP could not follow the node's address to a
	// bridge, now or once the bridge can take it: then no node gives its
	// address to a bridge.
	vipStays string
	// cilium is where the bridges that are to take the node's addresses are
	// with the node's Cilium agent (hooks.CiliumKnows when none waits).
	cilium hooks.CiliumWait
	// agentAway: k4all restarted the node's agent, and it is not ready yet.
	agentAway bool
	// agentsAway says which agent is not ready, or that the agents are being
	// rolled out: no address moves and no agent is restarted meanwhile.
	agentsAway string
	// removal is where the node's Cilium agent is with the bridges that left
	// Cilium's devices (hooks.CiliumKnows when it read that, or none left);
	// removalAway says which agent is not ready, or that the agents are being
	// rolled out: none is restarted for it meanwhile.
	removal     hooks.CiliumWait
	removalAway string
	// vipTo: nmstate is done, and the API VIP has still to follow the
	// node's address to this interface; vipSays is where it is.
	vipTo, vipSays string
	// kubeVIP names the node's kube-vip pod, when the VIP answers and all that
	// is missing is that this pod runs again.
	kubeVIP string
}

// The steps of a node in the rollout.
const (
	// rolloutDone: the node has what it should.
	rolloutDone = "Done"
	// rolloutApplying: nmstate works on the node's NNCP.
	rolloutApplying = "Applying"
	// rolloutPending: the node's turn has not come.
	rolloutPending = "Pending"
	// rolloutFailed: nmstate failed the node's NNCP, and put the node back;
	// or the node stopped answering during its apply, or nmstate did not
	// finish it in time.
	rolloutFailed = "Failed"
	// rolloutWaiting: the node has no plan yet.
	rolloutWaiting = "Waiting"
	// rolloutAbsent: the node needs a change and cannot take it now (not
	// ready, or never reported by nmstate): the rollout goes on without it.
	rolloutAbsent = "Absent"
)

// The messages of the nodes the rollout cannot wait for. An upgrade waits
// for a bridge or a network that some nodes have and such a node has not
// (it is Pending, with a node that changed): each message says the two ways
// out, and the object's own message repeats it with the node's name.
const (
	passedByWaysOut = ". While other nodes have the change and this one has not, an upgrade waits: bring the node back, " +
		"or remove its Node object when it is gone for good"
	notReadyMessage   = "the node is not ready: it gets its configuration once it is back; the rollout goes on without it" + passedByWaysOut
	unreportedMessage = "nmstate has not reported this node's network: it gets its configuration once nmstate does; " +
		"the rollout goes on without it" + passedByWaysOut
	lostMessage = "the node stopped answering while nmstate applied its configuration, which may have cut it off: " +
		"the rollout stopped here, and goes on once the node is back"
	unsureMessage = "waits for nmstate's next report of this node, a few minutes at most: " +
		"the last one may be from the middle of an apply, and does not tell whether the node still has %s"
	// Said also when some nodes have moved.
	addressesStayMessage = "no address moves now, because the API VIP could not follow the address of node %s: %s"
	overdueMessage       = "nmstate has not finished applying this node's configuration in %s: the rollout stopped here, " +
		"and goes on once nmstate answers"
)

// A bridge without an uplink gets a port of its own name before anything
// else changes on it (nodeRender.anchoring): the node's change goes in two
// NNCPs. The words are on every bridge and network that changes on the
// node, so they say which bridges the node waits for.

// ownPortWords are the bridges a node's NNCP only gave a port of their own
// name (their names, with ", " between several), and their ports, in
// words.
func ownPortWords(names string) (bridges, ports string) {
	if strings.Contains(names, ", ") {
		return "the bridges " + names + " a port of their own name each", "those ports"
	}
	return "the bridge " + names + " a port of its own name", "that port"
}

// ownPortWaitMessage is what a node says between its two NNCPs.
func ownPortWaitMessage(names string) string {
	bridges, ports := ownPortWords(names)
	return fmt.Sprintf("this node's change goes in two NNCPs: nmstate gave %s; the rest follows once the node's NodeNetworkState reports %s",
		bridges, ports)
}

// ownPortOverdueMessage is what it says when that report has not come in
// the time an apply has.
func ownPortOverdueMessage(names string) string {
	bridges, ports := ownPortWords(names)
	return fmt.Sprintf("this node's change goes in two NNCPs: nmstate applied the one that gives %s, and the node's NodeNetworkState "+
		"has not reported %s in %s: the rest of the change is not made, and follows when the report has it "+
		"(look at nmstate's handler on the node)", bridges, ports, networkApplyTimeout)
}

// rolloutDecision is the rollout's next step.
type rolloutDecision struct {
	// apply names the node whose NNCP is written now; "" for none. pastBusy:
	// it goes past what keeps the nodes busy (rolloutNode.pastBusy).
	apply    string
	pastBusy bool
	// refused are the nodes in their turn whose write the API server refused
	// when it was last tried (rolloutNode.denied). apply may be one of them.
	refused []string
	// restart names the node whose Cilium agent is restarted now; "" for
	// none. Never with apply. removal: because a bridge left Cilium's
	// devices, not for a bridge that takes the node's address next.
	restart string
	removal bool
	// removalGoesOn: an agent restarted for that is not ready yet.
	removalGoesOn bool
	// remove are the nodes whose NNCP goes: it has nothing left to say.
	// Deleting a policy leaves the node as it is.
	remove []string
	// park are the nodes that cannot take the current spec now, and whose
	// NNCP is of an old one.
	park []string
	// nodes is each node's step, and why a pending node waits.
	nodes map[string]rolloutStep
	// cilium is the step of the bridges that wait for the node's Cilium agent,
	// on the nodes that have one: nodes is about the node's other changes.
	cilium map[string]rolloutStep
	// held says what holds the whole rollout, when something does.
	held string
	// busy says what else changes a node now, also when nothing waits for it.
	busy string
}

// rolloutStep is a node's step in the rollout.
type rolloutStep struct {
	step    string
	message string
	// reason is the step's NetworkReason* (status.nodes[].reason).
	reason string
	// ended: the rollout is over for the node until something changes: it
	// waits behind a failure, or it is passed by (rolloutAbsent).
	ended bool
}

// waitsForCilium tells whether the node waits for Cilium in its turn, or
// behind a node that does: it may wait for as long as an admin takes.
func (s rolloutStep) waitsForCilium() bool {
	return s.step == rolloutPending &&
		(s.reason == k4allv1alpha1.NetworkReasonWaitsForCilium || (s.ended && s.reason != k4allv1alpha1.NetworkReasonStoppedByFailure))
}

// rolloutRank orders the node kinds: the node that is needed least first.
func rolloutRank(kind string) int {
	switch kind {
	case nodeTypeWorker:
		return 0
	case nodeTypeControl:
		return 1
	}
	return 2
}

// rolloutOrder sorts the nodes as the rollout takes them.
func rolloutOrder(nodes []rolloutNode) []rolloutNode {
	out := append([]rolloutNode(nil), nodes...)
	sort.SliceStable(out, func(a, b int) bool {
		if ra, rb := rolloutRank(out[a].kind), rolloutRank(out[b].kind); ra != rb {
			return ra < rb
		}
		return out[a].name < out[b].name
	})
	return out
}

// rollout is one decision being made: the nodes taken in order, and what
// the nodes taken so far mean for the next ones.
type rollout struct {
	d    rolloutDecision
	busy string
	// inProgress is the node nmstate works on, or whose Cilium agent k4all
	// restarted, wherever it is in the order: never two nodes at once.
	// behindIt: a node before it in the order waits for it.
	inProgress string
	behindIt   bool
	// stopped says why the nodes after the one that set it wait, and
	// stoppedReason in a word; failed: for good, until something changes (a
	// failure).
	stopped       string
	stoppedReason string
	failed        bool
	// forCilium: they wait behind a node that waits for Cilium. forBusy:
	// behind one that waits for what keeps the nodes busy.
	forCilium bool
	forBusy   bool
	// again is the node, of those whose write the API server refused, that was
	// tried first: it is tried again when no other node takes its turn.
	again *rolloutNode
	// addressesStay says why no node gives its address to a bridge now.
	addressesStay string
}

// decideRollout is the rollout's next step. busy, when not empty, says
// what else changes a node now (an upgrade, a node-settings step): no NNCP
// is written meanwhile.
func decideRollout(nodes []rolloutNode, busy string) rolloutDecision {
	ro := &rollout{d: rolloutDecision{nodes: map[string]rolloutStep{}, cilium: map[string]rolloutStep{}, busy: busy}, busy: busy}
	ordered := rolloutOrder(nodes)
	for _, n := range ordered {
		if n.agentAway || (n.nncpState == nncpProgressing && n.ready && !n.overdue) {
			ro.inProgress = n.name
			break
		}
	}
	for _, n := range ordered {
		if n.vipStays != "" && n.ready && !n.revertOnly {
			ro.addressesStay = fmt.Sprintf(addressesStayMessage, n.name, n.vipStays) + vipKeepsTrying
			break
		}
	}
	for _, n := range ordered {
		step := ro.take(n)
		ro.d.nodes[n.name] = step
		if n.cilium.Step != hooks.CiliumKnows {
			ro.d.cilium[n.name] = ro.ciliumTurn(n, step)
		}
	}
	if n := ro.again; n != nil && ro.inProgress == "" {
		ro.d.apply, ro.d.pastBusy, ro.inProgress = n.name, n.pastBusy, n.name
	}
	ro.afterRemoval(ordered)
	return ro.d
}

// afterRemoval restarts the Cilium agent of the first node in the order that
// has not read that a bridge left Cilium's devices. It is the last thing a
// rollout does: no node is at work or has a change to take, none waits for
// its turn, for Cilium or behind a failure, nothing else changes a node, and
// no agent is away.
func (ro *rollout) afterRemoval(ordered []rolloutNode) {
	for _, n := range ordered {
		ro.d.removalGoesOn = ro.d.removalGoesOn || n.removal.Step == hooks.CiliumRestarting
	}
	for _, n := range ordered {
		if n.removal.Step != hooks.CiliumToRestart || !n.ready {
			continue
		}
		switch {
		case ro.d.apply != "" || ro.d.restart != "" || ro.inProgress != "" || ro.stopped != "" || n.removalAway != "":
		case ro.busy != "":
			ro.d.held = ro.busy
		default:
			ro.d.restart, ro.d.removal = n.name, true
		}
		return
	}
}

// take is the step of the next node in the order.
func (ro *rollout) take(n rolloutNode) rolloutStep {
	if ro.replaces(n) {
		ro.inProgress, n.nncpState = "", nncpFailing
	}
	switch {
	case n.waiting:
		return ro.unreported(n)
	case n.nncpState == nncpNone && !n.wanted:
		return rolloutStep{step: rolloutDone}
	case n.nncpState == nncpProgressing && (n.nncpHash == n.wantHash || (n.ready && !n.overdue)):
		// A node lost, or late, during an apply the spec has moved on from
		// holds nobody: it takes the new spec as any node does.
		return ro.progressing(n)
	case n.stuck && n.portless == "":
		return rolloutStep{step: rolloutDone}
	case !n.wanted && n.portless == "":
		// Nothing to make and nothing left to remove: the NNCP goes.
		ro.d.remove = append(ro.d.remove, n.name)
		return rolloutStep{step: rolloutDone}
	}
	upToDate := n.nncpHash == n.wantHash && !n.undoes && n.nncpState != nncpNone
	switch {
	case upToDate && n.nncpState == nncpAvailable:
		return rolloutStep{step: rolloutDone}
	case upToDate && n.nncpState == nncpFailing:
		return ro.fail(n, n.message, "where the change failed", k4allv1alpha1.NetworkReasonApplyFailed)
	case !n.ready:
		if n.nncpState != nncpNone && n.nncpState != nncpParked {
			ro.d.park = append(ro.d.park, n.name)
		}
		return absent(notReadyMessage, k4allv1alpha1.NetworkReasonNotReady)
	case n.refused != "":
		return ro.fail(n, n.refused, "whose API VIP cannot follow its address", k4allv1alpha1.NetworkReasonVIPRefused)
	case n.unsure != "" && n.nncpState == nncpProgressing:
		return ro.fail(n, fmt.Sprintf(overdueMessage, applyTimeout(n.retries)), "where nmstate has not finished", k4allv1alpha1.NetworkReasonTimeout)
	case n.unsure != "":
		ro.stop(fmt.Sprintf("waits for node %s", n.name), false, k4allv1alpha1.NetworkReasonWaitsForTurn)
		return rolloutStep{step: rolloutApplying, message: fmt.Sprintf(unsureMessage, n.unsure), reason: k4allv1alpha1.NetworkReasonApplying}
	}
	return ro.turn(n)
}

// replaces tells whether an NNCP that nmstate goes on trying is written again
// now, as one that failed for good would be: the spec moved on from it,
// nmstate is between two tries, and it is the node's turn. Otherwise the
// node is at work until nmstate gives up, and is written after that.
func (ro *rollout) replaces(n rolloutNode) bool {
	return n.betweenTries && n.wanted && n.unsure == "" && n.nncpHash != n.wantHash && n.refused == "" && n.portless == "" &&
		ro.inProgress == n.name && !n.agentAway && !ro.behindIt && ro.stopped == "" && (ro.busy == "" || n.pastBusy)
}

// unreported is the step of a node nmstate has not reported: it holds the
// nodes after it until nmstate had the time to report it, or while it is
// ready.
func (ro *rollout) unreported(n rolloutNode) rolloutStep {
	switch {
	case !n.ready:
		return absent(notReadyMessage, k4allv1alpha1.NetworkReasonNotReady)
	case n.overdue:
		return absent(unreportedMessage, k4allv1alpha1.NetworkReasonUnreported)
	}
	ro.stop(fmt.Sprintf("waits for nmstate to report node %s", n.name), false, k4allv1alpha1.NetworkReasonWaitsForTurn)
	return rolloutStep{step: rolloutWaiting, reason: k4allv1alpha1.NetworkReasonUnreported}
}

// absent is the step of a node the rollout passes by.
func absent(message, reason string) rolloutStep {
	return rolloutStep{step: rolloutAbsent, message: message, reason: reason, ended: true}
}

// progressing is the step of a node whose NNCP nmstate has not finished.
func (ro *rollout) progressing(n rolloutNode) rolloutStep {
	switch {
	case !n.ready:
		return ro.fail(n, lostMessage, "which stopped answering during its apply", k4allv1alpha1.NetworkReasonLost)
	case n.overdue && n.kubeVIP != "":
		return ro.fail(n, fmt.Sprintf(kubeVIPNotBackMessage, n.vipTo, networkApplyTimeout, n.kubeVIP), "where kube-vip does not run again",
			k4allv1alpha1.NetworkReasonVIPNotMoved)
	case n.overdue && n.vipTo != "":
		return ro.fail(n, fmt.Sprintf(vipNotMovedMessage, n.vipTo, networkApplyTimeout, n.vipSays), "whose API VIP has not followed its address",
			k4allv1alpha1.NetworkReasonVIPNotMoved)
	case n.overdue && n.ownPort != "":
		return ro.fail(n, ownPortOverdueMessage(n.ownPort), "which does not report a bridge's own port",
			k4allv1alpha1.NetworkReasonTimeout)
	case n.overdue:
		return ro.fail(n, fmt.Sprintf(overdueMessage, applyTimeout(n.retries)), "where nmstate has not finished",
			k4allv1alpha1.NetworkReasonTimeout)
	}
	ro.stop(fmt.Sprintf("waits for node %s", n.name), false, k4allv1alpha1.NetworkReasonWaitsForTurn)
	if n.ownPort != "" {
		return rolloutStep{step: rolloutApplying, message: ownPortWaitMessage(n.ownPort), reason: k4allv1alpha1.NetworkReasonApplying}
	}
	if n.kubeVIP != "" {
		return rolloutStep{step: rolloutApplying, message: kubeVIPStartsMessage, reason: k4allv1alpha1.NetworkReasonMovesVIP}
	}
	if n.vipTo != "" {
		return rolloutStep{step: rolloutApplying, message: vipFollowsMessage, reason: k4allv1alpha1.NetworkReasonMovesVIP}
	}
	step := rolloutStep{step: rolloutApplying, reason: k4allv1alpha1.NetworkReasonApplying}
	if n.retries {
		step.message = retriesMessage(n.tries)
	}
	return step
}

// fail is the step of a node where the rollout stops for good; reason says
// what failed there.
func (ro *rollout) fail(n rolloutNode, message, where, reason string) rolloutStep {
	ro.stop(fmt.Sprintf("the rollout stopped at node %s, %s", n.name, where), true, k4allv1alpha1.NetworkReasonStoppedByFailure)
	return rolloutStep{step: rolloutFailed, message: message, reason: reason}
}

// stop makes the nodes after this one wait, unless an earlier one does;
// reason is theirs.
func (ro *rollout) stop(why string, failed bool, reason string) {
	if ro.stopped == "" {
		ro.stopped, ro.failed, ro.stoppedReason = why, failed, reason
	}
}

// turn is the step of a ready node that needs a change: its turn, or why
// it waits.
func (ro *rollout) turn(n rolloutNode) rolloutStep {
	if step, waits := ro.waits(n, n.takes); waits {
		return step
	}
	if n.portless != "" {
		return ro.waitForPorts(n)
	}
	if (n.takes || n.gives) && n.agentsAway != "" {
		return ro.waitForCilium(n, fmt.Sprintf("waits for Cilium: %s, and no node's address moves meanwhile", n.agentsAway))
	}
	if n.denied == "" {
		ro.d.apply, ro.d.pastBusy, ro.inProgress = n.name, n.pastBusy, n.name
	} else {
		// What takes the other nodes back goes past it.
		ro.d.refused = append(ro.d.refused, n.name)
		if ro.again == nil || n.deniedAt.Before(ro.again.deniedAt) {
			ro.again = &n
		}
	}
	ro.stop(fmt.Sprintf("waits for node %s", n.name), false, k4allv1alpha1.NetworkReasonWaitsForTurn)
	return rolloutStep{step: rolloutApplying, message: n.denied, reason: k4allv1alpha1.NetworkReasonApplying}
}

// waitForPorts is the step of a node in its turn whose report names no port of
// a bridge that has some. Nothing is at work on it. It is Pending, and holds
// the nodes after it, as a node nmstate has not reported: an upgrade waits when
// another node has the change already, as for any rollout in the middle. That
// ends with the next report that names the ports, or after networkReportTimeout:
// it is Failed then, which holds no upgrade, and still goes on by itself.
func (ro *rollout) waitForPorts(n rolloutNode) rolloutStep {
	if n.portlessLong {
		return ro.fail(n, portlessOverdueMessage(n.portless, n.missedUplink), "whose reports leave out ports of "+portlessWords(n.portless), k4allv1alpha1.NetworkReasonTimeout)
	}
	ro.stop(fmt.Sprintf("waits for node %s", n.name), false, k4allv1alpha1.NetworkReasonWaitsForTurn)
	return rolloutStep{step: rolloutPending, message: portlessMessage(n.portless, n.missedUplink), reason: k4allv1alpha1.NetworkReasonWaitsForBridge}
}

// waitForCilium is the step of a node that waits for Cilium in its turn, and
// holds the nodes after it.
func (ro *rollout) waitForCilium(n rolloutNode, why string) rolloutStep {
	ro.stop(fmt.Sprintf("waits for node %s, which waits for Cilium", n.name), false, k4allv1alpha1.NetworkReasonWaitsForTurn)
	ro.forCilium = true
	return rolloutStep{step: rolloutPending, message: why, reason: k4allv1alpha1.NetworkReasonWaitsForCilium}
}

// waits is why it is not the turn of a ready node; moves: its address is to
// move.
func (ro *rollout) waits(n rolloutNode, moves bool) (step rolloutStep, waits bool) {
	past := n.revertOnly && (ro.failed || ro.forCilium || ro.again != nil || (ro.forBusy && n.pastBusy))
	switch {
	case ro.stopped != "" && !past:
		// Behind a node that waits for Cilium the rollout has ended too, for
		// now: it may take an admin, and the change of another object that
		// nobody confirms meanwhile is undone.
		return rolloutStep{step: rolloutPending, message: ro.stopped, reason: ro.stoppedReason, ended: ro.failed || ro.forCilium}, true
	case ro.inProgress != "":
		ro.behindIt = true
		return rolloutStep{step: rolloutPending, message: fmt.Sprintf("waits for node %s", ro.inProgress),
			reason: k4allv1alpha1.NetworkReasonWaitsForTurn}, true
	case ro.addressesStay != "" && moves && !n.revertOnly:
		// The nodes after it whose address stays go on.
		return rolloutStep{step: rolloutPending, message: ro.addressesStay, reason: k4allv1alpha1.NetworkReasonStoppedByFailure, ended: true}, true
	case ro.busy != "" && !n.pastBusy:
		ro.d.held = ro.busy
		ro.forBusy = ro.forBusy || ro.stopped == ""
		ro.stop("waits: "+ro.busy, false, k4allv1alpha1.NetworkReasonNodesBusy)
		return rolloutStep{step: rolloutPending, message: "waits: " + ro.busy, reason: k4allv1alpha1.NetworkReasonNodesBusy}, true
	}
	return rolloutStep{}, false
}

// ciliumTurn is the step of the bridges that wait for the Cilium agent of a
// node, after the step of the node's other changes.
func (ro *rollout) ciliumTurn(n rolloutNode, other rolloutStep) rolloutStep {
	waits := rolloutStep{step: rolloutPending, message: n.cilium.Message, reason: k4allv1alpha1.NetworkReasonWaitsForCilium}
	switch {
	case n.cilium.Step == hooks.CiliumFailed:
		return ro.fail(n, n.cilium.Message, "whose Cilium agent did not come back", k4allv1alpha1.NetworkReasonCiliumNotReady)
	case n.cilium.Step == hooks.CiliumRestarting:
		// Also on a node that is not ready: that may be why.
		ro.stop(fmt.Sprintf("waits for node %s", n.name), false, k4allv1alpha1.NetworkReasonWaitsForTurn)
		return rolloutStep{step: rolloutApplying, message: n.cilium.Message, reason: k4allv1alpha1.NetworkReasonRestartsCilium}
	case !n.ready:
		return absent(notReadyMessage, k4allv1alpha1.NetworkReasonNotReady)
	case other.step == rolloutFailed:
		return rolloutStep{step: rolloutPending, message: ro.stopped, reason: k4allv1alpha1.NetworkReasonStoppedByFailure, ended: true}
	case other.step == rolloutPending:
		return other
	case other.step != rolloutDone:
		return waits
	case ro.stopped != "" && !ro.failed && n.cilium.Step == hooks.CiliumWaits:
		// It waits for more than its turn.
		return waits
	case ro.stopped == "" && ro.inProgress == "" && n.vipStays != "":
		return ro.fail(n, vipRefusedPrefix+n.vipStays+vipKeepsTrying, "whose API VIP cannot follow its address", k4allv1alpha1.NetworkReasonVIPRefused)
	}
	n.revertOnly, n.pastBusy = false, false // of its other changes, which are done
	if step, not := ro.waits(n, true); not {
		// The bridge itself waits: its rollout has not ended behind Cilium.
		step.ended = step.ended && (ro.failed || !ro.forCilium)
		return step
	}
	if n.cilium.Step == hooks.CiliumToRestart && n.agentsAway == "" {
		ro.d.restart, ro.inProgress = n.name, n.name
		ro.stop(fmt.Sprintf("waits for node %s", n.name), false, k4allv1alpha1.NetworkReasonWaitsForTurn)
		return rolloutStep{step: rolloutApplying, message: hooks.CiliumRestartingMessage, reason: k4allv1alpha1.NetworkReasonRestartsCilium}
	}
	why := n.cilium.Message
	if n.cilium.Step == hooks.CiliumToRestart {
		why = fmt.Sprintf("waits for Cilium: %s, and k4all restarts one agent at a time", n.agentsAway)
	}
	return ro.waitForCilium(n, why)
}

// readySince is when a node last became ready, or when it registered when
// it does not say.
func readySince(n *corev1.Node) time.Time {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady && !c.LastTransitionTime.IsZero() {
			return c.LastTransitionTime.Time
		}
	}
	return n.CreationTimestamp.Time
}

// networkPhaseOf is the phase of a bridge or of a network from its nodes':
// Applying while a node is being applied, whatever the others say (what
// failed on another node is said once no node is in flight: an upgrade
// reads Applying as "a node's network is changing now", and waits); then
// the worst wins. Skipped and Adopted nodes are as good as Ready.
func networkPhaseOf(phases []string) string {
	has := func(phase string) bool {
		for _, p := range phases {
			if p == phase {
				return true
			}
		}
		return false
	}
	for _, phase := range []string{k4allv1alpha1.NetworkPhaseApplying, k4allv1alpha1.NetworkPhaseFailed,
		k4allv1alpha1.NetworkPhaseRolledBack, k4allv1alpha1.NetworkPhasePending} {
		if has(phase) {
			return phase
		}
	}
	return k4allv1alpha1.NetworkPhaseReady
}
