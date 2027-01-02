package clusterupgrade

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/readiness"
)

// The operator's version that does not get Ready, and why it did not.
const (
	badOperator = "v0.10.1"
	whyBad      = "k4all-operator v0.10.1 did not get Ready: a right is missing"
)

// backAgo is the update to badOperator after tries tries that failed, whose
// last way back was over ago before now.
func backAgo(release string, tries int32, ago time.Duration) *k4allv1alpha1.OperatorWentBack {
	done := metav1.NewTime(now.Add(-ago))
	o := &k4allv1alpha1.OperatorWentBack{Version: badOperator, Hash: "abc", Release: release, Tries: tries, At: done, DoneAt: &done}
	for range tries {
		o.Reasons, o.Message = append(o.Reasons, "a right is missing"), whyBad
	}
	return o
}

// syncing is the cluster step to wantedPatch whose sync wrote the entry of
// badOperator, with the node's phase, after o.
func syncing(t *testing.T, phase string, o *k4allv1alpha1.OperatorWentBack) Input {
	t.Helper()
	in := asked(t, k4allv1alpha1.NodeUpgradePhaseAnnotation, phase)
	in.Previous, _ = Decide(in)
	in.Now, in.Operator = now, o
	return in
}

// byHand is a cluster that nothing is asked of here: k4all-upgrade on a node
// syncs a release by itself.
func byHand(t *testing.T, o *k4allv1alpha1.OperatorWentBack) Input {
	t.Helper()
	in := clusterStepInput(t)
	in.Spec, in.Operator = k4allv1alpha1.ClusterUpgradeSpec{}, o
	annotate(t, &in, opNode, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostSync)
	return in
}

func tryNumber(n int32) Action {
	return Action{Kind: TryOperator, Node: opNode, Release: badOperator, Try: n}
}

// retried is a person's retry, and anew a new request.
var (
	retried = Action{Kind: TryOperator, Release: badOperator}
	anew    = Action{Kind: ForgetTries, Release: badOperator}
)

// startedAgain is the update to badOperator that a person's retry of the upgrade
// started again, and whose first try has not begun.
func startedAgain() *k4allv1alpha1.OperatorWentBack {
	o := backAgo(wantedPatch, 0, 0)
	o.WaitsForUpgrade = true
	return o
}

