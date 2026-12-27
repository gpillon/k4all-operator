package readiness

import (
	"fmt"
	"io"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The kinds of other operators the check reads, as unstructured objects: a
// kind whose CRD is not installed counts as none there.
var (
	VirtualMachineInstanceGVK = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachineInstance"}
	VirtualMachineGVK         = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachine"}
	KubeVirtGVK               = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "KubeVirt"}
	CephClusterGVK            = schema.GroupVersionKind{Group: "ceph.rook.io", Version: "v1", Kind: "CephCluster"}
	CephBlockPoolGVK          = schema.GroupVersionKind{Group: "ceph.rook.io", Version: "v1", Kind: "CephBlockPool"}
	CephFilesystemGVK         = schema.GroupVersionKind{Group: "ceph.rook.io", Version: "v1", Kind: "CephFilesystem"}
	CephObjectStoreGVK        = schema.GroupVersionKind{Group: "ceph.rook.io", Version: "v1", Kind: "CephObjectStore"}
	CephObjectZoneGVK         = schema.GroupVersionKind{Group: "ceph.rook.io", Version: "v1", Kind: "CephObjectZone"}
	CNPGClusterGVK            = schema.GroupVersionKind{Group: "postgresql.cnpg.io", Version: "v1", Kind: "Cluster"}
)

// RookSeedRecord is the ConfigMap where k4all's Rook hook records the
// objects it created ("cephcluster.<name>": "created <time>") or found.
var RookSeedRecord = struct{ Namespace, Name string }{"rook-ceph", "k4all-rook-seeds"}

// Snapshot is the cluster as the check sees it. Every list may be empty.
type Snapshot struct {
	Nodes          []corev1.Node
	Pods           []corev1.Pod
	PDBs           []policyv1.PodDisruptionBudget
	PVCs           []corev1.PersistentVolumeClaim
	PVs            []corev1.PersistentVolume
	StorageClasses []storagev1.StorageClass
	ReplicaSets    []appsv1.ReplicaSet
	Deployments    []appsv1.Deployment
	StatefulSets   []appsv1.StatefulSet
	DaemonSets     []appsv1.DaemonSet
	HPAs           []autoscalingv2.HorizontalPodAutoscaler

	VMIs           []unstructured.Unstructured
	VMs            []unstructured.Unstructured
	KubeVirts      []unstructured.Unstructured
	CephClusters   []unstructured.Unstructured
	CephBlockPools []unstructured.Unstructured
	// CephPoolOwners are the other Rook objects that make pools:
	// CephFilesystems, CephObjectStores and CephObjectZones.
	CephPoolOwners []unstructured.Unstructured
	CNPGClusters   []unstructured.Unstructured

	// The Rook hook's seed record; nil when there is none.
	RookSeeds *corev1.ConfigMap
	// The cluster's ClusterConfig (the first by name); nil when there is
	// none. Read for the remediation modes and features.rook.smallCluster.
	ClusterConfig *k4allv1alpha1.ClusterConfig

	// Answers to dry-run evictions, by pod (namespace/name), when the
	// drain sent them. They are the facts' evictionDryRun.
	DryRuns map[string]DryRunAnswer
}

// DryRunAnswer is the API server's answer to a dry-run eviction of a pod.
type DryRunAnswer struct {
	// HTTP status: 201 (or 200) allowed, 429 refused by a budget, anything
	// else a denial (a webhook's, for example).
	Code int32
	// The refusal's message; empty when allowed.
	Message string
}

// Allowed tells whether the eviction would go through now.
func (a DryRunAnswer) Allowed() bool { return a.Code >= 200 && a.Code < 300 }

// LoadSnapshot reads a Snapshot from YAML or JSON: objects, or Lists of
// objects (kubectl get -o yaml), separated by "---". An object of a kind the
// check does not read is an error, so a fixture cannot hold what the check
// ignores without saying so.
func LoadSnapshot(r io.Reader) (*Snapshot, error) {
	s := &Snapshot{}
	decoder := utilyaml.NewYAMLOrJSONDecoder(r, 4096)
	for {
		u := &unstructured.Unstructured{}
		if err := decoder.Decode(&u.Object); err != nil {
			if err == io.EOF {
				return s, nil
			}
			return nil, fmt.Errorf("decode snapshot: %w", err)
		}
		if len(u.Object) == 0 {
			continue
		}
		if u.IsList() {
			list, err := u.ToList()
			if err != nil {
				return nil, fmt.Errorf("decode snapshot list: %w", err)
			}
			for i := range list.Items {
				if err := s.Add(&list.Items[i]); err != nil {
					return nil, err
				}
			}
			continue
		}
		if err := s.Add(u); err != nil {
			return nil, err
		}
	}
}

