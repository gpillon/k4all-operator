package engine

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"helm.sh/helm/v3/pkg/chart"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// gpillon/k4all-operator#176: a component said Installed when its apply
// returned, before its pods ran. These tests are the reading of a workload's
// rollout that Installed now waits for.

var probeSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "probe"}}

// rolledOutDeployment is a Deployment of n replicas that is rolled out.
func rolledOutDeployment(n int32) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "probe", Name: "web", Generation: 3},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(n), Selector: probeSelector},
		Status: appsv1.DeploymentStatus{
			ObservedGeneration: 3, Replicas: n, UpdatedReplicas: n, ReadyReplicas: n, AvailableReplicas: n,
		},
	}
}

// pastProgressDeadline is the condition of a Deployment whose rollout made
// no progress for its progressDeadlineSeconds.
var pastProgressDeadline = []appsv1.DeploymentCondition{
	{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded"},
}

// mayLack is a rolling update during which unavailable replicas may be
// unavailable.
func mayLack(unavailable intstr.IntOrString) appsv1.DeploymentStrategy {
	return appsv1.DeploymentStrategy{
		Type:          appsv1.RollingUpdateDeploymentStrategyType,
		RollingUpdate: &appsv1.RollingUpdateDeployment{MaxUnavailable: &unavailable},
	}
}

func TestDeploymentWaits(t *testing.T) {
	for name, c := range map[string]struct {
		change func(d *appsv1.Deployment)
		want   string
	}{
		"rolled out": {func(*appsv1.Deployment) {}, ""},
		"no replicas asked for": {func(d *appsv1.Deployment) {
			d.Spec.Replicas = ptr.To(int32(0))
			d.Status = appsv1.DeploymentStatus{ObservedGeneration: 3}
		}, ""},
		// The apply bumped the generation; the counts are still the old
		// rollout's and say nothing yet.
		"the last change is not seen": {func(d *appsv1.Deployment) { d.Generation = 4 },
			notSeenYet},
		"new pods not created": {func(d *appsv1.Deployment) { d.Status.UpdatedReplicas = 1 },
			"1 of 2 replicas are updated"},
		"old pods still there": {func(d *appsv1.Deployment) { d.Status.Replicas = 3 },
			"old replicas not terminated yet: 1"},
		"new pods not available": {func(d *appsv1.Deployment) { d.Status.AvailableReplicas = 0 },
			"0 of 2 updated replicas are available"},
		// A deadline that passed is said next to the counts that are wrong.
		"new pods not available, past the progress deadline": {func(d *appsv1.Deployment) {
			d.Status.AvailableReplicas = 0
			d.Status.Conditions = pastProgressDeadline
		}, "0 of 2 updated replicas are available (it exceeded its progress deadline)"},
		// cilium-operator on a cluster of one node: two replicas that the
		// chart keeps on different nodes, one may be unavailable. The second
		// is Pending for good, and so is the deadline.
		"one of two may be unavailable, one is": {func(d *appsv1.Deployment) {
			d.Spec.Strategy = mayLack(intstr.FromString("50%"))
			d.Status.AvailableReplicas = 1
			d.Status.Conditions = pastProgressDeadline
		}, ""},
		"one of two may be unavailable, both are": {func(d *appsv1.Deployment) {
			d.Spec.Strategy = mayLack(intstr.FromString("50%"))
			d.Status.AvailableReplicas = 0
		}, "0 of 2 updated replicas are available, it needs 1"},
		// The old pod is what is available: the new revision does not run.
		"one of two may be unavailable, an old pod is left": {func(d *appsv1.Deployment) {
			d.Spec.Strategy = mayLack(intstr.FromString("50%"))
			d.Status.Replicas, d.Status.AvailableReplicas = 3, 1
		}, "old replicas not terminated yet: 1"},
		// A percentage is rounded down: 25% of two replicas is none.
		"a quarter of two may be unavailable, one is": {func(d *appsv1.Deployment) {
			d.Spec.Strategy = mayLack(intstr.FromString("25%"))
			d.Status.AvailableReplicas = 1
		}, "1 of 2 updated replicas are available"},
		// One pod at least runs the new revision, whatever may be unavailable.
		"all may be unavailable, all are": {func(d *appsv1.Deployment) {
			d.Spec.Strategy = mayLack(intstr.FromInt32(2))
			d.Status.AvailableReplicas = 0
		}, "0 of 2 updated replicas are available, it needs 1"},
		"all may be unavailable, one is": {func(d *appsv1.Deployment) {
			d.Spec.Strategy = mayLack(intstr.FromInt32(5))
			d.Status.AvailableReplicas = 1
		}, ""},
		// Recreate has no maxUnavailable, whatever the field says.
		"recreate, one of two available": {func(d *appsv1.Deployment) {
			d.Spec.Strategy = mayLack(intstr.FromInt32(1))
			d.Spec.Strategy.Type = appsv1.RecreateDeploymentStrategyType
			d.Status.AvailableReplicas = 1
		}, "1 of 2 updated replicas are available"},
	} {
		d := rolledOutDeployment(2)
		c.change(d)
		if got := deploymentWaits(d); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// cilium-operator on a cluster of one node, with the one replica the hook
// asks for there: the chart then renders a rolling update that may lack it,
// so the old pod goes before the new one starts. One pod of the new
// revision must still run.
func TestDeploymentWaits_OneReplicaThatMayBeUnavailable(t *testing.T) {
	for name, c := range map[string]struct {
		status appsv1.DeploymentStatus
		want   string
	}{
		"the new pod waits for the old one to go": {
			appsv1.DeploymentStatus{Replicas: 2, UpdatedReplicas: 1, AvailableReplicas: 1}, "old replicas not terminated yet: 1"},
		"the old pod is gone, the new one starts": {
			appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1}, "0 of 1 updated replicas are available"},
		"the new pod runs": {
			appsv1.DeploymentStatus{Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}, ""},
	} {
		d := rolledOutDeployment(1)
		d.Spec.Strategy = mayLack(intstr.FromString("100%"))
		c.status.ObservedGeneration = d.Generation
		d.Status = c.status
		if got := deploymentWaits(d); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestDaemonSetWaits(t *testing.T) {
	rolledOut := func() *appsv1.DaemonSet {
		return &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Namespace: "probe", Name: "agent", Generation: 2},
			Spec:       appsv1.DaemonSetSpec{Selector: probeSelector},
			Status: appsv1.DaemonSetStatus{
				ObservedGeneration: 2, DesiredNumberScheduled: 3, UpdatedNumberScheduled: 3, NumberReady: 3, NumberAvailable: 3,
			},
		}
	}
	for name, c := range map[string]struct {
		change func(d *appsv1.DaemonSet)
		want   string
	}{
		"rolled out": {func(*appsv1.DaemonSet) {}, ""},
		// No node takes its pods: nothing to wait for.
		"no node": {func(d *appsv1.DaemonSet) { d.Status = appsv1.DaemonSetStatus{ObservedGeneration: 2} }, ""},
		"the last change is not seen": {func(d *appsv1.DaemonSet) { d.Generation = 3 },
			notSeenYet},
		"pods of the old revision": {func(d *appsv1.DaemonSet) { d.Status.UpdatedNumberScheduled = 1 },
			"1 of 3 pods are updated"},
		"pods not available": {func(d *appsv1.DaemonSet) { d.Status.NumberAvailable = 2 },
			"2 of 3 pods are available"},
		// OnDelete: the controller replaces no pod, so old pods are not
		// waited for; pods that do not run still are.
		"OnDelete, pods of the old revision": {func(d *appsv1.DaemonSet) {
			d.Spec.UpdateStrategy.Type = appsv1.OnDeleteDaemonSetStrategyType
			d.Status.UpdatedNumberScheduled = 0
		}, ""},
		"OnDelete, pods not available": {func(d *appsv1.DaemonSet) {
			d.Spec.UpdateStrategy.Type = appsv1.OnDeleteDaemonSetStrategyType
			d.Status.NumberAvailable = 0
		}, "0 of 3 pods are available"},
	} {
		d := rolledOut()
		c.change(d)
		if got := daemonSetWaits(d); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestStatefulSetWaits(t *testing.T) {
	const oldRevision = "db-1"
	rolledOut := func() *appsv1.StatefulSet {
		return &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Namespace: "probe", Name: "db", Generation: 2},
			Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To(int32(3)), Selector: probeSelector},
			Status: appsv1.StatefulSetStatus{
				ObservedGeneration: 2, Replicas: 3, ReadyReplicas: 3, UpdatedReplicas: 3,
				CurrentRevision: "db-2", UpdateRevision: "db-2",
			},
		}
	}
	for name, c := range map[string]struct {
		change func(s *appsv1.StatefulSet)
		want   string
	}{
		"rolled out": {func(*appsv1.StatefulSet) {}, ""},
		"the last change is not seen": {func(s *appsv1.StatefulSet) { s.Generation = 3 },
			notSeenYet},
		"pods not ready": {func(s *appsv1.StatefulSet) { s.Status.ReadyReplicas = 1 },
			"1 of 3 replicas are ready"},
		"pods of the old revision": {func(s *appsv1.StatefulSet) {
			s.Status.CurrentRevision, s.Status.UpdatedReplicas = oldRevision, 2
		}, "2 of 3 replicas are updated"},
		"a partition, its pods updated": {func(s *appsv1.StatefulSet) {
			s.Spec.UpdateStrategy.RollingUpdate = &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(int32(2))}
			s.Status.CurrentRevision, s.Status.UpdatedReplicas = oldRevision, 1
		}, ""},
		"a partition, its pods not updated": {func(s *appsv1.StatefulSet) {
			s.Spec.UpdateStrategy.RollingUpdate = &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(int32(1))}
			s.Status.CurrentRevision, s.Status.UpdatedReplicas = oldRevision, 1
		}, "1 of 2 replicas are updated"},
		"OnDelete, pods of the old revision": {func(s *appsv1.StatefulSet) {
			s.Spec.UpdateStrategy.Type = appsv1.OnDeleteStatefulSetStrategyType
			s.Status.CurrentRevision, s.Status.UpdatedReplicas = oldRevision, 0
		}, ""},
	} {
		s := rolledOut()
		c.change(s)
		if got := statefulSetWaits(s); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// probePod is a pod of the probe workloads, created at age before now.
func probePod(name string, age time.Duration, change func(p *corev1.Pod)) *corev1.Pod {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "probe", Name: name, Labels: probeSelector.MatchLabels,
		CreationTimestamp: metav1.NewTime(time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC).Add(-age)),
	}}
	change(p)
	return p
}

