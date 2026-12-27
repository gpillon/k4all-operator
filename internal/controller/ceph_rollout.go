package controller

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
	"github.com/gpillon/k4all-operator/internal/readiness"
)

const (
	// rookOperatorApp is the label app of Rook's own pods, and the name of
	// its Deployment.
	rookOperatorApp = "rook-ceph-operator"
	// Rook writes both versions on the Deployment of each daemon, as
	// v1.21.5 and 20.2.6-0.
	rookVersionLabel = "rook-version"
	cephVersionLabel = "ceph-version"
	// cephProgressing is the CephCluster's status.phase from the mons to the
	// end of the OSDs, and while Rook tries again after a fault.
	cephProgressing = "Progressing"
)

// cephDaemonApps are the daemons, by their label app, that Ceph's volumes
// need: not the exporters and crash collectors, which come and go with the
// pods of a node.
var cephDaemonApps = []string{"rook-ceph-mon", "rook-ceph-mgr", "rook-ceph-osd", "rook-ceph-mds", "rook-ceph-rgw"}

// cephRollout reads what Rook does with the daemons of the CephClusters; nil
// when there is none.
func cephRollout(ctx context.Context, c client.Reader) (*clusterupgrade.CephRollout, error) {
	clusters := &unstructured.UnstructuredList{}
	clusters.SetGroupVersionKind(readiness.CephClusterGVK.GroupVersion().WithKind(readiness.CephClusterGVK.Kind + "List"))
	if err := c.List(ctx, clusters); err != nil {
		if meta.IsNoMatchError(err) || errors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("list CephClusters: %w", err)
	}
	if len(clusters.Items) == 0 {
		return nil, nil
	}
	out := &clusterupgrade.CephRollout{}
	for i := range clusters.Items {
		if err := addCephCluster(ctx, c, &clusters.Items[i], out); err != nil {
			return nil, err
		}
	}
	slices.Sort(out.Old)
	return out, nil
}

func addCephCluster(ctx context.Context, c client.Reader, cluster *unstructured.Unstructured, out *clusterupgrade.CephRollout) error {
	namespace := cluster.GetNamespace()
	phase, _, _ := unstructured.NestedString(cluster.Object, "status", "phase")
	out.Progressing = out.Progressing || phase == cephProgressing

	deployments := &appsv1.DeploymentList{}
	if err := c.List(ctx, deployments, client.InNamespace(namespace)); err != nil {
		return fmt.Errorf("list the Deployments in %s: %w", namespace, err)
	}
	cephImage, _, _ := unstructured.NestedString(cluster.Object, "spec", "cephVersion", "image")
	ceph, rook := imageVersion(cephImage), ""
	for _, d := range deployments.Items {
		if d.Name == rookOperatorApp && len(d.Spec.Template.Spec.Containers) > 0 {
			rook = imageVersion(d.Spec.Template.Spec.Containers[0].Image)
		}
	}
	for _, d := range deployments.Items {
		if slices.Contains(cephDaemonApps, d.Labels["app"]) &&
			(otherVersion(d.Labels[rookVersionLabel], rook) || otherVersion(d.Labels[cephVersionLabel], ceph)) {
			out.Old = append(out.Old, d.Name)
		}
	}

	// Rook has not begun yet when only the CephCluster was changed (another
	// Ceph image): its status is no change of ours.
	for _, f := range cluster.GetManagedFields() {
		if f.Subresource == "" && f.Time != nil && f.Time.After(out.Since) {
			out.Since = f.Time.Time
		}
	}
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods, client.InNamespace(namespace)); err != nil {
		return fmt.Errorf("list the pods in %s: %w", namespace, err)
	}
	for _, p := range pods.Items {
		if app := p.Labels["app"]; (app == rookOperatorApp || slices.Contains(cephDaemonApps, app)) && p.CreationTimestamp.After(out.Since) {
			out.Since = p.CreationTimestamp.Time
		}
	}
	return nil
}

var versionPattern = regexp.MustCompile(`^v?(\d+\.\d+\.\d+)(?:$|[-+_.])`)

// imageVersion is the version in an image's tag, "" when the tag is none.
func imageVersion(image string) string {
	image, _, _ = strings.Cut(image, "@")
	_, tag, _ := strings.Cut(image[strings.LastIndex(image, "/")+1:], ":")
	return plainVersion(tag)
}

func plainVersion(s string) string {
	if m := versionPattern.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
}

// otherVersion tells whether a daemon's label names another version than
// want. One of the two that cannot be read says nothing.
func otherVersion(label, want string) bool {
	have := plainVersion(label)
	return have != "" && want != "" && have != want
}
