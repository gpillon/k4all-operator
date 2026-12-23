package hooks

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

var (
	agentsStart  = time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	configChange = time.Date(2026, 11, 28, 10, 30, 0, 0, time.UTC)
)

// ciliumConfigMap is kube-system/cilium-config with data and annotations.
func ciliumConfigMap(data, annotations map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "cilium-config", Annotations: annotations},
		Data:       data,
	}
}

// ciliumAgent is a pod of DaemonSet cilium whose agent container started at
// started (zero: not running yet).
func ciliumAgent(name string, started time.Time) *corev1.Pod {
	st := corev1.ContainerStatus{Name: "cilium-agent"}
	if started.IsZero() {
		st.State.Waiting = &corev1.ContainerStateWaiting{Reason: "PodInitializing"}
	} else {
		st.State.Running = &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(started)}
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: name, Labels: map[string]string{"k8s-app": "cilium"}},
		Status:     corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{st}},
	}
}

// ciliumConfigHook is the Cilium hook on a cluster with objs, its clock at
// configChange, its Events in the returned recorder.
func ciliumConfigHook(objs ...client.Object) (*CiliumHook, client.Client, *events.FakeRecorder) {
	c := fake.NewClientBuilder().WithObjects(objs...).Build()
	rec := events.NewFakeRecorder(10)
	h := NewCiliumHook(c, logr.Discard())
	h.recorder = rec
	h.now = func() time.Time { return configChange }
	return h, c, rec
}

func readCiliumConfig(t *testing.T, c client.Client) *corev1.ConfigMap {
	t.Helper()
	cm := &corev1.ConfigMap{}
	if err := c.Get(context.Background(), types.NamespacedName{Namespace: "kube-system", Name: "cilium-config"}, cm); err != nil {
		t.Fatal(err)
	}
	return cm
}

// setData is an apply that writes data into cilium-config.
func setData(t *testing.T, c client.Client, data map[string]string) {
	t.Helper()
	cm := readCiliumConfig(t, c)
	cm.Data = data
	if err := c.Update(context.Background(), cm); err != nil {
		t.Fatal(err)
	}
}

func drain(rec *events.FakeRecorder) []string {
	var got []string
	for {
		select {
		case e := <-rec.Events:
			got = append(got, e)
		default:
			return got
		}
	}
}

var (
	hubbleOff = map[string]string{"enable-hubble": "false"}
	hubbleOn  = map[string]string{"enable-hubble": "true"}
)

// restartCilium is the advice, as the component's message, its Event and
// k4all's docs/upgrades.md give it: cilium-operator first, once it runs,
// then the agents (k4all-operator#97).
const restartCilium = "kubectl -n kube-system rollout restart deploy/cilium-operator && " +
	"kubectl -n kube-system rollout status deploy/cilium-operator && " +
	"kubectl -n kube-system rollout restart ds/cilium && " +
	"kubectl -n kube-system rollout status ds/cilium"

// staleTwoOfTwo is the message while both agents of a cluster run the
// configuration from before configChange.
const staleTwoOfTwo = "2 of 2 Cilium agents run the configuration from before 2026-11-28T10:30:00Z; they take the new " +
	"one at their next restart, after cilium-operator's: it registers the CRDs the new one may need (`" + restartCilium + "`)"

// An apply that changes cilium-config's data (networking.cni.cilium.hubble
// turned on) is recorded on it: the data's hash and when, and one Event
// that says the agents take it at their next restart. Applying the same
// again records nothing more.
func TestCiliumHook_AChangeOfCiliumConfigIsRecordedOnce(t *testing.T) {
	ctx := context.Background()
	h, c, rec := ciliumConfigHook(
		ciliumConfigMap(hubbleOff, map[string]string{ciliumConfigHashAnnotation: configHash(hubbleOff)}),
		ciliumAgent("cilium-a", agentsStart), ciliumAgent("cilium-b", agentsStart))
	setData(t, c, hubbleOn)

	if err := h.PostInstall(ctx, ciliumComponent, ciliumConfig(false, false)); err != nil {
		t.Fatal(err)
	}

	cm := readCiliumConfig(t, c)
	want := map[string]string{
		ciliumConfigHashAnnotation:      configHash(hubbleOn),
		ciliumConfigChangedAtAnnotation: "2026-11-28T10:30:00Z",
		// No PreInstall: what the apply changed is not known.
		ciliumConfigChangedKeysAnnotation: `{"unknown":"2026-11-28T10:30:00Z"}`,
		ciliumBridgeDevicesAnnotation:     "",
	}
	if !reflect.DeepEqual(cm.Annotations, want) {
		t.Errorf("annotations = %v, want %v", cm.Annotations, want)
	}
	wantEvents := []string{"Normal CiliumConfigChanged kube-system/cilium-config changed: " + staleTwoOfTwo}
	if got := drain(rec); !reflect.DeepEqual(got, wantEvents) {
		t.Errorf("Events %q, want %q", got, wantEvents)
	}

	h.now = func() time.Time { return configChange.Add(time.Hour) }
	if err := h.PostInstall(ctx, ciliumComponent, ciliumConfig(false, false)); err != nil {
		t.Fatal(err)
	}
	if got := readCiliumConfig(t, c).Annotations; !reflect.DeepEqual(got, want) {
		t.Errorf("annotations after the same apply = %v, want %v", got, want)
	}
	if got := drain(rec); len(got) != 0 {
		t.Errorf("Events %q after an apply that changed nothing", got)
	}
}

