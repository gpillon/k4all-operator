package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;create;patch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;create
// +kubebuilder:rbac:groups=velero.io,resources=backups;restores;podvolumebackups;podvolumerestores;datauploads;datadownloads;backupstoragelocations,verbs=list

// Velero, the backup tool, and Cellar, its console (fcos-k8s
// ai/velero/spec.md §3): k4all installs Velero's chart with the values the
// ClusterConfig decides (spec.features.velero) and wires the ConfigMaps
// Velero reads; Cellar owns every Velero object and those ConfigMaps'
// content.
const (
	// VeleroComponent is the component of Velero's Helm chart, gate velero.
	VeleroComponent = "velero"
	// veleroNamespace is where the k4all release installs Velero, and the
	// namespace of a velero component that names none. Velero works on the
	// objects of its namespace only: the uninstall guard and VeleroReady
	// read that one.
	veleroNamespace = "velero"

	// VeleroServerDeployment is the server's Deployment in chart 12.2.5
	// (templates/deployment.yaml: a fixed name).
	VeleroServerDeployment = "velero"
	// VeleroNodeAgentDaemonSet is the node agent's DaemonSet in chart
	// 12.2.5 (templates/node-agent-daemonset.yaml: a fixed name).
	VeleroNodeAgentDaemonSet = "node-agent"

	veleroAPIVersion          = "velero.io/v1"
	veleroV2Alpha1Version     = "velero.io/v2alpha1"
	veleroStorageLocationKind = "BackupStorageLocation"

	// kubevirtVeleroPlugin is the initContainer of the release that adds
	// kubevirt-velero-plugin to Velero: kept only with virtualization on.
	kubevirtVeleroPlugin = "kubevirt-velero-plugin"

	// podSecurityPrivileged: the node agent mounts the kubelet's pod
	// directories from the host, runs privileged, and starts the data mover
	// and file copy pods, which run as root (spc_t with spcNoRelabeling).
	podSecurityPrivileged = "privileged"
)

// The ConfigMaps Velero reads, by the names the hook wires with server and
// node agent flags. Velero v1.19.0 stops at start when one it is told about
// is missing (or has no data), except the default resource modifiers, which
// a restore only warns about (fcos-k8s ai/velero/operator-notes.md): those
// are seeded, that one is not. A seed is created when missing, never
// updated: its content is Cellar's (spec D8).
const (
	// VeleroNodeAgentConfigMap: the node agent's --node-agent-configmap.
	VeleroNodeAgentConfigMap = "velero-node-agent"
	// VeleroRepoMaintenanceConfigMap: the server's
	// --repo-maintenance-job-configmap; the chart's own ConfigMap of that
	// name is turned off.
	VeleroRepoMaintenanceConfigMap = "velero-repo-maintenance"
	// VeleroBackupRepositoryConfigMap: --backup-repository-configmap of the
	// server and the node agent.
	VeleroBackupRepositoryConfigMap = "velero-backup-repository"
	// VeleroGlobalVolumePoliciesConfigMap: the server's
	// --global-backup-volume-policies-configmap.
	VeleroGlobalVolumePoliciesConfigMap = "velero-global-volume-policies"
	// VeleroResourceModifiersConfigMap: the server's
	// --default-resource-modifier-configmap. Not seeded: Velero runs
	// without it, and Cellar makes it with the first rule.
	VeleroResourceModifiersConfigMap = "velero-default-resource-modifiers"
)

// veleroServerFlags are the server's flags that name those ConfigMaps.
var veleroServerFlags = []string{
	"--repo-maintenance-job-configmap=" + VeleroRepoMaintenanceConfigMap,
	"--backup-repository-configmap=" + VeleroBackupRepositoryConfigMap,
	"--global-backup-volume-policies-configmap=" + VeleroGlobalVolumePoliciesConfigMap,
	"--default-resource-modifier-configmap=" + VeleroResourceModifiersConfigMap,
}

