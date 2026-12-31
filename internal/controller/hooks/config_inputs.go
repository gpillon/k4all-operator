package hooks

import (
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// ConfigReader is implemented by a hook that names what an apply of its
// component takes from the ClusterConfig: what PreInstall, PostInstall,
// MergeOverride and MutateManifest read. ConfigInputs returns config with
// that alone, every other field zero. The reconciler puts it in the
// component's appliedHash, so an edit of the ClusterConfig applies only the
// components it concerns. A hook without it has the whole ClusterConfig there:
// any edit applies its component again.
//
// Not named here:
//   - what only Sync reads: it runs at every reconcile, with the whole
//     ClusterConfig;
//   - what ClusterInputs returns, which is in the appliedHash already;
//   - componentOverrides, which are there per component.
//
// A hook that comes to read another field must name it here, or its component
// is not applied when that field changes
// (TestConfigInputs_AreAllThatAnApplyReads).
type ConfigReader interface {
	ConfigInputs(config k4allv1alpha1.ClusterConfigSpec) k4allv1alpha1.ClusterConfigSpec
}

// anyDedicatedIP stands for the dedicated ingress IPs in the inputs of a
// component that follows only whether there is one.
const anyDedicatedIP = "any"

// ConfigInputs implements ConfigReader: the Cilium settings, the features
// that change its values (not ovsCni: BuildCiliumValues), the pod network, and whether k4all runs MetalLB
// next to it (engine.MetalLBWanted), not at which address.
func (h *CiliumHook) ConfigInputs(config k4allv1alpha1.ClusterConfigSpec) k4allv1alpha1.ClusterConfigSpec {
	var in k4allv1alpha1.ClusterConfigSpec
	in.Networking.CNI = config.Networking.CNI
	in.Cluster.PodNetwork = config.Cluster.PodNetwork
	in.Features.OVSBridge.Enabled = config.Features.OVSBridge.Enabled
	in.Features.Virt.Enabled = config.Features.Virt.Enabled
	if engine.MetalLBWanted(config) {
		in.Ingress.Cilium.DedicatedIP = anyDedicatedIP
	}
	return in
}

// ConfigInputs implements ConfigReader: the pod network, for the pool of a
// new Installation.
func (h *CalicoHook) ConfigInputs(config k4allv1alpha1.ClusterConfigSpec) k4allv1alpha1.ClusterConfigSpec {
	var in k4allv1alpha1.ClusterConfigSpec
	in.Cluster.PodNetwork = config.Cluster.PodNetwork
	return in
}

// ConfigInputs implements ConfigReader: the dedicated ingress IPs, which of
// them the host's kube-vip announces, and who announces the others.
func (h *MetalLBHook) ConfigInputs(config k4allv1alpha1.ClusterConfigSpec) k4allv1alpha1.ClusterConfigSpec {
	var in k4allv1alpha1.ClusterConfigSpec
	in.Ingress = ingressAddresses(config.Ingress)
	in.Ingress.Cilium.DedicatedIP = config.Ingress.Cilium.DedicatedIP
	in.Cluster.HA.Type = config.Cluster.HA.Type
	in.Networking.LoadBalancer = config.Networking.LoadBalancer
	return in
}

// ConfigInputs implements ConfigReader: Traefik's settings, NGINX's where
// they stand for them (traefikConfig), and whether kube-vip runs.
func (h *TraefikHook) ConfigInputs(config k4allv1alpha1.ClusterConfigSpec) k4allv1alpha1.ClusterConfigSpec {
	var in k4allv1alpha1.ClusterConfigSpec
	in.Ingress.Traefik = config.Ingress.Traefik
	if in.Ingress.Traefik == nil {
		in.Ingress.Nginx = config.Ingress.Nginx
	}
	in.Cluster.HA.Type = config.Cluster.HA.Type
	return in
}

// ConfigInputs implements ConfigReader: NGINX's settings, and whether
// kube-vip runs.
func (h *IngressNginxHook) ConfigInputs(config k4allv1alpha1.ClusterConfigSpec) k4allv1alpha1.ClusterConfigSpec {
	var in k4allv1alpha1.ClusterConfigSpec
	in.Ingress.Nginx = config.Ingress.Nginx
	in.Cluster.HA.Type = config.Cluster.HA.Type
	return in
}

// ConfigInputs implements ConfigReader: the ingress addresses, for the
// dashboard's host, and which of the features with a console plugin
// (featurePlugins) are on.
func (h *HeadlampHook) ConfigInputs(config k4allv1alpha1.ClusterConfigSpec) k4allv1alpha1.ClusterConfigSpec {
	var in k4allv1alpha1.ClusterConfigSpec
	in.Ingress = ingressAddresses(config.Ingress)
	in.Features.Virt.Enabled = config.Features.Virt.Enabled
	if engine.FeatureEnabled(engine.FeatureRook, config) {
		in.Features.Rook = &k4allv1alpha1.RookConfig{Enabled: true}
	}
	if engine.FeatureEnabled(engine.FeatureVelero, config) {
		in.Features.Velero = &k4allv1alpha1.VeleroConfig{Enabled: true}
	}
	// Hosted clusters or the boot server: the same plugin.
	if engine.FeatureEnabled(engine.FeatureCloister, config) || engine.FeatureEnabled(engine.FeatureCloisterBootServer, config) {
		in.Features.Cloister = &k4allv1alpha1.CloisterConfig{Enabled: true}
	}
	if engine.FeatureEnabled(engine.FeatureGalleria, config) {
		in.Features.Galleria = &k4allv1alpha1.GalleriaConfig{Enabled: true}
	}
	return in
}

// ConfigInputs implements ConfigReader: the default StorageClass.
func (h *TopolvmHook) ConfigInputs(config k4allv1alpha1.ClusterConfigSpec) k4allv1alpha1.ClusterConfigSpec {
	return k4allv1alpha1.ClusterConfigSpec{Storage: config.Storage}
}

// ConfigInputs implements ConfigReader: KubeVirt's settings. The emulation is
// Sync's.
func (h *VirtHook) ConfigInputs(config k4allv1alpha1.ClusterConfigSpec) k4allv1alpha1.ClusterConfigSpec {
	var in k4allv1alpha1.ClusterConfigSpec
	in.Features.Virt.KubeVirt = config.Features.Virt.KubeVirt
	return in
}

// ConfigInputs implements ConfigReader: Rook's monitoring. The CephCluster
// and its pools are Sync's.
func (h *RookHook) ConfigInputs(config k4allv1alpha1.ClusterConfigSpec) k4allv1alpha1.ClusterConfigSpec {
	var in k4allv1alpha1.ClusterConfigSpec
	if rook := config.Features.Rook; rook != nil {
		in.Features.Rook = &k4allv1alpha1.RookConfig{Monitoring: rook.Monitoring}
	}
	return in
}

// ConfigInputs implements ConfigReader: Rook's CSI settings, and whether it
// has a filesystem.
func (h *CephCSIDriversHook) ConfigInputs(config k4allv1alpha1.ClusterConfigSpec) k4allv1alpha1.ClusterConfigSpec {
	var in k4allv1alpha1.ClusterConfigSpec
	if rook := config.Features.Rook; rook != nil {
		in.Features.Rook = &k4allv1alpha1.RookConfig{CSI: rook.CSI, Filesystem: rook.Filesystem}
	}
	return in
}

// ConfigInputs implements ConfigReader: Velero's settings, and whether
// virtualization is on, for the KubeVirt plugin.
func (h *VeleroHook) ConfigInputs(config k4allv1alpha1.ClusterConfigSpec) k4allv1alpha1.ClusterConfigSpec {
	var in k4allv1alpha1.ClusterConfigSpec
	in.Features.Velero = config.Features.Velero
	in.Features.Virt.Enabled = config.Features.Virt.Enabled
	return in
}

// ingressAddresses is ingress with only the dedicated IPs of Traefik and
// NGINX, each absent where it was: without ingress.traefik, NGINX's stand for
// Traefik's (traefikConfig).
func ingressAddresses(ingress k4allv1alpha1.IngressConfig) k4allv1alpha1.IngressConfig {
	var out k4allv1alpha1.IngressConfig
	if ingress.Traefik != nil {
		out.Traefik = &k4allv1alpha1.TraefikIngressConfig{DedicatedIP: ingress.Traefik.DedicatedIP}
	}
	if ingress.Nginx != nil {
		out.Nginx = &k4allv1alpha1.NginxIngressConfig{DedicatedIP: ingress.Nginx.DedicatedIP}
	}
	return out
}

// The hooks below read nothing of the ClusterConfig at an apply: at most
// their Sync does.

// ConfigInputs implements ConfigReader: nothing.
func (h *CDIHook) ConfigInputs(k4allv1alpha1.ClusterConfigSpec) (none k4allv1alpha1.ClusterConfigSpec) {
	return none
}

// ConfigInputs implements ConfigReader: nothing.
func (h *MultusHook) ConfigInputs(k4allv1alpha1.ClusterConfigSpec) (none k4allv1alpha1.ClusterConfigSpec) {
	return none
}

// ConfigInputs implements ConfigReader: nothing.
func (h *NMStateHook) ConfigInputs(k4allv1alpha1.ClusterConfigSpec) (none k4allv1alpha1.ClusterConfigSpec) {
	return none
}

// ConfigInputs implements ConfigReader: nothing.
func (h *KubevirtManagerHook) ConfigInputs(k4allv1alpha1.ClusterConfigSpec) (none k4allv1alpha1.ClusterConfigSpec) {
	return none
}

// ConfigInputs implements ConfigReader: nothing.
func (h *HangarNodeAgentHook) ConfigInputs(k4allv1alpha1.ClusterConfigSpec) (none k4allv1alpha1.ClusterConfigSpec) {
	return none
}

// ConfigInputs implements ConfigReader: nothing.
func (h *HangarGuestBridgeHook) ConfigInputs(k4allv1alpha1.ClusterConfigSpec) (none k4allv1alpha1.ClusterConfigSpec) {
	return none
}

// ConfigInputs implements ConfigReader: nothing.
func (h *SnapshotControllerHook) ConfigInputs(k4allv1alpha1.ClusterConfigSpec) (none k4allv1alpha1.ClusterConfigSpec) {
	return none
}

// ConfigInputs implements ConfigReader: nothing. The classes are Sync's.
func (h *NFSHook) ConfigInputs(k4allv1alpha1.ClusterConfigSpec) (none k4allv1alpha1.ClusterConfigSpec) {
	return none
}

// ConfigInputs implements ConfigReader: nothing, for Cloister's engine too.
func (h *CloisterHook) ConfigInputs(k4allv1alpha1.ClusterConfigSpec) (none k4allv1alpha1.ClusterConfigSpec) {
	return none
}

// ConfigInputs implements ConfigReader: nothing. The settings are Sync's.
func (h *MetadataHook) ConfigInputs(k4allv1alpha1.ClusterConfigSpec) (none k4allv1alpha1.ClusterConfigSpec) {
	return none
}

// ConfigInputs implements ConfigReader: whether hosted clusters are on, which
// decides what of the manifest is applied (AppliesObject).
func (h *CloisterBootHook) ConfigInputs(config k4allv1alpha1.ClusterConfigSpec) (in k4allv1alpha1.ClusterConfigSpec) {
	if engine.FeatureEnabled(engine.FeatureCloister, config) {
		in.Features.Cloister = &k4allv1alpha1.CloisterConfig{Enabled: true}
	}
	return in
}
