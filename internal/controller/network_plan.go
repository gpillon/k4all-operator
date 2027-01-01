package controller

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"sort"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The plan of the node network: what the NetworkBridges and the
// ClusterNetworks ask of each node, checked against the node's network as
// nmstate reports it, and rendered as the desiredState of the node's
// NodeNetworkConfigurationPolicy. Nothing here reads the cluster.
//
// A spec the plan cannot make on a node changes nothing there: a bridge or
// a network interface whose plan fails stays as nmstate last applied it
// (keep, keepPort). Only a deletion, or a valid nodeSelector that leaves a
// node out (or a network without an address for it), removes them.
//
// Nothing here knows the CNI either: a bridge, a node port and an
// attachment are the same on Calico, on Cilium or on any other.

// planNode is a node as the plan needs it.
type planNode struct {
	name   string
	labels map[string]string
	// kind is worker, control or bootstrap (resolveNodeType).
	kind string
	// state is the node's NodeNetworkState; nil when nmstate has none.
	state *networkState
	// made are the interfaces k4all made on the node earlier (ifaceKeys),
	// as the node's NNCP remembers them.
	made []string
	// applied is what nmstate last applied on the node, as the node's NNCP
	// remembers it.
	applied nodeIntent
	// asked is what nmstate applies on the node now, or applied a moment ago:
	// the state may be from the middle of it. nil at any other time.
	asked *nodeIntent
	// internals are the OVS internal interfaces that the NNCP asked writes
	// (ovsInternals): a bridge named among them is given the node's
	// addresses by it.
	internals []string
	// anchored are the bridges whose port of their own name nmstate has
	// applied with the node's NNCP (nodeNNCP.anchored).
	anchored []string
	// settled: the state is from after nmstate's last apply, not from the
	// middle of it, where an interface that nmstate is about to give back
	// looks like a leftover.
	settled bool
	// appliedKnown: applied is all that nmstate has of k4all's on the node,
	// or may give back to it (nodeNNCP.appliedKnown).
	appliedKnown bool
	// mayReturn tells of what k4all made, by ifaceKey, whether the node may
	// have it though its report does not list it (nodeNNCP.mayReturn); nil for
	// a node without an NNCP.
	mayReturn func(key string) bool
	// stillFound: nmstate failed the node's NNCP because an internal
	// interface that went is still found (leftoverFound).
	stillFound bool
	// written is what the node's NNCP says, applied or failed: a bridge that
	// takes the addresses in it has waited for them already (addressWait).
	written *nodeIntent
	// mtus are the MTUs the node's NICs had, as the node's NNCP remembers
	// them; mtusApplied: nmstate applied that NNCP, so the markers on the
	// node have nothing to add.
	mtus        nicMTUs
	mtusApplied bool
	// uplinks are the NICs of each bridge on the node as its status last said
	// them.
	uplinks map[string][]string
	// addressWait says why a bridge cannot take the node's addresses from a
	// NIC yet ("" when it can); nil when nothing makes it wait. The one CNI
	// that needs it is Cilium: the bridge must be among the devices of the
	// node's agent first (hooks.CiliumAgents).
	addressWait func(bridge string) string
	// vip is the API VIP the node announces, on the control planes of an HA
	// cluster; nil on the other nodes.
	vip *apiVIP
}

// networkPlan is the plan of every node, and what is wrong with a network
// on all of them.
type networkPlan struct {
	nodes map[string]*nodePlan
	// networkErrors says why a network is not rendered at all.
	networkErrors map[string]string
	// bridgeErrors says why a bridge is on no node: its nodeSelector is
	// not valid.
	bridgeErrors map[string]string
}

// waitsForCNI tells whether a bridge waits on some node for the CNI to
// know it before it takes the node's addresses (planNode.addressWait).
func (p networkPlan) waitsForCNI() bool {
	for _, n := range p.nodes {
		for _, on := range n.bridges {
			if on.phase == k4allv1alpha1.NetworkPhasePending && on.carries {
				return true
			}
		}
	}
	return false
}

// nodePlan is the plan of one node.
type nodePlan struct {
	// waiting says why the node has no plan yet: nmstate has not reported
	// its network.
	waiting string
	// portless names the bridges whose ports the node's report leaves out,
	// though they have some (network_portless.go), with ", " between several:
	// nothing is written for the node on this plan. "" when there is none.
	portless string
	// missedUplink are the NICs that the report leaves out of the main bridge,
	// while it names other ports of it (nodeRender.missedUplink).
	missedUplink string
	// intent is what the node gets, and hash names it: the NNCP is written
	// again when the hash changes, and only then.
	intent nodeIntent
	hash   string
	// desired is the NNCP's desiredState; nil when there is nothing to
	// configure and nothing to remove.
	desired map[string]interface{}
	// made is what the NNCP remembers after this plan: what it makes, and
	// what it still removes.
	made []string
	// removing are the interfaces the desiredState removes.
	removing []string
	// unsure are the interfaces k4all made that should go and that the node's
	// report does not list, when that report may be from the middle of an apply
	// (planNode.mayReturn): made keeps them, and nothing is written for the node
	// on this plan, as it does not know what goes with them.
	unsure []string
	// settled is planNode's: the node's report is from after nmstate's last
	// apply.
	settled bool
	// anchoring are the bridges the desiredState only gives a port of
	// their own name, and writes otherwise as the node has them
	// (renderAnchoring): the rest of their change follows with the next
	// NNCP.
	anchoring []string
	// held are the ports of those bridges, by ifaceKey, with their bridge:
	// written as the node has them, whatever the plan wants of them.
	held map[string]string
	// stuck are the bridges that should go and cannot: they carry the
	// node's addresses and have no single uplink to give them back to. The
	// node's NNCP stays for them, also with nothing to write: it remembers that
	// k4all made them.
	stuck []string
	// untouched: a network's interface stays on a bridge whose uplink k4all does
	// not know (unknownUplink), and the desiredState names neither.
	untouched bool
	// vip is the move of the node's main address that the API VIP must
	// follow; nil when the plan has none.
	vip *vipMove
	// mtus is what the NNCP remembers of the MTUs the NICs had.
	mtus nicMTUs
	// takes: a bridge takes the node's addresses from a NIC in this plan.
	takes bool
	// gives: a bridge gives the node's addresses back in this plan.
	gives bool
	// vipLater is the move of a bridge that waits for the CNI before it
	// takes the addresses (addressWait), as vip will be.
	vipLater *vipMove
	bridges  map[string]bridgeOnNode
	networks map[string]networkOnNode
}

// bridgeOnNode is a NetworkBridge on one node.
type bridgeOnNode struct {
	// phase is set when the plan settles it: Skipped, Adopted, Failed or
	// Pending. Empty: the bridge is in the node's NNCP, and its phase is
	// the rollout's.
	phase   string
	message string
	// reason is the NetworkReason* of the phase the plan settles.
	reason  string
	uplink  []string
	bond    string
	carries bool
	// kept: its plan failed, and the node keeps the bridge as it has it.
	kept bool
	// warning is what a person has to correct though the bridge is Ready: the
	// bridge's own message says it too, for the node with the least uplinkMTU
	// (the MTU of the uplink that the warning is about).
	warning   string
	uplinkMTU int32
}

// networkOnNode is a ClusterNetwork on one node.
type networkOnNode struct {
	// phase, message and reason as bridgeOnNode's.
	phase   string
	message string
	reason  string
	// port: the node gets an interface on the network.
	port bool
	// kept: the plan failed, and the node keeps the interface as it has it.
	kept bool
	// byBridge: it failed because its bridge's plan failed on the node.
	byBridge bool
}

// A spec the operator cannot plan changes nothing on the nodes: the
// message of what failed says so where something is kept.
const (
	nodeKeepsNote  = "the node keeps its current configuration"
	nodesKeepNote  = "the nodes keep their current configuration"
	keepsSeparator = "; "
)

// nodeIntent is what a node gets, without what is read from the node (the
// addresses a bridge takes over): its hash changes when the bridges or the
// networks change, not when nmstate reports the node again.
type nodeIntent struct {
	Bridges []bridgeIntent `json:"bridges,omitempty"`
	Ports   []portIntent   `json:"ports,omitempty"`
}

// bridgeIntent is an OVS bridge k4all makes on a node.
type bridgeIntent struct {
	Name string `json:"name"`
	// Port is the uplink: a NIC, or the bond. Empty: no uplink.
	Port string `json:"port,omitempty"`
	// Members are the NICs of the bond, when the uplink is one k4all makes.
	Members  []string `json:"members,omitempty"`
	BondMode string   `json:"bondMode,omitempty"`
	MTU      int32    `json:"mtu,omitempty"`
}

// portIntent is a node's interface on a network: an internal port of a
// bridge.
type portIntent struct {
	Name   string `json:"name"`
	Bridge string `json:"bridge"`
	VLAN   int32  `json:"vlan,omitempty"`
	MTU    int32  `json:"mtu,omitempty"`
	DHCP   bool   `json:"dhcp,omitempty"`
	// Address is the static address, as address/prefix.
	Address string `json:"address,omitempty"`
	// Adopted: the bridge is one k4all did not make.
	Adopted bool `json:"adopted,omitempty"`
}

func (i nodeIntent) empty() bool { return len(i.Bridges) == 0 && len(i.Ports) == 0 }

func (i nodeIntent) hash() string {
	raw, _ := json.Marshal(i)
	return hashHex(raw, 16)
}

// defaultBondMode is the mode of a bond whose spec names none: it needs
// nothing on the switch.
const defaultBondMode = "active-backup"

// byAge sorts objects oldest first, then by name: of two that want the
// same thing, the older has it.
func byAge[T any](items []T, meta func(*T) (int64, string)) {
	sort.SliceStable(items, func(a, b int) bool {
		ta, na := meta(&items[a])
		tb, nb := meta(&items[b])
		if ta != tb {
			return ta < tb
		}
		return na < nb
	})
}