// Between two tries the upgrade is Progressing and says why the last one
// failed and when the next one starts; that is 15 minutes after the way back.
// After the third it is Failed, and only a person starts it again.
func TestDecide_TheTriesOfTheOperatorsUpdate(t *testing.T) {
	trying := backAgo(wantedPatch, 1, time.Hour)
	trying.Tries = 2
	goingBack := backAgo(wantedPatch, 1, time.Hour)
	goingBack.DoneAt = nil
	notOver := startedAgain()
	notOver.DoneAt = nil
	for _, tc := range []struct {
		name    string
		in      Input
		phase   k4allv1alpha1.ClusterUpgradePhase
		says    []string
		actions []Action
	}{
		{"the way back is not over", syncing(t, hostSync, goingBack), k4allv1alpha1.ClusterUpgradeProgressing,
			[]string{"try 2 of 3", "starts 15 minutes after the way back, which is not over"}, nil},
		{"the way back is not over, and a person started again", syncing(t, hostSync, notOver), k4allv1alpha1.ClusterUpgradeProgressing,
			[]string{"try 1 of 3 of k4all-operator v0.10.1 starts when the way back is over"}, nil},
		{"the pause", syncing(t, hostSync, backAgo(wantedPatch, 1, 14*time.Minute)), k4allv1alpha1.ClusterUpgradeProgressing,
			[]string{"try 2 of 3 of k4all-operator v0.10.1 starts at 2026-11-21T02:31:00Z"}, nil},
		{"the pause is over", syncing(t, hostSync, backAgo(wantedPatch, 1, 15*time.Minute)), k4allv1alpha1.ClusterUpgradeProgressing,
			[]string{"try 2 of 3 of k4all-operator v0.10.1 starts now"}, []Action{tryNumber(2)}},
		{"the third", syncing(t, hostSync, backAgo(wantedPatch, 2, 15*time.Minute)), k4allv1alpha1.ClusterUpgradeProgressing,
			[]string{"try 3 of 3"}, []Action{tryNumber(3)}},
		{"a try runs", syncing(t, hostSync, trying), k4allv1alpha1.ClusterUpgradeProgressing, []string{"try 2 of 3", " runs"}, nil},
		{"the third failed", syncing(t, hostSync, backAgo(wantedPatch, 3, time.Hour)), k4allv1alpha1.ClusterUpgradeFailed,
			[]string{"not tried again by itself", "k4all.magesgate.com/retry=now"}, nil},
		{"a person starts again: no pause", syncing(t, hostSync, startedAgain()), k4allv1alpha1.ClusterUpgradeProgressing,
			[]string{"try 1 of 3"}, []Action{tryNumber(1)}},
		{"k4all-upgrade by itself, the pause", byHand(t, backAgo("", 1, time.Minute)), k4allv1alpha1.ClusterUpgradeProgressing,
			[]string{"try 2 of 3", "starts at"}, nil},
		{"k4all-upgrade by itself, due", byHand(t, backAgo("", 1, time.Hour)), k4allv1alpha1.ClusterUpgradeProgressing,
			[]string{"try 2 of 3"}, []Action{tryNumber(2)}},
		{"k4all-upgrade by itself, the third failed", byHand(t, backAgo("", 3, time.Hour)), k4allv1alpha1.ClusterUpgradeFailed,
			[]string{"not tried again by itself"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, actions := Decide(tc.in)
			if status.Phase != tc.phase {
				t.Errorf("phase %s, want %s", status.Phase, tc.phase)
			}
			if tc.in.Operator.Message != "" {
				tc.says = append(tc.says, whyBad)
			}
			for _, want := range tc.says {
				if !strings.Contains(status.Message, want) {
					t.Errorf("the message does not say %q: %s", want, status.Message)
				}
			}
			expectActions(t, actions, tc.actions...)
			c := condition(status, k4allv1alpha1.ConditionFailed)
			if failed := tc.phase == k4allv1alpha1.ClusterUpgradeFailed; c == nil || (c.Status == metav1.ConditionTrue) != failed ||
				failed && c.Reason != k4allv1alpha1.ConditionOperatorWentBack {
				t.Errorf("condition Failed: %+v", c)
			}
			if due := len(tc.actions) > 0; (PlanReadiness(tc.in).Sync == opNode) != due {
				t.Errorf("the readiness check before a try: %+v, want one %v", PlanReadiness(tc.in), due)
			}
		})
	}
}