// A cilium-config no operator annotated yet (an operator up to v0.6.1
// applied it). Its first apply under this operator changes it, or not: the
// hook compares it with what PreInstall read before the apply.
func TestCiliumHook_TheFirstApplyComparesWithTheConfigBeforeIt(t *testing.T) {
	for name, tc := range map[string]struct {
		after   map[string]string
		changed bool
	}{
		"unchanged": {hubbleOff, false},
		"changed":   {hubbleOn, true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			h, c, rec := ciliumConfigHook(ciliumConfigMap(hubbleOff, nil), kubeadmConfig(""), kubeProxyDaemonSet(),
				ciliumAgent("cilium-a", agentsStart))
			if _, err := h.PreInstall(ctx, "cilium", ciliumComponent, ciliumConfig(false, false), map[string]interface{}{}); err != nil {
				t.Fatal(err)
			}
			setData(t, c, tc.after)

			if err := h.PostInstall(ctx, ciliumComponent, ciliumConfig(false, false)); err != nil {
				t.Fatal(err)
			}

			cm := readCiliumConfig(t, c)
			if cm.Annotations[ciliumConfigHashAnnotation] != configHash(tc.after) {
				t.Errorf("hash annotation %q, want the data's", cm.Annotations[ciliumConfigHashAnnotation])
			}
			_, changedAt := cm.Annotations[ciliumConfigChangedAtAnnotation]
			if changedAt != tc.changed {
				t.Errorf("changed-at recorded: %v, want %v", changedAt, tc.changed)
			}
			if got := drain(rec); len(got) != map[bool]int{false: 0, true: 1}[tc.changed] {
				t.Errorf("Events %q", got)
			}
		})
	}
}

// While an agent started before the change runs, the component waits for
// the agents' restart (it stays Installed) and its message says how many;
// an agent not running yet takes the new configuration when it starts.
// After the restart the message is gone.
func TestCiliumHook_TheAgentsOnTheOldConfigurationAreNamedUntilTheyRestart(t *testing.T) {
	ctx := context.Background()
	cm := ciliumConfigMap(hubbleOn, map[string]string{
		ciliumConfigHashAnnotation:      configHash(hubbleOn),
		ciliumConfigChangedAtAnnotation: "2026-11-28T10:30:00Z",
	})
	h, c, _ := ciliumConfigHook(cm,
		ciliumAgent("cilium-a", agentsStart), ciliumAgent("cilium-b", agentsStart),
		ciliumAgent("cilium-c", configChange.Add(time.Minute)), ciliumAgent("cilium-d", time.Time{}))

	_, err := h.Sync(ctx, ciliumComponent, ciliumConfig(false, false))

	var waiting Waiting
	if !errors.As(err, &waiting) {
		t.Fatalf("Sync = %v, want Waiting", err)
	}
	want := "2 of 4 Cilium agents run the configuration from before 2026-11-28T10:30:00Z; they take the new one " +
		"at their next restart, after cilium-operator's: it registers the CRDs the new one may need (`" + restartCilium + "`)"
	if waiting.Reason != want {
		t.Errorf("reason %q, want %q", waiting.Reason, want)
	}

	// The operator, then the agents.
	for _, name := range []string{"cilium-a", "cilium-b", "cilium-c", "cilium-d"} {
		if err := c.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: name}}); err != nil {
			t.Fatal(err)
		}
		if err := c.Create(ctx, ciliumAgent(name+"-new", configChange.Add(time.Hour))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.Sync(ctx, ciliumComponent, ciliumConfig(false, false)); err != nil {
		t.Errorf("Sync after the restart = %v, want nil", err)
	}
}

