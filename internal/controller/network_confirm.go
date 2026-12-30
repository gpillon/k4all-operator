package controller

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// Confirm or revert: a change to a bridge or to a network made with the
// confirm-timeout annotation must be confirmed once it is on the nodes, or
// the operator puts the spec back as it was when last confirmed. It is for
// the change that nmstate's own checks let through and that still cuts the
// admin off: nobody is left to confirm it.
//
// When it is undone (status.confirmation.deadline):
//   - the confirm timeout counts from the moment every node has the change,
//     but those the rollout passes by; from then on it runs whatever happens;
//   - a rollout that stops before that, by a failure or with some nodes done
//     and one that waits for Cilium, leaves the time to repair it:
//     networkRepairTimeout, or the confirm timeout when that is longer, from
//     when it stopped (stoppedAt). The change is undone after it;
//   - when the rollout goes on there is no deadline, and the change is not
//     undone while it does: every step of it has an end (but an upgrade, which
//     would hold the undoing too). If it stops again with no further node
//     done, the time counts from the first stop: a node that is tried again
//     and again does not put it off. Once one more node has the change, it
//     starts anew;
//   - a rollout that waits for Cilium with no node done has no deadline:
//     nothing has changed;
//   - a rollout that stands still with some nodes done, because the API server
//     refuses the write of the next node or because something else changes a
//     node (networkWorld.stands), counts as one that stopped.
//
// A change made while something else changes a node, as an upgrade's hop, waits
// for that, and so does its confirmation: it begins with the rollout. A hop
// waits for a confirmation, also on a node that was drained for it already,
// and the two would wait for each other. But a change that a node already has
// (nodeNNCP.carries: its NNCP says so, whatever the status says) is confirmed
// or undone whatever else is busy, unless a hop is still to start.
//
// It can be confirmed, or undone by hand, at any time.

// The states of a NetworkConfirmation. A revert is Reverting from the
// moment the spec is put back until every node has the last confirmed
// configuration again: only then is it Reverted. It is RevertFailed when a
// node could not be taken back and none is at work (undoState): a node may
// have a change that nobody confirmed, so an upgrade waits, until a person
// repairs that or accepts it (acceptsNodes).
const (
	confirmationWaiting      = "Waiting"
	confirmationConfirmed    = "Confirmed"
	confirmationReverting    = "Reverting"
	confirmationReverted     = "Reverted"
	confirmationRevertFailed = "RevertFailed"
)

// The Events of a revert that reached every node, and of one that did not.
const (
	revertedOnNodesReason = "RevertedOnNodes"
	revertFailedReason    = "RevertFailed"
)

// The Events of a change whose rollout ended before every node has it, or
// waits for Cilium with some nodes done.
const (
	rolloutStoppedReason = "RolloutStopped"
	rolloutWaitsReason   = "RolloutWaits"
)

// networkRepairTimeout is the least time a rollout that stopped is left before
// its change is undone: a node that could not move the API VIP is checked
// again within it (vipRetry, vipReadyTimeout).
const networkRepairTimeout = 15 * time.Minute

// The bounds of the confirm-timeout annotation.
const (
	confirmTimeoutMin = 30 * time.Second
	confirmTimeoutMax = 30 * time.Minute
)

// confirmInput is a bridge or a network as the confirmation sees it.
type confirmInput struct {
	generation  int64
	annotations map[string]string
	// everConfirmed: the object has a last confirmed spec; sameAsConfirmed:
	// its spec is that one.
	everConfirmed, sameAsConfirmed bool
	// status is the object's status.confirmation.
	status *k4allv1alpha1.NetworkConfirmation
	// settled: the rollout of the spec as it is has ended, on the nodes or
	// with a failure.
	settled bool
	// reach is how far the change has come on the nodes; further: one has it
	// that never had it before (furtherNode).
	reach   changeReach
	further bool
	// waits: the change is not on the nodes, none is at work for it, and none
	// is written while something else changes a node.
	waits bool
	// onNodes: every node the object concerns has it as its spec says;
	// nodes says which do not, when some do not (the status' message).
	onNodes bool
	nodes   string
	// undo is where the undo of a change is on the nodes.
	undo undoReach
	now  time.Time
}