// veleroNodeAgentFlags are the node agent's flags that name them.
var veleroNodeAgentFlags = []string{
	"--node-agent-configmap=" + VeleroNodeAgentConfigMap,
	"--backup-repository-configmap=" + VeleroBackupRepositoryConfigMap,
}

// veleroSeed is a ConfigMap Velero needs at start, and what k4all writes in
// it when it creates it: one key, the content Velero v1.19.0 reads there.
type veleroSeed struct {
	name, key, value string
}

// veleroSeeds are the ConfigMaps the hook creates when missing:
//   - the node agent's (exactly one key): the file copy pods privileged,
//     which mount the kubelet's pod directories from the host, and an
//     SELinux-enforcing node allows only to a privileged pod (Velero's
//     node-agent-configmap and file-system-backup docs). A data mover
//     backup of ceph-cephfs mounts the snapshot read-only (backupPVC
//     readOnly, spcNoRelabeling): ceph-csi then gives a snapshot-backed
//     volume instead of cloning the whole volume, and the pod, which cannot
//     relabel a read-only volume, runs as spc_t (seen on kubone.lab
//     2026-12-14: no clone, no AVC). Not for ceph-rbd or TopoLVM: not
//     tried there;
//   - the repository maintenance jobs' (key global): the 3 last jobs kept,
//     as the chart's own default;
//   - the backup repositories' (key kopia): empty, Velero's defaults;
//   - the global volume policies (exactly one key): no policy, as without
//     the flag.
var veleroSeeds = []veleroSeed{
	{VeleroNodeAgentConfigMap, "node-agent-config.json", "{\n  \"privilegedFsBackup\": true,\n" +
		"  \"backupPVC\": {\n    \"" + cephFSStorageClassName + "\": {\n" +
		"      \"readOnly\": true,\n      \"spcNoRelabeling\": true\n    }\n  }\n}\n"},
	{VeleroRepoMaintenanceConfigMap, "global", "{\n  \"keepLatestMaintenanceJobs\": 3\n}\n"},
	{VeleroBackupRepositoryConfigMap, "kopia", "{}\n"},
	{VeleroGlobalVolumePoliciesConfigMap, "volume-policies.yaml", "version: v1\nvolumePolicies: []\n"},
}

// VeleroHook installs Velero for the velero component: the namespace with
// the PodSecurity level its pods need, the ConfigMaps Velero reads, and the
// chart values from spec.features.velero. It refuses Velero's uninstall
// while a backup or a restore runs.
type VeleroHook struct {
	BaseHook
	client client.Client
	log    logr.Logger
}

func NewVeleroHook(c client.Client, log logr.Logger) *VeleroHook {
	return &VeleroHook{client: c, log: log}
}

// veleroNamespaceOf is the component's namespace, velero when it names none.
func veleroNamespaceOf(spec k4allv1alpha1.ComponentSpec) string {
	return VeleroNamespace(spec.Namespace)
}

// PreInstall makes the namespace (PodSecurity privileged), then the
// ConfigMaps Velero needs at start, before Helm starts its pods, and
// returns the values of spec.features.velero (veleroValues).
func (h *VeleroHook) PreInstall(ctx context.Context, _ string, spec k4allv1alpha1.ComponentSpec,
	config k4allv1alpha1.ClusterConfigSpec, values map[string]interface{}) (map[string]interface{}, error) {
	ns := veleroNamespaceOf(spec)
	if err := h.ensureNamespace(ctx, ns); err != nil {
		return nil, err
	}
	if err := h.seedConfigMaps(ctx, ns); err != nil {
		return nil, err
	}
	return veleroValues(spec, config, values)
}

// Sync creates again a seeded ConfigMap that was deleted: without it the
// Velero server or the node agent does not start again. The reconciler runs
// it after every apply of velero and at every reconcile.
func (h *VeleroHook) Sync(ctx context.Context, spec k4allv1alpha1.ComponentSpec, _ k4allv1alpha1.ClusterConfigSpec) (time.Duration, error) {
	return 0, h.seedConfigMaps(ctx, veleroNamespaceOf(spec))
}

