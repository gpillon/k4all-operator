package controller

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// What kubernetes-nmstate v0.87.3 writes on the enactment of a policy that
// fails: between two of its tries, and once it gave up.
const (
	nmstateRetrying = "failed to reconcile NodeNetworkConfigurationPolicy on node %s. Retrying %d/5"
	nmstateGaveUp   = `error reconciling NodeNetworkConfigurationPolicy on node %s at desired state apply: "", failed to execute nmstatectl set`
)

// enactment is an enactment of a node's NNCP at a generation, with the
// conditions nmstate writes, all of its types each time: those of isTrue are
// True, the others not. failed is how many tries failed.
func enactment(nncp *unstructured.Unstructured, node string, failed int64, reason, message string, isTrue ...string) *unstructured.Unstructured {
	e := &unstructured.Unstructured{}
	e.SetGroupVersionKind(nnceGVK)
	e.SetName(node + "." + nncp.GetName())
	kinds := []string{"Failing", "Available", "Progressing", "Pending", "Aborted"}
	conditions := make([]interface{}, 0, len(kinds))
	for _, kind := range kinds {
		c := map[string]interface{}{"type": kind, "status": string(metav1.ConditionFalse), "reason": reason, "message": ""}
		for _, on := range isTrue {
			if on == kind {
				c["status"], c["message"] = string(metav1.ConditionTrue), message
			}
		}
		conditions = append(conditions, c)
	}
	status := map[string]interface{}{"policyGeneration": nncp.GetGeneration(), "conditions": conditions}
	if failed > 0 {
		status["retryCount"] = map[string]interface{}{strconv.FormatInt(nncp.GetGeneration(), 10): failed}
	}
	e.Object["status"] = status
	return e
}

// enactsAs plays nmstate on a node: the enactment of its NNCP as it is now.
func (l *networkLab) enactsAs(node string, failed int64, reason, message string, isTrue ...string) {
	l.t.Helper()
	ctx := context.Background()
	want := enactment(l.nncp(node), node, failed, reason, message, isTrue...)
	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(nnceGVK)
	err := l.c.Get(ctx, types.NamespacedName{Name: want.GetName()}, got)
	if apierrors.IsNotFound(err) {
		err = l.c.Create(ctx, want)
	} else if err == nil {
		got.Object["status"] = want.Object["status"]
		err = l.c.Update(ctx, got)
	}
	if err != nil {
		l.t.Fatalf("enactment %s: %v", want.GetName(), err)
	}
}

// retries: failed tries failed, and nmstate waits for the next one. tries:
// it works on that one. givesUp: the fifth failed, the last.
func (l *networkLab) retries(node string, failed int64) string {
	l.t.Helper()
	message := fmt.Sprintf(nmstateRetrying, node, failed+1)
	l.enactsAs(node, failed, "Retrying", message, "Failing", "Progressing")
	return retriesMessage(failed)
}

func (l *networkLab) tries(node string, failed int64) {
	l.t.Helper()
	l.enactsAs(node, failed, "ConfigurationProgressing", "Applying desired state", "Progressing")
}

func (l *networkLab) givesUp(node string) {
	l.t.Helper()
	l.enactsAs(node, 5, "FailedToConfigure", fmt.Sprintf(nmstateGaveUp, node), "Failing")
}

// settled fails the test when looking again at what did not change writes the
// status of the bridge brlab again.
func (l *networkLab) settled(step string) {
	l.t.Helper()
	before := l.bridge(labBrlab).ResourceVersion
	for range 3 {
		l.reconcile()
	}
	if got := l.bridge(labBrlab).ResourceVersion; got != before {
		l.t.Errorf("%s: the bridge is written again though nothing changed (%s, then %s)", step, before, got)
	}
}

