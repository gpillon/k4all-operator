package controller

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/nodesettings"
)

// A control plane died and its Node was deleted, and its member is still in
// etcd: all that is in the API looks right, and etcd would refuse the new one.
func TestNodeJoinMachine_AMemberLeftInEtcd(t *testing.T) {
	l := newControlLab(t)
	l.ask("m", control)
	script := l.pod().Spec.Containers[0].Env[0].Value
	if !strings.HasPrefix(script, "nodes='cp-a cp-b cp-c'\n") {
		t.Errorf("the control planes: %.60q", script)
	}
	for name, tc := range map[string]struct{ result, says string }{
		"a member": {`{"exit":91,"left":[{"id":"10276657743932975437","name":"cp-d","peer":"https://10.0.0.4:2380"}]}`,
			"still has the member cp-d, and no control plane"},
		"one that never started": {`{"exit":91,"left":[{"id":"10276657743932975437","name":"","peer":"https://10.0.0.4:2380"}]}`,
			"the member at https://10.0.0.4:2380, which never started, and"},
		"etcd is silent": {`{"exit":91,"left":[]}`, "does not tell its members on cp-b"},
	} {
		// The pod has said it and still runs.
		l.log = "K4ALL-RESULT " + tc.result
		pod := l.pod()
		pod.Status.Phase = corev1.PodRunning
		if err := l.c.Status().Update(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
		if join := l.reconcile("m"); !strings.Contains(join.Status.Message, tc.says) || l.key() == "" {
			t.Errorf("%s, the pod still runs: %+v", name, join.Status)
		}
		l.podEnds(l.log)
		join := l.reconcile("m")
		if join.Status.Phase != k4allv1alpha1.NodeJoinPending || !strings.Contains(join.Status.Message, tc.says) ||
			!strings.HasSuffix(join.Status.Message, "Nothing was erased.") {
			t.Errorf("%s: %+v", name, join.Status)
		}
		if left := "/peer.key member remove 8e9e05c52164694d."; name != "etcd is silent" && !strings.Contains(join.Status.Message, left) {
			t.Errorf("%s: what to do: %q", name, join.Status.Message)
		}
		forAPerson(t, join.Status.Message)
		l.nothing(name)
		// It looks again, and still says what it waits for.
		if join = l.reconcile("m"); !strings.Contains(join.Status.Message, tc.says) || l.pod() == nil {
			t.Errorf("%s, once more: %+v", name, join.Status)
		}
	}
	l.opened("m")
}

// What holds an upgrade and the node settings, and what does not.
func TestControlPlaneJoins(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	at := func(d time.Duration) *metav1.Time { t := metav1.NewTime(now.Add(d)); return &t }
	labelled := labNode("new-cp", true)
	for name, tc := range map[string]struct {
		role    string
		status  k4allv1alpha1.NodeJoinRequestStatus
		secret  bool
		deleted bool
		node    *corev1.Node
		later   time.Duration
		says    string
	}{
		"waits":           {status: k4allv1alpha1.NodeJoinRequestStatus{Phase: k4allv1alpha1.NodeJoinPending}},
		"begins":          {status: k4allv1alpha1.NodeJoinRequestStatus{Phase: k4allv1alpha1.NodeJoinPending}, secret: true, says: "of the NodeJoinRequest j: no node starts"},
		"began long ago":  {status: k4allv1alpha1.NodeJoinRequestStatus{Phase: k4allv1alpha1.NodeJoinPending}, secret: true, later: 3 * time.Hour},
		"open":            {status: k4allv1alpha1.NodeJoinRequestStatus{Phase: k4allv1alpha1.NodeJoinReady, ExpiresAt: at(time.Hour)}, says: "delete the request"},
		"over":            {status: k4allv1alpha1.NodeJoinRequestStatus{Phase: k4allv1alpha1.NodeJoinReady, ExpiresAt: at(-time.Hour)}, secret: true},
		"a worker":        {role: k4allv1alpha1.NodeJoinWorker, status: k4allv1alpha1.NodeJoinRequestStatus{Phase: k4allv1alpha1.NodeJoinReady, ExpiresAt: at(time.Hour)}, secret: true},
		"failed":          {status: k4allv1alpha1.NodeJoinRequestStatus{Phase: k4allv1alpha1.NodeJoinFailed, ExpiresAt: at(time.Hour)}, secret: true},
		"expired":         {status: k4allv1alpha1.NodeJoinRequestStatus{Phase: k4allv1alpha1.NodeJoinExpired, ExpiresAt: at(time.Hour)}, secret: true},
		"deleted":         {status: k4allv1alpha1.NodeJoinRequestStatus{Phase: k4allv1alpha1.NodeJoinReady, ExpiresAt: at(time.Hour)}, secret: true, deleted: true},
		"its member":      {status: k4allv1alpha1.NodeJoinRequestStatus{Phase: k4allv1alpha1.NodeJoinJoined, NodeName: "new-cp", CompletionTime: at(-time.Minute)}, node: labNode("new-cp", false), says: "new-cp, whose member of etcd starts"},
		"stopped halfway": {status: k4allv1alpha1.NodeJoinRequestStatus{Phase: k4allv1alpha1.NodeJoinJoined, NodeName: "new-cp", CompletionTime: at(-16 * time.Minute)}, node: labNode("new-cp", false)},
		"a control plane": {status: k4allv1alpha1.NodeJoinRequestStatus{Phase: k4allv1alpha1.NodeJoinJoined, NodeName: "new-cp", CompletionTime: at(-time.Minute)}, node: labelled},
	} {
		t.Run(name, func(t *testing.T) {
			join := &k4allv1alpha1.NodeJoinRequest{ObjectMeta: metav1.ObjectMeta{Name: "j", Finalizers: []string{nodeJoinFinalizer}},
				Spec: k4allv1alpha1.NodeJoinRequestSpec{Role: k4allv1alpha1.NodeJoinControl}}
			if tc.role != "" {
				join.Spec.Role = tc.role
			}
			if err := c.Create(ctx, join); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = c.Get(ctx, client.ObjectKeyFromObject(join), join)
				join.Finalizers = nil
				_ = c.Update(ctx, join)
				_ = c.Delete(ctx, join)
			})
			join.Status = tc.status
			if err := c.Status().Update(ctx, join); err != nil {
				t.Fatal(err)
			}
			if tc.secret {
				code := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: joinNamespace, Name: nodeJoinObject(join), Labels: map[string]string{nodeJoinLabel: nodeJoinID(join)}}}
				if err := c.Create(ctx, code); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = c.Delete(ctx, code) })
			}
			if tc.deleted {
				if err := c.Delete(ctx, join); err != nil {
					t.Fatal(err)
				}
			}
			var nodes []corev1.Node
			if tc.node != nil {
				nodes = append(nodes, *tc.node)
			}
			got, err := controlPlaneJoins(ctx, c, joinNamespace, nodes, now.Add(tc.later))
			if err != nil || (tc.says == "") != (got == "") || !strings.Contains(got, tc.says) {
				t.Errorf("%q, %v, want %q", got, err, tc.says)
			}
		})
	}
}

