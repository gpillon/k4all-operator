package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// What a lab's node reported of a network's interface after its first apply
// had failed, the whole entry (nmstate 2.2.62, NetworkManager's device was
// "disconnected"): Open vSwitch and the kernel had none of that name.
const seenLeftover = `{"name": "conf", "state": "down", "type": "ovs-interface"}`

func leftoverIface(t *testing.T, edit map[string]interface{}) map[string]interface{} {
	t.Helper()
	i := map[string]interface{}{}
	if err := json.Unmarshal([]byte(seenLeftover), &i); err != nil {
		t.Fatal(err)
	}
	for key, value := range edit {
		i[key] = value
	}
	return i
}

// planSettled is the plan of n1, whose state is from after nmstate's last
// apply.
func planSettled(bridges []k4allv1alpha1.NetworkBridge, networks []k4allv1alpha1.ClusterNetwork, state *networkState, made ...string) *nodePlan {
	return planOf(bridges, networks, planNode{name: "n1", kind: nodeTypeWorker, state: state, made: made, settled: true})
}

// A network whose first apply failed is deleted: what NetworkManager still
// lists of it is not asked to go, since nmstate fails every NNCP that asks
// it, and with it every other change of the node (k4all-operator#215).
func TestPlan_ALeftoverIsNotRemoved(t *testing.T) {
	made := []string{"ovs-bridge/brlab", "ovs-interface/conf", "ovs-interface/stor7"}
	bridges := []k4allv1alpha1.NetworkBridge{testBridge("brlab", nics("ens20"))}
	stor := testNetwork("stor7", "brlab", 7, staticAccess("n1", "192.168.77.10/24"))
	node := func(conf map[string]interface{}, ports ...string) *networkState {
		return plainNode(ovsBridgeIface("brlab", "up", append(ports, "ens20", "stor7")...),
			ovsInternal("stor7", "up", static4("192.168.77.10")), conf)
	}

	p := planSettled(bridges, []k4allv1alpha1.ClusterNetwork{stor}, node(leftoverIface(t, nil)), made...)
	if len(p.removing) != 0 || slices.Contains(p.made, "ovs-interface/conf") {
		t.Errorf("removing %v, made %v: the leftover is asked to go", p.removing, p.made)
	}
	if i := desiredIface(t, p, "stor7", nmstateOVSInterface); i["state"] != nmstateUp {
		t.Errorf("the other network = %v", i)
	}

	// The last network and the bridge go too, without it.
	p = planSettled(nil, nil, node(leftoverIface(t, nil)), made...)
	if want := []string{"ovs-bridge/brlab", "ovs-interface/stor7"}; !reflect.DeepEqual(p.removing, want) {
		t.Errorf("removing %v, want %v", p.removing, want)
	}

	// Its name is free for a network again.
	conf := testNetwork("conf", "brlab", 77, staticAccess("n1", "192.168.78.10/24"))
	p = planSettled(bridges, []k4allv1alpha1.ClusterNetwork{stor, conf}, node(leftoverIface(t, nil)), made[0], made[2])
	if on := p.networks["conf"]; on.phase == k4allv1alpha1.NetworkPhaseFailed {
		t.Errorf("a new network of that name: %+v", on)
	}
	if i := desiredIface(t, p, "conf", nmstateOVSInterface); i["state"] != nmstateUp {
		t.Errorf("a new network of that name = %v", i)
	}

	// And for a bridge.
	p = planSettled([]k4allv1alpha1.NetworkBridge{bridges[0], testBridge("conf", nics("ens19"))}, []k4allv1alpha1.ClusterNetwork{stor},
		node(leftoverIface(t, nil)), made[0], made[2])
	if on := p.bridges["conf"]; on.phase == k4allv1alpha1.NetworkPhaseFailed {
		t.Errorf("a new bridge of that name: %+v", on)
	}

	// A report from the middle of an apply may show one that nmstate is about
	// to give back: it is not forgotten.
	p = planOf(bridges, []k4allv1alpha1.ClusterNetwork{stor}, planNode{name: "n1", kind: nodeTypeWorker, state: node(leftoverIface(t, nil)), made: made})
	if !reflect.DeepEqual(p.removing, []string{"ovs-interface/conf"}) || !p.writesAbsent("ovs-interface/conf") {
		t.Errorf("in the middle of an apply: removing %v: %v", p.removing, p.desired)
	}
	// Unless no apply that went well had it: there is nothing to give back.
	stored := []portIntent{{Name: "stor7", Bridge: "brlab"}}
	for name, c := range map[string]struct {
		applied nodeIntent
		known   bool
		goes    []string
	}{
		"never applied":                     {nodeIntent{Ports: stored}, true, nil},
		"applied before":                    {nodeIntent{Ports: append(stored, portIntent{Name: "conf", Bridge: "brlab"})}, true, []string{"ovs-interface/conf"}},
		"the own port of an applied bridge": {nodeIntent{Bridges: []bridgeIntent{{Name: "conf"}}}, true, []string{"ovs-interface/conf"}},
		"an older operator's NNCP":          {nodeIntent{}, false, []string{"ovs-interface/conf"}},
	} {
		p = planOf(bridges, []k4allv1alpha1.ClusterNetwork{stor}, planNode{name: "n1", kind: nodeTypeWorker, state: node(leftoverIface(t, nil)), made: made,
			applied: c.applied, appliedKnown: c.known})
		if !slices.Equal(p.removing, c.goes) {
			t.Errorf("%s: removing %v, want %v", name, p.removing, c.goes)
		}
	}

	// One that the node has goes as before, also when it is down.
	for name, c := range map[string]struct {
		conf  map[string]interface{}
		ports []string
	}{
		"it is up":                          {conf: leftoverIface(t, map[string]interface{}{"state": "up"})},
		"NetworkManager does not manage it": {conf: leftoverIface(t, map[string]interface{}{"state": "ignore"})},
		"it has a MAC address":              {conf: leftoverIface(t, map[string]interface{}{"mac-address": "B6:65:7E:46:72:20"})},
		"it has a profile":                  {conf: leftoverIface(t, map[string]interface{}{"profile-name": "conf-if"})},
		"it names its bridge":               {conf: leftoverIface(t, map[string]interface{}{"controller": "brlab"})},
		"its bridge names it":               {conf: leftoverIface(t, nil), ports: []string{"conf"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := planSettled(bridges, []k4allv1alpha1.ClusterNetwork{stor}, node(c.conf, c.ports...), made...)
			if !reflect.DeepEqual(p.removing, []string{"ovs-interface/conf"}) || !slices.Contains(p.made, "ovs-interface/conf") {
				t.Errorf("removing %v, made %v: an interface of the node is forgotten", p.removing, p.made)
			}
		})
	}
}