// A try that is due asks what a start asks: what holds the upgrade holds it,
// and it starts when that is over. A release that is blocked gets none.
func TestDecide_ATryAsksWhatAStartAsks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Input)
		phase  k4allv1alpha1.ClusterUpgradePhase
		says   string
	}{
		{"blocked", func(in *Input) {
			in.Graph = stream28(t, cp("v2.8.1", imageRelease, false), cp(wantedPatch, imageRelease, true))
		}, k4allv1alpha1.ClusterUpgradeFailed, "not tried again: the upgrade graph blocks v2.8.2 now"},
		{"not in the graph any more", func(in *Input) { in.Graph = stream28(t, cp("v2.8.1", imageRelease, false)) },
			k4allv1alpha1.ClusterUpgradeFailed, "no longer lists v2.8.2"},
		{"no graph", func(in *Input) { in.Graph, in.GraphErr = nil, errors.New("no route") },
			k4allv1alpha1.ClusterUpgradeProgressing, "waits: cannot read the upgrade graph: no route"},
		{"paused", func(in *Input) { in.Spec.Paused = true }, k4allv1alpha1.ClusterUpgradePaused, "the upgrade is paused"},
		{"stopped", func(in *Input) { in.Spec.TargetRelease = "" }, k4allv1alpha1.ClusterUpgradeProgressing, "nothing asks for v2.8.2 any more"},
		{"another target", func(in *Input) { in.Spec.TargetRelease = "v2.8.1" }, k4allv1alpha1.ClusterUpgradeProgressing, "nothing asks for v2.8.2 any more"},
		{"a node is not Ready", func(in *Input) { in.Nodes[0].Ready = false }, k4allv1alpha1.ClusterUpgradeProgressing, "waits: waiting for w-0 to be Ready"},
		{"a node joined on an older release", func(in *Input) {
			in.Nodes[0].Annotations[k4allv1alpha1.NodeReleaseAnnotation] = "v2.7.8"
		}, k4allv1alpha1.ClusterUpgradeProgressing, "waits: node w-0 reports v2.7.8"},
		{"a network change", func(in *Input) { in.NetworkBusy = "NetworkBridge br-main changes" }, k4allv1alpha1.ClusterUpgradeProgressing, "waits: NetworkBridge br-main changes"},
		{"a control plane joins", func(in *Input) { in.JoinBusy = "cp-3 joins" }, k4allv1alpha1.ClusterUpgradeProgressing, "waits: cp-3 joins"},
		{"a finding of the cluster that blocks", func(in *Input) {
			in.Readiness = &readiness.Result{Cluster: []readiness.Finding{{Finding: k4allv1alpha1.Finding{
				Kind: readiness.KindCephNotHealthy, Severity: k4allv1alpha1.FindingBlocks, Message: "Ceph is HEALTH_ERR"}}}}
		}, k4allv1alpha1.ClusterUpgradeProgressing, "waits: held by the cluster: "},
	} {
		// The second try, and the first one after a person's retry.
		for name, o := range map[string]*k4allv1alpha1.OperatorWentBack{"": backAgo(wantedPatch, 1, time.Hour), ", after a retry": startedAgain()} {
			t.Run(tc.name+name, func(t *testing.T) {
				in := syncing(t, hostSync, o)
				tc.change(&in)
				status, actions := Decide(in)
				if status.Phase != tc.phase || !strings.Contains(status.Message, tc.says) || !strings.Contains(status.Message, o.Message) {
					t.Errorf("%s: %s, want %s with %q", status.Phase, status.Message, tc.phase, tc.says)
				}
				expectActions(t, actions)
			})
		}
	}

	// The same for a release that k4all-upgrade took by itself, as far as it
	// is known here.
	in := byHand(t, backAgo("", 1, time.Hour))
	in.Spec.Paused = true
	status, actions := Decide(in)
	if status.Phase != k4allv1alpha1.ClusterUpgradePaused {
		t.Errorf("paused, with nothing asked for: %s (%s)", status.Phase, status.Message)
	}
	expectActions(t, actions)
}

// The manifest of a node release is synced by the first node that runs it: the
// others are behind, and that holds no try.
func TestDecide_ATryInTheSyncOfAHop(t *testing.T) {
	in := clusterStepInput(t)
	in.Spec = target(nodePatch)
	in.Nodes = nodesAt(nodePatch, imageRelease, imageRelease)
	in.Operator = backAgo(nodePatch, 1, time.Hour)
	annotate(t, &in, opNode, k4allv1alpha1.NodeUpgradeTargetAnnotation, nodePatch, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostSync,
		k4allv1alpha1.NodeUpgradeCordonedAnnotation, k4allv1alpha1.NodeCordonReleased)
	status, actions := Decide(in)
	if status.Phase != k4allv1alpha1.ClusterUpgradeProgressing || !strings.Contains(status.Message, "try 2 of 3") {
		t.Errorf("%s: %s", status.Phase, status.Message)
	}
	expectActions(t, actions, tryNumber(2))
}

// notRunning is what k4all-upgrade says of the HOLD after its time limit, which
// is between the second try and the third.
const notRunning = "k4all-operator " + badOperator + " not running after 45 minutes (state Installed): " + whyBad +
	". That was try 2 of 3: the next one starts 15 minutes after the way back"

// inHold is the sync of wantedPatch, or with hop that of the node release
// nodePatch, in HOLD for why, after tries tries that failed.
func inHold(t *testing.T, hop bool, tries int32, why string) Input {
	t.Helper()
	if !hop {
		in := syncing(t, hostHold, backAgo(wantedPatch, tries, time.Hour))
		in.Now = in.Now.Add(2 * time.Minute) // the agent has read the request
		annotate(t, &in, opNode, k4allv1alpha1.NodeUpgradeMessageAnnotation, "cluster patch "+wantedPatch+": "+why)
		return in
	}
	in := clusterStepInput(t)
	in.Spec = target(nodePatch)
	in.Nodes = nodesAt(nodePatch, imageRelease, imageRelease)
	in.Operator = backAgo(nodePatch, tries, time.Hour)
	annotate(t, &in, opNode, k4allv1alpha1.NodeUpgradeTargetAnnotation, nodePatch, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostHold,
		k4allv1alpha1.NodeUpgradeCordonedAnnotation, k4allv1alpha1.NodeCordonReleased, k4allv1alpha1.NodeUpgradeMessageAnnotation, why)
	return in
}