func ready(p *corev1.Pod) {
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
}

func waitingWith(reason, image string) func(p *corev1.Pod) {
	return func(p *corev1.Pod) {
		p.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: "web", Image: image, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}},
		}}
	}
}

func rolloutClient(objs ...client.Object) client.Client {
	return fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(objs...).Build()
}

var webDeployment = k4allv1alpha1.WorkloadReference{Kind: "Deployment", Namespace: "probe", Name: "web"}

// The message names the workload, what it waits for, and why its pod does
// not start: this is what an admin reads when a release is not Ready.
func TestRolloutStatus_NamesTheWorkloadAndItsPodsReason(t *testing.T) {
	d := rolledOutDeployment(1)
	d.Status.AvailableReplicas, d.Status.ReadyReplicas = 0, 0
	c := rolloutClient(d,
		probePod("web-old", time.Hour, ready),
		probePod("web-new", time.Minute, waitingWith("ImagePullBackOff", "registry.example/web:v9")),
		// Not of this workload: its reason is not this rollout's.
		&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "probe", Name: "other", Labels: map[string]string{"app": "other"}},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name: "x", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}}}}},
	)

	done, waiting, _ := RolloutStatus(context.Background(), c, []k4allv1alpha1.WorkloadReference{webDeployment})
	want := "deployment probe/web: 0 of 1 updated replicas are available; " +
		"pod web-new: container web: ImagePullBackOff (image registry.example/web:v9)"
	if done || waiting != want {
		t.Fatalf("done %t, waiting %q\nwant %q", done, waiting, want)
	}
}

