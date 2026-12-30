package readiness

import (
	"encoding/json"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
)

// KubeVirt's eviction strategies. Without one on the VMI or in the KubeVirt
// resource, a VMI's is None.
const (
	strategyNone        = "None"
	strategyLiveMigrate = "LiveMigrate"
	strategyIfPossible  = "LiveMigrateIfPossible"
	strategyExternal    = "External"
)

// VM run strategies that start the VM again after the drain shut it down.
const (
	runAlways         = "Always"
	runRerunOnFailure = "RerunOnFailure"
	runHalted         = "Halted"
)

// The node labels KubeVirt's node labeller sets, and the launcher's node
// selectors (kubevirt.io/api core/v1 types.go). A host-model VMI migrates to
// a node with the source node's host model in cpu-model-migration and its
// required features in cpu-feature (virt-controller's
// prepareNodeSelectorForHostCpuModel).
const (
	hostModelCPULabel      = "host-model-cpu.node.kubevirt.io/"
	hostModelFeatureLabel  = "host-model-required-features.node.kubevirt.io/"
	migrationCPUModelLabel = "cpu-model-migration.node.kubevirt.io/"
	cpuFeatureLabel        = "cpu-feature.node.kubevirt.io/"
	cpuVendorLabel         = "cpu-vendor.node.kubevirt.io/"
	cpuModeHostModel       = "host-model"
)

// Hangar's clipboard sharing is a KubeVirt hook sidecar that runs this
// ConfigMap's script. QEMU refuses to migrate the qemu-vdagent port it adds
// (kalik1/hangar#1); a VM keeps the hook until its next power cycle.
const (
	hookSidecarsAnnotation = "hooks.kubevirt.io/hookSidecars"
	clipboardHookConfigMap = "hangar-clipboard-hook"
)

// vmInfo is what the check needs of the VM a launcher pod runs.
type vmInfo struct {
	vmi *unstructured.Unstructured
	// nil: a VMI no VirtualMachine owns.
	vm *unstructured.Unstructured
	// The VirtualMachine, else the VMI.
	key            objKey
	strategy       string
	liveMigratable bool
	// The LiveMigratable condition's reason and message, when False.
	reason      string
	clipboard   bool
	sidecars    []any
	hostDevices []string
	cpuModel    string
	cpuFeatures []string
	runStrategy string
	grace       int64
}

// restarts tells whether the VM starts again after a shutdown.
func (v *vmInfo) restarts() bool {
	return v.vm != nil && (v.runStrategy == runAlways || v.runStrategy == runRerunOnFailure)
}

// lost tells whether the VM is gone for good once it shuts down, as a pod that
// declares no controller is: no controller makes its VMI again. One that has
// ended, or that somebody deletes, is not k4all's to keep.
func (v *vmInfo) lost() bool {
	phase, _, _ := unstructured.NestedString(v.vmi.Object, "status", "phase")
	return metav1.GetControllerOfNoCopy(v.vmi) == nil && v.vmi.GetDeletionTimestamp() == nil &&
		phase != string(corev1.PodSucceeded) && phase != string(corev1.PodFailed)
}

// about says in f, a finding about the VM, which object an Accept of it is
// for, when the VM would be lost.
func (v *vmInfo) about(f Finding) Finding {
	if v.lost() {
		f.UID, f.Created = v.vmi.GetUID(), v.vmi.GetCreationTimestamp().Time
	}
	return f
}

// launches is the VMI a virt-launcher pod runs; nil for any other pod.
func (st *state) launches(p *simPod) *unstructured.Unstructured {
	ref := metav1.GetControllerOf(p.pod)
	if ref == nil || ref.Kind != "VirtualMachineInstance" {
		return nil
	}
	return st.vmis[p.pod.Namespace+"/"+ref.Name]
}