// A node that is stuck already: nmstate failed the NNCP that has the leftover
// absent, and the plan's hash is that NNCP's, as it does not tell what goes.
// It is written again, once. An NNCP that nmstate is still trying is not, nor
// one that failed to remove what the node has.
func TestNNCP_AFailedRemovalOfALeftoverIsWrittenAgain(t *testing.T) {
	bridges := []k4allv1alpha1.NetworkBridge{testBridge("brlab", nics("ens20"))}
	made := []string{"ovs-bridge/brlab", "ovs-interface/conf"}
	node := func(conf map[string]interface{}) *networkState {
		return plainNode(ovsBridgeIface("brlab", "up", "ens20"), conf)
	}
	there := node(ovsInternal("conf", "up", static4("192.168.78.10")))
	stuck := planSettled(bridges, nil, there, made...)
	if !reflect.DeepEqual(stuck.removing, []string{"ovs-interface/conf"}) {
		t.Fatalf("removing %v", stuck.removing)
	}
	stored := func(p *nodePlan, state string) *nodeNNCP {
		obj := &unstructured.Unstructured{Object: map[string]interface{}{}}
		if err := unstructured.SetNestedField(obj.Object, p.desired, "spec", "desiredState"); err != nil {
			t.Fatal(err)
		}
		return &nodeNNCP{obj: obj, state: state, hash: p.hash}
	}
	if stored(stuck, nncpFailing).undoes(stuck, there) {
		t.Error("a removal of what the node has is written again: nmstate has failed it, and would for ever")
	}

	left := node(leftoverIface(t, nil))
	now := planSettled(bridges, nil, left, made...)
	if now.hash != stuck.hash {
		t.Fatal("the hash tells the removal: this case is gone")
	}
	if !stored(stuck, nncpFailing).undoes(now, left) {
		t.Error("the NNCP that fails on the leftover stays")
	}
	if stored(stuck, nncpProgressing).undoes(now, left) {
		t.Error("an NNCP that nmstate is trying is written again")
	}
	if stored(now, nncpFailing).undoes(now, left) {
		t.Error("the NNCP without the removal is written again")
	}
}