// confirmDecision is what the confirmation does with an object.
type confirmDecision struct {
	// status is the new status.confirmation.
	status *k4allv1alpha1.NetworkConfirmation
	// record: the spec as it is becomes the last confirmed one.
	record bool
	// dropTimeout: the confirm-timeout annotation goes.
	dropTimeout bool
	// revert: the last confirmed spec is written back; remove: the object,
	// never confirmed, is deleted.
	revert, remove bool
	// requeue: look again after it (the deadline).
	requeue time.Duration
	// reason and note are the Event of a transition; "" for none.
	reason, note string
}

// confirmTimeoutError says why an object's confirm-timeout annotation is
// not a duration, "" when it is one or there is none. Such a change fails
// closed: it is not confirmed and not rolled out (the plan fails the
// object, and the nodes keep what they have), until the annotation is
// corrected or removed.
func confirmTimeoutError(annotations map[string]string) string {
	text, asked := annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation]
	if _, err := time.ParseDuration(text); !asked || err == nil {
		return ""
	}
	return fmt.Sprintf("the confirm timeout %q is not a duration like 2m: the change is not rolled out; "+
		"correct or remove the annotation %s", text, k4allv1alpha1.NetworkConfirmTimeoutAnnotation)
}

// decideConfirmation is the confirmation's step for an object.
func decideConfirmation(in confirmInput) confirmDecision {
	return decideChange(in).followRevert(in)
}

// decideChange is the confirmation's step for the object's change.
func decideChange(in confirmInput) confirmDecision {
	d := confirmDecision{status: in.status.DeepCopy()}
	text, asked := in.annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation]
	timeout, err := time.ParseDuration(text)
	confirmed := acceptsNodes(in.annotations, in.generation)

	switch {
	case !asked:
		// A change without a timeout is confirmed at once.
		return d.confirm(in, asked)
	case err != nil:
		// Not a duration: nothing is confirmed, and the annotation stays.
		// A deadline that started with a valid timeout still counts.
		if d.waitingWithDeadline(in.generation) {
			return d.countDown(in, 0)
		}
		return d
	case confirmed:
		return d.confirm(in, asked)
	case in.everConfirmed && in.sameAsConfirmed:
		// Nothing changed since the last confirmation: a timeout left
		// behind.
		d.dropTimeout = true
		return d
	}
	timeout = min(max(timeout, confirmTimeoutMin), confirmTimeoutMax)

	current := in.status != nil && in.status.Generation == in.generation
	switch {
	case current && (in.status.State == confirmationReverting || in.status.State == confirmationReverted):
		// The revert was decided, and its write did not happen: again.
		d = d.undo(in, timeout)
		d.reason, d.note = "", ""
		return d
	case in.waits && (in.status == nil || in.status.State == confirmationConfirmed || in.status.State == confirmationReverted ||
		in.status.State == confirmationRevertFailed):
		// No node gets the change before the rollout goes on, and the
		// confirmation begins then. One that goes on already stays.
		return d
	case !current || in.status.State != confirmationWaiting:
		d.status = &k4allv1alpha1.NetworkConfirmation{Generation: in.generation, State: confirmationWaiting,
			Message: "the change is going to the nodes; the time to confirm it starts when it is there"}
	}
	return d.follow(in, timeout)
}

