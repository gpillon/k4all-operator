package controller

import (
	"fmt"
	"strconv"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// Confirm or revert: a change to a bridge or to a network made with the
// confirm-timeout annotation must be confirmed once it is on the nodes, or
// the operator puts the spec back as it was when last confirmed. It is for
// the change that nmstate's own checks let through and that still cuts the
// admin off: nobody is left to confirm it.

// The states of a NetworkConfirmation.
const (
	confirmationWaiting   = "Waiting"
	confirmationConfirmed = "Confirmed"
	confirmationReverted  = "Reverted"
)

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

// decideConfirmation is the confirmation's step for an object.
func decideConfirmation(in confirmInput) confirmDecision {
	d := confirmDecision{status: in.status.DeepCopy()}
	text, asked := in.annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation]
	timeout, err := time.ParseDuration(text)
	confirmed := in.annotations[k4allv1alpha1.NetworkConfirmedGenerationAnnotation] == strconv.FormatInt(in.generation, 10)

	confirm := func(message string) confirmDecision {
		d.record = !in.sameAsConfirmed
		d.dropTimeout = asked
		// A spec the operator put back stays Reverted: that is what
		// happened last, and the write made a new generation.
		if d.status != nil && d.status.State == confirmationWaiting {
			d.status = &k4allv1alpha1.NetworkConfirmation{Generation: in.generation, State: confirmationConfirmed, Message: message}
		}
		return d
	}
	switch {
	case !asked:
		// A change without a timeout is confirmed at once.
		return confirm("")
	case err != nil:
		return confirm(fmt.Sprintf("the confirm timeout %q is not a duration like 2m: the change was kept", text))
	case confirmed:
		return confirm("")
	case in.everConfirmed && in.sameAsConfirmed:
		// Nothing changed since the last confirmation: a timeout left
		// behind.
		d.dropTimeout = true
		return d
	}
	timeout = min(max(timeout, confirmTimeoutMin), confirmTimeoutMax)

	revert := func() confirmDecision {
		d.dropTimeout = true
		d.reason = confirmationReverted
		if in.everConfirmed {
			d.revert = true
			d.note = fmt.Sprintf("the change (generation %d) was not confirmed within %s: the spec was put back as last confirmed",
				in.generation, timeout)
		} else {
			d.remove = true
			d.note = fmt.Sprintf("the new object was not confirmed within %s: it was deleted", timeout)
		}
		d.status = &k4allv1alpha1.NetworkConfirmation{Generation: in.generation, State: confirmationReverted,
			Deadline: deadlineOf(in.status), Message: d.note}
		return d
	}
	current := in.status != nil && in.status.Generation == in.generation
	switch {
	case current && in.status.State == confirmationReverted:
		// The revert was decided, and its write did not happen: again.
		d = revert()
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
		d.reason = "WaitingForConfirmation"
		d.note = fmt.Sprintf("the change (generation %d) is on the nodes: confirm it before %s, or it is undone",
			in.generation, deadline.UTC().Format(time.RFC3339))
	}
	if left := d.status.Deadline.Sub(in.now); left > 0 {
		d.requeue = left
		return d
	}
	return revert()
}

// deadlineOf is the deadline of a confirmation, nil when it has none.
func deadlineOf(c *k4allv1alpha1.NetworkConfirmation) *metav1.Time {
	if c == nil {
		return nil
	}
	return c.Deadline
}
