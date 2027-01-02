package hooks

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// seedFieldManager is the field manager of the objects k4all creates and
// then leaves to their admins (create-only). Not "k4all-operator": the
// consoles show the fields of that manager read-only, as owned by k4all.
const seedFieldManager = "k4all-operator-seed"

// ownedFieldManager is the field manager of what k4all owns and puts back
// at every reconcile; the consoles show its fields read-only.
const ownedFieldManager = "k4all-operator"

// defaultCephImage is the Ceph image of a rook-ceph component without one.
const defaultCephImage = "quay.io/ceph/ceph:v20.2.4"

// RookHook creates the Ceph cluster of the rook-ceph component with k4all's
// defaults, once: the CephCluster, then left to its admins (Cairn, kubectl),
// so their day-2 changes stay. Of the CephCluster it created k4all keeps the
// Ceph image (D18), while features.rook.monitoring runs the monitoring
// fields, and while every pool keeps one copy
// continueUpgradeAfterChecksEvenIfNotHealthy (keepOwnedFields).
type RookHook struct {
	BaseHook
	client client.Client
	log    logr.Logger
}

func NewRookHook(c client.Client, log logr.Logger) *RookHook {
	return &RookHook{client: c, log: log}
}

// Sync creates, once each, the CephCluster, vm-pool, the StorageClass
// ceph-rbd and, when the cluster has their APIs, the VolumeSnapshotClass of
// ceph-rbd and CDI's StorageProfile, with the defaults of the nodes the
// cluster has now. Once means: an object k4all created, or found there
// before it, is never created again, so an admin's delete stays (the
// CephCluster deleted before turning Rook off). The StorageProfile CDI
// creates empty for ceph-rbd gets the seed's spec once. While the CephCluster
// exists it also creates the .mgr pool below 3 replicas (builtin-mgr) and,
// when wanted, the CephFS filesystem and its classes (filesystemWanted). The
// seed record in the rook-ceph namespace says which; Cleanup drops it. Then
// it turns the crash collector of a CephCluster it created before v2.7.2 on,
// once (crashCollectorOnce), puts the component's image, the monitoring
// fields and, on pools of one copy, continueUpgradeAfterChecksEvenIfNotHealthy
// in the CephCluster it created (keepOwnedFields), and keeps k4all's
// Ceph alert rules (syncAlertRules). The reconciler runs Sync after every
// apply of rook-ceph and at every reconcile.
func (h *RookHook) Sync(ctx context.Context, spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec) (time.Duration, error) {
	settings := rookSettingsFrom(config)
	image := spec.Image
	if image == "" {
		image = defaultCephImage
	}
	record, err := h.seedRecord(ctx)
	if err != nil {
		return 0, err
	}
	clusterThere, err := h.cephClusterExists(ctx)
	if err != nil {
		return 0, err
	}
	pass := &seedPass{h: h, settings: settings, config: config, record: record, clusterThere: clusterThere}
	for _, s := range rookSeeds(settings, image) {
		if err := pass.seed(ctx, s); err != nil {
			return 0, err
		}
	}
	if err := h.crashCollectorOnce(ctx, record); err != nil {
		return 0, err
	}
	monitoring, err := h.monitoring(ctx, config)
	if err != nil {
		return 0, err
	}
	if err := h.keepOwnedFields(ctx, record, image, monitoring); err != nil {
		return 0, err
	}
	return 0, h.syncAlertRules(ctx, monitoring)
}

// seedPass is one pass of Sync over the seeds: what it read, and the plan,
// computed once, when the first seed to create needs it.
type seedPass struct {
	h            *RookHook
	settings     RookSettings
	config       k4allv1alpha1.ClusterConfigSpec
	record       *corev1.ConfigMap
	clusterThere bool
	plan         *rookPlan
}

// planned is the Ceph plan for the nodes the cluster has now (RookHook.plan).
func (p *seedPass) planned(ctx context.Context) (rookPlan, error) {
	if p.plan == nil {
		plan, err := p.h.plan(ctx, p.settings)
		if err != nil {
			return rookPlan{}, err
		}
		p.plan = &plan
	}
	return *p.plan, nil
}

