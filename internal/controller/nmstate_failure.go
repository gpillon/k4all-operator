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
	nmstateVerification = regexp.MustCompile(`(?s)Verification failure: (\S+) desire '(.*?)', current '(.*?)'(?:\s|$)`)
	// The command and its exit code, after nmstate's last error.
	nmstateCommand = regexp.MustCompile(`(?s)\s*:\s*failed to execute nmstatectl.*$`)
)

// probeFailures says what a failed probe of nmstate means.
var probeFailures = map[string]string{
	"ping":           "the node did not reach its default gateway",
	"dns":            "the node could not resolve names (DNS)",
	"api-server":     "the node did not reach the API server",
	"node-readiness": "the node did not get Ready",
}

// nmstateFailure says why nmstate's apply failed, from its message.
func nmstateFailure(message string) string {
	message = strings.TrimSpace(message)
	if probe := nmstateProbe.FindStringSubmatch(message); probe != nil {
		why, known := probeFailures[probe[1]]
		if !known {
			why = "a check of the node failed"
		}
		text := fmt.Sprintf("after the change %s, so nmstate rolled the node back to the network it had (its probe %q)", why, probe[1])
		switch {
		case strings.Contains(message, "failed running probes after rollback"):
			text += ". A probe failed after that too: look at the node's network"
		case strings.Contains(message, "failed to execute nmstatectl"):
			text += ". The rollback gave an error: look at the node's network"
		}
		return text
	}
	i := strings.LastIndex(message, "NmstateError: ")
	if i < 0 {
		return cutMiddle(message)
	}
	cause := nmstateCommand.ReplaceAllString(message[i+len("NmstateError: "):], "")
	if v := nmstateVerification.FindStringSubmatch(cause); v != nil {
		cause = fmt.Sprintf("the node did not take %s: it should be %s, and it is %s", v[1], cutValue(v[2]), cutValue(v[3]))
	} else {
		cause = "nmstate could not apply the change: " + cutMiddle(cause)
	}
	if rolledBack(message[:i]) {
		cause += ". nmstate rolled the node back to the network it had"
	}
	return cause
}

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

// rolledBack tells whether nmstate's failure, or nmstateFailure's words for
// it, say that the node was rolled back after the checks failed (the
// gateway, DNS, the API server, the node's readiness): the change applied,
// and cut something off.
func rolledBack(message string) bool {
	lower := strings.ToLower(message)
	for _, words := range []string{"rolling back", "rollback", "rolled the node back"} {
		if strings.Contains(lower, words) {
			return true
		}
	}
	return false
}

// failedPhase is the phase of what failed on a node with nmstate's message.
func failedPhase(message string) string {
	if rolledBack(message) {
		return k4allv1alpha1.NetworkPhaseRolledBack
	}
	return k4allv1alpha1.NetworkPhaseFailed
}

// retriesMessage is said while nmstate goes on trying: failed of its tries
// failed (0: it does not say how many). nmstate gives the reason after the
// last one only.
func retriesMessage(failed int64) string {
	return fmt.Sprintf("nmstate could not apply this node's configuration (%d of %d tries failed) and tries again by itself. "+
		"After the last try it gives the reason, and the node keeps the network it had; that can take a quarter of an hour. "+
		"To end it sooner, take the change back", max(failed, 1), nmstateTries)
}
