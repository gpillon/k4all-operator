package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

const undoFirst, undoSecond = "net-w1", "net-w2"

// undoLab is two workers with the bridge brlab, at rest.
type undoLab struct{ *networkLab }

func newUndoLab(t *testing.T) *undoLab {
	t.Helper()
	l := &undoLab{newNetworkLab(t, true, labNode(undoFirst, false), labNode(undoSecond, false))}
	b := testBridge(labBrlab, nics("ens19"))
	for _, node := range []string{undoFirst, undoSecond} {
		l.reports(node, plainNode())
	}
	l.create(&b)
	for _, node := range []string{undoFirst, undoSecond} {
		l.reconcile()
		l.enacts(node, nncpAvailable, "")
	}
	l.reconcile()
	if got := l.bridge(labBrlab).Status; got.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Fatalf("at rest: %s (%s)", got.Phase, got.Message)
	}
	return l
}

// changes gives the bridge another MTU, with two minutes to confirm it.
func (l *undoLab) changes(mtu int32) {
	l.t.Helper()
	b := l.bridge(labBrlab)
	b.Spec.MTU = ptr.To(mtu)
	b.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation] = "2m"
	l.update(b)
}

// undoes is a change that is on both nodes, and that nobody confirms: the undo
// is written for the first node.
func (l *undoLab) undoes() {
	l.t.Helper()
	l.changes(9000)
	for _, node := range []string{undoFirst, undoSecond} {
		l.reconcile()
		l.enacts(node, nncpAvailable, "")
	}
	l.reconcile()
	l.now = l.now.Add(3 * time.Minute)
	for range 3 {
		l.reconcile()
	}
	if b := l.bridge(labBrlab); b.Spec.MTU != nil || b.Status.Confirmation.State != confirmationReverting ||
		bridgeNode(b, undoFirst).Reason != k4allv1alpha1.NetworkReasonApplying {
		l.t.Fatalf("after the deadline: %+v, %+v", b.Status.Confirmation, b.Status.Nodes)
	}
}

// says fails the test unless the confirmation is in the state, and its message
// has the words.
func (l *undoLab) says(step, state string, words ...string) *k4allv1alpha1.NetworkConfirmation {
	l.t.Helper()
	c := l.bridge(labBrlab).Status.Confirmation
	if c == nil {
		c = &k4allv1alpha1.NetworkConfirmation{}
	}
	if c.State != state {
		l.t.Fatalf("%s: %+v, want %s", step, c, state)
	}
	for _, w := range words {
		if !strings.Contains(c.Message, w) {
			l.t.Errorf("%s: the message %q does not say %q", step, c.Message, w)
		}
	}
	return c
}

// accepts sets the annotation that accepts the nodes as they are.
func (l *undoLab) accepts() {
	l.t.Helper()
	b := l.bridge(labBrlab)
	b.Annotations[k4allv1alpha1.NetworkConfirmedGenerationAnnotation] = fmt.Sprint(b.Generation)
	l.update(b)
}

// refuses has the API server refuse the NNCPs of the nodes; none: it takes all.
func (l *undoLab) refuses(nodes ...string) {
	l.r.Client = hookedClient{Client: l.c, do: func(obj client.Object) error {
		for _, node := range nodes {
			if obj != nil && obj.GetObjectKind().GroupVersionKind() == nncpGVK && obj.GetName() == networkNNCPName(node) {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "nncps"}, obj.GetName(), errors.New("a policy says no"))
			}
		}
		return nil
	}}
}