// The conditions tell a try that failed from the end, whatever the message.
func TestEnactmentState(t *testing.T) {
	const node = "w1"
	nncp := &unstructured.Unstructured{Object: map[string]interface{}{}}
	nncp.SetName(networkNNCPName(node))
	nncp.SetGeneration(3)
	older := nncp.DeepCopy()
	older.SetGeneration(2)
	noNode := nncp.DeepCopy()
	noNode.Object["status"] = map[string]interface{}{"conditions": []interface{}{
		map[string]interface{}{"type": "Available", "status": "True", "reason": "NoMatchingNode"}}}
	retrying, gaveUp := fmt.Sprintf(nmstateRetrying, node, 2), fmt.Sprintf(nmstateGaveUp, node)
	for name, c := range map[string]struct {
		nncp    *unstructured.Unstructured
		is      *unstructured.Unstructured
		state   string
		message string
		retries bool
	}{
		"nmstate has not seen it":        {state: nncpProgressing},
		"no node matches it":             {nncp: noNode, state: nncpFailing, message: "nmstate found no node for the policy: the node's kubernetes.io/hostname label is not its name"},
		"the first try":                  {is: enactment(nncp, node, 0, "ConfigurationProgressing", "Applying desired state", "Progressing"), state: nncpProgressing},
		"between two tries":              {is: enactment(nncp, node, 1, "Retrying", retrying, "Failing", "Progressing"), state: nncpProgressing, message: retrying, retries: true},
		"before the last try":            {is: enactment(nncp, node, 4, "Retrying", fmt.Sprintf(nmstateRetrying, node, 5), "Failing", "Progressing"), state: nncpProgressing, message: fmt.Sprintf(nmstateRetrying, node, 5), retries: true},
		"during a later try":             {is: enactment(nncp, node, 1, "ConfigurationProgressing", "Applying desired state", "Progressing"), state: nncpProgressing, retries: true},
		"its handler started again":      {is: enactment(nncp, node, 0, "ConfigurationPending", "interrupted", "Pending"), state: nncpProgressing},
		"it gave up":                     {is: enactment(nncp, node, 5, "FailedToConfigure", gaveUp, "Failing"), state: nncpFailing, message: gaveUp},
		"it gave up, in the retry words": {is: enactment(nncp, node, 5, "FailedToConfigure", fmt.Sprintf(nmstateRetrying, node, 5), "Failing"), state: nncpFailing, message: fmt.Sprintf(nmstateRetrying, node, 5)},
		"it cannot make the state":       {is: enactment(nncp, node, 0, "FailedToConfigure", "failure generating desiredState and capturedStates: x", "Failing"), state: nncpFailing, message: "failure generating desiredState and capturedStates: x. " + noChange},
		"aborted":                        {is: enactment(nncp, node, 0, "ConfigurationAborted", "another node failed", "Aborted"), state: nncpFailing, message: "another node failed"},
		"applied after a try failed":     {is: enactment(nncp, node, 2, "SuccessfullyConfigured", "successfully reconciled", "Available"), state: nncpAvailable},
		"it retries the NNCP of before":  {is: enactment(older, node, 1, "Retrying", retrying, "Failing", "Progressing"), state: nncpProgressing},
		"it failed the NNCP of before":   {is: enactment(older, node, 5, "FailedToConfigure", gaveUp, "Failing"), state: nncpProgressing},
	} {
		t.Run(name, func(t *testing.T) {
			policy := nncp
			if c.nncp != nil {
				policy = c.nncp
			}
			var all []unstructured.Unstructured
			if c.is != nil {
				all = append(all, *c.is)
			}
			state, message, retries := enactmentState(policy, all, node)
			if state != c.state || message != c.message || retries != c.retries {
				t.Errorf("%s, %q, retries %v; want %s, %q, %v", state, message, retries, c.state, c.message, c.retries)
			}
		})
	}
}

