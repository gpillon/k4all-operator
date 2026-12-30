package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/nodesettings"
)

const uploadWorked = `K4ALL-RESULT {"exit":0}`

// newControlLab is a machineLab whose cluster can take a control plane: cp-b and
// cp-c are Ready, and so are the members of etcd. A machine waits.
func newControlLab(t *testing.T) *machineLab {
	t.Helper()
	l := newMachineLab(t)
	l.shares()
	setNodeReady(t, l.c, "first", true, time.Now())
	for _, n := range []string{"cp-a", "cp-b", "cp-c"} {
		l.member(n, true)
	}
	l.host()
	return l
}

// member plays the static pod of etcd on a node.
func (l *machineLab) member(node string, ready bool) {
	l.t.Helper()
	ctx := context.Background()
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: kubeSystemNamespace, Name: "etcd-" + node}}
	if err := l.c.Get(ctx, client.ObjectKeyFromObject(p), p); err != nil {
		p.Labels = map[string]string{"component": "etcd", "tier": "control-plane"}
		p.Annotations = map[string]string{corev1.MirrorPodAnnotationKey: "x"}
		p.Spec = corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "etcd", Image: "etcd"}}}
		if err := l.c.Create(ctx, p); err != nil {
			l.t.Fatal(err)
		}
		l.t.Cleanup(func() { l.noMember(node) })
	}
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
	if ready {
		p.Status.Conditions[0].Status = corev1.ConditionTrue
	}
	if err := l.c.Status().Update(ctx, p); err != nil {
		l.t.Fatal(err)
	}
}

func (l *machineLab) noMember(node string) {
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: kubeSystemNamespace, Name: "etcd-" + node}}
	_ = l.c.Delete(context.Background(), p, client.GracePeriodSeconds(0))
}

func control(j *k4allv1alpha1.NodeJoinRequest) { j.Spec.Role = k4allv1alpha1.NodeJoinControl }

// key is the key of the certificates that the operator keeps, "" for none.
func (l *machineLab) key() string {
	l.t.Helper()
	list := l.secrets(joinNamespace)
	if len(list) == 0 {
		return ""
	}
	if len(list) != 1 || len(list[0].Data) != 1 {
		l.t.Fatalf("%d Secrets in the operator's namespace, the first with %d keys", len(list), len(list[0].Data))
	}
	return string(list[0].Data["certificate-key"])
}

// opened plays kubeadm, which uploads the certificates, and the next look.
func (l *machineLab) opened(name string) *k4allv1alpha1.NodeJoinRequest {
	l.t.Helper()
	l.uploads(l.key())
	l.podEnds(uploadWorked)
	join := l.reconcile(name)
	if join.Status.Phase != k4allv1alpha1.NodeJoinReady || len(l.approvals()) != 1 || !strings.Contains(l.kickstart(), l.key()) {
		l.t.Fatalf("not open: %+v", join.Status)
	}
	return join
}

// nothing: no key, no certificates, no token, no kickstart, no approval that a
// machine could still use, and no pod that could upload again.
func (l *machineLab) nothing(what string) {
	l.t.Helper()
	left := map[string]int{"approvals": len(l.approvals())}
	for _, ns := range []string{joinNamespace, kubeSystemNamespace, cloisterNamespace} {
		left["Secrets in "+ns] = len(l.secrets(ns))
	}
	if l.pod() != nil {
		left["pods"] = 1
	}
	for kind, n := range left {
		if n != 0 {
			l.t.Errorf("%s: %d %s are left", what, n, kind)
		}
	}
}