// podSecurityLabels are the PodSecurity labels of Velero's namespace.
var podSecurityLabels = map[string]string{
	"pod-security.kubernetes.io/enforce": podSecurityPrivileged,
	"pod-security.kubernetes.io/audit":   podSecurityPrivileged,
	"pod-security.kubernetes.io/warn":    podSecurityPrivileged,
}

// ensureNamespace creates the namespace with the PodSecurity labels, or puts
// them on the one there (as k4all-operator; the namespace's other labels
// stay).
func (h *VeleroHook) ensureNamespace(ctx context.Context, name string) error {
	ns := &corev1.Namespace{}
	err := h.client.Get(ctx, types.NamespacedName{Name: name}, ns)
	if apierrors.IsNotFound(err) {
		ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: podSecurityLabels}}
		if err := h.client.Create(ctx, ns, client.FieldOwner(ownedFieldManager)); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create namespace %s: %w", name, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("get namespace %s: %w", name, err)
	}
	missing := map[string]interface{}{}
	for k, v := range podSecurityLabels {
		if ns.Labels[k] != v {
			missing[k] = v
		}
	}
	if len(missing) == 0 {
		return nil
	}
	patch, err := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{"labels": missing}})
	if err != nil {
		return err
	}
	if err := h.client.Patch(ctx, ns, client.RawPatch(types.MergePatchType, patch),
		client.FieldOwner(ownedFieldManager)); err != nil {
		return fmt.Errorf("label namespace %s PodSecurity %s: %w", name, podSecurityPrivileged, err)
	}
	h.log.Info("namespace labelled", "namespace", name, "podSecurity", podSecurityPrivileged)
	return nil
}

// seedConfigMaps creates each ConfigMap of veleroSeeds that is not in ns,
// as the seed manager, with the component label. One there is never
// changed, whatever it holds.
func (h *VeleroHook) seedConfigMaps(ctx context.Context, ns string) error {
	for _, s := range veleroSeeds {
		err := h.client.Get(ctx, types.NamespacedName{Namespace: ns, Name: s.name}, &corev1.ConfigMap{})
		if err == nil {
			continue
		}
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("get ConfigMap %s/%s: %w", ns, s.name, err)
		}
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: ns,
				Name:      s.name,
				Labels:    map[string]string{componentLabel: VeleroComponent},
			},
			Data: map[string]string{s.key: s.value},
		}
		err = h.client.Create(ctx, cm, client.FieldOwner(seedFieldManager))
		switch {
		case apierrors.IsAlreadyExists(err):
		case err != nil:
			return fmt.Errorf("create ConfigMap %s/%s: %w", ns, s.name, err)
		default:
			h.log.Info("created", "kind", "ConfigMap", "namespace", ns, "name", s.name)
		}
	}
	return nil
}