// planNetwork is the plan of every node for the bridges and the networks
// that are wanted (not being deleted).
func planNetwork(bridges []k4allv1alpha1.NetworkBridge, networks []k4allv1alpha1.ClusterNetwork, nodes []planNode) networkPlan {
	bridges, networks = slices.Clone(bridges), slices.Clone(networks)
	byAge(bridges, func(b *k4allv1alpha1.NetworkBridge) (int64, string) { return b.CreationTimestamp.Unix(), b.Name })
	byAge(networks, func(n *k4allv1alpha1.ClusterNetwork) (int64, string) { return n.CreationTimestamp.Unix(), n.Name })

	checks := checkNetworks(bridges, networks)
	plan := networkPlan{nodes: map[string]*nodePlan{}, networkErrors: map[string]string{}, bridgeErrors: map[string]string{}}
	for name, c := range checks {
		if c.err != "" {
			plan.networkErrors[name] = c.err
		}
	}
	// Each bridge's nodeSelector, once; one that is not valid is in no
	// selectors, and fails the bridge on every node. So does a confirm
	// timeout that is no duration: the change fails closed.
	selectors := map[string]labels.Selector{}
	for _, b := range bridges {
		if why := confirmTimeoutError(b.Annotations); why != "" && b.DeletionTimestamp.IsZero() {
			plan.bridgeErrors[b.Name] = why
			continue
		}
		selector, err := nodeSelectorOf(b.Spec.NodeSelector)
		if err != nil {
			plan.bridgeErrors[b.Name] = err.Error()
			continue
		}
		selectors[b.Name] = selector
	}
	for _, node := range nodes {
		plan.nodes[node.name] = nodePlanOf(bridges, networks, checks, selectors, plan.bridgeErrors, node)
	}
	return plan
}

// nodePlanOf is the plan of one node.
func nodePlanOf(bridges []k4allv1alpha1.NetworkBridge, networks []k4allv1alpha1.ClusterNetwork, checks map[string]networkCheck,
	selectors map[string]labels.Selector, bridgeErrors map[string]string, node planNode) *nodePlan {
	p := &nodePlan{bridges: map[string]bridgeOnNode{}, networks: map[string]networkOnNode{}, settled: node.settled}
	if node.state == nil {
		p.waiting = "nmstate has not reported this node's network yet"
		for _, b := range bridges {
			p.bridges[b.Name] = bridgeOnNode{phase: k4allv1alpha1.NetworkPhasePending, message: p.waiting,
				reason: k4allv1alpha1.NetworkReasonUnreported}
		}
		for _, n := range networks {
			p.networks[n.Name] = networkOnNode{phase: k4allv1alpha1.NetworkPhasePending, message: p.waiting,
				reason: k4allv1alpha1.NetworkReasonUnreported}
		}
		return p
	}
	r := &nodeRender{state: node.state, made: map[string]bool{}, taken: map[string]string{}, mtu: map[string]int32{},
		applied: node.applied, addressWait: node.addressWait, vip: node.vip, internals: node.internals, anchored: node.anchored,
		uplinks: node.uplinks, settled: node.settled, appliedKnown: node.appliedKnown, stillFound: node.stillFound,
		mayReturn: node.mayReturn}
	if node.asked != nil {
		r.asked = *node.asked
	}
	if node.written != nil {
		r.written = *node.written
	}
	for _, key := range node.made {
		r.made[key] = true
	}
	r.claimMarked(bridges, networks)
	r.readMTUs(node)
	if portless := r.portlessBridges(bridges, selectors, node); len(portless) > 0 {
		p.portless, p.missedUplink, r.portless = strings.Join(portless, ", "), r.missedUplink(portless), true
		r.state = r.withPorts(portless)
	}
	// The NICs of the node's bridges, as nmstate applied them, stay theirs
	// while they are wanted, even before nmstate reports them as their
	// ports: a bridge whose plan fails keeps them (keep).
	for i := range node.applied.Bridges {
		b := &node.applied.Bridges[i]
		if !slices.ContainsFunc(bridges, func(w k4allv1alpha1.NetworkBridge) bool { return w.Name == b.Name }) {
			continue
		}
		for _, nic := range append(b.nics(), b.Port) {
			if nic != "" {
				r.taken[nic] = b.Name
			}
		}
	}

	for i := range bridges {
		b := &bridges[i]
		selector, valid := selectors[b.Name]
		var on bridgeOnNode
		var intent *bridgeIntent
		switch {
		case valid && !selector.Matches(labels.Set(node.labels)):
			// Outside the selection: what k4all made of it there is removed.
			p.bridges[b.Name] = bridgeOnNode{phase: k4allv1alpha1.NetworkPhaseSkipped, reason: k4allv1alpha1.NetworkReasonOutsideSelector}
			continue
		case !valid:
			// It may or may not select the node: it fails there.
			on, intent = failedBridge("%s", bridgeErrors[b.Name])
		default:
			on, intent = r.bridge(b, node.name)
		}
		if on.phase == k4allv1alpha1.NetworkPhaseFailed {
			on, intent = r.keep(b.Name, on, node.applied)
		}
		p.bridges[b.Name] = on
		switch {
		case intent != nil:
			p.intent.Bridges = append(p.intent.Bridges, *intent)
			r.mtu[b.Name] = intent.MTU
		case b.Spec.MTU != nil:
			r.mtu[b.Name] = *b.Spec.MTU
		}
	}
	r.planPorts(p, networks, checks, node)
	sort.Slice(p.intent.Bridges, func(a, b int) bool { return p.intent.Bridges[a].Name < p.intent.Bridges[b].Name })
	sort.Slice(p.intent.Ports, func(a, b int) bool { return p.intent.Ports[a].Name < p.intent.Ports[b].Name })
	p.hash = p.intent.hash()
	r.releaseUnplanned(p)
	p.mtus = r.recordMTUs(p)
	r.render(p)
	if p.portless != "" {
		// No address moves on it either.
		return p
	}
	p.vip = r.vipMoveOf(p)
	p.vipLater = r.vipLater
	for bridge, source := range r.sources {
		p.takes = p.takes || (source != "" && source != bridge)
	}
	p.gives = len(r.given) > 0
	return p
}

// planPorts plans the interfaces of the networks on the node.
func (r *nodeRender) planPorts(p *nodePlan, networks []k4allv1alpha1.ClusterNetwork, checks map[string]networkCheck, node planNode) {
	wants := make([]portWish, len(networks))
	for i := range networks {
		n := &networks[i]
		w := &wants[i]
		w.network = n.Name
		w.on, w.intent = r.network(n, checks[n.Name], p.bridges, node.name)
		w.applied = node.applied.port(networkInterfaceName(n.Name))
		// What the node keeps of the network when it cannot have it as asked.
		failed := w.on
		if w.intent != nil {
			failed = networkOnNode{phase: k4allv1alpha1.NetworkPhaseFailed}
		}
		_, w.kept = r.keepPort(n, failed, p, node.applied)
	}
	shareAddresses(wants)
	for i := range networks {
		w := &wants[i]
		on, intent := w.on, w.intent
		if w.refused != "" {
			on, intent = networkOnNode{phase: k4allv1alpha1.NetworkPhaseFailed, message: w.refused, reason: k4allv1alpha1.NetworkReasonUnplannable}, nil
		}
		if intent == nil {
			on, intent = r.keepPort(&networks[i], on, p, node.applied)
		}
		p.networks[w.network] = on
		if intent != nil {
			p.intent.Ports = append(p.intent.Ports, *intent)
		}
	}
}

// portWish is what a network wants on a node: intent, nil when it cannot have
// it or wants none.
type portWish struct {
	network string
	on      networkOnNode
	intent  *portIntent
	// applied is its interface there as nmstate last applied it, and kept
	// what stays of it when the network cannot have what it wants.
	applied, kept *portIntent
	// refused says why it cannot: another network has the address.
	refused string
}

// shareAddresses refuses the address of a network that another network has on
// the node. nmstate would fail on it after five tries, and not say why. The
// address stays where it is on the node: then the older network has it (wants
// is by age). An interface that stays because its network was refused holds its
// address too, so this goes on until nothing more is refused.
func shareAddresses(wants []portWish) {
	for again := true; again; {
		again = false
		holders := map[netip.Addr]string{}
		// take gives the address of port to the network, unless another has it.
		take := func(network string, port *portIntent) (holder string, address netip.Addr) {
			if port == nil {
				return "", netip.Addr{}
			}
			prefix, err := netip.ParsePrefix(port.Address)
			if err != nil {
				return "", netip.Addr{} // DHCP
			}
			if has := holders[prefix.Addr()]; has != "" {
				return has, prefix.Addr()
			}
			holders[prefix.Addr()] = network
			return "", netip.Addr{}
		}
		ask := func(w *portWish) {
			if holder, address := take(w.network, w.intent); holder != "" {
				w.refused, again = fmt.Sprintf("the network %s has the address %s on this node: give the node another one here", holder, address), true
			}
		}
		stays := func(w *portWish) bool { return w.applied != nil && w.intent.Address == w.applied.Address }
		for i := range wants {
			if w := &wants[i]; w.intent != nil && w.refused == "" && stays(w) {
				ask(w)
			}
		}
		for i := range wants {
			if w := &wants[i]; w.intent == nil || w.refused != "" {
				take(w.network, w.kept)
			}
		}
		for i := range wants {
			if w := &wants[i]; w.intent != nil && w.refused == "" && !stays(w) {
				ask(w)
			}
		}
	}
}

// nodeSelectorOf is the nodeSelector of a bridge or of a firewall rule,
// ready to match the nodes' labels: absent or empty, every node. Its error
// says why the selector is not valid.
func nodeSelectorOf(selector *metav1.LabelSelector) (labels.Selector, error) {
	if selector == nil {
		// LabelSelectorAsSelector takes nil for no node at all.
		return labels.Everything(), nil
	}
	parsed, err := metav1.LabelSelectorAsSelector(selector)
	if err != nil {
		return nil, fmt.Errorf("the nodeSelector is not valid: %w", err)
	}
	return parsed, nil
}

