package hooks

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/operatorscheme"
)

// ciliumLab is a cluster whose Cilium k4all manages: an apply of the hook
// writes cilium-config as Helm does, and the clock is the test's.
type ciliumLab struct {
	t   *testing.T
	c   client.Client
	h   *CiliumHook
	now time.Time
	// writtenAt is when cilium-config was written before the first apply: the
	// fake API server does not say.
	writtenAt time.Time
}

func newCiliumLab(t *testing.T, objs ...client.Object) *ciliumLab {
	t.Helper()
	l := &ciliumLab{t: t, now: configChange}
	l.c = fake.NewClientBuilder().WithScheme(operatorscheme.New()).WithObjects(objs...).Build()
	l.h = NewCiliumHook(l.c, logr.Discard())
	l.h.now = func() time.Time { return l.now }
	return l
}

// writes is an apply that leaves cilium-config with data, the NetworkBridges
// bridges being named by k4all; it does not record it.
func (l *ciliumLab) writes(data map[string]string, bridges ...string) {
	l.t.Helper()
	l.h.bridges, l.h.bridgesRead = bridges, true
	l.h.remember(readCiliumConfig(l.t, l.c), nil)
	l.h.before.writtenAt = l.writtenAt
	setData(l.t, l.c, data)
}

// restarts is a new operator: it has seen no apply.
func (l *ciliumLab) restarts() {
	l.h = NewCiliumHook(l.c, logr.Discard())
	l.h.now = func() time.Time { return l.now }
}

func (l *ciliumLab) records() {
	l.t.Helper()
	if err := l.h.PostInstall(context.Background(), ciliumComponent, ciliumConfig(false, false)); err != nil {
		l.t.Fatal(err)
	}
}

// wait is what br0 waits for on a node.
func (l *ciliumLab) wait(node string) CiliumWait {
	l.t.Helper()
	return l.agents().BridgeWait("br0", node, false)
}

func (l *ciliumLab) agents() *CiliumAgents {
	l.t.Helper()
	a, err := ReadCiliumAgents(context.Background(), l.c, "", true, l.now)
	if err != nil {
		l.t.Fatal(err)
	}
	return a
}

// agentOn is a ready agent on a node, which read cilium-config at read.
func agentOn(node, uid string, read time.Time) *corev1.Pod {
	pod := ciliumAgent("cilium-"+uid, read)
	pod.UID, pod.Spec.NodeName = types.UID(uid), node
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	return pod
}

func recordedConfig(data map[string]string) *corev1.ConfigMap {
	return ciliumConfigMap(data, map[string]string{ciliumConfigHashAnnotation: configHash(data)})
}

func with(data map[string]string, pairs ...string) map[string]string {
	out := maps.Clone(data)
	for i := 0; i+1 < len(pairs); i += 2 {
		out[pairs[i]] = pairs[i+1]
	}
	return out
}

var plainConfig = map[string]string{ciliumDevicesKey: "", "enable-hubble": "false"}

// onBridge is plainConfig with br0 among the devices.
var onBridge = with(plainConfig, ciliumDevicesKey, "br0", ciliumForceDetectionKey, "true")

