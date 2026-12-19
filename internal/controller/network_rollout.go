package controller

import (
	"fmt"
	"sort"
	"strings"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The rollout of the nodes' NNCPs: one node at a time, workers first, then
// the control planes, the bootstrap node last, so a change that cuts a node
// off cuts off the least needed one. The first failure stops it: the other
// nodes keep what they have, and the failed hash is not tried again until
// the bridges or the networks change. nmstate puts a failed node back by
// itself (its checkpoint).

// The state of a node's NNCP, as its enactment says.
const (
	// nncpNone: the node has no NNCP of k4all.
	nncpNone = ""
	// nncpProgressing: nmstate has not finished (or not started) the
	// NNCP as it is now.
	nncpProgressing = "Progressing"
	nncpAvailable   = "Available"
	nncpFailing     = "Failing"
)

// rolloutNode is a node as the rollout sees it.
type rolloutNode struct {
	name string
	// kind is worker, control or bootstrap.
	kind string
	// waiting: the node has no plan yet (nmstate has not reported it); the
	// rollout passes it by.
	waiting bool
	// wantHash names what the node should have; wanted is false when its
	// NNCP would say nothing: no interface to make, none left to remove.
	wantHash string
	wanted   bool
	// The node's NNCP: the hash it was written for, and how its apply went.
	nncpHash string
	nncp     string
	// message is nmstate's, for an apply that failed.
	message string
}

// The steps of a node in the rollout.
const (
	// rolloutDone: the node has what it should.
	rolloutDone = "Done"
	// rolloutApplying: nmstate works on the node's NNCP.
	rolloutApplying = "Applying"
	// rolloutPending: the node's turn has not come.
	rolloutPending = "Pending"
	// rolloutFailed: nmstate failed the node's NNCP, and put the node back.
	rolloutFailed = "Failed"
	// rolloutWaiting: the node has no plan yet.
	rolloutWaiting = "Waiting"
)

// rolloutDecision is the rollout's next step.
type rolloutDecision struct {
	// apply names the node whose NNCP is written now; "" for none.
	apply string
	// remove are the nodes whose NNCP goes: it has nothing left to say.
	// Deleting a policy leaves the node as it is.
	remove []string
	// nodes is each node's step, and why a pending node waits.
	nodes map[string]rolloutStep
	// held says what holds the whole rollout, when something does.
	held string
}

// rolloutStep is a node's step in the rollout.
type rolloutStep struct {
	step    string
	message string
	// ended: the node waits behind a failure. The rollout is over for it
	// until the bridges or the networks change.
	ended bool
}

// rolloutRank orders the node kinds: the node that is needed least first.
func rolloutRank(kind string) int {
	switch kind {
	case "worker":
		return 0
	case "control":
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

// decideRollout is the rollout's next step. busy, when not empty, says
// what else changes a node now (an upgrade, a node-settings step): no NNCP
// is written meanwhile.
func decideRollout(nodes []rolloutNode, busy string) rolloutDecision {
	d := rolloutDecision{nodes: map[string]rolloutStep{}}
	ordered := rolloutOrder(nodes)

	// A node nmstate is working on is waited for, wherever it is in the
	// order: never two nodes at once.
	inProgress := ""
	for _, n := range ordered {
		if n.nncp == nncpProgressing {
			inProgress = n.name
			break
		}
	}
	stopped := "" // why the nodes after this one wait
	failed := false
	for _, n := range ordered {
		upToDate := n.nncpHash == n.wantHash && n.nncp != nncpNone
		switch {
		case n.waiting:
			d.nodes[n.name] = rolloutStep{step: rolloutWaiting}
		case n.nncp == nncpNone && !n.wanted:
			d.nodes[n.name] = rolloutStep{step: rolloutDone}
		case n.nncp == nncpProgressing:
			d.nodes[n.name] = rolloutStep{step: rolloutApplying}
			if stopped == "" {
				stopped = fmt.Sprintf("waits for node %s", n.name)
			}
		case !n.wanted:
			// Nothing to make and nothing left to remove: the NNCP goes.
			d.nodes[n.name] = rolloutStep{step: rolloutDone}
			d.remove = append(d.remove, n.name)
		case upToDate && n.nncp == nncpAvailable:
			d.nodes[n.name] = rolloutStep{step: rolloutDone}
		case upToDate && n.nncp == nncpFailing:
			d.nodes[n.name] = rolloutStep{step: rolloutFailed, message: n.message}
			if stopped == "" {
				stopped = fmt.Sprintf("the rollout stopped at node %s, where the change failed", n.name)
				failed = true
			}
		case stopped != "":
			d.nodes[n.name] = rolloutStep{step: rolloutPending, message: stopped, ended: failed}
		case inProgress != "":
			d.nodes[n.name] = rolloutStep{step: rolloutPending, message: fmt.Sprintf("waits for node %s", inProgress)}
		case busy != "":
			d.held = busy
			d.nodes[n.name] = rolloutStep{step: rolloutPending, message: "waits: " + busy}
			stopped = "waits: " + busy
		default:
			d.apply = n.name
			d.nodes[n.name] = rolloutStep{step: rolloutApplying}
			stopped = fmt.Sprintf("waits for node %s", n.name)
		}
	}
	return d
}

// nmstateMessageMax is how much of nmstate's failure text a status keeps:
// nmstate reports its whole log.
const nmstateMessageMax = 700

// nmstateFailure is nmstate's message of a failed apply, cut to what tells
// the cause: its first line, and the end, where the error is.
func nmstateFailure(message string) string {
	message = strings.TrimSpace(message)
	if len(message) <= nmstateMessageMax {
		return message
	}
	first, _, _ := strings.Cut(message, "\n")
	if len(first) > 200 {
		first = first[:200]
	}
	tail := message[len(message)-(nmstateMessageMax-len(first)-5):]
	return first + " ... " + strings.TrimSpace(tail)
}

// rolledBack tells whether nmstate's failure says it rolled the node back
// after its checks failed (the gateway, DNS, the API server, the node's
// readiness): the change applied, and cut something off.
func rolledBack(message string) bool {
	lower := strings.ToLower(message)
	return strings.Contains(lower, "rolling back") || strings.Contains(lower, "rollback")
}

// failedPhase is the phase of what failed on a node with nmstate's message.
func failedPhase(message string) string {
	if rolledBack(message) {
		return k4allv1alpha1.NetworkPhaseRolledBack
	}
	return k4allv1alpha1.NetworkPhaseFailed
}

// networkPhaseOf is the phase of a bridge or of a network from its nodes':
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
	for _, phase := range []string{k4allv1alpha1.NetworkPhaseFailed, k4allv1alpha1.NetworkPhaseRolledBack,
		k4allv1alpha1.NetworkPhaseApplying, k4allv1alpha1.NetworkPhasePending} {
		if has(phase) {
			return phase
		}
	}
	return k4allv1alpha1.NetworkPhaseReady
}