// A node whose apply nmstate tries again is at work: nobody else is written.
// Its own NNCP is, when it has another spec and it is the node's turn.
func TestDecideRollout_NmstateTriesAgain(t *testing.T) {
	node := func(name, kind, nncpHash, nncpState string, edits ...func(n *rolloutNode)) rolloutNode {
		n := rolloutNode{name: name, kind: kind, ready: true, wantHash: "h2", wanted: true, nncpHash: nncpHash, nncpState: nncpState}
		for _, edit := range edits {
			edit(&n)
		}
		return n
	}
	between := func(n *rolloutNode) { n.message, n.retries, n.betweenTries, n.tries = "Retrying 3/5", true, true, 2 }
	during := func(n *rolloutNode) { n.retries = true }
	away := func(n *rolloutNode) { n.ready = false }
	late := func(n *rolloutNode) { n.overdue = true }
	const applying, turn, stopped = k4allv1alpha1.NetworkReasonApplying, k4allv1alpha1.NetworkReasonWaitsForTurn, k4allv1alpha1.NetworkReasonStoppedByFailure
	for name, c := range map[string]struct {
		nodes []rolloutNode
		busy  string
		apply string
		// want is each node's step and reason; says the message of w1.
		want map[string]string
		says string
	}{
		"between two tries it holds the others": {
			nodes: []rolloutNode{node("w1", nodeTypeWorker, "h2", nncpProgressing, between), node("cp", nodeTypeControl, "h1", nncpAvailable)},
			want:  map[string]string{"w1": rolloutApplying + applying, "cp": rolloutPending + turn}, says: retriesMessage(2)},
		"during a later try too": {
			nodes: []rolloutNode{node("w1", nodeTypeWorker, "h2", nncpProgressing, during), node("cp", nodeTypeControl, "h1", nncpAvailable)},
			want:  map[string]string{"w1": rolloutApplying + applying, "cp": rolloutPending + turn}, says: retriesMessage(0)},
		"the time limit ends it": {
			nodes: []rolloutNode{node("w1", nodeTypeWorker, "h2", nncpProgressing, between, late), node("cp", nodeTypeControl, "h1", nncpAvailable)},
			want:  map[string]string{"w1": rolloutFailed + k4allv1alpha1.NetworkReasonTimeout, "cp": rolloutPending + stopped}, says: "nmstate has not finished applying this node's configuration in 30m0s"},
		"a node lost between two tries": {
			nodes: []rolloutNode{node("w1", nodeTypeWorker, "h2", nncpProgressing, between, away), node("cp", nodeTypeControl, "h1", nncpAvailable)},
			want:  map[string]string{"w1": rolloutFailed + k4allv1alpha1.NetworkReasonLost, "cp": rolloutPending + stopped}, says: lostMessage},
		"another spec is written between two tries": {
			nodes: []rolloutNode{node("w1", nodeTypeWorker, "h1", nncpProgressing, between), node("cp", nodeTypeControl, "h1", nncpAvailable)},
			apply: "w1", want: map[string]string{"w1": rolloutApplying + applying, "cp": rolloutPending + turn}},
		"and not during one": {
			nodes: []rolloutNode{node("w1", nodeTypeWorker, "h1", nncpProgressing, during), node("cp", nodeTypeControl, "h1", nncpAvailable)},
			want:  map[string]string{"w1": rolloutApplying + applying, "cp": rolloutPending + turn}, says: retriesMessage(0)},
		"nor before its turn": {
			nodes: []rolloutNode{node("cp", nodeTypeControl, "h1", nncpProgressing, between), node("w1", nodeTypeWorker, "h1", nncpAvailable)},
			want:  map[string]string{"w1": rolloutPending + turn, "cp": rolloutApplying + applying}, says: "waits for node cp"},
		"nor behind a failure": {
			nodes: []rolloutNode{node("cp", nodeTypeControl, "h1", nncpProgressing, between), node("w1", nodeTypeWorker, "h2", nncpFailing)},
			want:  map[string]string{"w1": rolloutFailed + k4allv1alpha1.NetworkReasonApplyFailed, "cp": rolloutApplying + applying}},
		"nor while something else changes a node": {
			nodes: []rolloutNode{node("w1", nodeTypeWorker, "h1", nncpProgressing, between), node("cp", nodeTypeControl, "h1", nncpAvailable)},
			busy:  "node cp runs a hop", want: map[string]string{"w1": rolloutApplying + applying, "cp": rolloutPending + turn}, says: retriesMessage(2)},
		"nothing is left to make: not removed under nmstate": {
			nodes: []rolloutNode{node("w1", nodeTypeWorker, "h1", nncpProgressing, between, func(n *rolloutNode) { n.wanted = false })},
			want:  map[string]string{"w1": rolloutApplying + applying}, says: retriesMessage(2)},
	} {
		t.Run(name, func(t *testing.T) {
			d := decideRollout(c.nodes, c.busy)
			if d.apply != c.apply || len(d.remove)+len(d.park) != 0 {
				t.Errorf("apply %q, remove %v, park %v; want apply %q alone", d.apply, d.remove, d.park, c.apply)
			}
			for node, want := range c.want {
				if got := d.nodes[node]; got.step+got.reason != want {
					t.Errorf("%s: %+v, want %s", node, got, want)
				}
			}
			if got := d.nodes["w1"].message; !strings.Contains(got, c.says) {
				t.Errorf("w1 says %q, want %q", got, c.says)
			}
		})
	}
}