// k4all restarts an agent only when all it has not read is the bridges k4all
// put among the devices; anything else is named, and waits for an admin.
func TestCiliumAgents_RestartsOnlyForItsBridges(t *testing.T) {
	later := configChange.Add(time.Hour)
	written := func(cm *corev1.ConfigMap, at time.Time) *corev1.ConfigMap {
		when := metav1.NewTime(at)
		cm.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "helm", Operation: metav1.ManagedFieldsOperationUpdate, APIVersion: "v1",
			Time: &when, FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1(`{"f:data":{"f:devices":{}}}`)}}
		return cm
	}
	base := func() *corev1.ConfigMap { return written(recordedConfig(plainConfig), agentsStart.Add(-time.Hour)) }
	tests := []struct {
		name string
		cm   *corev1.ConfigMap
		// change applies what comes before the bridge is waited for.
		change func(l *ciliumLab)
		agent  *corev1.Pod
		step   CiliumStep
		want   string
	}{
		{name: "the bridge alone", cm: base(), change: func(l *ciliumLab) { l.writes(onBridge, "br0"); l.records() }, step: CiliumToRestart},
		{name: "another bridge too, one gone before", cm: base(), change: func(l *ciliumLab) {
			l.writes(with(onBridge, ciliumDevicesKey, "brold"), "brold")
			l.records()
			l.now = later
			l.writes(with(onBridge, ciliumDevicesKey, "br0 br1"), "br0", "br1")
			l.records()
		}, step: CiliumToRestart},
		{name: "the apply failed once after it wrote", cm: base(), change: func(l *ciliumLab) {
			l.writes(onBridge, "br0")
			l.writes(onBridge, "br0")
			l.records()
		}, step: CiliumToRestart},
		{name: "a setting in the same apply", cm: base(), change: func(l *ciliumLab) {
			l.writes(with(onBridge, "enable-hubble", "true"), "br0")
			l.records()
		}, step: CiliumWaits, want: "has not read other changes of kube-system/cilium-config either (enable-hubble)"},
		{name: "a setting before it", cm: base(), change: func(l *ciliumLab) {
			l.writes(with(plainConfig, "enable-hubble", "true"))
			l.records()
			l.now = later
			l.writes(with(onBridge, "enable-hubble", "true"), "br0")
			l.records()
		}, step: CiliumWaits, want: "(enable-hubble)"},
		{name: "a device of the admin's", cm: base(), change: func(l *ciliumLab) {
			l.writes(with(onBridge, ciliumDevicesKey, "eth9 br0"), "br0")
			l.records()
		}, step: CiliumWaits, want: "(devices)"},
		{name: "this operator did not see it before", cm: base(), change: func(l *ciliumLab) { setData(l.t, l.c, onBridge); l.records() },
			step: CiliumWaits, want: "some that k4all has no record of"},
		{name: "changed by hand before the apply", cm: base(), change: func(l *ciliumLab) {
			setData(l.t, l.c, with(plainConfig, "debug", "true"))
			l.writes(with(onBridge, "debug", "true"), "br0")
			l.records()
		}, step: CiliumWaits, want: "some that k4all has no record of"},
		{name: "an agent from before the configuration was first recorded", cm: written(recordedConfig(plainConfig), agentsStart.Add(time.Hour)),
			change: func(l *ciliumLab) { l.writes(onBridge, "br0"); l.records() }, step: CiliumWaits, want: "some that k4all has no record of"},
		{name: "a change an older operator recorded, with no keys", cm: func() *corev1.ConfigMap {
			cm := base()
			cm.Annotations[ciliumConfigChangedAtAnnotation] = agentsStart.Add(time.Hour).Format(time.RFC3339)
			return cm
		}(), change: func(l *ciliumLab) { l.writes(onBridge, "br0"); l.records() }, step: CiliumWaits, want: "no record of"},
		{name: "not written yet", cm: base(), change: func(*ciliumLab) {}, step: CiliumWaits, want: "k4all adds the bridge to the devices"},
		{name: "not recorded yet", cm: base(), change: func(l *ciliumLab) { l.writes(onBridge, "br0") }, step: CiliumWaits, want: "k4all has not recorded"},
		{name: "changed by hand after it", cm: base(), change: func(l *ciliumLab) {
			l.writes(onBridge, "br0")
			l.records()
			setData(l.t, l.c, with(onBridge, "debug", "true"))
		}, step: CiliumWaits, want: "undo one made by hand"},
		{name: "the agent read it", cm: base(), change: func(l *ciliumLab) { l.writes(onBridge, "br0"); l.records() }, agent: agentOn("n1", "a", later)},
		{name: "an agent that is not ready", cm: base(), change: func(l *ciliumLab) { l.writes(onBridge, "br0"); l.records() },
			agent: func() *corev1.Pod { p := agentOn("n1", "a", agentsStart); p.Status.Conditions = nil; return p }(),
			step:  CiliumWaits, want: "is not ready; k4all does not restart it"},
		{name: "an agent that read it, and is not ready", cm: base(), change: func(l *ciliumLab) { l.writes(onBridge, "br0"); l.records() },
			agent: func() *corev1.Pod { p := agentOn("n1", "a", later); p.Status.Conditions = nil; return p }(), step: CiliumWaits, want: "is not ready"},
		{name: "no agent", cm: base(), change: func(l *ciliumLab) { l.writes(onBridge, "br0"); l.records() }, agent: agentOn("n2", "a", later),
			step: CiliumWaits, want: "no Cilium agent runs on this node"},
		{name: "the agent's container started again in its pod", cm: base(), change: func(l *ciliumLab) { l.writes(onBridge, "br0"); l.records() },
			agent: func() *corev1.Pod {
				p := agentOn("n1", "a", later)
				p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: ciliumConfigContainer, State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{StartedAt: metav1.NewTime(agentsStart)}}}}
				return p
			}(), step: CiliumToRestart},
		{name: "a node registered with a pod address", cm: written(recordedConfig(with(plainConfig, ciliumPoolKey, "10.0.0.0/8")), agentsStart.Add(-time.Hour)),
			change: func(l *ciliumLab) { l.writes(with(onBridge, ciliumPoolKey, "10.0.0.0/8"), "br0"); l.records() },
			agent:  func() *corev1.Pod { p := agentOn("n1", "a", agentsStart); p.Status.HostIP = "10.0.1.7"; return p }(),
			step:   CiliumWaits, want: "registered with the address 10.0.1.7 of the pod network"},
		{name: "a DaemonSet being rolled out", cm: base(), change: func(l *ciliumLab) {
			l.writes(onBridge, "br0")
			l.records()
			ds := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "cilium"},
				Status: appsv1.DaemonSetStatus{DesiredNumberScheduled: 3, UpdatedNumberScheduled: 1}}
			if err := l.c.Create(context.Background(), ds); err != nil {
				l.t.Fatal(err)
			}
		}, step: CiliumWaits, want: "is being rolled out (1 of 3"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agent := tt.agent
			if agent == nil {
				agent = agentOn("n1", "a", agentsStart)
			}
			l := newCiliumLab(t, tt.cm, agent)
			l.writtenAt = dataWrittenAt(tt.cm)
			tt.change(l)
			got := l.wait("n1")
			if got.Step != tt.step || !strings.Contains(got.Message, tt.want) || (tt.step != CiliumKnows) != (got.Message != "") {
				t.Errorf("%+v, want %q with %q", got, tt.step, tt.want)
			}
			// The admin is asked for a restart only where k4all does not do it.
			if strings.Contains(got.Message, "rollout restart") != strings.Contains(got.Message, "has not read other changes") ||
				strings.Contains(got.Message, "rollout restart") != strings.HasSuffix(got.Message, retryNote) {
				t.Errorf("the command: %q", got.Message)
			}
		})
	}
}

