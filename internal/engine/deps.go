package engine

import (
	"fmt"
	"sort"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// DependencyGraph manages the installation order of components
// based on their dependsOn relationships.
type DependencyGraph struct {
	adjacency map[string][]string // component -> components that depend on it
	inDegree  map[string]int
	allNodes  map[string]bool
}

// NewDependencyGraph builds a DAG from a set of component specs.
func NewDependencyGraph(components map[string]k4allv1alpha1.ComponentSpec) *DependencyGraph {
	g := &DependencyGraph{
		adjacency: make(map[string][]string),
		inDegree:  make(map[string]int),
		allNodes:  make(map[string]bool),
	}

	for name := range components {
		g.allNodes[name] = true
		if _, ok := g.inDegree[name]; !ok {
			g.inDegree[name] = 0
		}
	}

	for name, spec := range components {
		for _, dep := range spec.DependsOn {
			if !g.allNodes[dep] {
				continue // skip references to unknown components
			}
			g.adjacency[dep] = append(g.adjacency[dep], name)
			g.inDegree[name]++
		}
	}

	return g
}

// TopologicalSort returns component names in dependency order.
// Returns an error if a cycle is detected.
func (g *DependencyGraph) TopologicalSort() ([]string, error) {
	inDegree := make(map[string]int, len(g.inDegree))
	for k, v := range g.inDegree {
		inDegree[k] = v
	}

	// Seed the queue with zero-dependency components (sorted for determinism)
	var queue []string
	for name := range g.allNodes {
		if inDegree[name] == 0 {
			queue = append(queue, name)
		}
	}
	sort.Strings(queue)

	var result []string
	for len(queue) > 0 {
		node := queue[0]
		queue = queue[1:]
		result = append(result, node)

		neighbors := g.adjacency[node]
		sort.Strings(neighbors)
		for _, neighbor := range neighbors {
			inDegree[neighbor]--
			if inDegree[neighbor] == 0 {
				queue = append(queue, neighbor)
			}
		}
	}

	if len(result) != len(g.allNodes) {
		return nil, fmt.Errorf("dependency cycle detected: resolved %d of %d components", len(result), len(g.allNodes))
	}

	return result, nil
}

// FilterActiveComponents returns only components that should be installed
// based on the ClusterConfig feature gates, CNI selection, and management policy.
// Unmanaged and Removed components are excluded from the active set.
func FilterActiveComponents(
	components map[string]k4allv1alpha1.ComponentSpec,
	config k4allv1alpha1.ClusterConfigSpec,
) map[string]k4allv1alpha1.ComponentSpec {
	active := make(map[string]k4allv1alpha1.ComponentSpec)

	for name, spec := range components {
		if spec.Management == k4allv1alpha1.ComponentManagementUnmanaged ||
			spec.Management == k4allv1alpha1.ComponentManagementRemoved {
			continue
		}
		if shouldInstall(name, spec, config) {
			active[name] = spec
		}
	}

	return active
}

// FilterRemovedComponents returns components explicitly marked for removal.
func FilterRemovedComponents(
	components map[string]k4allv1alpha1.ComponentSpec,
) map[string]k4allv1alpha1.ComponentSpec {
	removed := make(map[string]k4allv1alpha1.ComponentSpec)
	for name, spec := range components {
		if spec.Management == k4allv1alpha1.ComponentManagementRemoved {
			removed[name] = spec
		}
	}
	return removed
}

// Feature gates a component can name in its featureGate, also read by the
// hooks that add or leave out parts of a component (headlamp's plugins).
const (
	FeatureVirt = "virt"
	FeatureRook = "rook"
	// FeatureNFS is csi-driver-nfs and the NFS StorageClasses:
	// features.nfs.enabled. An operator before v0.7.0 does not know it and
	// installs nothing.
	FeatureNFS = "nfs"
	// FeatureVelero is Velero and its Cellar console:
	// features.velero.enabled. An operator before the one that knows it
	// installs nothing.
	FeatureVelero = "velero"
	// FeatureCloister is Cloister, its engine (Cluster API and Kamaji) and
	// its console: features.cloister.enabled. An operator before the one
	// that knows it installs nothing.
	FeatureCloister = "cloister"
	// FeatureCloisterBootServer is Cloister's boot server, with hosted
	// clusters (FeatureCloister) or alone:
	// features.cloister.bootServer.enabled. An operator before the one that
	// knows it installs nothing.
	FeatureCloisterBootServer = "cloisterBootServer"
	// FeatureGalleria is the Galleria application store in Headlamp:
	// features.galleria.enabled. It gates no component, only Headlamp's
	// galleria-plugin entries. An operator before the one that knows it
	// gives them to Headlamp on every cluster.
	FeatureGalleria = "galleria"
	// FeatureSnapshots is on with virt, rook, nfs or velero: the CSI
	// snapshot controller serves them all (KubeVirt and Hangar snapshot VM
	// disks, ceph-rbd and nfs have a VolumeSnapshotClass, csi-driver-nfs's
	// csi-snapshotter needs the API, and Velero backs volumes up from CSI
	// snapshots, TopoLVM's too). It has no ClusterConfig switch of its own.
	FeatureSnapshots = "snapshots"
	// FeatureVirtMetadata is the metadata service of VMs: virt, plus
	// features.virt.metadata.enabled. An operator before v0.6.0 does not
	// know it and leaves the k4all-metadata component out.
	FeatureVirtMetadata = "virtMetadata"
)

// FeatureEnabled says whether the ClusterConfig turns on the feature gate; an
// unknown gate is off.
func FeatureEnabled(gate string, config k4allv1alpha1.ClusterConfigSpec) bool {
	switch gate {
	case FeatureVirt:
		return config.Features.Virt.Enabled
	case "argocd":
		return config.Features.ArgoCD.Enabled
	case "ovsCni":
		return config.Features.OVSCNI.Enabled
	case FeatureRook:
		return rookEnabled(config)
	case FeatureNFS:
		return nfsEnabled(config)
	case FeatureVelero:
		return veleroEnabled(config)
	case FeatureCloister:
		return cloisterEnabled(config)
	case FeatureCloisterBootServer:
		return cloisterBootServerEnabled(config)
	case FeatureGalleria:
		return config.Features.Galleria != nil && config.Features.Galleria.Enabled
	case FeatureSnapshots:
		return config.Features.Virt.Enabled || rookEnabled(config) || nfsEnabled(config) || veleroEnabled(config)
	case FeatureVirtMetadata:
		md := config.Features.Virt.Metadata
		return config.Features.Virt.Enabled && md != nil && md.Enabled
	}
	return false
}

// RemovedAfter is the feature gate whose components the components of gate
// are uninstalled after when both are off; "" for none. virtMetadata goes
// after virt: the metadata service serves the VMs whose virt group's
// uninstall waits for them to be deleted (an UninstallGuard), and a VM
// started without it gets a new MAC and no asset tag.
func RemovedAfter(gate string) string {
	if gate == FeatureVirtMetadata {
		return FeatureVirt
	}
	return ""
}

// rookEnabled says whether k4all runs Rook: features.rook.enabled. A cluster
// without the field (every cluster before k4all v2.7.0) runs none.
func rookEnabled(config k4allv1alpha1.ClusterConfigSpec) bool {
	return config.Features.Rook != nil && config.Features.Rook.Enabled
}

// nfsEnabled says whether k4all runs csi-driver-nfs: features.nfs.enabled.
// A cluster without the field (every cluster before k4all v2.7.2) runs none.
func nfsEnabled(config k4allv1alpha1.ClusterConfigSpec) bool {
	return config.Features.NFS != nil && config.Features.NFS.Enabled
}

// veleroEnabled says whether k4all runs Velero: features.velero.enabled.
// A cluster without the field runs none.
func veleroEnabled(config k4allv1alpha1.ClusterConfigSpec) bool {
	return config.Features.Velero != nil && config.Features.Velero.Enabled
}

// cloisterEnabled says whether k4all runs Cloister with hosted clusters:
// features.cloister.enabled. A cluster without the field runs none.
func cloisterEnabled(config k4allv1alpha1.ClusterConfigSpec) bool {
	return config.Features.Cloister != nil && config.Features.Cloister.Enabled
}

// cloisterBootServerEnabled says whether k4all runs Cloister's boot server,
// whatever cloisterEnabled says: features.cloister.bootServer.enabled.
func cloisterBootServerEnabled(config k4allv1alpha1.ClusterConfigSpec) bool {
	cloister := config.Features.Cloister
	return cloister != nil && cloister.BootServer != nil && cloister.BootServer.Enabled
}

// The components of Hangar's two bundles in hangar-system: its privileged
// node agent and its guest bridge.
const (
	hangarNodeAgent   = "hangar-node-agent"
	hangarGuestBridge = "hangar-guest-bridge"
)

// hangarNodeAgentWanted says whether the ClusterConfig keeps Hangar's node
// agent: yes unless features.virt.hangar.nodeAgent is false. Absent is the
// release's default, which installs it with virt (D6).
func hangarNodeAgentWanted(config k4allv1alpha1.ClusterConfigSpec) bool {
	hangar := config.Features.Virt.Hangar
	return hangar == nil || hangar.NodeAgent == nil || *hangar.NodeAgent
}

// hangarGuestBridgeWanted says whether the ClusterConfig keeps Hangar's
// guest bridge, as hangarNodeAgentWanted: yes unless
// features.virt.hangar.guestBridge is false.
func hangarGuestBridgeWanted(config k4allv1alpha1.ClusterConfigSpec) bool {
	hangar := config.Features.Virt.Hangar
	return hangar == nil || hangar.GuestBridge == nil || *hangar.GuestBridge
}

// CNI types accepted by ClusterConfig.spec.networking.cni.type.
const (
	cniCalico = "calico"
	cniCilium = "cilium"
)

// MetalLBWanted says whether the ClusterConfig has k4all run MetalLB: always,
// but on Cilium, which can announce addresses itself, only for the ingress's
// dedicated IPs.
func MetalLBWanted(config k4allv1alpha1.ClusterConfigSpec) bool {
	return config.Networking.CNI.Type != cniCilium || len(config.Ingress.DedicatedIPs()) > 0
}

func shouldInstall(name string, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) bool {
	// CNI selection: only install the chosen CNI and its CLI
	switch name {
	case cniCalico:
		return config.Networking.CNI.Type == cniCalico
	case cniCilium, "cilium-cli":
		return config.Networking.CNI.Type == cniCilium
	}

	// HA components: kube-vip only when HA type matches
	if name == "kube-vip" {
		return config.Cluster.HA.Type == "kubevip"
	}

	if name == "metallb" && !MetalLBWanted(config) {
		return false
	}

	// Hangar's node agent and guest bridge: with their feature gate (virt),
	// unless left out.
	if name == hangarNodeAgent && !hangarNodeAgentWanted(config) {
		return false
	}
	if name == hangarGuestBridge && !hangarGuestBridgeWanted(config) {
		return false
	}

	// Feature-gated components
	if spec.FeatureGate != "" {
		return FeatureEnabled(spec.FeatureGate, config)
	}

	// Virtualization components without explicit featureGate
	switch name {
	case "kubevirt", "virtctl", "cdi", "kubevirt-manager":
		return config.Features.Virt.Enabled
	case "argocd":
		return config.Features.ArgoCD.Enabled
	case "multus-cni", "ovs-cni":
		return config.Features.OVSCNI.Enabled
	}

	// All other components are always installed
	return true
}