func TestRolloutStatus(t *testing.T) {
	ctx := context.Background()
	late := rolledOutDeployment(2)
	late.Status.UpdatedReplicas = 0
	agent := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "probe", Name: "agent", Generation: 1},
		Spec:       appsv1.DaemonSetSpec{Selector: probeSelector},
		Status:     appsv1.DaemonSetStatus{ObservedGeneration: 1, DesiredNumberScheduled: 2, UpdatedNumberScheduled: 2, NumberAvailable: 1},
	}
	agentRef := k4allv1alpha1.WorkloadReference{Kind: "DaemonSet", Namespace: "probe", Name: "agent"}

	if done, waiting, _ := RolloutStatus(ctx, rolloutClient(rolledOutDeployment(2)), []k4allv1alpha1.WorkloadReference{webDeployment}); !done || waiting != "" {
		t.Errorf("a rolled out Deployment: done %t, waiting %q", done, waiting)
	}
	if done, waiting, _ := RolloutStatus(ctx, rolloutClient(), nil); !done || waiting != "" {
		t.Errorf("no workload: done %t, waiting %q", done, waiting)
	}
	// A workload that was applied and is not there cannot be rolled out.
	if done, waiting, _ := RolloutStatus(ctx, rolloutClient(), []k4allv1alpha1.WorkloadReference{webDeployment}); done ||
		waiting != "deployment probe/web: it is not in the cluster" {
		t.Errorf("a Deployment that is gone: done %t, waiting %q", done, waiting)
	}
	// One that is rolled out does not hide one that is not, and the message
	// names the first that waits and counts the others.
	done, waiting, _ := RolloutStatus(ctx, rolloutClient(rolledOutDeployment(2), agent),
		[]k4allv1alpha1.WorkloadReference{webDeployment, agentRef})
	if done || waiting != "daemonset probe/agent: 1 of 2 pods are available" {
		t.Errorf("a DaemonSet behind a rolled out Deployment: done %t, waiting %q", done, waiting)
	}
	done, waiting, _ = RolloutStatus(ctx, rolloutClient(late, agent), []k4allv1alpha1.WorkloadReference{webDeployment, agentRef})
	if done || waiting != "deployment probe/web: 0 of 2 replicas are updated (and 1 more not rolled out)" {
		t.Errorf("two workloads that wait: done %t, waiting %q", done, waiting)
	}
}

