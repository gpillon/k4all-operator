package drain

import (
	"sort"
	"strings"
)

// NotCordoned ends the message of a node held before its cordon.
const NotCordoned = "; the node is not cordoned"

// HeldMessage says why a node is not cordoned. The budgets that never allow a
// disruption (blockers) and the pods that declare no controller (bare) keep
// BlockedMessage's words, which the k4all addon 0.2.1 parses
// (wording_contract_test.go). The messages of the other findings that hold
// the node (others) come first, joined with "; "; they never contain the
// phrases the addon looks for. With only others, they end with NotCordoned.
// "" when nothing holds the node.
func HeldMessage(blockers []Blocker, bare []string, others []string) string {
	blockers = append([]Blocker(nil), blockers...)
	sort.SliceStable(blockers, func(i, j int) bool {
		return blockers[i].PDB+" "+blockers[i].Pod < blockers[j].PDB+" "+blockers[j].Pod
	})
	bare = append([]string(nil), bare...)
	sort.Strings(bare)
	parts := make([]string, 0, len(others)+1)
	for _, m := range others {
		parts = append(parts, plain(m))
	}
	if budgets := BlockedMessage(blockers, bare); budgets != "" {
		parts = append(parts, budgets)
		return strings.Join(parts, "; ")
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "; ") + NotCordoned
}

// addonPhrases are what the k4all addon 0.2.1 looks for in a drain message,
// with what a message of another finding says instead.
var addonPhrases = strings.NewReplacer(
	"cannot be drained: ", "cannot be drained, ",
	"declare no controller: ", "declare no controller, ",
	NotCordoned, ", the node is not cordoned",
)

// plain is m without the phrases of BlockedMessage and Drain the addon
// parses: a rule's message is free text.
func plain(m string) string {
	return addonPhrases.Replace(m)
}

// Refusal is an eviction the API server refused for now (429): a
// PodDisruptionBudget, or a webhook that denies it (KubeVirt's).
type Refusal struct {
	// The pod, namespace/name.
	Pod string
	// The answer's HTTP code and message: the budget's cause when the API
	// server names one ("The disruption budget X needs ..."), else the
	// error's message.
	Code    int32
	Message string
	// The budget the API server named, namespace/name; "" for a webhook.
	PDB string
	// Why, as the drain's message says it (Causes).
	Why string
}

// Causes are the refusals' reasons, each once, in order: what the drain's
// message appends.
func Causes(refused []Refusal) []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range refused {
		if !seen[r.Why] {
			seen[r.Why] = true
			out = append(out, r.Why)
		}
	}
	return out
}
