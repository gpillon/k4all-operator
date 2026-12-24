package controller

import (
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

// The rollout takes workers first, then control planes, the bootstrap
// node last; by name within each.
func TestRolloutOrder(t *testing.T) {
	got := rolloutOrder([]rolloutNode{
		{name: "boot", kind: "bootstrap"}, {name: "cp2", kind: "control"}, {name: "w2", kind: "worker"},
		{name: "cp1", kind: "control"}, {name: "w1", kind: "worker"},
	})
	names := make([]string, 0, len(got))
	for _, n := range got {
		names = append(names, n.name)
	}
	if want := []string{"w1", "w2", "cp1", "cp2", "boot"}; !reflect.DeepEqual(names, want) {
		t.Errorf("order = %v, want %v", names, want)
	}
}

// The type of a node is what its host published; the labels stand in for it,
// and either is enough to make it a control plane.
func TestResolveNodeType(t *testing.T) {
	const controlPlane, worker = "node-role.kubernetes.io/control-plane", "node-role.kubernetes.io/worker"
	tests := []struct {
		name, published string
		labels          []string
		want            string
	}{
		{name: "the bootstrap node, as k4all installs it", published: "bootstrap", labels: []string{controlPlane}, want: "bootstrap"},
		{name: "a control plane that joined", published: "control", labels: []string{controlPlane}, want: "control"},
		{name: "a control plane that also has the worker label", published: "control", labels: []string{controlPlane, worker}, want: "control"},
		{name: "a control plane that registered again, without labels", published: "control", want: "control"},
		{name: "a worker", published: "worker", labels: []string{worker}, want: "worker"},
		{name: "a control plane whose host says worker", published: "worker", labels: []string{controlPlane}, want: "control"},
		{name: "nothing published, a control plane", labels: []string{controlPlane}, want: "control"},
		{name: "nothing published, both labels", labels: []string{controlPlane, worker}, want: "bootstrap"},
		{name: "nothing published, no label", want: "worker"},
	}
	for _, tt := range tests {
		n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{}, Annotations: map[string]string{}}}
		for _, l := range tt.labels {
			n.Labels[l] = ""
		}
		if tt.published != "" {
			n.Annotations[k4allv1alpha1.NodeTypeAnnotation] = tt.published
		}
		if got := resolveNodeType(n); got != tt.want {
			t.Errorf("%s: %s, want %s", tt.name, got, tt.want)
		}
	}
}

// A control plane whose VIP could not follow holds the addresses of all
// nodes, and nothing else.
func TestDecideRollout_AddressesStay(t *testing.T) {
	worker := rolloutNode{name: "w", kind: nodeTypeWorker, ready: true, wanted: true, wantHash: "new", takes: true}
	later := rolloutNode{name: "cp", kind: nodeTypeControl, ready: true, vipStays: "why"}
	other := rolloutNode{name: "z", kind: nodeTypeWorker, ready: true, wanted: true, wantHash: "new"}
	d := decideRollout([]rolloutNode{worker, later, other}, "")
	if d.apply != "z" || d.nodes["w"].reason != k4allv1alpha1.NetworkReasonStoppedByFailure || !d.nodes["w"].ended {
		t.Errorf("apply %q, the worker %+v", d.apply, d.nodes["w"])
	}
	worker.revertOnly = true
	if d := decideRollout([]rolloutNode{worker, later}, ""); d.apply != "w" {
		t.Errorf("an undoing is held: %+v", d.nodes["w"])
	}
	worker.revertOnly, later.ready = false, false
	if d := decideRollout([]rolloutNode{worker, later}, ""); d.apply != "w" {
		t.Errorf("a node that is away holds the others: %+v", d.nodes["w"])
	}
}