// nodeRender plans and renders one node.
type nodeRender struct {
	state *networkState
	made  map[string]bool
	// internals are the OVS internal interfaces the NNCP asked writes
	// (planNode.internals).
	internals []string
	// anchored are the bridges whose port of their own name nmstate has
	// applied with the node's NNCP (planNode.anchored).
	anchored []string
	// settled, appliedKnown and stillFound are planNode's.
	settled, appliedKnown, stillFound bool
	// portless: the plan has portless bridges (nodePlan.portless).
	portless bool
	// mayReturn is planNode's.
	mayReturn func(key string) bool
	// marked are those of made that only their marker on the node says are
	// k4all's (claimMarked).
	marked map[string]markOwner
	// taken are the NICs an older bridge has, by the bridge's name.
	taken map[string]string
	// mtu is the MTU of each bridge that sets one.
	mtu map[string]int32
	// sources: for each bridge that takes addresses over, the interface it
	// takes them from (the uplink, a NIC of the bond, or its own internal
	// interface when it has them already).
	sources map[string]string
	// given: for each bridge that goes and carries the node's addresses, the
	// uplink that gets them back.
	given map[string]string
	// applied, asked, written, uplinks, addressWait and vip are the node's
	// (planNode).
	applied     nodeIntent
	asked       nodeIntent
	written     nodeIntent
	uplinks     map[string][]string
	addressWait func(bridge string) string
	vip         *apiVIP
	// ownMTUs are the MTUs the NICs had before k4all changed them.
	ownMTUs nicMTUs
	// vipLater is nodePlan.vipLater.
	vipLater *vipMove
}

func failedBridge(format string, args ...interface{}) (bridgeOnNode, *bridgeIntent) {
	return bridgeOnNode{phase: k4allv1alpha1.NetworkPhaseFailed, message: fmt.Sprintf(format, args...),
		reason: k4allv1alpha1.NetworkReasonUnplannable}, nil
}

// nameTaken is a bridge, or its bond, whose name the node has already for
// an interface k4all did not make.
func nameTaken(format string, args ...interface{}) (bridgeOnNode, *bridgeIntent) {
	on, intent := failedBridge(format, args...)
	on.reason = k4allv1alpha1.NetworkReasonNameTaken
	return on, intent
}

// uplinkIface is the interface of the node named name that can be an
// uplink (an ethernet, bond or vlan interface); nil when it has none.
func (s *networkState) uplinkIface(name string) map[string]interface{} {
	for _, i := range s.named(name) {
		if slices.Contains(uplinkTypes, str(i, "type")) {
			return i
		}
	}
	return nil
}

// uplinkKind is the nmstate type of a NIC of the node: ethernet when the
// node does not report it.
func (s *networkState) uplinkKind(name string) string {
	if i := s.uplinkIface(name); i != nil {
		return str(i, "type")
	}
	return nmstateEthernet
}

// uplinkPorts are the ports of an OVS bridge that are no internal
// interfaces: its uplink.
func (s *networkState) uplinkPorts(br map[string]interface{}) []string {
	var out []string
	for _, port := range bridgePorts(br) {
		if s.uplinkIface(port) != nil {
			out = append(out, port)
		}
	}
	return out
}

// adoptedUplink are the NICs of the uplink of a bridge k4all did not make:
// uplinkPorts, and the NICs that Open vSwitch bonds there.
func (s *networkState) adoptedUplink(br map[string]interface{}) []string {
	return append(s.uplinkPorts(br), slices.DeleteFunc(ovsBondNICs(br), func(nic string) bool { return s.uplinkIface(nic) == nil })...)
}

// failedUplink is an uplink that cannot be: the bridge fails, saying why.
func failedUplink(format string, args ...interface{}) (bridgeOnNode, bool) {
	on, _ := failedBridge(format, args...)
	return on, false
}

// bridge plans a NetworkBridge on the node: what its status says there,
// and what goes into the NNCP (nil when nothing does).
func (r *nodeRender) bridge(b *k4allv1alpha1.NetworkBridge, node string) (bridgeOnNode, *bridgeIntent) {
	s := r.state
	existing := s.iface(b.Name, nmstateOVSBridge)
	if existing != nil && !r.made[ifaceKey(nmstateOVSBridge, b.Name)] {
		return r.adopt(b, existing), nil
	}
	asked := r.asked.bridge(b.Name)
	if named := s.present(b.Name); existing == nil && len(named) > 0 && (asked == nil || s.iface(b.Name, nmstateOVSInterface) == nil) {
		return nameTaken("the node has an interface named %s already (%s): give the bridge another name",
			b.Name, str(named[0], "type"))
	}
	intent := &bridgeIntent{Name: b.Name}
	if b.Spec.MTU != nil {
		intent.MTU = *b.Spec.MTU
	}
	var current []string
	if existing != nil {
		current = s.uplinkPorts(existing)
	}
	if len(current) == 0 && asked != nil && asked.Port != "" && s.iface(b.Name, nmstateOVSInterface) != nil {
		// Read in the middle of the apply that gives the bridge this uplink:
		// that nmstate does not list it yet is no change of it.
		current = []string{asked.Port}
	}
	if failed, ok := r.uplinkOf(b, uplinkOn(b, node), current, intent); !ok {
		return failed, nil
	}
	for _, nic := range append(intent.nics(), intent.Port) {
		if owner := r.taken[nic]; nic != "" && owner != "" && owner != b.Name {
			return failedBridge("%s is the uplink of the bridge %s already", nic, owner)
		}
	}
	source, failed, ok := r.addressSource(intent, existing != nil || asked != nil, current)
	if !ok {
		return failed, nil
	}
	if why := r.vipRefuses(intent, source, current); why != "" {
		on, _ := failedBridge("%s", why)
		on.reason = k4allv1alpha1.NetworkReasonVIPRefused
		return on, nil
	}
	written := r.written.bridge(b.Name)
	if source != "" && source != b.Name && r.addressWait != nil && (written == nil || !slices.Contains(written.nics(), source)) {
		if why := r.addressWait(b.Name); why != "" {
			r.vipLater = r.vipMoveLater(source, b.Name)
			return r.waitForAddresses(b.Name, intent.nics(), why)
		}
	}
	on := r.claim(intent, source)
	on.carries = on.carries || r.carriesInFlight(b.Name, asked)
	return on, intent
}

// carriesInFlight tells whether a bridge carries the node's addresses though
// the node's state shows them on neither the bridge nor its uplink: nmstate
// applies the NNCP that moves them (asked), and between the NIC and the
// bridge they may be on neither. That is so only of a bridge whose own
// internal interface that NNCP writes (internals): renderBridge writes it
// for a bridge that takes the node's addresses, and for no other. A bridge
// without them has an internal interface too, which nmstate adds to a bridge
// with no port and claimMarked then counts as k4all's: that one is in no
// NNCP, or in one that removes it, and the bridge never carries the
// addresses. Cilium's devices follow this (hooks.carryingBridges): a bridge
// named there for the time of its apply left them again afterwards.
func (r *nodeRender) carriesInFlight(bridge string, asked *bridgeIntent) bool {
	return asked != nil && slices.Contains(r.internals, bridge)
}

// ovsInternals are the OVS internal interfaces a desiredState writes with
// addressing: those it names, does not remove, and turns IPv4 or IPv6 on
// for. The own port of a bridge without the node's addresses is written
// with both off (renderBridge), and is none of them.
func ovsInternals(desiredState map[string]interface{}) []string {
	var out []string
	ifaces, _ := desiredState["interfaces"].([]interface{})
	for _, i := range ifaces {
		iface, _ := i.(map[string]interface{})
		if str(iface, "type") != nmstateOVSInterface || str(iface, "state") == nmstateAbsent {
			continue
		}
		for _, family := range []string{"ipv4", "ipv6"} {
			if on, _, _ := unstructured.NestedBool(iface, family, "enabled"); on {
				out = append(out, str(iface, "name"))
				break
			}
		}
	}
	return out
}

// unappliedMTU says what becomes of the MTU asked for a bridge that the node had
// before k4all managed it, "" when the bridge has that MTU: k4all gives it to the
// networks on the bridge that name none. tooBig: the uplink has less (has). Said and
// not corrected: an MTU that followed nmstate's report would have the node's NNCP
// written again for a report that leaves the uplink out for a moment, and
// without the uplink among the bridge's ports.
func (r *nodeRender) unappliedMTU(uplink []string, asked int32) (note string, has int32, tooBig bool) {
	if len(uplink) > 0 {
		has = r.overlayMTU(uplink)
	}
	switch {
	case has == asked:
		return "", has, false
	case has == 0:
		return fmt.Sprintf("spec.mtu %d is only for the networks on it that name none, not for the bridge", asked), has, false
	case has < asked:
		return fmt.Sprintf("spec.mtu %d is more than its uplink has (%d), and k4all does not change this uplink: the networks on the bridge "+
			"that name no MTU have %d, and what they send in larger packets than %d is lost. Set spec.mtu to %d", asked, has, asked, has, has), has, true
	}
	return fmt.Sprintf("spec.mtu %d is only for the networks on it that name none, not for the bridge: its uplink has the MTU %d", asked, has), has, false
}

// unknownUplinkNote is what a node says of a bridge whose uplink k4all does not
// know (unknownUplink).
const unknownUplinkNote = "k4all does not know the uplink of this bridge: none of its ports is an ethernet interface, a bond or a VLAN that is up. " +
	"So it writes nothing on the bridge, which could cut the node off, and no network gets or changes its interface on this node"

// adopt is a bridge the node had before k4all managed it: k4all leaves it
// as it is, its MTU too, and its NICs are its own.
func (r *nodeRender) adopt(b *k4allv1alpha1.NetworkBridge, existing map[string]interface{}) bridgeOnNode {
	name := b.Name
	on := bridgeOnNode{phase: k4allv1alpha1.NetworkPhaseAdopted, reason: k4allv1alpha1.NetworkReasonAdopted, uplink: r.state.adoptedUplink(existing),
		carries: addressed(r.state.iface(name, nmstateOVSInterface)),
		message: "the node had this OVS bridge before k4all managed it: k4all leaves it as it is, and networks can use it"}
	if r.unknownUplink(name) {
		on.warning = unknownUplinkNote
		on.message += ". " + on.warning
	} else if b.Spec.MTU != nil {
		if note, has, tooBig := r.unappliedMTU(on.uplink, *b.Spec.MTU); note != "" {
			on.message += ". " + note
			if tooBig {
				on.warning, on.uplinkMTU = note, has
			}
		}
	}
	for _, nic := range on.uplink {
		r.taken[nic] = name
	}
	return on
}