// nmstate gives up on the undo of the first node: the second is taken back all
// the same, and then the object says that the undo failed, where, what the node
// has and what to do. An upgrade waits, until a person accepts it.
func TestNetwork_AnUndoThatFailsSaysSo(t *testing.T) {
	fails := func(t *testing.T) *undoLab {
		l := newUndoLab(t)
		l.undoes()
		l.enacts(undoFirst, nncpFailing, "no such device")
		l.reconcile()
		l.says("the second is taken back", confirmationReverting)
		if s := bridgeNode(l.bridge(labBrlab), undoSecond); s.Reason != k4allv1alpha1.NetworkReasonApplying {
			t.Fatalf("%s: %+v, want its undo on its way", undoSecond, s)
		}
		l.enacts(undoSecond, nncpAvailable, "")
		l.reconcile()
		generation := fmt.Sprintf("%s=%d", k4allv1alpha1.NetworkConfirmedGenerationAnnotation, l.bridge(labBrlab).Generation)
		for _, step := range []string{"at once", "a day later"} {
			l.says(step, confirmationRevertFailed, "node "+undoFirst, "this node still has it", "no such device", generation)
			if why := l.upgradeWaits(); !strings.Contains(why, "RevertFailed") || !strings.Contains(why, generation) {
				t.Errorf("%s: an upgrade waits: %q", step, why)
			}
			l.now = l.now.Add(24 * time.Hour)
			l.reconcile()
		}
		if s := bridgeNode(l.bridge(labBrlab), undoFirst); s.Phase != k4allv1alpha1.NetworkPhaseFailed || !strings.Contains(s.Message, "this node still has it") {
			t.Errorf("%s: %+v", undoFirst, s)
		}
		return l
	}
	t.Run("and is accepted", func(t *testing.T) {
		l := fails(t)
		l.accepts()
		if why := l.upgradeWaits(); why != "" {
			t.Errorf("accepted, and an upgrade waits: %q", why)
		}
		l.reconcile()
		l.says("accepted", confirmationRevertFailed, "no upgrade waits")
		// nmstate runs the NNCP again, as after a reboot, and applies it.
		l.enacts(undoFirst, nncpAvailable, "")
		l.reconcile()
		l.says("applied at last", confirmationReverted)
		if why := l.upgradeWaits(); why != "" {
			t.Errorf("at the end an upgrade waits: %q", why)
		}
	})
	t.Run("and the spec is changed", func(t *testing.T) {
		l := fails(t)
		b := l.bridge(labBrlab)
		b.Spec.MTU = ptr.To(int32(1400))
		l.update(b)
		for _, node := range []string{undoFirst, undoSecond} {
			l.reconcile()
			l.enacts(node, nncpAvailable, "")
		}
		l.reconcile()
		l.says("the nodes are written again", confirmationConfirmed)
		// Back to the MTU that nmstate gave up on: a new write, so it tries again.
		b = l.bridge(labBrlab)
		b.Spec.MTU = nil
		l.update(b)
		for _, node := range []string{undoFirst, undoSecond} {
			l.reconcile()
			if s := bridgeNode(l.bridge(labBrlab), node); s.Reason != k4allv1alpha1.NetworkReasonApplying {
				t.Errorf("%s: %+v, want it written again", node, s)
			}
			l.enacts(node, nncpAvailable, "")
		}
		l.reconcile()
		if b := l.bridge(labBrlab).Status; b.Phase != k4allv1alpha1.NetworkPhaseReady || l.upgradeWaits() != "" {
			t.Errorf("at the end: %s (%s), an upgrade waits: %q", b.Phase, b.Message, l.upgradeWaits())
		}
	})
	t.Run("and a change to confirm waits for the upgrade after it", func(t *testing.T) {
		l := fails(t)
		l.accepts()
		l.switches(undoSecond, `{"id":"0a1b2c3d"}`)
		l.changes(1400)
		l.reconcile()
		l.says("the change is on no node", confirmationRevertFailed)
		l.switches(undoSecond, "")
		l.reconcile()
		l.says("the change goes to the nodes", confirmationWaiting)
	})
}