func TestNodeJoinMachine_Control(t *testing.T) {
	l := newControlLab(t)
	join := l.ask("m", control)
	key := l.key()
	if join.Status.Phase != k4allv1alpha1.NodeJoinPending || len(key) != 64 || l.pod() == nil {
		t.Fatalf("before the upload: a key of %d characters, %+v", len(key), join.Status)
	}
	if n := len(l.approvals()) + len(l.secrets(cloisterNamespace)) + len(l.secrets(kubeSystemNamespace)); n != 0 ||
		!strings.Contains(join.Status.Message, "Nothing was erased") {
		t.Errorf("before the upload: %d objects, %q", n, join.Status.Message)
	}
	forAPerson(t, join.Status.Message)

	l.opened("m")
	kickstart := l.kickstart()
	if !strings.Contains(kickstart, "%addon com_k4all_installer --role=control\n") || !strings.Contains(kickstart, `"certificateKey": "`+key+`"`) {
		t.Error("the kickstart does not make a control plane")
	}
	if l.pod() != nil {
		t.Error("the pod of the upload is left")
	}
	approval, _ := json.Marshal(l.approvals()[0].Object)

	l.says("Accepted", "The machine fetches the installer", 0, false)
	join = l.reconcile("m")
	if len(l.secrets(cloisterNamespace)) != 1 || join.Status.Phase != k4allv1alpha1.NodeJoinReady {
		t.Errorf("accepted: %+v", join.Status)
	}
	l.says("Installing", "The disk is written", 40, true)
	if l.reconcile("m"); len(l.secrets(cloisterNamespace)) != 0 {
		t.Error("the machine has its kickstart, and the Secret of it is left")
	}

	// It is used at the next start of the machine: the certificates wait for it.
	l.says("Installed", "", 100, true)
	l.issue(l.asks(join, "worker-7"))
	if l.reconcile("m"); l.key() != key {
		t.Error("the node has no Node yet, and the key is gone")
	}
	l.create(labNode("worker-7", false))
	setNodeReady(t, l.c, "worker-7", true, time.Now())
	join = l.reconcile("m")
	l.closed(join, k4allv1alpha1.NodeJoinJoined, "no control plane yet", 1)
	if join.Status.NodeReady {
		t.Error("only its kubelet is there")
	}
	l.skew = 16 * time.Minute
	if join = l.reconcile("m"); !strings.Contains(join.Status.Message, "did not become a control plane: look at its login prompt") {
		t.Errorf("it stopped halfway: %q", join.Status.Message)
	}
	l.skew = 0
	node := &corev1.Node{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: "worker-7"}, node); err != nil {
		t.Fatal(err)
	}
	if _, worker := node.Labels[workerRoleLabel]; worker {
		t.Error("a control plane with the label of a worker")
	}
	node.Labels["node-role.kubernetes.io/control-plane"] = ""
	if err := l.c.Update(context.Background(), node); err != nil {
		t.Fatal(err)
	}
	if join = l.reconcile("m"); !join.Status.NodeReady {
		t.Errorf("a control plane: %+v", join.Status)
	}

	// The key is in no request, approval or event.
	raw, _ := json.Marshal(join)
	last, _ := json.Marshal(l.approvals()[0].Object)
	close(l.events.Events)
	said := string(raw) + string(approval) + string(last)
	for e := range l.events.Events {
		said += e
	}
	if strings.Contains(said, key) || !strings.Contains(said, "NodeJoinJoined") {
		t.Error("the key was said, or nothing was")
	}
}

// Somebody else who had the data also had the key.
func TestNodeJoinMachine_ControlOfAStranger(t *testing.T) {
	l := newControlLab(t)
	l.ask("m", control)
	join := l.opened("m")
	l.issue(l.asks(join, "worker-7"))
	l.create(labNode("worker-7", false))
	join = l.reconcile("m")
	l.closed(join, k4allv1alpha1.NodeJoinFailed, "whoever has those keeps control of it", 0)
}

