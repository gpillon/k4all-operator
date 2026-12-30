package controller

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// A deleted bridge stays an object until it is off the nodes: nmstate takes it
// away in each try and gives it back when the try fails, and a node's report
// may be from between (k4all-operator#280).

// nmcliRemoves is how a person takes the lab's bridge off a node.
const nmcliRemoves = "sudo nmcli connection delete brlab-br brlab-if brlab-port ens19-port"

// endsAt and reported date nmstate's words on a node: its enactment, and the
// node's report.
func (l *networkLab) endsAt(node string, at time.Time) {
	l.t.Helper()
	l.dates(nnceGVK.Kind, node+"."+networkNNCPName(node), at)
}

func (l *networkLab) reported(node string, at time.Time, state *networkState) {
	l.t.Helper()
	l.reports(node, state)
	l.dates(nnsGVK.Kind, node, at)
}

func (l *networkLab) dates(kind, name string, at time.Time) {
	l.t.Helper()
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(nnsGVK.GroupVersion().WithKind(kind))
	if kind == nnceGVK.Kind {
		obj.SetGroupVersionKind(nnceGVK)
	}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: name}, obj); err != nil {
		l.t.Fatal(err)
	}
	stamp := at.UTC().Format(time.RFC3339)
	if kind == nnceGVK.Kind {
		conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
		for _, c := range conditions {
			c.(map[string]interface{})["lastTransitionTime"] = stamp
		}
		_ = unstructured.SetNestedSlice(obj.Object, conditions, "status", "conditions")
	} else {
		_ = unstructured.SetNestedField(obj.Object, stamp, "status", "lastSuccessfulUpdateTime")
	}
	if err := l.c.Update(context.Background(), obj); err != nil {
		l.t.Fatal(err)
	}
}

// deletedBridge is a lab whose nodes have the bridge brlab, an hour after it
// was made, when it has been deleted and the first node's NNCP removes it.
func deletedBridge(t *testing.T, nodes ...string) *networkLab {
	t.Helper()
	list := make([]*corev1.Node, 0, len(nodes))
	for _, node := range nodes {
		list = append(list, labNode(node, false))
	}
	l := newNetworkLab(t, true, list...)
	for _, node := range nodes {
		l.setReady(node, true)
		l.reported(node, l.now, plainNode())
	}
	b := testBridge(labBrlab, nics("ens19"))
	l.create(&b)
	for _, node := range nodes {
		l.reconcile()
		l.enacts(node, nncpAvailable, "")
		l.endsAt(node, l.now)
		l.reported(node, l.now.Add(10*time.Second), bridgeOnly())
	}
	l.reconcile()
	l.now = l.now.Add(time.Hour)
	if err := l.c.Delete(context.Background(), l.bridge(labBrlab)); err != nil {
		t.Fatal(err)
	}
	l.reconcile()
	if got := absentIn(l.nncp(nodes[0])); !slices.Contains(got, "ovs-bridge/"+labBrlab) {
		t.Fatalf("the bridge is not removed: %v", got)
	}
	return l
}

func (l *networkLab) bridgeGone() bool {
	l.t.Helper()
	err := l.c.Get(context.Background(), types.NamespacedName{Name: labBrlab}, &k4allv1alpha1.NetworkBridge{})
	if err != nil && !apierrors.IsNotFound(err) {
		l.t.Fatal(err)
	}
	return err != nil
}

// stays fails the test when the object or the first node's NNCP went, and
// returns what the bridge says of that node.
func (l *networkLab) stays(step string) string {
	l.t.Helper()
	const node = undoFirst
	for range 2 {
		l.reconcile()
	}
	if l.nncp(node) == nil || l.bridgeGone() {
		l.t.Fatalf("%s: the bridge is forgotten: its NNCP on %s is gone %t, the object %t", step, node, l.nncp(node) == nil, l.bridgeGone())
	}
	return bridgeNode(l.bridge(labBrlab), node).Message
}