// A bridge that waits for the node's Cilium agent, in the node's own turn.
func TestDecideRollout_Cilium(t *testing.T) {
	const (
		waitsForCilium = k4allv1alpha1.NetworkReasonWaitsForCilium
		restarts       = k4allv1alpha1.NetworkReasonRestartsCilium
		turn           = k4allv1alpha1.NetworkReasonWaitsForTurn
		stopped        = k4allv1alpha1.NetworkReasonStoppedByFailure
	)
	node := func(name, kind string, step hooks.CiliumStep, edits ...func(n *rolloutNode)) rolloutNode {
		n := rolloutNode{name: name, kind: kind, ready: true, cilium: hooks.CiliumWait{Step: step}}
		if step != hooks.CiliumKnows {
			n.cilium.Message = "cilium of " + name
		}
		for _, edit := range edits {
			edit(&n)
		}
		return n
	}
	other := func(n *rolloutNode) { n.wanted, n.wantHash = true, "new" }
	moves := func(n *rolloutNode) { other(n); n.takes = true }
	at := func(state string) func(n *rolloutNode) {
		return func(n *rolloutNode) { other(n); n.nncpHash, n.nncpState = "new", state }
	}
	away := func(n *rolloutNode) { n.ready = false }
	agentAway := func(n *rolloutNode) { n.agentAway = true }
	agentsAway := func(n *rolloutNode) { n.agentsAway = "the agent of node w is not ready" }
	const toRestart, waits, restarting, failed = hooks.CiliumToRestart, hooks.CiliumWaits, hooks.CiliumRestarting, hooks.CiliumFailed
	tests := []struct {
		name           string
		nodes          []rolloutNode
		busy           string
		restart, apply string
		// want is the reason of each node: of its bridge that waits, or else of
		// its other changes.
		want map[string]string
		// ended are the nodes whose step is over for now.
		ended string
	}{
		{name: "the agents in the order of the nodes", nodes: []rolloutNode{node("boot", nodeTypeBootstrap, toRestart),
			node("cp", nodeTypeControl, toRestart), node("w", nodeTypeWorker, toRestart)},
			restart: "w", want: map[string]string{"w": restarts, "cp": turn, "boot": turn}},
		{name: "while the agent restarts", nodes: []rolloutNode{node("boot", nodeTypeBootstrap, hooks.CiliumKnows, moves),
			node("cp", nodeTypeControl, restarting, agentAway)},
			want: map[string]string{"cp": restarts, "boot": turn}},
		{name: "its address goes next", nodes: []rolloutNode{node("boot", nodeTypeBootstrap, toRestart), node("cp", nodeTypeControl, hooks.CiliumKnows, moves)},
			apply: "cp", want: map[string]string{"cp": k4allv1alpha1.NetworkReasonApplying, "boot": turn}},
		{name: "not while nmstate is at the node before", nodes: []rolloutNode{node("boot", nodeTypeBootstrap, toRestart),
			node("cp", nodeTypeControl, hooks.CiliumKnows, at(nncpProgressing))},
			want: map[string]string{"cp": k4allv1alpha1.NetworkReasonApplying, "boot": turn}},
		{name: "nor at a later one", nodes: []rolloutNode{node("boot", nodeTypeBootstrap, hooks.CiliumKnows, at(nncpProgressing)), node("cp", nodeTypeControl, toRestart)},
			want: map[string]string{"cp": turn, "boot": k4allv1alpha1.NetworkReasonApplying}},
		{name: "an agent that did not come back", nodes: []rolloutNode{node("boot", nodeTypeBootstrap, toRestart), node("cp", nodeTypeControl, failed)},
			want: map[string]string{"cp": k4allv1alpha1.NetworkReasonCiliumNotReady, "boot": stopped}, ended: "boot"},
		{name: "a node that waits holds the later ones, whose agents know the bridge", nodes: []rolloutNode{
			node("boot", nodeTypeBootstrap, hooks.CiliumKnows, moves), node("cp", nodeTypeControl, waits)},
			want: map[string]string{"cp": waitsForCilium, "boot": turn}, ended: "boot"},
		{name: "each says what it waits for", nodes: []rolloutNode{node("boot", nodeTypeBootstrap, waits), node("cp", nodeTypeControl, waits)},
			want: map[string]string{"cp": waitsForCilium, "boot": waitsForCilium}},
		{name: "an undoing goes past it", nodes: []rolloutNode{node("cp", nodeTypeControl, waits),
			node("boot", nodeTypeBootstrap, hooks.CiliumKnows, other, func(n *rolloutNode) { n.revertOnly = true })},
			apply: "boot", want: map[string]string{"cp": waitsForCilium, "boot": k4allv1alpha1.NetworkReasonApplying}},
		{name: "and not past an agent that restarts", nodes: []rolloutNode{node("cp", nodeTypeControl, restarting, agentAway),
			node("boot", nodeTypeBootstrap, hooks.CiliumKnows, other, func(n *rolloutNode) { n.revertOnly = true })},
			want: map[string]string{"cp": restarts, "boot": turn}},
		{name: "an agent restarts for a bridge that is gone", nodes: []rolloutNode{node("cp", nodeTypeControl, hooks.CiliumKnows, agentAway),
			node("w", nodeTypeWorker, hooks.CiliumKnows, other)}, want: map[string]string{"w": turn, "cp": ""}},
		{name: "the node's other change goes first", nodes: []rolloutNode{node("cp", nodeTypeControl, toRestart, other)},
			apply: "cp", want: map[string]string{"cp": waitsForCilium}},
		{name: "its other change failed", nodes: []rolloutNode{node("cp", nodeTypeControl, toRestart, at(nncpFailing))},
			want: map[string]string{"cp": stopped}, ended: "cp"},
		{name: "a node that is away is passed by", nodes: []rolloutNode{node("cp", nodeTypeControl, toRestart, away), node("boot", nodeTypeBootstrap, toRestart)},
			restart: "boot", want: map[string]string{"cp": k4allv1alpha1.NetworkReasonNotReady, "boot": restarts}, ended: "cp"},
		{name: "not one whose agent k4all restarted", nodes: []rolloutNode{node("cp", nodeTypeControl, restarting, away, agentAway), node("boot", nodeTypeBootstrap, toRestart)},
			want: map[string]string{"cp": restarts, "boot": turn}},
		{name: "another agent is not ready", nodes: []rolloutNode{node("cp", nodeTypeControl, toRestart, agentsAway),
			node("boot", nodeTypeBootstrap, toRestart)}, want: map[string]string{"cp": waitsForCilium, "boot": turn}},
		{name: "another agent is not ready, and this one knows the bridge", nodes: []rolloutNode{node("cp", nodeTypeControl, hooks.CiliumKnows, moves, agentsAway),
			node("boot", nodeTypeBootstrap, hooks.CiliumKnows, moves)}, want: map[string]string{"cp": waitsForCilium, "boot": turn}, ended: "boot"},
		{name: "an upgrade", nodes: []rolloutNode{node("cp", nodeTypeControl, toRestart), node("boot", nodeTypeBootstrap, toRestart)}, busy: "a hop",
			want: map[string]string{"cp": k4allv1alpha1.NetworkReasonNodesBusy, "boot": k4allv1alpha1.NetworkReasonNodesBusy}},
		{name: "a VIP that cannot follow, on the last node", nodes: []rolloutNode{node("cp", nodeTypeControl, toRestart),
			node("boot", nodeTypeBootstrap, toRestart, func(n *rolloutNode) { n.vipStays = "why" })},
			want: map[string]string{"cp": stopped, "boot": k4allv1alpha1.NetworkReasonVIPRefused}, ended: "cp"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := decideRollout(tt.nodes, tt.busy)
			if d.restart != tt.restart || d.apply != tt.apply {
				t.Errorf("restart %q, apply %q, want %q, %q", d.restart, d.apply, tt.restart, tt.apply)
			}
			for name, reason := range tt.want {
				step, waits := d.cilium[name]
				if !waits {
					step = d.nodes[name]
				}
				if step.reason != reason || step.ended != (tt.ended == name) || (reason != "" && reason != k4allv1alpha1.NetworkReasonApplying && step.message == "") {
					t.Errorf("node %s: %+v, want %s", name, step, reason)
				}
			}
		})
	}
}