// follow sets the deadline of a change that waits by where its rollout is, and
// undoes the change once it passed.
func (d confirmDecision) follow(in confirmInput, timeout time.Duration) confirmDecision {
	c := d.status
	if c.StoppedAt != nil && in.further {
		c.StoppedAt, c.Deadline = nil, nil
	}
	for _, name := range in.reach.on {
		if !slices.Contains(c.DoneNodes, name) {
			c.DoneNodes = append(c.DoneNodes, name)
		}
	}
	slices.Sort(c.DoneNodes)
	switch {
	case c.Deadline != nil && c.StoppedAt == nil:
		// It was on every node: the time to confirm it runs.
	case in.settled && in.reach.there:
		deadline := metav1.NewTime(in.now.Add(timeout))
		c.StoppedAt, c.Deadline = nil, &deadline
		c.Message = fmt.Sprintf("confirm the change within %s, or it is undone", timeout)
		where := "is on the nodes"
		if len(in.reach.away) > 0 {
			where = fmt.Sprintf("is on %d of %d nodes, and on the others once they are back (%s)", in.reach.has, in.reach.of, strings.Join(in.reach.away, ", "))
		}
		d.reason = "WaitingForConfirmation"
		d.note = fmt.Sprintf("the change (generation %d) %s: confirm it before %s, or it is undone", in.generation, where, rfc3339(deadline.Time))
	case in.settled || (in.reach.waits && in.reach.has > 0):
		first := c.StoppedAt == nil
		if first {
			now := metav1.NewTime(in.now)
			c.StoppedAt = &now
		}
		deadline := metav1.NewTime(c.StoppedAt.Add(repairTime(timeout)))
		c.Deadline = &deadline
		until := fmt.Sprintf("unless the rollout goes on, or the change is confirmed, it is undone at %s", rfc3339(deadline.Time))
		c.Message = fmt.Sprintf("the change %s: %s", in.reach.stopped, until)
		if first {
			d.reason = rolloutStoppedReason
			if !in.settled {
				d.reason = rolloutWaitsReason
			}
			d.note = fmt.Sprintf("the change (generation %d) %s: %s", in.generation, in.reach.stopped, until)
		}
	case c.StoppedAt != nil:
		c.Deadline = nil
		undone := "at once"
		if at := c.StoppedAt.Add(repairTime(timeout)); at.After(in.now) {
			undone = "at " + rfc3339(at)
		}
		c.Message = fmt.Sprintf("the rollout goes on, and the time to confirm the change starts when it is on every node: "+
			"if it stops again before one more node has the change, that is undone %s", undone)
		return d
	default:
		return d
	}
	return d.countDown(in, timeout)
}

// furtherNode tells whether a node has the change of c now that never had it
// before. A node that has the change says Applying again, and then Ready,
// when something else of its network is written, such as the removal of
// another network: that is no step forward, and gives the repair no more time
// (k4all-operator#200). c of an operator before that has no DoneNodes: the
// nodes that had the change in the last status (was) are taken for them.
func furtherNode(c *k4allv1alpha1.NetworkConfirmation, now, was changeReach) bool {
	if c == nil {
		return false
	}
	had := c.DoneNodes
	if len(had) == 0 {
		had = was.on
	}
	return slices.ContainsFunc(now.on, func(name string) bool { return !slices.Contains(had, name) })
}

// repairTime is how long a rollout that stopped is left.
func repairTime(timeout time.Duration) time.Duration { return max(timeout, networkRepairTimeout) }

func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// confirm keeps the spec as it is: it becomes the last confirmed one.
func (d confirmDecision) confirm(in confirmInput, asked bool) confirmDecision {
	d.record = !in.sameAsConfirmed
	d.dropTimeout = asked
	// A spec the operator put back stays Reverting, then Reverted or
	// RevertFailed: that is what happened last, and the write made a new
	// generation. A new change, confirmed, ends it.
	if d.status != nil && (d.status.State == confirmationWaiting || (undoing(d.status) && d.record)) {
		d.status = &k4allv1alpha1.NetworkConfirmation{Generation: in.generation, State: confirmationConfirmed}
	}
	return d
}

// followRevert follows a spec put back to the nodes: Reverting says which
// nodes do not have it yet, and it is Reverted once they all have it.
func (d confirmDecision) followRevert(in confirmInput) confirmDecision {
	if !undoing(d.status) || d.revert || d.remove || !in.sameAsConfirmed {
		return d
	}
	if !in.onNodes {
		return d.undoState(in, "not on every node yet: ")
	}
	base, _, _ := strings.Cut(d.status.Message, "; ")
	status := d.status.DeepCopy()
	status.State = confirmationReverted
	status.Message = base + "; the nodes have the last confirmed configuration again"
	d.reason = revertedOnNodesReason
	d.note = fmt.Sprintf("the nodes have the configuration of before the change (generation %d) again", status.Generation)
	d.status = status
	return d
}

// undoing tells whether c is of a change that was undone, and that some nodes
// may still have.
func undoing(c *k4allv1alpha1.NetworkConfirmation) bool {
	return c != nil && (c.State == confirmationReverting || c.State == confirmationRevertFailed)
}

// undoReach is where the undo of a change is on the nodes.
type undoReach struct {
	// failed: a node could not be taken back, and none is at work.
	failed bool
	// refused: the API server refuses the write that takes a node back.
	refused bool
	// working: a node is at work.
	working bool
	// deleted: the undo is the removal of a new object.
	deleted bool
}