// seed creates s once, or records it as found or skipped (Sync).
func (p *seedPass) seed(ctx context.Context, s rookSeed) error {
	h, record := p.h, p.record
	obj := s.build(rookPlan{})
	key := seedKey(s.kind, obj.GetName())
	if _, done := record.Data[key]; done {
		return nil
	}
	if (s.wanted != nil && !s.wanted(p.config, record)) || (s.needsCluster && !p.clusterThere) {
		return nil
	}
	err := h.client.Get(ctx, client.ObjectKeyFromObject(obj), obj)
	switch {
	case err == nil:
		how := seedFound
		if s.fillsEmptySpec {
			if how, err = h.fillEmptySpec(ctx, s.build(rookPlan{})); err != nil {
				return err
			}
		}
		return h.recordSeed(ctx, record, key, how)
	case meta.IsNoMatchError(err) && s.optional:
		h.log.V(1).Info("API not served: not creating", "kind", s.kind)
		return nil
	case !apierrors.IsNotFound(err):
		return fmt.Errorf("get %s %s: %w", s.kind, obj.GetName(), err)
	}
	plan, err := p.planned(ctx)
	var waiting Waiting
	switch {
	case s.planNeeds != nil && errors.As(err, &waiting):
		// No plan for the nodes there are now: nothing waits on this
		// seed, it is decided at a later pass.
		return nil
	case err != nil:
		return err
	case s.planNeeds != nil && !s.planNeeds(plan):
		return h.recordSeed(ctx, record, key, seedSkipped)
	}
	obj = s.build(plan)
	h.log.Info("creating", "kind", s.kind, "name", obj.GetName(), "mons", plan.Mons, "mgrs", plan.Mgrs,
		"poolSize", plan.PoolSize, "warning", plan.Warning)
	how := seedCreated
	err = h.client.Create(ctx, obj, client.FieldOwner(seedFieldManager))
	switch {
	case apierrors.IsAlreadyExists(err) && s.fillsEmptySpec:
		// Made in between: CDI's profile, as the StorageClass appeared.
		if how, err = h.fillEmptySpec(ctx, obj); err != nil {
			return err
		}
	case err != nil && !apierrors.IsAlreadyExists(err):
		return fmt.Errorf("create %s %s: %w", s.kind, obj.GetName(), err)
	}
	if err := h.recordSeed(ctx, record, key, how); err != nil {
		return err
	}
	if s.kind == cephClusterKind && how == seedCreated {
		p.clusterThere = true
		return h.recordFilesystemWithCluster(ctx, record, p.config)
	}
	return nil
}

// cephClusterExists tells whether the cluster has the CephCluster k4all
// creates; false without Rook's CRDs.
func (h *RookHook) cephClusterExists(ctx context.Context) (bool, error) {
	cluster := &unstructured.Unstructured{}
	cluster.SetAPIVersion(cephAPIVersion)
	cluster.SetKind(cephClusterKind)
	err := h.client.Get(ctx, types.NamespacedName{Namespace: rookNamespace, Name: cephClusterName}, cluster)
	switch {
	case err == nil:
		return true, nil
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		return false, nil
	}
	return false, fmt.Errorf("get CephCluster %s/%s: %w", rookNamespace, cephClusterName, err)
}