// A restart is recorded before the pod goes, is over once the pod's
// successor is ready, whatever the node's clock says, and fails when that
// takes too long. The next operator reads the same.
func TestCiliumAgents_RestartOfAnAgent(t *testing.T) {
	ctx := context.Background()
	l := newCiliumLab(t, recordedConfig(plainConfig), agentOn("n1", "old", agentsStart), agentOn("n2", "other", agentsStart))
	l.writtenAt = agentsStart.Add(-time.Hour)
	l.writes(onBridge, "br0")
	l.records()
	both := []string{"n1", "n2"}
	if got := l.agents().Away(both, false); got != "" {
		t.Errorf("not ready: %q", got)
	}
	if err := l.agents().RestartAgent(ctx, l.c, "n1"); err != nil {
		t.Fatal(err)
	}
	// The release reconciler applies Cilium again as the agent goes, with
	// nothing new: what is recorded stays.
	before := maps.Clone(readCiliumConfig(t, l.c).Annotations)
	l.now = l.now.Add(time.Second)
	l.writes(onBridge, "br0")
	l.records()
	if after := readCiliumConfig(t, l.c).Annotations; !maps.Equal(before, after) || after[ciliumAgentRestartsAnnotation] == "" {
		t.Errorf("an apply that changed nothing: %v, was %v", after, before)
	}
	pods := &corev1.PodList{}
	if err := l.c.List(ctx, pods); err != nil || len(pods.Items) != 1 || pods.Items[0].Spec.NodeName != "n2" {
		t.Fatalf("the pods left: %v, %v", pods.Items, err)
	}
	if got := l.wait("n1"); got.Step != CiliumRestarting || !l.agents().RestartGoesOn("n1") {
		t.Errorf("without a pod: %+v", got)
	}
	if got := l.agents().Away(both, false); got != "the agent of node n1 is not ready" {
		t.Errorf("not ready: %q", got)
	}
	if got := l.wait("n2"); got.Step != CiliumToRestart {
		t.Errorf("the other node: %+v", got)
	}

	// The clock of the node is behind.
	fresh := agentOn("n1", "new", agentsStart)
	fresh.Status.Conditions = nil
	if err := l.c.Create(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	if got := l.wait("n1"); got.Step != CiliumRestarting {
		t.Errorf("before it is ready: %+v", got)
	}
	l.now = l.now.Add(CiliumAgentTimeout)
	got := l.wait("n1")
	if got.Step != CiliumFailed || !strings.Contains(got.Message, "The node's address has not moved") || !strings.Contains(got.Message, "logs cilium-new") ||
		l.agents().RestartGoesOn("n1") {
		t.Errorf("too late: %+v", got)
	}
	fresh.Status.Conditions = agentOn("n1", "new", agentsStart).Status.Conditions
	if err := l.c.Status().Update(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	if got := l.wait("n1"); got.Step != CiliumKnows {
		t.Errorf("once it is ready: %+v", got)
	}

	// The bridge goes and comes back: what the agent was restarted for is the
	// same data, and it may have started without the bridge meanwhile.
	l.now = l.now.Add(time.Hour)
	l.writes(plainConfig)
	l.records()
	l.now = l.now.Add(time.Hour)
	l.writes(onBridge, "br0")
	l.records()
	if got := l.wait("n1"); got.Step != CiliumToRestart {
		t.Errorf("the bridge is back: %+v", got)
	}
}

// The message of an agent that did not come back names the container that
// stops it, and a command that answers.
func TestWhyNotReady(t *testing.T) {
	status := func(name string, state corev1.ContainerState, last ...int32) corev1.ContainerStatus {
		c := corev1.ContainerStatus{Name: name, State: state}
		if len(last) > 0 {
			c.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{ExitCode: last[0]}
		}
		return c
	}
	running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	exited := func(code int32) corev1.ContainerState {
		return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code}}
	}
	waiting := func(reason string) corev1.ContainerState {
		return corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}
	}
	const describe, logs = "`kubectl -n kube-system describe pod cilium-x`", "`kubectl -n kube-system logs cilium-x -c "
	agent := status(ciliumAgentContainer, waiting("PodInitializing"))
	failing := "its init container mount-cgroup fails (exit code 1): see why with " + logs + "mount-cgroup`"
	tests := []struct {
		name       string
		init, main []corev1.ContainerStatus
		want       string
	}{
		{name: "an init container just failed", init: []corev1.ContainerStatus{status("config", exited(0)), status("mount-cgroup", exited(1)),
			status("clean", waiting("PodInitializing"))}, main: []corev1.ContainerStatus{agent}, want: failing},
		{name: "the same, before the next try", init: []corev1.ContainerStatus{status("config", exited(0)),
			status("mount-cgroup", waiting("CrashLoopBackOff"), 1)}, main: []corev1.ContainerStatus{agent}, want: failing},
		{name: "the same, at the next try", init: []corev1.ContainerStatus{status("config", exited(0)), status("mount-cgroup", running, 1)},
			main: []corev1.ContainerStatus{agent}, want: failing},
		{name: "an init container does not end", init: []corev1.ContainerStatus{status("config", running)}, main: []corev1.ContainerStatus{agent},
			want: "its init container config has not finished: see why with " + logs + "config`"},
		{name: "nothing has started", init: []corev1.ContainerStatus{status("config", waiting("ImagePullBackOff"))}, main: []corev1.ContainerStatus{agent},
			want: "its init container config has not started: see why with " + describe},
		{name: "no word of the kubelet", want: "its pod is not ready: see why with " + describe},
		{name: "the agent fails", init: []corev1.ContainerStatus{status("config", exited(0))},
			main: []corev1.ContainerStatus{status(ciliumAgentContainer, waiting("CrashLoopBackOff"), 2)},
			want: "its container cilium-agent fails (exit code 2): see why with " + logs + "cilium-agent`"},
		{name: "the agent runs", init: []corev1.ContainerStatus{status("config", exited(0))}, main: []corev1.ContainerStatus{status(ciliumAgentContainer, running)},
			want: "its container cilium-agent runs and is not ready: see why with " + logs + "cilium-agent`"},
	}
	for _, tt := range tests {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "cilium-x"}, Status: corev1.PodStatus{InitContainerStatuses: tt.init, ContainerStatuses: tt.main}}
		if got := whyNotReady("kube-system", pod); got != tt.want {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.want)
		}
	}
	if got := whyNotReady("kube-system", nil); !strings.Contains(got, "`kubectl -n kube-system describe ds/cilium`") {
		t.Errorf("without a pod: %q", got)
	}
}