// retriedLab is a cluster of two nodes with a new bridge, which is written for
// the first; before are its NNCPs.
func retriedLab(t *testing.T) (lab *networkLab, before map[string]int64) {
	t.Helper()
	lab = newNetworkLab(t, true, labNode("net-w1", false), labNode("net-cp1", true))
	lab.reports("net-w1", plainNode())
	lab.reports("net-cp1", plainNode())
	b := testBridge(labBrlab, nics("ens19"))
	lab.create(&b)
	lab.reconcile()
	return lab, lab.generations("net-w1")
}

// inProgress fails the test unless the bridge is Applying on the first node,
// which says so, the next node waits, and so does an upgrade.
func (l *networkLab) inProgress(step, says string) {
	l.t.Helper()
	applying := k4allv1alpha1.NetworkPhaseApplying
	l.reconcile()
	b := l.bridge(labBrlab)
	if s := bridgeNode(b, "net-w1"); b.Status.Phase != applying || s.Phase != applying ||
		s.Reason != k4allv1alpha1.NetworkReasonApplying || !strings.Contains(s.Message, says) {
		l.t.Errorf("%s: %s; the node %s/%s: %q", step, b.Status.Phase, s.Phase, s.Reason, s.Message)
	}
	if l.nncp("net-cp1") != nil {
		l.t.Fatalf("%s: the next node is written", step)
	}
	if l.upgradeWaits() == "" {
		l.t.Errorf("%s: an upgrade does not wait", step)
	}
	l.settled(step)
}

// ended fails the test unless the change failed on the first node, for this
// reason and with this message, and holds no upgrade.
func (l *networkLab) ended(step, reason, says string) {
	l.t.Helper()
	l.reconcile()
	b := l.bridge(labBrlab)
	if s := bridgeNode(b, "net-w1"); b.Status.Phase != k4allv1alpha1.NetworkPhaseFailed || s.Phase != b.Status.Phase || s.Reason != reason ||
		!strings.Contains(s.Message, says) {
		l.t.Errorf("%s: %s; the node %+v", step, b.Status.Phase, s)
	}
	if why := l.upgradeWaits(); why != "" {
		l.t.Errorf("%s: an upgrade waits: %s", step, why)
	}
	l.settled(step)
}

