package controller

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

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