// What keeps the addresses where they are: the agents and their DaemonSet,
// whoever restarts them, with or without k4all managing Cilium.
func TestCiliumAgents_Away(t *testing.T) {
	const notReady, rolling = "the agent of node n2 is not ready", "the DaemonSet kube-system/cilium is being rolled out (1 of 2 agents are up to date)"
	now := configChange.Add(time.Hour)
	ds := func(updated int32) *appsv1.DaemonSet {
		return &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "cilium"},
			Status: appsv1.DaemonSetStatus{DesiredNumberScheduled: 2, UpdatedNumberScheduled: updated}}
	}
	agent := func(node string, ready bool, since time.Duration) *corev1.Pod {
		pod := agentOn(node, node, agentsStart)
		pod.CreationTimestamp = metav1.NewTime(now.Add(-since))
		if !ready {
			pod.Status.Conditions[0].Status, pod.Status.Conditions[0].LastTransitionTime = corev1.ConditionFalse, pod.CreationTimestamp
		}
		return pod
	}
	const short, long = time.Minute, CiliumAgentTimeout + time.Minute
	tests := []struct {
		name string
		objs []client.Object
		// want is what an address that moves waits for, back what one that goes
		// back does.
		want, back string
	}{
		{name: "all ready", objs: []client.Object{ds(2), agent("n1", true, short), agent("n2", true, short)}},
		{name: "one starts", objs: []client.Object{ds(2), agent("n1", true, long), agent("n2", false, short)}, want: notReady, back: notReady},
		{name: "one does not come back", objs: []client.Object{ds(2), agent("n1", true, long), agent("n2", false, long)}, want: notReady},
		{name: "one starts in a rollout", objs: []client.Object{ds(1), agent("n1", true, long), agent("n2", false, short)},
			want: notReady + "; " + rolling, back: notReady + "; " + rolling},
		{name: "a rollout between two agents", objs: []client.Object{ds(1), agent("n1", true, long), agent("n2", true, short)}, want: rolling, back: rolling},
		{name: "a rollout that does not go on", objs: []client.Object{ds(1), agent("n1", true, long), agent("n2", true, long)}, want: rolling},
		{name: "no pod on a node", objs: []client.Object{ds(2), agent("n1", true, long)}, want: notReady},
		{name: "Cilium under other names"},
	}
	for _, tt := range tests {
		c := fake.NewClientBuilder().WithScheme(operatorscheme.New()).WithObjects(tt.objs...).Build()
		for _, managed := range []bool{true, false} {
			a, err := ReadCiliumAgents(context.Background(), c, "", managed, now)
			if err != nil {
				t.Fatal(err)
			}
			if got := a.Away([]string{"n1", "n2"}, false); got != tt.want {
				t.Errorf("%s, managed %t: %q, want %q", tt.name, managed, got, tt.want)
			}
			if got := a.Away([]string{"n1", "n2"}, true); got != tt.back {
				t.Errorf("%s, managed %t, back: %q, want %q", tt.name, managed, got, tt.back)
			}
		}
	}
	if got := (*CiliumAgents)(nil).Away([]string{"n1"}, false); got != "" {
		t.Errorf("without Cilium: %q", got)
	}
}

// cilium-config changed after it was read, or the pod is another: nothing is
// restarted on what is no longer so.
func TestCiliumAgents_RestartOnWhatWasRead(t *testing.T) {
	l := newCiliumLab(t, recordedConfig(onBridge), agentOn("n1", "old", agentsStart))
	read := l.agents()
	setData(t, l.c, with(onBridge, "debug", "true"))
	if err := read.RestartAgent(context.Background(), l.c, "n1"); err == nil {
		t.Error("restarted on a configuration that changed since")
	}
	if l.agents().pods["n1"] == nil {
		t.Error("the agent was deleted")
	}
}

// The component's message asks for a restart only where k4all does not do
// it, and says nothing of bridges that are gone.
func TestCiliumHook_MessageOfAgentsBehindOnBridges(t *testing.T) {
	ctx := context.Background()
	l := newCiliumLab(t, recordedConfig(plainConfig), agentOn("n1", "a", agentsStart), agentOn("n2", "b", configChange.Add(time.Minute)))
	message := func() string {
		t.Helper()
		_, err := l.h.Sync(ctx, ciliumComponent, k4allv1alpha1.ClusterConfigSpec{})
		var waiting Waiting
		if err != nil && !errors.As(err, &waiting) {
			t.Fatal(err)
		}
		return waiting.Reason
	}
	l.writtenAt = agentsStart.Add(-time.Hour)
	l.writes(onBridge, "br0")
	l.records()
	got, asks, err := l.h.staleMessage(ctx, ciliumComponent, readCiliumConfig(t, l.c), false)
	if err != nil || asks || !strings.HasPrefix(got, "1 of 2 Cilium agents started before 2026-11-28T10:30:00Z") || strings.Contains(got, "kubectl") {
		t.Errorf("with a bridge: %q, asks %t, %v", got, asks, err)
	}
	if got := message(); got != "" {
		t.Errorf("the component waits for a bridge, which may never come to that node: %q", got)
	}
	l.now = l.now.Add(time.Hour)
	l.writes(plainConfig)
	l.records()
	if got := message(); got != "" {
		t.Errorf("the bridge is gone: %q", got)
	}
	l.writes(with(plainConfig, "enable-hubble", "true"))
	l.records()
	if got := message(); !strings.HasPrefix(got, "2 of 2 Cilium agents run the configuration from before 2026-11-28T11:30:00Z") || !strings.Contains(got, restartCilium) {
		t.Errorf("another setting: %q", got)
	}
}

