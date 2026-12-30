package clusterupgrade

import (
	"cmp"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/upgradegraph"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// toGoOn ends the message of an upgrade whose step was given up on a node.
const toGoOn = ". To ask the node again: kubectl annotate clusterupgrade k4all k4all.magesgate.com/retry=now --overwrite. " +
	"To give the upgrade up, empty spec.targetRelease"

// asking is an upgrade over several reconciles: pass runs Decide and does its
// actions on the Nodes, as the controller does.
type asking struct {
	t    *testing.T
	in   Input
	node string // the node asked first
	// manifest is what the ReleaseManifest names when the step is given up,
	// and unsettled what is not right with it.
	manifest, unsettled string
	done                []ActionKind
}

func (u *asking) annotations() map[string]string {
	for _, n := range u.in.Nodes {
		if n.Name == u.node {
			return n.Annotations
		}
	}
	u.t.Fatalf("no node %s", u.node)
	return nil
}

// decide is pass without the write of the status.
func (u *asking) decide() k4allv1alpha1.ClusterUpgradeStatus {
	u.t.Helper()
	u.in.Now = u.in.Now.Add(time.Minute)
	status, actions := Decide(u.in)
	u.in.Retry = false
	for _, a := range actions {
		if a.Node != u.node {
			u.t.Fatalf("action %+v on another node", a)
		}
		u.done = append(u.done, a.Kind)
		on := u.annotations()
		switch a.Kind {
		case Cordon:
			on[k4allv1alpha1.NodeUpgradeCordonedAnnotation] = k4allv1alpha1.NodeCordonedByOperator
		case Uncordon:
			on[k4allv1alpha1.NodeUpgradeCordonedAnnotation] = k4allv1alpha1.NodeCordonReleased
		case Evict:
			u.in.Pods = nil
		case SetTarget:
			on[k4allv1alpha1.NodeUpgradeTargetAnnotation] = a.Release
			on[k4allv1alpha1.NodeUpgradeAskedAnnotation] = Asked(a.Release, u.in.Spec.TargetRelease)
		case Finish, ClearRequest:
			delete(on, k4allv1alpha1.NodeUpgradeCordonedAnnotation)
			delete(on, k4allv1alpha1.NodeUpgradeTargetAnnotation)
			if !a.KeepAsked {
				delete(on, k4allv1alpha1.NodeUpgradeAskedAnnotation)
			}
		case ForgetAsked:
			delete(on, k4allv1alpha1.NodeUpgradeAskedAnnotation)
		case NoteAsked:
			on[k4allv1alpha1.NodeUpgradeAskedAnnotation] = Asked(a.Release, u.in.Spec.TargetRelease)
		default:
			u.t.Fatalf("action %+v", a)
		}
	}
	return status
}

func (u *asking) pass() k4allv1alpha1.ClusterUpgradeStatus {
	u.t.Helper()
	u.in.Previous = u.decide()
	return u.in.Previous
}

// giveUp is k4all-upgrade clear-hold --abandon on the node: one patch. The
// mark stays, and the pods are on the node again.
func (u *asking) giveUp() {
	on := u.annotations()
	delete(on, k4allv1alpha1.NodeUpgradeTargetAnnotation)
	on[k4allv1alpha1.NodeUpgradePhaseAnnotation] = hostAbandoned
	on[k4allv1alpha1.NodeUpgradeMessageAnnotation] = "abandoned with clear-hold"
	u.in.Pods = map[string][]Pod{u.node: appPods(1, now)}
	if u.manifest != "" {
		u.in.ManifestRelease, u.in.ManifestUnsettled = u.manifest, u.unsettled
	}
	u.done = nil
}

// waits expects that no pass asks a node, or cordons one, or takes a pod off
// it, and that the upgrade says how to go on.
func (u *asking) waits() {
	u.t.Helper()
	for range 3 {
		u.pass()
	}
	for _, kind := range []ActionKind{Cordon, SetTarget, Evict} {
		if slices.Contains(u.done, kind) {
			u.t.Fatalf("a step that was given up goes on by itself: %v", u.done)
		}
	}
	status := u.in.Previous
	if n := nodeStatus(u.t, status, u.node); n.Phase != k4allv1alpha1.NodeUpgradeFailed || n.Reason != k4allv1alpha1.NodeReasonAbandoned ||
		status.Phase != k4allv1alpha1.ClusterUpgradeFailed || !strings.Contains(status.Message, "abandoned with clear-hold"+toGoOn) {
		u.t.Errorf("%s %q, %s is %s/%s, want Failed/Abandoned", status.Phase, status.Message, u.node, n.Phase, n.Reason)
	}
}

// goesOn expects that the node is asked again, within a few passes.
func (u *asking) goesOn() {
	u.t.Helper()
	for range 4 {
		if u.pass(); u.annotations()[k4allv1alpha1.NodeUpgradeTargetAnnotation] != "" {
			if status := u.pass(); strings.Contains(strings.ToLower(status.Message), "abandoned") && !strings.Contains(status.Message, "has not started") {
				u.t.Errorf("%q, want no word of the step before", status.Message)
			}
			return
		}
	}
	u.t.Errorf("the node is not asked: %v, %s %q", u.done, u.in.Previous.Phase, u.in.Previous.Message)
}

// A step that a person gave up on the node is not asked again by the same
// request, whatever came between: only a retry or another request asks again
// (#223). For a hop, which drains the node, and for a cluster patch.
func TestDecide_AStepGivenUpIsAskedAgainByAPersonOnly(t *testing.T) {
	broken := errors.New("GET upgrade-graph.json: 503")
	for name, start := range map[string]func(t *testing.T) *asking{
		"hop": func(t *testing.T) *asking {
			return &asking{t: t, node: "cp-0", in: Input{Spec: target("v2.7.0"), Nodes: threeNodes("v2.5.0"), Graph: graph(t), Now: now}}
		},
		"hop of a single node": func(t *testing.T) *asking {
			return &asking{t: t, node: "cp-0", in: Input{Spec: target("v2.7.0"), Nodes: threeNodes("v2.5.0")[2:], Graph: graph(t), Now: now}}
		},
		"cluster patch": func(t *testing.T) *asking {
			return &asking{t: t, node: opNode, in: clusterStepInput(t)}
		},
		"cluster patch after its apply": func(t *testing.T) *asking {
			return &asking{t: t, node: opNode, in: clusterStepInput(t), manifest: wantedPatch, unsettled: "ComponentsFailed: metallb"}
		},
		"cluster patch, all of it applied": func(t *testing.T) *asking {
			return &asking{t: t, node: opNode, in: clusterStepInput(t), manifest: wantedPatch}
		},
	} {
		asked := func(t *testing.T) *asking {
			t.Helper()
			u := start(t)
			for range 4 {
				u.pass()
			}
			if u.annotations()[k4allv1alpha1.NodeUpgradeTargetAnnotation] == "" {
				t.Fatalf("the node was not asked: %v, %q", u.done, u.in.Previous.Message)
			}
			return u
		}
		for what, then := range map[string]func(u *asking){
			"and nothing else": func(*asking) {},
			"the graph cannot be read for one pass": func(u *asking) {
				u.pass()
				readable := u.in.Graph
				u.in.Graph, u.in.GraphErr = nil, broken
				u.pass()
				u.in.Graph, u.in.GraphErr = readable, nil
			},
			"while the graph cannot be read": func(u *asking) {
				readable := u.in.Graph
				u.in.Graph, u.in.GraphErr = nil, broken
				u.pass()
				u.pass()
				u.in.Graph, u.in.GraphErr = readable, nil
			},
			"a node joins and has not reported yet": func(u *asking) {
				u.pass()
				all := u.in.Nodes
				joined := node("w-9", "worker", "")
				joined.Annotations = map[string]string{}
				u.in.Nodes = append(slices.Clone(all), joined)
				u.pass()
				u.pass()
				u.in.Nodes = all
			},
			"a node joins, reports, and is behind the hop too": func(u *asking) {
				u.pass()
				all := u.in.Nodes
				joined := node("cp-00", "control", "")
				joined.Annotations = map[string]string{}
				u.in.Nodes = append(slices.Clone(all), joined)
				u.pass()
				u.in.Nodes = append(slices.Clone(all), node("cp-00", "control", all[0].Annotations[k4allv1alpha1.NodeReleaseAnnotation]))
				u.pass()
				u.pass()
				u.in.Nodes = all
			},
			"no status is left": func(u *asking) { u.in.Previous = k4allv1alpha1.ClusterUpgradeStatus{} },
		} {
			t.Run(name+", "+what, func(t *testing.T) {
				u := asked(t)
				u.giveUp()
				then(u)
				u.waits()
				u.in.Retry = true
				u.goesOn()
			})
		}
		t.Run(name+", the status after the request was lost", func(t *testing.T) {
			u := start(t)
			for range 4 {
				before := u.in.Previous
				u.pass()
				if u.annotations()[k4allv1alpha1.NodeUpgradeTargetAnnotation] != "" {
					u.in.Previous = before
					break
				}
			}
			u.giveUp()
			u.waits()
		})
		t.Run(name+", a Stop and the same request", func(t *testing.T) {
			u := asked(t)
			u.giveUp()
			u.waits()
			same := u.in.Spec
			u.in.Spec = target("")
			u.pass()
			if left := u.annotations()[k4allv1alpha1.NodeUpgradeAskedAnnotation]; left != "" {
				t.Errorf("upgrade-asked is %q after the Stop", left)
			}
			u.in.Spec = same
			if u.manifest != "" && u.unsettled == "" {
				if status := u.pass(); status.Phase != k4allv1alpha1.ClusterUpgradeSucceeded {
					t.Errorf("%s %q, want Succeeded: the cluster is at the target", status.Phase, status.Message)
				}
				return
			}
			u.goesOn()
		})
	}
}

// Another target is another request, also with no Stop between.
func TestDecide_AnotherTargetAsksAgain(t *testing.T) {
	u := &asking{t: t, node: "cp-0", in: Input{Spec: target("v2.7.0"), Nodes: threeNodes("v2.5.0"), Graph: graph(t), Now: now}}
	for range 4 {
		u.pass()
	}
	u.giveUp()
	u.waits()
	u.in.Spec = target(firstHop)
	u.goesOn()
	if asked := u.annotations()[k4allv1alpha1.NodeUpgradeAskedAnnotation]; asked != "v2.6.0 for v2.6.0" {
		t.Errorf("upgrade-asked is %q", asked)
	}
}

// The target is changed while the hop goes on, with no Stop: the hop belongs
// to the new request then, and so does giving it up. Also when both happen
// between two passes, and nothing tells which came first.
func TestDecide_AHopGivenUpAfterTheTargetWasChanged(t *testing.T) {
	for name, seen := range map[string]bool{"a pass sees the new target": true, "both between two passes": false} {
		t.Run(name, func(t *testing.T) {
			u := &asking{t: t, node: "cp-0", in: Input{Spec: target("v2.7.0"), Nodes: threeNodes("v2.5.0"), Graph: graph(t), Now: now}}
			for range 4 {
				u.pass()
			}
			u.annotations()[k4allv1alpha1.NodeUpgradePhaseAnnotation] = "STAGE"
			u.pass()
			u.in.Spec = target("v2.6.1")
			if seen {
				u.pass()
			}
			u.giveUp()
			u.waits()
			if asked := u.annotations()[k4allv1alpha1.NodeUpgradeAskedAnnotation]; asked != "v2.6.0 for v2.6.1" {
				t.Errorf("upgrade-asked is %q", asked)
			}
			u.in.Retry = true
			u.goesOn()
		})
	}
}

// The cluster patch was given up, and then applied another way (k4all-upgrade
// by hand, or its timer): the step is done, and nothing is left to give up.
func TestDecide_AStepGivenUpAndDoneAnotherWay(t *testing.T) {
	u := &asking{t: t, node: opNode, in: clusterStepInput(t)}
	u.pass()
	u.giveUp()
	u.waits()
	delete(u.annotations(), k4allv1alpha1.NodeUpgradePhaseAnnotation)
	delete(u.annotations(), k4allv1alpha1.NodeUpgradeMessageAnnotation)
	u.in.ManifestRelease = wantedPatch
	u.pass()
	expectPhase(t, u.in.Previous, k4allv1alpha1.ClusterUpgradeSucceeded, "")
	if left := u.annotations()[k4allv1alpha1.NodeUpgradeAskedAnnotation]; left != "" {
		t.Errorf("upgrade-asked is still %q", left)
	}
}

// So is a hop: the upgrade goes on with the next node.
func TestDecide_AHopGivenUpAndDoneAnotherWay(t *testing.T) {
	u := &asking{t: t, node: "cp-0", in: Input{Spec: target("v2.7.0"), Nodes: threeNodes("v2.5.0"), Graph: graph(t), Now: now}}
	for range 4 {
		u.pass()
	}
	u.giveUp()
	u.waits()
	on := u.annotations()
	delete(on, k4allv1alpha1.NodeUpgradePhaseAnnotation)
	delete(on, k4allv1alpha1.NodeUpgradeCordonedAnnotation)
	on[k4allv1alpha1.NodeReleaseAnnotation] = firstHop
	status, actions := Decide(u.in)
	expectActions(t, actions, Action{Kind: ForgetAsked, Node: "cp-0"}, Action{Kind: Cordon, Node: "cp-1"})
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, "")
}