// fillEmptySpec writes the spec of seed on the object of its name when that
// object's spec is empty, as the seed manager, and says "created"; it says
// "found", writing nothing, when the spec has anything in it. CDI creates
// the StorageProfile of a StorageClass at once, its spec empty: that is
// CDI's, not an admin's, and k4all's seed has not been written yet. The
// write is conditional on the object as read (its resourceVersion), so a
// spec set in between is never overwritten.
func (h *RookHook) fillEmptySpec(ctx context.Context, seed client.Object) (string, error) {
	desired, ok := seed.(*unstructured.Unstructured)
	if !ok {
		return "", fmt.Errorf("seed %s is %T, want unstructured", seed.GetName(), seed)
	}
	how := seedFound
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(desired.GroupVersionKind())
		if err := h.client.Get(ctx, client.ObjectKeyFromObject(desired), live); err != nil {
			return err
		}
		if spec, _, _ := unstructured.NestedMap(live.Object, "spec"); len(spec) > 0 {
			return nil
		}
		filled := live.DeepCopy()
		filled.Object["spec"] = desired.Object["spec"]
		if err := h.client.Patch(ctx, filled, client.MergeFromWithOptions(live, client.MergeFromWithOptimisticLock{}),
			client.FieldOwner(seedFieldManager)); err != nil {
			return err
		}
		h.log.Info("writing the seed spec on the empty one", "kind", desired.GetKind(), "name", desired.GetName())
		how = seedCreated
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("seed the spec of %s %s: %w", desired.GetKind(), desired.GetName(), err)
	}
	return how, nil
}

// keepOwnedFields keeps the fields k4all owns in the CephCluster it
// created, as one server-side apply of them alone, as k4all-operator (Cairn
// shows them read-only); every other field stays the console's:
//   - spec.cephVersion.image, at the component's image, so Ceph moves with
//     the Rook chart the release pins: create-only, Ceph would never be
//     upgraded (D18);
//   - while monitoring runs (features.rook.monitoring with a Prometheus
//     Operator), spec.monitoring.enabled and spec.labels.monitoring, the
//     labels of Rook's ServiceMonitors. Once it stops, the next apply leaves
//     them out and the API server removes them;
//   - while every pool keeps one copy (singleCopy: a single node),
//     spec.continueUpgradeAfterChecksEvenIfNotHealthy true, or Rook never
//     updates the OSDs (#125). Once a pool has more copies, the next apply
//     leaves it out: the API server removes k4all's true, and keeps one an
//     admin set too, whose field manager still owns it.
//
// A CephCluster k4all found is its admin's, image included, and one deleted
// is not created again.
func (h *RookHook) keepOwnedFields(ctx context.Context, record *corev1.ConfigMap, image string, monitoring rookMonitoring) error {
	if !strings.HasPrefix(record.Data[seedKey(cephClusterKind, cephClusterName)], seedCreated) {
		return nil
	}
	singleCopy, err := h.singleCopy(ctx)
	if err != nil {
		return err
	}
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		live := &unstructured.Unstructured{}
		live.SetAPIVersion(cephAPIVersion)
		live.SetKind(cephClusterKind)
		err := h.client.Get(ctx, types.NamespacedName{Namespace: rookNamespace, Name: cephClusterName}, live)
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("get CephCluster %s/%s: %w", rookNamespace, cephClusterName, err)
		}
		return h.applyOwnedFields(ctx, live, image, monitoring, singleCopy)
	})
}

// NewPodImages is Ceph's image, for the nodes that run Ceph's daemons, when the
// apply of rook-ceph is about to change it in the CephCluster k4all created
// (keepOwnedFields). Rook then stops one daemon after the other, monitors
// first, and the node downloads 1.5 GB while it is gone.
func (h *RookHook) NewPodImages(ctx context.Context, c client.Reader, spec k4allv1alpha1.ComponentSpec) ([]engine.PodImages, error) {
	record, err := h.seedRecord(ctx)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(record.Data[seedKey(cephClusterKind, cephClusterName)], seedCreated) {
		return nil, nil
	}
	cluster := &unstructured.Unstructured{}
	cluster.SetAPIVersion(cephAPIVersion)
	cluster.SetKind(cephClusterKind)
	if err := c.Get(ctx, types.NamespacedName{Namespace: rookNamespace, Name: cephClusterName}, cluster); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get CephCluster %s/%s: %w", rookNamespace, cephClusterName, err)
	}
	image := cmp.Or(spec.Image, defaultCephImage)
	runs, _, _ := unstructured.NestedString(cluster.Object, "spec", "cephVersion", "image")
	if runs == image {
		return nil, nil
	}
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, client.InNamespace(rookNamespace)); err != nil {
		return nil, fmt.Errorf("the pods of %s: %w", rookNamespace, err)
	}
	images := engine.PodImages{Namespace: rookNamespace, Images: []string{image}}
	images.Nodes = engine.NodesOfReadyPods(pods.Items, func(pod *corev1.Pod) bool {
		ceph := slices.ContainsFunc(pod.Spec.Containers, func(c corev1.Container) bool { return c.Image == runs })
		if ceph {
			images.HostNetwork = images.HostNetwork || pod.Spec.HostNetwork
			images.PullSecrets = pod.Spec.ImagePullSecrets
		}
		return ceph
	})
	return []engine.PodImages{images}, nil
}

