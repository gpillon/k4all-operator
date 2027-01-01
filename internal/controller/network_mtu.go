package controller

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

// The MTU the NICs had before k4all changed it. nmstate leaves an MTU that
// a desiredState does not name as it is, so a bridge that no longer sets
// one, or that goes, must name the MTU to put back.
//
// It is recorded per NIC when a bridge with an MTU first takes the NIC, and
// not read from the last confirmed spec: that says which MTU k4all set, never
// the one the NIC had when k4all set none. The record is with the bridge, on
// the node (its marker ovsMTUKey, network_marker.go), so that it outlives
// the Node object and nmstate takes it back with a change that fails; and
// on the node's NNCP (networkMTUAnnotation), which knows it before nmstate
// reports the node again. A NIC that k4all gave an MTU without a record (a
// bridge of an operator before this) has an unknown MTU, and is left as it
// is.

const (
	// networkMTUAnnotation on a node's NNCP is the nicMTUs (JSON) of the
	// bridges in it.
	networkMTUAnnotation = "network.k4all.magesgate.com/nic-mtu"
	// ovsMTUKey marks a bridge with the MTU its NICs had: ens19=1500,...
	ovsMTUKey = "k4all-mtu"
	// ovsNoMark is the value of a marker that no longer says anything:
	// nmstate keeps the external_ids a desiredState does not name.
	ovsNoMark = "-"
	// defaultMTU is the MTU of an interface of k4all with no NIC under it.
	defaultMTU = 1500
)

// nicMTUs is the MTU each NIC had, by the bridge that took it.
type nicMTUs map[string]map[string]int32

func (m nicMTUs) set(bridge, nic string, mtu int32) {
	if m[bridge] == nil {
		m[bridge] = map[string]int32{}
	}
	m[bridge][nic] = mtu
}

// mtuMark is the marker of a bridge's NICs.
func mtuMark(nics map[string]int32) string {
	out := make([]string, 0, len(nics))
	for _, nic := range sortedKeys(nics) {
		out = append(out, fmt.Sprintf("%s=%d", nic, nics[nic]))
	}
	return strings.Join(out, ",")
}

func parseMTUMark(mark string) map[string]int32 {
	out := map[string]int32{}
	for _, item := range strings.Split(mark, ",") {
		nic, value, _ := strings.Cut(item, "=")
		if mtu, err := strconv.ParseInt(value, 10, 32); err == nil && mtu > 0 && nic != "" {
			out[nic] = int32(mtu)
		}
	}
	return out
}

// readMTUs reads the MTUs recorded: on the NNCP, and on the node's bridges
// unless the NNCP is known to say all (planNode.mtusApplied).
func (r *nodeRender) readMTUs(node planNode) {
	r.ownMTUs = nicMTUs{}
	for bridge, nics := range node.mtus {
		r.ownMTUs[bridge] = maps.Clone(nics)
	}
	if node.mtusApplied {
		return
	}
	for key := range r.made {
		kind, bridge := splitIfaceKey(key)
		if kind != nmstateOVSBridge {
			continue
		}
		for nic, mtu := range parseMTUMark(ovsMark(r.state.iface(bridge, kind), ovsMTUKey)) {
			if r.ownMTUs[bridge][nic] == 0 {
				r.ownMTUs.set(bridge, nic, mtu)
			}
		}
	}
}

// ownMTU is the MTU recorded for a NIC, 0 when there is none.
func (r *nodeRender) ownMTU(nic string) int32 {
	for _, bridge := range sortedKeys(r.ownMTUs) {
		if mtu := r.ownMTUs[bridge][nic]; mtu > 0 {
			return mtu
		}
	}
	return 0
}

func (s *networkState) mtuOf(nic string) int32 {
	mtu, _ := num(s.uplinkIface(nic), "mtu")
	return int32(mtu)
}

// recordMTUs is the record of the bridges of the plan that set an MTU: what
// is recorded already, or else what the NIC has now, unless k4all gave it
// that.
func (r *nodeRender) recordMTUs(p *nodePlan) nicMTUs {
	out := nicMTUs{}
	for _, b := range p.intent.Bridges {
		if b.MTU == 0 {
			continue
		}
		for _, nic := range b.nics() {
			mtu := r.ownMTU(nic)
			if mtu == 0 && !r.gaveMTU(nic) {
				mtu = r.state.mtuOf(nic)
			}
			if mtu > 0 {
				out.set(b.Name, nic, mtu)
			}
		}
	}
	return out
}

