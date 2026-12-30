package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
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

func recorded(rec *events.FakeRecorder) []string {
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
// docs/cni-and-main-bridge.md give it: cilium-operator first, then the
// agents once one cilium-operator runs (k4all-operator#97). The pods of
// cilium-operator are deleted and one available replica is waited for: a
// rollout of its Deployment does not end on a cluster of one node.
const restartCilium = "kubectl -n kube-system delete pods -l io.cilium/app=operator --timeout=2m && " +
	"kubectl -n kube-system wait --for=condition=Available deploy/cilium-operator --timeout=5m && " +
	"kubectl -n kube-system rollout restart ds/cilium && " +
	"kubectl -n kube-system rollout status ds/cilium --timeout=30m"

// retryNote is what every message that gives the command says after it.
const retryNote = "A step that times out stops the command; it is safe to run again"

// staleTwoOfTwo is the message while both agents of a cluster run the
// configuration from before configChange.
const staleTwoOfTwo = "2 of 2 Cilium agents run the configuration from before 2026-11-28T10:30:00Z; they take the new " +
	"one at their next restart, after cilium-operator's: it registers the CRDs the new one may need (`" + restartCilium + "`). " + retryNote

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
		// No PreInstall: what the apply changed is not known, nor which
		// bridges it named.
		ciliumConfigChangedKeysAnnotation: `{"unknown":"2026-11-28T10:30:00Z"}`,
	}
	if !reflect.DeepEqual(cm.Annotations, want) {
		t.Errorf("annotations = %v, want %v", cm.Annotations, want)
	}
	wantEvents := []string{"Normal CiliumConfigChanged kube-system/cilium-config changed: " + staleTwoOfTwo}
	if got := recorded(rec); !reflect.DeepEqual(got, wantEvents) {
		t.Errorf("Events %q, want %q", got, wantEvents)
	}

	h.now = func() time.Time { return configChange.Add(time.Hour) }
	if err := h.PostInstall(ctx, ciliumComponent, ciliumConfig(false, false)); err != nil {
		t.Fatal(err)
	}
	if got := readCiliumConfig(t, c).Annotations; !reflect.DeepEqual(got, want) {
		t.Errorf("annotations after the same apply = %v, want %v", got, want)
	}
	if got := recorded(rec); len(got) != 0 {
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
			if got := recorded(rec); len(got) != map[bool]int{false: 0, true: 1}[tc.changed] {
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
		"at their next restart, after cilium-operator's: it registers the CRDs the new one may need (`" + restartCilium + "`). " + retryNote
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
	if got, want := MultusRestartCommand(), "kubectl -n kube-system rollout restart ds/kube-multus-ds && "+
		"kubectl -n kube-system rollout status ds/kube-multus-ds --timeout=10m"; got != want {
		t.Errorf("Multus: %q, want %q", got, want)
	}
	if got := CiliumRestartCommand("kube-system"); got != restartCilium {
		t.Errorf("command %q, want %q", got, restartCilium)
	}
	if got := CiliumRestartCommand("cilium"); strings.Count(got, "kubectl -n cilium ") != 4 || strings.Contains(got, "kube-system") {
		t.Errorf("command %q", got)
	}
	if CiliumRestartRetryNote != retryNote {
		t.Errorf("note %q, want %q", CiliumRestartRetryNote, retryNote)
	}
}

// The command works on a cluster of one node as on one of several, with
// nothing to choose: it is never a rollout of cilium-operator's Deployment,
// which cannot end on one node (the chart keeps its two replicas apart), and
// it deletes the pods the operator itself deletes for LB IPAM. No wait is
// without a timeout: nothing hangs silently.
func TestCiliumRestartCommand_WorksOnOneNodeAndEveryWaitEnds(t *testing.T) {
	for name, command := range map[string]string{
		"Cilium":             CiliumRestartCommand("kube-system"),
		"Cilium then Multus": ciliumRestartCommand("kube-system", true),
	} {
		t.Run(name, func(t *testing.T) {
			for _, step := range strings.Split(command, " && ") {
				if strings.Contains(step, "rollout") && strings.Contains(step, "deploy/") {
					t.Errorf("%q is a rollout of a Deployment: with two replicas kept apart it does not end on one node", step)
				}
				waits := strings.Contains(step, " rollout status ") || strings.Contains(step, " wait ") || strings.Contains(step, " delete ")
				if waits != strings.Contains(step, " --timeout=") {
					t.Errorf("%q: waits %t, and has a timeout %t", step, waits, !waits)
				}
			}
			if want := "kubectl -n kube-system delete pods -l " + ciliumOperatorLabel + "=" + ciliumOperatorLabelValue + " --timeout=2m && " +
				"kubectl -n kube-system wait --for=condition=Available deploy/cilium-operator --timeout=5m && " +
				"kubectl -n kube-system rollout restart ds/cilium && "; !strings.HasPrefix(command, want) {
				t.Errorf("command %q, want it to start with %q", command, want)
			}
		})
	}
}

// The Event of a change says all of the message on a cluster of 999 nodes,
// where it is longest (Multus must restart after the agents): the API server
// refuses a note of more than 1024 bytes, and the Event would be lost. Past
// that the note is cut, not refused.
func TestCiliumHook_TheEventOfAChangeFitsTheNote(t *testing.T) {
	message := staleAgentsMessage(999, 999, configChange, "kube-system", true)
	note := "kube-system/cilium-config changed: " + message
	if len(note) > EventNoteLimit || EventNote(note) != note {
		t.Errorf("the note has %d bytes, more than the %d an Event takes: %q", len(note), EventNoteLimit, note)
	}
	if !strings.HasSuffix(message, multusNote+". "+retryNote) {
		t.Errorf("message %q", message)
	}

	if short := "kube-system/cilium-config changed"; EventNote(short) != short {
		t.Errorf("a short note is changed: %q", EventNote(short))
	}
	if got := EventNote(strings.Repeat("é", EventNoteLimit)); len(got) > EventNoteLimit || !utf8.ValidString(got) || !strings.HasSuffix(got, "...") {
		t.Errorf("a long note is recorded as %d bytes (valid UTF-8: %t)", len(got), utf8.ValidString(got))
	}
}

// A Cilium in a namespace with a long name: the note would have more bytes
// than an Event takes. It is recorded cut, with the command whole, and the
// component's message still says all of it.
func TestCiliumHook_AnEventLongerThanANoteIsCut(t *testing.T) {
	ctx := context.Background()
	namespace := strings.Repeat("n", 63)
	in := func(obj client.Object) client.Object {
		obj.SetNamespace(namespace)
		return obj
	}
	before := map[string]string{"cni-exclusive": "true", "enable-hubble": "true"}
	h, c, rec := ciliumConfigHook(
		in(ciliumConfigMap(before, map[string]string{ciliumConfigHashAnnotation: configHash(before)})),
		in(ciliumAgent("cilium-a", agentsStart)), in(ciliumAgent("cilium-b", agentsStart)))
	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "cilium-config"}, cm); err != nil {
		t.Fatal(err)
	}
	h.remember(cm, nil)
	cm.Data = map[string]string{"cni-exclusive": "false", "enable-hubble": "true"}
	if err := c.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	component := ciliumComponent
	component.Namespace = namespace

	if err := h.PostInstall(ctx, component, ciliumConfig(false, true)); err != nil {
		t.Fatal(err)
	}

	whole := namespace + "/cilium-config changed: " + staleAgentsMessage(2, 2, configChange, namespace, true)
	got := recorded(rec)
	if len(got) != 1 {
		t.Fatalf("Events %q", got)
	}
	note := strings.TrimPrefix(got[0], "Normal CiliumConfigChanged ")
	if len(whole) <= EventNoteLimit || len(note) != EventNoteLimit || !strings.HasSuffix(note, "...") ||
		!strings.HasPrefix(whole, strings.TrimSuffix(note, "...")) {
		t.Errorf("a note of %d bytes is recorded as %d bytes: %q", len(whole), len(note), note)
	}
	if !strings.Contains(note, "(`"+ciliumRestartCommand(namespace, true)+"`)") {
		t.Errorf("the note that was cut does not have the whole command: %q", note)
	}
	_, err := h.Sync(ctx, component, ciliumConfig(false, true))
	var waiting Waiting
	if !errors.As(err, &waiting) || namespace+"/cilium-config changed: "+waiting.Reason != whole {
		t.Errorf("Sync = %v, want the whole message", err)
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

// restartThenMultus is restartCilium, then Multus's restart.
const restartThenMultus = restartCilium + " && kubectl -n kube-system rollout restart ds/kube-multus-ds && " +
	"kubectl -n kube-system rollout status ds/kube-multus-ds --timeout=10m"

// multusNote is what the messages say when Multus must restart after the
// agents, as docs/cni-and-main-bridge.md gives it.
const multusNote = "Until Multus has restarted after the agents (the last two commands), pods and VMs get no secondary " +
	"network; those that asked for one before then must be made again"

// exclusiveConfig is a cilium-config with cni-exclusive at value, changed at
// configChange, which records keys (the annotation's JSON; "" for none).
func exclusiveConfig(value, keys string) *corev1.ConfigMap {
	data := map[string]string{"cni-exclusive": value, "enable-hubble": "true"}
	annotations := map[string]string{
		ciliumConfigHashAnnotation:      configHash(data),
		ciliumConfigChangedAtAnnotation: "2026-11-28T10:30:00Z",
	}
	if keys != "" {
		annotations[ciliumConfigChangedKeysAnnotation] = keys
	}
	return ciliumConfigMap(data, annotations)
}

// syncReason is the reason the Cilium component waits with after a Sync; ""
// when it does not wait.
func syncReason(t *testing.T, h *CiliumHook, config k4allv1alpha1.ClusterConfigSpec) string {
	t.Helper()
	_, err := h.Sync(context.Background(), ciliumComponent, config)
	var waiting Waiting
	switch {
	case err == nil:
		return ""
	case !errors.As(err, &waiting):
		t.Fatalf("Sync = %v, want Waiting or nil", err)
	}
	return waiting.Reason
}

// features.ovsCni turned on over a running Cilium: cni-exclusive goes off in
// cilium-config, and the agents from before still rename Multus's CNI
// configuration, which Multus writes only when it starts. The command for the
// agents ends with Multus's restart, and the message says what does not work
// until then. Once the agents restarted nothing is said any more, whether
// Multus was restarted or not: the operator does not see that.
func TestCiliumHook_WithCNIExclusiveToReadTheCommandEndsWithMultus(t *testing.T) {
	ctx := context.Background()
	h, c, _ := ciliumConfigHook(exclusiveConfig("false", `{"cni-exclusive":"2026-11-28T10:30:00Z"}`),
		ciliumAgent("cilium-a", agentsStart), ciliumAgent("cilium-b", agentsStart))

	want := "2 of 2 Cilium agents run the configuration from before 2026-11-28T10:30:00Z; they take the new " +
		"one at their next restart, after cilium-operator's: it registers the CRDs the new one may need (`" + restartThenMultus + "`). " +
		"cni-exclusive is among what has not been read: these agents rename Multus's CNI configuration, " +
		"and Multus writes it only when it starts. " + multusNote + ". " + retryNote
	if got := syncReason(t, h, ciliumConfig(false, true)); got != want {
		t.Errorf("reason %q, want %q", got, want)
	}

	// One agent restarted: the other one still renames the file on its node.
	if err := c.Delete(ctx, ciliumAgent("cilium-a", agentsStart)); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, ciliumAgent("cilium-a-new", configChange.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if got := syncReason(t, h, ciliumConfig(false, true)); !strings.HasPrefix(got, "1 of 2 Cilium agents") ||
		!strings.Contains(got, "(`"+restartThenMultus+"`)") || !strings.HasSuffix(got, multusNote+". "+retryNote) {
		t.Errorf("with one agent left: %q", got)
	}

	if err := c.Delete(ctx, ciliumAgent("cilium-b", agentsStart)); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, ciliumAgent("cilium-b-new", configChange.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if got := syncReason(t, h, ciliumConfig(false, true)); got != "" {
		t.Errorf("after the agents' restart: %q, want nothing", got)
	}
}

// Without cni-exclusive turned off among what the agents have not read, or
// without a Multus of k4all's, the message and its command are as they were,
// word for word.
func TestCiliumHook_TheCommandIsAsBeforeWithoutCNIExclusiveToRead(t *testing.T) {
	const atChange = `"2026-11-28T10:30:00Z"`
	for name, tc := range map[string]struct {
		cm     *corev1.ConfigMap
		ovsCni bool
	}{
		"another key, cni-exclusive read long ago": {
			exclusiveConfig("false", `{"cni-exclusive":"2026-11-01T00:00:00Z","enable-hubble":`+atChange+`}`), true},
		"k4all runs no Multus":                {exclusiveConfig("false", `{"cni-exclusive":`+atChange+`}`), false},
		"cni-exclusive turned back on":        {exclusiveConfig("true", `{"cni-exclusive":`+atChange+`}`), true},
		"turned back on, features.ovsCni off": {exclusiveConfig("true", `{"cni-exclusive":`+atChange+`}`), false},
		"a change that records no keys":       {exclusiveConfig("false", ""), true},
		"a change k4all has no record of":     {exclusiveConfig("false", `{"unknown":`+atChange+`}`), true},
		"no cni-exclusive in cilium-config": {func() *corev1.ConfigMap {
			cm := exclusiveConfig("false", `{"cni-exclusive":`+atChange+`}`)
			delete(cm.Data, "cni-exclusive")
			cm.Annotations[ciliumConfigHashAnnotation] = configHash(cm.Data)
			return cm
		}(), true},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, _ := ciliumConfigHook(tc.cm, ciliumAgent("cilium-a", agentsStart), ciliumAgent("cilium-b", agentsStart))
			if got := syncReason(t, h, ciliumConfig(false, tc.ovsCni)); got != staleTwoOfTwo {
				t.Errorf("reason %q, want %q", got, staleTwoOfTwo)
			}
		})
	}
}

// The apply that turns cni-exclusive off records the key by its name, and
// its Event carries the same command and the same words as the message.
func TestCiliumHook_TheApplyThatTurnsCNIExclusiveOffNamesMultus(t *testing.T) {
	ctx := context.Background()
	before := map[string]string{"cni-exclusive": "true", "enable-hubble": "true"}
	h, c, rec := ciliumConfigHook(
		ciliumConfigMap(before, map[string]string{ciliumConfigHashAnnotation: configHash(before)}),
		ciliumAgent("cilium-a", agentsStart), ciliumAgent("cilium-b", agentsStart))
	h.remember(readCiliumConfig(t, c), nil)
	setData(t, c, map[string]string{"cni-exclusive": "false", "enable-hubble": "true"})

	if err := h.PostInstall(ctx, ciliumComponent, ciliumConfig(false, true)); err != nil {
		t.Fatal(err)
	}

	keys := map[string]string{}
	if err := json.Unmarshal([]byte(readCiliumConfig(t, c).Annotations[ciliumConfigChangedKeysAnnotation]), &keys); err != nil {
		t.Fatal(err)
	}
	if keys["cni-exclusive"] != "2026-11-28T10:30:00Z" {
		t.Errorf("recorded keys %v, want cni-exclusive at the change", keys)
	}
	got := recorded(rec)
	if len(got) != 1 || !strings.Contains(got[0], "(`"+restartThenMultus+"`)") || !strings.HasSuffix(got[0], multusNote+". "+retryNote) {
		t.Errorf("Events %q", got)
	}
}

// Agents that have not read different keys: one misses cni-exclusive and
// another only a later change. Multus must restart after the agents as soon
// as one of them misses it, whichever the API server lists last.
func TestCiliumHook_OneAgentThatMissesCNIExclusiveIsEnoughForMultus(t *testing.T) {
	const keys = `{"cni-exclusive":"2026-11-25T00:00:00Z","enable-hubble":"2026-11-28T10:30:00Z"}`
	missesBoth, missesHubble := agentsStart, time.Date(2026, 11, 26, 8, 0, 0, 0, time.UTC)
	want := "2 of 2 Cilium agents run the configuration from before 2026-11-28T10:30:00Z; they take the new " +
		"one at their next restart, after cilium-operator's: it registers the CRDs the new one may need (`" + restartThenMultus + "`). " +
		"cni-exclusive is among what has not been read: these agents rename Multus's CNI configuration, " +
		"and Multus writes it only when it starts. " + multusNote + ". " + retryNote
	for name, started := range map[string][2]time.Time{
		"the one that misses it is listed first": {missesBoth, missesHubble},
		"the one that misses it is listed last":  {missesHubble, missesBoth},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, _ := ciliumConfigHook(exclusiveConfig("false", keys),
				ciliumAgent("cilium-a", started[0]), ciliumAgent("cilium-b", started[1]))
			if got := syncReason(t, h, ciliumConfig(false, true)); got != want {
				t.Errorf("reason %q, want %q", got, want)
			}
		})
	}
}