// Only a pod that says why it cannot start is quoted: one that is being
// created, or is ready, or is going away, says nothing about the rollout.
func TestPodProblem(t *testing.T) {
	ctx := context.Background()
	// The scheduler's message on one line, cut to podProblemLimit.
	const unschedulableStart = "0/1 nodes are available: 1 Insufficient memory. "
	unschedulable := func(p *corev1.Pod) {
		p.Status.Conditions = []corev1.PodCondition{{
			Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable",
			Message: "0/1 nodes are available:\n 1 Insufficient memory. " + strings.Repeat("x", 300),
		}}
	}
	going := func(p *corev1.Pod) {
		waitingWith("CrashLoopBackOff", "web:v1")(p)
		p.DeletionTimestamp, p.Finalizers = ptr.To(metav1.Now()), []string{"probe/keep"}
	}
	initWaits := func(p *corev1.Pod) {
		p.Status.InitContainerStatuses = []corev1.ContainerStatus{{
			Name: "setup", Image: "setup:v1", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ErrImagePull"}},
		}}
	}
	for name, c := range map[string]struct {
		pods []client.Object
		want string
	}{
		"no pod":              {nil, ""},
		"a pod being created": {[]client.Object{probePod("a", time.Minute, waitingWith("ContainerCreating", "web:v1"))}, ""},
		"a ready pod":         {[]client.Object{probePod("a", time.Minute, ready)}, ""},
		"a pod going away":    {[]client.Object{probePod("a", time.Minute, going)}, ""},
		"the newest pod that says why": {[]client.Object{
			probePod("old", time.Hour, waitingWith("CrashLoopBackOff", "web:v1")),
			probePod("new", time.Minute, waitingWith("ErrImagePull", "web:v2")),
		}, "pod new: container web: ErrImagePull (image web:v2)"},
		"an init container": {[]client.Object{probePod("a", time.Minute, initWaits)},
			"pod a: container setup: ErrImagePull (image setup:v1)"},
		"a pod no node takes": {[]client.Object{probePod("a", time.Minute, unschedulable)},
			"pod a: Unschedulable: " + unschedulableStart + strings.Repeat("x", podProblemLimit-len(unschedulableStart)) + "..."},
	} {
		if got := podProblem(ctx, rolloutClient(c.pods...), "probe", probeSelector); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
	// A workload without a selector has no pods to quote: every pod of the
	// namespace would match.
	all := rolloutClient(probePod("a", time.Minute, waitingWith("ErrImagePull", "web:v2")))
	for name, selector := range map[string]*metav1.LabelSelector{"none": nil, "empty": {}} {
		if got := podProblem(ctx, all, "probe", selector); got != "" {
			t.Errorf("selector %s: %q, want nothing", name, got)
		}
	}
}

const workloadsManifest = `apiVersion: v1
kind: ConfigMap
metadata:
  name: settings
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
---
apiVersion: apps/v1
kind: DaemonSet
metadata:
  name: agent
  namespace: kube-system
---
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: db
---
apiVersion: batch/v1
kind: Job
metadata:
  name: setup
---
apiVersion: example.com/v1
kind: Deployment
metadata:
  name: not-a-workload
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
`

// The workloads of an apply are its Deployments, StatefulSets and
// DaemonSets of the apps group, each once, in the component's namespace
// when they name none.
func TestWorkloadsOf(t *testing.T) {
	objects, err := decodeMultiDoc([]byte(workloadsManifest))
	if err != nil {
		t.Fatal(err)
	}
	want := []k4allv1alpha1.WorkloadReference{
		{Kind: "Deployment", Namespace: "probe", Name: "web"},
		{Kind: "DaemonSet", Namespace: "kube-system", Name: "agent"},
		{Kind: "StatefulSet", Namespace: "probe", Name: "db"},
	}
	if got := workloadsOf(objects, "probe"); !reflect.DeepEqual(got, want) {
		t.Errorf("workloadsOf: %v, want %v", got, want)
	}
	if got := helmWorkloads("# Source: probe/templates/all.yaml\n"+workloadsManifest, "probe"); !reflect.DeepEqual(got, want) {
		t.Errorf("helmWorkloads: %v, want %v", got, want)
	}
	if got := helmWorkloads("", "probe"); got != nil {
		t.Errorf("an empty release names %v, want no workload", got)
	}
}

// A Helm install and an upgrade both name the workloads of the revision
// they wrote, from the release Helm stored: the chart's last version, not
// the one before.
func TestHelmReleaseWorkloads_AreThoseOfTheLastRevision(t *testing.T) {
	h := helmWith(t)
	cfg := testConfig(t, h)
	spec := k4allv1alpha1.ComponentSpec{Type: k4allv1alpha1.ComponentTypeHelm, Namespace: "probe", Version: "1.0.0"}
	workload := func(kind, name string) *chart.Chart {
		return &chart.Chart{
			Metadata: &chart.Metadata{APIVersion: chart.APIVersionV2, Name: "probe", Version: spec.Version},
			Templates: []*chart.File{{Name: "templates/workload.yaml", Data: []byte(
				"apiVersion: apps/v1\nkind: " + kind + "\nmetadata:\n  name: " + name + "\n")}},
		}
	}
	for _, step := range []struct {
		version string
		chart   *chart.Chart
		want    k4allv1alpha1.WorkloadReference
	}{
		{"1.0.0", workload("Deployment", "web"), k4allv1alpha1.WorkloadReference{Kind: "Deployment", Namespace: "probe", Name: "web"}},
		{"1.1.0", workload("DaemonSet", "agent"), k4allv1alpha1.WorkloadReference{Kind: "DaemonSet", Namespace: "probe", Name: "agent"}},
	} {
		spec.Version = step.version
		if err := h.installOrUpgrade(context.Background(), cfg, "probe", spec, step.chart, nil, false); err != nil {
			t.Fatalf("chart %s: %v", step.version, err)
		}
		got, err := h.releaseWorkloads(cfg, "probe", "probe")
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, []k4allv1alpha1.WorkloadReference{step.want}) {
			t.Errorf("chart %s: workloads %v, want %v", step.version, got, step.want)
		}
	}
	if _, err := h.releaseWorkloads(cfg, "no-such-release", "probe"); err == nil {
		t.Error("a release that is not stored names its workloads: want an error")
	}
}

