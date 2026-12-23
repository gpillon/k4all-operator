package controller

import (
	"fmt"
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

// The states of a NetworkConfirmation. A revert is Reverting from the
// moment the spec is put back until every node has the last confirmed
// configuration again: only then is it Reverted.
const (
	confirmationWaiting   = "Waiting"
	confirmationConfirmed = "Confirmed"
	confirmationReverting = "Reverting"
	confirmationReverted  = "Reverted"
)

// The Event of a revert that reached every node.
const revertedOnNodesReason = "RevertedOnNodes"

// The Event of a change whose rollout ended before every node has it.
const rolloutStoppedReason = "RolloutStopped"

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
	// reach is how far the change has come on the nodes.
	reach changeReach
	// onNodes: every node the object concerns has it as its spec says;
	// nodes says which do not, when some do not (the status' message).
	onNodes bool
	nodes   string
	now     time.Time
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
	confirmed := in.annotations[k4allv1alpha1.NetworkConfirmedGenerationAnnotation] == strconv.FormatInt(in.generation, 10)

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
	case !current || in.status.State != confirmationWaiting:
		d.status = &k4allv1alpha1.NetworkConfirmation{Generation: in.generation, State: confirmationWaiting,
			Message: "the change is going to the nodes; the time to confirm it starts when it is there"}
	}
	if d.status.Deadline == nil {
		if !in.settled {
			return d
		}
		deadline := metav1.NewTime(in.now.Add(timeout))
		d.status.Deadline = &deadline
		d.status.Message = fmt.Sprintf("confirm the change within %s, or it is undone", timeout)
		where := "is on the nodes"
		d.reason = "WaitingForConfirmation"
		switch {
		case !in.reach.there:
			where, d.reason = in.reach.stopped, rolloutStoppedReason
		case len(in.reach.away) > 0:
			where = fmt.Sprintf("is on %d of %d nodes, and on the others once they are back (%s)", in.reach.has, in.reach.of, strings.Join(in.reach.away, ", "))
		}
		d.note = fmt.Sprintf("the change (generation %d) %s: confirm it before %s, or it is undone",
			in.generation, where, deadline.UTC().Format(time.RFC3339))
	}
	return d.countDown(in, timeout)
}

// confirm keeps the spec as it is: it becomes the last confirmed one.
func (d confirmDecision) confirm(in confirmInput, asked bool) confirmDecision {
	d.record = !in.sameAsConfirmed
	d.dropTimeout = asked
	// A spec the operator put back stays Reverting, then Reverted: that is
	// what happened last, and the write made a new generation. A new
	// change, confirmed, ends it.
	if d.status != nil && (d.status.State == confirmationWaiting || (d.status.State == confirmationReverting && d.record)) {
		d.status = &k4allv1alpha1.NetworkConfirmation{Generation: in.generation, State: confirmationConfirmed}
	}
	return d
}

// followRevert follows a spec put back to the nodes: Reverting says which
// nodes do not have it yet, and it is Reverted once they all have it.
func (d confirmDecision) followRevert(in confirmInput) confirmDecision {
	if d.status == nil || d.status.State != confirmationReverting || d.revert || d.remove || !in.sameAsConfirmed {
		return d
	}
	base, _, _ := strings.Cut(d.status.Message, "; ")
	status := d.status.DeepCopy()
	switch {
	case in.onNodes:
		status.State = confirmationReverted
		status.Message = base + "; the nodes have the last confirmed configuration again"
		d.reason = revertedOnNodesReason
		d.note = fmt.Sprintf("the nodes have the configuration of before the change (generation %d) again", status.Generation)
	case in.nodes != "":
		status.Message = base + "; not on every node yet: " + in.nodes
	}
	d.status = status
	return d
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
	within := "before its deadline"
	if timeout > 0 {
		within = "within " + timeout.String()
	}
	d.dropTimeout = true
	d.reason = confirmationReverted
	if in.everConfirmed {
		d.revert = true
		d.note = fmt.Sprintf("the change (generation %d) was not confirmed %s: the spec was put back as last confirmed",
			in.generation, within)
	} else {
		d.remove = true
		d.note = fmt.Sprintf("the new object was not confirmed %s: it was deleted", within)
	}
	d.status = &k4allv1alpha1.NetworkConfirmation{Generation: in.generation, State: confirmationReverting,
		Deadline: deadlineOf(in.status), Message: d.note}
	return d
}

// deadlineOf is the deadline of a confirmation, nil when it has none.
func deadlineOf(c *k4allv1alpha1.NetworkConfirmation) *metav1.Time {
	if c == nil {
		return nil
	}
	return c.Deadline
}