// The NIC of the bridge goes from a node that has the change: the operator has no
// undo to write there, and says that the node still has the change, also once the
// node is written for something else. With the NIC back the node is taken back.
func TestNetwork_AnUndoWithoutTheNICSaysSo(t *testing.T) {
	l := newUndoLab(t)
	l.changes(9000)
	for _, node := range []string{undoFirst, undoSecond} {
		l.reconcile()
		l.enacts(node, nncpAvailable, "")
		l.reports(node, bridgeOnly())
	}
	l.reconcile()
	nic, gone := l.bridge(labBrlab).Spec.Uplink.Interfaces[0], copyOfState(t, bridgeOnly())
	gone.current["interfaces"] = slices.DeleteFunc(gone.current["interfaces"].([]interface{}), func(i interface{}) bool {
		return str(i.(map[string]interface{}), "name") == nic
	})
	l.reports(undoFirst, gone)
	l.now = l.now.Add(3 * time.Minute)
	for range 3 {
		l.reconcile()
	}
	l.enacts(undoSecond, nncpAvailable, "")
	l.reconcile()
	l.says("the NIC is gone", confirmationRevertFailed, "node "+undoFirst, "this node still has it", "no interface named "+nic)

	other := testBridge("brother", nics("ens20"))
	l.create(&other)
	for _, node := range []string{undoFirst, undoSecond} {
		l.reconcile()
		l.enacts(node, nncpAvailable, "")
	}
	l.reconcile()
	if s := bridgeNode(l.bridge("brother"), undoFirst); s.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Fatalf("another bridge on the node: %+v", s)
	}
	l.says("the node is written for another bridge", confirmationRevertFailed, "node "+undoFirst, "this node still has it")

	l.reports(undoFirst, bridgeOnly())
	l.reconcile()
	l.says("the NIC is back", confirmationReverting)
	l.enacts(undoFirst, nncpAvailable, "")
	l.reconcile()
	l.says("taken back", confirmationReverted)
}

// The node's reports leave out the ports of the bridge, so its undo is not
// written: the same, after the time a report has. One good report ends it.
func TestNetwork_AnUndoWithoutAGoodReportSaysSo(t *testing.T) {
	l := newUndoLab(t)
	l.changes(9000)
	for _, node := range []string{undoFirst, undoSecond} {
		l.reconcile()
		l.enacts(node, nncpAvailable, "")
		l.reports(node, bridgeOnly())
	}
	l.reconcile()
	l.reports(undoFirst, withoutPortList(t, bridgeOnly(), labBrlab, false))
	l.now = l.now.Add(3 * time.Minute)
	for range 3 {
		l.reconcile()
	}
	l.says("the report is bad", confirmationReverting)
	l.now = l.now.Add(networkReportTimeout + time.Minute)
	for range 2 {
		l.reconcile()
		l.enacts(undoSecond, nncpAvailable, "")
	}
	l.reconcile()
	l.says("the report stays bad", confirmationRevertFailed, "node "+undoFirst, "this node still has it", k4allv1alpha1.NetworkConfirmedGenerationAnnotation)
	l.restarts()
	l.reconcile()
	l.says("the operator starts again", confirmationRevertFailed)
	l.reports(undoFirst, bridgeOnly())
	l.reconcile()
	l.says("a good report", confirmationReverting)
	l.enacts(undoFirst, nncpAvailable, "")
	l.reconcile()
	l.says("taken back", confirmationReverted)
}