// acceptsNodes tells whether the annotation confirmed-generation names the
// generation an object has now. When its undo failed, a person accepts the
// nodes as they are with it, and an upgrade goes on.
func acceptsNodes(annotations map[string]string, generation int64) bool {
	return annotations[k4allv1alpha1.NetworkConfirmedGenerationAnnotation] == strconv.FormatInt(generation, 10)
}

// undoState says where the undo of a change is that some nodes may still have:
// Reverting, with the nodes that are left, after the words left; or
// RevertFailed once a node could not be taken back, until one is at work
// again. A write the API server refuses is tried again and again, and may be
// taken in a moment: that is a failure after the time that an apply has.
func (d confirmDecision) undoState(in confirmInput, left string) confirmDecision {
	was, u := d.status, in.undo
	if u.refused && was.State == confirmationReverting && was.Deadline != nil {
		if wait := was.Deadline.Add(networkApplyTimeout).Sub(in.now); wait > 0 {
			u.refused, d.requeue = false, wait
		}
	}
	base, _, _ := strings.Cut(was.Message, "; ")
	d.status = was.DeepCopy()
	if !u.failed && !u.refused && (was.State == confirmationReverting || u.working) {
		d.status.State = confirmationReverting
		if in.nodes != "" {
			d.status.Message = base + "; " + left + in.nodes
		}
		return d
	}
	d.status.State = confirmationRevertFailed
	d.status.Message = base + "; the undo failed: " + in.nodes + ". " + wayOut(in, u)
	if was.State != confirmationRevertFailed {
		d.reason = revertFailedReason
		d.note = fmt.Sprintf("the undo of the change (generation %d) failed: %s. %s", was.Generation, in.nodes, wayOut(in, u))
	}
	return d
}

// wayOut is how a person goes on after an undo that failed.
func wayOut(in confirmInput, u undoReach) string {
	accept := fmt.Sprintf("accept the nodes as they are with the annotation %s=%d", k4allv1alpha1.NetworkConfirmedGenerationAnnotation, in.generation)
	switch {
	case u.refused:
		return "k4all tries again by itself until the API server takes the write, and an upgrade waits until then"
	case acceptsNodes(in.annotations, in.generation):
		return "A person accepted the nodes as they are, and no upgrade waits for it"
	case u.deleted:
		return "An upgrade waits for a person: remove it from the node, and the object goes, or " + accept
	}
	return "An upgrade waits for a person: repair the node and change the spec, and the node is written again, or " + accept
}

// waitingWithDeadline tells whether the change of generation waits for its
// confirmation and its deadline started.
func (d confirmDecision) waitingWithDeadline(generation int64) bool {
	return d.status != nil && d.status.Generation == generation && d.status.State == confirmationWaiting &&
		d.status.Deadline != nil
}

// countDown waits for the deadline, and undoes the change once it passed.
// timeout is the confirm timeout, 0 when the annotation no longer says.
func (d confirmDecision) countDown(in confirmInput, timeout time.Duration) confirmDecision {
	if left := d.status.Deadline.Sub(in.now); left > 0 {
		d.requeue = left
		return d
	}
	return d.undo(in, timeout)
}

// undo undoes a change nobody confirmed: the last confirmed spec goes
// back, or an object never confirmed is deleted.
func (d confirmDecision) undo(in confirmInput, timeout time.Duration) confirmDecision {
	change, within := fmt.Sprintf("the change (generation %d)", in.generation), "before its deadline"
	if !in.everConfirmed {
		change = "the new object"
	}
	if timeout > 0 {
		within = "within " + timeout.String()
	}
	why := fmt.Sprintf("%s was not confirmed %s", change, within)
	if d.status.StoppedAt != nil {
		why = fmt.Sprintf("the rollout of %s stopped, and did not go on within %s", change, repairTime(timeout))
		if in.reach.of > 0 {
			why += fmt.Sprintf(" (it was on %d of %d nodes)", in.reach.has, in.reach.of)
		}
	}
	d.dropTimeout = true
	d.reason = confirmationReverted
	if in.everConfirmed {
		d.revert = true
		d.note = why + ": the spec was put back as last confirmed"
	} else {
		d.remove = true
		d.note = why + ": it was deleted"
	}
	d.status = &k4allv1alpha1.NetworkConfirmation{Generation: in.generation, State: confirmationReverting,
		Deadline: d.status.Deadline, StoppedAt: d.status.StoppedAt, Message: d.note}
	return d
}