// expectNoOldText checks that nothing in the status is from what k4all-upgrade
// said of its HOLD.
func expectNoOldText(t *testing.T, status k4allv1alpha1.ClusterUpgradeStatus) {
	t.Helper()
	said := status.Message + "\n" + nodeStatus(t, status, opNode).Message
	for _, c := range status.Conditions {
		said += "\n" + c.Message
	}
	if strings.Contains(said, "45 minutes") || strings.Contains(said, "the next one starts") {
		t.Errorf("the text of k4all-upgrade is still there: %s", said)
	}
}

// k4all-upgrade stops waiting before the third try, in HOLD. The tries go on,
// and the upgrade says what is left to do there. After the last one it is
// Failed because of them and not of the HOLD, and says what a person does, in
// that order; a retry starts at zero with the node in HOLD.
func TestDecide_TheTriesGoOnWhileTheNodeIsInHold(t *testing.T) {
	const onTheNode = "k4all-upgrade on " + opNode + " has stopped waiting for k4all-operator v0.10.1 (HOLD): once that version runs, " +
		"run there: sudo k4all-upgrade clear-hold && sudo k4all-upgrade resume"
	for _, hop := range []bool{false, true} {
		t.Run(fmt.Sprintf("hop %v", hop), func(t *testing.T) {
			status, actions := Decide(inHold(t, hop, 2, notRunning))
			if status.Phase != k4allv1alpha1.ClusterUpgradeProgressing || !strings.Contains(status.Message, "try 3 of 3") ||
				!strings.HasSuffix(status.Message, "; "+onTheNode) {
				t.Errorf("before the third try: %s: %s", status.Phase, status.Message)
			}
			expectNoOldText(t, status)
			expectActions(t, actions, tryNumber(3))

			in := inHold(t, hop, 3, notRunning)
			status, actions = Decide(in)
			const want = whyBad + "; it is not tried again by itself; a newer version is. To try it again, once the cause is gone: " +
				"kubectl annotate clusterupgrade k4all k4all.magesgate.com/retry=now --overwrite; " + onTheNode
			if status.Phase != k4allv1alpha1.ClusterUpgradeFailed || status.Message != want {
				t.Errorf("after the third: %s: %s\nwant %s", status.Phase, status.Message, want)
			}
			if c := condition(status, k4allv1alpha1.ConditionFailed); c == nil || c.Status != metav1.ConditionTrue ||
				c.Reason != k4allv1alpha1.ConditionOperatorWentBack || c.Message != want {
				t.Errorf("condition Failed after the third: %+v", c)
			}
			if n := nodeStatus(t, status, opNode); n.Phase != k4allv1alpha1.NodeUpgradeFailed ||
				n.Reason != k4allv1alpha1.NodeReasonHostHold || n.Message != onTheNode {
				t.Errorf("the node after the third: %+v", n)
			}
			expectNoOldText(t, status)
			expectActions(t, actions)

			in.Retry = true
			status, actions = Decide(in)
			if status.Phase != k4allv1alpha1.ClusterUpgradeProgressing {
				t.Errorf("a retry: %s: %s", status.Phase, status.Message)
			}
			expectActions(t, actions, retried)
			in.Retry, in.Operator = false, startedAgain()
			in.Operator.Release = in.Spec.TargetRelease
			_, actions = Decide(in)
			expectActions(t, actions, tryNumber(1))
		})
	}
}