func TestNetwork_ABridgeThatDoesNotGoIsNotForgotten(t *testing.T) {
	l := deletedBridge(t, undoFirst, undoSecond)
	written := l.nncp(undoFirst).GetGeneration()

	// Between two tries, and during one, the node is reported without it.
	l.retries(undoFirst, 2)
	l.now = l.now.Add(3 * time.Minute)
	l.reported(undoFirst, l.now, plainNode())
	for _, step := range []string{"between two tries", "during a try"} {
		if says := l.stays(step); !strings.Contains(says, "2 of 5 tries") || strings.Contains(says, "take the change back") {
			t.Errorf("%s: %q", step, says)
		}
		l.tries(undoFirst, 2)
	}

	// Nmstate gives up, and that report is still the last one, or one from
	// before the last try, which lists it.
	end := l.now.Add(4 * time.Minute)
	for _, older := range []*networkState{bridgeOnly(), plainNode()} {
		l.reported(undoFirst, l.now, older)
		l.givesUp(undoFirst)
		l.endsAt(undoFirst, end)
		if says := l.stays("nmstate gave up"); !strings.Contains(says, "next report") {
			t.Errorf("before the report from after the end: %q", says)
		}
	}
	l.now = end
	if next := l.reconcile(); next <= 0 || next > networkReportTime+time.Second {
		t.Errorf("the next look is in %s", next)
	}

	// The report from after it has the bridge.
	l.now = end.Add(30 * time.Second)
	l.reported(undoFirst, end.Add(20*time.Second), bridgeOnly())
	for _, step := range []string{"the node still has it", "a day later"} {
		says := l.stays(step)
		for _, want := range []string{"failed to execute nmstatectl set", "The bridge brlab is still on this node", "does not try again by itself", nmcliRemoves} {
			if !strings.Contains(says, want) {
				t.Errorf("%s: %q is not in %q", step, want, says)
			}
		}
		if got := l.bridge(labBrlab).Status.Message; !strings.Contains(got, "node "+undoFirst+": ") || !strings.Contains(got, nmcliRemoves) {
			t.Errorf("%s: the bridge says %q", step, got)
		}
		l.settled(step)
		l.now = l.now.Add(24 * time.Hour)
	}
	if got := l.nncp(undoFirst).GetGeneration(); got != written {
		t.Errorf("the NNCP is written again, for five more tries of the same: generation %d, then %d", written, got)
	}

	// A person removes it: the rest goes on by itself.
	l.reported(undoFirst, l.now, plainNode())
	l.reconcile()
	l.reconcile()
	if l.nncp(undoFirst) != nil || !slices.Contains(absentIn(l.nncp(undoSecond)), "ovs-bridge/"+labBrlab) {
		t.Fatalf("removed by hand, and the rollout does not go on: %+v", l.bridge(labBrlab).Status.Nodes)
	}
	l.enacts(undoSecond, nncpAvailable, "")
	l.endsAt(undoSecond, l.now)
	l.reported(undoSecond, l.now.Add(-time.Second), plainNode())
	l.reconcile()
	l.reconcile()
	if !l.bridgeGone() {
		t.Errorf("no node has it, and the object stays: %+v", l.bridge(labBrlab).Status)
	}
}

// Nmstate says that it removed the bridge, which it looks at itself: the report
// may be the one from the middle of that try.
func TestNetwork_ARemovalThatGoesWellEndsAtOnce(t *testing.T) {
	l := deletedBridge(t, undoFirst)
	l.reported(undoFirst, l.now, plainNode())
	l.stays("nmstate is at work")
	l.enacts(undoFirst, nncpAvailable, "")
	l.endsAt(undoFirst, l.now.Add(time.Second))
	l.now = l.now.Add(2 * time.Second)
	l.reconcile()
	l.reconcile()
	if l.nncp(undoFirst) != nil || !l.bridgeGone() {
		t.Error("the bridge went, and is still waited for")
	}
}

