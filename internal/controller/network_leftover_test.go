package controller

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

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

	p := planOne(t, bridges, []k4allv1alpha1.ClusterNetwork{stor}, node(leftoverIface(t, nil)), made...)
	if len(p.removing) != 0 || slices.Contains(p.made, "ovs-interface/conf") {
		t.Errorf("removing %v, made %v: the leftover is asked to go", p.removing, p.made)
	}
	if i := desiredIface(t, p, "stor7", nmstateOVSInterface); i["state"] != nmstateUp {
		t.Errorf("the other network = %v", i)
	}

	// The last network and the bridge go too, without it.
	p = planOne(t, nil, nil, node(leftoverIface(t, nil)), made...)
	if want := []string{"ovs-bridge/brlab", "ovs-interface/stor7"}; !reflect.DeepEqual(p.removing, want) {
		t.Errorf("removing %v, want %v", p.removing, want)
	}

	// Its name is free for a network again.
	conf := testNetwork("conf", "brlab", 77, staticAccess("n1", "192.168.78.10/24"))
	p = planOne(t, bridges, []k4allv1alpha1.ClusterNetwork{stor, conf}, node(leftoverIface(t, nil)), made[0], made[2])
	if on := p.networks["conf"]; on.phase == k4allv1alpha1.NetworkPhaseFailed {
		t.Errorf("a new network of that name: %+v", on)
	}
	if i := desiredIface(t, p, "conf", nmstateOVSInterface); i["state"] != nmstateUp {
		t.Errorf("a new network of that name = %v", i)
	}

	// And for a bridge.
	p = planOne(t, []k4allv1alpha1.NetworkBridge{bridges[0], testBridge("conf", nics("ens19"))}, []k4allv1alpha1.ClusterNetwork{stor},
		node(leftoverIface(t, nil)), made[0], made[2])
	if on := p.bridges["conf"]; on.phase == k4allv1alpha1.NetworkPhaseFailed {
		t.Errorf("a new bridge of that name: %+v", on)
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
			p := planOne(t, bridges, []k4allv1alpha1.ClusterNetwork{stor}, node(c.conf, c.ports...), made...)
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
	stuck := planOne(t, bridges, nil, there, made...)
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
	now := planOne(t, bridges, nil, left, made...)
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