// The same with the operator's cordon still on the node, as k4all-upgrade
// leaves it: it comes off, with no drain, also with no graph for a pass, on a
// retry, and when it was the only node.
func TestDecide_AHopGivenUpAndDoneByHand(t *testing.T) {
	for name, tc := range map[string]struct {
		nodes          []Node
		noGraph, retry bool
	}{
		"three nodes": {nodes: threeNodes("v2.5.0")}, "one node": {nodes: []Node{node(opNode, "bootstrap", "v2.5.0")}},
		"no graph": {nodes: threeNodes("v2.5.0"), noGraph: true}, "a retry": {nodes: threeNodes("v2.5.0"), retry: true},
	} {
		t.Run(name, func(t *testing.T) {
			u := &asking{t: t, node: opNode, in: Input{Spec: target("v2.7.0"), Nodes: tc.nodes, Graph: graph(t), Now: now}}
			for range 4 {
				u.pass()
			}
			u.giveUp()
			u.waits()
			on := u.annotations()
			delete(on, k4allv1alpha1.NodeUpgradePhaseAnnotation)
			on[k4allv1alpha1.NodeReleaseAnnotation] = firstHop
			u.in.Pods = map[string][]Pod{opNode: appPods(1, now)}
			if on[k4allv1alpha1.NodeUpgradeCordonedAnnotation] == "" {
				t.Fatal("the operator's cordon is gone: the test shows nothing")
			}
			if u.in.Retry = tc.retry; tc.noGraph {
				u.in.Graph, u.in.GraphErr = nil, errors.New("503")
			}
			status, actions := Decide(u.in)
			expectActions(t, actions, Action{Kind: Finish, Node: opNode})
			if status.Phase != k4allv1alpha1.ClusterUpgradeProgressing {
				t.Errorf("%s %q, want the upgrade to go on", status.Phase, status.Message)
			}
			if n := status.Nodes[0]; n.Name != opNode || n.Phase != k4allv1alpha1.NodeUpgradeDone || n.CompletedAt == nil {
				t.Errorf("%+v, want it Done", n)
			}
		})
	}
}