// A new bridge nobody confirmed goes, and nmstate cannot remove it.
func TestNetwork_AnUndoThatCannotRemoveSaysSo(t *testing.T) {
	l := &undoLab{newNetworkLab(t, true, labNode(undoFirst, false))}
	l.reports(undoFirst, plainNode())
	b := testBridge(labBrlab, nics("ens19"))
	b.Annotations = confirmTimeout("2m")
	l.create(&b)
	l.reconcile()
	l.enacts(undoFirst, nncpAvailable, "")
	l.reports(undoFirst, bridgeOnly())
	l.reconcile()
	l.now = l.now.Add(3 * time.Minute)
	for range 3 {
		l.reconcile()
	}
	l.says("it goes", confirmationReverting, "not removed from every node yet")
	l.enacts(undoFirst, nncpFailing, "device or resource busy")
	l.reconcile()
	l.says("it does not go", confirmationRevertFailed, "device or resource busy", "this node still has it", "remove it from the node")
	if l.upgradeWaits() == "" {
		t.Error("no upgrade waits")
	}
	l.accepts()
	l.reconcile()
	if why := l.upgradeWaits(); why != "" {
		t.Errorf("accepted, and an upgrade waits: %q", why)
	}
	l.reports(undoFirst, plainNode())
	for range 2 {
		l.reconcile()
	}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: labBrlab}, &k4allv1alpha1.NetworkBridge{}); !apierrors.IsNotFound(err) {
		t.Errorf("removed from the node, the bridge is still there: %v", err)
	}
}

// The API server refuses the change of the second node for good: the first has
// it, and is taken back after the repair time (#218).
func TestNetwork_AChangeRefusedOnTheSecondNodeIsUndone(t *testing.T) {
	l := newUndoLab(t)
	l.refuses(undoSecond)
	l.changes(9000)
	l.reconcile()
	l.enacts(undoFirst, nncpAvailable, "")
	if next := l.reconcile(); next <= 0 || next > nmstatePoll {
		t.Errorf("the write is tried again in %s", next)
	}
	c := l.says("refused", confirmationWaiting, "1 of 2 nodes", "a policy says no")
	if c.Deadline == nil || !c.Deadline.Time.Equal(l.now.Add(networkRepairTimeout)) {
		t.Fatalf("the time to repair it: %+v", c)
	}
	if s := bridgeNode(l.bridge(labBrlab), undoSecond); s.Phase != k4allv1alpha1.NetworkPhaseApplying || !strings.Contains(s.Message, "a policy says no") {
		t.Errorf("%s: %+v", undoSecond, s)
	}
	l.restarts()
	l.refuses(undoSecond)
	l.now = l.now.Add(networkRepairTimeout)
	for range 3 {
		l.reconcile()
	}
	l.says("after the repair time", confirmationReverting)
	l.enacts(undoFirst, nncpAvailable, "")
	l.reconcile()
	l.says("the first is taken back", confirmationReverted)
	if b := l.bridge(labBrlab); b.Spec.MTU != nil || b.Status.Phase != k4allv1alpha1.NetworkPhaseReady || l.upgradeWaits() != "" {
		t.Errorf("at the end: MTU %v, %s (%s), an upgrade waits: %q", b.Spec.MTU, b.Status.Phase, b.Status.Message, l.upgradeWaits())
	}
}

// No node has the change when the API server refuses the first write: nothing
// is to be undone, and the error is tried again as any.
func TestNetwork_AChangeRefusedOnTheFirstNodeHasNoDeadline(t *testing.T) {
	l := newUndoLab(t)
	l.refuses(undoFirst)
	l.changes(9000)
	if _, err := l.r.Reconcile(context.Background(), networkRequest); err == nil {
		t.Error("the refusal is no error")
	}
	if c := l.says("refused", confirmationWaiting); c.Deadline != nil {
		t.Errorf("on no node, and with a deadline: %+v", c)
	}
}

// The API server refuses the undo itself. A moment of that is no failure; after
// the time an apply has it is one, and k4all still tries.
func TestNetwork_AnUndoThatIsRefusedSaysSo(t *testing.T) {
	l := newUndoLab(t)
	l.changes(9000)
	for _, node := range []string{undoFirst, undoSecond} {
		l.reconcile()
		l.enacts(node, nncpAvailable, "")
	}
	l.reconcile()
	l.refuses(undoFirst, undoSecond)
	l.now = l.now.Add(2 * time.Minute)
	for range 3 {
		l.reconcile()
	}
	l.says("refused", confirmationReverting, "a policy says no")
	l.now = l.now.Add(networkApplyTimeout)
	l.reconcile()
	l.says("refused for long", confirmationRevertFailed, "a policy says no", "k4all tries again by itself")
	if l.upgradeWaits() == "" {
		t.Error("no upgrade waits")
	}
	l.refuses()
	for range 2 {
		l.reconcile()
		l.says("the write is taken", confirmationReverting)
		for _, node := range []string{undoFirst, undoSecond} { // the one whose turn it is
			l.enacts(node, nncpAvailable, "")
		}
	}
	l.reconcile()
	l.says("taken back", confirmationReverted)
}