// The DaemonSet "agent" on three nodes, at its second revision.
const (
	agentOld = "agent-old"
	agentNew = "agent-new"
)

var agentUID = types.UID("agent-uid")

func agentOwner() []metav1.OwnerReference {
	return []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "DaemonSet", Name: "agent", UID: agentUID, Controller: ptr.To(true)}}
}

// agentDaemonSet takes a pod on three nodes; updated and available are the
// counts of its status.
func agentDaemonSet(updated, available int32) *appsv1.DaemonSet {
	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "probe", Name: "agent", UID: agentUID, Generation: 2},
		Spec:       appsv1.DaemonSetSpec{Selector: probeSelector},
		Status: appsv1.DaemonSetStatus{
			ObservedGeneration: 2, DesiredNumberScheduled: 3, CurrentNumberScheduled: 3,
			UpdatedNumberScheduled: updated, NumberReady: available, NumberAvailable: available,
		},
	}
}

func agentRevision(hash string, revision int64) *appsv1.ControllerRevision {
	return &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "probe", Name: hash, OwnerReferences: agentOwner(),
			Labels: map[string]string{"app": "probe", appsv1.DefaultDaemonSetUniqueLabelKey: hash},
		},
		Revision: revision,
	}
}

// agentPod is the agent's pod on node, of the revision hash.
func agentPod(node, hash string, ready bool) *corev1.Pod {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "probe", Name: "agent-" + node, OwnerReferences: agentOwner(),
			Labels: map[string]string{"app": "probe", appsv1.DefaultDaemonSetUniqueLabelKey: hash},
		},
		Spec: corev1.PodSpec{NodeName: node},
		Status: corev1.PodStatus{Conditions: []corev1.PodCondition{
			{Type: corev1.PodReady, Status: status, LastTransitionTime: metav1.NewTime(time.Now().Add(-time.Hour))},
		}},
	}
}

// notTheAgents is obj with the agent's labels, and no owner.
func notTheAgents(obj client.Object) client.Object {
	obj.SetName(obj.GetName() + "-of-another")
	obj.SetOwnerReferences(nil)
	return obj
}

func beingDeleted(pod *corev1.Pod) *corev1.Pod {
	pod.DeletionTimestamp, pod.Finalizers = ptr.To(metav1.Now()), []string{"probe/keep"}
	return pod
}

// clusterNode is a node whose Ready condition is ready.
func clusterNode(name string, ready corev1.ConditionStatus) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: ready}}},
	}
}