// k4all-operator#102: only ds/cilium was restarted. The component goes on
// waiting until cilium-operator has the new configuration too, and says how
// to restart it alone. A change of the bridges among the devices is not
// cilium-operator's.
func TestCiliumHook_ACiliumOperatorOnTheOldConfigurationIsNamed(t *testing.T) {
	const at = "2026-11-28T10:30:00Z"
	operator := func(name string, started time.Time) *corev1.Pod {
		p := ciliumOperatorPod(name, agentsStart)
		status := corev1.ContainerStatus{Name: "cilium-operator"}
		if !started.IsZero() {
			status.State.Running = &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(started)}
		}
		p.Status.ContainerStatuses = []corev1.ContainerStatus{status}
		return p
	}
	const want = "1 of 2 cilium-operator pods run the configuration from before " + at + "; the agents have the new one, " +
		"and cilium-operator takes it at its next restart (`kubectl -n kube-system delete pods -l io.cilium/app=operator --timeout=2m && " +
		"kubectl -n kube-system wait --for=condition=Available deploy/cilium-operator --timeout=5m`). " + retryNote
	for name, tc := range map[string]struct {
		key     string
		started time.Time
		want    string
	}{
		"started before the change": {"enable-hubble", agentsStart, want},
		"restarted":                 {"enable-hubble", configChange.Add(time.Minute), ""},
		"a change of the bridges":   {ciliumBridgeKey, agentsStart, ""},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, _ := ciliumConfigHook(ciliumConfigMap(hubbleOn, map[string]string{
				ciliumConfigHashAnnotation:        configHash(hubbleOn),
				ciliumConfigChangedAtAnnotation:   at,
				ciliumConfigChangedKeysAnnotation: `{"` + tc.key + `":"` + at + `"}`,
			}), ciliumAgent("cilium-a", configChange.Add(time.Minute)), operator("op-a", tc.started), operator("op-pending", time.Time{}))
			_, err := h.Sync(context.Background(), ciliumComponent, ciliumConfig(false, false))
			var waiting Waiting
			if errors.As(err, &waiting); waiting.Reason != tc.want {
				t.Errorf("Sync = %v, want %q", err, tc.want)
			}
		})
	}
}
