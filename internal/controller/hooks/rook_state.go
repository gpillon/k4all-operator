package hooks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// RookCluster is what the cluster has of the Ceph cluster the Rook hook
// creates for features.rook, for the ClusterConfig's RookReady condition.
type RookCluster struct {
	// Name is the CephCluster's namespace/name.
	Name string
	// CephCluster is that CephCluster; nil when the cluster has none, or
	// not Rook's CRDs yet.
	CephCluster *unstructured.Unstructured
	// Seeded is "created" or "found" once the hook created or found the
	// CephCluster (its seed record); empty before.
	Seeded string
	// Refusal is why the hook does not create the CephCluster with the
	// nodes the cluster has now (below 3 nodes with smallCluster Refuse; a
	// node of storage.nodes that cannot hold OSDs); empty when it would.
	// Read only while there is no CephCluster, and the hook has none on
	// record.
	Refusal string
	// NamedNodesRefused: Refusal is about the nodes or devices
	// storage.nodes names, not about too few nodes.
	NamedNodesRefused bool
	// MissingOSDs are the nodes of the CephCluster's storage.nodes with
	// fewer OSDs than devices named, by node name. Read only once Rook
	// reports the CephCluster Ready: its OSD prepare jobs have run then.
	MissingOSDs []MissingOSDs
}

// MissingOSDs is a node of the CephCluster's storage.nodes whose named
// devices did not all turn into an OSD: Rook's OSD prepare job refused them
// (a logical volume that does not exist or carries a signature, a device in
// use), and says why in its log.
type MissingOSDs struct {
	Node string
	// Named is the count of devices named, OSDs the count of OSDs Rook runs
	// on the node.
	Named, OSDs int
	// PrepareJob is the name of the node's OSD prepare job.
	PrepareJob string
}

// String is the line RookReady shows.
func (m MissingOSDs) String() string {
	return fmt.Sprintf("node %s: %d of %d named devices turned into an OSD; see the %s log",
		m.Node, m.OSDs, m.Named, m.PrepareJob)
}

// ReadRookCluster reads the CephCluster k4all creates, the Rook hook's
// record of it and, while there is none, whether the hook would create it.
func ReadRookCluster(ctx context.Context, c client.Client, config k4allv1alpha1.ClusterConfigSpec) (RookCluster, error) {
	state := RookCluster{Name: rookNamespace + "/" + cephClusterName}
	cluster := &unstructured.Unstructured{}
	cluster.SetAPIVersion(cephAPIVersion)
	cluster.SetKind(cephClusterKind)
	err := c.Get(ctx, types.NamespacedName{Namespace: rookNamespace, Name: cephClusterName}, cluster)
	switch {
	case err == nil:
		state.CephCluster = cluster
	case !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err):
		return state, fmt.Errorf("get CephCluster %s: %w", state.Name, err)
	}

	record := &corev1.ConfigMap{}
	err = c.Get(ctx, types.NamespacedName{Namespace: rookNamespace, Name: seedRecordName}, record)
	switch {
	case err == nil:
		state.Seeded, _, _ = strings.Cut(record.Data[seedKey(cephClusterKind, cephClusterName)], " ")
	case !apierrors.IsNotFound(err):
		return state, fmt.Errorf("get the seed record %s/%s: %w", rookNamespace, seedRecordName, err)
	}
	if state.CephCluster != nil {
		state.MissingOSDs, err = missingOSDs(ctx, c, state.CephCluster)
		return state, err
	}
	if state.Seeded != "" {
		return state, nil
	}

	nodes := &corev1.NodeList{}
	if err := c.List(ctx, nodes); err != nil {
		return state, fmt.Errorf("list nodes: %w", err)
	}
	var refusal rookRefusal
	if _, err := planRookFor(nodes.Items, rookSettingsFrom(config)); errors.As(err, &refusal) {
		state.Refusal = refusal.Error()
		state.NamedNodesRefused = refusal.namedNodes
	}
	return state, nil
}

// Rook's OSDs: one Deployment each, with the app label, pinned to its node
// by the node's hostname label; and the OSD prepare job of each node.
const (
	osdAppLabel         = "rook-ceph-osd"
	osdPrepareJobPrefix = "rook-ceph-osd-prepare-"
	dnsLabelMaxLength   = 63
	cephReadyPhase      = "Ready"
)

// missingOSDs compares, for a CephCluster Rook reports Ready whose
// spec.storage names nodes (useAllNodes false), the devices named on each
// node with the OSDs Rook runs there (its OSD Deployments, by their node
// selector). The CephCluster's own spec, not the ClusterConfig: k4all reads
// storage.nodes once, and the admins may have changed the list since. None
// before Ready: the prepare jobs may still be at work.
func missingOSDs(ctx context.Context, c client.Client, cluster *unstructured.Unstructured) ([]MissingOSDs, error) {
	phase, _, _ := unstructured.NestedString(cluster.Object, "status", "phase")
	useAllNodes, _, _ := unstructured.NestedBool(cluster.Object, "spec", "storage", "useAllNodes")
	named, _, _ := unstructured.NestedSlice(cluster.Object, "spec", "storage", "nodes")
	if phase != cephReadyPhase || useAllNodes || len(named) == 0 {
		return nil, nil
	}

	deployments := &unstructured.UnstructuredList{}
	deployments.SetAPIVersion("apps/v1")
	deployments.SetKind("DeploymentList")
	if err := c.List(ctx, deployments, client.InNamespace(cluster.GetNamespace()),
		client.MatchingLabels{"app": osdAppLabel}); err != nil {
		return nil, fmt.Errorf("list the OSD Deployments: %w", err)
	}
	osdsOnHost := map[string]int{}
	for _, d := range deployments.Items {
		host, _, _ := unstructured.NestedString(d.Object, "spec", "template", "spec", "nodeSelector", corev1.LabelHostname)
		osdsOnHost[host]++
	}
	nodes := &corev1.NodeList{}
	if err := c.List(ctx, nodes); err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	hostOf := make(map[string]string, len(nodes.Items))
	for _, n := range nodes.Items {
		if host := n.Labels[corev1.LabelHostname]; host != "" {
			hostOf[n.Name] = host
		}
	}

	var missing []MissingOSDs
	for _, entry := range named {
		node, _ := entry.(map[string]interface{})
		name, _, _ := unstructured.NestedString(node, "name")
		devices, _, _ := unstructured.NestedSlice(node, "devices")
		if name == "" || len(devices) == 0 {
			continue
		}
		// Rook pins a node's OSDs, and names its prepare job, by the node's
		// hostname label; by its name when it has none.
		host := hostOf[name]
		if host == "" {
			host = name
		}
		if osds := osdsOnHost[host]; osds < len(devices) {
			missing = append(missing, MissingOSDs{
				Node: name, Named: len(devices), OSDs: osds, PrepareJob: osdPrepareJobName(host),
			})
		}
	}
	return missing, nil
}

// osdPrepareJobName is the name of Rook's OSD prepare job for the node of
// hostname host: Rook replaces a hostname that would make it longer than a
// DNS label with a hash of it (k8sutil.TruncateNodeName, unchanged across
// Rook versions by design).
func osdPrepareJobName(host string) string {
	if len(osdPrepareJobPrefix)+len(host) > dnsLabelMaxLength {
		sum := sha256.Sum256([]byte(host))
		host = hex.EncodeToString(sum[:16])
	}
	return osdPrepareJobPrefix + host
}
