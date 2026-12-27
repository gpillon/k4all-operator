package readiness

import (
	"context"
	"fmt"
	"sort"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// What the check reads, and only reads.
// +kubebuilder:rbac:groups="",resources=pods;nodes;persistentvolumeclaims;persistentvolumes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch
// +kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=get;list;watch
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=replicasets;deployments;statefulsets;daemonsets,verbs=get;list;watch
// +kubebuilder:rbac:groups=autoscaling,resources=horizontalpodautoscalers,verbs=get;list;watch
// +kubebuilder:rbac:groups=kubevirt.io,resources=virtualmachineinstances;virtualmachines;kubevirts,verbs=get;list;watch
// +kubebuilder:rbac:groups=ceph.rook.io,resources=cephclusters;cephblockpools;cephfilesystems;cephobjectstores;cephobjectzones,verbs=get;list;watch
// +kubebuilder:rbac:groups=postgresql.cnpg.io,resources=clusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=clusterconfigs,verbs=get;list;watch

// Collect reads a Snapshot of the cluster through c, which should not cache
// (the operator's API reader): it lists every pod. A kind whose CRD is not
// installed counts as none there. It never writes.
func Collect(ctx context.Context, c client.Reader) (*Snapshot, error) {
	s := &Snapshot{}
	nodes := &corev1.NodeList{}
	pods := &corev1.PodList{}
	pdbs := &policyv1.PodDisruptionBudgetList{}
	pvcs := &corev1.PersistentVolumeClaimList{}
	pvs := &corev1.PersistentVolumeList{}
	classes := &storagev1.StorageClassList{}
	rss := &appsv1.ReplicaSetList{}
	deploys := &appsv1.DeploymentList{}
	sts := &appsv1.StatefulSetList{}
	dss := &appsv1.DaemonSetList{}
	hpas := &autoscalingv2.HorizontalPodAutoscalerList{}
	for _, l := range []struct {
		what string
		list client.ObjectList
	}{
		{"nodes", nodes}, {"pods", pods}, {"PodDisruptionBudgets", pdbs}, {"PersistentVolumeClaims", pvcs},
		{"PersistentVolumes", pvs}, {"StorageClasses", classes}, {"ReplicaSets", rss}, {"Deployments", deploys},
		{"StatefulSets", sts}, {"DaemonSets", dss}, {"HorizontalPodAutoscalers", hpas},
	} {
		if err := c.List(ctx, l.list); err != nil && !notServed(err) {
			return nil, fmt.Errorf("list %s: %w", l.what, err)
		}
	}
	s.Nodes, s.Pods, s.PDBs, s.PVCs, s.PVs = nodes.Items, pods.Items, pdbs.Items, pvcs.Items, pvs.Items
	s.StorageClasses, s.ReplicaSets, s.Deployments = classes.Items, rss.Items, deploys.Items
	s.StatefulSets, s.DaemonSets, s.HPAs = sts.Items, dss.Items, hpas.Items

	for _, k := range []struct {
		gvk  schema.GroupVersionKind
		into *[]unstructured.Unstructured
	}{
		{VirtualMachineInstanceGVK, &s.VMIs}, {VirtualMachineGVK, &s.VMs}, {KubeVirtGVK, &s.KubeVirts},
		{CephClusterGVK, &s.CephClusters}, {CephBlockPoolGVK, &s.CephBlockPools}, {CNPGClusterGVK, &s.CNPGClusters},
		{CephFilesystemGVK, &s.CephPoolOwners}, {CephObjectStoreGVK, &s.CephPoolOwners}, {CephObjectZoneGVK, &s.CephPoolOwners},
	} {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(k.gvk.GroupVersion().WithKind(k.gvk.Kind + "List"))
		if err := c.List(ctx, list); err != nil {
			if notServed(err) {
				continue
			}
			return nil, fmt.Errorf("list %s: %w", k.gvk.Kind, err)
		}
		*k.into = append(*k.into, list.Items...)
	}

	seeds := &corev1.ConfigMap{}
	switch err := c.Get(ctx, types.NamespacedName{Namespace: RookSeedRecord.Namespace, Name: RookSeedRecord.Name}, seeds); {
	case err == nil:
		s.RookSeeds = seeds
	case !apierrors.IsNotFound(err):
		return nil, fmt.Errorf("get the Rook seed record: %w", err)
	}
	configs := &k4allv1alpha1.ClusterConfigList{}
	if err := c.List(ctx, configs); err != nil && !notServed(err) {
		return nil, fmt.Errorf("list ClusterConfigs: %w", err)
	}
	if len(configs.Items) > 0 {
		sort.Slice(configs.Items, func(i, j int) bool { return configs.Items[i].Name < configs.Items[j].Name })
		s.ClusterConfig = &configs.Items[0]
	}
	return s, nil
}

// notServed tells whether err says the API server does not serve the kind:
// its CRD is not installed.
func notServed(err error) bool {
	return meta.IsNoMatchError(err) || apierrors.IsNotFound(err)
}