// The last hop before a cluster patch is given up after the reboot: its node
// runs the release, and the cluster patch is not asked for all the same.
func TestDecide_NoClusterPatchAfterAHopGivenUp(t *testing.T) {
	const last = nodePatch
	u := &asking{t: t, node: "cp-0", in: Input{Spec: target(newestPatch), Nodes: []Node{node("cp-0", "bootstrap", imageRelease)},
		ManifestRelease: imageRelease, Graph: graph28(t), Now: now}}
	u.pass()
	u.annotations()[k4allv1alpha1.NodeUpgradePhaseAnnotation] = hostSync
	u.pass()
	u.annotations()[k4allv1alpha1.NodeReleaseAnnotation], u.in.ManifestRelease = last, last
	u.giveUp()
	u.pass()
	if u.in.Previous.Phase != k4allv1alpha1.ClusterUpgradeFailed {
		t.Errorf("%s %q in the pass that lets the node go, want Failed", u.in.Previous.Phase, u.in.Previous.Message)
	}
	u.waits()
	u.in.Retry = true
	u.goesOn()
	if asked := u.annotations()[k4allv1alpha1.NodeUpgradeTargetAnnotation]; asked != u.in.Spec.TargetRelease {
		t.Errorf("asked for %q, want the cluster patch", asked)
	}
}