// A HOLD for another cause is shown as it is with no way back on record.
func TestDecide_AHoldForAnotherCauseIsNotOfTheTries(t *testing.T) {
	rejected := string(k4allv1alpha1.NodeReasonTargetRejected)
	for _, tc := range []struct{ name, why, reason string }{
		{"the API server", "kubectl get releasemanifest failed: connection refused", ""},
		{"another version", "k4all-operator v0.10.2 not running after 45 minutes (state Upgrading)", ""},
		{"other components", "components failed after the sync: cilium", ""},
		{"no message", "", ""},
		{"the request is refused", "upgrade-target: not for this node", rejected},
	} {
		for _, hop := range []bool{false, true} {
			for _, tries := range []int32{0, 1, 3} {
				t.Run(fmt.Sprintf("%s, hop %v, %d tries", tc.name, hop, tries), func(t *testing.T) {
					in := inHold(t, hop, tries, tc.why)
					want := string(k4allv1alpha1.NodeReasonHostHold)
					if tc.reason != "" {
						annotate(t, &in, opNode, k4allv1alpha1.NodeUpgradeReasonAnnotation, tc.reason)
						want = tc.reason
					}
					status, actions := Decide(in)
					expectActions(t, actions)
					in.Operator = nil
					if without, _ := Decide(in); !reflect.DeepEqual(status, without) {
						t.Errorf("%+v\nwithout a way back: %+v", status, without)
					}
					if c := condition(status, k4allv1alpha1.ConditionFailed); c == nil || c.Status != metav1.ConditionTrue || c.Reason != want {
						t.Errorf("condition Failed: %+v, want %s", c, want)
					}
				})
			}
		}
	}
}

// Nothing tries a release again that is blocked, or that nobody asks for any
// more: the HOLD of its hop, which stays, is not said to wait for a version.
func TestDecide_AHopInHoldWhoseTriesEnd(t *testing.T) {
	for _, tc := range []struct {
		name, says, reason string
		change             func(*Input)
	}{
		{"blocked", "not tried again: the upgrade graph blocks " + nodePatch + " now", k4allv1alpha1.ConditionOperatorWentBack,
			func(in *Input) { in.Graph = blocked283(t) }},
		{"stopped", "nothing asks for " + nodePatch + " any more", string(k4allv1alpha1.NodeReasonHostHold),
			func(in *Input) { in.Spec.TargetRelease = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := inHold(t, true, 2, notRunning)
			tc.change(&in)
			status, actions := Decide(in)
			if status.Phase != k4allv1alpha1.ClusterUpgradeFailed || !strings.HasPrefix(status.Message, whyBad) ||
				!strings.Contains(status.Message, tc.says) || !strings.HasSuffix(status.Message, "node "+opNode+" is in HOLD: "+holdWayOut) {
				t.Errorf("%s: %s", status.Phase, status.Message)
			}
			if c := condition(status, k4allv1alpha1.ConditionFailed); c == nil || c.Reason != tc.reason {
				t.Errorf("condition Failed: %+v, want %s", c, tc.reason)
			}
			expectNoOldText(t, status)
			expectActions(t, actions)
		})
	}
}

// A retry while a try runs is of that one: it is the first then.
func TestDecide_ARetryWhileATryRuns(t *testing.T) {
	in := syncing(t, hostSync, backAgo(wantedPatch, 1, time.Hour))
	in.Operator.Tries, in.Retry = 2, true
	status, actions := Decide(in)
	if status.Phase != k4allv1alpha1.ClusterUpgradeProgressing || !strings.Contains(status.Message, "that runs is the first one now") {
		t.Errorf("%s: %s", status.Phase, status.Message)
	}
	expectActions(t, actions, retried)
}