func TestDecideRollout(t *testing.T) {
	want := func(name, kind, nncpHash, nncpState string) rolloutNode {
		return rolloutNode{name: name, kind: kind, ready: true, wantHash: "h2", wanted: true, nncpHash: nncpHash, nncpState: nncpState, message: "boom"}
	}
	notReady := func(n rolloutNode) rolloutNode { n.ready = false; return n }
	overdue := func(n rolloutNode) rolloutNode { n.overdue = true; return n }
	revert := func(n rolloutNode) rolloutNode { n.revertOnly = true; return n }
	unreported := func(name, kind string) rolloutNode {
		return rolloutNode{name: name, kind: kind, ready: true, waiting: true}
	}
	tests := []struct {
		name   string
		nodes  []rolloutNode
		busy   string
		apply  string
		remove []string
		steps  map[string]string
		// pending is a text the step of the node "cp" carries.
		pending string
		ended   bool
		// w1 is a text the step of the node "w1" carries.
		w1 string
	}{
		{name: "the first worker goes first, the others wait",
			nodes: []rolloutNode{want("cp", "control", "", nncpNone), want("w1", "worker", "", nncpNone)},
			apply: "w1", steps: map[string]string{"w1": rolloutApplying, "cp": rolloutPending}, pending: "waits for node w1"},
		{name: "a node in progress is waited for",
			nodes: []rolloutNode{want("cp", "control", "h1", nncpAvailable), want("w1", "worker", "h2", nncpProgressing)},
			steps: map[string]string{"w1": rolloutApplying, "cp": rolloutPending}, pending: "waits for node w1"},
		{name: "done on the worker: the control plane is next",
			nodes: []rolloutNode{want("cp", "control", "h1", nncpAvailable), want("w1", "worker", "h2", nncpAvailable)},
			apply: "cp", steps: map[string]string{"w1": rolloutDone, "cp": rolloutApplying}},
		{name: "the first failure stops the rollout, and its hash is not tried again",
			nodes: []rolloutNode{want("cp", "control", "h1", nncpAvailable), want("w1", "worker", "h2", nncpFailing)},
			steps: map[string]string{"w1": rolloutFailed, "cp": rolloutPending}, pending: "the rollout stopped at node w1", ended: true},
		{name: "a failed node is tried again once what it should have changed",
			nodes: []rolloutNode{want("cp", "control", "h1", nncpAvailable), want("w1", "worker", "h1", nncpFailing)},
			apply: "w1", steps: map[string]string{"w1": rolloutApplying, "cp": rolloutPending}},
		{name: "a later node in progress holds an earlier one that needs a change",
			nodes: []rolloutNode{want("cp", "control", "h1", nncpProgressing), want("w1", "worker", "h1", nncpAvailable)},
			steps: map[string]string{"w1": rolloutPending, "cp": rolloutApplying}},
		{name: "an upgrade holds the rollout",
			nodes: []rolloutNode{want("cp", "control", "", nncpNone), want("w1", "worker", "h2", nncpAvailable)},
			busy:  "node cp runs the hop v2.8.0",
			steps: map[string]string{"w1": rolloutDone, "cp": rolloutPending}, pending: "node cp runs the hop"},
		// The order holds while nmstate has not reported a worker: the
		// control planes, and the bootstrap node last, wait for it.
		{name: "a worker nmstate has not reported holds the control planes",
			nodes: []rolloutNode{want("cp", "control", "", nncpNone), unreported("w1", "worker")},
			steps: map[string]string{"w1": rolloutWaiting, "cp": rolloutPending}, pending: "waits for nmstate to report node w1"},
		{name: "a worker nmstate never reported is passed by, in time",
			nodes: []rolloutNode{want("cp", "control", "", nncpNone), overdue(unreported("w1", "worker"))},
			apply: "cp", steps: map[string]string{"w1": rolloutAbsent, "cp": rolloutApplying}, w1: "nmstate has not reported"},
		{name: "a worker that is not ready, and that nmstate has not reported, is passed by",
			nodes: []rolloutNode{want("cp", "control", "", nncpNone), notReady(unreported("w1", "worker"))},
			apply: "cp", steps: map[string]string{"w1": rolloutAbsent, "cp": rolloutApplying}, w1: "the node is not ready"},
		// A node that is not ready does not hold the others: it gets its
		// configuration once it is back.
		{name: "a node that is not ready is passed by",
			nodes: []rolloutNode{want("cp", "control", "", nncpNone), notReady(want("w1", "worker", "h1", nncpAvailable))},
			apply: "cp", steps: map[string]string{"w1": rolloutAbsent, "cp": rolloutApplying}, w1: "the node is not ready"},
		{name: "a node that is not ready and has what it should is done",
			nodes: []rolloutNode{want("cp", "control", "", nncpNone), notReady(want("w1", "worker", "h2", nncpAvailable))},
			apply: "cp", steps: map[string]string{"w1": rolloutDone, "cp": rolloutApplying}},
		// A node that stops answering while nmstate applies its change: the
		// change may have cut it off. The rollout stops there, as at a
		// failure, so it settles and an unconfirmed change is undone.
		{name: "a node lost during its apply stops the rollout",
			nodes: []rolloutNode{want("cp", "control", "h1", nncpAvailable), notReady(want("w1", "worker", "h2", nncpProgressing))},
			steps: map[string]string{"w1": rolloutFailed, "cp": rolloutPending}, pending: "the rollout stopped at node w1", ended: true,
			w1: "the node stopped answering while nmstate applied its configuration"},
		{name: "an apply nmstate does not finish in time stops the rollout",
			nodes: []rolloutNode{want("cp", "control", "h1", nncpAvailable), overdue(want("w1", "worker", "h2", nncpProgressing))},
			steps: map[string]string{"w1": rolloutFailed, "cp": rolloutPending}, pending: "the rollout stopped at node w1", ended: true,
			w1: "nmstate has not finished"},
		{name: "a node lost during its apply is not waited for as in progress",
			nodes: []rolloutNode{want("cp", "control", "", nncpNone), notReady(want("w1", "worker", "h2", nncpProgressing))},
			steps: map[string]string{"w1": rolloutFailed, "cp": rolloutPending}, pending: "the rollout stopped at node w1", ended: true,
			w1: "the node stopped answering"},
		// A revert is not held by a failure that is not its own: a node whose
		// whole change puts back what nobody confirmed goes past it, one
		// node at a time.
		{name: "a revert goes past a failure that is not its own",
			nodes: []rolloutNode{revert(want("cp", "control", "h1", nncpAvailable)), want("w1", "worker", "h2", nncpFailing)},
			apply: "cp", steps: map[string]string{"w1": rolloutFailed, "cp": rolloutApplying}},
		{name: "two reverts past a failure go one at a time",
			nodes: []rolloutNode{revert(want("cp", "control", "h1", nncpAvailable)), revert(want("w2", "worker", "h1", nncpAvailable)),
				want("w1", "worker", "h2", nncpFailing)},
			apply: "w2", steps: map[string]string{"w1": rolloutFailed, "w2": rolloutApplying, "cp": rolloutPending}, pending: "waits for node w2"},
		{name: "a revert past a failure waits for the node at work",
			nodes: []rolloutNode{revert(want("cp", "control", "h1", nncpAvailable)), revert(want("w2", "worker", "h1", nncpProgressing)),
				want("w1", "worker", "h2", nncpFailing)},
			steps: map[string]string{"w1": rolloutFailed, "w2": rolloutApplying, "cp": rolloutPending}, pending: "waits for node w2"},
		// The spec moved on from the apply a node was lost in, or that
		// nmstate did not finish: the node holds nobody any more.
		{name: "a node lost during an apply the spec moved on from is passed by",
			nodes: []rolloutNode{notReady(want("w1", "worker", "h1", nncpProgressing)), want("cp", "control", "h1", nncpAvailable)},
			apply: "cp", steps: map[string]string{"w1": rolloutAbsent, "cp": rolloutApplying}},
		{name: "a late apply the spec moved on from is written again",
			nodes: []rolloutNode{overdue(want("w1", "worker", "h1", nncpProgressing)), want("cp", "control", "h1", nncpAvailable)},
			apply: "w1", steps: map[string]string{"w1": rolloutApplying, "cp": rolloutPending}},
		{name: "an NNCP with nothing left to say goes",
			nodes: []rolloutNode{{name: "w1", kind: "worker", ready: true, wantHash: "empty", nncpHash: "empty", nncpState: nncpAvailable},
				want("cp", "control", "h2", nncpAvailable)},
			remove: []string{"w1"}, steps: map[string]string{"w1": rolloutDone, "cp": rolloutDone}},
		{name: "everything done",
			nodes: []rolloutNode{want("cp", "control", "h2", nncpAvailable), {name: "w1", kind: "worker", ready: true, wantHash: "empty"}},
			steps: map[string]string{"w1": rolloutDone, "cp": rolloutDone}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := decideRollout(tt.nodes, tt.busy)
			if d.apply != tt.apply || !reflect.DeepEqual(d.remove, tt.remove) {
				t.Errorf("apply %q remove %v, want %q %v", d.apply, d.remove, tt.apply, tt.remove)
			}
			for node, step := range tt.steps {
				if d.nodes[node].step != step {
					t.Errorf("node %s: step %q, want %q", node, d.nodes[node].step, step)
				}
			}
			if !strings.Contains(d.nodes["cp"].message, tt.pending) || d.nodes["cp"].ended != tt.ended {
				t.Errorf("cp: %+v, want message with %q, ended %v", d.nodes["cp"], tt.pending, tt.ended)
			}
			if !strings.Contains(d.nodes["w1"].message, tt.w1) {
				t.Errorf("w1: %+v, want message with %q", d.nodes["w1"], tt.w1)
			}
			if w1 := d.nodes["w1"]; w1.step == rolloutAbsent && !w1.ended {
				t.Errorf("a node passed by keeps its objects moving: %+v", w1)
			}
			if tt.w1 == "" && d.nodes["w1"].step == rolloutFailed && d.nodes["w1"].message != "boom" {
				t.Errorf("nmstate's message is lost: %+v", d.nodes["w1"])
			}
		})
	}
}

