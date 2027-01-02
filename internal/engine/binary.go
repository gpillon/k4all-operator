package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/egress"
	"github.com/gpillon/k4all-operator/internal/external"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// BinaryInstaller downloads and installs binaries on target nodes
// using short-lived privileged Jobs. The Jobs have the proxy of the
// ClusterConfig, not that of the operator's environment.
type BinaryInstaller struct {
	client     client.Client
	log        logr.Logger
	toolsImage string
	egress     *egress.Source
}

func NewBinaryInstaller(c client.Client, log logr.Logger, toolsImage string) *BinaryInstaller {
	return &BinaryInstaller{client: c, log: log, toolsImage: toolsImage}
}

func (b *BinaryInstaller) Install(ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec) error {
	if spec.Source == "" {
		return fmt.Errorf("component %s: no source URL for binary", name)
	}

	installPath := spec.InstallPath
	if installPath == "" {
		installPath = "/usr/local/bin"
	}

	b.log.Info("installing binary", "component", name, "source", spec.Source, "installPath", installPath)

	// Determine binary name from source URL or component name
	binaryName := name
	if strings.HasSuffix(spec.Source, ".tar.gz") || strings.HasSuffix(spec.Source, ".tgz") {
		return b.installTarball(ctx, name, spec, installPath)
	}
	return b.installSingleBinary(ctx, name, binaryName, spec, installPath)
}

func (b *BinaryInstaller) installSingleBinary(ctx context.Context, name, binaryName string, spec k4allv1alpha1.ComponentSpec, installPath string) error {
	return b.runNodeJob(ctx, name, installPath, spec.Source, singleBinaryScript(name, binaryName, spec.Source, installPath))
}

// archTemplate stands for the architecture in the address of a download.
const archTemplate = "{{ arch }}"

// BinaryRevision is for the appliedHash of a component: with another one, the
// operator installs a binary again at the same version. Up to operator v0.8.4 a
// binary with {{ arch }} in its address could be the build for the operator's
// node (#302). "" for every other component.
func BinaryRevision(spec k4allv1alpha1.ComponentSpec) string {
	if spec.Type != k4allv1alpha1.ComponentTypeBinary || !strings.Contains(spec.Source, archTemplate) {
		return ""
	}
	return "node-arch"
}

// forNodeArch fills in the {{ arch }} of source with the architecture of the
// node that the script runs on: script finds it out, address is source for a
// string of the shell in double quotes. A source without it stays as it is.
func forNodeArch(name, source string) (script, address string) {
	if !strings.Contains(source, archTemplate) {
		return "", source
	}
	return fmt.Sprintf(`case "$(uname -m)" in
x86_64) ARCH=amd64 ;;
aarch64) ARCH=arm64 ;;
*) echo "%s is not installed: no build for the architecture of this node, $(uname -m)" >&2; exit 1 ;;
esac
`, name), strings.ReplaceAll(source, archTemplate, "${ARCH}")
}

// singleBinaryScript downloads a program next to the one that is there, and
// puts it in its place when it is complete: an answer of the server that is an
// error must not become the program. TARGET is overridable for tests.
func singleBinaryScript(name, binaryName, source, installPath string) string {
	arch, source := forNodeArch(name, source)
	return fmt.Sprintf(`#!/bin/sh
set -e
%[5]sT="${TARGET:-/target}"
N="$T/.%[2]s.new"
echo "Downloading %[1]s from %[3]s"
mkdir -p "$T"
trap 'rm -f "$N"' EXIT
curl -fsSL -o "$N" "%[3]s"
chmod 0755 "$N"
mv -f "$N" "$T/%[2]s"
echo "Installed %[1]s to %[4]s/%[2]s"
`, name, binaryName, source, installPath, arch)
}

func (b *BinaryInstaller) installTarball(ctx context.Context, name string, spec k4allv1alpha1.ComponentSpec, installPath string) error {
	arch, source := forNodeArch(name, spec.Source)
	script := fmt.Sprintf(`#!/bin/sh
set -e
%sT="${TARGET:-/target}"
TMPDIR=$(mktemp -d)
echo "Downloading %s tarball from %s"
curl -fsSL "%s" | tar xz -C "$TMPDIR"
mkdir -p "$T"
cp -f "$TMPDIR"/* "$T"/ 2>/dev/null || true
chmod +x "$T"/*
rm -rf "$TMPDIR"
echo "Installed %s to %s"
`, arch, name, source,
		source,
		name, installPath)

	return b.runNodeJob(ctx, name, installPath, spec.Source, script)
}