// The last hop is given up after the reboot, before the sync: its node runs the
// target and the cluster does not. The upgrade says so, and what to do, until the
// manifest is there; a retry has no hop to ask for (#256).
func TestDecide_TheLastHopGivenUpBeforeItsSync(t *testing.T) {
	const last = nodePatch
	for name, tc := range map[string]struct {
		manifest string // before the hop
		noSync   bool   // the release syncs no manifest
		role     string
		want     k4allv1alpha1.ClusterUpgradePhase
		says     string // when it is Failed, "": the hop was abandoned there
	}{
		"before the sync":        {manifest: imageRelease, role: "bootstrap", want: k4allv1alpha1.ClusterUpgradeFailed},
		"after the sync":         {manifest: last, role: "bootstrap", want: k4allv1alpha1.ClusterUpgradeSucceeded},
		"the release syncs none": {manifest: imageRelease, noSync: true, role: "bootstrap", want: k4allv1alpha1.ClusterUpgradeSucceeded},
		"on a node that syncs none": {manifest: imageRelease, role: "control", want: k4allv1alpha1.ClusterUpgradeFailed,
			says: "no node applied the release manifest. To update them, run on cp-0: sudo k4all-upgrade sync-manifest"},
		"the manifest names no release":  {manifest: "", role: "bootstrap", want: k4allv1alpha1.ClusterUpgradeSucceeded},
		"the manifest is another's work": {manifest: "main", role: "bootstrap", want: k4allv1alpha1.ClusterUpgradeSucceeded},
	} {
		t.Run(name, func(t *testing.T) {
			g := graph28(t)
			for i := range g.Releases {
				if g.Releases[i].Version == last {
					g.Releases[i].SyncManifest = !tc.noSync
				}
			}
			u := &asking{t: t, node: "cp-0", in: Input{Spec: target(last), Nodes: []Node{node("cp-0", tc.role, imageRelease)},
				ManifestRelease: tc.manifest, Graph: g, Now: now}}
			for range 4 {
				u.pass()
			}
			if u.annotations()[k4allv1alpha1.NodeUpgradeTargetAnnotation] != last {
				t.Fatalf("the node was not asked: %v, %q", u.done, u.in.Previous.Message)
			}
			u.annotations()[k4allv1alpha1.NodeReleaseAnnotation] = last
			u.giveUp()
			says := func(when string, want k4allv1alpha1.ClusterUpgradePhase) {
				t.Helper()
				for range 3 {
					status := u.pass()
					if told := strings.Contains(status.Message, cmp.Or(tc.says,
						"on cp-0 before they were updated. To update them, run there: sudo k4all-upgrade sync-manifest")); status.Phase != want ||
						told != (want == k4allv1alpha1.ClusterUpgradeFailed) {
						t.Fatalf("%s: %s %q, want %s", when, status.Phase, status.Message, want)
					}
				}
				if on := u.annotations(); on[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != "" || on[k4allv1alpha1.NodeUpgradeTargetAnnotation] != "" {
					t.Errorf("%s: the node is not let go: %v", when, on)
				}
			}
			says("given up", tc.want)
			if tc.want != k4allv1alpha1.ClusterUpgradeFailed {
				return
			}
			c := meta.FindStatusCondition(u.in.Previous.Conditions, k4allv1alpha1.ConditionFailed)
			if c == nil || c.Status != metav1.ConditionTrue || c.Reason != reasonNotSynced {
				t.Errorf("the condition Failed is %+v", c)
			}
			u.in.Retry = true
			says("a retry", k4allv1alpha1.ClusterUpgradeFailed)
			u.in.ManifestRelease = last
			says("synced by hand", k4allv1alpha1.ClusterUpgradeSucceeded)
			if left := u.annotations()[k4allv1alpha1.NodeUpgradeAskedAnnotation]; left != "" {
				t.Errorf("upgrade-asked is still %q", left)
			}
		})
	}
}

// The status of the pass that ended a hop is lost, and the patch that asks for
// the next one fails once: the last status still has the node in its hop, and
// nobody gave anything up.
func TestDecide_ALostStatusIsNoStepGivenUp(t *testing.T) {
	u := &asking{t: t, node: "cp-0", in: Input{Spec: target("v2.7.0"), Nodes: []Node{node("cp-0", "bootstrap", "v2.5.0")}, Graph: graph(t), Now: now}}
	u.pass()
	on := u.annotations()
	on[k4allv1alpha1.NodeUpgradePhaseAnnotation] = "COMMIT"
	u.pass()
	delete(on, k4allv1alpha1.NodeUpgradePhaseAnnotation)
	on[k4allv1alpha1.NodeUpgradeDoneAnnotation], on[k4allv1alpha1.NodeReleaseAnnotation] = firstHop, firstHop
	u.decide() // Finish
	delete(on, k4allv1alpha1.NodeUpgradeDoneAnnotation)
	u.decide() // Cordon and SetTarget: the second patch fails
	delete(on, k4allv1alpha1.NodeUpgradeTargetAnnotation)
	delete(on, k4allv1alpha1.NodeUpgradeAskedAnnotation)
	u.goesOn()
}

// An older operator asked the node, and wrote no upgrade-asked: this one
// writes it while the step goes on, and else the last status tells that the
// step was given up, also over a graph that cannot be read or a node that has
// not reported.
func TestDecide_AStepGivenUpUnderAnOlderOperator(t *testing.T) {
	u := &asking{t: t, node: "cp-0", in: Input{Spec: target("v2.7.0"), Nodes: threeNodes("v2.5.0"), Graph: graph(t), Now: now}}
	for range 4 {
		u.pass()
	}
	delete(u.annotations(), k4allv1alpha1.NodeUpgradeAskedAnnotation)
	u.giveUp()
	u.waits()
	readable := u.in.Graph
	u.in.Graph, u.in.GraphErr = nil, errors.New("GET upgrade-graph.json: 503")
	u.pass()
	u.in.Graph, u.in.GraphErr = readable, nil
	u.waits()
	all := u.in.Nodes
	joined := node("w-9", "worker", "")
	joined.Annotations = map[string]string{}
	u.in.Nodes = append(slices.Clone(all), joined)
	u.pass()
	u.in.Nodes = all
	u.waits()
	u.in.Retry = true
	u.goesOn()

	delete(u.annotations(), k4allv1alpha1.NodeUpgradeAskedAnnotation)
	u.pass()
	if asked := u.annotations()[k4allv1alpha1.NodeUpgradeAskedAnnotation]; asked != "v2.6.0 for v2.7.0" {
		t.Errorf("upgrade-asked is %q in the middle of the hop", asked)
	}
}

// What k4all-upgrade writes on the node while the sync of an abandoned hop is
// missing (sync_pending_message), alone or before the word of the abandoned hop.
const syncIsPending = "the ReleaseManifest of " + nodePatch + " is not synced: its hop was abandoned after the reboot. " +
	"Run `sudo k4all-upgrade sync-manifest` on this node, or `k4all-upgrade clear-hold --sync-done` once it was synced otherwise"

// The sync was given up after the manifest was written, for a component that
// failed: the cluster names the release, and the node takes no hop before the
// sync. The node's own word counts, however the hop came to its end.
func TestDecide_TheNodeSaysThatItsSyncIsMissing(t *testing.T) {
	const failed = "ComponentsFailed: metallb"
	blocked := streamUpTo(t, nodePatch, true)
	for name, tc := range map[string]struct {
		message, phase, manifest, unsettled string
		role                                string
		graph                               *upgradegraph.Graph
		says                                string // "": Succeeded
	}{
		"a component failed":         {message: syncIsPending + "; hop abandoned", phase: hostAbandoned, unsettled: failed, says: "had ended (" + failed + "). To finish it, run there: "},
		"the component is well now":  {message: syncIsPending, phase: hostAbandoned, says: "had ended. To finish it, run there: "},
		"the node forgot the hop":    {message: syncIsPending, says: "had ended. To finish it"},
		"a hop by hand, not synced":  {message: syncIsPending, manifest: imageRelease, says: "are still those of " + imageRelease},
		"the release is blocked":     {message: syncIsPending, graph: blocked, says: "had ended. To finish it"},
		"synced since":               {message: "hop abandoned with `k4all-upgrade clear-hold --abandon`", phase: hostAbandoned, unsettled: failed},
		"on a control plane":         {message: syncIsPending, role: "control", unsettled: failed, says: "abandoned on cp-0 before the update of the cluster's components had ended (" + failed + ")"},
		"a component failed, no hop": {unsettled: failed},
	} {
		t.Run(name, func(t *testing.T) {
			n := node("cp-0", cmp.Or(tc.role, "bootstrap"), nodePatch)
			n.Annotations[k4allv1alpha1.NodeUpgradeMessageAnnotation] = tc.message
			n.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation] = tc.phase
			g := tc.graph
			if g == nil {
				g = streamUpTo(t, nodePatch, false)
			}
			for i := range g.Releases {
				g.Releases[i].SyncManifest = true
			}
			status, actions := Decide(Input{Spec: target(nodePatch), Nodes: []Node{n}, ManifestRelease: cmp.Or(tc.manifest, nodePatch),
				ManifestUnsettled: tc.unsettled, Graph: g, Now: now})
			want := k4allv1alpha1.ClusterUpgradeSucceeded
			if tc.says != "" {
				want = k4allv1alpha1.ClusterUpgradeFailed
			}
			if status.Phase != want || !strings.Contains(status.Message, tc.says) || len(actions) != 0 {
				t.Errorf("%s %q, %v; want %s %q", status.Phase, status.Message, actions, want, tc.says)
			}
		})
	}
}