// Each step says why in a word (status.nodes[].reason), as its message says
// it in a sentence.
func TestDecideRollout_Reasons(t *testing.T) {
	want := func(name, kind, nncpHash, nncpState string) rolloutNode {
		return rolloutNode{name: name, kind: kind, ready: true, wantHash: "h2", wanted: true, nncpHash: nncpHash, nncpState: nncpState}
	}
	notReady := func(n rolloutNode) rolloutNode { n.ready = false; return n }
	overdue := func(n rolloutNode) rolloutNode { n.overdue = true; return n }
	tests := []struct {
		name  string
		nodes []rolloutNode
		busy  string
		want  map[string]string
	}{
		{name: "one at a time",
			nodes: []rolloutNode{want("w1", "worker", "", nncpNone), want("cp", "control", "", nncpNone)},
			want:  map[string]string{"w1": k4allv1alpha1.NetworkReasonApplying, "cp": k4allv1alpha1.NetworkReasonWaitsForTurn}},
		{name: "behind a failure",
			nodes: []rolloutNode{want("w1", "worker", "h2", nncpFailing), want("cp", "control", "", nncpNone)},
			want:  map[string]string{"w1": k4allv1alpha1.NetworkReasonApplyFailed, "cp": k4allv1alpha1.NetworkReasonStoppedByFailure}},
		{name: "lost",
			nodes: []rolloutNode{notReady(want("w1", "worker", "h2", nncpProgressing)), want("cp", "control", "", nncpNone)},
			want:  map[string]string{"w1": k4allv1alpha1.NetworkReasonLost, "cp": k4allv1alpha1.NetworkReasonStoppedByFailure}},
		{name: "late",
			nodes: []rolloutNode{overdue(want("w1", "worker", "h2", nncpProgressing))},
			want:  map[string]string{"w1": k4allv1alpha1.NetworkReasonTimeout}},
		{name: "passed by",
			nodes: []rolloutNode{notReady(want("w1", "worker", "", nncpNone)), overdue(rolloutNode{name: "w2", kind: "worker", ready: true, waiting: true})},
			want:  map[string]string{"w1": k4allv1alpha1.NetworkReasonNotReady, "w2": k4allv1alpha1.NetworkReasonUnreported}},
		{name: "an upgrade",
			nodes: []rolloutNode{want("w1", "worker", "", nncpNone), want("cp", "control", "", nncpNone)}, busy: "node cp runs a hop",
			want: map[string]string{"w1": k4allv1alpha1.NetworkReasonNodesBusy, "cp": k4allv1alpha1.NetworkReasonNodesBusy}},
		{name: "done",
			nodes: []rolloutNode{want("w1", "worker", "h2", nncpAvailable)},
			want:  map[string]string{"w1": ""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := decideRollout(tt.nodes, tt.busy)
			for node, reason := range tt.want {
				if got := d.nodes[node]; got.reason != reason {
					t.Errorf("node %s: %+v, want reason %q", node, got, reason)
				}
			}
		})
	}
}

// nmstate reports its whole log: the status keeps the start and the end.
func TestNmstateFailure(t *testing.T) {
	long := "error reconciling NodeNetworkConfigurationPolicy\n" + strings.Repeat("log line\n", 500) + "NmstateError: the cause"
	got := nmstateFailure(long)
	if len(got) > nmstateMessageMax || !strings.HasPrefix(got, "error reconciling") || !strings.HasSuffix(got, "NmstateError: the cause") {
		t.Errorf("cut message (%d): %q", len(got), got)
	}
	if failedPhase("failed runnig probes after network changes: rolling back") != k4allv1alpha1.NetworkPhaseRolledBack ||
		failedPhase("invalid desired state") != k4allv1alpha1.NetworkPhaseFailed {
		t.Error("the phase of a failure")
	}
}

