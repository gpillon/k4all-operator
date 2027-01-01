package readiness

// The finding kinds Go computes. A finding's kind is API: never renamed.
// The embedded rules add CNPGSingleInstance, CNPGSwitchover, VMLiveMigrates,
// CephDaemonsHere, RookOSDBudget and RookMonBudget.
const (
	// Blocks: a budget allows no disruption although every pod it expects
	// is healthy, and a pod here is one the eviction API applies it to, or one
	// that stays and stops at the reboot.
	KindPDBNeverAllows = "PDBNeverAllows"
	// Blocks: more pods of a budget here than it allows at once, and enough
	// of them can only come back on this node that the rest wait for ever; or
	// more of them stay here (Stay), and stop at the reboot, than it allows now.
	KindPDBExhausted = "PDBExhausted"
	// Info: more pods of a budget here than it allows at once; they all
	// come back elsewhere, one by one.
	KindPDBSequential = "PDBSequential"
	// Blocks: a VM whose eviction strategy wants a live migration that
	// cannot happen; KubeVirt refuses its eviction for ever.
	KindVMNotMigratable = "VMNotMigratable"
	// Disrupts: the drain shuts the VM down. Blocks when nothing makes it
	// again: the VM is lost, as a BarePod is.
	KindVMShutdown = "VMShutdown"
	// Disrupts: a volume whose PV admits only this node.
	KindNodeBoundVolume = "NodeBoundVolume"
	// Disrupts: the pod's node selector or required affinity admits only
	// this node.
	KindPinnedToNode = "PinnedToNode"
	// Disrupts: every replica here, no budget, no other node fits it.
	KindNoRoomElsewhere = "NoRoomElsewhere"
	// Blocks: a pod no controller recreates; deleting it is the admin's call.
	KindBarePod = "BarePod"
	// Disrupts when what moves does not fit on the other nodes, or may
	// preempt lower-priority pods there (about the VM, or the node, that
	// would lose them); Info when it takes most of their room.
	KindCapacity = "Capacity"
	// Info (folded per node): every replica of a workload here, no budget.
	KindAllReplicasHere = "AllReplicasHere"
	// Info (folded): emptyDir volumes lost with the eviction.
	KindEmptyDir = "EmptyDir"
	// Info (folded): DaemonSet and static pods stay, and stop at the reboot; on
	// the only control plane also what no other node can take (Stay).
	KindStopsAtReboot = "StopsAtReboot"
	// Disrupts for a pod that asks more time to stop than the reboot gives it:
	// on a single node any pod, on the only control plane one that stays there.
	// Info on a single node when none does.
	KindSingleNodeShortStop = "SingleNodeShortStop"
	// Info: the operator's own pod; it drains this node last.
	KindOperatorHere = "OperatorHere"
	// Info: the only control plane has no Ready pod of the cluster's DNS that
	// its drain could keep there.
	KindDNSElsewhere = "DNSElsewhere"
	// Blocks: a member of etcd is away on another control plane, and without
	// this node etcd has no quorum.
	KindEtcdMemberAway = "EtcdMemberAway"
	// Blocks (cluster): Ceph is not healthy, beyond the allowlist. Info for
	// the hop of a single node, which waits for no health.
	KindCephNotHealthy = "CephNotHealthy"
	// Info (cluster): HEALTH_OK, or only allowlisted checks.
	KindCephHealthy = "CephHealthy"
	// Disrupts (cluster): with one OSD host down a pool has fewer copies
	// than its min_size: its I/O stops for the reboot.
	KindCephBelowMinSize = "CephBelowMinSize"
	// Disrupts (cluster): a pool keeps one copy.
	KindCephNoRedundancy = "CephNoRedundancy"
	// Info (cluster): the next update of the OSDs by Rook does not end, for a
	// pool of one copy.
	KindRookUpdateStalls = "RookUpdateStalls"
	// Blocks (cluster): a node is not Ready.
	KindNodeNotReady = "NodeNotReady"
	// Cluster: the kubelet of an external node, which k4all does not update.
	// Blocks when it is too old for the API server of the release, Disrupts
	// when it is newer than the API server.
	KindExternalKubelet = "ExternalKubelet"
	// Info (cluster): a budget is short of healthy pods; the next node
	// waits for it (the settle gate).
	KindPDBShort = "PDBShort"

	// Written by the drain (OP-05) and the remediations (OP-06), not here.
	KindEvictionRefused   = "EvictionRefused"
	KindRemediationFailed = "RemediationFailed"
)

// builtinKinds are the kinds Go writes: a rule cannot take their id.
var builtinKinds = map[string]bool{
	KindPDBNeverAllows: true, KindPDBExhausted: true, KindPDBSequential: true,
	KindVMNotMigratable: true, KindVMShutdown: true, KindNodeBoundVolume: true,
	KindPinnedToNode: true, KindNoRoomElsewhere: true, KindBarePod: true,
	KindCapacity: true, KindAllReplicasHere: true, KindEmptyDir: true,
	KindStopsAtReboot: true, KindSingleNodeShortStop: true, KindOperatorHere: true, KindDNSElsewhere: true,
	KindEtcdMemberAway: true, KindCephNotHealthy: true, KindCephHealthy: true, KindCephBelowMinSize: true,
	KindCephNoRedundancy: true, KindRookUpdateStalls: true, KindNodeNotReady: true, KindPDBShort: true, KindExternalKubelet: true,
	KindEvictionRefused: true, KindRemediationFailed: true,
}

// foldedKinds are Info kinds always folded into one finding per node.
var foldedKinds = map[string]bool{
	KindAllReplicasHere: true, KindEmptyDir: true, KindStopsAtReboot: true,
}