// A node that goes away in the middle of a try is waited for as long as an
// apply may take, and not for good; one that left the cluster not at all.
func TestNetwork_ARemovalDoesNotWaitForeverForANodeThatIsAway(t *testing.T) {
	for name, deleted := range map[string]bool{"it is off": false, "its Node is deleted": true} {
		t.Run(name, func(t *testing.T) {
			l := deletedBridge(t, undoFirst)
			l.reported(undoFirst, l.now, plainNode())
			l.setReady(undoFirst, false)
			l.now = l.now.Add(time.Minute)
			l.stays("away for a minute")
			if deleted {
				if err := l.c.Delete(context.Background(), labNode(undoFirst, false)); err != nil {
					t.Fatal(err)
				}
			} else {
				l.now = l.now.Add(networkApplyTimeout)
			}
			l.reconcile()
			l.reconcile()
			if !l.bridgeGone() {
				t.Errorf("the object stays: %+v", l.bridge(labBrlab).Status)
			}
		})
	}
}

// Nmstate gives up, and the node goes away before it reports again: its last
// report is from the middle of a try. The object stays until the node is back
// and has had the time to report, or until its Node is deleted.
func TestNetwork_ANodeThatGoesAwayAfterNmstateGaveUp(t *testing.T) {
	for _, back := range []string{"with the bridge", "without a new report", "its Node is deleted"} {
		t.Run(back, func(t *testing.T) {
			l := deletedBridge(t, undoFirst)
			l.reported(undoFirst, l.now, plainNode())
			l.now = l.now.Add(4 * time.Minute)
			l.givesUp(undoFirst)
			l.endsAt(undoFirst, l.now)
			l.now = l.now.Add(30 * time.Second)
			l.setReady(undoFirst, false)
			l.stays("just away")
			for _, long := range []time.Duration{networkReportTime, networkRetriesTimeout, 24 * time.Hour} {
				l.now = l.now.Add(long)
				if says := l.stays("away for " + long.String()); !strings.Contains(says, "The node is away") {
					t.Errorf("away for %s: %q", long, says)
				}
			}
			l.settled("away for good")

			switch back {
			case "its Node is deleted":
				if err := l.c.Delete(context.Background(), labNode(undoFirst, false)); err != nil {
					t.Fatal(err)
				}
			case "with the bridge":
				l.setReady(undoFirst, true)
				l.stays("just back")
				l.reported(undoFirst, l.now.Add(time.Minute), bridgeOnly())
				l.now = l.now.Add(time.Hour)
				if says := l.stays("back"); !strings.Contains(says, "is still on this node") {
					t.Errorf("back with the bridge: %q", says)
				}
				return
			default:
				l.setReady(undoFirst, true)
				l.now = l.now.Add(time.Minute)
				l.stays("just back")
				next := l.reconcile()
				if next <= 0 || next > networkReportTime {
					t.Errorf("the next look is in %s", next)
				}
				l.now = l.now.Add(networkReportTime)
			}
			l.reconcile()
			l.reconcile()
			if !l.bridgeGone() {
				t.Errorf("the object stays: %+v", l.bridge(labBrlab).Status)
			}
		})
	}
}