// No recorded change (a new cluster, or nothing changed since this operator
// came): nothing to say, whatever the agents' age.
func TestCiliumHook_NoRecordedChangeNoMessage(t *testing.T) {
	h, _, _ := ciliumConfigHook(ciliumConfigMap(hubbleOff, map[string]string{ciliumConfigHashAnnotation: configHash(hubbleOff)}),
		ciliumAgent("cilium-a", agentsStart))

	if _, err := h.Sync(context.Background(), ciliumComponent, ciliumConfig(false, false)); err != nil {
		t.Errorf("Sync = %v, want nil", err)
	}
}

// The Helm values k4all sets from ClusterConfig fields of its own are named
// with them: a takeover that would drop one says which field keeps it.
func TestCiliumHook_NamesTheClusterConfigFieldOfAValue(t *testing.T) {
	h := NewCiliumHook(nil, logr.Discard())
	for path, want := range map[string]string{
		"l2announcements.enabled": "networking.cni.cilium.l2announcements",
		"hubble.relay.enabled":    "networking.cni.cilium.hubble",
		"hubble.ui.enabled":       "networking.cni.cilium.hubble",
		"gatewayAPI.enabled":      "networking.cni.cilium.gatewayAPI",
		"devices":                 "networking.cni.cilium.additionalDevices",
		"routingMode":             "",
		"hubble.enabled":          "",
	} {
		if got := h.ValuesSetting(path); got != want {
			t.Errorf("ValuesSetting(%q) = %q, want %q", path, got, want)
		}
	}
	if !strings.HasPrefix(ciliumSettings["devices"], "networking.cni.cilium.") {
		t.Error("the settings are ClusterConfig fields under networking.cni.cilium")
	}
}

// The advice names the component's namespace in each command.
func TestCiliumRestartCommand(t *testing.T) {
	if got := CiliumRestartCommand("kube-system"); got != restartCilium {
		t.Errorf("command %q, want %q", got, restartCilium)
	}
	if got := CiliumRestartCommand("cilium"); strings.Count(got, "kubectl -n cilium ") != 4 || strings.Contains(got, "kube-system") {
		t.Errorf("command %q", got)
	}
}

// The release reconciler looks again when an agent is created, deleted, or
// its agent container starts again: the message goes as soon as the
// agents run the new configuration, not at the next resync. Other pods,
// and the agents' other status updates, are not its business.
func TestCiliumAgentChange(t *testing.T) {
	agent := ciliumAgent("cilium-a", agentsStart)
	other := ciliumAgent("web-0", agentsStart)
	other.Labels = map[string]string{"app": "web"}
	restarted := ciliumAgent("cilium-a", configChange.Add(time.Minute))
	ready := agent.DeepCopy()
	ready.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	crashed := ciliumAgent("cilium-a", time.Time{})
	deleting := agent.DeepCopy()
	now := metav1.NewTime(configChange)
	deleting.DeletionTimestamp = &now
	otherRestarted := ciliumAgent("web-0", configChange)
	otherRestarted.Labels = other.Labels

	for name, tc := range map[string]struct {
		got, want bool
	}{
		"an agent created":           {CiliumAgentChange.Create(event.CreateEvent{Object: agent}), true},
		"another pod created":        {CiliumAgentChange.Create(event.CreateEvent{Object: other}), false},
		"an agent deleted":           {CiliumAgentChange.Delete(event.DeleteEvent{Object: agent}), true},
		"another pod deleted":        {CiliumAgentChange.Delete(event.DeleteEvent{Object: other}), false},
		"the agent started again":    {CiliumAgentChange.Update(event.UpdateEvent{ObjectOld: agent, ObjectNew: restarted}), true},
		"the agent stopped":          {CiliumAgentChange.Update(event.UpdateEvent{ObjectOld: agent, ObjectNew: crashed}), true},
		"the agent is being deleted": {CiliumAgentChange.Update(event.UpdateEvent{ObjectOld: agent, ObjectNew: deleting}), true},
		"another status update":      {CiliumAgentChange.Update(event.UpdateEvent{ObjectOld: agent, ObjectNew: ready}), false},
		"another pod started again":  {CiliumAgentChange.Update(event.UpdateEvent{ObjectOld: other, ObjectNew: otherRestarted}), false},
		"a generic event":            {CiliumAgentChange.Generic(event.GenericEvent{Object: agent}), false},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: %v, want %v", name, tc.got, tc.want)
		}
	}
}