// uplinkOn is a bridge's uplink on a node: the node's own, or the bridge's.
func uplinkOn(b *k4allv1alpha1.NetworkBridge, node string) *k4allv1alpha1.BridgeUplink {
	uplink := b.Spec.Uplink
	for i := range b.Spec.Nodes {
		if b.Spec.Nodes[i].Name == node {
			uplink = &b.Spec.Nodes[i].Uplink
		}
	}
	return uplink
}

// uplinkOf resolves a bridge's uplink into intent; current is the uplink
// the bridge has (nil when it is not there yet). ok is false with why it
// cannot be.
func (r *nodeRender) uplinkOf(b *k4allv1alpha1.NetworkBridge, uplink *k4allv1alpha1.BridgeUplink, current []string,
	intent *bridgeIntent) (bridgeOnNode, bool) {
	s := r.state
	switch {
	case uplink == nil || (!uplink.DefaultRoute && len(uplink.Interfaces) == 0):
		// A bridge with no uplink.
	case uplink.DefaultRoute && len(current) > 0:
		return r.keptDefaultRoute(b.Name, current, intent)
	case uplink.DefaultRoute:
		name := s.defaultRouteInterface()
		if name == "" {
			return failedUplink("the node has no default route: name the uplink's interfaces instead")
		}
		if owner := r.taken[name]; owner != "" && owner != b.Name {
			return failedUplink("the default route goes through %s, which is the uplink of the bridge %s already", name, owner)
		}
		if _, why := s.uplink(name); why != "" {
			return failedUplink("the default route goes through %s, which %s: an uplink is an ethernet, bond or vlan "+
				"interface that is no port of another bridge", name, why)
		}
		intent.Port = name
	default:
		return r.namedUplink(b, uplink, current, intent)
	}
	return bridgeOnNode{}, true
}

// keptDefaultRoute is the uplink of a bridge that has one (current) and is
// to take the default route's. It keeps it only when the default route goes
// through the bridge already, or still through that uplink while nmstate
// has not reported the move (when nmstate reports no default route at all,
// the bridge carries the addresses and waits for its DHCP lease). Moving
// the uplink and the node's addresses at once is not planned.
func (r *nodeRender) keptDefaultRoute(name string, current []string, intent *bridgeIntent) (bridgeOnNode, bool) {
	s := r.state
	route := s.defaultRouteInterface()
	through := route == name || (route == "" && s.iface(name, nmstateOVSInterface) != nil)
	switch {
	case len(current) == 1 && r.made[ifaceKey(nmstateBond, current[0])]:
		return failedUplink("the bridge's uplink is the bond %s k4all made: name the bond's interfaces in "+
			"uplink.interfaces, or delete the bridge and make it again with uplink.defaultRoute", current[0])
	case len(current) != 1 || (!through && route != current[0]):
		return failedUplink("the bridge has an uplink already (%s), and the default route does not go through it: "+
			"delete the bridge and make it again with uplink.defaultRoute, or name its uplink's interfaces",
			strings.Join(current, ", "))
	}
	intent.Port = current[0]
	return bridgeOnNode{}, true
}

// addressSource is where a bridge takes the node's addresses from: its own
// internal interface when it has them (its uplink cannot change then), the
// one NIC of its uplink that has them, or nowhere (""). ok is false with
// why it cannot be.
func (r *nodeRender) addressSource(intent *bridgeIntent, exists bool, current []string) (string, bridgeOnNode, bool) {
	s := r.state
	if exists && addressed(s.iface(intent.Name, nmstateOVSInterface)) {
		if (len(current) != 0 || intent.Port != "") && (len(current) != 1 || current[0] != intent.Port) {
			failed, ok := failedUplink("the bridge carries the node's addresses, so its uplink (%s) cannot change: delete "+
				"the bridge, which gives the addresses back to the uplink, then make it again", strings.Join(current, ", "))
			return "", failed, ok
		}
		return intent.Name, bridgeOnNode{}, true
	}
	with := s.addressedNICs(intent.nics())
	switch len(with) {
	case 0:
		return "", bridgeOnNode{}, true
	case 1:
		return with[0], bridgeOnNode{}, true
	}
	failed, ok := failedUplink("%s have addresses: only one interface of a bond can carry the node's addresses",
		strings.Join(with, " and "))
	return "", failed, ok
}

// waitForAddresses is a bridge that is to take the node's addresses from a
// NIC, and waits (why) for the CNI to know it: its status says that it
// carries them already, so that Cilium names it among its devices, and its
// NICs are reserved. The node keeps what it has of the bridge meanwhile.
func (r *nodeRender) waitForAddresses(name string, nics []string, why string) (bridgeOnNode, *bridgeIntent) {
	on, intent := r.keep(name, bridgeOnNode{message: why}, r.applied)
	on.phase, on.message, on.carries = k4allv1alpha1.NetworkPhasePending, why, true
	on.reason = k4allv1alpha1.NetworkReasonWaitsForCilium
	if intent == nil {
		on.uplink = nics
	}
	for _, nic := range nics {
		if r.taken[nic] == "" {
			r.taken[nic] = name
		}
	}
	return on, intent
}

// nics are the NICs of a bridge's uplink: the bond's, or the one.
func (i *bridgeIntent) nics() []string {
	if len(i.Members) > 0 {
		return slices.Clone(i.Members)
	}
	if i.Port != "" {
		return []string{i.Port}
	}
	return nil
}

// addressedNICs are the NICs, of nics, that carry the node's addresses.
func (s *networkState) addressedNICs(nics []string) []string {
	var with []string
	for _, nic := range nics {
		if addressed(s.uplinkIface(nic)) {
			with = append(with, nic)
		}
	}
	return with
}

// claim gives a bridge that goes into the node's NNCP its uplink: no other
// bridge can take its NICs, and its internal interface gets the node's
// addresses from source ("" when it carries none).
func (r *nodeRender) claim(intent *bridgeIntent, source string) bridgeOnNode {
	on := bridgeOnNode{uplink: intent.nics()}
	if source != "" {
		on.carries = true
		if r.sources == nil {
			r.sources = map[string]string{}
		}
		r.sources[intent.Name] = source
	}
	for _, nic := range on.uplink {
		r.taken[nic] = intent.Name
	}
	if intent.Port != "" {
		r.taken[intent.Port] = intent.Name
	}
	if len(intent.Members) > 0 {
		on.bond = intent.Port
	}
	return on
}

// keep is a bridge whose plan failed on the node (failed says why). A spec
// the operator cannot plan changes nothing on a node: the bridge stays in
// the node's NNCP as nmstate last applied it there (applied), with its
// uplink and the node's addresses, and a bridge k4all did not make stays
// as it is, with the networks' interfaces on it. A node that never had the
// bridge gets nothing.
func (r *nodeRender) keep(name string, failed bridgeOnNode, applied nodeIntent) (bridgeOnNode, *bridgeIntent) {
	s := r.state
	existing := s.iface(name, nmstateOVSBridge)
	internal := s.iface(name, nmstateOVSInterface)
	note := failed.message + keepsSeparator + nodeKeepsNote
	if existing != nil && !r.made[ifaceKey(nmstateOVSBridge, name)] {
		// Only a nodeSelector that is not valid fails such a bridge.
		on := bridgeOnNode{phase: k4allv1alpha1.NetworkPhaseFailed, message: note, kept: true,
			reason: k4allv1alpha1.NetworkReasonKeepsCurrent, uplink: s.adoptedUplink(existing), carries: addressed(internal)}
		for _, nic := range on.uplink {
			r.taken[nic] = name
		}
		return on, nil
	}
	was := applied.bridge(name)
	if was == nil {
		if _, marked := r.marked[ifaceKey(nmstateOVSBridge, name)]; marked {
			// Its NNCP went with the Node: the bridge stays as it is
			// (releaseUnplanned).
			failed.message, failed.reason = note, k4allv1alpha1.NetworkReasonKeepsCurrent
		}
		return failed, nil
	}
	intent := *was
	intent.Members = slices.Clone(was.Members)
	// Where the node's addresses are, as the plan that made the bridge
	// said: on the bridge, or still on its uplink while nmstate has not
	// reported the move.
	source := ""
	with := s.addressedNICs(intent.nics())
	switch {
	case existing != nil && addressed(internal):
		source = name
	case len(with) == 1:
		source = with[0]
	}
	on := r.claim(&intent, source)
	on.phase, on.message, on.kept = k4allv1alpha1.NetworkPhaseFailed, note, true
	on.reason = k4allv1alpha1.NetworkReasonKeepsCurrent
	return on, &intent
}

// namedUplink resolves an uplink given by its interfaces into intent: the
// NIC, or the bond k4all makes of them; current is the uplink the bridge
// has. ok is false with why it cannot be.
func (r *nodeRender) namedUplink(b *k4allv1alpha1.NetworkBridge, uplink *k4allv1alpha1.BridgeUplink, current []string,
	intent *bridgeIntent) (bridgeOnNode, bool) {
	s := r.state
	fail := failedUplink
	bonded := len(uplink.Interfaces) > 1 || uplink.Bond != nil
	bond := ""
	if bonded {
		bond = shortInterfaceName("bond-" + b.Name)
		intent.BondMode = defaultBondMode
		if uplink.Bond != nil {
			if uplink.Bond.Name != "" {
				bond = uplink.Bond.Name
			}
			if uplink.Bond.Mode != "" {
				intent.BondMode = uplink.Bond.Mode
			}
		}
		if !r.made[ifaceKey(nmstateBond, bond)] {
			for _, i := range s.named(bond) {
				on, _ := nameTaken("the node has an interface named %s already (%s): give the bond another name (uplink.bond.name)",
					bond, str(i, "type"))
				return on, false
			}
		}
	}
	for _, name := range uplink.Interfaces {
		named, nic := s.named(name), s.uplinkIface(name)
		switch {
		case len(named) == 0, nic != nil && phantom(nic):
			return fail("the node has no interface named %s", name)
		case nic == nil:
			return fail("%s is of type %s: an uplink is an ethernet, bond or vlan interface", name, str(named[len(named)-1], "type"))
		case bonded && str(nic, "type") == nmstateBond:
			return fail("%s is a bond: a bond is made of NICs, name it alone to use it as the uplink", name)
		}
		// A NIC of the bridge itself is fine, wherever it is now: a port of
		// the bridge, or of the bond k4all made for it (its uplink now, or
		// the one that goes there).
		controller := s.controllerOf(name)
		mine := r.made[ifaceKey(nmstateOVSBridge, b.Name)] && (controller == b.Name ||
			((controller == bond || slices.Contains(current, controller)) && r.made[ifaceKey(nmstateBond, controller)]))
		if controller != "" && !mine {
			return fail("%s is a port of %s already", name, controller)
		}
	}
	if bonded {
		intent.Port, intent.Members = bond, slices.Clone(uplink.Interfaces)
	} else {
		intent.Port = uplink.Interfaces[0]
	}
	return bridgeOnNode{}, true
}