// The node restarts after nmstate gave up, and its NIC has no link: the report
// lists the bridge without the NIC. With DHCP that gave no address there is
// nothing to give back, and the object says how to remove it. With addresses it
// stays until a person moves them. In both the bridge is not forgotten
// (k4all-operator#280).
func TestNetwork_ABridgeWithoutItsNICAfterARestart(t *testing.T) {
	for name, c := range map[string]struct {
		ipv4 map[string]interface{}
		says string
	}{
		"DHCP without an address": {map[string]interface{}{"enabled": true, "dhcp": true}, nmcliRemoves},
		"addresses":               {static4("192.168.1.10"), "no single uplink"},
	} {
		t.Run(name, func(t *testing.T) {
			l := deletedBridge(t, undoFirst)
			l.reported(undoFirst, l.now, plainNode())
			l.now = l.now.Add(4 * time.Minute)
			l.givesUp(undoFirst)
			l.endsAt(undoFirst, l.now)
			l.setReady(undoFirst, false)
			l.now = l.now.Add(5 * time.Minute)
			if says := l.stays("away"); !strings.Contains(says, "The node is away") {
				t.Errorf("away: %q", says)
			}
			l.setReady(undoFirst, true)
			if says := l.stays("just back"); !strings.Contains(says, "The node's next report") {
				t.Errorf("just back: %q", says)
			}
			l.now = l.now.Add(30 * time.Second)
			written := l.nncp(undoFirst).GetGeneration()
			l.reported(undoFirst, l.now, plainNode(ovsBridgeIface(labBrlab, "up", labBrlab), ovsInternal(labBrlab, "up", c.ipv4)))
			for _, step := range []string{"reported", "a day later"} {
				if says := l.stays(step); !strings.Contains(says, c.says) {
					t.Errorf("%s: %q", step, says)
				}
				l.settled(step)
				l.now = l.now.Add(24 * time.Hour)
			}
			if got := l.nncp(undoFirst).GetGeneration(); got != written {
				t.Errorf("the NNCP was written again: generation %d, then %d", written, got)
			}

			l.reported(undoFirst, l.now, plainNode())
			l.reconcile()
			l.reconcile()
			if !l.bridgeGone() {
				t.Errorf("a person removed it, and the object stays: %+v", l.bridge(labBrlab).Status)
			}
		})
	}
}

// A bridge is deleted right after it was made, and the node's report is still
// from before: it is not gone, and nothing is written until the node reports.
func TestNetwork_ABridgeDeletedBeforeItsReport(t *testing.T) {
	l := newNetworkLab(t, true, labNode(undoFirst, false))
	l.reported(undoFirst, l.now, plainNode())
	b := testBridge(labBrlab, nics("ens19"))
	l.create(&b)
	l.reconcile()
	l.enacts(undoFirst, nncpAvailable, "")
	l.endsAt(undoFirst, l.now.Add(4*time.Second))
	l.now = l.now.Add(5 * time.Second)
	l.reconcile()
	before := l.generations(undoFirst)
	if err := l.c.Delete(context.Background(), l.bridge(labBrlab)); err != nil {
		t.Fatal(err)
	}
	if says := l.stays("before the report"); !strings.Contains(says, "whether the node still has brlab") {
		t.Errorf("before the report: %q", says)
	}
	l.untouched("before the report", before)
	l.reported(undoFirst, l.now, bridgeOnly())
	l.reconcile()
	if got := absentIn(l.nncp(undoFirst)); !slices.Contains(got, "ovs-bridge/"+labBrlab) {
		t.Errorf("reported, and not removed: %v", got)
	}
}