// A node that is down (in maintenance, powered off) does not hold the
// rollout of a DaemonSet: its pod cannot be replaced until it is back, and
// its component must not be Failed for that. Every node that is up must
// still run an available pod of the last revision.
func TestRolloutStatus_ADaemonSetDoesNotWaitForANodeThatIsDown(t *testing.T) {
	agent := []k4allv1alpha1.WorkloadReference{{Kind: "DaemonSet", Namespace: "probe", Name: "agent"}}
	up, down, notReady := corev1.ConditionTrue, corev1.ConditionUnknown, corev1.ConditionFalse
	revisions := []client.Object{agentRevision(agentOld, 1), agentRevision(agentNew, 2)}
	strict := "daemonset probe/agent: 2 of 3 pods are updated"
	for name, c := range map[string]struct {
		ds      *appsv1.DaemonSet
		objects []client.Object
		want    string
	}{
		"one node down with its old pod, the others rolled out": {
			agentDaemonSet(2, 2), []client.Object{
				clusterNode("a", up), clusterNode("b", up), clusterNode("c", down),
				agentPod("a", agentNew, true), agentPod("b", agentNew, true), agentPod("c", agentOld, false),
			}, ""},
		// Its own revisions tell the last one, not another controller's
		// with the same labels.
		"one node down, a later revision of another controller": {
			agentDaemonSet(2, 2), []client.Object{
				clusterNode("a", up), clusterNode("b", up), clusterNode("c", down),
				agentPod("a", agentNew, true), agentPod("b", agentNew, true), agentPod("c", agentOld, false),
				notTheAgents(agentRevision("another", 9)),
			}, ""},
		"one node down, the new pod on a node that is up is another controller's": {
			agentDaemonSet(1, 2), []client.Object{
				clusterNode("a", up), clusterNode("b", up), clusterNode("c", down),
				agentPod("a", agentNew, true), agentPod("b", agentOld, true), agentPod("c", agentOld, false),
				notTheAgents(agentPod("b", agentNew, true)),
			}, "daemonset probe/agent: 1 of 2 pods on the nodes that are up are updated and available (nodes that are down: 1)"},
		"one node down, the new pod of a node that is up is being deleted": {
			agentDaemonSet(2, 1), []client.Object{
				clusterNode("a", up), clusterNode("b", up), clusterNode("c", down),
				agentPod("a", agentNew, true), beingDeleted(agentPod("b", agentNew, true)), agentPod("c", agentOld, false),
			}, "daemonset probe/agent: 1 of 2 pods on the nodes that are up are updated and available (nodes that are down: 1)"},
		"one node down, a node that is up runs the old pod": {
			agentDaemonSet(1, 2), []client.Object{
				clusterNode("a", up), clusterNode("b", up), clusterNode("c", down),
				agentPod("a", agentNew, true), agentPod("b", agentOld, true), agentPod("c", agentOld, false),
			}, "daemonset probe/agent: 1 of 2 pods on the nodes that are up are updated and available (nodes that are down: 1)"},
		"one node down, the new pod of a node that is up is not ready": {
			agentDaemonSet(2, 1), []client.Object{
				clusterNode("a", up), clusterNode("b", up), clusterNode("c", down),
				agentPod("a", agentNew, true), agentPod("b", agentNew, false), agentPod("c", agentOld, false),
			}, "daemonset probe/agent: 1 of 2 pods on the nodes that are up are updated and available (nodes that are down: 1)"},
		// A first install: every node says it is not ready until the CNI's
		// own DaemonSet runs on it. Those nodes are waited for.
		"a node that says itself it is not ready is waited for": {
			agentDaemonSet(2, 2), []client.Object{
				clusterNode("a", up), clusterNode("b", up), clusterNode("c", notReady),
				agentPod("a", agentNew, true), agentPod("b", agentNew, true), agentPod("c", agentOld, false),
			}, strict},
		"every node is up: the counts are the answer": {
			agentDaemonSet(2, 2), []client.Object{
				clusterNode("a", up), clusterNode("b", up), clusterNode("c", up),
				agentPod("a", agentNew, true), agentPod("b", agentNew, true), agentPod("c", agentOld, true),
			}, strict},
		// The node that is down is another one: the node whose pod is
		// missing is up.
		"a node is down that does not take the pod": {
			agentDaemonSet(2, 2), []client.Object{
				clusterNode("a", up), clusterNode("b", up), clusterNode("c", up), clusterNode("other", down),
				agentPod("a", agentNew, true), agentPod("b", agentNew, true), agentPod("c", agentOld, false),
			}, strict},
		"every node that takes the pod is down": {
			agentDaemonSet(0, 0), []client.Object{
				clusterNode("a", down), clusterNode("b", down), clusterNode("c", down),
				agentPod("a", agentOld, false), agentPod("b", agentOld, false), agentPod("c", agentOld, false),
			}, "daemonset probe/agent: 0 of 3 pods are updated"},
		// The counts and the pods are still those of the rollout before.
		"one node down, the last change is not seen yet": {
			func() *appsv1.DaemonSet { d := agentDaemonSet(2, 2); d.Generation = 3; return d }(), []client.Object{
				clusterNode("a", up), clusterNode("b", up), clusterNode("c", down),
				agentPod("a", agentNew, true), agentPod("b", agentNew, true), agentPod("c", agentOld, false),
			}, "daemonset probe/agent: " + notSeenYet},
		"a pod on a node that should not run it": {
			func() *appsv1.DaemonSet { d := agentDaemonSet(2, 2); d.Status.NumberMisscheduled = 1; return d }(), []client.Object{
				clusterNode("a", up), clusterNode("b", up), clusterNode("c", down),
				agentPod("a", agentNew, true), agentPod("b", agentNew, true), agentPod("c", agentOld, false),
			}, strict},
		// OnDelete: the controller replaces no pod, the old ones count.
		"OnDelete, one node down, old pods available on the others": {
			func() *appsv1.DaemonSet {
				d := agentDaemonSet(0, 2)
				d.Spec.UpdateStrategy.Type = appsv1.OnDeleteDaemonSetStrategyType
				return d
			}(), []client.Object{
				clusterNode("a", up), clusterNode("b", up), clusterNode("c", down),
				agentPod("a", agentOld, true), agentPod("b", agentOld, true), agentPod("c", agentOld, false),
			}, ""},
	} {
		objects := append(append([]client.Object{c.ds}, revisions...), c.objects...)
		done, waiting, _ := RolloutStatus(context.Background(), rolloutClient(objects...), agent)
		if waiting != c.want || done != (c.want == "") {
			t.Errorf("%s: done %t, %q, want %q", name, done, waiting, c.want)
		}
	}

	// Without the last revision nobody can tell an old pod from a new one.
	done, waiting, _ := RolloutStatus(context.Background(), rolloutClient(agentDaemonSet(2, 2),
		clusterNode("a", up), clusterNode("b", up), clusterNode("c", down),
		agentPod("a", agentNew, true), agentPod("b", agentNew, true), agentPod("c", agentOld, false)), agent)
	if done || waiting != strict {
		t.Errorf("no revision to read: done %t, %q, want %q", done, waiting, strict)
	}
}