// Nmstate failed a removal because it still finds the interface: the device of
// a network whose first apply failed stays NetworkManager's after a later
// apply went well. The interface then goes with its bridge, and is not written
// absent.
func TestPlan_WhatIsStillFoundGoesWithItsBridge(t *testing.T) {
	const conf = "ovs-interface/conf"
	brlab := []k4allv1alpha1.NetworkBridge{testBridge("brlab", nics("ens20"))}
	made := []string{"ovs-bridge/brlab", conf, "ovs-interface/stor7"}
	stor := []k4allv1alpha1.ClusterNetwork{testNetwork("stor7", "brlab", 7, staticAccess("n1", "192.168.77.10/24"))}
	up := ovsInternal("conf", "up", static4("192.168.78.10"))
	state := plainNode(ovsBridgeIface("brlab", "up", "ens20", "stor7", "conf"), ovsInternal("stor7", "up", static4("192.168.77.10")), up)
	plan := func(bridges []k4allv1alpha1.NetworkBridge, networks []k4allv1alpha1.ClusterNetwork, state *networkState, found bool, made ...string) *nodePlan {
		return planOf(bridges, networks, planNode{name: "n1", kind: nodeTypeWorker, state: state, made: made, settled: true, stillFound: found})
	}

	first, second := plan(brlab, stor, state, false, made...), plan(brlab, stor, state, true, made...)
	if !first.writesAbsent(conf) || second.writesAbsent(conf) {
		t.Errorf("conf is absent: first %t, want true; after the failure %t, want false", first.writesAbsent(conf), second.writesAbsent(conf))
	}
	if first.hash != second.hash || !slices.Equal(second.removing, []string{conf}) || !slices.Contains(second.made, conf) {
		t.Errorf("after the failure: hash %s -> %s, removing %v, made %v", first.hash, second.hash, second.removing, second.made)
	}
	if ports := bridgePorts(desiredIface(t, second, "brlab", nmstateOVSBridge)); !slices.Equal(ports, []string{"ens20", "stor7"}) {
		t.Errorf("the ports of the bridge: %v", ports)
	}

	// The bridge goes, with a port of its own name: it is all that is named.
	alone := plainNode(ovsBridgeIface("brlab", "up", "brlab", "conf"), ovsInternal("brlab", "up", off), up)
	p := plan(nil, nil, alone, true, "ovs-bridge/brlab", "ovs-interface/brlab", conf)
	if got := removedBy(p); !slices.Equal(got, []string{"ovs-bridge/brlab"}) || len(p.removing) != 3 {
		t.Errorf("the bridge goes: absent %v, removing %v", got, p.removing)
	}

	// On a bridge that is not k4all's: its port list, without the network.
	br0 := []k4allv1alpha1.NetworkBridge{testBridge("br0", &k4allv1alpha1.BridgeUplink{DefaultRoute: true})}
	main := func(nicState string) *networkState {
		nic := ethernet(labNIC, off, off)
		nic["state"] = nicState
		s := carryingNode()
		for i, iface := range s.current["interfaces"].([]interface{}) {
			switch iface := iface.(map[string]interface{}); {
			case iface["name"] == labNIC:
				s.current["interfaces"].([]interface{})[i] = nic
			case iface["type"] == nmstateOVSBridge:
				s.current["interfaces"].([]interface{})[i] = ovsBridgeIface("br0", "up", labNIC, "br0", "conf")
			}
		}
		s.current["interfaces"] = append(s.current["interfaces"].([]interface{}), up)
		return s
	}
	p = plan(br0, nil, main("up"), true, conf)
	if ports := bridgePorts(desiredIface(t, p, "br0", nmstateOVSBridge)); p.writesAbsent(conf) || !slices.Equal(ports, []string{labNIC, "br0"}) {
		t.Errorf("a bridge the node had: ports %v, %v", ports, p.desired)
	}
	// A report without the NIC it has: the list would take the NIC away.
	bare := main("up")
	for i, iface := range bare.current["interfaces"].([]interface{}) {
		if iface, _ := iface.(map[string]interface{}); iface["type"] == nmstateOVSBridge {
			bare.current["interfaces"].([]interface{})[i] = ovsBridgeIface("br0", "up", "br0", "conf")
		}
	}
	p = plan(nil, nil, bare, true, conf)
	if !p.writesAbsent(conf) || p.writes("br0", nmstateOVSBridge) {
		t.Errorf("a bridge reported without its NIC is written: %v", p.desired)
	}
	// With its NIC away for a moment the list would lose the NIC.
	p = plan(br0, nil, main("down"), true, conf)
	if !p.writesAbsent(conf) || p.writes("br0", nmstateOVSBridge) {
		t.Errorf("a bridge whose NIC is down is written: %v", p.desired)
	}
}

