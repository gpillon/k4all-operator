package hooks

import (
	"fmt"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// RookSettings is the Rook configuration of a cluster: what k4all creates
// the CephCluster and vm-pool with, from features.rook (rookSettingsFrom).
type RookSettings struct {
	// DeviceFilter selects the OSD devices: a regular expression on device
	// names, e.g. "^sdb$". Empty: every device or partition of every node
	// with nothing on it (Rook's useAllDevices). Rook skips whatever carries
	// a filesystem or an LVM signature, so the OS disk and TopoLVM's volume
	// group are safe; a blank spare disk or partition becomes an OSD.
	DeviceFilter string
	// Nodes are the nodes that get OSDs and their devices (storage.nodes):
	// set, only these devices become OSDs, one each, and the pool counts
	// these nodes. Logical volumes become OSDs only this way: Rook's
	// DeviceFilter and useAllDevices never take one. Empty: every node, by
	// DeviceFilter.
	Nodes []RookNodeDevices
	// SmallCluster is what k4all does on fewer than 3 nodes, Ceph's
	// minimum for 3 mons and 3 replicas on separate hosts:
	// k4allv1alpha1.RookSmallClusterRefuse creates no CephCluster (the
	// status says so; it is created once a third node has joined),
	// RookSmallClusterAllow creates it with one replica per node (1 node: a
	// single copy) and a warning in the StorageClass description and the
	// RookReady condition.
	SmallCluster string
	// PoolSize is vm-pool's replica count; 0: from the node count.
	PoolSize int
}

// RookNodeDevices is a node of storage.nodes and the paths of its devices.
type RookNodeDevices struct {
	Name    string
	Devices []string
}

// rookSettingsFrom reads the creation inputs of features.rook: the device
// filter or the named nodes, and the small-cluster policy (empty means
// Refuse, D5). Without features.rook, the defaults: every blank device,
// nothing below 3 nodes.
func rookSettingsFrom(config k4allv1alpha1.ClusterConfigSpec) RookSettings {
	settings := RookSettings{SmallCluster: k4allv1alpha1.RookSmallClusterRefuse}
	rook := config.Features.Rook
	if rook == nil {
		return settings
	}
	if rook.Storage != nil {
		settings.DeviceFilter = rook.Storage.DeviceFilter
		for _, node := range rook.Storage.Nodes {
			named := RookNodeDevices{Name: node.Name}
			for _, device := range node.Devices {
				named.Devices = append(named.Devices, device.Name)
			}
			settings.Nodes = append(settings.Nodes, named)
		}
	}
	if rook.SmallCluster == k4allv1alpha1.RookSmallClusterAllow {
		settings.SmallCluster = k4allv1alpha1.RookSmallClusterAllow
	}
	return settings
}

// cephMinNodes is the node count Ceph's defaults need: 3 mons and 3
// replicas, each on its own host.
const cephMinNodes = 3

// rookPlan is what k4all creates the CephCluster and vm-pool with, for the
// nodes the cluster has when it creates them.
type rookPlan struct {
	Mons     int
	Mgrs     int
	PoolSize int
	// Warning says what the plan loses against Ceph's defaults; empty when
	// nothing.
	Warning string
}

// rookRefusal says why k4all does not create the CephCluster yet.
type rookRefusal struct {
	reason string
	// namedNodes: a node or a device of storage.nodes cannot be used as
	// named, rather than the cluster having too few nodes.
	namedNodes bool
}

func (r rookRefusal) Error() string { return r.reason }

// planRookFor is the plan for the cluster's nodes: those that can hold a
// mon or an OSD (cephNodes), and with storage.nodes the named ones, which
// hold the OSDs. A named node that is not in the cluster or keeps Rook's
// pods away, or a device path that is not one, refuses the plan
// (namedNodesRefusal): nothing is created until a person or a joining node
// fixes it.
func planRookFor(nodes []corev1.Node, settings RookSettings) (rookPlan, error) {
	usable := cephNodes(nodes)
	osdHosts := usable
	if len(settings.Nodes) > 0 {
		if err := namedNodesRefusal(nodes, settings.Nodes); err != nil {
			return rookPlan{}, err
		}
		osdHosts = len(settings.Nodes)
	}
	return planRook(usable, osdHosts, settings)
}

// planRook computes the Ceph defaults for a cluster of nodes nodes, osdHosts
// of them with OSDs (all of them, or the nodes storage.nodes names):
//   - mons: 1 below 3 nodes, 3 up to 4, 5 from 5 (an odd count: an even one
//     adds no quorum);
//   - mgrs: 2 from 2 nodes, so a lost node hands over to the standby in
//     about 30 s instead of waiting for the pod to move;
//   - vm-pool replicas: 3, or one per OSD host below 3 of them, or
//     settings' PoolSize.
//
// Below 3 OSD hosts Refuse refuses; so does a pool size larger than the OSD
// host count, since every replica needs its own host.
func planRook(nodes, osdHosts int, settings RookSettings) (rookPlan, error) {
	if nodes < 1 || osdHosts < 1 {
		return rookPlan{}, rookRefusal{reason: "no node can run Ceph"}
	}
	if osdHosts < cephMinNodes && settings.SmallCluster != k4allv1alpha1.RookSmallClusterAllow {
		if len(settings.Nodes) > 0 {
			return rookPlan{}, rookRefusal{reason: fmt.Sprintf(
				"Ceph needs %d OSD hosts for 3 replicas on separate hosts, features.rook.storage.nodes names %d: "+
					"k4all creates the CephCluster once it names %d "+
					"(features.rook.smallCluster: Allow creates it now, without redundancy)",
				cephMinNodes, osdHosts, cephMinNodes)}
		}
		return rookPlan{}, rookRefusal{reason: fmt.Sprintf(
			"Ceph needs %d nodes for 3 monitors and 3 replicas on separate hosts, this cluster has %d: "+
				"k4all creates the CephCluster once it has %d "+
				"(features.rook.smallCluster: Allow creates it now, without redundancy)",
			cephMinNodes, nodes, cephMinNodes)}
	}
	plan := rookPlan{Mons: 1, Mgrs: 1, PoolSize: min(osdHosts, 3)}
	switch {
	case nodes >= 5:
		plan.Mons = 5
	case nodes >= 3:
		plan.Mons = 3
	}
	if nodes >= 2 {
		plan.Mgrs = 2
	}
	if settings.PoolSize > 0 {
		if settings.PoolSize > osdHosts {
			if len(settings.Nodes) > 0 {
				return rookPlan{}, rookRefusal{reason: fmt.Sprintf(
					"vm-pool size %d needs %d OSD hosts, one replica per host; features.rook.storage.nodes names %d",
					settings.PoolSize, settings.PoolSize, osdHosts)}
			}
			return rookPlan{}, rookRefusal{reason: fmt.Sprintf(
				"vm-pool size %d needs %d nodes, one replica per host; this cluster has %d",
				settings.PoolSize, settings.PoolSize, nodes)}
		}
		plan.PoolSize = settings.PoolSize
	}
	plan.Warning = planWarning(plan)
	return plan, nil
}

// rookDevicePath is the shape of a device path in storage.nodes, as the
// CRD's pattern: /dev/<vg>/<lv>, /dev/disk/by-id/<id> or /dev/<name>.
var rookDevicePath = regexp.MustCompile(`^/dev/[A-Za-z0-9._/:+-]+$`)

// namedNodesRefusal is why the nodes of storage.nodes cannot hold OSDs as
// named: a node that is not in the cluster, or whose taints keep Rook's pods
// away (cephNodes' rule), a device path that is not one, or one named twice.
// Nil when they can. What only the node knows (whether a logical volume
// exists and carries no signature) is Rook's OSD prepare job's to find out.
func namedNodesRefusal(nodes []corev1.Node, named []RookNodeDevices) error {
	byName := make(map[string]*corev1.Node, len(nodes))
	for i := range nodes {
		byName[nodes[i].Name] = &nodes[i]
	}
	var problems []string
	for _, n := range named {
		if node, ok := byName[n.Name]; !ok {
			problems = append(problems, fmt.Sprintf("node %s is not in the cluster", n.Name))
		} else if taint, away := awayTaint(node.Spec.Taints); away {
			problems = append(problems, fmt.Sprintf("node %s has a taint that keeps Rook's pods away (%s)",
				n.Name, taint.ToString()))
		}
		seen := make(map[string]bool, len(n.Devices))
		for _, device := range n.Devices {
			switch {
			case !rookDevicePath.MatchString(device):
				problems = append(problems, fmt.Sprintf("device %q of node %s is not a /dev path", device, n.Name))
			case seen[device]:
				problems = append(problems, fmt.Sprintf("device %s of node %s is named twice", device, n.Name))
			}
			seen[device] = true
		}
	}
	if len(problems) == 0 {
		return nil
	}
	return rookRefusal{namedNodes: true, reason: "features.rook.storage.nodes: " + strings.Join(problems, "; ") +
		": k4all creates the CephCluster once every named node can hold its OSDs"}
}

// conditionTaintPrefix starts the taints the node lifecycle controller
// puts on nodes that are not ready, unreachable or cordoned.
const conditionTaintPrefix = "node.kubernetes.io/"

// cephNodes counts the nodes that can hold a mon or an OSD: Rook's pods
// tolerate no taint by default, so a NoSchedule or NoExecute taint keeps
// them away. The node lifecycle's own taints (not ready, unreachable,
// cordoned) are passing states and do not count against a node.
func cephNodes(nodes []corev1.Node) int {
	n := 0
	for _, node := range nodes {
		if !keepsPodsAway(node.Spec.Taints) {
			n++
		}
	}
	return n
}

func keepsPodsAway(taints []corev1.Taint) bool {
	_, away := awayTaint(taints)
	return away
}

// awayTaint is the first of taints that keeps Rook's pods away, and whether
// there is one.
func awayTaint(taints []corev1.Taint) (corev1.Taint, bool) {
	for _, t := range taints {
		if strings.HasPrefix(t.Key, conditionTaintPrefix) {
			continue
		}
		if t.Effect == corev1.TaintEffectNoSchedule || t.Effect == corev1.TaintEffectNoExecute {
			return t, true
		}
	}
	return corev1.Taint{}, false
}

// planWarning says what a plan loses against Ceph's defaults.
func planWarning(p rookPlan) string {
	var lost []string
	if p.Mons < 3 {
		lost = append(lost, "1 monitor: Ceph stops when its node is down")
	}
	switch p.PoolSize {
	case 1:
		lost = append(lost, "1 copy of the data: a lost disk or node loses it")
	case 2:
		lost = append(lost, "2 copies of the data: what is written while one is down has a single copy")
	}
	return strings.Join(lost, "; ")
}