// refusedUndo is a change on both nodes that nobody confirmed, when the API
// server refuses to take the nodes back.
func refusedUndo(t *testing.T, nodes ...string) *undoLab {
	t.Helper()
	l := newUndoLab(t)
	l.changes(9000)
	for _, node := range []string{undoFirst, undoSecond} {
		l.reconcile()
		l.enacts(node, nncpAvailable, "")
	}
	l.reconcile()
	l.refuses(nodes...)
	l.now = l.now.Add(2 * time.Minute)
	for range 4 {
		l.reconcile()
	}
	return l
}

// isTakenBack fails the test unless the node was asked for the MTU of before.
func (l *undoLab) isTakenBack(step, node string) {
	l.t.Helper()
	if strings.Contains(fmt.Sprint(l.nncp(node).Object["spec"]), "9000") {
		l.t.Fatalf("%s: %s keeps the change: %+v", step, node, l.bridge(labBrlab).Status.Nodes)
	}
}

// The API server refuses the undo of the first node alone: the second does not
// keep the change that nobody confirmed for it, and the first is still tried.
func TestNetwork_AnUndoGoesPastANodeThatIsRefused(t *testing.T) {
	l := refusedUndo(t, undoFirst)
	l.isTakenBack("the first is refused", undoSecond)
	l.says("the second is at work", confirmationReverting)
	l.enacts(undoSecond, nncpAvailable, "")
	l.reconcile()
	l.reconcile()
	b := l.bridge(labBrlab)
	if first, second := bridgeNode(b, undoFirst), bridgeNode(b, undoSecond); second.Phase != k4allv1alpha1.NetworkPhaseReady ||
		first.Phase != k4allv1alpha1.NetworkPhaseApplying || !strings.Contains(first.Message, "a policy says no") {
		t.Errorf("the second is back: %+v", b.Status.Nodes)
	}
	l.settled("the first is still refused")
	l.now = l.now.Add(networkApplyTimeout)
	l.reconcile()
	c := l.says("refused for long", confirmationRevertFailed, undoFirst, "a policy says no")
	if strings.Contains(c.Message, undoSecond) {
		t.Errorf("it names the node that is back: %q", c.Message)
	}

	l.refuses()
	l.reconcile()
	l.isTakenBack("the write is taken", undoFirst)
	if n := bridgeNode(l.bridge(labBrlab), undoFirst); strings.Contains(n.Message, "a policy says no") {
		t.Errorf("the write is taken, and the node says %q", n.Message)
	}
	l.enacts(undoFirst, nncpAvailable, "")
	l.reconcile()
	l.says("taken back", confirmationReverted)
}

// Both are refused, and then the second alone is not any more: each has its
// turn, and looking again writes no status.
func TestNetwork_NodesThatAreRefusedTakeTurns(t *testing.T) {
	l := refusedUndo(t, undoFirst, undoSecond)
	l.settled("both are refused")
	l.now = l.now.Add(networkApplyTimeout + time.Minute)
	l.reconcile()
	l.says("both refused for long", confirmationRevertFailed, undoFirst)
	l.settled("both are refused for long")
	l.refuses(undoFirst)
	for range 2 {
		l.now = l.now.Add(nmstatePoll)
		l.reconcile()
	}
	l.isTakenBack("the second is taken", undoSecond)
}