// applyOwnedFields applies the fields k4all owns (keepOwnedFields) to live,
// on the condition that the cluster still has that object (its uid: the API
// server answers Conflict otherwise). An apply would otherwise create a
// CephCluster deleted in between, with these fields alone and Rook's
// defaults; a resourceVersion does not stop that. Unchanged, it writes
// nothing.
func (h *RookHook) applyOwnedFields(ctx context.Context, live *unstructured.Unstructured, image string, monitoring rookMonitoring,
	singleCopy bool) error {
	spec := map[string]interface{}{
		"cephVersion": map[string]interface{}{"image": image},
	}
	if monitoring.on() {
		labels := make(map[string]interface{}, len(monitoring.labels))
		for k, v := range monitoring.labels {
			labels[k] = v
		}
		spec["monitoring"] = map[string]interface{}{"enabled": true}
		spec["labels"] = map[string]interface{}{"monitoring": labels}
	}
	if singleCopy {
		spec[continueUpdatesField] = true
	}
	apply := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": cephAPIVersion,
		"kind":       cephClusterKind,
		"metadata": map[string]interface{}{
			"name":      live.GetName(),
			"namespace": live.GetNamespace(),
			"uid":       string(live.GetUID()),
		},
		"spec": spec,
	}}
	if err := h.client.Apply(ctx, client.ApplyConfigurationFromUnstructured(apply),
		client.FieldOwner(ownedFieldManager), client.ForceOwnership); err != nil {
		return fmt.Errorf("apply the Ceph image %s and k4all's other fields to CephCluster %s/%s: %w",
			image, live.GetNamespace(), live.GetName(), err)
	}
	return nil
}

// Cleanup forgets the seed record when rook-ceph is uninstalled, so turning
// Rook on again creates a new Ceph cluster, and deletes k4all's Ceph alert
// rules. The reconciler uninstalls rook-ceph only once no CephCluster is
// left (UninstallBlocked).
func (h *RookHook) Cleanup(ctx context.Context, _ string, _ k4allv1alpha1.ClusterConfigSpec) error {
	if err := h.syncAlertRules(ctx, rookMonitoring{}); err != nil {
		return err
	}
	record := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: rookNamespace, Name: seedRecordName}}
	if err := h.client.Delete(ctx, record); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete the seed record %s/%s: %w", rookNamespace, seedRecordName, err)
	}
	return nil
}

// seedRecordName is the ConfigMap, in the rook-ceph namespace, that lists
// the objects the Rook hook created or found: "<kind>.<name>" to "created"
// or "found" and the time. "created" also stands for CDI's StorageProfile
// that the hook found with an empty spec and gave its seed's
// (fillEmptySpec). Deleting an entry lets k4all create that object again.
const seedRecordName = "k4all-rook-seeds"

// What the seed record says of an object: k4all created it (or gave CDI's
// empty StorageProfile its spec), found it there, or did not need it (the
// .mgr pool of a cluster of 3 replicas or more).
const (
	seedCreated = "created"
	seedFound   = "found"
	seedSkipped = "skipped"
)

func seedKey(kind, name string) string {
	return strings.ToLower(kind) + "." + name
}

// seedRecord reads the seed record; an empty one when there is none yet.
func (h *RookHook) seedRecord(ctx context.Context) (*corev1.ConfigMap, error) {
	record := &corev1.ConfigMap{}
	err := h.client.Get(ctx, types.NamespacedName{Namespace: rookNamespace, Name: seedRecordName}, record)
	if apierrors.IsNotFound(err) {
		return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Namespace: rookNamespace,
			Name:      seedRecordName,
			Labels:    map[string]string{"app.kubernetes.io/managed-by": "k4all-operator"},
		}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get the seed record %s/%s: %w", rookNamespace, seedRecordName, err)
	}
	return record, nil
}