// Refused for good, and before there is a key.
func TestNodeJoinMachine_ControlRefused(t *testing.T) {
	allowed := func(j *k4allv1alpha1.NodeJoinRequest) { control(j); j.Spec.Machine.AllowNetworkStart = true }
	t.Run("start", func(t *testing.T) {
		l := newControlLab(t)
		for from, says := range map[string]string{"Network": "machine-1 started over the network", "Baseboard": "started through its baseboard controller"} {
			u := l.cloisterHost("machine-1")
			if err := l.c.Get(context.Background(), client.ObjectKeyFromObject(u), u); err != nil {
				t.Fatal(err)
			}
			u.Object["status"].(map[string]any)["startedFrom"] = from
			l.statusOf(u)
			for name, change := range map[string]func(*k4allv1alpha1.NodeJoinRequest){"asked": control, "allowed": allowed} {
				name = strings.ToLower(from) + "-" + name
				join := l.ask(name, change)
				l.closed(join, k4allv1alpha1.NodeJoinFailed, says, 0)
				if !strings.Contains(join.Status.Message, "a boot media that you downloaded and wrote yourself, also when the request allows") ||
					!strings.HasSuffix(join.Status.Message, "Nothing was erased.") {
					t.Errorf("%s: %q", name, join.Status.Message)
				}
				l.nothing(name)
			}
		}
	})
	t.Run("the approval never allows it", func(t *testing.T) {
		l := newControlLab(t)
		l.ask("m", allowed)
		l.opened("m")
		if spec := l.approvals()[0].Object["spec"].(map[string]any); spec["allowNetworkStart"] != nil {
			t.Errorf("the approval: %v", spec)
		}
	})
	t.Run("no shared address", func(t *testing.T) {
		l := newMachineLab(t)
		setNodeReady(t, l.c, "first", true, time.Now())
		l.create(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: kubeSystemNamespace, Name: "kubeadm-config"},
			Data: map[string]string{"ClusterConfiguration": "kind: ClusterConfiguration\n"}})
		// Also when there is more to say, or to wait for.
		l.files = map[string]string{testRelease + "/installer-files.json": ""}
		join := l.ask("m", control)
		l.closed(join, k4allv1alpha1.NodeJoinFailed, "cannot take another control plane", 0)
		if !strings.HasSuffix(join.Status.Message, "Nothing was erased.") {
			t.Errorf("%q", join.Status.Message)
		}
		l.nothing("no shared address")
	})
}

// What passes is waited for, without a key. A worker does not wait.
func TestNodeJoinMachine_ControlWaits(t *testing.T) {
	l := newControlLab(t)
	ctx := context.Background()
	upgrade := func() *k4allv1alpha1.ClusterUpgrade {
		return &k4allv1alpha1.ClusterUpgrade{ObjectMeta: metav1.ObjectMeta{Name: k4allv1alpha1.ClusterUpgradeName},
			Spec: k4allv1alpha1.ClusterUpgradeSpec{TargetRelease: "v2.8.7"}}
	}
	hop := func(value string) {
		node := &corev1.Node{}
		if err := l.c.Get(ctx, types.NamespacedName{Name: "cp-b"}, node); err != nil {
			t.Fatal(err)
		}
		node.Annotations = map[string]string{UpgradeInProgressAnnotation: value}
		if err := l.c.Update(ctx, node); err != nil {
			t.Fatal(err)
		}
	}
	step := func(value string) {
		node := &corev1.Node{}
		if err := l.c.Get(ctx, types.NamespacedName{Name: "cp-b"}, node); err != nil {
			t.Fatal(err)
		}
		if delete(node.Annotations, nodesettings.StepAnnotation); value != "" {
			node.Annotations = map[string]string{nodesettings.StepAnnotation: value}
		}
		if err := l.c.Update(ctx, node); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		begins, ends func()
		says         string
	}{
		"a member that is not Ready": {func() { l.member("cp-a", false) }, func() { l.member("cp-a", true) }, "the one on cp-a is not Ready"},
		"a control plane without a member": {func() { l.noMember("cp-c") }, func() { l.member("cp-c", true) },
			"the one on cp-c is not Ready"},
		"a node in its hop":          {func() { hop("v2.8.7") }, func() { hop("") }, "during an upgrade: node cp-b runs the hop"},
		"a node that takes settings": {func() { step(`{}`) }, func() { step("") }, "takes new settings, which can restart it: cp-b does"},
		"an upgrade": {func() {
			u := upgrade()
			l.create(u)
			u.Status.Phase = k4allv1alpha1.ClusterUpgradeProgressing
			if err := l.c.Status().Update(ctx, u); err != nil {
				t.Fatal(err)
			}
		}, func() { _ = l.c.Delete(ctx, upgrade()) }, "during an upgrade: the ClusterUpgrade to v2.8.7"},
	} {
		t.Run(name, func(t *testing.T) {
			waits := func(join *k4allv1alpha1.NodeJoinRequest) {
				t.Helper()
				if join.Status.Phase != k4allv1alpha1.NodeJoinPending || !strings.Contains(join.Status.Message, tc.says) ||
					!strings.HasSuffix(join.Status.Message, "Nothing was erased.") {
					t.Errorf("%+v", join.Status)
				}
				forAPerson(t, join.Status.Message)
				l.nothing(name)
			}
			tc.begins()
			waits(l.ask("m", control))
			tc.ends()
			if join := l.reconcile("m"); !strings.Contains(join.Status.Message, "uploads the certificates") || l.key() == "" {
				t.Errorf("over: %+v", join.Status)
			}
			// It comes back while the certificates are uploaded: the key goes. An
			// upgrade without a node in its hop waits for the request now.
			tc.begins()
			if name == "an upgrade" {
				if join := l.reconcile("m"); !strings.Contains(join.Status.Message, "uploads the certificates") || l.key() == "" {
					t.Errorf("the upgrade waits, and so does the request: %+v", join.Status)
				}
				l.podEnds("")
			} else {
				l.podEnds(uploadWorked)
				l.reconcile("m")
				waits(l.reconcile("m"))
			}
			_ = l.c.Delete(ctx, machineRequest("m"))
			l.reconcile("m")

			if !strings.Contains(name, "upgrade") {
				if worker := l.ask("w"); worker.Status.Phase != k4allv1alpha1.NodeJoinReady {
					t.Errorf("a worker: %+v", worker.Status)
				}
				_ = l.c.Delete(ctx, machineRequest("w"))
				l.reconcile("w")
			}
			tc.ends()
		})
	}
	// etcd outside the cluster has no pods, and nobody here can tell.
	for _, n := range []string{"cp-a", "cp-b", "cp-c"} {
		l.noMember(n)
	}
	if join := l.ask("m", control); l.key() == "" {
		t.Errorf("without pods of etcd: %+v", join.Status)
	}
}