// Only the node that was asked for the release waited for the version. A HOLD of
// another node holds the try, says nothing of k4all-upgrade there, and does not
// end the tries.
func TestDecide_TheHoldOfAnotherNodeIsNotOfTheTries(t *testing.T) {
	const stopped = "k4all-upgrade on %s has stopped waiting for"
	for _, phase := range []string{hostSync, hostHold} {
		// Other is before opNode, and after it, in the order of the upgrade.
		for _, other := range []string{"cp-1", "w-0"} {
			in := syncing(t, phase, backAgo(wantedPatch, 1, time.Hour))
			in.Now = in.Now.Add(2 * time.Minute) // the agent has read the request
			if other == "cp-1" {
				// The bootstrap node is lost, and the operator runs on opNode.
				in.SelfNode = opNode
				annotate(t, &in, opNode, k4allv1alpha1.NodeTypeAnnotation, nodeTypeControl)
			}
			for _, n := range []string{opNode, other} {
				annotate(t, &in, n, k4allv1alpha1.NodeUpgradeMessageAnnotation, notRunning)
			}
			annotate(t, &in, other, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostHold)
			status, actions := Decide(in)
			if status.Phase != k4allv1alpha1.ClusterUpgradeProgressing || !strings.Contains(status.Message, "try 2 of 3") ||
				!strings.Contains(status.Message, "waits: node "+other+" is in HOLD") {
				t.Errorf("%s in %s, %s in HOLD: %s: %s", opNode, phase, other, status.Phase, status.Message)
			}
			if strings.Contains(status.Message, fmt.Sprintf(stopped, other)) ||
				strings.Contains(status.Message, fmt.Sprintf(stopped, opNode)) != (phase == hostHold) {
				t.Errorf("%s in %s, %s in HOLD: who stopped waiting: %s", opNode, phase, other, status.Message)
			}
			expectActions(t, actions)
		}
	}
}

// A person starts at zero: with a retry, and with a new request, which comes
// before the node is asked.
func TestDecide_APersonStartsTheTriesAtZero(t *testing.T) {
	for _, tries := range []int32{1, 3} {
		in := syncing(t, hostSync, backAgo(wantedPatch, tries, time.Minute))
		in.Retry = true
		status, actions := Decide(in)
		if status.Phase != k4allv1alpha1.ClusterUpgradeProgressing {
			t.Errorf("a retry after %d: %s: %s", tries, status.Phase, status.Message)
		}
		expectActions(t, actions, retried)
	}

	// Also after a retry that was given up before its first try.
	for _, before := range []*k4allv1alpha1.OperatorWentBack{backAgo(wantedPatch, 3, time.Hour), backAgo("v2.8.1", 3, time.Hour),
		backAgo("", 3, time.Hour), startedAgain()} {
		in := clusterStepInput(t)
		in.Operator = before
		_, actions := Decide(in)
		expectActions(t, actions, anew, Action{Kind: SetTarget, Node: opNode, Release: wantedPatch})
	}

	// A blocked release does not start again.
	in := syncing(t, hostSync, backAgo(wantedPatch, 3, time.Hour))
	in.Retry, in.Graph = true, stream28(t, cp(wantedPatch, imageRelease, true))
	status, actions := Decide(in)
	if status.Phase != k4allv1alpha1.ClusterUpgradeFailed {
		t.Errorf("a retry of a blocked release: %s: %s", status.Phase, status.Message)
	}
	expectActions(t, actions)
}

// What is not about the tries says nothing of them: a request that has not
// started, and a sync of another release. An upgrade that Succeeded stays so.
func TestDecide_AnUpgradeThatTheTriesAreNotOf(t *testing.T) {
	notStarted := asked(t)
	notStarted.Operator = backAgo(wantedPatch, 0, time.Hour)
	other := syncing(t, hostSync, backAgo("v2.8.1", 1, time.Hour))
	byItself := syncing(t, hostSync, backAgo("", 1, time.Hour))
	for name, in := range map[string]Input{"not started": notStarted, "another release": other, "an earlier sync of k4all-upgrade": byItself} {
		status, actions := Decide(in)
		if status.Phase != k4allv1alpha1.ClusterUpgradeProgressing || strings.Contains(status.Message, badOperator) {
			t.Errorf("%s: %s: %s", name, status.Phase, status.Message)
		}
		expectActions(t, actions)
	}

	succeeded := asked(t, k4allv1alpha1.NodeUpgradeDoneAnnotation, wantedPatch)
	succeeded.ManifestRelease, succeeded.Operator = wantedPatch, backAgo("", 3, time.Hour)
	for _, n := range succeeded.Nodes {
		delete(n.Annotations, k4allv1alpha1.NodeUpgradeTargetAnnotation)
		delete(n.Annotations, k4allv1alpha1.NodeUpgradeDoneAnnotation)
	}
	if status, _ := Decide(succeeded); status.Phase != k4allv1alpha1.ClusterUpgradeSucceeded || !strings.Contains(status.Message, whyBad) {
		t.Errorf("the target was reached before: %s: %s", status.Phase, status.Message)
	}
}
