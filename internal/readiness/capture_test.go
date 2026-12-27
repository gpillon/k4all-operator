package readiness

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/yaml"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/operatorscheme"
)

// TestCaptureFixture takes a golden fixture from the cluster of $KUBECONFIG,
// sanitized, and writes it to the file $K4ALL_READINESS_CAPTURE. It runs
// only when that variable is set: never in CI. Take it from a test cluster,
// never from a production one, and read the file before committing it.
func TestCaptureFixture(t *testing.T) {
	out := os.Getenv("K4ALL_READINESS_CAPTURE")
	if out == "" {
		t.Skip("K4ALL_READINESS_CAPTURE is not set")
	}
	cfg, err := config.GetConfig()
	if err != nil {
		t.Fatal(err)
	}
	c, err := client.New(cfg, client.Options{Scheme: operatorscheme.New()})
	if err != nil {
		t.Fatal(err)
	}
	s, err := Collect(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	b, err := sanitize(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, b, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote %s: %d nodes, %d pods, %d VMIs", out, len(s.Nodes), len(s.Pods), len(s.VMIs))
}

// keptNamespaces are namespaces whose names say nothing about a cluster.
var keptNamespaces = map[string]bool{
	"default": true, "kube-system": true, "kube-public": true, "kube-node-lease": true, "local-path-storage": true,
	"cnpg-system": true, "kubevirt": true, "rook-ceph": true, "k4all-system": true, "cdi": true, "topolvm-system": true,
}

var (
	ipv4Pattern = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	ipv6Pattern = regexp.MustCompile(`\b[0-9a-fA-F]{1,4}(?::[0-9a-fA-F]{1,4}){7}\b|[0-9a-fA-F]{0,4}(?::[0-9a-fA-F]{1,4})*::(?:[0-9a-fA-F]{1,4}(?::[0-9a-fA-F]{1,4})*)?`)
	macPattern  = regexp.MustCompile(`\b(?:[0-9a-fA-F]{2}:){5}[0-9a-fA-F]{2}\b`)
	uidPattern  = regexp.MustCompile(`\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
)

// sanitize writes the snapshot as a YAML List with what the check does not
// read left out, and nothing that names the cluster: nodes, namespaces and
// VMs renamed, addresses, UIDs, tokens, environments and cloud-init data
// removed.
func sanitize(s *Snapshot) ([]byte, error) {
	items, err := snapshotObjects(s)
	if err != nil {
		return nil, err
	}
	renames := renamesOf(s)
	referenced := referencedLabels(s)
	uids := map[string]string{}
	ips := map[string]string{}
	var out []any
	for _, u := range items {
		trim(u, referenced)
		v := rewrite(u.Object, func(str string) string {
			str = uidPattern.ReplaceAllStringFunc(str, func(m string) string {
				if _, ok := uids[m]; !ok {
					uids[m] = fmt.Sprintf("00000000-0000-4000-8000-%012d", len(uids)+1)
				}
				return uids[m]
			})
			str = macPattern.ReplaceAllString(str, "02:00:00:00:00:00")
			str = ipv4Pattern.ReplaceAllStringFunc(str, func(m string) string {
				if _, ok := ips[m]; !ok {
					ips[m] = fmt.Sprintf("192.0.2.%d", len(ips)%250+1)
				}
				return ips[m]
			})
			str = ipv6Pattern.ReplaceAllString(str, "2001:db8::1")
			return renames.Replace(str)
		})
		out = append(out, v)
	}
	sort.SliceStable(out, func(i, j int) bool { return itemKey(out[i]) < itemKey(out[j]) })
	b, err := yaml.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": out})
	if err != nil {
		return nil, err
	}
	return append([]byte(fixtureHeader), b...), nil
}

const fixtureHeader = `# A golden fixture of the readiness check (golden_test.go): a snapshot of a
# test cluster, taken by Collect and sanitized by TestCaptureFixture
# (capture_test.go). Nodes, namespaces and VMs are renamed; addresses, UIDs,
# environments, cloud-init data and what the check does not read are left
# out. When it is taken again, the expected table in golden_test.go follows
# the new snapshot.
`

func itemKey(v any) string {
	u := unstructured.Unstructured{Object: v.(map[string]any)}
	return u.GetKind() + "/" + u.GetNamespace() + "/" + u.GetName()
}

// renamesOf maps the names that say something about the cluster to neutral
// ones: nodes by upgrade order (node-a, node-b...), namespaces (ns-a...)
// and VMs (vm-01...).
func renamesOf(s *Snapshot) *renamer {
	st := newState(s, "")
	c := &checker{st: st, done: map[string]bool{}}
	order := c.order()
	pairs := make([]string, 0, 2*(len(order)+len(s.Pods)+len(s.VMIs)))
	for i, n := range order {
		pairs = append(pairs, n, fmt.Sprintf("node-%c", 'a'+i))
	}
	var namespaces []string
	seen := map[string]bool{}
	for _, p := range s.Pods {
		if !keptNamespaces[p.Namespace] && !seen[p.Namespace] {
			seen[p.Namespace] = true
			namespaces = append(namespaces, p.Namespace)
		}
	}
	sort.Strings(namespaces)
	for i, ns := range namespaces {
		pairs = append(pairs, ns, fmt.Sprintf("ns-%c", 'a'+i))
	}
	vms := make([]string, 0, len(s.VMIs))
	for _, v := range s.VMIs {
		vms = append(vms, v.GetName())
	}
	sort.Strings(vms)
	for i, v := range vms {
		pairs = append(pairs, v, fmt.Sprintf("vm-%02d", i+1))
	}
	return newRenamer(pairs)
}

// renamer replaces whole names: an occurrence counts only between
// characters that are no lower-case letter or digit, so a namespace "db"
// stays in a hash like 5ccdb6dc89 and a VM "ha" in the word phase.
type renamer struct {
	from, to []string
}

func newRenamer(pairs []string) *renamer {
	r := &renamer{}
	idx := make([]int, 0, len(pairs)/2)
	for i := 0; i+1 < len(pairs); i += 2 {
		idx = append(idx, i)
	}
	// Longest first, so a name inside a longer one does not cut it.
	sort.SliceStable(idx, func(a, b int) bool { return len(pairs[idx[a]]) > len(pairs[idx[b]]) })
	for _, i := range idx {
		r.from = append(r.from, pairs[i])
		r.to = append(r.to, pairs[i+1])
	}
	return r
}

func nameChar(b byte) bool { return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') }

// Replace renames every whole name in s.
func (r *renamer) Replace(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		replaced := false
		if i == 0 || !nameChar(s[i-1]) {
			for k, from := range r.from {
				end := i + len(from)
				if strings.HasPrefix(s[i:], from) && (end == len(s) || !nameChar(s[end])) {
					b.WriteString(r.to[k])
					i = end
					replaced = true
					break
				}
			}
		}
		if !replaced {
			b.WriteByte(s[i])
			i++
		}
	}
	return b.String()
}

// rewrite applies f to every string of v, map keys too, keys in order so
// that f numbers what it replaces the same way each time.
func rewrite(v any, f func(string) string) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for _, k := range sortedKeys(x) {
			out[f(k)] = rewrite(x[k], f)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i := range x {
			out[i] = rewrite(x[i], f)
		}
		return out
	case string:
		return f(x)
	}
	return v
}

// trim leaves out what the check does not read and what can hold secrets
// or addresses.
func trim(u *unstructured.Unstructured, referenced map[string]bool) {
	obj := u.Object
	for _, f := range []string{"managedFields", "resourceVersion", "selfLink", "generateName"} {
		unstructured.RemoveNestedField(obj, "metadata", f)
	}
	ann := u.GetAnnotations()
	for k := range ann {
		if k == corev1.LastAppliedConfigAnnotation || strings.Contains(k, "token") || strings.Contains(k, "secret") {
			delete(ann, k)
		}
	}
	switch u.GetKind() {
	case kindNode:
		kept := map[string]string{}
		for k, v := range ann {
			if strings.HasPrefix(k, "k4all.magesgate.com/") {
				kept[k] = v
			}
		}
		ann = kept
		u.SetLabels(nodeLabels(u.GetLabels(), referenced))
		keepOnly(obj, []string{"spec"}, "taints", "unschedulable")
		keepOnly(obj, []string{"status"}, "conditions", "allocatable", "capacity")
	case "Pod":
		kept := map[string]string{}
		if v, ok := ann[corev1.MirrorPodAnnotationKey]; ok {
			kept[corev1.MirrorPodAnnotationKey] = v
		}
		ann = kept
		keepOnly(obj, []string{"status"}, "phase", "conditions", "qosClass")
		keepItems(obj, []string{"status", "conditions"}, func(m map[string]any) bool { return m["type"] == "Ready" })
		keepItems(obj, []string{"spec", "volumes"}, func(m map[string]any) bool {
			return m["emptyDir"] != nil || m["persistentVolumeClaim"] != nil || m["ephemeral"] != nil
		})
		trimContainers(obj, "spec", "containers")
		trimContainers(obj, "spec", "initContainers")
	case kindDeployment, "StatefulSet", "DaemonSet", "ReplicaSet":
		ann = nil
		unstructured.RemoveNestedField(obj, "spec", "template")
		keepOnly(obj, []string{"status"}, "replicas", "readyReplicas", "availableReplicas", "observedGeneration")
	case "KubeVirt":
		ann = nil
		keepOnly(obj, []string{"spec"}, "configuration")
		unstructured.RemoveNestedField(obj, "status")
	case kindVM:
		trimVolumes(obj, "spec", "template", "spec", "volumes")
		keepOnly(obj, []string{"status"}, "printableStatus", "ready", "created", "runStrategy")
	case "VirtualMachineInstance":
		trimVolumes(obj, "spec", "volumes")
		keepOnly(obj, []string{"status"}, "phase", "nodeName", "conditions", "evacuationNodeName", "migrationMethod")
	case "Cluster":
		keepOnly(obj, []string{"status"}, "instances", "readyInstances", "phase", "currentPrimary", "targetPrimary")
	}
	u.SetAnnotations(ann)
	if len(ann) == 0 {
		unstructured.RemoveNestedField(obj, "metadata", "annotations")
	}
}

// referencedLabels are the node label keys the pods' node selectors and
// required node affinity name.
func referencedLabels(s *Snapshot) map[string]bool {
	out := map[string]bool{}
	for _, p := range s.Pods {
		for k := range p.Spec.NodeSelector {
			out[k] = true
		}
		if a := p.Spec.Affinity; a != nil && a.NodeAffinity != nil && a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution != nil {
			for _, term := range a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
				for _, e := range term.MatchExpressions {
					out[e.Key] = true
				}
			}
		}
	}
	return out
}

// nodeLabels are the labels of a node without KubeVirt's CPU labels the
// check does not read: it keeps those a pod selects on, the host model, its
// migration label and its required features.
func nodeLabels(in map[string]string, referenced map[string]bool) map[string]string {
	need := map[string]bool{}
	for k := range referenced {
		need[k] = true
	}
	for k := range in {
		if model, ok := strings.CutPrefix(k, hostModelCPULabel); ok {
			need[migrationCPUModelLabel+model] = true
		}
		if f, ok := strings.CutPrefix(k, hostModelFeatureLabel); ok {
			need[cpuFeatureLabel+f] = true
		}
	}
	out := map[string]string{}
	for k, v := range in {
		drop := false
		for _, p := range []string{cpuFeatureLabel, "cpu-model.node.kubevirt.io/", migrationCPUModelLabel, "hyperv.node.kubevirt.io/",
			"machine-type.node.kubevirt.io/", "cpu-timer.node.kubevirt.io/", "scheduling.node.kubevirt.io/"} {
			if strings.HasPrefix(k, p) {
				drop = true
			}
		}
		if !drop || need[k] {
			out[k] = v
		}
	}
	return out
}

// keepItems keeps the items of the list at path that keep says.
func keepItems(obj map[string]any, path []string, keep func(map[string]any) bool) {
	list, ok, _ := unstructured.NestedSlice(obj, path...)
	if !ok {
		return
	}
	out := []any{}
	for _, item := range list {
		if m, ok := item.(map[string]any); ok && keep(m) {
			out = append(out, m)
		}
	}
	_ = unstructured.SetNestedSlice(obj, out, path...)
}

// keepOnly keeps only the named fields of the object at path.
func keepOnly(obj map[string]any, path []string, fields ...string) {
	m, ok, _ := unstructured.NestedMap(obj, path...)
	if !ok {
		return
	}
	kept := map[string]any{}
	for _, f := range fields {
		if v, ok := m[f]; ok {
			kept[f] = v
		}
	}
	_ = unstructured.SetNestedMap(obj, kept, path...)
}

// trimContainers keeps of each container its name, image, requests and ports.
func trimContainers(obj map[string]any, path ...string) {
	list, ok, _ := unstructured.NestedSlice(obj, path...)
	if !ok {
		return
	}
	for i, c := range list {
		m, _ := c.(map[string]any)
		kept := map[string]any{}
		for _, k := range []string{"name", "image", "resources", "ports", "restartPolicy"} {
			if v, ok := m[k]; ok {
				kept[k] = v
			}
		}
		list[i] = kept
	}
	_ = unstructured.SetNestedSlice(obj, list, path...)
}

// trimVolumes removes cloud-init data, which can hold passwords and keys.
func trimVolumes(obj map[string]any, path ...string) {
	list, ok, _ := unstructured.NestedSlice(obj, path...)
	if !ok {
		return
	}
	for i, v := range list {
		m, _ := v.(map[string]any)
		for _, k := range []string{"cloudInitNoCloud", "cloudInitConfigDrive", "sysprep"} {
			if _, ok := m[k]; ok {
				m[k] = map[string]any{}
			}
		}
		list[i] = m
	}
	_ = unstructured.SetNestedSlice(obj, list, path...)
}

// snapshotObjects are the snapshot's objects, as unstructured ones with
// their kinds.
func snapshotObjects(s *Snapshot) ([]*unstructured.Unstructured, error) {
	var out []*unstructured.Unstructured
	add := func(apiVersion, kind string, obj any) error {
		m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
		if err != nil {
			return err
		}
		u := &unstructured.Unstructured{Object: m}
		u.SetAPIVersion(apiVersion)
		u.SetKind(kind)
		out = append(out, u)
		return nil
	}
	var err error
	each := func(apiVersion, kind string, n int, at func(int) any) {
		for i := 0; i < n && err == nil; i++ {
			err = add(apiVersion, kind, at(i))
		}
	}
	each("v1", "Node", len(s.Nodes), func(i int) any { return &s.Nodes[i] })
	each("v1", "Pod", len(s.Pods), func(i int) any { return &s.Pods[i] })
	each("v1", "PersistentVolumeClaim", len(s.PVCs), func(i int) any { return &s.PVCs[i] })
	each("v1", "PersistentVolume", len(s.PVs), func(i int) any { return &s.PVs[i] })
	each("policy/v1", "PodDisruptionBudget", len(s.PDBs), func(i int) any { return &s.PDBs[i] })
	each("storage.k8s.io/v1", "StorageClass", len(s.StorageClasses), func(i int) any { return &s.StorageClasses[i] })
	each("apps/v1", "ReplicaSet", len(s.ReplicaSets), func(i int) any { return &s.ReplicaSets[i] })
	each("apps/v1", "Deployment", len(s.Deployments), func(i int) any { return &s.Deployments[i] })
	each("apps/v1", "StatefulSet", len(s.StatefulSets), func(i int) any { return &s.StatefulSets[i] })
	each("apps/v1", "DaemonSet", len(s.DaemonSets), func(i int) any { return &s.DaemonSets[i] })
	each("autoscaling/v2", "HorizontalPodAutoscaler", len(s.HPAs), func(i int) any { return &s.HPAs[i] })
	if err != nil {
		return nil, err
	}
	for _, list := range [][]unstructured.Unstructured{s.VMIs, s.VMs, s.KubeVirts, s.CephClusters, s.CephBlockPools, s.CephPoolOwners, s.CNPGClusters} {
		for i := range list {
			out = append(out, list[i].DeepCopy())
		}
	}
	if s.RookSeeds != nil {
		if err := add("v1", "ConfigMap", s.RookSeeds); err != nil {
			return nil, err
		}
	}
	if s.ClusterConfig != nil {
		if err := add(k4allv1alpha1.GroupVersion.String(), "ClusterConfig", s.ClusterConfig); err != nil {
			return nil, err
		}
	}
	return out, nil
}