func TestCiliumAgentReady(t *testing.T) {
	starting, ready := agentOn("n1", "a", agentsStart), agentOn("n1", "a", agentsStart)
	starting.Status.Conditions = nil
	other := ready.DeepCopy()
	other.Labels = nil
	got := []bool{CiliumAgentReady.Update(event.UpdateEvent{ObjectOld: starting, ObjectNew: ready}),
		CiliumAgentReady.Update(event.UpdateEvent{ObjectOld: ready, ObjectNew: starting}),
		CiliumAgentReady.Update(event.UpdateEvent{ObjectOld: ready, ObjectNew: ready}),
		CiliumAgentReady.Update(event.UpdateEvent{ObjectOld: starting, ObjectNew: other})}
	if want := []bool{true, true, false, false}; !reflect.DeepEqual(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
}

// removal is what the agent of a node waits for once a bridge left the
// devices.
func (l *ciliumLab) removal(node string) CiliumWait {
	l.t.Helper()
	return l.agents().RemovalWait(node)
}

// After a bridge left the devices, k4all restarts the agents that have not
// read that, under the rules of a restart before a bridge takes an address:
// only when all an agent has not read is k4all's own list of bridges.
func TestCiliumAgents_RestartAfterABridgeLeftTheDevices(t *testing.T) {
	later := configChange.Add(time.Hour)
	base := func() *corev1.ConfigMap { return recordedConfig(plainConfig) }
	// left: br0 came at configChange, and left an hour later.
	left := func(l *ciliumLab) {
		l.writes(onBridge, "br0")
		l.records()
		l.now = later
		l.writes(plainConfig)
		l.records()
	}
	tests := []struct {
		name    string
		change  func(l *ciliumLab)
		agent   *corev1.Pod
		objects []client.Object
		step    CiliumStep
		want    string
	}{
		{name: "the bridge left", change: left, step: CiliumToRestart},
		{name: "a bridge came, and none left", change: func(l *ciliumLab) { l.writes(onBridge, "br0"); l.records() }},
		{name: "nothing changed", change: func(*ciliumLab) {}},
		{name: "one of two left", change: func(l *ciliumLab) {
			l.writes(with(onBridge, ciliumDevicesKey, "br0 br1"), "br0", "br1")
			l.records()
			l.now = later
			l.writes(onBridge, "br0")
			l.records()
		}, step: CiliumToRestart},
		{name: "a setting in the same apply", change: func(l *ciliumLab) {
			l.writes(onBridge, "br0")
			l.records()
			l.now = later
			l.writes(with(plainConfig, "enable-hubble", "true"))
			l.records()
		}, step: CiliumWaits, want: "has not read other changes of kube-system/cilium-config either (enable-hubble)"},
		// A key only cilium-operator reads (k4all restarts that one itself) is
		// nothing an agent has not read: the agent is still k4all's to restart.
		{name: "a setting only cilium-operator reads, in the same apply", change: func(l *ciliumLab) {
			l.writes(onBridge, "br0")
			l.records()
			l.now = later
			l.writes(with(plainConfig, ciliumLBIPAMKey, ciliumLBIPAMNone))
			l.records()
		}, step: CiliumToRestart},
		// Not a change of k4all's list alone: the component asks the admin for
		// the restart (staleMessage), and k4all does none.
		{name: "a device of the admin's left with it", change: func(l *ciliumLab) {
			l.writes(with(onBridge, ciliumDevicesKey, "eth9 br0"), "br0")
			l.records()
			l.now = later
			l.writes(plainConfig)
			l.records()
		}},
		{name: "the agent read it", change: left, agent: agentOn("n1", "a", later.Add(time.Minute))},
		{name: "an agent that is not ready", change: left,
			agent: func() *corev1.Pod { p := agentOn("n1", "a", agentsStart); p.Status.Conditions = nil; return p }(),
			step:  CiliumWaits, want: "is not ready; k4all does not restart it"},
		{name: "no agent on the node", change: left, agent: agentOn("n2", "a", later.Add(time.Minute))},
		{name: "changed by hand after it", change: func(l *ciliumLab) {
			left(l)
			setData(l.t, l.c, with(plainConfig, "debug", "true"))
		}, step: CiliumWaits, want: "has not recorded the last change"},
		{name: "a DaemonSet being rolled out", change: left, objects: []client.Object{&appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "cilium"},
			Status:     appsv1.DaemonSetStatus{DesiredNumberScheduled: 3, UpdatedNumberScheduled: 1}}},
			step: CiliumWaits, want: "is being rolled out (1 of 3"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agent := tt.agent
			if agent == nil {
				agent = agentOn("n1", "a", agentsStart)
			}
			l := newCiliumLab(t, append([]client.Object{base(), agent}, tt.objects...)...)
			l.writtenAt = agentsStart.Add(-time.Hour)
			tt.change(l)
			got := l.removal("n1")
			if got.Step != tt.step || !strings.Contains(got.Message, tt.want) || (tt.step != CiliumKnows) != (got.Message != "") {
				t.Errorf("%+v, want %q with %q", got, tt.step, tt.want)
			}
			if owed := l.agents().RemovalOwed(); owed != (tt.step != CiliumKnows) {
				t.Errorf("owed: %t, with %+v", owed, got)
			}
			// Where k4all does not manage Cilium, it restarts nothing.
			unmanaged, err := ReadCiliumAgents(context.Background(), l.c, "", false, l.now)
			if err != nil {
				t.Fatal(err)
			}
			if got := unmanaged.RemovalWait("n1"); got.Step != CiliumKnows || unmanaged.RemovalOwed() {
				t.Errorf("a Cilium k4all does not manage: %+v", got)
			}
		})
	}
	if got := (*CiliumAgents)(nil).RemovalWait("n1"); got.Step != CiliumKnows || (*CiliumAgents)(nil).RemovalOwed() || (*CiliumAgents)(nil).Names("br0") {
		t.Errorf("without Cilium: %+v", got)
	}
}