// What a lab saw: nmstate tries a change that fails five times, with pauses,
// and an upgrade drained another node between two tries. Until nmstate gives
// up the change is in progress: the node is Applying, with nmstate's words,
// no other node is written, an upgrade waits, and nothing is written again
// that did not change. Then the node is Failed, as before, and holds nothing.
func TestNetwork_AChangeThatNmstateTriesAgainIsInProgress(t *testing.T) {
	t.Run("and fails at last", func(t *testing.T) {
		lab, before := retriedLab(t)
		for failures := range int64(5) {
			lab.tries("net-w1", failures)
			lab.inProgress(fmt.Sprintf("try %d", failures+1), "")
			lab.now = lab.now.Add(10 * time.Second)
			if failures < 4 {
				lab.inProgress(fmt.Sprintf("after try %d", failures+1), lab.retries("net-w1", failures+1))
				lab.now = lab.now.Add(16 * time.Second)
			}
		}
		lab.givesUp("net-w1")
		lab.ended("once nmstate gave up", k4allv1alpha1.NetworkReasonApplyFailed, fmt.Sprintf(nmstateGaveUp, "net-w1"))
		lab.untouched("nmstate's tries", before)
		if lab.nncp("net-cp1") != nil {
			t.Error("the rollout went on past the failure")
		}
	})
	t.Run("and applies it at last", func(t *testing.T) {
		lab, _ := retriedLab(t)
		lab.inProgress("after the first try", lab.retries("net-w1", 1))
		lab.enactsAs("net-w1", 1, "SuccessfullyConfigured", "successfully reconciled", "Available")
		lab.reconcile()
		if s := bridgeNode(lab.bridge(labBrlab), "net-w1"); s.Phase != k4allv1alpha1.NetworkPhaseReady || lab.nncp("net-cp1") == nil {
			t.Errorf("the node: %+v; the next one written: %v", s, lab.nncp("net-cp1") != nil)
		}
	})
	t.Run("and the spec is corrected between two tries", func(t *testing.T) {
		lab, before := retriedLab(t)
		lab.inProgress("after the first try", lab.retries("net-w1", 1))
		b := lab.bridge(labBrlab)
		b.Spec.MTU = ptr.To(int32(9000))
		lab.update(b)
		lab.tries("net-w1", 1)
		lab.inProgress("corrected during a try", retriesMessage(1))
		lab.untouched("during a try", before)
		lab.retries("net-w1", 2)
		lab.reconcile()
		if got := lab.generations("net-w1"); got["net-w1"] == before["net-w1"] {
			t.Errorf("the corrected spec waits for all of nmstate's tries: %+v", bridgeNode(lab.bridge(labBrlab), "net-w1"))
		}
		lab.inProgress("the corrected spec is written", "")
	})
}