// The target is raised while the sync of the last hop is missing: the node, which
// takes no hop, is not cordoned and drained for nothing. A node that has the hop
// behind it holds nobody, and the hop starts once the sync is made up for.
func TestDecide_NoHopForANodeThatWaitsForItsSync(t *testing.T) {
	g := streamUpTo(t, newMinor, false)
	in := Input{Spec: target(newMinor), Nodes: threeNodes(nodePatch), ManifestRelease: nodePatch, Graph: g, Now: now}
	i := slices.IndexFunc(in.Nodes, func(n Node) bool { return n.Annotations[k4allv1alpha1.NodeTypeAnnotation] == "bootstrap" })
	boot := in.Nodes[i].Annotations
	boot[k4allv1alpha1.NodeUpgradeMessageAnnotation] = syncIsPending
	status, actions := Decide(in)
	c := meta.FindStatusCondition(status.Conditions, k4allv1alpha1.ConditionFailed)
	if len(actions) != 0 || status.Phase != k4allv1alpha1.ClusterUpgradeFailed || c == nil || c.Reason != reasonNotSynced ||
		!strings.HasPrefix(status.Message, in.Nodes[i].Name+" does not start the hop to v2.9.0: its last hop was abandoned before") ||
		!strings.HasSuffix(status.Message, "run there: sudo k4all-upgrade sync-manifest") {
		t.Errorf("%s %q, %v, %+v", status.Phase, status.Message, actions, c)
	}
	delete(boot, k4allv1alpha1.NodeUpgradeMessageAnnotation)
	in.Previous = status
	if status, actions = Decide(in); len(actions) != 1 || actions[0].Kind != Cordon || status.Phase != k4allv1alpha1.ClusterUpgradeProgressing {
		t.Errorf("the sync is made up for: %s %q, %v", status.Phase, status.Message, actions)
	}
	boot[k4allv1alpha1.NodeReleaseAnnotation], boot[k4allv1alpha1.NodeUpgradeMessageAnnotation] = newMinor, syncIsPending
	if status, actions = Decide(in); len(actions) != 1 || actions[0].Kind != Cordon {
		t.Errorf("the others go on: %s %q, %v", status.Phase, status.Message, actions)
	}
}