// The restart after a bridge left is recorded as any restart: it goes on
// until the new agent is ready, fails when that takes too long, and the
// other nodes wait for their own.
func TestCiliumAgents_RestartOfAnAgentAfterABridgeLeft(t *testing.T) {
	ctx := context.Background()
	l := newCiliumLab(t, recordedConfig(plainConfig), agentOn("n1", "old", agentsStart), agentOn("n2", "other", agentsStart))
	l.writtenAt = agentsStart.Add(-time.Hour)
	l.writes(onBridge, "br0")
	l.records()
	l.now = l.now.Add(time.Hour)
	l.writes(plainConfig)
	l.records()
	if a := l.agents(); a.Names("br0") || !a.RemovalOwed() {
		t.Errorf("the devices: %v", a.devices)
	}
	if err := l.agents().RestartAgent(ctx, l.c, "n1"); err != nil {
		t.Fatal(err)
	}
	if got := l.removal("n1"); got.Step != CiliumRestarting || got.Message != RemovalRestartingMessage || !l.agents().RestartGoesOn("n1") {
		t.Errorf("without a pod: %+v", got)
	}
	if got := l.removal("n2"); got.Step != CiliumToRestart {
		t.Errorf("the other node: %+v", got)
	}
	// The clock of the node is behind: the new agent says it started before
	// the bridge left.
	fresh := agentOn("n1", "new", agentsStart)
	fresh.Status.Conditions = nil
	if err := l.c.Create(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	if got := l.removal("n1"); got.Step != CiliumRestarting {
		t.Errorf("before it is ready: %+v", got)
	}
	l.now = l.now.Add(CiliumAgentTimeout)
	if got := l.removal("n1"); got.Step != CiliumFailed || !strings.Contains(got.Message, "logs cilium-new") || l.agents().RestartGoesOn("n1") {
		t.Errorf("too late: %+v", got)
	}
	fresh.Status.Conditions = agentOn("n1", "new", agentsStart).Status.Conditions
	if err := l.c.Status().Update(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	if got := l.removal("n1"); got.Step != CiliumKnows {
		t.Errorf("once it is ready: %+v", got)
	}
	if !l.agents().RemovalOwed() {
		t.Error("n2 has not read it yet")
	}
	// n2 is restarted in its turn: what was recorded for n1 stays.
	if err := l.agents().RestartAgent(ctx, l.c, "n2"); err != nil {
		t.Fatal(err)
	}
	if err := l.c.Create(ctx, agentOn("n2", "newer", l.now)); err != nil {
		t.Fatal(err)
	}
	if a := l.agents(); a.RemovalOwed() || a.RemovalWait("n1").Step != CiliumKnows || a.RemovalWait("n2").Step != CiliumKnows {
		t.Errorf("both restarted: n1 %+v, n2 %+v", a.RemovalWait("n1"), a.RemovalWait("n2"))
	}
}

// The bridge of features.ovsBridge is among the devices from the install.
// Once a NetworkBridge has it, k4all records it as one of its bridges with
// no change of cilium-config; when it leaves the devices later, that is a
// change of k4all's own list, and k4all restarts the agents. A device no
// NetworkBridge ever had is the admin's, as before (k4all#312, trap 5).
func TestCiliumHook_TheMainBridgeIsRecordedOnceANetworkBridgeHasIt(t *testing.T) {
	ctx := context.Background()
	main := with(plainConfig, ciliumDevicesKey, ovsBridgeDevice, ciliumForceDetectionKey, "true")
	for name, taken := range map[string]bool{"a NetworkBridge has it": true, "no NetworkBridge ever had it": false} {
		t.Run(name, func(t *testing.T) {
			l := newCiliumLab(t, recordedConfig(main), agentOn("n1", "a", agentsStart))
			l.writtenAt = agentsStart.Add(-time.Hour)
			if taken {
				// An apply that names it for a NetworkBridge, and changes nothing.
				l.writes(main, ovsBridgeDevice)
				l.records()
				cm := readCiliumConfig(t, l.c)
				if cm.Annotations[ciliumBridgeDevicesAnnotation] != ovsBridgeDevice || cm.Annotations[ciliumConfigChangedAtAnnotation] != "" {
					t.Fatalf("an apply that changed no data: %v", cm.Annotations)
				}
			}
			l.now = l.now.Add(time.Hour)
			l.writes(plainConfig)
			l.records()
			changes := changesOf(readCiliumConfig(t, l.c))
			_, gone := changes[ciliumBridgeGoneKey]
			_, devices := changes[ciliumDevicesKey]
			message, asks, err := l.h.staleMessage(ctx, ciliumComponent, readCiliumConfig(t, l.c), false)
			if err != nil {
				t.Fatal(err)
			}
			if taken {
				if !gone || devices || asks || !strings.Contains(message, "k4all restarts these agents itself, one node at a time") ||
					strings.Contains(message, "kubectl") || l.removal("n1").Step != CiliumToRestart {
					t.Errorf("recorded %v; message %q, asks %t; %+v", changes, message, asks, l.removal("n1"))
				}
				return
			}
			if gone || !devices || !asks || !strings.Contains(message, restartCilium) || l.removal("n1").Step != CiliumKnows {
				t.Errorf("recorded %v; message %q, asks %t; %+v", changes, message, asks, l.removal("n1"))
			}
		})
	}
}

// A bridge that leaves the devices is gone, and k4all restarts the agents for
// it, only when no node is to have it any more: its NetworkBridge is deleted
// or being deleted, or its nodeSelector leaves every node out. One that keeps
// a node was named among the devices without carrying an address for good:
// k4all before v0.8.0 said that of every bridge it made, for the minutes of
// its apply. Its name leaves the devices, and no agent is restarted.
func TestCiliumHook_ABridgeThatKeepsANodeIsNotGone(t *testing.T) {
	ctx := context.Background()
	bridge := func(nodes ...k4allv1alpha1.BridgeNodeStatus) *k4allv1alpha1.NetworkBridge {
		b := &k4allv1alpha1.NetworkBridge{ObjectMeta: metav1.ObjectMeta{Name: "br0"}}
		b.Status.Nodes = nodes
		return b
	}
	deleting := bridge(k4allv1alpha1.BridgeNodeStatus{Name: "n1", Phase: k4allv1alpha1.NetworkPhaseReady})
	deleting.Finalizers, deleting.DeletionTimestamp = []string{"k4all.magesgate.com/test"}, &metav1.Time{Time: agentsStart}
	another := bridge(k4allv1alpha1.BridgeNodeStatus{Name: "n1", Phase: k4allv1alpha1.NetworkPhaseReady})
	another.Name = "br1"
	for name, tc := range map[string]struct {
		bridge *k4allv1alpha1.NetworkBridge
		gone   bool
	}{
		"it is ready on its node": {bridge(k4allv1alpha1.BridgeNodeStatus{Name: "n1", Phase: k4allv1alpha1.NetworkPhaseReady}), false},
		"its apply failed on its node": {bridge(k4allv1alpha1.BridgeNodeStatus{Name: "n1", Phase: k4allv1alpha1.NetworkPhaseFailed,
			Reason: k4allv1alpha1.NetworkReasonApplyFailed}), false},
		"it keeps one node of two": {bridge(k4allv1alpha1.BridgeNodeStatus{Name: "n1", Phase: k4allv1alpha1.NetworkPhaseSkipped},
			k4allv1alpha1.BridgeNodeStatus{Name: "n2", Phase: k4allv1alpha1.NetworkPhaseApplying}), false},
		"its nodeSelector leaves every node out": {bridge(k4allv1alpha1.BridgeNodeStatus{Name: "n1", Phase: k4allv1alpha1.NetworkPhaseSkipped}), true},
		"it is taken off its last node": {bridge(k4allv1alpha1.BridgeNodeStatus{Name: "n1", Phase: k4allv1alpha1.NetworkPhaseApplying,
			Reason: k4allv1alpha1.NetworkReasonOutsideSelector}), true},
		"its status has no node":      {bridge(), true},
		"it is being deleted":         {deleting, true},
		"it is deleted":               {nil, true},
		"another bridge keeps a node": {another, true},
	} {
		t.Run(name, func(t *testing.T) {
			objs := []client.Object{recordedConfig(onBridge), agentOn("n1", "a", agentsStart)}
			if tc.bridge != nil {
				objs = append(objs, tc.bridge)
			}
			l := newCiliumLab(t, objs...)
			l.writtenAt = agentsStart.Add(-time.Hour)
			l.writes(onBridge, "br0")
			l.records()
			l.now = l.now.Add(time.Hour)
			// The apply that no longer names it reads the NetworkBridges first.
			carrying, staying, err := l.h.readBridges(ctx)
			if err != nil || len(carrying) != 0 {
				t.Fatalf("the bridges that carry an address: %v, %v", carrying, err)
			}
			l.writes(plainConfig)
			l.h.staying = staying
			l.records()
			changes := changesOf(readCiliumConfig(t, l.c))
			_, gone := changes[ciliumBridgeGoneKey]
			_, bridges := changes[ciliumBridgeKey]
			_, devices := changes[ciliumDevicesKey]
			message, asks, err := l.h.staleMessage(ctx, ciliumComponent, readCiliumConfig(t, l.c), false)
			if err != nil {
				t.Fatal(err)
			}
			step := CiliumKnows
			if tc.gone {
				step = CiliumToRestart
			}
			if gone != tc.gone || !bridges || devices || asks || strings.Contains(message, "kubectl") || l.removal("n1").Step != step {
				t.Errorf("recorded %v; message %q, asks %t; %+v", changes, message, asks, l.removal("n1"))
			}
			if !tc.gone && (message != "" || l.agents().RemovalOwed()) {
				t.Errorf("a restart is owed, or said: %q", message)
			}
		})
	}
}

func TestCiliumConfigRecorded(t *testing.T) {
	recorded := recordedConfig(plainConfig)
	again := recordedConfig(onBridge)
	keys := recordedConfig(plainConfig)
	keys.Annotations[ciliumConfigChangedKeysAnnotation] = `{"bridge-devices-gone":"2026-11-28T10:30:00Z"}`
	restarted := recordedConfig(plainConfig)
	restarted.Annotations[ciliumAgentRestartsAnnotation] = `{"n1":{"uid":"a"}}`
	written := recordedConfig(plainConfig)
	written.Data = onBridge
	other := recordedConfig(plainConfig)
	other.Name = "kubeadm-config"
	elsewhere := recordedConfig(plainConfig)
	elsewhere.Namespace = "cilium"
	for name, tc := range map[string]struct {
		got, want bool
	}{
		"cilium-config created":            {CiliumConfigRecorded.Create(event.CreateEvent{Object: recorded}), true},
		"in another namespace":             {CiliumConfigRecorded.Create(event.CreateEvent{Object: elsewhere}), true},
		"another ConfigMap created":        {CiliumConfigRecorded.Create(event.CreateEvent{Object: other}), false},
		"a change recorded":                {CiliumConfigRecorded.Update(event.UpdateEvent{ObjectOld: recorded, ObjectNew: again}), true},
		"its keys recorded":                {CiliumConfigRecorded.Update(event.UpdateEvent{ObjectOld: recorded, ObjectNew: keys}), true},
		"data written, not recorded yet":   {CiliumConfigRecorded.Update(event.UpdateEvent{ObjectOld: recorded, ObjectNew: written}), false},
		"a restart recorded":               {CiliumConfigRecorded.Update(event.UpdateEvent{ObjectOld: recorded, ObjectNew: restarted}), false},
		"another ConfigMap changed":        {CiliumConfigRecorded.Update(event.UpdateEvent{ObjectOld: other, ObjectNew: other}), false},
		"cilium-config deleted":            {CiliumConfigRecorded.Delete(event.DeleteEvent{Object: recorded}), false},
		"a generic event of cilium-config": {CiliumConfigRecorded.Generic(event.GenericEvent{Object: recorded}), false},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: %v, want %v", name, tc.got, tc.want)
		}
	}
}

// A bridge that waits for an admin's restart of Cilium, cni-exclusive turned
// off being among what the node's agent has not read: where k4all runs Multus
// the command ends with Multus's restart; elsewhere it is as it was.
func TestCiliumAgents_TheCommandOfABridgeEndsWithMultusWhenCNIExclusiveIsToRead(t *testing.T) {
	l := newCiliumLab(t, recordedConfig(with(plainConfig, "cni-exclusive", "true")), agentOn("n1", "a", agentsStart))
	l.writtenAt = agentsStart.Add(-time.Hour)
	l.writes(with(onBridge, "cni-exclusive", "false"), "br0")
	l.records()

	asBefore := "waits for Cilium: the agent on this node has not read other changes of kube-system/cilium-config either " +
		"(cni-exclusive), which a restart would activate: k4all does not do that by itself. Restart Cilium when these changes " +
		"may take effect: `"
	for name, tc := range map[string]struct {
		multus bool
		want   string
	}{
		"k4all runs Multus":    {true, asBefore + restartThenMultus + "`. " + multusNote + ". " + retryNote},
		"k4all runs no Multus": {false, asBefore + restartCilium + "`. " + retryNote},
	} {
		t.Run(name, func(t *testing.T) {
			got := l.agents().WithMultus(tc.multus).BridgeWait("br0", "n1", false)
			if got.Step != CiliumWaits || got.Message != tc.want {
				t.Errorf("%+v, want %q", got, tc.want)
			}
		})
	}
	if got := (*CiliumAgents)(nil).WithMultus(true); got != nil {
		t.Errorf("no agents read: %+v", got)
	}
}

// PostInstall runs again after a "waiting" message, also in an operator that
// has just started and has seen no apply: the bridges that the last one
// recorded stay, and one that leaves the devices later is a bridge that is
// gone (k4all-operator#225).
func TestCiliumHook_ARestartKeepsTheRecordedBridges(t *testing.T) {
	for name, edit := range map[string]map[string]string{
		"cilium-config as it was":         onBridge,
		"somebody changed it in the time": with(onBridge, "enable-hubble", "true"),
	} {
		t.Run(name, func(t *testing.T) {
			l := newCiliumLab(t, recordedConfig(plainConfig))
			l.writes(onBridge, "br0")
			l.records()

			l.restarts()
			setData(t, l.c, edit)
			l.records()

			if got := readCiliumConfig(t, l.c).Annotations[ciliumBridgeDevicesAnnotation]; got != "br0" {
				t.Fatalf("the recorded bridges are %q after a restart, want br0", got)
			}
			l.now = l.now.Add(time.Hour)
			l.writes(with(edit, ciliumDevicesKey, "", ciliumForceDetectionKey, ""))
			l.records()
			cm := readCiliumConfig(t, l.c)
			if keys := cm.Annotations[ciliumConfigChangedKeysAnnotation]; !strings.Contains(keys, ciliumBridgeGoneKey) {
				t.Errorf("changed keys %s: want %s", keys, ciliumBridgeGoneKey)
			}
			if got := cm.Annotations[ciliumBridgeDevicesAnnotation]; got != "" {
				t.Errorf("the recorded bridges are %q, want none", got)
			}
		})
	}
}
