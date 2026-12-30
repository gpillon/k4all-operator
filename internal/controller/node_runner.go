package controller

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// DefaultNodeRunnerImage is the image of the pods that run a script on a
// node: all it needs is a shell and nsenter, the script runs with the
// node's own tools. The Headlamp plugins' image is built on the same one.
// Pinned by the digest of the multi-arch index (skopeo inspect --raw), the
// tag kept to say which it is: the pods run privileged on the host.
const DefaultNodeRunnerImage = "docker.io/library/busybox:1.37-musl@sha256:ab3c17bffe320906cb217e1ef8d840a2c188a4a133b53216f6f10acb6360981d"

const (
	// runnerResultMarker starts the line a node script prints its result
	// on: one JSON document. The pod's log has the script's other output
	// around it.
	runnerResultMarker = "K4ALL-RESULT "
	// runnerScriptEnv carries the script into the pod.
	runnerScriptEnv = "K4ALL_SCRIPT"
	// runnerContainer is the pod's one container.
	runnerContainer = "runner"
)

// NodeRunner runs a shell script on a node and gets one JSON document
// back: a privileged pod on the host's network and PIDs, pinned to the
// node, that enters the host's namespaces with nsenter and runs the script
// with the host's /bin/sh and the host's tools. Nothing is installed on
// the node. The network tests and the node firewall use it.
type NodeRunner struct {
	Client client.Client
	// Namespace is where the pods run: the operator's.
	Namespace string
	// Image is the pods' image (DefaultNodeRunnerImage when empty).
	Image string
	// Logs reads a pod's log.
	Logs func(ctx context.Context, namespace, pod string) (string, error)
}

// PodLogs reads pod logs through the API server, for NodeRunner.Logs.
func PodLogs(config *rest.Config) (func(ctx context.Context, namespace, pod string) (string, error), error) {
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, namespace, pod string) (string, error) {
		raw, err := clientset.CoreV1().Pods(namespace).GetLogs(pod, &corev1.PodLogOptions{Container: runnerContainer}).DoRaw(ctx)
		return string(raw), err
	}, nil
}

func (r *NodeRunner) image() string {
	if r.Image != "" {
		return r.Image
	}
	return DefaultNodeRunnerImage
}

// pod is the pod that runs script on node. deadline is how long it may
// run, in seconds; labels tell whose it is. Its controller is the node:
// a pod without one makes a drain refuse the node (k4all#99).
func (r *NodeRunner) pod(name string, node *corev1.Node, script string, labels map[string]string, deadline int64) *corev1.Pod {
	privileged, grace := true, int64(20)
	all := map[string]string{k4allv1alpha1.NetworkManagedByLabel: labelTrue, managedByLabel: managedByK4all}
	for k, v := range labels {
		all[k] = v
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: r.Namespace, Labels: all,
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: node.Name, UID: node.UID, Controller: ptr.To(true)}}},
		Spec: corev1.PodSpec{
			NodeName:      node.Name,
			HostNetwork:   true,
			HostPID:       true,
			RestartPolicy: corev1.RestartPolicyNever,
			// Any node, whatever its taints: also a control plane, a node
			// that is cordoned or not ready.
			Tolerations:                   []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			ActiveDeadlineSeconds:         &deadline,
			TerminationGracePeriodSeconds: &grace,
			Containers: []corev1.Container{{
				Name:  runnerContainer,
				Image: r.image(),
				// PID 1 is the host's: its mount, UTS, network and IPC
				// namespaces are the node's. exec, so the script gets the
				// pod's TERM and cleans up after itself.
				Command: []string{"/bin/sh", "-c", `exec nsenter -t 1 -m -u -n -i -- /bin/sh -c "$` + runnerScriptEnv + `"`},
				Env:     []corev1.EnvVar{{Name: runnerScriptEnv, Value: script}},
				// SELinux lets only a privileged container into the host.
				SecurityContext:          &corev1.SecurityContext{Privileged: &privileged},
				TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
			}},
		},
	}
}

