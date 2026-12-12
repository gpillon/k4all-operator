package readiness

import (
	"fmt"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// Builders of snapshot objects for the tests.

const testNS = "apps"

// yes is a label's value "true".
const yes = "true"

// Kinds the tests compare.
const (
	kindNode       = "Node"
	kindDeployment = "Deployment"
	kindVM         = "VirtualMachine"
)

func node(name, role string, mods ...func(*corev1.Node)) corev1.Node {
	n := corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{corev1.LabelHostname: name},
			Annotations: map[string]string{k4allv1alpha1.NodeTypeAnnotation: role}},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("8"), corev1.ResourceMemory: resource.MustParse("16Gi"),
				corev1.ResourcePods: resource.MustParse("110"),
			},
		},
	}
	for _, m := range mods {
		m(&n)
	}
	return n
}

func withLabel(k, v string) func(*corev1.Node) {
	return func(n *corev1.Node) { n.Labels[k] = v }
}

func withAllocatable(r corev1.ResourceName, q string) func(*corev1.Node) {
	return func(n *corev1.Node) { n.Status.Allocatable[r] = resource.MustParse(q) }
}

func notReady(n *corev1.Node) {
	n.Status.Conditions[0].Status = corev1.ConditionFalse
}

// three is a bootstrap and two workers.
func three(mods ...func(*corev1.Node)) []corev1.Node {
	return []corev1.Node{node("boot", "bootstrap", mods...), node("w1", "worker", mods...), node("w2", "worker", mods...)}
}

type podOpt func(*corev1.Pod)

func pod(name, nodeName string, opts ...podOpt) corev1.Pod {
	p := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: name, Labels: map[string]string{"app": name},
			CreationTimestamp: metav1.NewTime(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))},
		Spec: corev1.PodSpec{NodeName: nodeName, Containers: []corev1.Container{{Name: "c", Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("128Mi")}}}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	for _, o := range opts {
		o(&p)
	}
	return p
}

func ownedBy(apiVersion, kind, name string) podOpt {
	return func(p *corev1.Pod) {
		p.OwnerReferences = append(p.OwnerReferences, metav1.OwnerReference{APIVersion: apiVersion, Kind: kind, Name: name,
			Controller: ptr.To(true)})
	}
}

func withLabels(kv ...string) podOpt {
	return func(p *corev1.Pod) {
		for i := 0; i+1 < len(kv); i += 2 {
			p.Labels[kv[i]] = kv[i+1]
		}
	}
}

func requests(r corev1.ResourceName, q string) podOpt {
	return func(p *corev1.Pod) { p.Spec.Containers[0].Resources.Requests[r] = resource.MustParse(q) }
}

func nodeSelector(kv ...string) podOpt {
	return func(p *corev1.Pod) {
		if p.Spec.NodeSelector == nil {
			p.Spec.NodeSelector = map[string]string{}
		}
		for i := 0; i+1 < len(kv); i += 2 {
			p.Spec.NodeSelector[kv[i]] = kv[i+1]
		}
	}
}

func claim(name string) podOpt {
	return func(p *corev1.Pod) {
		p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: name}}})
	}
}

func notRunning(p *corev1.Pod) { p.Status.Phase = corev1.PodPending }

func failed(p *corev1.Pod) { p.Status.Phase = corev1.PodFailed }

func unready(p *corev1.Pod) { p.Status.Conditions[0].Status = corev1.ConditionFalse }

// terminating is a pod being deleted, still running for its grace period.
func terminating(p *corev1.Pod) {
	p.DeletionTimestamp = ptr.To(metav1.NewTime(time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)))
}

func graceSeconds(s int64) podOpt {
	return func(p *corev1.Pod) { p.Spec.TerminationGracePeriodSeconds = ptr.To(s) }
}

// deployment is a Deployment, its ReplicaSet and replicas pods on nodes.
func deployment(s *Snapshot, name string, nodes ...string) []string {
	s.Deployments = append(s.Deployments, appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: name},
		Spec: appsv1.DeploymentSpec{Replicas: ptr.To(int32(len(nodes)))}})
	rs := name + "-5d9c8"
	s.ReplicaSets = append(s.ReplicaSets, appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: rs,
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "Deployment", Name: name, Controller: ptr.To(true)}}}})
	names := make([]string, 0, len(nodes))
	for i, n := range nodes {
		pn := fmt.Sprintf("%s-%d", rs, i)
		s.Pods = append(s.Pods, pod(pn, n, ownedBy("apps/v1", "ReplicaSet", rs), withLabels("app", name)))
		names = append(names, pn)
	}
	return names
}