// stillFoundSaid is nmstate's failure, as the lab's node said it.
const stillFoundSaid = "NmstateError: VerificationError: Absent/Down interface conf/ovs-interface still found as OvsInterface(OvsInterface " +
	"{ base: BaseInterface { name: \"conf\", profile_name: None } }): failed to execute nmstatectl set"

// A bridge without an uplink has its own port since before the removal that
// failed: that port is applied, and the removal goes on. One that the failed
// NNCP was the first to give is not.
func TestNNCP_AFailedRemovalLeavesTheOwnPort(t *testing.T) {
	const name = "br-lab"
	alone := []k4allv1alpha1.NetworkBridge{testBridge(name, nil)}
	up := ovsInternal("conf", "up", static4("192.168.78.10"))
	state := plainNode(ovsBridgeIface(name, "up", name, "conf"), ovsInternal(name, "up", off), up)
	made := []string{ifaceKey(nmstateOVSBridge, name), ifaceKey(nmstateOVSInterface, name), "ovs-interface/conf"}
	node := planNode{name: "n1", kind: nodeTypeWorker, state: state, made: made, anchored: []string{name}, settled: true}
	first := planOf(alone, nil, node)
	if !first.writesAbsent("ovs-interface/conf") {
		t.Fatalf("the network is not removed: %v", first.desired)
	}
	nncp := &nodeNNCP{obj: &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{"desiredState": first.desired}}},
		state: nncpFailing, message: stillFoundSaid, hash: first.hash}

	node.anchored, node.stillFound = nncp.anchored(), true
	second := planOf(alone, nil, node)
	if !slices.Contains(second.removing, "ovs-interface/conf") || second.writesAbsent("ovs-interface/conf") || !nncp.undoes(second, state) {
		t.Errorf("after the failure: anchored %v, held %v, removing %v, undoes %t", node.anchored, second.held, second.removing, nncp.undoes(second, state))
	}
	nncp.anchoring = []string{name}
	if got := nncp.anchored(); len(got) != 0 {
		t.Errorf("a port that only the failed NNCP gives counts as applied: %v", got)
	}
	nncp.anchoring, nncp.message = nil, "NmstateError: something else"
	if got := nncp.anchored(); len(got) != 0 {
		t.Errorf("after another failure: %v", got)
	}
}