// The operator stops between the write of the first node's change and that of
// the bridge's status, and something else changes a node when it starts again
// (#218). The node's NNCP says that it has the change: it is undone in time.
func TestNetwork_AChangeTheStatusDoesNotKnowIsUndone(t *testing.T) {
	stops := func(t *testing.T) *undoLab {
		l := newUndoLab(t)
		l.changes(9000)
		writes := 0
		l.r.Client = hookedClient{Client: l.c, do: func(obj client.Object) error {
			if obj != nil && obj.GetObjectKind().GroupVersionKind() == nncpGVK {
				if writes++; writes == 2 { // after the write
					return errors.New("the operator stops here")
				}
			}
			return nil
		}}
		if _, err := l.r.Reconcile(context.Background(), networkRequest); err == nil || writes != 2 {
			t.Fatalf("the operator did not stop: %v, %d", err, writes)
		}
		if c := l.bridge(labBrlab).Status.Confirmation; c != nil {
			t.Fatalf("the status knows of the change: %+v", c)
		}
		l.restarts()
		l.enacts(undoFirst, nncpAvailable, "")
		return l
	}
	t.Run("during a CNI switch", func(t *testing.T) {
		l := stops(t)
		l.switches(undoSecond, `{"id":"0a1b2c3d"}`)
		l.reconcile()
		if c := l.says("busy", confirmationWaiting, "1 of 2 nodes"); c.Deadline == nil || !c.Deadline.Time.Equal(l.now.Add(networkRepairTimeout)) {
			t.Fatalf("the time to confirm it: %+v", c)
		}
		l.now = l.now.Add(networkRepairTimeout)
		for range 3 {
			l.reconcile()
		}
		// Nothing is written during the switch.
		l.says("after its time", confirmationReverting, "a CNI switch is in work")
		if b := l.bridge(labBrlab); b.Spec.MTU != nil || bridgeNode(b, undoFirst).Reason != k4allv1alpha1.NetworkReasonNodesBusy {
			t.Errorf("during the switch: MTU %v, %+v", b.Spec.MTU, b.Status.Nodes)
		}
		l.switches(undoSecond, "")
		l.reconcile()
		l.enacts(undoFirst, nncpAvailable, "")
		l.reconcile()
		l.says("after the switch", confirmationReverted)
	})
	t.Run("and a hop is still to start", func(t *testing.T) {
		l := stops(t)
		annotate := func(kv ...string) {
			t.Helper()
			n := &corev1.Node{}
			if err := l.c.Get(context.Background(), types.NamespacedName{Name: undoSecond}, n); err != nil {
				t.Fatal(err)
			}
			if n.Annotations == nil {
				n.Annotations = map[string]string{}
			}
			for i := 0; i < len(kv); i += 2 {
				n.Annotations[kv[i]] = kv[i+1]
			}
			l.update(n)
		}
		annotate(k4allv1alpha1.NodeUpgradeCordonedAnnotation, k4allv1alpha1.NodeCordonedByOperator)
		l.reconcile()
		if c, why := l.bridge(labBrlab).Status.Confirmation, l.upgradeWaits(); c != nil || why != "" {
			t.Fatalf("the hop would wait for the confirmation, and the undo for the hop: %+v, %q", c, why)
		}
		annotate(UpgradeInProgressAnnotation, "v2.8.3->v2.8.4")
		l.reconcile()
		l.says("the hop started, and reads no network any more", confirmationWaiting, "1 of 2 nodes")
	})
	t.Run("not once it is confirmed", func(t *testing.T) {
		l := stops(t)
		l.reconcile()
		l.enacts(undoSecond, nncpAvailable, "")
		l.reconcile()
		l.accepts()
		l.reconcile()
		l.says("confirmed", confirmationConfirmed)
		l.switches(undoSecond, `{"id":"0a1b2c3d"}`)
		l.changes(1400)
		l.reconcile()
		// The NNCPs were written with a change that is confirmed by now.
		l.says("the next change is on no node", confirmationConfirmed)
	})
}