// How long nmstate may take: ten minutes for a try that it does not answer,
// half an hour from the write once a try failed and it goes on.
func TestNetwork_HowLongNmstateMayTryAgain(t *testing.T) {
	const failed, timeout = k4allv1alpha1.NetworkReasonApplyFailed, k4allv1alpha1.NetworkReasonTimeout
	// What a lab saw when nmstate's DNS probe failed: each try took three
	// minutes, and nmstate gave up 15:48 after the write. The change is in
	// progress until then; the ten minutes of an apply end in the fourth try.
	t.Run("each try takes three minutes", func(t *testing.T) {
		lab, before := retriedLab(t)
		written := lab.now
		at := func(d time.Duration) string { lab.now = written.Add(d); return d.String() }
		ends := []time.Duration{190 * time.Second, 375 * time.Second, 561 * time.Second, 750 * time.Second, 948 * time.Second}
		pauses := []time.Duration{time.Second, 3 * time.Second, 5 * time.Second, 9 * time.Second}
		for i, end := range ends {
			lab.tries("net-w1", int64(i))
			if i == 3 {
				lab.inProgress(at(networkApplyTimeout+20*time.Second), retriesMessage(3))
			}
			lab.inProgress(at(end-10*time.Second), "")
			if i < 4 {
				step := at(end)
				lab.inProgress(step, lab.retries("net-w1", int64(i+1)))
				at(end + pauses[i])
			}
		}
		step := at(ends[4])
		lab.givesUp("net-w1")
		lab.ended(step, failed, fmt.Sprintf(nmstateGaveUp, "net-w1"))
		lab.untouched("nmstate's tries", before)
	})
	// An enactment that stays between two tries for good (its handler died)
	// ends too, and says after how long.
	t.Run("a try failed, and nmstate never ends", func(t *testing.T) {
		lab, _ := retriedLab(t)
		lab.now = lab.now.Add(networkRetriesTimeout - time.Minute)
		lab.inProgress("before the limit", lab.retries("net-w1", 2))
		lab.now = lab.now.Add(2 * time.Minute)
		lab.ended("after the limit", timeout, "in 30m0s")
	})
	t.Run("nmstate does not end the first try", func(t *testing.T) {
		lab, _ := retriedLab(t)
		lab.tries("net-w1", 0)
		lab.now = lab.now.Add(networkApplyTimeout - time.Minute)
		lab.inProgress("before the limit", "")
		lab.now = lab.now.Add(2 * time.Minute)
		lab.ended("after the limit", timeout, "in 10m0s")
	})
}

// The change is taken back while nmstate still tries it on the last node: no
// piece of the plan is new there, and the node's network is still at work.
// Every bridge and network says so, an upgrade waits, and the last node is
// written in its turn.
func TestNetwork_AChangeTakenBackWhileNmstateTriesItAgainHoldsAnUpgrade(t *testing.T) {
	applying := k4allv1alpha1.NetworkPhaseApplying
	lab := newOwedLab(t, false)
	b := lab.bridge(owedBridge)
	b.Spec.MTU = ptr.To(int32(9000))
	lab.update(b)
	for _, node := range []string{owedFirst, owedSecond} {
		lab.reconcile()
		lab.applied(node)
	}
	lab.reconcile()
	lab.retries(owedLast, 1)
	lab.reconcile()
	before := lab.generations(lab.nodes...)
	b = lab.bridge(owedBridge)
	b.Spec.MTU = nil
	lab.update(b)
	for step, enacts := range map[string]func(){
		"between two tries": func() { lab.retries(owedLast, 2) },
		"during a try":      func() { lab.tries(owedLast, 2) },
	} {
		enacts()
		lab.reconcile()
		lab.owes(step, applying, k4allv1alpha1.NetworkReasonApplying, true)
		lab.untouched(step, before)
	}
	lab.givesUp(owedLast)
	lab.reconcile()
	for _, node := range lab.nodes {
		if lab.upgradeWaits() == "" {
			t.Errorf("before %s is written back, an upgrade does not wait", node)
		}
		lab.applied(node)
		lab.reconcile()
	}
	lab.allReady("once every node has the spec of before")
}

// nmstate runs an NNCP again by itself, which k4all did not write, and it
// fails: from the first failure on the node's network is at work, also
// during a try, and nothing says Ready of it.
func TestNetwork_AnNNCPThatNmstateRunsAgainAndFailsIsInProgress(t *testing.T) {
	lab := newOwedLab(t, false)
	for step, enacts := range map[string]func(){
		"between two tries": func() { lab.retries(owedSecond, 1) },
		"during a try":      func() { lab.tries(owedSecond, 1) },
	} {
		enacts()
		lab.reconcile()
		lab.owesOn(step, owedSecond, k4allv1alpha1.NetworkPhaseApplying, k4allv1alpha1.NetworkReasonApplying, true)
	}
	lab.givesUp(owedSecond)
	lab.reconcile()
	lab.owesOn("once nmstate gave up", owedSecond, k4allv1alpha1.NetworkPhaseFailed, k4allv1alpha1.NetworkReasonApplyFailed, false)
}