// What nmstate applied last says what it may give back, except after an NNCP
// that recorded nothing, and after a removal that failed.
func TestNNCP_AppliedKnown(t *testing.T) {
	with := func(state string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{"desiredState": map[string]interface{}{
			"interfaces": []interface{}{map[string]interface{}{"name": "conf", "type": nmstateOVSInterface, "state": state}}}}}}
	}
	for name, c := range map[string]struct {
		nncp nodeNNCP
		want bool
	}{
		"a first apply that failed":    {nodeNNCP{state: nncpFailing, written: &nodeIntent{}, obj: with(nmstateUp)}, true},
		"a removal that went well":     {nodeNNCP{state: nncpAvailable, written: &nodeIntent{}, obj: with(nmstateAbsent)}, true},
		"a removal that failed":        {nodeNNCP{state: nncpFailing, written: &nodeIntent{}, obj: with(nmstateAbsent)}, false},
		"only a port of its own name":  {nodeNNCP{state: nncpAvailable, written: &nodeIntent{}, obj: with(nmstateUp), anchoring: []string{"br-lab"}}, false},
		"nmstate is at work":           {nodeNNCP{state: nncpProgressing, written: &nodeIntent{}, obj: with(nmstateUp)}, false},
		"an NNCP that does not say it": {nodeNNCP{state: nncpAvailable, obj: with(nmstateUp)}, false},
	} {
		if got := c.nncp.appliedKnown(); got != c.want {
			t.Errorf("%s: %t, want %t", name, got, c.want)
		}
	}
}

// nmstate writes a node's report only when something is different: on a quiet
// node it stays the one of the moment the apply ended.
func TestNNCP_SettledOnAQuietNode(t *testing.T) {
	end := time.Date(2026, 12, 29, 8, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		state         string
		reported, now time.Duration
		want          bool
	}{
		{nncpAvailable, 2 * time.Second, time.Minute, false},
		{nncpAvailable, 2 * time.Second, 3 * time.Minute, true},
		{nncpAvailable, 40 * time.Second, time.Minute, true},
		{nncpFailing, -time.Hour, time.Minute, false},
		{nncpFailing, -time.Hour, 3 * time.Minute, true},
		{nncpProgressing, time.Minute, time.Hour, false},
	} {
		if got := (&nodeNNCP{state: c.state, endedAt: end}).settled(end.Add(c.reported), end.Add(c.now)); got != c.want {
			t.Errorf("%s, reported %s and now %s after the end: %t, want %t", c.state, c.reported, c.now, got, c.want)
		}
	}
	// Nothing else brings a reconcile at that moment.
	w := &networkWorld{nncps: map[string]*nodeNNCP{"n1": {state: nncpFailing, endedAt: end, writtenAt: end.Add(-time.Hour)}}}
	if got := w.settlesIn(end.Add(time.Minute)); got <= 0 || got > networkReportTime {
		t.Errorf("the next look is in %s", got)
	}
	if got := w.settlesIn(end.Add(time.Hour)); got != 0 {
		t.Errorf("an hour later the next look is in %s", got)
	}
}