// A code and a file for a control plane wait for the same. A join that is open
// stays open: only its start is held.
func TestNodeJoin_ControlWaitsWithEveryForm(t *testing.T) {
	l := newControlLab(t)
	ctx := context.Background()
	hop := func(value string) {
		t.Helper()
		node := &corev1.Node{}
		if err := l.c.Get(ctx, types.NamespacedName{Name: "cp-b"}, node); err != nil {
			t.Fatal(err)
		}
		node.Annotations = map[string]string{UpgradeInProgressAnnotation: value}
		if err := l.c.Update(ctx, node); err != nil {
			t.Fatal(err)
		}
	}
	forms := map[string]k4allv1alpha1.NodeJoinRequestSpec{
		k4allv1alpha1.NodeJoinCommand: {Role: "control"},
		k4allv1alpha1.NodeJoinProfile: {Role: "control", Form: k4allv1alpha1.NodeJoinProfile, Profile: testProfile()},
	}
	ask := func(name, form string) *k4allv1alpha1.NodeJoinRequest {
		t.Helper()
		l.create(&k4allv1alpha1.NodeJoinRequest{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: forms[form]})
		return l.reconcile(name)
	}
	end := func(name string) {
		t.Helper()
		_ = l.c.Delete(ctx, machineRequest(name))
		l.reconcile(name)
	}
	for form := range forms {
		t.Run(form, func(t *testing.T) {
			waits := func(join *k4allv1alpha1.NodeJoinRequest, says string) {
				t.Helper()
				if m := join.Status.Message; join.Status.Phase != k4allv1alpha1.NodeJoinPending || !strings.Contains(m, says) ||
					!strings.HasSuffix(m, "The request waits until that is over.") {
					t.Errorf("%+v", join.Status)
				}
				forAPerson(t, join.Status.Message)
				l.nothing(says)
			}
			const away, upgrade = "the one on cp-a is not Ready", "during an upgrade: node cp-b runs the hop"
			l.member("cp-a", false)
			waits(ask("c", form), away)
			l.member("cp-a", true)
			if join := l.reconcile("c"); !strings.Contains(join.Status.Message, "uploads the certificates") {
				t.Fatalf("over: %+v", join.Status)
			}
			// Not open yet: the key goes again.
			hop("v2.8.7")
			l.podEnds(uploadWorked)
			l.reconcile("c")
			waits(l.reconcile("c"), upgrade)
			hop("")
			l.reconcile("c")
			key := l.key()
			l.uploads(key)
			l.podEnds(uploadWorked)
			join := l.reconcile("c")
			if join.Status.Phase != k4allv1alpha1.NodeJoinReady {
				t.Fatalf("not open: %+v", join.Status)
			}
			token, made := join.Status.TokenID, len(l.secrets(kubeSystemNamespace))

			l.member("cp-a", false)
			hop("v2.8.7")
			if join = l.reconcile("c"); join.Status.Phase != k4allv1alpha1.NodeJoinReady || join.Status.TokenID != token ||
				len(l.secrets(kubeSystemNamespace)) != made || string(l.secrets(joinNamespace)[0].Data["certificate-key"]) != key {
				t.Errorf("an open join: %+v", join.Status)
			}
			l.member("cp-a", true)
			hop("")

			// One at a time, whatever the forms.
			others := map[string]*k4allv1alpha1.NodeJoinRequest{"m": l.ask("m", control)}
			for other := range forms {
				others["c-"+other] = ask("c-"+other, other)
			}
			for name, other := range others {
				if other.Status.Phase != k4allv1alpha1.NodeJoinPending || !strings.Contains(other.Status.Message, "Waits for the request c to end") {
					t.Errorf("%s: %+v", name, other.Status)
				}
				end(name)
			}
			end("c")
			l.nothing("the end")
		})
	}

	// What never passes is not waited for.
	config := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: kubeSystemNamespace, Name: "kubeadm-config"}}
	config.Data = map[string]string{"ClusterConfiguration": "kind: ClusterConfiguration\n"}
	if err := l.c.Update(ctx, config); err != nil {
		t.Fatal(err)
	}
	l.member("cp-a", false)
	for form := range forms {
		if join := ask("c", form); join.Status.Phase != k4allv1alpha1.NodeJoinFailed || !strings.Contains(join.Status.Message, "cannot take another control plane") {
			t.Errorf("%s without a shared address: %+v", form, join.Status)
		}
		end("c")
	}
}

