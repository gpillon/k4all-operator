package controller

import (
	"fmt"
	"regexp"
	"strings"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// What nmstate says of an apply that failed is its whole log, or the whole
// network of the node: thousands of characters, with the cause somewhere in
// them. The status says the cause first, in words, and then nmstate's own
// (k4all-operator#210, #222). The texts are those of kubernetes-nmstate
// v0.87.3 (pkg/client, pkg/probe) and of nmstate 2.2.

const (
	// nmstateMessageMax is how much of nmstate's failure text a status keeps.
	nmstateMessageMax = 700
	// nmstateValueMax is the same for a value that a check compared.
	nmstateValueMax = 120
	// nmstateTries is how many times nmstate applies an NNCP that fails.
	nmstateTries = 5
)

var (
	// The first probe that failed after the change ("runnig" in nmstate).
	nmstateProbe = regexp.MustCompile(`failed run\w+ probe '([^']+)'`)
	// A value that the node does not have after the change.
	nmstateVerification = regexp.MustCompile(`(?s)Verification failure: (\S+) desire '(.*?)', current '(.*)'`)
	// An internal interface that nmstate removed and still finds.
	nmstateStillFound = regexp.MustCompile(`Absent/Down interface \S+/` + nmstateOVSInterface + ` still found`)
	// The command and its exit code, after nmstate's last error.
	nmstateCommand = regexp.MustCompile(`(?s)\s*:\s*failed to execute nmstatectl.*$`)
)

// probeFailures says what it means that a probe of nmstate got no good answer
// in its time.
var probeFailures = map[string]string{
	"ping":           "the node did not reach its default gateway",
	"dns":            "the node could not resolve names (DNS)",
	"api-server":     "the node did not reach the API server",
	"node-readiness": "the node did not get Ready",
}

// What nmstate did about the change that failed. A status whose message says
// oldNetwork has the phase RolledBack, any other one Failed.
const (
	oldNetwork     = "nmstate rolled the node back to the network it had"
	noOldNetwork   = "nmstate could not roll the node back: look at the node's network"
	mayBeOld       = "nmstate began to roll the node back, and did not see the end of it: look at the node's network"
	noChange       = "Nothing was changed on the node"
	probeAfterThat = "A probe failed after that too: look at the node's network"
)

// nmstateFailure says why nmstate's apply failed, from its message, and
// whether the node has its old network again.
func nmstateFailure(message string) string {
	message = strings.TrimSpace(message)
	// What comes after this is of the probes that ran once more.
	message, _, again := strings.Cut(message, "failed running probes after rollback")
	// nmstate rolls back by itself when an apply fails, and
	// kubernetes-nmstate asks for it when a probe fails: each says when that
	// gave an error, next to the words of one that was tried.
	lower := strings.ToLower(message)
	end := ""
	switch {
	case strings.Contains(lower, "failure generating desiredstate"):
		// Before any apply. The error of that step has the words of a
		// rollback that failed (nmstatectl.Policy).
		end = ". " + noChange
	case strings.Contains(lower, "failed calling nmstatectl rollback"), strings.Contains(lower, "checkpoint_rollback() failed"):
		end = ". " + noOldNetwork
	case strings.Contains(lower, "timeout on waiting rollback"):
		end = ". " + mayBeOld
	case strings.Contains(lower, "rolling back"), strings.Contains(lower, "rollback"):
		end = ". " + oldNetwork
	}
	if again {
		end += ". " + probeAfterThat
	}
	if probe := nmstateProbe.FindStringSubmatch(message); probe != nil {
		why, known := probeFailures[probe[1]]
		if !known {
			why = "a check of the node failed"
		}
		if strings.Contains(lower, "failed retrieving ") {
			// The probe got an error on its way, and ended at once.
			why = "a check of the node could not be made"
		}
		return fmt.Sprintf("after the change %s (nmstate's probe %q)", why, probe[1]) + end
	}
	if strings.Contains(lower, "failed to retrieve currentstate at runprobes") {
		return "after the change nmstate could not read the node's network" + end
	}
	i := strings.LastIndex(message, "NmstateError: ")
	if i < 0 {
		return cutMiddle(message) + end
	}
	cause := nmstateCommand.ReplaceAllString(message[i+len("NmstateError: "):], "")
	if v := nmstateVerification.FindStringSubmatch(cause); v != nil {
		return fmt.Sprintf("the node did not take %s: it should be %s, and it is %s", v[1], cutValue(v[2]), cutValue(v[3])) + end
	}
	doing := "apply"
	switch {
	case strings.HasSuffix(end, noChange):
		doing = "use"
	case strings.Contains(message, "failed to execute nmstatectl commit"):
		doing = "keep"
	}
	return "nmstate could not " + doing + " the change: " + cutMiddle(cause) + end
}

// leftoverFound tells whether nmstate failed because it still finds an
// internal interface that it removed (networkState.leftover). message is
// nmstateFailure's.
func leftoverFound(message string) bool { return nmstateStillFound.MatchString(message) }

// cutValue is a value in a message, "nothing" for an empty one.
func cutValue(value string) string {
	switch value = strings.TrimSpace(value); value {
	case "", "null", "[]", "{}", `""`:
		return "nothing"
	}
	if len(value) > nmstateValueMax {
		value = strings.ToValidUTF8(value[:nmstateValueMax], "") + "..."
	}
	return value
}

// cutMiddle is a message whose cause is not known, cut to what may tell it:
// its first line, and the end.
func cutMiddle(message string) string {
	if len(message) <= nmstateMessageMax {
		return message
	}
	first, _, _ := strings.Cut(message, "\n")
	if len(first) > 200 {
		first = first[:200]
	}
	tail := message[len(message)-(nmstateMessageMax-len(first)-5):]
	return strings.ToValidUTF8(first+" ... "+strings.TrimSpace(tail), "")
}

// failedPhase is the phase of what failed on a node with nmstateFailure's
// message: RolledBack when the change applied, or a part of it, and the node
// has its old network again.
func failedPhase(message string) string {
	if strings.Contains(message, oldNetwork) {
		return k4allv1alpha1.NetworkPhaseRolledBack
	}
	return k4allv1alpha1.NetworkPhaseFailed
}

// retriesMessage is said while nmstate goes on trying: failed of its tries
// failed (0: it does not say how many). nmstate gives the reason after the
// last one only. An upgrade that waits repeats the first sentence.
//
// The advice at its end is for who made the change: what goes, or goes back,
// is said without it (withoutAdvice).
func retriesMessage(failed int64) string {
	return fmt.Sprintf("%d of %d tries of nmstate failed, and it tries again by itself. "+
		"After the last one it gives the reason, and the node keeps the network it had; that can take a quarter of an hour"+
		takeBackAdvice, max(failed, 1), nmstateTries)
}

const takeBackAdvice = ". To end it sooner, take the change back"

// withoutAdvice is a step's message where no change can be taken back: of a
// removal, of an undo, and of what does not change.
func withoutAdvice(message string) string { return strings.TrimSuffix(message, takeBackAdvice) }