func waitsForBridgeMessage(bridge, why string) string {
	return fmt.Sprintf("waits for the bridge %s on this node: %s", bridge, why)
}

// network plans a ClusterNetwork on the node.
func (r *nodeRender) network(n *k4allv1alpha1.ClusterNetwork, check networkCheck, bridges map[string]bridgeOnNode,
	node string) (networkOnNode, *portIntent) {
	if check.err != "" {
		return networkOnNode{phase: k4allv1alpha1.NetworkPhaseFailed, message: check.err, reason: k4allv1alpha1.NetworkReasonUnplannable}, nil
	}
	bridge := bridges[n.Spec.Bridge]
	switch bridge.phase {
	case k4allv1alpha1.NetworkPhaseSkipped:
		return networkOnNode{phase: k4allv1alpha1.NetworkPhaseSkipped, reason: k4allv1alpha1.NetworkReasonOutsideSelector,
			message: fmt.Sprintf("the bridge %s is not on this node", n.Spec.Bridge)}, nil
	case k4allv1alpha1.NetworkPhaseFailed:
		// The bridge cannot be made there: the network waits for nothing
		// that is coming, and says the bridge's failure. Said as Pending
		// it would hold an upgrade for as long as the bridge fails.
		return networkOnNode{phase: k4allv1alpha1.NetworkPhaseFailed, reason: bridge.reason, byBridge: true,
			message: fmt.Sprintf("the bridge %s on this node: %s", n.Spec.Bridge, bridge.message)}, nil
	case k4allv1alpha1.NetworkPhasePending:
		return networkOnNode{phase: k4allv1alpha1.NetworkPhasePending, reason: k4allv1alpha1.NetworkReasonWaitsForBridge,
			message: waitsForBridgeMessage(n.Spec.Bridge, bridge.message)}, nil
	}
	access := n.Spec.NodeAccess
	if access == nil {
		return networkOnNode{}, nil
	}
	if why := check.nodes[node]; why != "" {
		return networkOnNode{phase: k4allv1alpha1.NetworkPhaseFailed, message: why, reason: k4allv1alpha1.NetworkReasonUnplannable}, nil
	}
	intent := &portIntent{Name: networkInterfaceName(n.Name), Bridge: n.Spec.Bridge,
		Adopted: bridge.phase == k4allv1alpha1.NetworkPhaseAdopted}
	if n.Spec.VLAN != nil {
		intent.VLAN = *n.Spec.VLAN
	}
	switch {
	case n.Spec.MTU != nil:
		intent.MTU = *n.Spec.MTU
	default:
		intent.MTU = r.mtu[n.Spec.Bridge]
	}
	if access.Mode == k4allv1alpha1.NetworkNodeAccessDHCP {
		intent.DHCP = true
	} else {
		for _, a := range access.Addresses {
			if a.Node == node {
				intent.Address = a.Address
			}
		}
		if intent.Address == "" {
			return networkOnNode{phase: k4allv1alpha1.NetworkPhaseSkipped, reason: k4allv1alpha1.NetworkReasonNoAddress,
				message: "no address for this node in nodeAccess.addresses: it has no interface on the network"}, nil
		}
	}
	if !r.made[ifaceKey(nmstateOVSInterface, intent.Name)] {
		for _, i := range r.state.present(intent.Name) {
			return networkOnNode{phase: k4allv1alpha1.NetworkPhaseFailed, reason: k4allv1alpha1.NetworkReasonNameTaken,
				message: fmt.Sprintf("the node has an interface named %s already (%s): rename the network",
					intent.Name, str(i, "type"))}, nil
		}
	}
	if was := r.applied.port(intent.Name); r.unknownUplink(intent.Bridge) && (was == nil || *was != *intent) {
		return networkOnNode{phase: k4allv1alpha1.NetworkPhaseFailed, reason: k4allv1alpha1.NetworkReasonUnplannable,
			message: fmt.Sprintf("the bridge %s on this node: %s", intent.Bridge, unknownUplinkNote)}, nil
	}
	return networkOnNode{port: true}, intent
}

// keepPort is a network whose plan failed on the node, or waits for its
// bridge whose plan failed there: the node keeps the network's interface
// as nmstate last applied it (applied), as long as its bridge stays on the
// node. A network deleted, or valid and without an interface on the node
// (outside its bridge's nodeSelector, no address there), is not kept.
func (r *nodeRender) keepPort(n *k4allv1alpha1.ClusterNetwork, on networkOnNode, p *nodePlan,
	applied nodeIntent) (networkOnNode, *portIntent) {
	bridge := p.bridges[n.Spec.Bridge]
	failed := on.phase == k4allv1alpha1.NetworkPhaseFailed && !on.byBridge
	if !failed && ((on.phase != k4allv1alpha1.NetworkPhasePending && !on.byBridge) ||
		(bridge.phase != k4allv1alpha1.NetworkPhaseFailed && !bridge.kept)) {
		return on, nil
	}
	was := applied.port(networkInterfaceName(n.Name))
	ours := p.intent.bridge(n.Spec.Bridge) != nil
	adopted := bridge.phase == k4allv1alpha1.NetworkPhaseAdopted || (bridge.kept && !ours)
	if was == nil || was.Bridge != n.Spec.Bridge || (!ours && !adopted) {
		return on, nil
	}
	port := *was
	port.Adopted = adopted
	on.port, on.kept = true, true
	if failed {
		// Waiting for its bridge, or failed with it, the message says the
		// bridge's note.
		on.message += keepsSeparator + nodeKeepsNote
		on.reason = k4allv1alpha1.NetworkReasonKeepsCurrent
	}
	return on, &port
}

// ipOff is an nmstate ip section that is disabled.
func ipOff() map[string]interface{} { return map[string]interface{}{"enabled": false} }

// nmstateDoc is a desiredState as render writes it, and the interfaces it
// wants (by ifaceKey).
type nmstateDoc struct {
	ifaces, routes []interface{}
	dns            map[string]interface{}
	wanted         map[string]bool
	// held are the ports of the bridges that only get a port of their own
	// name, written as the node has them (nodePlan.held).
	held map[string]string
}

// has tells whether the desiredState names a NIC, or a bond, already.
func (d *nmstateDoc) has(name string) bool {
	return slices.ContainsFunc(d.ifaces, func(i interface{}) bool {
		iface, _ := i.(map[string]interface{})
		return str(iface, "name") == name && slices.Contains(uplinkTypes, str(iface, "type"))
	})
}

// withMTU sets an interface's MTU, when there is one.
func withMTU(i map[string]interface{}, mtu int32) map[string]interface{} {
	if mtu > 0 {
		i["mtu"] = int64(mtu)
	}
	return i
}

// portEntries are the networks' ports of a bridge, as its port list.
func portEntries(ports []portIntent) []interface{} {
	out := make([]interface{}, 0, len(ports))
	for _, port := range ports {
		entry := map[string]interface{}{"name": port.Name}
		if port.VLAN > 0 {
			entry["vlan"] = map[string]interface{}{"mode": "access", "tag": int64(port.VLAN)}
		}
		out = append(out, entry)
	}
	return out
}

// render writes the plan's desiredState, what it removes and what the NNCP
// remembers, from the intent and the node's state.
func (r *nodeRender) render(p *nodePlan) {
	doc := &nmstateDoc{wanted: map[string]bool{}, held: map[string]string{}}
	ports := map[string][]portIntent{}
	for _, port := range p.intent.Ports {
		ports[port.Bridge] = append(ports[port.Bridge], port)
	}
	// The bridges that only get a port of their own name come first: a
	// port they keep is written nowhere else meanwhile.
	for _, b := range p.intent.Bridges {
		if r.anchoring(b) {
			p.anchoring = append(p.anchoring, b.Name)
			r.renderAnchoring(doc, b)
		}
	}
	free := func(list []portIntent) []portIntent {
		return slices.DeleteFunc(slices.Clone(list), func(port portIntent) bool {
			return doc.held[ifaceKey(nmstateOVSInterface, port.Name)] != ""
		})
	}
	for _, b := range p.intent.Bridges {
		if !slices.Contains(p.anchoring, b.Name) {
			r.renderBridge(doc, b, free(ports[b.Name]), p.mtus[b.Name])
		}
	}
	// A bridge k4all did not make gets the networks' ports next to the
	// ports it has: nmstate takes a bridge's port list whole.
	for _, bridge := range sortedKeys(ports) {
		if ports[bridge][0].Adopted && !r.unknownUplink(bridge) {
			r.renderAdopted(doc, bridge, free(ports[bridge]))
		}
	}
	for _, port := range free(p.intent.Ports) {
		switch {
		case slices.Contains(p.anchoring, port.Bridge):
		case port.Adopted && r.unknownUplink(port.Bridge):
			doc.wanted[ifaceKey(nmstateOVSInterface, port.Name)], p.untouched = true, true
		default:
			renderPort(doc, port, r.portMTU(p, port))
		}
	}
	p.made, p.removing = r.renderRemovals(doc, p)
	p.held = doc.held
	r.freeNICs(doc, p)
	if len(doc.ifaces) == 0 {
		return
	}
	p.desired = map[string]interface{}{"interfaces": doc.ifaces}
	if len(doc.routes) > 0 {
		p.desired["routes"] = map[string]interface{}{"config": doc.routes}
	}
	if doc.dns != nil {
		p.desired["dns-resolver"] = map[string]interface{}{"config": doc.dns}
	}
}