// One request for a control plane is open at a time, whatever its form.
func TestNodeJoinMachine_TwoControlPlanes(t *testing.T) {
	l := newControlLab(t)
	ctx := context.Background()
	first, second := l.cloisterHost("machine-1"), l.cloisterHost("machine-2")
	if err := l.c.Get(ctx, client.ObjectKeyFromObject(first), first); err != nil {
		t.Fatal(err)
	}
	second.Object["spec"] = map[string]any{}
	l.create(second)
	second.Object["status"] = first.Object["status"]
	l.statusOf(second)
	other := func(j *k4allv1alpha1.NodeJoinRequest) {
		control(j)
		j.Spec.Machine.Host, j.Spec.Machine.Name = "machine-2", ""
	}

	l.ask("m1", control)
	key := l.key()
	waits := func(when string) {
		t.Helper()
		if join := l.reconcile("m2"); join.Status.Phase != k4allv1alpha1.NodeJoinPending ||
			!strings.Contains(join.Status.Message, "Waits for the request m1 to end: one control plane joins at a time. Nothing was erased.") {
			t.Errorf("%s: %+v", when, join.Status)
		}
		if l.key() != key {
			t.Errorf("%s: another key", when)
		}
	}
	l.ask("m2", other)
	waits("during the upload")
	l.opened("m1")
	waits("while the first is open")
	if command := l.request("c", "control"); command.Status.Phase != k4allv1alpha1.NodeJoinPending {
		t.Errorf("one with a code: %+v", command.Status)
	}

	// The time of the second one runs, also while it waits.
	l.skew = 31 * time.Minute
	if join := l.reconcile("m2"); join.Status.Phase != k4allv1alpha1.NodeJoinExpired || l.key() != key || len(l.approvals()) != 1 {
		t.Errorf("not begun in time: %+v", join.Status)
	}
	l.skew = 0
	for _, name := range []string{"c", "m1"} {
		_ = l.c.Delete(ctx, machineRequest(name))
		l.reconcile(name)
	}
	l.nothing("the first one is deleted")
	if join := l.ask("m3", other); !strings.Contains(join.Status.Message, "uploads the certificates") || l.key() == key || l.key() == "" {
		t.Errorf("the next one: %+v", join.Status)
	}
}