// joinsReader runs do after the Secrets of a request were listed, the last look at it.
type joinsReader struct {
	client.Reader
	do func()
}

func (r joinsReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	err := r.Reader.List(ctx, list, opts...)
	if _, secrets := list.(*corev1.SecretList); secrets {
		r.do()
	}
	return err
}

// An upgrade and a control plane that joins: the one that is there first goes
// on, and the other waits and says so, also when both begin in one moment.
func TestNodeJoin_AnUpgradeAndAControlPlane(t *testing.T) {
	l := newJoinLab(t)
	l.shares()
	ctx := context.Background()
	names := []string{"cp-a", "cp-b", "cp-c"}
	for _, n := range names {
		node := &corev1.Node{}
		if err := l.c.Get(ctx, types.NamespacedName{Name: n}, node); err != nil {
			t.Fatal(err)
		}
		node.Annotations = map[string]string{k4allv1alpha1.NodeTypeAnnotation: "control", k4allv1alpha1.NodeReleaseAnnotation: "v2.5.0"}
		if err := l.c.Update(ctx, node); err != nil {
			t.Fatal(err)
		}
		setNodeReady(t, l.c, n, true, time.Now())
	}
	lock := &NodeLock{}
	l.r.Lock = lock
	b := newUpgradeTestbed(t)
	b.r.Lock = lock
	taken := func() (out []string) {
		for _, n := range names {
			if b.node(n).Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != "" {
				out = append(out, n)
			}
		}
		return out
	}
	b.reconcile()

	// The request is first, from its key on, before its code is there.
	l.request("c1", "control")
	b.targetNextRelease()
	waits := func(when string) {
		t.Helper()
		cu := b.reconcile()
		if n := taken(); len(n) != 0 || cu.Status.Phase != k4allv1alpha1.ClusterUpgradeProgressing ||
			!strings.Contains(cu.Status.Message, "waiting for the new control plane of the NodeJoinRequest c1") {
			t.Fatalf("%s: %v in their hop, %s %q", when, n, cu.Status.Phase, cu.Status.Message)
		}
	}
	waits("the upload")
	if join := l.reconcile("c1"); len(l.secrets(joinNamespace)) != 1 {
		t.Fatalf("the request waits for the upgrade that waits for it: %+v", join.Status)
	}
	l.uploads(string(l.secrets(joinNamespace)[0].Data["certificate-key"]))
	l.podEnds(uploadWorked)
	join := l.reconcile("c1")
	if join.Status.Phase != k4allv1alpha1.NodeJoinReady {
		t.Fatalf("%+v", join.Status)
	}
	b.r.Lock, l.r.Lock = &NodeLock{}, &NodeLock{} // the operator starts again
	waits("it is open")
	b.r.Lock, l.r.Lock = lock, lock
	if err := l.c.Delete(ctx, join); err != nil {
		t.Fatal(err)
	}
	l.reconcile("c1")

	// In one moment: the upgrade, which nobody sees yet, has read that the
	// request has nothing yet when it begins.
	stopped := &k4allv1alpha1.ClusterUpgrade{}
	if err := l.c.Get(ctx, types.NamespacedName{Name: k4allv1alpha1.ClusterUpgradeName}, stopped); err != nil {
		t.Fatal(err)
	}
	stopped.Spec.TargetRelease = ""
	if err := l.c.Update(ctx, stopped); err != nil {
		t.Fatal(err)
	}
	if cu := b.reconcile(); cu.Status.Phase != k4allv1alpha1.ClusterUpgradeIdle || len(taken()) != 0 {
		t.Fatalf("%v in their hop, %s", taken(), cu.Status.Phase)
	}
	b.targetNextRelease()
	l.create(&k4allv1alpha1.NodeJoinRequest{ObjectMeta: metav1.ObjectMeta{Name: "c2"}, Spec: k4allv1alpha1.NodeJoinRequestSpec{Role: "control"}})
	done := make(chan error, 1)
	reader := joinsReader{Reader: b.c}
	reader.do = func() {
		go func() {
			_, err := l.r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "c2"}})
			done <- err
		}()
		select {
		case err := <-done:
			done <- err
		case <-time.After(time.Second):
		}
	}
	b.r.APIReader = reader
	cu := b.reconcile()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n, keys := taken(), len(l.secrets(joinNamespace)); len(n) != 1 || keys != 0 {
		t.Errorf("%v in their hop, and %d keys: %q", n, keys, cu.Status.Message)
	}
	if join = l.reconcile("c2"); join.Status.Phase != k4allv1alpha1.NodeJoinPending || !strings.Contains(join.Status.Message, "during an upgrade") {
		t.Errorf("%+v", join.Status)
	}
}