// pdb is a budget on the pods labelled app=app, with its status.
func pdb(name, app string, allowed, healthy, expected, desired int32) policyv1.PodDisruptionBudget {
	return policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: name, Generation: 1},
		Spec: policyv1.PodDisruptionBudgetSpec{MinAvailable: ptr.To(intstr.FromInt32(desired)),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": app}}},
		Status: policyv1.PodDisruptionBudgetStatus{ObservedGeneration: 1, DisruptionsAllowed: allowed,
			CurrentHealthy: healthy, ExpectedPods: expected, DesiredHealthy: desired},
	}
}

// boundClaim is a bound PVC and its PV whose node affinity requires key in
// values.
func boundClaim(s *Snapshot, name, class, driver, key string, values ...string) {
	pv := corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv-" + name},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: driver, VolumeHandle: name}},
			NodeAffinity: &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchExpressions: []corev1.NodeSelectorRequirement{{Key: key, Operator: corev1.NodeSelectorOpIn, Values: values}}}}}},
		}}
	if key == "" {
		pv.Spec.NodeAffinity = nil
	}
	s.PVs = append(s.PVs, pv)
	s.PVCs = append(s.PVCs, corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: name},
		Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: ptr.To(class), VolumeName: "pv-" + name,
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}}})
}

// vmOpts change a VM's VMI.
type vmOpt func(vmi map[string]any)

// vm is a VirtualMachine, its VMI and its launcher pod on nodeName.
func vm(s *Snapshot, name, nodeName string, opts ...vmOpt) *corev1.Pod {
	vmObj := unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachine",
		"metadata": map[string]any{"namespace": testNS, "name": name},
		"spec":     map[string]any{"runStrategy": "Always"},
	}}
	vmi := map[string]any{
		"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachineInstance",
		"metadata": map[string]any{"namespace": testNS, "name": name, "ownerReferences": []any{map[string]any{
			"apiVersion": "kubevirt.io/v1", "kind": "VirtualMachine", "name": name, "uid": "u-" + name, "controller": true}}},
		"spec":   map[string]any{"domain": map[string]any{"cpu": map[string]any{"model": "host-model"}}},
		"status": map[string]any{"nodeName": nodeName, "conditions": []any{map[string]any{"type": "LiveMigratable", "status": "True"}}},
	}
	for _, o := range opts {
		o(vmi)
	}
	s.VMs = append(s.VMs, vmObj)
	s.VMIs = append(s.VMIs, unstructured.Unstructured{Object: vmi})
	launcher := pod("virt-launcher-"+name+"-abcde", nodeName, ownedBy("kubevirt.io/v1", "VirtualMachineInstance", name),
		withLabels("kubevirt.io", "virt-launcher", "vm.kubevirt.io/name", name), nodeSelector("kubevirt.io/schedulable", yes),
		requests(corev1.ResourceMemory, "1Gi"))
	s.Pods = append(s.Pods, launcher)
	return &s.Pods[len(s.Pods)-1]
}

func strategy(st string) vmOpt {
	return func(vmi map[string]any) { vmi["spec"].(map[string]any)["evictionStrategy"] = st }
}

func notMigratable(reason string) vmOpt {
	return func(vmi map[string]any) {
		vmi["status"].(map[string]any)["conditions"] = []any{map[string]any{"type": "LiveMigratable", "status": "False",
			"reason": reason, "message": "cannot migrate"}}
	}
}

func clipboardHook(vmi map[string]any) {
	md := vmi["metadata"].(map[string]any)
	md["annotations"] = map[string]any{hookSidecarsAnnotation: `[{"args":["--version","v1alpha2"],"image":"quay.io/kubevirt/sidecar-shim:v1.6.0",` +
		`"configMap":{"name":"hangar-clipboard-hook","key":"onDefineDomain.sh","hookPath":"/usr/bin/onDefineDomain"}}]`}
}

func schedulable(n *corev1.Node) { n.Labels["kubevirt.io/schedulable"] = yes }

// evaluate runs the built-in rules on s.
func evaluate(t *testing.T, s *Snapshot, o Options) *Result {
	t.Helper()
	rs, err := Builtin()
	if err != nil {
		t.Fatalf("built-in rules: %v", err)
	}
	if o.Release == "" {
		o.Release = "v2.7.2"
	}
	return Evaluate(s, rs, o)
}

// kinds counts a node's findings by severity and kind ("Blocks/PDBNeverAllows").
func kinds(n *NodeResult) map[string]int {
	out := map[string]int{}
	if n == nil {
		return out
	}
	for _, f := range n.Findings {
		out[string(f.Severity)+"/"+f.Kind] += int(max(f.Count, 1))
	}
	return out
}

func findingOf(n *NodeResult, kind string) *Finding {
	if n == nil {
		return nil
	}
	for i := range n.Findings {
		if n.Findings[i].Kind == kind {
			return &n.Findings[i]
		}
	}
	return nil
}