func TestNNCP_MayReturn(t *testing.T) {
	const key = "ovs-bridge/brlab"
	end := time.Date(2026, 12, 30, 5, 56, 28, 0, time.UTC)
	with := func(state string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{"desiredState": map[string]interface{}{
			"interfaces": []interface{}{map[string]interface{}{"name": labBrlab, "type": nmstateOVSBridge, "state": state}}}}}}
	}
	node := func(ready corev1.ConditionStatus, since time.Time) *corev1.Node {
		return &corev1.Node{Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
			{Type: corev1.NodeReady, Status: ready, LastTransitionTime: metav1.NewTime(since)}}}}
	}
	here, away := node(corev1.ConditionTrue, end.Add(-time.Hour)), node(corev1.ConditionFalse, end)
	had := nodeIntent{Bridges: []bridgeIntent{{Name: labBrlab}}}
	for name, c := range map[string]struct {
		nncp          nodeNNCP
		node          *corev1.Node
		reported, now time.Duration
		want          bool
	}{
		"during a try":                      {nodeNNCP{state: nncpProgressing, obj: with(nmstateAbsent), applied: had}, here, 0, time.Hour, true},
		"it failed, a report from a try":    {nodeNNCP{state: nncpFailing, obj: with(nmstateAbsent), applied: had}, here, -time.Minute, time.Minute, true},
		"it failed, a report from after it": {nodeNNCP{state: nncpFailing, obj: with(nmstateAbsent), applied: had}, here, 20 * time.Second, time.Minute, false},
		"it failed, a quiet node":           {nodeNNCP{state: nncpFailing, obj: with(nmstateAbsent), applied: had}, here, -time.Minute, 3 * time.Minute, false},
		"it failed, and the node went away": {nodeNNCP{state: nncpFailing, obj: with(nmstateAbsent), applied: had}, away, -time.Minute, 24 * time.Hour, true},
		"it failed, away, and reported":     {nodeNNCP{state: nncpFailing, obj: with(nmstateAbsent), applied: had}, away, 20 * time.Second, time.Minute, false},
		"it failed, and just back":          {nodeNNCP{state: nncpFailing, obj: with(nmstateAbsent), applied: had}, node(corev1.ConditionTrue, end.Add(time.Hour)), -time.Minute, time.Hour + time.Minute, true},
		"it failed, and back for long":      {nodeNNCP{state: nncpFailing, obj: with(nmstateAbsent), applied: had}, node(corev1.ConditionTrue, end.Add(time.Hour)), -time.Minute, 2 * time.Hour, false},
		"it went":                           {nodeNNCP{state: nncpAvailable, obj: with(nmstateAbsent), applied: had}, here, -time.Minute, time.Second, false},
		"just made":                         {nodeNNCP{state: nncpAvailable, obj: with(nmstateUp), written: &had, applied: had}, here, -time.Minute, time.Second, true},
		"never made, nmstate gave up":       {nodeNNCP{state: nncpFailing, obj: with(nmstateUp), written: &had}, here, -time.Minute, time.Second, false},
		"never made, between two tries":     {nodeNNCP{state: nncpProgressing, retries: true, message: "x", obj: with(nmstateUp), written: &had}, here, 0, time.Second, false},
		"never made, during a try":          {nodeNNCP{state: nncpProgressing, retries: true, obj: with(nmstateUp), written: &had}, here, 0, time.Second, true},
		"away":                              {nodeNNCP{state: nncpProgressing, obj: with(nmstateAbsent), applied: had}, away, 0, 9 * time.Minute, true},
		"away for long":                     {nodeNNCP{state: nncpProgressing, obj: with(nmstateAbsent), applied: had}, away, 0, 11 * time.Minute, false},
		"away for long, after a try":        {nodeNNCP{state: nncpProgressing, retries: true, obj: with(nmstateAbsent), applied: had}, away, 0, 11 * time.Minute, true},
		"parked, and away for long":         {nodeNNCP{state: nncpParked, obj: with(nmstateUp), applied: had}, away, 0, 11 * time.Minute, false},
		"parked, and just back":             {nodeNNCP{state: nncpParked, obj: with(nmstateUp), applied: had}, node(corev1.ConditionTrue, end.Add(time.Hour)), 0, time.Hour + time.Minute, true},
		"parked, back and reported":         {nodeNNCP{state: nncpParked, obj: with(nmstateUp), applied: had}, node(corev1.ConditionTrue, end.Add(time.Hour)), time.Hour + time.Minute, time.Hour + time.Minute, false},
	} {
		c.nncp.endedAt, c.nncp.writtenAt, c.nncp.inFlight = end, end, c.nncp.state != nncpAvailable
		if got := c.nncp.mayReturn(key, c.node, end.Add(c.reported), end.Add(c.now)); got != c.want {
			t.Errorf("%s: %t, want %t", name, got, c.want)
		}
	}
	unseen := nodeNNCP{state: nncpFailing, obj: with(nmstateAbsent), applied: had, inFlight: true}
	if unseen.mayReturn(key, here, end, end) {
		t.Error("nmstate never had the NNCP in work, and the bridge is waited for")
	}
	again := nodeNNCP{state: nncpProgressing, obj: with(nmstateAbsent), applied: had, writtenAt: end, endedAt: end}
	if again.mayReturn(key, here, end, end) {
		t.Error("nmstate runs a removal that went well again, and the bridge is waited for")
	}
}