// runNodeJob runs script, which downloads from source, in a Job.
func (b *BinaryInstaller) runNodeJob(ctx context.Context, name, hostPath, source, script string) error {
	proxies, err := b.egress.Current(ctx)
	if err != nil {
		return err
	}
	namespace := "k4all-operator-system"
	jobName := fmt.Sprintf("k4all-binary-%s", sanitizeJobName(name))

	existingJob := &batchv1.Job{}
	if err := b.client.Get(ctx, types.NamespacedName{Name: jobName, Namespace: namespace}, existingJob); err == nil {
		propagation := metav1.DeletePropagationForeground
		_ = b.client.Delete(ctx, existingJob, &client.DeleteOptions{
			PropagationPolicy: &propagation,
		})
		time.Sleep(2 * time.Second)
	}

	affinity, err := keepOffExternal(ctx, b.client)
	if err != nil {
		return err
	}
	privileged := true
	dirOrCreate := corev1.HostPathDirectoryOrCreate
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: namespace,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by":  "k4all-operator",
				"k4all.magesgate.com/component": name,
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr.To(int32(2)),
			TTLSecondsAfterFinished: ptr.To(int32(300)),
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					HostNetwork:   true,
					Tolerations: []corev1.Toleration{
						{Operator: corev1.TolerationOpExists},
					},
					NodeSelector: map[string]string{
						"node-role.kubernetes.io/control-plane": "",
					},
					Affinity: affinity,
					Containers: []corev1.Container{
						{
							Name:    "installer",
							Image:   b.toolsImage,
							Command: []string{"/bin/sh", "-c", script},
							Env:     proxies.Env(),
							SecurityContext: &corev1.SecurityContext{
								Privileged: &privileged,
							},
							VolumeMounts: []corev1.VolumeMount{
								{Name: "target-dir", MountPath: "/target"},
							},
						},
					},
					Volumes: []corev1.Volume{
						{Name: "target-dir", VolumeSource: corev1.VolumeSource{
							HostPath: &corev1.HostPathVolumeSource{Path: hostPath, Type: &dirOrCreate},
						}},
					},
				},
			},
		},
	}

	if err := b.client.Create(ctx, job); err != nil {
		return fmt.Errorf("create binary install job: %w", err)
	}

	err = b.waitForJob(ctx, jobName, namespace, 5*time.Minute)
	if !proxies.FromClusterConfig() {
		return err
	}
	return proxies.Explain(source, err)
}

func (b *BinaryInstaller) waitForJob(ctx context.Context, name, namespace string, timeout time.Duration) error {
	deadline := time.After(timeout)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
			return fmt.Errorf("job %s/%s timed out after %v", namespace, name, timeout)
		case <-ticker.C:
			job := &batchv1.Job{}
			if err := b.client.Get(ctx, types.NamespacedName{Name: name, Namespace: namespace}, job); err != nil {
				if errors.IsNotFound(err) {
					continue
				}
				return err
			}

			for _, cond := range job.Status.Conditions {
				if cond.Type == batchv1.JobComplete && cond.Status == corev1.ConditionTrue {
					b.log.Info("binary install job completed", "name", name)
					return nil
				}
				if cond.Type == batchv1.JobFailed && cond.Status == corev1.ConditionTrue {
					return fmt.Errorf("binary install job %s failed: %s", name, cond.Message)
				}
			}
		}
	}
}

func sanitizeJobName(name string) string {
	return strings.NewReplacer("_", "-", ".", "-").Replace(strings.ToLower(name))
}

// keepOffExternal is the affinity of a job that changes files of a control
// plane's host: not on an external node (internal/external). With external
// control planes only the job would wait for a node until its timeout, so it
// is refused.
func keepOffExternal(ctx context.Context, c client.Reader) (*corev1.Affinity, error) {
	nodes := &corev1.NodeList{}
	if err := c.List(ctx, nodes); err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	controlPlanes := slices.DeleteFunc(slices.Clone(nodes.Items), func(n corev1.Node) bool {
		_, is := n.Labels["node-role.kubernetes.io/control-plane"]
		return !is
	})
	if k4all, others := external.Split(controlPlanes); len(k4all) == 0 && len(others) > 0 {
		return nil, fmt.Errorf("nothing is installed on the host of node %s: %s", others[0].Name, external.LeftAlone)
	}
	return external.KeepOff(nodes.Items), nil
}