// From nmstate's failure to the end, and the bridge right after it.
func TestNetwork_ARemovalThatNmstateStillFindsGoesOn(t *testing.T) {
	ctx := context.Background()
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	at := func(field string, when time.Time) {
		t.Helper()
		gvk, name := nnsGVK, "net-w1"
		if field == "conditions" {
			gvk, name = nnceGVK, "net-w1."+lab.nncp("net-w1").GetName()
		}
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(gvk)
		if err := lab.c.Get(ctx, types.NamespacedName{Name: name}, obj); err != nil {
			t.Fatal(err)
		}
		if field == "conditions" {
			list, _, _ := unstructured.NestedSlice(obj.Object, "status", field)
			list[0].(map[string]interface{})["lastTransitionTime"] = when.UTC().Format(time.RFC3339)
			_ = unstructured.SetNestedSlice(obj.Object, list, "status", field)
		} else {
			_ = unstructured.SetNestedField(obj.Object, when.UTC().Format(time.RFC3339), "status", field)
		}
		if err := lab.c.Update(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	b := testBridge(labBrlab, nics("ens19"))
	stor := testNetwork("stor", labBrlab, 7, staticAccess("net-w1", "192.168.77.10/24"))
	conf := testNetwork("conf", labBrlab, 77, staticAccess("net-w1", "192.168.78.10/24"))
	lab.create(&b)
	lab.create(&stor)
	lab.create(&conf)
	lab.reports("net-w1", plainNode())
	lab.reconcile()
	lab.enacts("net-w1", nncpAvailable, "")
	both := bridgedNode("192.168.77.10")
	both.current["interfaces"].([]interface{})[3] = ovsBridgeIface(labBrlab, "up", "ens19", "stor", "conf")
	both.current["interfaces"] = append(both.current["interfaces"].([]interface{}), ovsInternal("conf", "up", static4("192.168.78.10")))
	lab.reports("net-w1", both)
	lab.reconcile()

	if err := lab.c.Delete(ctx, lab.network("conf")); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()
	if got := absentIn(lab.nncp("net-w1")); !slices.Equal(got, []string{"ovs-interface/conf"}) {
		t.Fatalf("absent %v", got)
	}
	ended := lab.now
	lab.enacts("net-w1", nncpFailing, stillFoundSaid)
	at("conditions", ended)
	lab.reconcile()
	written := lab.nncp("net-w1")
	if got := absentIn(written); len(got) != 0 {
		t.Fatalf("after the failure: absent %v", got)
	}
	lab.reconcile()
	if again := lab.nncp("net-w1"); again.GetGeneration() != written.GetGeneration() {
		t.Error("it is written again while nmstate applies it")
	}
	if n := lab.network("conf"); len(n.Finalizers) == 0 {
		t.Error("the network was let go before its interface left the node")
	}

	// It goes, and NetworkManager's device stays: nothing more is asked.
	ended = ended.Add(time.Minute)
	lab.now = ended.Add(10 * time.Second)
	lab.enacts("net-w1", nncpAvailable, "")
	at("conditions", ended)
	after := bridgedNode("192.168.77.10")
	after.current["interfaces"] = append(after.current["interfaces"].([]interface{}), leftoverIface(t, nil))
	lab.reports("net-w1", after)
	at("lastSuccessfulUpdateTime", ended.Add(2*time.Second))
	lab.reconcile()
	lab.reconcile()
	if err := lab.c.Get(ctx, types.NamespacedName{Name: "conf"}, &k4allv1alpha1.ClusterNetwork{}); !apierrors.IsNotFound(err) {
		t.Errorf("the deleted network is still there: %v", err)
	}
	if again := lab.nncp("net-w1"); again.GetGeneration() != written.GetGeneration() {
		t.Errorf("the NNCP is written again: absent %v", absentIn(again))
	}

	// The rest goes a moment later: the leftover is not asked for again.
	for _, obj := range []client.Object{lab.network("stor"), lab.bridge(labBrlab)} {
		if err := lab.c.Delete(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	lab.reconcile()
	if got := absentIn(lab.nncp("net-w1")); slices.Contains(got, "ovs-interface/conf") || !slices.Contains(got, "ovs-bridge/"+labBrlab) {
		t.Errorf("the bridge goes: absent %v", got)
	}
}