func TestPodAvailable(t *testing.T) {
	now := time.Now()
	pod := agentPod("a", agentNew, true)
	pod.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now.Add(-10 * time.Second))
	if !podAvailable(pod, 0, now) || !podAvailable(pod, 10, now) {
		t.Error("a pod ready for 10 s is available with minReadySeconds 0 and 10")
	}
	if podAvailable(pod, 11, now) {
		t.Error("a pod ready for 10 s is not available with minReadySeconds 11")
	}
	if podAvailable(agentPod("a", agentNew, false), 0, now) || podAvailable(&corev1.Pod{}, 0, now) {
		t.Error("a pod that is not ready is not available")
	}
}

// A workload that cannot be read (the API server answers with an error that
// is not "not found": a timeout, a role that lacks the read) is not rolled
// out, and is not gone either: the component must not be Installed, nor
// applied again, on an answer nobody got.
func TestRolloutStatus_AWorkloadThatCannotBeReadIsNotRolledOut(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(rolledOutDeployment(1)).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
				return errors.New("the server was unable to return a response in the time allotted")
			},
		}).Build()
	done, waiting, gone := RolloutStatus(context.Background(), c, []k4allv1alpha1.WorkloadReference{webDeployment})
	if done || gone || !strings.HasPrefix(waiting, "deployment probe/web: it cannot be read: ") {
		t.Fatalf("done %t, gone %t, waiting %q, want not done, not gone: it cannot be read", done, gone, waiting)
	}
}

// Only a workload that is not in the cluster is gone: one that waits for
// its pods is not, and one that is gone among others that are rolled out
// still is.
func TestRolloutStatus_TellsAWorkloadThatIsGone(t *testing.T) {
	ctx := context.Background()
	other := k4allv1alpha1.WorkloadReference{Kind: "Deployment", Namespace: "probe", Name: "other"}
	waiting := rolledOutDeployment(1)
	waiting.Status.AvailableReplicas = 0
	for name, c := range map[string]struct {
		objects []client.Object
		gone    bool
	}{
		"rolled out":             {[]client.Object{rolledOutDeployment(1)}, false},
		"waits for its pod":      {[]client.Object{waiting}, false},
		"not in the cluster":     {nil, true},
		"one of two is not here": {[]client.Object{rolledOutDeployment(1)}, true},
	} {
		refs := []k4allv1alpha1.WorkloadReference{webDeployment}
		if name == "one of two is not here" {
			refs = append(refs, other)
		}
		if _, _, gone := RolloutStatus(ctx, rolloutClient(c.objects...), refs); gone != c.gone {
			t.Errorf("%s: gone %t, want %t", name, gone, c.gone)
		}
	}

	// It is told wherever it stands among the workloads, and whatever the
	// others wait for: here it is the first of two.
	agent := k4allv1alpha1.WorkloadReference{Kind: "DaemonSet", Namespace: "probe", Name: "agent"}
	for name, second := range map[string]client.Object{
		"the first is gone, the second is rolled out":   agentDaemonSet(3, 3),
		"the first is gone, the second waits for a pod": agentDaemonSet(3, 2),
	} {
		refs := []k4allv1alpha1.WorkloadReference{webDeployment, agent}
		done, waits, gone := RolloutStatus(ctx, rolloutClient(second), refs)
		if done || !gone {
			t.Errorf("%s: done %t, gone %t (%s), want not done, and gone", name, done, gone, waits)
		}
	}
}