// veleroValues are the chart values spec.features.velero decides, on top of
// the release's (lists replace the release's, so a list the hook changes is
// written whole; componentOverrides.velero adds to these lists, see
// MergeOverride):
//   - deployNodeAgent from nodeAgent, the node agent privileged (it reads
//     the kubelet's pod directories on SELinux-enforcing nodes), and its
//     extraArgs with the flags of its ConfigMaps;
//   - initContainers without kubevirt-velero-plugin unless virt is on;
//   - the server's defaults: defaultSnapshotMoveData (SnapshotAndCopy),
//     defaultVolumesToFsBackup (FileCopy), defaultBackupTTL (removed when
//     absent: Velero's 30 days);
//   - the server's extraArgs with the flags of its ConfigMaps, and the
//     chart's own velero-repo-maintenance ConfigMap turned off (its global
//     and repositories removed): k4all seeds that ConfigMap instead, and
//     Helm would put back what Cellar changes in it.
func veleroValues(spec k4allv1alpha1.ComponentSpec, config k4allv1alpha1.ClusterConfigSpec,
	values map[string]interface{}) (map[string]interface{}, error) {
	release, err := releaseValues(spec)
	if err != nil {
		return nil, err
	}
	if values == nil {
		values = map[string]interface{}{}
	}
	velero := config.Features.Velero
	values["deployNodeAgent"] = velero.NodeAgentWanted()

	nodeAgent := nested(values, "nodeAgent")
	nested(nodeAgent, "containerSecurityContext")["privileged"] = true
	nodeAgent["extraArgs"] = mergeArgs(releaseList(release, "nodeAgent", "extraArgs"), stringsList(veleroNodeAgentFlags))

	if inits := veleroInitContainers(release, config); inits != nil && !engine.FeatureEnabled(engine.FeatureVirt, config) {
		values["initContainers"] = inits
	}

	conf := nested(values, "configuration")
	method := velero.EffectiveVolumeMethod()
	conf["defaultSnapshotMoveData"] = method == k4allv1alpha1.VeleroVolumeMethodSnapshotAndCopy
	conf["defaultVolumesToFsBackup"] = method == k4allv1alpha1.VeleroVolumeMethodFileCopy
	conf["defaultBackupTTL"] = nil
	if velero != nil && velero.Defaults != nil && velero.Defaults.BackupTTL != nil {
		conf["defaultBackupTTL"] = velero.Defaults.BackupTTL.Duration.String()
	}
	conf["extraArgs"] = mergeArgs(releaseList(release, "configuration", "extraArgs"), stringsList(veleroServerFlags))
	repoConfig := nested(conf, "repositoryMaintenanceJob", "repositoryConfigData")
	repoConfig["global"] = nil
	repoConfig["repositories"] = nil
	return values, nil
}

// releaseValues are the component's values in the ReleaseManifest.
func releaseValues(spec k4allv1alpha1.ComponentSpec) (map[string]interface{}, error) {
	values := map[string]interface{}{}
	if spec.Values == nil || len(spec.Values.Raw) == 0 {
		return values, nil
	}
	if err := json.Unmarshal(spec.Values.Raw, &values); err != nil {
		return nil, fmt.Errorf("velero values: %w", err)
	}
	return values, nil
}

// veleroWork is a kind of Velero object that is work in progress until its
// phase is a final one.
type veleroWork struct {
	apiVersion, kind string
	final            []string
}

// veleroWorks are the kinds the uninstall guard checks, with the phases in
// which Velero is done with them (velero v1.19.0, pkg/apis/velero): every
// other phase, a phase a later Velero adds and no phase yet (New) count as
// running.
var veleroWorks = []veleroWork{
	{veleroAPIVersion, "Backup", []string{"Completed", "PartiallyFailed", "Failed", "FailedValidation"}},
	{veleroAPIVersion, "Restore", []string{"Completed", "PartiallyFailed", "Failed", "FailedValidation"}},
	{veleroV2Alpha1Version, "DataUpload", []string{"Completed", "Failed", "Canceled"}},
	{veleroV2Alpha1Version, "DataDownload", []string{"Completed", "Failed", "Canceled"}},
	{veleroAPIVersion, "PodVolumeBackup", []string{"Completed", "Failed", "Canceled"}},
	{veleroAPIVersion, "PodVolumeRestore", []string{"Completed", "Failed", "Canceled"}},
}

// worksNamed is how many running objects a refusal names; the rest are
// counted.
const worksNamed = 5

// veleroBackupDeleting is the phase of a Backup Velero deletes: its data in
// the storage location first, then the object. When that fails, the
// Backup stays in it, and the DeleteBackupRequest says why (velero
// v1.19.0, backup_deletion_controller.go).
const veleroBackupDeleting = "Deleting"

// UninstallBlocked is UninstallBlockedFor a velero component that names no
// namespace.
func (h *VeleroHook) UninstallBlocked(ctx context.Context, name string) (string, error) {
	return h.UninstallBlockedFor(ctx, name, k4allv1alpha1.ComponentSpec{})
}