func (st *state) newVMInfo(vmi *unstructured.Unstructured) *vmInfo {
	v := &vmInfo{vmi: vmi, key: keyOf(vmi.GetAPIVersion(), vmi.GetKind(), vmi.GetNamespace(), vmi.GetName())}
	if ref := metav1.GetControllerOfNoCopy(vmi); ref != nil && ref.Kind == "VirtualMachine" {
		if vm := st.vms[vmi.GetNamespace()+"/"+ref.Name]; vm != nil {
			v.vm = vm
			v.key = keyOf(vm.GetAPIVersion(), vm.GetKind(), vm.GetNamespace(), vm.GetName())
		}
	}
	v.strategy, _, _ = unstructured.NestedString(vmi.Object, "spec", "evictionStrategy")
	if v.strategy == "" && st.kubevirt != nil {
		v.strategy, _, _ = unstructured.NestedString(st.kubevirt, "spec", "configuration", "evictionStrategy")
	}
	if v.strategy == "" {
		v.strategy = strategyNone
	}
	conditions, _, _ := unstructured.NestedSlice(vmi.Object, "status", "conditions")
	for _, c := range conditions {
		m, _ := c.(map[string]any)
		if m["type"] != "LiveMigratable" {
			continue
		}
		v.liveMigratable = m["status"] == "True"
		if !v.liveMigratable {
			reason, _ := m["reason"].(string)
			msg, _ := m["message"].(string)
			v.reason = strings.TrimSpace(reason + ": " + msg)
			v.reason = strings.TrimSuffix(strings.TrimPrefix(v.reason, ": "), ":")
		}
	}
	if raw := vmi.GetAnnotations()[hookSidecarsAnnotation]; raw != "" {
		var sidecars []any
		if json.Unmarshal([]byte(raw), &sidecars) == nil {
			v.sidecars = sidecars
			for _, s := range sidecars {
				sm, _ := s.(map[string]any)
				cm, _ := sm["configMap"].(map[string]any)
				if cm["name"] == clipboardHookConfigMap {
					v.clipboard = true
				}
			}
		}
	}
	for _, path := range [][]string{{"spec", "domain", "devices", "hostDevices"}, {"spec", "domain", "devices", "gpus"}} {
		devices, _, _ := unstructured.NestedSlice(vmi.Object, path...)
		for _, d := range devices {
			dm, _ := d.(map[string]any)
			if name, _ := dm["deviceName"].(string); name != "" {
				v.hostDevices = append(v.hostDevices, name)
			}
		}
	}
	v.cpuModel, _, _ = unstructured.NestedString(vmi.Object, "spec", "domain", "cpu", "model")
	if v.cpuModel == "" && st.kubevirt != nil {
		v.cpuModel, _, _ = unstructured.NestedString(st.kubevirt, "spec", "configuration", "cpuModel")
	}
	if v.cpuModel == "" {
		v.cpuModel = cpuModeHostModel
	}
	features, _, _ := unstructured.NestedSlice(vmi.Object, "spec", "domain", "cpu", "features")
	for _, f := range features {
		fm, _ := f.(map[string]any)
		if name, _ := fm["name"].(string); name != "" {
			v.cpuFeatures = append(v.cpuFeatures, name)
		}
	}
	v.grace = 30
	if g, ok, _ := unstructured.NestedInt64(vmi.Object, "spec", "terminationGracePeriodSeconds"); ok {
		v.grace = g
	}
	if v.vm != nil {
		v.runStrategy, _, _ = unstructured.NestedString(v.vm.Object, "spec", "runStrategy")
		if v.runStrategy == "" {
			running, _, _ := unstructured.NestedBool(v.vm.Object, "spec", "running")
			v.runStrategy = runHalted
			if running {
				v.runStrategy = runAlways
			}
		}
	}
	return v
}

// withNodeSelector is p with its node selector changed by edit: a copy for
// placement, the same pod for the filters' counts.
func withNodeSelector(p *simPod, edit func(map[string]string)) *simPod {
	pod := p.pod.DeepCopy()
	if pod.Spec.NodeSelector == nil {
		pod.Spec.NodeSelector = map[string]string{}
	}
	edit(pod.Spec.NodeSelector)
	c := *p
	c.pod = pod
	c.affinity = nodeAffinity{required: nodeaffinity.GetRequiredNodeAffinity(pod)}
	return &c
}

// migrationTargets are the nodes p's VM could live-migrate to now, best
// first: the launcher's filters, and for a host-model CPU the source node's
// model and required features.
func (st *state) migrationTargets(p *simPod) []string {
	target := p
	if p.vm.cpuModel == cpuModeHostModel {
		migrated := false
		for k := range p.pod.Spec.NodeSelector {
			if strings.HasPrefix(k, migrationCPUModelLabel) {
				migrated = true
			}
		}
		if !migrated {
			source := st.nodes[p.node]
			extra := map[string]string{}
			found := false
			for k, val := range source.Labels {
				if model, ok := strings.CutPrefix(k, hostModelCPULabel); ok {
					extra[migrationCPUModelLabel+model] = val
					found = true
				}
				if feature, ok := strings.CutPrefix(k, hostModelFeatureLabel); ok {
					extra[cpuFeatureLabel+feature] = val
				}
			}
			if !found {
				// KubeVirt cannot tell the host model: it refuses the migration.
				return nil
			}
			target = withNodeSelector(p, func(sel map[string]string) {
				for k, val := range extra {
					sel[k] = val
				}
			})
		}
	}
	return st.targets(target, p.node)
}

// restartTargets are the nodes where p's VM, shut down, would start again:
// the launcher's filters without the CPU selectors of a migration.
func (st *state) restartTargets(p *simPod) []string {
	keep := map[string]bool{}
	for _, f := range p.vm.cpuFeatures {
		keep[cpuFeatureLabel+f] = true
	}
	fresh := withNodeSelector(p, func(sel map[string]string) {
		for k := range sel {
			if strings.HasPrefix(k, migrationCPUModelLabel) || (strings.HasPrefix(k, cpuFeatureLabel) && !keep[k]) {
				delete(sel, k)
			}
		}
	})
	return st.targets(fresh, p.node)
}

// cpuVendor is the CPU vendor KubeVirt labels node with; empty when none.
func cpuVendor(n *corev1.Node) string {
	var vendors []string
	for k, v := range n.Labels {
		if vendor, ok := strings.CutPrefix(k, cpuVendorLabel); ok && v == "true" {
			vendors = append(vendors, vendor)
		}
	}
	sort.Strings(vendors)
	return strings.Join(vendors, ",")
}