func TestDecideConfirmation(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *metav1.Time { t := metav1.NewTime(now.Add(d)); return &t }
	timeout := map[string]string{k4allv1alpha1.NetworkConfirmTimeoutAnnotation: "2m"}
	waiting := func(deadline *metav1.Time) *k4allv1alpha1.NetworkConfirmation {
		return &k4allv1alpha1.NetworkConfirmation{Generation: 3, State: confirmationWaiting, Deadline: deadline}
	}
	onAll := changeReach{has: 1, of: 1, there: true}
	tests := []struct {
		name string
		in   confirmInput
		// The decision.
		state                               string
		record, drop, revert, remove, timer bool
		reason                              string
	}{
		{name: "no timeout: confirmed at once",
			in: confirmInput{generation: 3, everConfirmed: true}, record: true},
		{name: "no timeout, nothing changed",
			in: confirmInput{generation: 3, everConfirmed: true, sameAsConfirmed: true}},
		{name: "a timeout: waiting, no deadline while the change travels",
			in:    confirmInput{generation: 3, annotations: timeout, everConfirmed: true},
			state: confirmationWaiting},
		{name: "on the nodes: the deadline starts",
			in:    confirmInput{generation: 3, annotations: timeout, everConfirmed: true, settled: true, reach: onAll, status: waiting(nil)},
			state: confirmationWaiting, timer: true, reason: "WaitingForConfirmation"},
		{name: "before the deadline: waiting",
			in:    confirmInput{generation: 3, annotations: timeout, everConfirmed: true, settled: true, reach: onAll, status: waiting(at(time.Minute))},
			state: confirmationWaiting, timer: true},
		{name: "confirmed in time",
			in: confirmInput{generation: 3, everConfirmed: true, settled: true, reach: onAll, status: waiting(at(time.Minute)),
				annotations: map[string]string{k4allv1alpha1.NetworkConfirmTimeoutAnnotation: "2m", k4allv1alpha1.NetworkConfirmedGenerationAnnotation: "3"}},
			state: confirmationConfirmed, record: true, drop: true},
		{name: "a confirmation of an older generation does not count",
			in: confirmInput{generation: 3, everConfirmed: true, settled: true, reach: onAll, status: waiting(at(time.Minute)),
				annotations: map[string]string{k4allv1alpha1.NetworkConfirmTimeoutAnnotation: "2m", k4allv1alpha1.NetworkConfirmedGenerationAnnotation: "2"}},
			state: confirmationWaiting, timer: true},
		{name: "the deadline passed: the spec goes back",
			in:    confirmInput{generation: 3, annotations: timeout, everConfirmed: true, settled: true, reach: onAll, status: waiting(at(-time.Second))},
			state: confirmationReverting, drop: true, revert: true, reason: "Reverted"},
		{name: "the deadline passed on an object never confirmed: it is deleted",
			in:    confirmInput{generation: 3, annotations: timeout, settled: true, reach: onAll, status: waiting(at(-time.Second))},
			state: confirmationReverting, drop: true, remove: true, reason: "Reverted"},
		{name: "a revert whose write was lost is done again",
			in: confirmInput{generation: 3, annotations: timeout, everConfirmed: true, settled: true, reach: onAll,
				status: &k4allv1alpha1.NetworkConfirmation{Generation: 3, State: confirmationReverting}},
			state: confirmationReverting, drop: true, revert: true},
		// The spec is back: Reverting until every node has it again.
		{name: "after the revert, the nodes not there yet",
			in: confirmInput{generation: 4, everConfirmed: true, sameAsConfirmed: true, nodes: "1 of 2 nodes ready; node cp: waits",
				status: &k4allv1alpha1.NetworkConfirmation{Generation: 3, State: confirmationReverting}},
			state: confirmationReverting},
		{name: "after the revert, every node there",
			in: confirmInput{generation: 4, everConfirmed: true, sameAsConfirmed: true, settled: true, reach: onAll, onNodes: true,
				status: &k4allv1alpha1.NetworkConfirmation{Generation: 3, State: confirmationReverting}},
			state: confirmationReverted, reason: revertedOnNodesReason},
		{name: "after the revert the status still says so",
			in: confirmInput{generation: 5, everConfirmed: true, sameAsConfirmed: true, settled: true, reach: onAll, onNodes: true,
				status: &k4allv1alpha1.NetworkConfirmation{Generation: 3, State: confirmationReverted}},
			state: confirmationReverted},
		{name: "a new change, confirmed at once, ends a revert under way",
			in: confirmInput{generation: 5, everConfirmed: true,
				status: &k4allv1alpha1.NetworkConfirmation{Generation: 3, State: confirmationReverting}},
			state: confirmationConfirmed, record: true},
		{name: "a new change while waiting starts over",
			in:    confirmInput{generation: 4, annotations: timeout, everConfirmed: true, status: waiting(at(time.Minute))},
			state: confirmationWaiting},
		{name: "a timeout left on an unchanged spec goes",
			in: confirmInput{generation: 3, annotations: timeout, everConfirmed: true, sameAsConfirmed: true}, drop: true},
		// A timeout that is no duration fails closed: the change is not
		// confirmed, the annotation stays for the user to correct (the plan
		// does not roll the change out: confirmTimeoutError).
		{name: "a timeout that is no duration: nothing is confirmed",
			in: confirmInput{generation: 3, everConfirmed: true, settled: true, reach: onAll, status: waiting(nil),
				annotations: map[string]string{k4allv1alpha1.NetworkConfirmTimeoutAnnotation: "5min"}},
			state: confirmationWaiting},
		{name: "a timeout that is no duration, on a new object: nothing is confirmed",
			in:    confirmInput{generation: 1, settled: true, reach: onAll, annotations: map[string]string{k4allv1alpha1.NetworkConfirmTimeoutAnnotation: "soon"}},
			state: ""},
		{name: "a timeout made no duration after the deadline started: the deadline still counts",
			in: confirmInput{generation: 3, everConfirmed: true, settled: true, reach: onAll, status: waiting(at(time.Minute)),
				annotations: map[string]string{k4allv1alpha1.NetworkConfirmTimeoutAnnotation: "5min"}},
			state: confirmationWaiting, timer: true},
		{name: "a timeout made no duration, and the deadline passed: the spec goes back",
			in: confirmInput{generation: 3, everConfirmed: true, settled: true, reach: onAll, status: waiting(at(-time.Second)),
				annotations: map[string]string{k4allv1alpha1.NetworkConfirmTimeoutAnnotation: "5min"}},
			state: confirmationReverting, drop: true, revert: true, reason: "Reverted"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.in.now = now
			d := decideConfirmation(tt.in)
			state := ""
			if d.status != nil {
				state = d.status.State
			}
			if state != tt.state || d.record != tt.record || d.dropTimeout != tt.drop || d.revert != tt.revert ||
				d.remove != tt.remove || (d.requeue > 0) != tt.timer || d.reason != tt.reason {
				t.Errorf("decision = %+v (state %q)", d, state)
			}
			if tt.timer && d.status.Deadline == nil {
				t.Error("waiting on the nodes without a deadline")
			}
			if tt.in.nodes != "" && !strings.HasSuffix(d.status.Message, "; not on every node yet: "+tt.in.nodes) {
				t.Errorf("a revert under way does not say where: %q", d.status.Message)
			}
		})
	}

	// The timeout is kept within its bounds.
	d := decideConfirmation(confirmInput{generation: 1, settled: true, reach: onAll, now: now,
		annotations: map[string]string{k4allv1alpha1.NetworkConfirmTimeoutAnnotation: "1s"}})
	if d.requeue != confirmTimeoutMin {
		t.Errorf("a 1s timeout waits %s", d.requeue)
	}
}