// A node that has not said anything yet (it just registered: no Ready
// condition at all) is not a node that is down. Its pod is expected to
// start, and the DaemonSet waits for it, as it waits for a node that says
// itself that it is not ready.
func TestRolloutStatus_ANodeWithoutAReadyConditionIsWaitedFor(t *testing.T) {
	agent := []k4allv1alpha1.WorkloadReference{{Kind: "DaemonSet", Namespace: "probe", Name: "agent"}}
	fresh := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "c"}}
	c := rolloutClient(agentDaemonSet(2, 2),
		agentRevision(agentOld, 1), agentRevision(agentNew, 2),
		clusterNode("a", corev1.ConditionTrue), clusterNode("b", corev1.ConditionTrue), fresh,
		agentPod("a", agentNew, true), agentPod("b", agentNew, true), agentPod("c", agentOld, false),
	)
	done, waiting, _ := RolloutStatus(context.Background(), c, agent)
	if want := "daemonset probe/agent: 2 of 3 pods are updated"; done || waiting != want {
		t.Fatalf("done %t, waiting %q, want not done: %s", done, waiting, want)
	}
}

// restartedPod is a pod of the probe's workloads whose init container and
// container have restarted that many times.
func restartedPod(name string, init, main int32) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "probe", Name: name, Labels: map[string]string{"app": "probe"}},
		Status: corev1.PodStatus{
			InitContainerStatuses: []corev1.ContainerStatus{{Name: "init", RestartCount: init}},
			ContainerStatuses:     []corev1.ContainerStatus{{Name: "main", RestartCount: main}, {Name: "sidecar"}},
		},
	}
}

// The restarts the second look compares: every container of every pod of
// the workloads, init containers too; not a pod on its way out, not a pod of
// something else.
func TestContainerRestarts(t *testing.T) {
	ctx := context.Background()
	refs := []k4allv1alpha1.WorkloadReference{webDeployment, {Kind: "DaemonSet", Namespace: "probe", Name: "agent"}}
	leaving := restartedPod("leaving", 0, 40)
	leaving.DeletionTimestamp, leaving.Finalizers = ptr.To(metav1.Now()), []string{"probe/keep"}
	stranger := restartedPod("stranger", 0, 50)
	stranger.Labels = map[string]string{"app": "another"}
	elsewhere := restartedPod("elsewhere", 0, 60)
	elsewhere.Namespace = "another"
	// The Deployment and the DaemonSet select the same pods here: each is
	// asked, so a pod counts once for each.
	c := rolloutClient(rolledOutDeployment(1), agentDaemonSet(3, 3),
		restartedPod("a", 2, 3), restartedPod("b", 0, 1), leaving, stranger, elsewhere)
	if got, err := ContainerRestarts(ctx, c, refs); err != nil || got != 12 {
		t.Errorf("restarts %d, %v; want 12: the init containers and the containers of the two pods, for each workload", got, err)
	}
	if got, err := ContainerRestarts(ctx, c, nil); err != nil || got != 0 {
		t.Errorf("no workload: restarts %d, %v; want 0", got, err)
	}

	// The pods of a StatefulSet are counted as those of the other kinds.
	db := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "probe", Name: "db"},
		Spec:       appsv1.StatefulSetSpec{Replicas: ptr.To(int32(1)), Selector: probeSelector},
	}
	dbRef := []k4allv1alpha1.WorkloadReference{{Kind: "StatefulSet", Namespace: "probe", Name: "db"}}
	if got, err := ContainerRestarts(ctx, rolloutClient(db, restartedPod("db-0", 1, 4)), dbRef); err != nil || got != 5 {
		t.Errorf("a StatefulSet: restarts %d, %v; want 5: the init container and the container of its pod", got, err)
	}

	// A workload without a selector never means every pod.
	open := rolledOutDeployment(1)
	open.Spec.Selector = &metav1.LabelSelector{}
	if got, err := ContainerRestarts(ctx, rolloutClient(open, restartedPod("a", 2, 3)), refs[:1]); err != nil || got != 0 {
		t.Errorf("a Deployment with an empty selector: restarts %d, %v; want 0", got, err)
	}

	// What cannot be read is an error, not "no restart".
	if _, err := ContainerRestarts(ctx, rolloutClient(), refs[:1]); err == nil {
		t.Error("a workload that is gone: no error")
	}
	unreadable := fake.NewClientBuilder().WithScheme(clientgoscheme.Scheme).WithObjects(rolledOutDeployment(1)).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return errors.New("pods is forbidden")
			},
		}).Build()
	if _, err := ContainerRestarts(ctx, unreadable, refs[:1]); err == nil || !strings.Contains(err.Error(), "the pods of deployment probe/web") {
		t.Errorf("pods that cannot be listed: %v, want an error that names the workload", err)
	}
}