// recordSeed adds an object to the seed record, creating the record if
// needed, and updates record to what was written.
func (h *RookHook) recordSeed(ctx context.Context, record *corev1.ConfigMap, key, how string) error {
	value := how + " " + time.Now().UTC().Format(time.RFC3339)
	if record.ResourceVersion == "" {
		record.Data = map[string]string{key: value}
		if err := h.client.Create(ctx, record); err != nil {
			return fmt.Errorf("create the seed record: %w", err)
		}
		return nil
	}
	patch := client.MergeFrom(record.DeepCopy())
	if record.Data == nil {
		record.Data = map[string]string{}
	}
	record.Data[key] = value
	if err := h.client.Patch(ctx, record, patch); err != nil {
		return fmt.Errorf("record %s in the seed record: %w", key, err)
	}
	return nil
}

// rookSeed is an object the Rook hook creates once.
type rookSeed struct {
	kind string
	// optional: the API comes with another component (CDI, the snapshot
	// CRDs), and a cluster without it gets no such object.
	optional bool
	// fillsEmptySpec: found with an empty spec, the object gets the seed's
	// (fillEmptySpec), and counts as created.
	fillsEmptySpec bool
	// wanted, when set, tells whether the seed is wanted now: one that is
	// not is neither created nor recorded, so it can be later.
	wanted func(k4allv1alpha1.ClusterConfigSpec, *corev1.ConfigMap) bool
	// needsCluster: created only while the CephCluster exists. A pool or a
	// filesystem of a CephCluster deleted (not created again) would never
	// come up.
	needsCluster bool
	// planNeeds, when set, tells from the plan whether the object is needed
	// (the .mgr pool below 3 replicas): one that is not is recorded as
	// skipped. Without a plan for the nodes there are now, it is decided at
	// a later pass: nothing waits on it.
	planNeeds func(rookPlan) bool
	build     func(rookPlan) client.Object
}

// rookSeeds are the objects the Rook hook creates, in order.
func rookSeeds(settings RookSettings, image string) []rookSeed {
	return []rookSeed{
		{kind: cephClusterKind, build: func(p rookPlan) client.Object { return cephClusterObject(p, settings, image) }},
		{kind: cephBlockPoolKind, build: func(p rookPlan) client.Object { return cephBlockPoolObject(p) }},
		{kind: "StorageClass", build: func(p rookPlan) client.Object { return cephStorageClass(p) }},
		{kind: snapshotClassKind, optional: true, build: func(rookPlan) client.Object { return cephSnapshotClass() }},
		{kind: storageProfileKind, optional: true, fillsEmptySpec: true,
			build: func(rookPlan) client.Object { return cephStorageProfile() }},
		{kind: cephBlockPoolKind, needsCluster: true, planNeeds: mgrPoolNeeded,
			build: func(p rookPlan) client.Object { return cephMgrPoolObject(p) }},
		{kind: cephFilesystemKind, needsCluster: true, wanted: filesystemWanted,
			build: func(p rookPlan) client.Object { return cephFilesystemObject(p) }},
		{kind: "StorageClass", needsCluster: true, wanted: filesystemWanted,
			build: func(p rookPlan) client.Object { return cephFSStorageClass(p) }},
		{kind: snapshotClassKind, optional: true, needsCluster: true, wanted: filesystemWanted,
			build: func(rookPlan) client.Object { return cephFSSnapshotClass() }},
	}
}

// plan is the Ceph plan for the nodes the cluster has now. A refusal (too
// few nodes, a named node or device that cannot hold an OSD) is Waiting:
// the CephCluster comes once the nodes do, or the ClusterConfig names usable
// ones.
func (h *RookHook) plan(ctx context.Context, settings RookSettings) (rookPlan, error) {
	nodes := &corev1.NodeList{}
	if err := h.client.List(ctx, nodes); err != nil {
		return rookPlan{}, fmt.Errorf("list nodes: %w", err)
	}
	plan, err := planRookFor(nodes.Items, settings)
	var refusal rookRefusal
	if errors.As(err, &refusal) {
		return rookPlan{}, Waiting{Reason: refusal.reason}
	}
	return plan, err
}