// renderBridge writes a bridge k4all makes: its uplink (a NIC, or a bond
// and its NICs), its internal interface when it carries the node's
// addresses, and its networks' ports. mtus are the MTUs its NICs had, when it
// changes them.
func (r *nodeRender) renderBridge(doc *nmstateDoc, b bridgeIntent, ports []portIntent, mtus map[string]int32) {
	s := r.state
	doc.wanted[ifaceKey(nmstateOVSBridge, b.Name)] = true
	var brPorts []interface{}
	bond := ""
	if b.Port != "" {
		brPorts = append(brPorts, map[string]interface{}{"name": b.Port})
	}
	switch {
	case len(b.Members) > 0:
		doc.wanted[ifaceKey(nmstateBond, b.Port)], bond = true, b.Port
		members := make([]interface{}, 0, len(b.Members))
		for _, m := range b.Members {
			members = append(members, m)
			doc.ifaces = append(doc.ifaces, withMTU(map[string]interface{}{
				"name": m, "type": s.uplinkKind(m), "state": nmstateUp, "ipv4": ipOff(), "ipv6": ipOff()}, r.uplinkMTU(&b, m)))
		}
		doc.ifaces = append(doc.ifaces, withMTU(map[string]interface{}{
			"name": b.Port, "type": nmstateBond, "state": nmstateUp, "ipv4": ipOff(), "ipv6": ipOff(),
			"link-aggregation": map[string]interface{}{
				"mode": b.BondMode,
				// Without link monitoring a bond never leaves a dead NIC.
				"options": map[string]interface{}{"miimon": int64(100)},
				"port":    members,
			}}, r.bridgeMTU(&b)))
	case b.Port != "":
		doc.ifaces = append(doc.ifaces, withMTU(map[string]interface{}{
			"name": b.Port, "type": s.uplinkKind(b.Port), "state": nmstateUp, "ipv4": ipOff(), "ipv6": ipOff()}, r.uplinkMTU(&b, b.Port)))
	}
	if source := r.sources[b.Name]; source != "" {
		// The bridge's own internal interface has the node's addresses.
		doc.wanted[ifaceKey(nmstateOVSInterface, b.Name)] = true
		brPorts = append(brPorts, map[string]interface{}{"name": b.Name})
		doc.ifaces = append(doc.ifaces, withMTU(r.internalWithAddresses(doc, b.Name, source), r.bridgeMTU(&b)))
	} else if own := r.hasOwnPort(b.Name); own || (b.Port == "" && !r.onAnotherBridge(b.Name)) {
		// A bridge without an uplink has a port of its own name, without
		// addresses: it is the port of NetworkManager's that holds the
		// bridge when the networks' ports change or go (without it
		// NetworkManager drops the bridge, with the ports pods have on it).
		// nmstate gives that port by itself to a bridge that is made with
		// no port at all, but an NNCP that does not name it takes it away
		// with the first port it adds: so the bridge is made with it,
		// named, from its first NNCP. A bridge with an uplink that has such
		// a port keeps it. The interface is written only when the node does
		// not report it, so that nothing of a port that is there changes
		// (carriesInFlight). A bridge the node has, and whose own port
		// nmstate has not applied, is not written here (anchoring).
		doc.wanted[ifaceKey(nmstateOVSInterface, b.Name)] = true
		brPorts = append(brPorts, map[string]interface{}{"name": b.Name})
		if !own {
			doc.ifaces = append(doc.ifaces, ownPortEntry(b.Name))
		}
	}
	brPorts = append(brPorts, portEntries(ports)...)
	doc.ifaces = append(doc.ifaces, map[string]interface{}{
		"name": b.Name, "type": nmstateOVSBridge, "state": nmstateUp, "ovs-db": bridgeMarker(s.iface(b.Name, nmstateOVSBridge), bond, mtus),
		"bridge": map[string]interface{}{
			"options": map[string]interface{}{"stp": false},
			"port":    brPorts,
		},
	})
}

// internalWithAddresses is the internal interface of a bridge that carries
// the node's addresses, from source: itself, when it has them already, or
// the NIC it takes them from, with the routes and the DNS.
func (r *nodeRender) internalWithAddresses(doc *nmstateDoc, name, source string) map[string]interface{} {
	s := r.state
	internal := map[string]interface{}{"name": name, "type": nmstateOVSInterface, "state": nmstateUp, "ovs-db": ovsMarker(ovsMadeBridge)}
	if source == name {
		// It has them already: they stay, with its MAC (a DHCP lease follows
		// the MAC).
		from := s.iface(name, nmstateOVSInterface)
		internal["ipv4"], internal["ipv6"] = ipConfig(from, "ipv4"), ipConfig(from, "ipv6")
		if mac := str(from, "mac-address"); mac != "" {
			internal["mac-address"] = mac
		}
		return internal
	}
	from := s.uplinkIface(source)
	internal["ipv4"], internal["ipv6"] = ipConfig(from, "ipv4"), ipConfig(from, "ipv6")
	internal["copy-mac-from"] = source
	doc.routes = append(doc.routes, s.movedRoutes(source, name)...)
	doc.dns = s.dnsConfig()
	return internal
}

// renderAdopted writes the port list of a bridge k4all did not make: the
// ports it has that nmstate manages, and the networks' ports.
func (r *nodeRender) renderAdopted(doc *nmstateDoc, bridge string, ports []portIntent) {
	s := r.state
	mine := map[string]bool{}
	for _, port := range ports {
		mine[port.Name] = true
	}
	var brPorts []interface{}
	for _, existing := range adoptedPorts(s, s.iface(bridge, nmstateOVSBridge)) {
		if !mine[str(existing, "name")] && !r.made[ifaceKey(nmstateOVSInterface, str(existing, "name"))] {
			brPorts = append(brPorts, existing)
		}
	}
	brPorts = append(brPorts, portEntries(ports)...)
	doc.ifaces = append(doc.ifaces, map[string]interface{}{
		"name": bridge, "type": nmstateOVSBridge, "state": nmstateUp,
		"bridge": map[string]interface{}{"port": brPorts},
	})
}

// renderPort writes a network's interface on the node, with mtu.
func renderPort(doc *nmstateDoc, port portIntent, mtu int32) {
	doc.wanted[ifaceKey(nmstateOVSInterface, port.Name)] = true
	entry := map[string]interface{}{"name": port.Name, "type": nmstateOVSInterface, "state": nmstateUp, "ovs-db": ovsMarker(ovsMadeNetwork)}
	v4, v6 := ipOff(), ipOff()
	switch {
	case port.DHCP:
		// A network gives the node an address, never its default route or
		// its DNS: those stay the management interface's.
		v4 = map[string]interface{}{"enabled": true, "dhcp": true,
			"auto-dns": false, "auto-gateway": false, "auto-routes": false}
	default:
		if prefix, err := netip.ParsePrefix(port.Address); err == nil {
			static := map[string]interface{}{"enabled": true, "dhcp": false, "address": []interface{}{
				map[string]interface{}{"ip": prefix.Addr().String(), "prefix-length": int64(prefix.Bits())}}}
			if prefix.Addr().Is4() {
				v4 = static
			} else {
				static["autoconf"] = false
				v6 = static
			}
		}
	}
	entry["ipv4"], entry["ipv6"] = v4, v6
	doc.ifaces = append(doc.ifaces, withMTU(entry, mtu))
}

// ownPortEntry is the port of its own name of a bridge that does not carry
// the node's addresses.
func ownPortEntry(bridge string) map[string]interface{} {
	return map[string]interface{}{"name": bridge, "type": nmstateOVSInterface, "state": nmstateUp, "ipv4": ipOff(), "ipv6": ipOff()}
}

// anchoring tells whether a bridge only gets a port of its own name with this
// NNCP: it has no uplink in its spec, the node has it, and nmstate has not
// applied an NNCP that names its own port, or the node does not report that
// port. The port of NetworkManager's that holds such a bridge may be a
// network's node port, or the uplink it had: whatever makes NetworkManager
// take that port down and up, or away, drops the bridge with the ports pods
// have on it (a lab saw it for a removal and for an MTU). So the bridge
// first gets its own port and nothing else, and its change follows with the
// next NNCP, once nmstate applied this one and the node reports the port.
// The node's report alone is not enough: nmstate writes it on its own
// clock, also from the middle of an apply that it then rolls back.
func (r *nodeRender) anchoring(b bridgeIntent) bool {
	if b.Port != "" || r.sources[b.Name] != "" || r.onAnotherBridge(b.Name) || r.state.iface(b.Name, nmstateOVSBridge) == nil {
		return false
	}
	return !r.hasOwnPort(b.Name) || !slices.Contains(r.anchored, b.Name)
}