// What is said when the rollout ended is what is true on the nodes.
func TestDecideConfirmation_SaysWhereTheChangeIs(t *testing.T) {
	node := func(phase, reason, message string) nodePhase { return nodePhase{phase, message, reason} }
	ready, skipped := node(k4allv1alpha1.NetworkPhaseReady, "", ""), node(k4allv1alpha1.NetworkPhaseSkipped, k4allv1alpha1.NetworkReasonOutsideSelector, "")
	away := node(k4allv1alpha1.NetworkPhasePending, k4allv1alpha1.NetworkReasonNotReady, notReadyMessage)
	failed := node(k4allv1alpha1.NetworkPhaseFailed, k4allv1alpha1.NetworkReasonCiliumNotReady, "the agent did not come back")
	behind := node(k4allv1alpha1.NetworkPhasePending, k4allv1alpha1.NetworkReasonStoppedByFailure, "the rollout stopped at node z, where the change failed")
	tests := []struct {
		name         string
		nodes        map[string]nodePhase
		phase        string
		reason, note string
	}{
		{name: "on every node", nodes: map[string]nodePhase{"a": ready, "b": ready, "c": skipped},
			reason: "WaitingForConfirmation", note: "the change (generation 3) is on the nodes: confirm it before "},
		{name: "a node is away", nodes: map[string]nodePhase{"a": ready, "b": away},
			reason: "WaitingForConfirmation", note: "the change (generation 3) is on 1 of 2 nodes, and on the others once they are back (b): confirm it before "},
		{name: "a node failed", nodes: map[string]nodePhase{"a": ready, "b": failed, "c": behind},
			reason: rolloutStoppedReason, note: "the change (generation 3) is on 1 of 3 nodes, and the rollout stopped at node b: "},
		{name: "a node failed, another is away", nodes: map[string]nodePhase{"a": ready, "b": away, "c": failed},
			reason: rolloutStoppedReason, note: "the change (generation 3) is on 1 of 3 nodes, and the rollout stopped at node c: "},
		{name: "another object's failure", nodes: map[string]nodePhase{"a": ready, "c": behind},
			reason: rolloutStoppedReason, note: "the change (generation 3) is on 1 of 2 nodes, and the rollout stopped (node c: the rollout stopped at node z, where the change failed): "},
		{name: "every node is away", nodes: map[string]nodePhase{"a": away},
			reason: rolloutStoppedReason, note: "the change (generation 3) is on 0 of 1 nodes, and the rollout stopped (node a: the node is not ready"},
		{name: "a network that cannot be made", phase: k4allv1alpha1.NetworkPhaseFailed,
			reason: rolloutStoppedReason, note: "the change (generation 3) cannot be made, and is on no node: "},
		{name: "a network that is on no node of its own", phase: k4allv1alpha1.NetworkPhaseReady,
			reason: "WaitingForConfirmation", note: "the change (generation 3) is on the nodes: "},
	}
	for _, tt := range tests {
		d := decideConfirmation(confirmInput{generation: 3, annotations: confirmTimeout("2m"), everConfirmed: true, settled: true,
			reach: reachOf(tt.nodes, tt.phase), now: time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)})
		if d.reason != tt.reason || !strings.HasPrefix(d.note, tt.note) || d.status.Deadline == nil {
			t.Errorf("%s: %s %q, want %s %q", tt.name, d.reason, d.note, tt.reason, tt.note)
		}
	}
}

// A rollout that stops with the change on some nodes, by the clock: the
// confirm timeout counts from when every node has it, and nothing stays half
// done for ever.
func TestDecideConfirmation_AStoppedRollout(t *testing.T) {
	start := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	const one = "1 of 3"
	travels := changeReach{has: 1, of: 3}
	stopped := changeReach{has: 1, of: 3, stopped: "is on 1 of 3 nodes, and the rollout stopped at node b"}
	parked := changeReach{has: 1, of: 3, stopped: stopped.stopped, waits: true}
	further := changeReach{has: 2, of: 3, stopped: "is on 2 of 3 nodes, and the rollout stopped at node c"}
	there := changeReach{has: 3, of: 3, there: true}
	type step struct {
		at      time.Duration
		settled bool
		reach   changeReach
		// deadline is after start; 0 for none. undone: the change goes back.
		deadline time.Duration
		undone   bool
		reason   string
		message  string
	}
	tests := []struct {
		name, timeout string
		steps         []step
	}{
		{name: "repaired, and all there", timeout: "2m", steps: []step{
			{reach: travels, message: "going to the nodes"},
			{at: time.Minute, settled: true, reach: stopped, deadline: 16 * time.Minute, reason: rolloutStoppedReason, message: "is undone at 2026-12-19T10:16:00Z"},
			{at: 5 * time.Minute, settled: true, reach: stopped, deadline: 16 * time.Minute},
			{at: 6 * time.Minute, reach: travels, message: "goes on"},
			{at: 7 * time.Minute, settled: true, reach: there, deadline: 9 * time.Minute, reason: "WaitingForConfirmation", message: "confirm the change within 2m0s"},
			{at: 8 * time.Minute, reach: travels, deadline: 9 * time.Minute},
			{at: 9 * time.Minute, settled: true, reach: there, undone: true, reason: confirmationReverted, message: "was not confirmed within 2m0s"}}},
		{name: "not repaired", timeout: "2m", steps: []step{
			{settled: true, reach: stopped, deadline: 15 * time.Minute, reason: rolloutStoppedReason},
			{at: 15 * time.Minute, settled: true, reach: stopped, undone: true, reason: confirmationReverted, message: "was on " + one + " nodes"}}},
		{name: "a longer confirm timeout", timeout: "30m", steps: []step{
			{settled: true, reach: stopped, deadline: 30 * time.Minute, reason: rolloutStoppedReason}}},
		{name: "tried again and again: a node that refuses is checked every 10 minutes", timeout: "30m", steps: []step{
			{settled: true, reach: stopped, deadline: 30 * time.Minute, reason: rolloutStoppedReason},
			{at: 10 * time.Minute, reach: travels},
			{at: 11 * time.Minute, settled: true, reach: stopped, deadline: 30 * time.Minute},
			{at: 21 * time.Minute, reach: travels},
			{at: 22 * time.Minute, settled: true, reach: stopped, deadline: 30 * time.Minute},
			{at: 30 * time.Minute, settled: true, reach: stopped, undone: true, reason: confirmationReverted}}},
		{name: "not undone while it goes on, at once when it stops again", timeout: "2m", steps: []step{
			{settled: true, reach: stopped, deadline: 15 * time.Minute, reason: rolloutStoppedReason},
			{at: 14 * time.Minute, reach: travels},
			{at: 16 * time.Minute, reach: travels, message: "at once"},
			{at: 17 * time.Minute, settled: true, reach: stopped, undone: true, reason: confirmationReverted}}},
		{name: "one more node, then another failure", timeout: "2m", steps: []step{
			{settled: true, reach: stopped, deadline: 15 * time.Minute, reason: rolloutStoppedReason},
			{at: 10 * time.Minute, reach: travels},
			{at: 12 * time.Minute, settled: true, reach: further, deadline: 27 * time.Minute, reason: rolloutStoppedReason}}},
		{name: "it waits for Cilium with a node done", timeout: "2m", steps: []step{
			{reach: parked, deadline: 15 * time.Minute, reason: rolloutWaitsReason, message: "is undone at 2026-12-19T10:15:00Z"},
			{at: 15 * time.Minute, reach: parked, undone: true, reason: confirmationReverted}}},
		{name: "it waits for Cilium with no node done", timeout: "2m", steps: []step{
			{reach: changeReach{of: 3, waits: true}, message: "going to the nodes"},
			{at: 24 * time.Hour, reach: changeReach{of: 3, waits: true}, message: "going to the nodes"}}},
	}
	for _, tt := range tests {
		var status *k4allv1alpha1.NetworkConfirmation
		had := 0
		for i, st := range tt.steps {
			d := decideConfirmation(confirmInput{generation: 3, annotations: confirmTimeout(tt.timeout), everConfirmed: true, status: status,
				settled: st.settled, reach: st.reach, further: st.reach.has > had, now: start.Add(st.at)})
			if d.revert != st.undone || d.reason != st.reason || !strings.Contains(d.status.Message, st.message) {
				t.Errorf("%s, step %d: revert %t, event %q, message %q", tt.name, i, d.revert, d.reason, d.status.Message)
			}
			if want := start.Add(st.deadline); !st.undone && ((st.deadline == 0) != (d.status.Deadline == nil) || (st.deadline != 0 && !d.status.Deadline.Time.Equal(want))) {
				t.Errorf("%s, step %d: deadline %v, want %s", tt.name, i, d.status.Deadline, want)
			}
			if !st.undone && (d.requeue > 0) != (st.deadline != 0) {
				t.Errorf("%s, step %d: looked at again after %s", tt.name, i, d.requeue)
			}
			status, had = d.status, st.reach.has
		}
	}
}