// The bootstrap node gives its hop up during the sync and is still the operator's
// (not let go yet). A retry, or another target, does not drain it while its sync is
// missing. Once that is made up for, a retry asks it at once: it runs the release.
func TestDecide_ARetryDoesNotDrainANodeThatWaitsForItsSync(t *testing.T) {
	for name, then := range map[string]func(in *Input){
		"a retry":          func(in *Input) { in.Retry = true },
		"a target further": func(in *Input) { in.Spec.TargetRelease = newMinor },
		"nothing":          func(*Input) {},
	} {
		t.Run(name, func(t *testing.T) {
			u := &asking{t: t, node: "cp-0", in: Input{Spec: target(nodePatch), Nodes: threeNodes(imageRelease),
				ManifestRelease: imageRelease, Graph: streamUpTo(t, newMinor, false), Now: now}}
			for range 4 {
				u.pass()
			}
			on := u.annotations()
			if on[k4allv1alpha1.NodeUpgradeTargetAnnotation] != nodePatch {
				t.Fatalf("the node was not asked: %v, %q", u.done, u.in.Previous.Message)
			}
			on[k4allv1alpha1.NodeReleaseAnnotation] = nodePatch
			on[k4allv1alpha1.NodeUpgradeCordonedAnnotation] = k4allv1alpha1.NodeCordonReleased
			u.giveUp()
			on[k4allv1alpha1.NodeUpgradeMessageAnnotation] = syncIsPending
			u.pass()
			then(&u.in)
			for range 4 {
				status := u.pass()
				if status.Phase != k4allv1alpha1.ClusterUpgradeFailed || !strings.Contains(status.Message, "sudo k4all-upgrade sync-manifest") {
					t.Errorf("%s %q, want Failed with the command", status.Phase, status.Message)
				}
			}
			for _, kind := range []ActionKind{Cordon, Evict, SetTarget} {
				if slices.Contains(u.done, kind) {
					t.Fatalf("done on a node that takes no hop: %v", u.done)
				}
			}
			// sync-manifest ran on the node.
			on[k4allv1alpha1.NodeUpgradeMessageAnnotation] = "hop abandoned"
			u.in.ManifestRelease, u.in.Retry = nodePatch, true
			u.pass()
			if slices.Contains(u.done, Evict) || !slices.Contains(u.done, SetTarget) || on[k4allv1alpha1.NodeUpgradeTargetAnnotation] != nodePatch {
				t.Errorf("after the sync: %v, asked for %q; %q", u.done, on[k4allv1alpha1.NodeUpgradeTargetAnnotation], u.in.Previous.Message)
			}
		})
	}
}