// A request ends when its node has a Node. Its member of etcd comes after that:
// until then the next request does not open, or it would fail as soon as the
// new member is seen and is not Ready.
func TestNodeJoin_TheNextControlPlaneWaitsForTheOneThatJoined(t *testing.T) {
	l := newControlLab(t)
	ctx := context.Background()
	l.ask("m1", control)
	join := l.opened("m1")
	l.says("Installed", "", 100, true)
	l.issue(l.asks(join, "worker-7"))
	l.create(labNode("worker-7", false))
	if join = l.reconcile("m1"); join.Status.Phase != k4allv1alpha1.NodeJoinJoined {
		t.Fatalf("%+v", join.Status)
	}

	const waits = "One control plane joins at a time, and worker-7 is none yet"
	next := l.request("c", "control")
	if next.Status.Phase != k4allv1alpha1.NodeJoinPending || !strings.Contains(next.Status.Message, waits) || l.key() != "" {
		t.Fatalf("no member of etcd yet: %+v", next.Status)
	}
	forAPerson(t, next.Status.Message)
	l.member("worker-7", false)
	if next = l.reconcile("c"); !strings.Contains(next.Status.Message, waits) {
		t.Errorf("its member starts: %+v", next.Status)
	}
	node := &corev1.Node{}
	if err := l.c.Get(ctx, types.NamespacedName{Name: "worker-7"}, node); err != nil {
		t.Fatal(err)
	}
	node.Labels["node-role.kubernetes.io/control-plane"] = ""
	if err := l.c.Update(ctx, node); err != nil {
		t.Fatal(err)
	}
	l.member("worker-7", true)
	if next = l.reconcile("c"); !strings.Contains(next.Status.Message, "uploads the certificates") {
		t.Errorf("it is a control plane: %+v", next.Status)
	}

	// One that stopped halfway holds nobody for ever.
	l.podEnds(uploadWorked)
	_ = l.c.Delete(ctx, machineRequest("c"))
	l.reconcile("c")
	l.noMember("worker-7")
	delete(node.Labels, "node-role.kubernetes.io/control-plane")
	if err := l.c.Update(ctx, node); err != nil {
		t.Fatal(err)
	}
	if next = l.request("c2", "control"); !strings.Contains(next.Status.Message, waits) {
		t.Errorf("halfway: %+v", next.Status)
	}
	l.skew = 16 * time.Minute
	if next = l.reconcile("c2"); strings.Contains(next.Status.Message, waits) {
		t.Errorf("after a quarter of an hour: %+v", next.Status)
	}
}

// An open request ends when the cluster cannot take its machine any more, as
// long as the machine has nothing.
func TestNodeJoinMachine_ControlLost(t *testing.T) {
	for name, tc := range map[string]struct {
		do   func(l *machineLab)
		says string
	}{
		"a member of etcd": {func(l *machineLab) { l.member("cp-b", false) }, "the one on cp-b is not Ready"},
		"another upload": {func(l *machineLab) {
			for _, name := range []string{kubeadmCertsSecret, "bootstrap-token-proxy1"} {
				_ = l.c.Delete(context.Background(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: kubeSystemNamespace, Name: name}})
			}
		}, "are gone: somebody deleted them, or made another upload"},
	} {
		for _, begun := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s-begun-%v", strings.ReplaceAll(name, " ", "-"), begun), func(t *testing.T) {
				l := newControlLab(t)
				l.ask("m", control)
				l.opened("m")
				l.says("Accepted", "", 0, false)
				if join := l.reconcile("m"); join.Status.Phase != k4allv1alpha1.NodeJoinReady {
					t.Fatalf("%+v", join.Status)
				}
				tc.do(l)
				if begun {
					l.says("Installing", "", 10, true)
					if join := l.reconcile("m"); join.Status.Phase != k4allv1alpha1.NodeJoinReady || l.key() == "" {
						t.Errorf("the disk is written, and the join was ended: %+v", join.Status)
					}
					return
				}
				join := l.reconcile("m")
				l.closed(join, k4allv1alpha1.NodeJoinFailed, tc.says, 0)
				if !strings.HasSuffix(join.Status.Message, "Nothing was erased. Make a new request.") {
					t.Errorf("%q", join.Status.Message)
				}
				l.nothing(name)
			})
		}
	}
	t.Run("the machine began in this moment", func(t *testing.T) {
		l := newControlLab(t)
		l.ask("m", control)
		l.opened("m")
		read, err := l.r.nodeApproval(context.Background(), &k4allv1alpha1.NodeJoinRequest{ObjectMeta: metav1.ObjectMeta{UID: l.reconcile("m").UID}})
		if err != nil || read == nil {
			t.Fatal(read, err)
		}
		l.says("Installing", "", 10, true)
		if left, err := l.r.takeBack(context.Background(), read); !left || err != nil || len(l.approvals()) != 1 {
			t.Errorf("left %v, %v, %d approvals", left, err, len(l.approvals()))
		}
	})
}