func TestReachOf_WaitsForCilium(t *testing.T) {
	ready := nodePhase{phase: k4allv1alpha1.NetworkPhaseReady}
	waits := nodePhase{phase: k4allv1alpha1.NetworkPhasePending, reason: k4allv1alpha1.NetworkReasonWaitsForCilium, message: "waits for Cilium: why"}
	behind := nodePhase{phase: k4allv1alpha1.NetworkPhasePending, reason: k4allv1alpha1.NetworkReasonWaitsForTurn, message: "waits for node b, which waits for Cilium"}
	applying := nodePhase{phase: k4allv1alpha1.NetworkPhaseApplying, reason: k4allv1alpha1.NetworkReasonApplying}
	r := reachOf(map[string]nodePhase{"a": ready, "aa": behind, "b": waits}, k4allv1alpha1.NetworkPhasePending)
	if !r.waits || r.there || !strings.Contains(r.stopped, "1 of 3 nodes") || !strings.Contains(r.stopped, "node b: waits for Cilium: why") {
		t.Errorf("%+v", r)
	}
	if r := reachOf(map[string]nodePhase{"a": applying, "b": waits}, k4allv1alpha1.NetworkPhaseApplying); r.waits {
		t.Errorf("while another node applies: %+v", r)
	}
}

// A network rollout waits while a CNI switch is in work: any Node with the
// switch's mark, whatever its value says. It waits for an upgrade and for a
// node-settings step as before.
func TestNetworkBusy(t *testing.T) {
	node := func(name string, annotations map[string]string) corev1.Node {
		return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: annotations}}
	}
	mark := k4allv1alpha1.NodeCNISwitchAnnotation
	progressing := &k4allv1alpha1.ClusterUpgrade{Spec: k4allv1alpha1.ClusterUpgradeSpec{TargetRelease: "v2.8.0"},
		Status: k4allv1alpha1.ClusterUpgradeStatus{Phase: k4allv1alpha1.ClusterUpgradeProgressing}}
	for name, c := range map[string]struct {
		cu    *k4allv1alpha1.ClusterUpgrade
		nodes []corev1.Node
		want  string
	}{
		"nothing": {nodes: []corev1.Node{node("a", nil), node("b", map[string]string{"other": "x"})}},
		"a CNI switch on one node": {nodes: []corev1.Node{node("a", nil),
			node("b", map[string]string{mark: `{"id":"0a1b2c3d","from":"calico","step":"Pending","bootID":""}`})},
			want: "a CNI switch is in work (node b)"},
		"a CNI switch at its last step": {nodes: []corev1.Node{node("a", map[string]string{mark: `{"id":"0a1b2c3d","from":"calico","step":"Ready"}`})},
			want: "a CNI switch is in work (node a)"},
		"a mark that is no JSON": {nodes: []corev1.Node{node("a", map[string]string{mark: "yes"})}, want: "a CNI switch is in work (node a)"},
		"a mark without a value": {nodes: []corev1.Node{node("a", map[string]string{mark: ""})}},
		"a CNI switch before a hop": {nodes: []corev1.Node{node("a", map[string]string{UpgradeInProgressAnnotation: "v2.8.0"}),
			node("b", map[string]string{mark: "x"})}, want: "a CNI switch is in work (node b)"},
		"a hop":            {nodes: []corev1.Node{node("a", map[string]string{UpgradeInProgressAnnotation: "v2.8.0"})}, want: "node a runs the hop v2.8.0"},
		"a ClusterUpgrade": {cu: progressing, nodes: []corev1.Node{node("a", nil)}, want: "the ClusterUpgrade to v2.8.0 is progressing"},
		"node settings":    {nodes: []corev1.Node{node("a", map[string]string{"k4all.magesgate.com/node-settings-step": ""})}, want: "node a is taking new node settings"},
	} {
		if got := networkBusy(c.cu, c.nodes); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// After a bridge left Cilium's devices the agents that have not read it are
// restarted one node at a time, in the rollout's order, and only when
// nothing else moves.
func TestDecideRollout_AfterRemoval(t *testing.T) {
	stale := func(name, kind string, edits ...func(n *rolloutNode)) rolloutNode {
		n := rolloutNode{name: name, kind: kind, ready: true, removal: hooks.CiliumWait{Step: hooks.CiliumToRestart}}
		for _, edit := range edits {
			edit(&n)
		}
		return n
	}
	step := func(s hooks.CiliumStep) func(n *rolloutNode) { return func(n *rolloutNode) { n.removal.Step = s } }
	const changed = "changed"
	change := func(n *rolloutNode) { n.wanted, n.wantHash = true, changed }
	applying := func(n *rolloutNode) { change(n); n.nncpHash, n.nncpState = changed, nncpProgressing }
	failing := func(n *rolloutNode) { change(n); n.nncpHash, n.nncpState = changed, nncpFailing }
	notReady := func(n *rolloutNode) { n.ready = false }
	agentAway := func(n *rolloutNode) { n.agentAway = true }
	away := func(n *rolloutNode) { n.removalAway = "the agent of node w is not ready" }
	takes := func(n *rolloutNode) { n.cilium = hooks.CiliumWait{Step: hooks.CiliumToRestart, Message: "restarts"} }
	tests := []struct {
		name           string
		nodes          []rolloutNode
		busy           string
		restart, apply string
		removal        bool
		held           string
		goesOn         bool
	}{
		{name: "the worker first", nodes: []rolloutNode{stale("boot", nodeTypeBootstrap), stale("cp", nodeTypeControl), stale("w", nodeTypeWorker)},
			restart: "w", removal: true},
		{name: "then the control plane", nodes: []rolloutNode{stale("boot", nodeTypeBootstrap), stale("cp", nodeTypeControl),
			stale("w", nodeTypeWorker, step(hooks.CiliumKnows))}, restart: "cp", removal: true},
		{name: "nothing left to read", nodes: []rolloutNode{stale("cp", nodeTypeControl, step(hooks.CiliumKnows)), stale("w", nodeTypeWorker, step(hooks.CiliumKnows))}},
		{name: "one at a time", nodes: []rolloutNode{stale("cp", nodeTypeControl), stale("w", nodeTypeWorker, step(hooks.CiliumRestarting), agentAway)},
			goesOn: true},
		{name: "a node that waits for the admin is passed by", nodes: []rolloutNode{stale("cp", nodeTypeControl), stale("w", nodeTypeWorker, step(hooks.CiliumWaits))},
			restart: "cp", removal: true},
		{name: "a node that is not ready is passed by", nodes: []rolloutNode{stale("cp", nodeTypeControl), stale("w", nodeTypeWorker, notReady)},
			restart: "cp", removal: true},
		{name: "not while an agent is away", nodes: []rolloutNode{stale("cp", nodeTypeControl, away), stale("w", nodeTypeWorker, away)}},
		{name: "not while a node takes a change", nodes: []rolloutNode{stale("cp", nodeTypeControl, change), stale("w", nodeTypeWorker)}, apply: "cp"},
		{name: "not while nmstate works on a node", nodes: []rolloutNode{stale("cp", nodeTypeControl, applying), stale("w", nodeTypeWorker)}},
		{name: "not behind a failure", nodes: []rolloutNode{stale("cp", nodeTypeControl, failing), stale("w", nodeTypeWorker)}},
		{name: "not while nmstate has not reported a node", nodes: []rolloutNode{stale("cp", nodeTypeControl),
			{name: "w", kind: nodeTypeWorker, ready: true, waiting: true}}},
		{name: "not during an upgrade", nodes: []rolloutNode{stale("cp", nodeTypeControl), stale("w", nodeTypeWorker)},
			busy: "node cp runs the hop v2.8.0", held: "node cp runs the hop v2.8.0"},
		{name: "not during a CNI switch", nodes: []rolloutNode{stale("w", nodeTypeWorker)},
			busy: "a CNI switch is in work (node w)", held: "a CNI switch is in work (node w)"},
		{name: "an upgrade holds nothing when no agent is behind", nodes: []rolloutNode{stale("w", nodeTypeWorker, step(hooks.CiliumKnows))},
			busy: "node w runs the hop v2.8.0"},
		{name: "a bridge that takes an address goes first", nodes: []rolloutNode{stale("cp", nodeTypeControl, takes), stale("w", nodeTypeWorker)},
			restart: "cp"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := decideRollout(tt.nodes, tt.busy)
			if d.restart != tt.restart || d.apply != tt.apply || d.removal != tt.removal || d.held != tt.held || d.removalGoesOn != tt.goesOn {
				t.Errorf("restart %q (after a removal: %t, goes on: %t), apply %q, held %q; want restart %q (%t, %t), apply %q, held %q",
					d.restart, d.removal, d.removalGoesOn, d.apply, d.held, tt.restart, tt.removal, tt.goesOn, tt.apply, tt.held)
			}
			// A restart of this kind is watched by the clock; one before an
			// address moves has its own poll.
			poll := rolloutPoll(d, networkPlan{})
			if want := tt.removal || tt.goesOn; (tt.restart == "" || tt.removal) && want != (poll == ciliumAgentPoll) {
				t.Errorf("looked at again in %s", poll)
			}
		})
	}
}