// podWithInput is pod, with the value of one key of a Secret in the
// runner's namespace on the script's standard input. The value is a file
// of the pod's: it is neither in the pod's spec nor in a command line.
func (r *NodeRunner) podWithInput(pod *corev1.Pod, secret, key string) *corev1.Pod {
	const volume, dir = "input", "/k4all-input"
	c := &pod.Spec.Containers[0]
	c.Command[len(c.Command)-1] += " < " + dir + "/" + key
	c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: volume, MountPath: dir, ReadOnly: true})
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: volume, VolumeSource: corev1.VolumeSource{
		Secret: &corev1.SecretVolumeSource{SecretName: secret, DefaultMode: ptr.To(int32(0o400)),
			Items: []corev1.KeyToPath{{Key: key, Path: key}}}}})
	return pod
}

// runnerOutcome is what became of a node script.
type runnerOutcome struct {
	// result is the JSON the script printed; "" when it has printed none
	// (yet).
	result string
	// ended: the pod is over, or gone; why says how, without a result.
	ended bool
	why   string
}

// outcome reads what a runner pod's script printed so far.
func (r *NodeRunner) outcome(ctx context.Context, pod *corev1.Pod) runnerOutcome {
	out := runnerOutcome{}
	switch pod.Status.Phase {
	case corev1.PodPending, "":
		out.why = "the pod has not started: " + podWaitingReason(pod)
		return out
	case corev1.PodSucceeded, corev1.PodFailed:
		out.ended = true
		out.why = fmt.Sprintf("the pod ended (%s) without a result", strings.ToLower(string(pod.Status.Phase)))
		if pod.Status.Reason != "" {
			out.why += ": " + pod.Status.Reason
		}
	}
	for _, c := range pod.Status.ContainerStatuses {
		if t := c.State.Terminated; t != nil {
			if result, ok := runnerResult(t.Message); ok {
				out.result = result
				return out
			}
		}
	}
	if r.Logs == nil {
		return out
	}
	logs, err := r.Logs(ctx, pod.Namespace, pod.Name)
	if err != nil {
		if out.why == "" {
			out.why = "its log cannot be read: " + err.Error()
		}
		return out
	}
	if result, ok := runnerResult(logs); ok {
		out.result = result
	} else if out.ended {
		if last := lastLine(logs); last != "" {
			out.why += ": " + last
		}
	}
	return out
}

// podWaitingReason says why a pod that has not started waits.
func podWaitingReason(pod *corev1.Pod) string {
	for _, c := range pod.Status.ContainerStatuses {
		if w := c.State.Waiting; w != nil && w.Reason != "" {
			return strings.TrimSpace(w.Reason + " " + w.Message)
		}
	}
	for _, c := range pod.Status.Conditions {
		if c.Status == corev1.ConditionFalse && c.Message != "" {
			return c.Message
		}
	}
	return "it waits for its node's kubelet"
}

// runnerResult is the JSON a node script printed, the last one in its
// output.
func runnerResult(output string) (string, bool) {
	result, found := "", false
	for _, line := range strings.Split(output, "\n") {
		if i := strings.Index(line, runnerResultMarker); i >= 0 {
			result, found = strings.TrimSpace(line[i+len(runnerResultMarker):]), true
		}
	}
	return result, found
}

// lastLine is the last line of an output that is not empty, cut short.
func lastLine(output string) string {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	if len(last) > 300 {
		last = last[:300]
	}
	return last
}

// deletePods deletes the runner pods with labels. A pod's script gets TERM
// and removes what it made on the node.
func (r *NodeRunner) deletePods(ctx context.Context, labels map[string]string) error {
	pods := &corev1.PodList{}
	if err := r.Client.List(ctx, pods, client.InNamespace(r.Namespace), client.MatchingLabels(labels)); err != nil {
		return err
	}
	for i := range pods.Items {
		if err := r.Client.Delete(ctx, &pods.Items[i]); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// shQuote quotes a value for the shell. What reaches a node script is
// checked before (names, addresses and numbers only); the quotes are the
// second fence.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