// UninstallBlockedFor refuses the uninstall of velero while Velero has work
// in progress in its namespace (spec's, velero when it names none; Velero
// ignores the objects of every other namespace, which would never end): a
// Backup or a Restore not in a final phase (queued, running, being
// deleted), or a DataUpload, DataDownload, PodVolumeBackup or
// PodVolumeRestore that moves data. Uninstalled then, it would leave them
// half done, with partial data in the storage location. A Backup stuck
// Deleting holds it too: the refusal says how to unblock it. Velero's CRDs
// (the chart keeps them) and its objects are not looked at when the
// cluster does not serve them.
func (h *VeleroHook) UninstallBlockedFor(ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec) (string, error) {
	ns := veleroNamespaceOf(spec)
	var running, deleting []string
	counts := map[string]int{}
	for _, w := range veleroWorks {
		items, err := listAll(ctx, h.client, w.apiVersion, w.kind, client.InNamespace(ns))
		if err != nil {
			return "", err
		}
		for i := range items {
			phase, _, _ := unstructured.NestedString(items[i].Object, "status", "phase")
			if slices.Contains(w.final, phase) {
				continue
			}
			counts[w.kind]++
			if phase == "" {
				phase = "New"
			}
			if w.kind == "Backup" && phase == veleroBackupDeleting {
				deleting = append(deleting, items[i].GetName())
			}
			running = append(running, fmt.Sprintf("%s %s/%s (%s)", w.kind, items[i].GetNamespace(), items[i].GetName(), phase))
		}
	}
	if len(running) == 0 {
		return "", nil
	}
	reason := veleroWorkBlock(running, counts, name)
	if len(deleting) > 0 {
		reason += ". " + veleroDeletingHint(ns, deleting)
	}
	return reason, nil
}

// veleroWorkBlock is the refusal: what runs, and what to do.
func veleroWorkBlock(running []string, counts map[string]int, name string) string {
	kinds := make([]string, 0, len(counts))
	for kind := range counts {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	parts := make([]string, 0, len(kinds))
	for _, kind := range kinds {
		parts = append(parts, plural(counts[kind], kind))
	}
	return fmt.Sprintf("Velero has work in progress (%s: %s), and uninstalling %s now would leave it half done: "+
		"wait for it to finish, or delete those backups and restores in Cellar, and pause the schedules in Cellar "+
		"so that no new backup starts", strings.Join(parts, ", "), strings.Join(firstNamed(running), ", "), name)
}

// veleroDeletingHint says how to unblock Backups that stay Deleting, by
// name (all of them, up to worksNamed): Velero ends a deletion that failed
// and leaves the Backup Deleting, with the errors in its
// DeleteBackupRequest (Processed, status.errors; spec.backupName names the
// backup, where its label velero.io/backup-name is cut for names over 63
// characters); a new delete tries again. Deleting the Backup object
// unblocks the uninstall: its data stays in the storage location (Velero
// lists it again from there in a final phase).
func veleroDeletingHint(ns string, names []string) string {
	subject, target := fmt.Sprintf("Backup %s/%s is", ns, names[0]), names[0]
	if len(names) > 1 {
		qualified := make([]string, 0, len(names))
		for _, n := range names {
			qualified = append(qualified, ns+"/"+n)
		}
		subject, target = "Backups "+strings.Join(firstNamed(qualified), ", ")+" are", "<name>"
	}
	return fmt.Sprintf("%s Deleting: Velero deletes the data in the storage location, then the Backup. "+
		"If it stays Deleting, Velero could not: read status.errors of the DeleteBackupRequest whose "+
		"spec.backupName is %s (kubectl -n %s get deletebackuprequests -o yaml), fix the cause "+
		"and delete the backup again in Cellar; if Velero cannot finish it, delete the Backup object "+
		"(kubectl -n %s delete backup %s), and what it left in the storage location stays there",
		subject, target, ns, ns, target)
}

// firstNamed is names, the first worksNamed of them and how many more.
func firstNamed(names []string) []string {
	if len(names) <= worksNamed {
		return names
	}
	return append(names[:worksNamed:worksNamed], fmt.Sprintf("%d more", len(names)-worksNamed))
}