// The operator stops at each write, while it opens the join and while it ends
// it. The next one finds the key by the label, uses the same one, and leaves
// none.
func TestNodeJoinMachine_ControlRestart(t *testing.T) {
	l := newControlLab(t)
	ctx := context.Background()
	reconcile := func(n int) (stopped bool) {
		l.fuse, l.burnt = n, false
		_, _ = l.r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "m"}})
		stopped, l.fuse = l.burnt, 0
		l.restart()
		return stopped
	}
	request := func() {
		join := machineRequest("m")
		control(join)
		l.create(join)
	}
	withdraw := func() {
		_ = l.c.Delete(ctx, machineRequest("m"))
		l.reconcile("m")
		// The kubelet ends the pod, and until then the key stays.
		_ = l.c.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(joinNamespace), client.GracePeriodSeconds(0))
		l.reconcile("m")
	}
	// uploaded brings the request to the point where kubeadm is done.
	uploaded := func() {
		l.uploads(l.key())
		l.podEnds(uploadWorked)
	}
	writes := map[string]int{}
	for n := 1; ; n++ {
		request()
		stopped := reconcile(n)
		if l.reconcile("m"); l.key() == "" || l.pod() == nil {
			t.Fatalf("the upload, stopped at write %d: nothing uploads", n)
		}
		withdraw()
		l.nothing(fmt.Sprintf("the upload, stopped at write %d, deleted", n))
		if !stopped {
			writes["upload"] = n - 1
			break
		}
	}
	for n := 1; ; n++ {
		request()
		l.reconcile("m")
		key := l.key()
		uploaded()
		stopped := reconcile(n)
		join := l.reconcile("m")
		if join.Status.Phase != k4allv1alpha1.NodeJoinReady || l.key() != key || !strings.Contains(l.kickstart(), key) || len(l.approvals()) != 1 {
			t.Fatalf("opening, stopped at write %d: %+v", n, join.Status)
		}
		withdraw()
		l.nothing(fmt.Sprintf("opening, stopped at write %d, deleted", n))
		if !stopped {
			writes["open"] = n - 1
			break
		}
	}
	for _, end := range []string{"withdrawn", "expired", "joined"} {
		for n := 1; ; n++ {
			request()
			l.reconcile("m")
			uploaded()
			join := l.reconcile("m")
			approvals := 0
			switch end {
			case "withdrawn":
				_ = l.c.Delete(ctx, join)
			case "expired":
				l.skew = time.Hour
			case "joined":
				l.says("Installed", "", 100, true)
				l.issue(l.asks(join, "worker-7"))
				if err := l.c.Create(ctx, labNode("worker-7", true)); err != nil {
					t.Fatal(err)
				}
				approvals = 1 // it says what became of the machine
			}
			stopped := reconcile(n)
			join = l.reconcile("m")
			if left := len(l.secrets(joinNamespace)) + len(l.secrets(kubeSystemNamespace)) + len(l.secrets(cloisterNamespace)); left != 0 ||
				len(l.approvals()) != approvals {
				t.Errorf("%s, stopped at write %d: %d Secrets and %d approvals are left: %+v", end, n, left, len(l.approvals()), join.Status)
			}
			l.skew = 0
			_ = l.c.Delete(ctx, labNode("worker-7", true))
			for i := range l.approvals() {
				_ = l.c.Delete(ctx, &l.approvals()[i])
			}
			l.skew = 16 * time.Minute // a deleted one waits so long for its node
			withdraw()
			l.skew = 0
			_ = l.c.DeleteAllOf(ctx, &certificatesv1.CertificateSigningRequest{})
			if !stopped {
				writes[end] = n - 1
				break
			}
		}
	}
	// The finalizer, the key, its pod, the status; the pod, the token, the approval,
	// the kickstart, the status; and the ends with the key as the last Secret.
	if writes["upload"] != 4 || writes["open"] != 5 || writes["withdrawn"] != 7 || writes["expired"] != 7 || writes["joined"] != 6 {
		t.Errorf("writes: %v", writes)
	}
}