// UninstallBlocked refuses the uninstall of rook-ceph while a CephCluster
// exists: see cephClustersBlock.
func (h *RookHook) UninstallBlocked(ctx context.Context, name string) (string, error) {
	return cephClustersBlock(ctx, h.client, name)
}

// CephCSIDriversHook keeps the Ceph CSI drivers (ceph-csi-drivers) while a
// CephCluster exists: without them its volumes cannot be attached, and VMs
// on ceph-rbd cannot start. It gives the drivers the cephcsi build the
// nodes' CPUs run (cephcsi_image.go).
type CephCSIDriversHook struct {
	BaseHook
	client client.Client
	log    logr.Logger
	// now is the clock of the image rule's timers; time.Now when nil.
	now func() time.Time
	// mu guards the image rule's memory: standardSince, proven, loaded and
	// driverSet.
	mu sync.Mutex
	// standardSince is when the image rule started to find every amd64 node
	// at x86-64-v3 while the drivers run the build for older CPUs: they move
	// to the standard build 10 minutes later. Zero when not.
	standardSince time.Time
	// proven are the nodes the standard build ran on, by name, with the boot
	// they ran it in (rememberProven).
	proven map[string]cephCSIProof
	// loaded: the memory kept on the image set was read (loadMemory). The
	// memory is kept there, so an operator restart (an upgrade, a new
	// leader) neither forgets a proof nor starts the hold again.
	loaded bool
	// driverSet is the image set the RBD Driver named at the last read.
	driverSet string
}

func NewCephCSIDriversHook(c client.Client, log logr.Logger) *CephCSIDriversHook {
	return &CephCSIDriversHook{client: c, log: log}
}

// UninstallBlocked refuses the uninstall of ceph-csi-drivers while a
// CephCluster exists (see cephClustersBlock), or a volume of the CephFS
// driver: without it, the volume can be neither mounted nor deleted.
func (h *CephCSIDriversHook) UninstallBlocked(ctx context.Context, name string) (string, error) {
	if reason, err := cephClustersBlock(ctx, h.client, name); reason != "" || err != nil {
		return reason, err
	}
	volumes, err := cephFSVolumes(ctx, h.client)
	if err != nil || len(volumes) == 0 {
		return "", err
	}
	return fmt.Sprintf("PersistentVolume %s of the CephFS driver exists, and uninstalling %s would leave it "+
		"neither mountable nor deletable: delete its claims first", strings.Join(volumes, ", "), name), nil
}

// cephClustersBlock is why the component name may not be uninstalled: a
// CephCluster exists, in any namespace. Helm's uninstall of the Rook
// operator keeps Rook's CRDs (resource-policy keep): the Ceph daemons would
// keep running with nothing managing them, the CephCluster's finalizer would
// never be removed, and the data would be stranded. Empty once no
// CephCluster is left, or Rook's CRDs are not there.
func cephClustersBlock(ctx context.Context, c client.Client, name string) (string, error) {
	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion(cephAPIVersion)
	list.SetKind(cephClusterKind + "List")
	if err := c.List(ctx, list); err != nil {
		if kindNotServed(err) {
			return "", nil
		}
		return "", fmt.Errorf("list CephClusters: %w", err)
	}
	if len(list.Items) == 0 {
		return "", nil
	}
	names := make([]string, 0, len(list.Items))
	for _, cluster := range list.Items {
		names = append(names, cluster.GetNamespace()+"/"+cluster.GetName())
	}
	return fmt.Sprintf("CephCluster %s exists, and uninstalling %s would strand its data: "+
		"turn Rook back on, or delete the CephCluster first (that destroys its data: see Rook's cleanup guide)",
		strings.Join(names, ", "), name), nil
}