// Add puts an object into the snapshot, by its kind.
func (s *Snapshot) Add(u *unstructured.Unstructured) error {
	gvk := u.GroupVersionKind()
	switch gvk.GroupKind() {
	case VirtualMachineInstanceGVK.GroupKind():
		s.VMIs = append(s.VMIs, *u)
		return nil
	case VirtualMachineGVK.GroupKind():
		s.VMs = append(s.VMs, *u)
		return nil
	case KubeVirtGVK.GroupKind():
		s.KubeVirts = append(s.KubeVirts, *u)
		return nil
	case CephClusterGVK.GroupKind():
		s.CephClusters = append(s.CephClusters, *u)
		return nil
	case CephBlockPoolGVK.GroupKind():
		s.CephBlockPools = append(s.CephBlockPools, *u)
		return nil
	case CephFilesystemGVK.GroupKind(), CephObjectStoreGVK.GroupKind(), CephObjectZoneGVK.GroupKind():
		s.CephPoolOwners = append(s.CephPoolOwners, *u)
		return nil
	case CNPGClusterGVK.GroupKind():
		s.CNPGClusters = append(s.CNPGClusters, *u)
		return nil
	}
	return s.addTyped(u)
}

func (s *Snapshot) addTyped(u *unstructured.Unstructured) error {
	gk := u.GroupVersionKind().GroupKind()
	var err error
	switch gk {
	case schema.GroupKind{Kind: "Node"}:
		err = addAs(u, &s.Nodes)
	case schema.GroupKind{Kind: "Pod"}:
		err = addAs(u, &s.Pods)
	case schema.GroupKind{Kind: "PersistentVolumeClaim"}:
		err = addAs(u, &s.PVCs)
	case schema.GroupKind{Kind: "PersistentVolume"}:
		err = addAs(u, &s.PVs)
	case schema.GroupKind{Group: "policy", Kind: "PodDisruptionBudget"}:
		err = addAs(u, &s.PDBs)
	case schema.GroupKind{Group: "storage.k8s.io", Kind: "StorageClass"}:
		err = addAs(u, &s.StorageClasses)
	case schema.GroupKind{Group: "apps", Kind: "ReplicaSet"}:
		err = addAs(u, &s.ReplicaSets)
	case schema.GroupKind{Group: "apps", Kind: "Deployment"}:
		err = addAs(u, &s.Deployments)
	case schema.GroupKind{Group: "apps", Kind: "StatefulSet"}:
		err = addAs(u, &s.StatefulSets)
	case schema.GroupKind{Group: "apps", Kind: "DaemonSet"}:
		err = addAs(u, &s.DaemonSets)
	case schema.GroupKind{Group: "autoscaling", Kind: "HorizontalPodAutoscaler"}:
		err = addAs(u, &s.HPAs)
	case schema.GroupKind{Kind: "ConfigMap"}:
		if u.GetNamespace() != RookSeedRecord.Namespace || u.GetName() != RookSeedRecord.Name {
			return fmt.Errorf("snapshot: ConfigMap %s/%s is not the Rook seed record", u.GetNamespace(), u.GetName())
		}
		cm := &corev1.ConfigMap{}
		err = runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, cm)
		s.RookSeeds = cm
	case k4allv1alpha1.GroupVersion.WithKind("ClusterConfig").GroupKind():
		cc := &k4allv1alpha1.ClusterConfig{}
		err = runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, cc)
		s.ClusterConfig = cc
	default:
		return fmt.Errorf("snapshot: the check does not read %s %s/%s", gk, u.GetNamespace(), u.GetName())
	}
	if err != nil {
		return fmt.Errorf("snapshot: %s %s/%s: %w", gk, u.GetNamespace(), u.GetName(), err)
	}
	return nil
}

func addAs[T any](u *unstructured.Unstructured, list *[]T) error {
	var obj T
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, &obj); err != nil {
		return err
	}
	*list = append(*list, obj)
	return nil
}