// renderAnchoring writes a bridge that only gets a port of its own name
// (anchoring): that port, and the ports the node's bridge has that are
// NetworkManager's (its uplink, the interfaces k4all made, and any other
// internal port the node reports as an interface: one k4all no longer
// remembers, or an admin's), as the node reports them. No interface of
// theirs is written, none is added and none goes. A pod's port is no
// interface of NetworkManager's, and is left out of the list as always.
//
// A report that lists the bridge with no port says nothing of its ports: a
// node was seen to report the bridge with no "bridge" section at all from
// inside a failing apply, while the bridge had its ports before and after.
// A section with no list, a null one or an empty one is read the same:
// NetworkManager removes a bridge with its last port, so no bridge rests
// with none, and nmstate puts the list together from several reads of Open
// vSwitch's database. The ports are then those the bridge had with the last
// NNCP nmstate applied (lastPorts).
func (r *nodeRender) renderAnchoring(doc *nmstateDoc, b bridgeIntent) {
	s := r.state
	existing := s.iface(b.Name, nmstateOVSBridge)
	doc.wanted[ifaceKey(nmstateOVSBridge, b.Name)], doc.wanted[ifaceKey(nmstateOVSInterface, b.Name)] = true, true
	brPorts := []interface{}{map[string]interface{}{"name": b.Name}}
	if !r.hasOwnPort(b.Name) {
		doc.ifaces = append(doc.ifaces, ownPortEntry(b.Name))
	}
	list, _, _ := unstructured.NestedSlice(existing, "bridge", "port")
	for _, entry := range list {
		port, _ := entry.(map[string]interface{})
		name := str(port, "name")
		key := ifaceKey(nmstateOVSInterface, name)
		if uplink := s.uplinkIface(name); uplink != nil {
			key = ifaceKey(str(uplink, "type"), name)
		} else if name == "" || name == b.Name || (!r.made[key] && s.iface(name, nmstateOVSInterface) == nil) {
			// The bridge's own port, or a port that is not
			// NetworkManager's: a pod's. (This leans on nmstate's handler
			// not reporting the pods' veth ends as interfaces, as k4all
			// sets it up: one that it did report as an ovs-interface, or
			// as an ethernet, a bond or a vlan, would be named here.)
			continue
		}
		kept := map[string]interface{}{"name": name}
		if vlan, ok := port["vlan"]; ok {
			kept["vlan"] = vlan
		}
		brPorts = append(brPorts, kept)
		if r.made[key] {
			doc.wanted[key] = true
		}
		doc.held[key] = b.Name
	}
	marker := keptMarker(existing)
	if len(list) == 0 {
		ports, bond := r.lastPorts(doc, b.Name)
		brPorts = append(brPorts, ports...)
		if existing["ovs-db"] == nil {
			// The node reports nothing of the bridge's marker either (its
			// entry was seen with no ovs-db section when it had no bridge
			// section): what the marker says of the bond and of the NICs'
			// MTUs is written as k4all recorded it.
			marker = bridgeMarker(nil, bond, r.ownMTUs[b.Name])
		}
	}
	doc.ifaces = append(doc.ifaces, map[string]interface{}{
		"name": b.Name, "type": nmstateOVSBridge, "state": nmstateUp, "ovs-db": marker,
		"bridge": map[string]interface{}{
			"options": map[string]interface{}{"stp": false},
			"port":    brPorts,
		},
	})
}

// lastPorts are the ports of NetworkManager's a bridge had with the last
// NNCP that nmstate applied whole for the node (nodeNNCP.applied, which the
// NNCP carries in an annotation): its uplink and the networks' interfaces,
// as that NNCP wrote them in the bridge's list. The uplink only while the
// node's report still lets it be this bridge's (stillOf): the node reports
// a NIC also when it reports no port of the bridge.
//
// They stand for the ports of a bridge the node reports with none, in the
// NNCP that only gives it a port of its own name: they are named, with no
// interface of theirs written, held on that bridge, and counted as k4all's,
// so that the NNCP that follows takes away what the plan no longer wants.
// Where the node has such a port nothing of it changes. Where it has not,
// nmstate makes it for that one NNCP (it creates a port that an Open
// vSwitch bridge's list names and that it does not know as an internal
// interface), and with no entry of ours it gets no address. None when
// nothing was applied: the NNCP is new, or nmstate never said Available for
// it. bond is the uplink that is kept when it is a bond k4all made.
func (r *nodeRender) lastPorts(doc *nmstateDoc, bridge string) (out []interface{}, bond string) {
	if was := r.applied.bridge(bridge); was != nil && was.Port != "" && r.stillOf(bridge, was.Port) {
		key := ifaceKey(nmstateBond, was.Port)
		if !r.made[key] {
			key = ifaceKey(r.state.uplinkKind(was.Port), was.Port)
		}
		out = append(out, map[string]interface{}{"name": was.Port})
		if r.made[key] {
			// A bond k4all made: no other uplink is in made.
			doc.wanted[key], bond = true, was.Port
		}
		doc.held[key] = bridge
	}
	for _, port := range r.applied.Ports {
		if port.Bridge != bridge {
			continue
		}
		key := ifaceKey(nmstateOVSInterface, port.Name)
		out = append(out, portEntries([]portIntent{port})...)
		doc.wanted[key] = true
		doc.held[key] = bridge
	}
	return out, bond
}

// stillOf tells whether, by the node's report, an uplink that nmstate
// applied on a bridge can be named as that bridge's port: the node reports
// it, as a port of that bridge or of nothing, and with no address. One with
// an address, or in a bond or on another bridge, left the bridge by another
// hand, and naming it would take it from that use; one the node does not
// report nmstate would make, as an internal port of that name.
func (r *nodeRender) stillOf(bridge, uplink string) bool {
	iface := r.state.uplinkIface(uplink)
	if iface == nil || addressed(iface) {
		return false
	}
	of := r.state.controllerOf(uplink)
	return of == "" || of == bridge
}

// onAnotherBridge tells whether the node has an interface of the bridge's
// name that is a port of something else: it is not this bridge's to take.
// An interface of that name that is a port of nothing is the bridge's own:
// a report from the moment nmstate makes a bridge may have the interface
// before the bridge's list names it.
func (r *nodeRender) onAnotherBridge(bridge string) bool {
	of := r.state.controllerOf(bridge)
	return of != "" && of != bridge
}

// hasOwnPort tells whether the node's bridge has a port of its own name,
// which is an internal interface: nmstate gives one to a bridge that is made
// with no port, and it is then the port that holds the bridge. An NNCP that left it out of the port list, or removed it (k4all
// before v0.8.0 wrote "absent" for it at the first later change of the
// node), made nmstate delete it: the bridge went with its last port and was
// made again, without the ports that pods had on it.
func (r *nodeRender) hasOwnPort(bridge string) bool {
	return slices.Contains(bridgePorts(r.state.iface(bridge, nmstateOVSBridge)), bridge)
}

// renderRemovals writes the removal of what k4all made earlier and no
// longer wants, when the node still has it, and returns what the NNCP
// remembers k4all made (made) and the keys of what goes (removing). A
// leftover is not of the node any more (gone). What the report does not list
// is gone too, unless nmstate may give it back (nodePlan.unsure).
func (r *nodeRender) renderRemovals(doc *nmstateDoc, p *nodePlan) (made, removing []string) {
	s := r.state
	kept := r.giveBack(doc, p)
	ours := map[string]bool{}
	for key := range doc.wanted {
		ours[key] = true
	}
	for _, key := range sortedKeys(r.made) {
		kind, name := splitIfaceKey(key)
		if doc.wanted[key] {
			continue
		}
		iface := s.iface(name, kind)
		if iface == nil && r.mayReturn != nil && r.mayReturn(key) {
			ours[key] = true
			p.unsure = append(p.unsure, key)
		}
		if iface == nil || r.gone(iface) {
			continue
		}
		if kept[key] {
			// A stuck bridge is still k4all's; a given-back uplink is the
			// node's own again.
			if kind == nmstateOVSBridge || (kind == nmstateOVSInterface && kept[ifaceKey(nmstateOVSBridge, name)]) {
				ours[key] = true
			}
			continue
		}
		ours[key] = true
		removing = append(removing, key)
		if r.stillFound && kind == nmstateOVSInterface && r.goesWithItsBridge(doc, name) {
			continue
		}
		doc.ifaces = append(doc.ifaces, map[string]interface{}{"name": name, "type": kind, "state": nmstateAbsent})
	}
	return sortedKeys(ours), removing
}

// gone tells whether an interface that the node reports is a leftover, and not
// one that nmstate is about to give back: the report is from after the last
// apply, or no apply that went well had the interface.
func (r *nodeRender) gone(iface map[string]interface{}) bool {
	name := str(iface, "name")
	return r.state.leftover(iface) && (r.settled || (r.appliedKnown && r.applied.port(name) == nil && r.applied.bridge(name) == nil))
}

// goesWithItsBridge tells whether an internal interface goes with what the
// desiredState says of its bridge, and is not to be written absent: with the
// port list, which does not name it, or with the bridge. nmstate removes an
// internal interface that no bridge names any more, and its profile, and does
// not look for it afterwards.
//
// This is the second way to remove one, after nmstate failed the first
// (planNode.stillFound): the device that NetworkManager keeps of a network
// whose first apply failed (networkState.leftover) stays the same one when a
// later apply goes well, and it is still there when the interface has gone
// (k4all-operator#215).
func (r *nodeRender) goesWithItsBridge(doc *nmstateDoc, name string) bool {
	bridge := r.state.listedBy(name)
	if bridge == "" {
		return false
	}
	for _, i := range doc.ifaces {
		if iface, _ := i.(map[string]interface{}); str(iface, "type") == nmstateOVSBridge && str(iface, "name") == bridge {
			return bridge != name || str(iface, "state") == nmstateAbsent
		}
	}
	return bridge != name && r.leavesAdopted(doc, bridge)
}

// leavesAdopted writes the port list of a bridge k4all did not make without
// the networks' ports, when the last of them goes. False when the bridge is
// k4all's, or when a port of it that is not a network's is not up: the list
// has only the ports that are (adoptedPorts), and one that is away for a
// moment is the node's own. False too when the list would have no NIC and no
// bond: the report may be without one that the bridge has, and an empty list
// asks nmstate for nothing.
func (r *nodeRender) leavesAdopted(doc *nmstateDoc, bridge string) bool {
	if r.made[ifaceKey(nmstateOVSBridge, bridge)] {
		return false
	}
	br := r.state.iface(bridge, nmstateOVSBridge)
	if !r.state.listsUplink(br) {
		return false
	}
	for _, port := range bridgePorts(br) {
		for _, i := range r.state.named(port) {
			kind := str(i, "type")
			if (kind == nmstateOVSInterface || slices.Contains(uplinkTypes, kind)) && str(i, "state") != nmstateUp &&
				!r.made[ifaceKey(kind, port)] {
				return false
			}
		}
	}
	r.renderAdopted(doc, bridge, nil)
	return true
}

// onlyStuck tells whether the plan has nothing to write, and what should go
// stays on the node.
func (p *nodePlan) onlyStuck() bool {
	return p.desired == nil && len(p.unsure) == 0 && len(p.stuck) > 0
}