// The rollout of the node settings waits in the same way.
func TestNodeSettings_WaitForAControlPlaneThatJoins(t *testing.T) {
	b := newSettingsTestbed(t, settingsNode("nj-cp", "bootstrap"), settingsNode("nj-w", "worker"))
	ctx := context.Background()
	join := &k4allv1alpha1.NodeJoinRequest{ObjectMeta: metav1.ObjectMeta{Name: "nj"}, Spec: k4allv1alpha1.NodeJoinRequestSpec{Role: k4allv1alpha1.NodeJoinControl}}
	if err := b.c.Create(ctx, join); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.c.Delete(context.Background(), join) })
	expires := metav1.NewTime(time.Now().Add(time.Hour))
	join.Status = k4allv1alpha1.NodeJoinRequestStatus{Phase: k4allv1alpha1.NodeJoinReady, ExpiresAt: &expires}
	if err := b.c.Status().Update(ctx, join); err != nil {
		t.Fatal(err)
	}
	b.setNodes(&k4allv1alpha1.NodesConfig{Hugepages: map[string]int32{"1Gi": 2}})
	step := func() string {
		return fmt.Sprint(b.node("nj-cp").Annotations[nodesettings.StepAnnotation], b.node("nj-w").Annotations[nodesettings.StepAnnotation])
	}
	cond := meta.FindStatusCondition(b.reconcile().Status.Conditions, k4allv1alpha1.ConditionNodeSettingsRollout)
	if step() != "" || cond == nil || cond.Reason != nodesettings.ReasonControlPlaneJoining || !strings.Contains(cond.Message, "NodeJoinRequest nj") {
		t.Errorf("steps %q, condition %+v", step(), cond)
	}
	if err := b.c.Delete(ctx, join); err != nil {
		t.Fatal(err)
	}
	if b.reconcile(); step() == "" {
		t.Error("the request is gone, and the settings do not go on")
	}
}