// The take-over of the main bridge that nmstate failed to apply on a node
// stops the take-over: the nodes after it keep their bridge as it is. nmstate
// put the failed node back as it was, with the bridge and the policy of the
// older k4all, so nothing is half way there: a node that joins gets its
// bridge, and another change goes on. Any other failure stops every node
// after it, as before.
func TestDecideRollout_AFailedTakeOver(t *testing.T) {
	node := func(name string, takeOver bool, nncpHash, nncpState string) rolloutNode {
		return rolloutNode{name: name, kind: nodeTypeWorker, ready: true, wantHash: "h2", wanted: true, takeOver: takeOver,
			nncpHash: nncpHash, nncpState: nncpState, message: "rolled back"}
	}
	failed := node("w1", true, "h2", nncpFailing)

	d := decideRollout([]rolloutNode{failed, node("w2", true, "", nncpNone), node("w9", false, "", nncpNone)}, "")
	if step := d.nodes["w1"]; step.step != rolloutFailed || step.message != "rolled back" || step.reason != k4allv1alpha1.NetworkReasonApplyFailed {
		t.Errorf("the node whose take-over failed: %+v", step)
	}
	if step := d.nodes["w2"]; step.step != rolloutPending || step.reason != k4allv1alpha1.NetworkReasonStoppedByFailure || !step.ended ||
		!strings.Contains(step.message, "the take-over stopped at node w1") {
		t.Errorf("the next node to take over: %+v", step)
	}
	if d.apply != "w9" || d.nodes["w9"].step != rolloutApplying {
		t.Errorf("the node that joined: apply %q, %+v", d.apply, d.nodes["w9"])
	}

	// Its own turn over, the node that joined holds nobody, and the nodes to
	// take over still wait.
	d = decideRollout([]rolloutNode{failed, node("w2", true, "", nncpNone), node("w9", false, "h2", nncpAvailable)}, "")
	if d.apply != "" || d.nodes["w2"].step != rolloutPending || d.nodes["w9"].step != rolloutDone {
		t.Errorf("after the node that joined: apply %q, %+v", d.apply, d.nodes)
	}

	// A failure that is no take-over holds the node that joins, too.
	other := failed
	other.takeOver = false
	d = decideRollout([]rolloutNode{other, node("w9", false, "", nncpNone)}, "")
	if d.apply != "" || d.nodes["w9"].step != rolloutPending || !strings.Contains(d.nodes["w9"].message, "the rollout stopped at node w1") {
		t.Errorf("behind another failure: apply %q, %+v", d.apply, d.nodes["w9"])
	}

	// A node that joined and failed stops the take-overs after it.
	d = decideRollout([]rolloutNode{node("w0", false, "h2", nncpFailing), node("w2", true, "", nncpNone)}, "")
	if d.apply != "" || d.nodes["w2"].step != rolloutPending {
		t.Errorf("a take-over behind another failure: apply %q, %+v", d.apply, d.nodes["w2"])
	}
}