// gaveMTU tells whether nmstate last applied an MTU of k4all to a NIC.
func (r *nodeRender) gaveMTU(nic string) bool {
	return slices.ContainsFunc(r.applied.Bridges, func(b bridgeIntent) bool { return b.MTU > 0 && slices.Contains(b.nics(), nic) })
}

// uplinkMTU is the MTU of a NIC of a bridge: the bridge's, or the one the
// NIC had; 0 leaves it as it is.
func (r *nodeRender) uplinkMTU(b *bridgeIntent, nic string) int32 {
	if b.MTU > 0 {
		return b.MTU
	}
	return r.ownMTU(nic)
}

// overlayMTU is the MTU of what k4all makes over NICs (a bond, a bridge's
// internal interface, a network's) when its spec sets none any more: the
// smallest of the NICs', once those have theirs back. 0 when that is not
// known.
func (r *nodeRender) overlayMTU(nics []string) int32 {
	if len(nics) == 0 {
		return defaultMTU
	}
	var low int32
	for _, nic := range nics {
		mtu := r.ownMTU(nic)
		if mtu == 0 && !r.gaveMTU(nic) {
			mtu = r.state.mtuOf(nic)
		}
		if mtu == 0 {
			return 0
		}
		if low == 0 || mtu < low {
			low = mtu
		}
	}
	return low
}

// bridgeMTU is the MTU of a bridge's bond and of its internal interface.
func (r *nodeRender) bridgeMTU(b *bridgeIntent) int32 {
	if b.MTU == 0 && r.dropsMTU(b.Name) {
		return r.overlayMTU(b.nics())
	}
	return b.MTU
}

// dropsMTU tells whether a bridge had an MTU, for one that has none now.
func (r *nodeRender) dropsMTU(bridge string) bool {
	was := r.applied.bridge(bridge)
	return (was != nil && was.MTU > 0) || len(r.ownMTUs[bridge]) > 0
}

// portMTU is the MTU of a network's interface.
func (r *nodeRender) portMTU(p *nodePlan, port portIntent) int32 {
	was := r.applied.port(port.Name)
	switch {
	case port.MTU > 0:
		return port.MTU
	case (was == nil || was.MTU == 0) && !r.dropsMTU(port.Bridge):
		return 0
	}
	if b := p.intent.bridge(port.Bridge); b != nil {
		return r.overlayMTU(b.nics())
	}
	return r.overlayMTU(r.state.adoptedUplink(r.state.iface(port.Bridge, nmstateOVSBridge)))
}

// freeNICs writes the NICs a bridge leaves behind, when it stays or goes:
// with the MTU they had, and out of a bond that goes while the bridge
// stays. nmstate moves the NICs a bridge still uses by the port list they
// are in now; what somebody else made of a NIC since is left alone.
func (r *nodeRender) freeNICs(doc *nmstateDoc, p *nodePlan) {
	s := r.state
	free := func(bridge, nic string) {
		i := s.uplinkIface(nic)
		if i == nil || doc.has(nic) {
			return
		}
		entry := withMTU(map[string]interface{}{"name": nic, "type": str(i, "type"), "state": nmstateUp}, r.ownMTU(nic))
		controller := s.controllerOf(nic)
		bond := ifaceKey(nmstateBond, controller)
		switch {
		case controller == "", r.made[bond] && !slices.Contains(p.removing, bond) && !doc.wanted[bond]:
			// Free already, or still in the bond that got the addresses back.
		case controller == bridge, r.made[bond]:
			entry["controller"], entry["ipv4"], entry["ipv6"] = "", ipOff(), ipOff()
		default:
			return
		}
		doc.ifaces = append(doc.ifaces, entry)
	}
	for _, bridge := range sortedKeys(r.ownMTUs) {
		if slices.Contains(p.anchoring, bridge) ||
			(p.intent.bridge(bridge) == nil && !slices.Contains(p.removing, ifaceKey(nmstateOVSBridge, bridge))) {
			// It stays as it is, and so does its record.
			p.mtus[bridge] = r.ownMTUs[bridge]
			continue
		}
		for _, nic := range sortedKeys(r.ownMTUs[bridge]) {
			free(bridge, nic)
		}
	}
	for _, b := range p.intent.Bridges {
		for _, bond := range s.uplinkPorts(s.iface(b.Name, nmstateOVSBridge)) {
			if !slices.Contains(p.removing, ifaceKey(nmstateBond, bond)) {
				continue
			}
			for _, nic := range ifacePorts(s.iface(bond, nmstateBond)) {
				free(b.Name, nic)
			}
		}
	}
}