// giveBack writes, for each bridge k4all made that goes and carries the
// node's addresses, the addresses given back to its uplink, which then
// stays (even a bond k4all made). A bridge with nowhere to give them back
// to stays (p.stuck). It returns what stays of what k4all made.
func (r *nodeRender) giveBack(doc *nmstateDoc, p *nodePlan) map[string]bool {
	s := r.state
	kept := map[string]bool{}
	for _, key := range sortedKeys(r.made) {
		kind, name := splitIfaceKey(key)
		if doc.wanted[key] || kind != nmstateOVSBridge || s.iface(name, kind) == nil {
			continue
		}
		internal := s.iface(name, nmstateOVSInterface)
		if !addressed(internal) {
			continue
		}
		uplinks := s.uplinkPorts(s.iface(name, kind))
		if len(uplinks) != 1 && len(addresses(internal)) == 0 {
			// DHCP that gave no address, as on a bridge whose NIC has no link:
			// after a reboot the report does not list the NIC. There is nothing
			// to give back, and it goes.
			continue
		}
		if len(uplinks) != 1 {
			// Nowhere to give the addresses back to: the bridge stays.
			kept[key], kept[ifaceKey(nmstateOVSInterface, name)] = true, true
			p.stuck = append(p.stuck, name)
			continue
		}
		uplink := uplinks[0]
		if i := s.uplinkIface(uplink); i != nil {
			kept[ifaceKey(str(i, "type"), uplink)] = true
			if r.given == nil {
				r.given = map[string]string{}
			}
			r.given[name] = uplink
			mtu := r.ownMTU(uplink)
			if r.made[ifaceKey(nmstateBond, uplink)] && r.dropsMTU(name) {
				mtu = r.overlayMTU(ifacePorts(i))
			}
			doc.ifaces = append(doc.ifaces, withMTU(map[string]interface{}{
				"name": uplink, "type": str(i, "type"), "state": nmstateUp,
				"ipv4": ipConfig(internal, "ipv4"), "ipv6": ipConfig(internal, "ipv6"),
			}, mtu))
		}
		doc.routes = append(doc.routes, s.movedRoutes(name, uplink)...)
		doc.dns = s.dnsConfig()
	}
	return kept
}

// adoptedPorts are the ports of a bridge k4all did not make, as its port
// list in a desiredState: those nmstate manages (a NIC, a bond, an internal
// interface), with their VLAN. What a CNI plugs into the bridge (the veth
// of a pod, the tap of a VM) is not NetworkManager's, and nmstate leaves it.
// A bond that Open vSwitch makes is a port with its NICs in it, and no
// interface of its own: it stays whole, as the node reports it.
func adoptedPorts(s *networkState, br map[string]interface{}) []map[string]interface{} {
	list, _, _ := unstructured.NestedSlice(br, "bridge", "port")
	var out []map[string]interface{}
	for _, p := range list {
		port, _ := p.(map[string]interface{})
		managed := isOVSBond(port)
		for _, i := range s.named(str(port, "name")) {
			kind := str(i, "type")
			if (kind == nmstateOVSInterface || slices.Contains(uplinkTypes, kind)) && str(i, "state") == nmstateUp {
				managed = true
			}
		}
		if managed {
			out = append(out, port)
		}
	}
	return out
}

// listsUplink tells whether the port list that k4all writes for a bridge it did
// not make (adoptedPorts) has a NIC or a bond.
func (s *networkState) listsUplink(br map[string]interface{}) bool {
	return slices.ContainsFunc(adoptedPorts(s, br), func(port map[string]interface{}) bool {
		return isOVSBond(port) || s.uplinkIface(str(port, "name")) != nil
	})
}

// isOVSBond tells whether a port of an OVS bridge is a bond that Open vSwitch
// makes of NICs.
func isOVSBond(port map[string]interface{}) bool { return port["link-aggregation"] != nil }

// ovsBonds are those bonds of an OVS bridge, as its port list has them.
func ovsBonds(br map[string]interface{}) []map[string]interface{} {
	list, _, _ := unstructured.NestedSlice(br, "bridge", "port")
	var out []map[string]interface{}
	for _, p := range list {
		if port, _ := p.(map[string]interface{}); isOVSBond(port) {
			out = append(out, port)
		}
	}
	return out
}

// ovsBondNICs are the NICs in those bonds.
func ovsBondNICs(br map[string]interface{}) []string {
	var out []string
	for _, bond := range ovsBonds(br) {
		nics, _, _ := unstructured.NestedSlice(bond, "link-aggregation", "port")
		for _, n := range nics {
			if nic, _ := n.(map[string]interface{}); str(nic, "name") != "" {
				out = append(out, str(nic, "name"))
			}
		}
	}
	return out
}

// hasBridge tells whether the intent has a bridge exactly as b.
func (i nodeIntent) hasBridge(b bridgeIntent) bool {
	for _, mine := range i.Bridges {
		if mine.Name == b.Name {
			return mine.Port == b.Port && mine.BondMode == b.BondMode && mine.MTU == b.MTU && slices.Equal(mine.Members, b.Members)
		}
	}
	return false
}

// hasAll tells whether the intent has every bridge and every network
// interface of other exactly as other has it; it may have more.
func (i nodeIntent) hasAll(other nodeIntent) bool {
	for _, b := range other.Bridges {
		if !i.hasBridge(b) {
			return false
		}
	}
	for _, port := range other.Ports {
		if !i.hasPort(port) {
			return false
		}
	}
	return true
}

// hasPort tells whether the intent has a network's interface exactly as
// port.
func (i nodeIntent) hasPort(port portIntent) bool {
	return slices.Contains(i.Ports, port)
}

// bridge is the intent's bridge of that name; nil when it has none.
func (i nodeIntent) bridge(name string) *bridgeIntent {
	for n := range i.Bridges {
		if i.Bridges[n].Name == name {
			return &i.Bridges[n]
		}
	}
	return nil
}

// port is the intent's network interface of that name; nil when it has
// none.
func (i nodeIntent) port(name string) *portIntent {
	for n := range i.Ports {
		if i.Ports[n].Name == name {
			return &i.Ports[n]
		}
	}
	return nil
}

// names tells whether the intent has an interface called name: a bridge, its
// bond, or a network's port.
func (i nodeIntent) names(name string) bool {
	return i.port(name) != nil || slices.ContainsFunc(i.Bridges, func(b bridgeIntent) bool { return b.Name == name || b.Port == name })
}

// networkCheck is what is wrong with a ClusterNetwork: err for all of it,
// nodes for the address of one node.
type networkCheck struct {
	err   string
	nodes map[string]string
}

// checkNetworks checks what the CRD's schema cannot: the bridge exists, the
// subnet, the gateway and the node addresses make sense together, and no
// two networks give the nodes an interface on the same VLAN of a bridge.
// bridges and networks come oldest first.
func checkNetworks(bridges []k4allv1alpha1.NetworkBridge, networks []k4allv1alpha1.ClusterNetwork) map[string]networkCheck {
	known := map[string]bool{}
	for _, b := range bridges {
		known[b.Name] = true
	}
	out := map[string]networkCheck{}
	// The first network with node addresses on each VLAN of each bridge.
	holders := map[string]string{}
	for _, n := range networks {
		c := networkCheck{nodes: map[string]string{}}
		c.err = confirmTimeoutError(n.Annotations)
		if c.err == "" {
			c.err = checkNetwork(&n, known, c.nodes)
		}
		if c.err == "" && n.Spec.NodeAccess != nil {
			vlan, what := int32(0), "the untagged network"
			if n.Spec.VLAN != nil {
				vlan, what = *n.Spec.VLAN, fmt.Sprintf("VLAN %d", *n.Spec.VLAN)
			}
			key := fmt.Sprintf("%s/%d", n.Spec.Bridge, vlan)
			if holder := holders[key]; holder != "" {
				c.err = fmt.Sprintf("the network %s gives the nodes an address on %s of the bridge %s already: "+
					"a node has one interface there", holder, what, n.Spec.Bridge)
			} else {
				holders[key] = n.Name
			}
		}
		out[n.Name] = c
	}
	return out
}

// checkNetwork checks one network by itself; what is wrong with one node's
// address goes into nodes.
func checkNetwork(n *k4allv1alpha1.ClusterNetwork, bridges map[string]bool, nodes map[string]string) string {
	if !bridges[n.Spec.Bridge] {
		return fmt.Sprintf("the bridge %s does not exist: make the NetworkBridge first", n.Spec.Bridge)
	}
	var subnet netip.Prefix
	if n.Spec.CIDR != "" {
		parsed, err := netip.ParsePrefix(n.Spec.CIDR)
		if err != nil {
			return fmt.Sprintf("the cidr %q is not a subnet: write it like 192.168.7.0/24", n.Spec.CIDR)
		}
		subnet = parsed.Masked()
	}
	var gateway netip.Addr
	if n.Spec.Gateway != "" {
		parsed, err := netip.ParseAddr(n.Spec.Gateway)
		if err != nil {
			return fmt.Sprintf("the gateway %q is not an address: write it like 192.168.7.1", n.Spec.Gateway)
		}
		if subnet.IsValid() && !subnet.Contains(parsed) {
			return fmt.Sprintf("the gateway %s is outside the subnet %s", parsed, subnet)
		}
		gateway = parsed
	}
	if n.Spec.NodeAccess == nil {
		return ""
	}
	if name := networkInterfaceName(n.Name); bridges[name] {
		return fmt.Sprintf("the nodes' interface on the network would be named %s, as the bridge %s: rename the network", name, name)
	}
	holders := map[netip.Addr]string{}
	for _, a := range n.Spec.NodeAccess.Addresses {
		prefix, err := netip.ParsePrefix(a.Address)
		switch {
		case err != nil:
			nodes[a.Node] = fmt.Sprintf("the address %q is not an address with its prefix length: write it like 192.168.7.11/24", a.Address)
			continue
		case subnet.IsValid() && !subnet.Contains(prefix.Addr()):
			nodes[a.Node] = fmt.Sprintf("the address %s is outside the subnet %s", a.Address, subnet)
			continue
		case gateway.IsValid() && prefix.Addr() == gateway:
			nodes[a.Node] = fmt.Sprintf("the address %s is the gateway's", a.Address)
			continue
		}
		if other := holders[prefix.Addr()]; other != "" {
			why := fmt.Sprintf("the nodes %s and %s have the same address %s", other, a.Node, prefix.Addr())
			nodes[other], nodes[a.Node] = why, why
			continue
		}
		holders[prefix.Addr()] = a.Node
	}
	return ""
}