// A person took a part of what nmstate failed to remove off the node: the rest
// is asked for in an NNCP of its own, once.
func TestNNCP_TheRestOfAFailedRemovalIsWrittenOnce(t *testing.T) {
	made := []string{"ovs-bridge/brlab", "ovs-interface/brlab"}
	whole := plainNode(ovsBridgeIface(labBrlab, "up", "ens19", labBrlab), ovsInternal(labBrlab, "up", off))
	rest := plainNode(ovsInternal(labBrlab, "up", off))
	stored := func(p *nodePlan) *nodeNNCP {
		return &nodeNNCP{state: nncpFailing, hash: p.hash, obj: &unstructured.Unstructured{Object: map[string]interface{}{
			"spec": map[string]interface{}{"desiredState": p.desired}}}}
	}
	first, second := planSettled(nil, nil, whole, made...), planSettled(nil, nil, rest, made...)
	if stored(first).undoes(first, whole) {
		t.Error("nothing changed on the node, and the removal is written again")
	}
	if !stored(first).undoes(second, rest) {
		t.Error("the bridge went, and its interface is not asked for again")
	}
	if stored(second).undoes(second, rest) {
		t.Error("the rest is written twice")
	}
}

// While nmstate goes on trying, only who made the change is told to take it
// back: not what goes, not what goes back already, nor what does not change.
func TestNetwork_NoAdviceToTakeBackWhatGoesBack(t *testing.T) {
	const advice = "take the change back"
	step := rolloutStep{step: rolloutApplying, message: retriesMessage(2), reason: k4allv1alpha1.NetworkReasonApplying}
	if made, _ := stepView(step); !strings.Contains(made.message, advice) {
		t.Fatalf("a change that is tried again does not say it: %q", made.message)
	}
	v := networkView{world: &networkWorld{}, decision: rolloutDecision{nodes: map[string]rolloutStep{"n1": step}}}
	_, removal, _, _ := v.removalOn("n1", "ovs-bridge/brlab", k4allv1alpha1.NetworkReasonRemoving)
	owed, _ := owedView(step)
	for name, says := range map[string]string{
		"a removal":            removal,
		"an undo":              v.undoNote("n1", labBrlab, "", k4allv1alpha1.NetworkPhaseApplying, step.message),
		"what does not change": owed.message,
	} {
		if strings.Contains(says, advice) || !strings.Contains(says, "2 of 5 tries of nmstate failed") {
			t.Errorf("%s: %q", name, says)
		}
	}
}

// The command would cut off a node whose addresses the bridge has. DHCP on it
// that gave no address, as on a NIC without a link, is none.
func TestNetwork_ABridgeWithAddressesIsNotRemovedByACommand(t *testing.T) {
	step := rolloutStep{step: rolloutFailed, message: "nmstate could not apply the change: x", reason: k4allv1alpha1.NetworkReasonApplyFailed}
	dhcp := map[string]interface{}{"enabled": true, "dhcp": true}
	for name, c := range map[string]struct {
		ipv4 map[string]interface{}
		says string
	}{
		"no addresses":         {off, nmcliRemoves},
		"DHCP without a link":  {dhcp, nmcliRemoves},
		"the node's addresses": {static4("192.168.1.10"), "move them by hand"},
	} {
		state := plainNode(ovsBridgeIface(labBrlab, "up", "ens19", labBrlab), ovsInternal(labBrlab, "up", c.ipv4))
		v := networkView{world: &networkWorld{states: map[string]*networkState{"n1": state}}, plan: networkPlan{nodes: map[string]*nodePlan{"n1": {settled: true}}}}
		if got := v.stillOn("n1", ifaceKey(nmstateOVSBridge, labBrlab), step); !strings.Contains(got, "The bridge brlab is still on this node") ||
			!strings.Contains(got, c.says) || strings.Contains(got, "nmcli") != (c.says == nmcliRemoves) {
			t.Errorf("%s: %q", name, got)
		}
	}
}
