package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	apiwait "k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/clusterupgrade"
)

// hookedClient calls do before and after each write of an object, and before
// each write of a status.
type hookedClient struct {
	client.Client
	do func(obj client.Object) error
}

func (c hookedClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if err := c.do(obj); err != nil {
		return err
	}
	return errors.Join(c.Client.Create(ctx, obj, opts...), c.do(obj))
}

func (c hookedClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if err := c.do(obj); err != nil {
		return err
	}
	return errors.Join(c.Client.Update(ctx, obj, opts...), c.do(obj))
}

func (c hookedClient) Status() client.SubResourceWriter {
	_ = c.do(nil)
	return c.Client.Status()
}

// hookedReader calls do after each list of the NetworkBridges.
type hookedReader struct {
	client.Reader
	do func()
}

func (r hookedReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	err := r.Reader.List(ctx, list, opts...)
	if _, bridges := list.(*k4allv1alpha1.NetworkBridgeList); bridges {
		r.do()
	}
	return err
}

// The status says Applying before the node's NNCP is written, and whatever
// comes of that write: an upgrade reads the phase alone. Without a change
// nothing is written.
func TestNetwork_ApplyingIsSaidBeforeTheNodeIsWritten(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false))
	lab.reports("net-w1", plainNode())
	b := testBridge(labBrlab, nics("ens19"))
	lab.create(&b)
	vms := testNetwork("vms", labBrlab, 100, nil)
	lab.create(&vms)
	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	lab.reports("net-w1", bridgedNode("192.168.77.11"))
	lab.reconcile()
	if got := lab.bridge(labBrlab); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady || lab.upgradeWaits() != "" {
		t.Fatalf("at rest: %s (%s); an upgrade waits: %q", got.Status.Phase, got.Status.Message, lab.upgradeWaits())
	}
	lab.settled("at rest")

	got := lab.bridge(labBrlab)
	got.Spec.MTU = ptr.To(int32(9000))
	lab.update(got)
	if why := lab.upgradeWaits(); !strings.Contains(why, "k4all has not looked at yet") {
		t.Errorf("before k4all looks at the change, an upgrade waits: %q", why)
	}
	before, writes := lab.generations("net-w1"), 0
	announced, refused := lab.r.Client, errors.New("the API server does not answer")
	lab.r.Client = hookedClient{Client: announced, do: func(obj client.Object) error {
		if obj == nil || obj.GetObjectKind().GroupVersionKind() != nncpGVK {
			return nil
		}
		writes++
		return refused
	}}
	if _, err := lab.r.Reconcile(context.Background(), networkRequest); !errors.Is(err, refused) || writes != 1 {
		t.Fatalf("the write of the NNCP: %v (%d of them)", err, writes)
	}
	is := lab.bridge(labBrlab)
	if s := bridgeNode(is, "net-w1"); is.Status.Phase != k4allv1alpha1.NetworkPhaseApplying || s.Phase != k4allv1alpha1.NetworkPhaseApplying ||
		is.Status.ObservedGeneration != is.Generation {
		t.Errorf("as the NNCP is written: %s of generation %d (%d); the node %+v", is.Status.Phase, is.Status.ObservedGeneration, is.Generation, s)
	}
	lab.untouched("the write that failed", before)

	// A write that is refused for good: the status says why, once.
	refused = apierrors.NewForbidden(schema.GroupResource{Group: nncpGVK.Group, Resource: "nodenetworkconfigurationpolicies"}, networkNNCPName("net-w1"),
		errors.New("no policy is taken now"))
	version := ""
	for try := range 3 {
		if _, err := lab.r.Reconcile(context.Background(), networkRequest); !errors.Is(err, refused) {
			t.Fatalf("the refused write: %v", err)
		}
		is := lab.bridge(labBrlab)
		if s := bridgeNode(is, "net-w1"); is.Status.Phase != k4allv1alpha1.NetworkPhaseApplying || s.Phase != k4allv1alpha1.NetworkPhaseApplying ||
			!strings.Contains(s.Message, "write the NNCP") || !strings.Contains(is.Status.Message, "no policy is taken now") {
			t.Errorf("the refused write: %s (%s); the node %+v", is.Status.Phase, is.Status.Message, s)
		}
		if try > 0 && is.ResourceVersion != version {
			t.Error("the refused write is said again though nothing changed")
		}
		version = is.ResourceVersion
	}
	lab.untouched("the refused write", before)
	lab.r.Client = announced
	lab.reconcile()
	if got := lab.generations("net-w1"); got["net-w1"] == before["net-w1"] {
		t.Error("the NNCP is not written once the API server answers")
	}
	if s := bridgeNode(lab.bridge(labBrlab), "net-w1"); s.Message != "" {
		t.Errorf("once it is written the node says %q", s.Message)
	}
	lab.settled("while nmstate works")
	lab.enacts("net-w1", "Available", "")
	lab.reconcile()
	if got := lab.bridge(labBrlab); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady {
		t.Errorf("once nmstate applied it: %s (%s)", got.Status.Phase, got.Status.Message)
	}
}

// A network's attachments cannot all be written: a namespace does not exist,
// or is being deleted, or the API server refuses one. The node's side of a
// change goes on and ends all the same. The network says Failed, and why, and
// holds no upgrade, three days later as at once; and it gets its attachments
// once it can.
func TestNetwork_AnAttachmentThatCannotBeWrittenHoldsNoUpgrade(t *testing.T) {
	const team = "net-attachments"
	ctx := context.Background()
	lab, _ := usedNetworkLab(t, "")
	n := lab.network(labVMs)
	n.Spec.WorkloadAccess.Namespaces = []string{metav1.NamespaceDefault, team}
	lab.update(n)
	namespace := func() *corev1.Namespace { return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: team}} }
	// ends plays the namespace controller on a namespace that is deleted.
	ends := func() {
		ns := namespace()
		if err := lab.c.Get(ctx, client.ObjectKeyFromObject(ns), ns); err != nil {
			t.Fatal(err)
		}
		ns.Spec.Finalizers = nil
		if err := lab.c.SubResource("finalize").Update(ctx, ns); err != nil {
			t.Fatal(err)
		}
	}
	// changes gives the bridge an MTU, which writes the node and every
	// attachment, and has nmstate apply it.
	changes := func(mtu int32, says string) {
		t.Helper()
		before := lab.generations("net-w1")
		b := lab.bridge(labBrlab)
		b.Spec.MTU = ptr.To(mtu)
		lab.update(b)
		lab.reconcile()
		if got := lab.generations("net-w1"); got["net-w1"] == before["net-w1"] || lab.upgradeWaits() == "" {
			t.Errorf("%s: the node is not written (%v), or an upgrade does not wait (%q)", says, got, lab.upgradeWaits())
		}
		lab.enacts("net-w1", "Available", "")
		if wait := lab.reconcile(); wait <= 0 || wait > nmstatePoll {
			t.Errorf("%s: looked at again in %s", says, wait)
		}
		versions := ""
		for range 3 {
			got := lab.network(labVMs)
			if got.Status.Phase != k4allv1alpha1.NetworkPhaseFailed || !strings.Contains(got.Status.Message, says) || len(got.Status.Attachments) != 1 ||
				got.Status.Nodes[0].Phase != k4allv1alpha1.NetworkPhaseReady || lab.bridge(labBrlab).Status.Phase != k4allv1alpha1.NetworkPhaseReady {
				t.Errorf("%s: %s (%s), %+v, %+v", says, got.Status.Phase, got.Status.Message, got.Status.Nodes, got.Status.Attachments)
			}
			if why := lab.upgradeWaits(); why != "" {
				t.Errorf("%s: an upgrade waits: %s", says, why)
			}
			if is := got.ResourceVersion; versions != "" && versions != is {
				t.Errorf("%s: the network is written again though nothing changed", says)
			} else {
				versions = is
			}
			lab.now = lab.now.Add(24 * time.Hour)
			lab.reconcile()
		}
	}
	ready := func(step string) {
		t.Helper()
		lab.reconcile()
		if got := lab.network(labVMs); got.Status.Phase != k4allv1alpha1.NetworkPhaseReady || len(got.Status.Attachments) != 2 {
			t.Errorf("%s: %s (%s), %+v", step, got.Status.Phase, got.Status.Message, got.Status.Attachments)
		}
	}

	changes(9000, "the namespace net-attachments does not exist")
	lab.create(namespace())
	ready("the namespace is made")

	if err := lab.c.Delete(ctx, namespace()); err != nil {
		t.Fatal(err)
	}
	nad := &unstructured.Unstructured{}
	nad.SetGroupVersionKind(nadGVK)
	nad.SetNamespace(team)
	nad.SetName(labVMs)
	if err := lab.c.Delete(ctx, nad); err != nil {
		t.Fatal(err)
	}
	changes(1400, "the namespace net-attachments is being deleted")
	ends()
	lab.create(namespace())
	t.Cleanup(func() { _ = lab.c.Delete(ctx, namespace()); ends() })

	served := lab.r.Client
	refuses := func(refusal error) {
		lab.r.Client = hookedClient{Client: served, do: func(obj client.Object) error {
			if obj == nil || obj.GetObjectKind().GroupVersionKind() != nadGVK || obj.GetNamespace() != team {
				return nil
			}
			return refusal
		}}
	}
	refuses(apierrors.NewForbidden(schema.GroupResource{Resource: "network-attachment-definitions"}, labVMs, errors.New("exceeded quota")))
	changes(9000, "exceeded quota")
	lab.r.Client = served
	ready("the quota is raised")
	// The service of a webhook is gone.
	refuses(apierrors.NewInternalError(errors.New("failed calling webhook")))
	changes(1400, "failed calling webhook")
	lab.r.Client = served
	ready("the webhook is back")
}

// Something begins to change a node while the rollout decides on its step:
// the nodes are read again once the status says Applying, and the step is
// not taken. The object waits for that then, as for any upgrade.
func TestNetwork_AStepIsNotTakenWhenANodeBecameBusyMeanwhile(t *testing.T) {
	lab := newNetworkLab(t, true, labNode("net-w1", false), labNode("net-w2", false))
	lab.reports("net-w1", plainNode())
	lab.reports("net-w2", plainNode())
	b := testBridge(labBrlab, nics("ens19"))
	lab.create(&b)
	announced, marked := lab.r.Client, false
	lab.r.Client = hookedClient{Client: announced, do: func(obj client.Object) error {
		if obj == nil && !marked {
			marked = true
			lab.switches("net-w2", `{"id":"0a1b2c3d"}`)
		}
		return nil
	}}
	if wait := lab.reconcile(); wait <= 0 || wait > time.Second || !marked {
		t.Errorf("looked at again in %s (marked: %v)", wait, marked)
	}
	if lab.nncp("net-w1") != nil {
		t.Fatal("the NNCP is written while another node is busy")
	}
	lab.reconcile()
	if s := bridgeNode(lab.bridge(labBrlab), "net-w1"); s.Phase != k4allv1alpha1.NetworkPhasePending || s.Reason != k4allv1alpha1.NetworkReasonNodesBusy ||
		lab.nncp("net-w1") != nil || lab.upgradeWaits() != "" {
		t.Errorf("while the other node is busy: %+v; an upgrade waits: %q", s, lab.upgradeWaits())
	}
	lab.switches("net-w2", "")
	lab.reconcile()
	if lab.nncp("net-w1") == nil {
		t.Error("the rollout did not go on")
	}
}

// A network change begins while the upgrade checks whether the node is ready
// to be drained, which takes its time: the network is read once more before
// the cordon, and the upgrade waits for it.
func TestClusterUpgrade_TheNetworkIsReadAgainBeforeACordon(t *testing.T) {
	b, _ := clusterStepBed(t, "ra")
	ctx := context.Background()
	bridge := testBridge("rabr", nics("eth1"))
	if err := b.c.Create(ctx, &bridge); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.c.Delete(context.Background(), &bridge) })
	is := func(phase string) {
		t.Helper()
		bridge.Status.Phase, bridge.Status.ObservedGeneration = phase, bridge.Generation
		if err := b.c.Status().Update(ctx, &bridge); err != nil {
			t.Fatal(err)
		}
	}
	is(k4allv1alpha1.NetworkPhaseReady)
	b.reconcile()
	b.target("v2.8.3") // a hop: every node is on v2.8.0
	reads := 0
	b.r.APIReader = hookedReader{Reader: b.c, do: func() {
		if reads++; reads == 1 {
			is(k4allv1alpha1.NetworkPhaseApplying)
		}
	}}
	cu := b.reconcile()
	if n := b.node("ra-cp"); n.Spec.Unschedulable || n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != "" {
		t.Fatalf("the node is cordoned though the bridge is being applied (read %d times)", reads)
	}
	if !strings.Contains(cu.Status.Message, "the NetworkBridge rabr is being applied") || !clusterupgrade.WaitsForNetwork(cu.Status) {
		t.Errorf("%s %q, waits for the network: %v", cu.Status.Phase, cu.Status.Message, clusterupgrade.WaitsForNetwork(cu.Status))
	}
	is(k4allv1alpha1.NetworkPhaseReady)
	b.reconcile()
	if !b.node("ra-cp").Spec.Unschedulable {
		t.Error("the upgrade does not go on once the network is done")
	}
}

// The same for a cluster patch, which cordons no node: the network is read once
// more before the sync node is asked for it. Asked for while a change waits to
// be confirmed, the two would wait for each other: k4all-upgrade does not sync
// before the change is confirmed, and the change is not written for the other
// nodes while a node is asked. A cluster that is in that state comes out of it
// when the target is taken back.
func TestClusterUpgrade_TheNetworkIsReadAgainBeforeAClusterPatch(t *testing.T) {
	b, _ := clusterStepBed(t, "rp")
	ctx := context.Background()
	bridge := testBridge("rpbr", nics("eth1"))
	if err := b.c.Create(ctx, &bridge); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.c.Delete(context.Background(), &bridge) })
	is := func(phase, confirmation string) {
		t.Helper()
		bridge.Status.Phase, bridge.Status.ObservedGeneration = phase, bridge.Generation
		bridge.Status.Confirmation = &k4allv1alpha1.NetworkConfirmation{Generation: bridge.Generation, State: confirmation}
		if err := b.c.Status().Update(ctx, &bridge); err != nil {
			t.Fatal(err)
		}
	}
	asked := func() string { return b.node("rp-cp").Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation] }
	network := &NetworkReconciler{Client: b.c, APIReader: b.c}
	networkWaits := func() string {
		t.Helper()
		busy, _, err := network.nodesBusy(ctx, []corev1.Node{*b.node("rp-cp"), *b.node("rp-cp2"), *b.node("rp-w")})
		if err != nil {
			t.Fatal(err)
		}
		return busy
	}
	is(k4allv1alpha1.NetworkPhaseReady, confirmationConfirmed)
	b.reconcile()
	b.target(clusterPatch)
	reads := 0
	b.r.APIReader = hookedReader{Reader: b.c, do: func() {
		if reads++; reads == 1 {
			is(k4allv1alpha1.NetworkPhaseApplying, confirmationWaiting)
		}
	}}
	cu := b.reconcile()
	if got := asked(); got != "" {
		t.Fatalf("the sync node is asked for %s though the bridge is being applied (read %d times)", got, reads)
	}
	if !strings.Contains(cu.Status.Message, "the NetworkBridge rpbr is being applied") || !clusterupgrade.WaitsForNetwork(cu.Status) || networkWaits() != "" {
		t.Errorf("%s %q, waits for the network: %v; the network waits: %q", cu.Status.Phase, cu.Status.Message, clusterupgrade.WaitsForNetwork(cu.Status), networkWaits())
	}
	is(k4allv1alpha1.NetworkPhaseReady, confirmationConfirmed)
	b.reconcile()
	if got := asked(); got != clusterPatch {
		t.Fatalf("once the network is done the sync node is asked for %q", got)
	}

	// Both in it already.
	is(k4allv1alpha1.NetworkPhasePending, confirmationWaiting)
	b.reconcile()
	if asked() == "" || networkWaits() == "" {
		t.Fatalf("asked for %q, the network waits: %q", asked(), networkWaits())
	}
	b.target("")
	b.reconcile()
	if asked() != "" || networkWaits() != "" {
		t.Errorf("the target is taken back: asked for %q, the network waits: %q", asked(), networkWaits())
	}
	is(k4allv1alpha1.NetworkPhaseReady, confirmationConfirmed)
	b.target(clusterPatch)
	b.reconcile()
	if got := asked(); got != clusterPatch {
		t.Errorf("asked for again once the network is done: %q", got)
	}
}

// The API server refuses a write with other words each time, as for a webhook
// that cannot be called. With the manager, where the write of a status starts
// the next reconcile: the status says why, with the first words, and is not
// written again. Nor is it when two webhooks take turns, one that refuses and
// one that cannot be called.
func TestNetwork_ARefusalIsSaidOnce(t *testing.T) {
	type kind struct {
		refused schema.GroupVersionKind
		said    func(*networkLab) (says, version string)
		inTurn  bool
	}
	node := kind{refused: nncpGVK, said: func(l *networkLab) (string, string) {
		b := l.bridge(labBrlab)
		return b.Status.Message, b.ResourceVersion
	}}
	attachment := kind{refused: nadGVK, said: func(l *networkLab) (string, string) {
		n := l.network(labVMs)
		return n.Status.Message, n.ResourceVersion
	}}
	nodeInTurn, attachmentInTurn := node, attachment
	nodeInTurn.inTurn, attachmentInTurn.inTurn = true, true
	for name, c := range map[string]kind{
		"the NNCP of a node":            node,
		"an attachment":                 attachment,
		"the NNCP, two reasons in turn": nodeInTurn,
		"an attachment, two in turn":    attachmentInTurn,
	} {
		t.Run(name, func(t *testing.T) {
			lab, _ := usedNetworkLab(t, "")
			mgr, err := ctrl.NewManager(envtestConfig(t), ctrl.Options{Scheme: gateScheme(t), Metrics: metricsserver.Options{BindAddress: "0"},
				HealthProbeBindAddress: "0", Controller: ctrlConfigSkipNameValidation()})
			if err != nil {
				t.Fatal(err)
			}
			var tries atomic.Int64
			refuses := hookedClient{Client: mgr.GetClient(), do: func(obj client.Object) error {
				if obj == nil || obj.GetObjectKind().GroupVersionKind() != c.refused {
					return nil
				}
				try := tries.Add(1)
				if c.inTurn && try%2 == 0 {
					return apierrors.NewForbidden(schema.GroupResource{Resource: "objects"}, "it", fmt.Errorf("denied the request %d", try))
				}
				return apierrors.NewInternalError(fmt.Errorf("failed calling webhook: dial tcp 192.0.2.1:443 from port %d: refused", 30000+try))
			}}
			if err := (&NetworkReconciler{Client: refuses, APIReader: mgr.GetAPIReader()}).SetupWithManager(mgr); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- mgr.Start(ctx) }()
			defer func() {
				cancel()
				if err := <-done; err != nil {
					t.Errorf("manager: %v", err)
				}
			}()
			b := lab.bridge(labBrlab)
			b.Spec.MTU = ptr.To(int32(1400))
			lab.update(b)
			err = apiwait.PollUntilContextTimeout(ctx, 100*time.Millisecond, 30*time.Second, true, func(context.Context) (bool, error) {
				says, _ := c.said(lab)
				return strings.Contains(says, "failed calling webhook") || strings.Contains(says, "denied the request"), nil
			})
			if err != nil {
				says, _ := c.said(lab)
				t.Fatalf("the status does not say why: %q", says)
			}
			time.Sleep(time.Second)
			says, version := c.said(lab)
			before := tries.Load()
			time.Sleep(3 * time.Second)
			if again, is := c.said(lab); is != version {
				t.Errorf("the status is written again (%d more tries): %q, then %q", tries.Load()-before, says, again)
			}
		})
	}
}

// A status keeps the first words of a refusal for ten minutes. A write of
// something else is another, another reason is said at once, and one that comes
// back is not. The log has the first of each reason, and then one a minute.
func TestRefusalWords(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	r := &NetworkReconciler{Now: func() time.Time { return now }}
	gone := func(says string) error { return apierrors.NewInternalError(errors.New(says)) }
	denied := func(says string) error { return apierrors.NewBadRequest(says) }
	for n, step := range []struct {
		after time.Duration
		what  string
		err   error
		want  string
		toLog bool
	}{
		{0, "a", gone("one"), "one", true},
		{59 * time.Second, "a", gone("two"), "one", false},
		{time.Second, "a", gone("three"), "one", true},
		{0, "a", denied("four"), "four", true},
		{0, "a", gone("five"), "four", false},
		{0, "a", denied("six"), "four", false},
		{0, "b", gone("seven"), "seven", true},
		{8*time.Minute + 59*time.Second, "a", gone("eight"), "four", true},
		// Ten minutes after the first refusal of each.
		{time.Second, "a", denied("nine"), "nine", true},
		{0, "b", gone("ten"), "seven", true},
		{time.Minute, "b", gone("eleven"), "eleven", true},
	} {
		now = now.Add(step.after)
		got, toLog := r.refusalWords(step.what, step.err)
		if !strings.HasSuffix(got, step.want) || toLog != step.toLog {
			t.Errorf("step %d, %s refused with %q: %q, logged: %v; want %q, %v", n, step.what, step.err, got, toLog, step.want, step.toLog)
		}
	}
	if len(r.refusals) != 2 {
		t.Errorf("%d refusals are remembered, want 2", len(r.refusals))
	}
}

// What the API server says of an attachment is in the log too, where a new
// cause is to be read while the status still has the first one. What it says
// of an NNCP is in the error of the reconcile, which controller-runtime logs.
func TestNetwork_ARefusalIsLogged(t *testing.T) {
	lab, _ := usedNetworkLab(t, "")
	served := lab.r.Client
	refuses := func(gvk schema.GroupVersionKind, says string) {
		lab.r.Client = hookedClient{Client: served, do: func(obj client.Object) error {
			if obj == nil || obj.GetObjectKind().GroupVersionKind() != gvk {
				return nil
			}
			return apierrors.NewInternalError(errors.New(says))
		}}
	}
	var lines []string
	ctx := logf.IntoContext(context.Background(), funcr.New(func(_, line string) { lines = append(lines, line) }, funcr.Options{}))
	logs := func(step string, want ...string) {
		t.Helper()
		lines = nil
		for range 3 {
			if _, err := lab.r.Reconcile(ctx, networkRequest); err != nil {
				t.Fatalf("%s: %v", step, err)
			}
		}
		if len(lines) != len(want) {
			t.Fatalf("%s: the log has %d lines, want %d: %q", step, len(lines), len(want), lines)
		}
		for i := range want {
			if !strings.Contains(lines[i], want[i]) || !strings.Contains(lines[i], "default/"+labVMs) {
				t.Errorf("%s: the log says %q, want %q", step, lines[i], want[i])
			}
		}
		if says := lab.network(labVMs).Status.Message; !strings.Contains(says, "the first cause") {
			t.Errorf("%s: the status says %q", step, says)
		}
	}
	n := lab.network(labVMs)
	n.Spec.MTU = ptr.To(int32(1400))
	lab.update(n)
	lab.reconcile()
	lab.enacts("net-w1", "Available", "")
	served = lab.r.Client
	if err := lab.c.Delete(context.Background(), lab.attachment()); err != nil {
		t.Fatal(err)
	}
	refuses(nadGVK, "the first cause")
	logs("refused", "the first cause")
	refuses(nadGVK, "the second cause")
	logs("another cause at once")
	lab.now = lab.now.Add(refusalLogPause)
	logs("another cause a minute later", "the second cause")

	b := lab.bridge(labBrlab)
	b.Spec.MTU = ptr.To(int32(1450))
	lab.update(b)
	for _, says := range []string{"the first cause", "the second cause"} {
		refuses(nncpGVK, says)
		if _, err := lab.r.Reconcile(ctx, networkRequest); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("the NNCP is refused for %s: the reconcile returns %v", says, err)
		}
	}
}

// bothLab is a cluster that changes its network and upgrades its nodes: the
// two reconcilers on one API server, with nmstate and k4all-upgrade played.
type bothLab struct {
	*owedLab
	b *upgradeTestbed
	// fails is how many tries of nmstate's fail on a node: of five it gives
	// up.
	fails map[string]int64
	// at is where nmstate is with each node's NNCP.
	at map[string]*nmstateAt
	// round is how long a round of runs takes: a try of nmstate's takes two.
	round time.Duration
	// inside: one reconciler runs at a point inside the other.
	inside, upgradeRead bool
	rebooting           map[string]bool
}

type nmstateAt struct {
	generation, failed int64
	trying, done       bool
}

// newBothLab is one such cluster, with the bridge on every node. The test
// serves nmstate's CRDs, once for all its cases.
func newBothLab(t *testing.T) *bothLab {
	t.Helper()
	nodes := []string{owedFirst, owedSecond, owedLast}
	objects := make([]*corev1.Node, 0, len(nodes))
	for i, name := range nodes {
		n := upgradeNode(name, []string{"control", "worker", "bootstrap"}[i], "v2.5.0")
		n.Labels = map[string]string{corev1.LabelHostname: name}
		objects = append(objects, n)
	}
	l := &bothLab{b: newUpgradeTestbed(t, objects...), round: 5 * time.Second, fails: map[string]int64{}, at: map[string]*nmstateAt{}, rebooting: map[string]bool{},
		owedLab: &owedLab{networkLab: newNetworkLab(t, false), nodes: nodes, has: map[string]*networkState{}}}
	for _, node := range nodes {
		l.setReady(node, true)
		l.has[node] = plainNode()
		l.reports(node, l.has[node])
	}
	b := testBridge(owedBridge, nics("ens19"))
	l.create(&b)
	vms := testNetwork("vms", owedBridge, 8, nil)
	l.create(&vms)
	l.b.reconcile()
	l.runs("the bridge is made", func() bool { return !l.networkMoves() })

	// At each write of the network's the upgrade looks, and once it read the
	// network, before the time its readiness check takes, the network does.
	l.r.Client = hookedClient{Client: l.r.Client, do: func(client.Object) error { l.within(l.upgrade); return nil }}
	l.b.r.APIReader = hookedReader{Reader: l.b.c, do: func() {
		if !l.upgradeRead {
			l.upgradeRead = true
			l.within(func() { l.reconcile() })
		}
	}}
	return l
}

func (l *bothLab) within(do func()) {
	if l.inside {
		return
	}
	l.inside = true
	do()
	l.inside = false
	l.apart("in the middle of the other's reconcile")
}

func (l *bothLab) upgrade() {
	l.upgradeRead = false
	l.b.reconcile()
}

// networkMoves tells whether a bridge or a network is not at an end.
func (l *bothLab) networkMoves() bool {
	bridges, networks := l.objects()
	for _, b := range bridges {
		if b.Status.ObservedGeneration != b.Generation || !slices.Contains([]string{k4allv1alpha1.NetworkPhaseReady, k4allv1alpha1.NetworkPhaseFailed}, b.Status.Phase) {
			return true
		}
	}
	for _, n := range networks {
		if n.Status.ObservedGeneration != n.Generation || !slices.Contains([]string{k4allv1alpha1.NetworkPhaseReady, k4allv1alpha1.NetworkPhaseFailed}, n.Status.Phase) {
			return true
		}
	}
	return false
}

// nmstate plays one step of nmstate's on a node that runs.
func (l *bothLab) nmstate(node string) {
	nncp := l.nncp(node)
	if nncp == nil || l.rebooting[node] || !nodeReady(l.b.node(node)) {
		return
	}
	at := l.at[node]
	if at == nil || at.generation != nncp.GetGeneration() {
		at = &nmstateAt{generation: nncp.GetGeneration()}
		l.at[node] = at
	}
	switch {
	case at.done || isParked(nncp):
	case !at.trying:
		at.trying = true
		l.tries(node, at.failed)
	case at.failed >= l.fails[node]:
		at.done = true
		l.applied(node)
	default:
		at.trying, at.failed = false, at.failed+1
		if at.failed == 5 {
			at.done = true
			l.givesUp(node)
		} else {
			l.retries(node, at.failed)
		}
	}
}

// isParked: no node takes the NNCP.
func isParked(nncp *unstructured.Unstructured) bool {
	_, parked, _ := unstructured.NestedString(nncp.Object, "spec", "nodeSelector", networkParkedKey)
	return parked
}

// works tells whether nmstate still has something to do on a node.
func (l *bothLab) works(node string) bool {
	nncp := l.nncp(node)
	return nncp != nil && !isParked(nncp) && (l.at[node] == nil || l.at[node].generation != nncp.GetGeneration() || !l.at[node].done)
}

// tool plays k4all-upgrade on a node that the upgrade asked for a hop: it
// waits for the network as it does (network_holds: the phase, the
// confirmation, and the nodes' phase and reason, no generation), reboots the
// node, and is done.
func (l *bothLab) tool(node string) {
	n := l.b.node(node)
	target := n.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation]
	switch {
	case target == "" || n.Annotations[k4allv1alpha1.NodeUpgradeDoneAnnotation] == target:
	case l.rebooting[node]:
		l.rebooting[node] = false
		l.setReady(node, true)
		l.b.report(node, k4allv1alpha1.NodeReleaseAnnotation, target, k4allv1alpha1.NodeUpgradeDoneAnnotation, target)
	case l.holdsHop(node) == "":
		l.rebooting[node] = true
		l.setReady(node, false)
	}
}

// holdsHop is why k4all-upgrade does not start the hop of a node, "" when it
// does.
func (l *bothLab) holdsHop(hop string) string {
	bridges, networks := l.objects()
	out := make([]clusterupgrade.NetworkObject, 0, len(bridges)+len(networks))
	for _, name := range sortedKeys(bridges) {
		out = append(out, networkObjects([]k4allv1alpha1.NetworkBridge{*bridges[name]}, nil)...)
	}
	for _, name := range sortedKeys(networks) {
		out = append(out, networkObjects(nil, []k4allv1alpha1.ClusterNetwork{*networks[name]})...)
	}
	for _, o := range out {
		o.Behind = false
		passed := len(o.Nodes)
		o.Nodes = slices.DeleteFunc(o.Nodes, func(n clusterupgrade.NetworkObjectNode) bool {
			return n.Name == hop && n.Phase == k4allv1alpha1.NetworkPhasePending &&
				(n.Reason == k4allv1alpha1.NetworkReasonNotReady || n.Reason == k4allv1alpha1.NetworkReasonUnreported)
		})
		alone := len(o.Nodes) < passed && !slices.ContainsFunc(o.Nodes, func(n clusterupgrade.NetworkObjectNode) bool {
			return n.Phase == k4allv1alpha1.NetworkPhasePending
		})
		if alone && o.Phase == k4allv1alpha1.NetworkPhasePending && o.Confirmation == "" {
			continue // the rollout waits for this node alone
		}
		if why := clusterupgrade.NetworkBusy([]clusterupgrade.NetworkObject{o}); why != "" {
			return why
		}
	}
	return ""
}

// apart fails the test when a node is in its hop while nmstate has something
// to do on one: what an upgrade and a network change must never do together.
func (l *bothLab) apart(when string) {
	l.t.Helper()
	for _, node := range l.nodes {
		if l.b.node(node).Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] == "" {
			continue
		}
		for _, other := range l.nodes {
			if l.works(other) {
				l.t.Fatalf("%s: node %s is in its hop while nmstate works on node %s (%v)", when, node, other, l.on(other))
			}
		}
	}
}

// runs plays the cluster until done, and fails the test when it is not after
// many rounds: then something waits for ever.
func (l *bothLab) runs(what string, done func() bool) {
	l.t.Helper()
	for range 120 {
		l.reconcile()
		l.apart(what)
		l.upgrade()
		l.apart(what)
		if done() {
			return
		}
		for _, node := range l.nodes {
			l.nmstate(node)
			l.tool(node)
		}
		l.now = l.now.Add(l.round)
	}
	cu := &k4allv1alpha1.ClusterUpgrade{}
	_ = l.c.Get(context.Background(), types.NamespacedName{Name: k4allv1alpha1.ClusterUpgradeName}, cu)
	says := make([]string, 0, len(l.nodes))
	for _, node := range l.nodes {
		says = append(says, fmt.Sprintf("%s: %v", node, l.on(node)))
	}
	l.t.Fatalf("%s: never. The upgrade: %s %q; the network: %s", what, cu.Status.Phase, cu.Status.Message, strings.Join(says, "; "))
}

// upgraded tells whether every node runs the next release, and the upgrade
// says so.
func (l *bothLab) upgraded() bool {
	cu := &k4allv1alpha1.ClusterUpgrade{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: k4allv1alpha1.ClusterUpgradeName}, cu); err != nil {
		l.t.Fatal(err)
	}
	return cu.Status.Phase == k4allv1alpha1.ClusterUpgradeSucceeded && cu.Spec.TargetRelease == nextRelease
}

// mtu changes the bridge.
func (l *bothLab) mtu(mtu int32) {
	l.t.Helper()
	b := l.bridge(owedBridge)
	b.Spec.MTU = ptr.To(mtu)
	l.update(b)
}

// A network change and an upgrade are asked for together, on one API server,
// each reconciler running also at the points inside the other where that
// matters. No node is in its hop while nmstate has work on any node, and
// both come to their end: neither waits for the other for ever. Also when
// nmstate fails and tries again, when it gives up, when the change is
// corrected meanwhile, and when a node goes down.
func TestNetwork_AnUpgradeAndANetworkChangeTakeTurns(t *testing.T) {
	serveCRDs(t, "nmstate.yaml")
	both := func(l *bothLab) func() bool {
		return func() bool { return l.upgraded() && !l.networkMoves() }
	}
	ends := func(t *testing.T, l *bothLab, phase string) {
		t.Helper()
		if got := l.bridge(owedBridge).Status; got.Phase != phase {
			t.Errorf("the bridge ends %s (%s), want %s", got.Phase, got.Message, phase)
		}
	}
	const ready, failed = k4allv1alpha1.NetworkPhaseReady, k4allv1alpha1.NetworkPhaseFailed
	t.Run("the upgrade first", func(t *testing.T) {
		l := newBothLab(t)
		l.b.targetNextRelease()
		l.upgrade()
		l.mtu(9000)
		l.runs("both are done", both(l))
		ends(t, l, ready)
	})
	t.Run("nmstate tries again, and applies it", func(t *testing.T) {
		l := newBothLab(t)
		l.fails[owedFirst], l.fails[owedSecond] = 2, 4
		l.mtu(9000)
		l.b.targetNextRelease()
		l.runs("both are done", both(l))
		ends(t, l, ready)
	})
	t.Run("each of nmstate's tries takes three minutes", func(t *testing.T) {
		l := newBothLab(t)
		l.round = 95 * time.Second
		l.fails[owedFirst] = 4
		l.mtu(9000)
		l.b.targetNextRelease()
		l.runs("both are done", both(l))
		ends(t, l, ready)
	})
	t.Run("nmstate gives up", func(t *testing.T) {
		l := newBothLab(t)
		l.fails[owedFirst] = 5
		l.mtu(9000)
		l.b.targetNextRelease()
		l.runs("both are done", both(l))
		ends(t, l, failed)
	})
	t.Run("the change is corrected while nmstate tries again", func(t *testing.T) {
		l := newBothLab(t)
		l.fails[owedSecond] = 5
		l.mtu(9000)
		l.b.targetNextRelease()
		l.runs("nmstate failed on the second node", func() bool { return l.at[owedSecond].failed == 2 })
		l.fails[owedSecond] = 0
		l.mtu(1400)
		l.runs("both are done", both(l))
		ends(t, l, ready)
	})
	t.Run("a node is down before it", func(t *testing.T) {
		l := newBothLab(t)
		l.setReady(owedLast, false)
		l.mtu(9000)
		l.b.targetNextRelease()
		l.runs("the others have the change", func() bool {
			return bridgeNode(l.bridge(owedBridge), owedFirst).Phase == ready && bridgeNode(l.bridge(owedBridge), owedSecond).Phase == ready &&
				l.bridge(owedBridge).Status.ObservedGeneration > 1
		})
		l.setReady(owedLast, true)
		l.runs("both are done", both(l))
		ends(t, l, ready)
	})
	t.Run("a node goes down while nmstate tries again", func(t *testing.T) {
		l := newBothLab(t)
		l.fails[owedFirst] = 3
		l.mtu(9000)
		l.b.targetNextRelease()
		l.runs("nmstate failed on the first node", func() bool { return l.at[owedFirst].failed == 1 })
		l.setReady(owedFirst, false)
		l.runs("the network stops there", func() bool { return l.bridge(owedBridge).Status.Phase == failed })
		// Until k4all looks at the node that came back, its status says that
		// the node was lost: the upgrade's own check takes longer than that.
		l.setReady(owedFirst, true)
		l.inside = true
		l.reconcile()
		l.inside = false
		l.runs("both are done", both(l))
		ends(t, l, ready)
	})
}

// A bridge is changed with a confirm timeout when the upgrade drained a node,
// and k4all-upgrade there has not looked at the network yet. The hop waits for
// a confirmation, and the change for the hop: the confirmation begins with the
// change, after the upgrade, and its time is given in full once every node has
// it. Also when another node goes down before the hop starts.
func TestNetwork_AChangeToConfirmWaitsForTheUpgrade(t *testing.T) {
	serveCRDs(t, "nmstate.yaml")
	for name, down := range map[string]bool{"every node is there": false, "another node goes down": true} {
		t.Run(name, func(t *testing.T) {
			l := newBothLab(t)
			hop := ""
			l.b.targetNextRelease()
			l.runs("a node is asked for its hop", func() bool {
				for _, node := range l.nodes {
					if l.b.node(node).Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation] != "" {
						hop = node
					}
				}
				return hop != ""
			})
			// written says whether the change is written for a node: its NNCP
			// has another hash. (That of a node in its hop is parked.)
			hash := func(node string) string { return l.nncp(node).GetAnnotations()[networkHashAnnotation] }
			before := map[string]string{}
			for _, node := range l.nodes {
				before[node] = hash(node)
			}
			written := func() bool {
				return slices.ContainsFunc(l.nodes, func(node string) bool { return hash(node) != before[node] })
			}
			b := l.bridge(owedBridge)
			b.Spec.MTU = ptr.To(int32(9000))
			b.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation] = "2m"
			l.update(b)
			away := owedLast
			if hop == away {
				away = owedFirst
			}
			if down {
				l.setReady(away, false)
			}
			l.runs("the hop starts", func() bool { return l.rebooting[hop] })
			l.setReady(away, true)
			l.runs("the upgrade is done", func() bool {
				if l.upgraded() {
					return true
				}
				if got := l.bridge(owedBridge).Status; got.Confirmation != nil || got.Phase != k4allv1alpha1.NetworkPhasePending || written() {
					t.Fatalf("while the upgrade runs: %s, confirmation %+v, a node is written: %v", got.Phase, got.Confirmation, written())
				}
				return false
			})
			l.runs("every node has the change", func() bool {
				c := l.bridge(owedBridge).Status.Confirmation
				if written() && (c == nil || c.State != confirmationWaiting) {
					t.Fatalf("a node is written, and nothing undoes the change: %+v", c)
				}
				return c != nil && c.Deadline != nil
			})
			for _, node := range l.nodes {
				if got := l.on(node)[owedBridge]; got != k4allv1alpha1.NetworkPhaseReady+"/" {
					t.Errorf("the time to confirm runs, and %s is %s", node, got)
				}
			}
			if c := l.bridge(owedBridge).Status.Confirmation; !c.Deadline.Time.Equal(l.now.Add(2 * time.Minute)) {
				t.Errorf("the time to confirm ends at %s; it is %s", c.Deadline, l.now)
			}
			l.now = l.now.Add(2*time.Minute - time.Second)
			l.reconcile()
			if l.bridge(owedBridge).Spec.MTU == nil {
				t.Error("the change is undone before its time is over")
			}
			l.now = l.now.Add(time.Second)
			l.runs("the change nobody confirmed is undone", func() bool {
				b := l.bridge(owedBridge)
				return b.Spec.MTU == nil && b.Status.Confirmation.State == confirmationReverted
			})
		})
	}
}

// The same for a change that k4all cannot make at all, and one of a node that
// is down: neither is on a node, and neither holds the hop that is under way.
// The time to repair it starts when nothing else changes a node.
func TestNetwork_AChangeOnNoNodeIsNotToConfirmWhileANodeIsBusy(t *testing.T) {
	lab := newOwedLab(t, false)
	n := lab.network("nu")
	n.Spec.CIDR = "192.168.77.0/33"
	n.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation] = "2m"
	lab.update(n)
	b := lab.bridge(owedBridge)
	b.Spec.MTU = ptr.To(int32(9000))
	b.Annotations[k4allv1alpha1.NetworkConfirmTimeoutAnnotation] = "2m"
	lab.update(b)
	lab.switches(owedFirst, `{"id":"0a1b2c3d"}`)
	for _, node := range lab.nodes {
		lab.setReady(node, false)
	}
	lab.reconcile()
	if n, b := lab.network("nu").Status, lab.bridge(owedBridge).Status; n.Phase != k4allv1alpha1.NetworkPhaseFailed || n.Confirmation != nil ||
		b.Phase != k4allv1alpha1.NetworkPhasePending || b.Confirmation != nil || lab.upgradeWaits() != "" {
		t.Errorf("while a node is busy: the network %s, %+v; the bridge %s, %+v; an upgrade waits: %q", n.Phase, n.Confirmation, b.Phase, b.Confirmation, lab.upgradeWaits())
	}
	for _, node := range lab.nodes {
		lab.setReady(node, true)
	}
	lab.switches(owedFirst, "")
	lab.now = lab.now.Add(time.Hour)
	lab.reconcile()
	n, b = lab.network("nu"), lab.bridge(owedBridge)
	if c := n.Status.Confirmation; c == nil || c.State != confirmationWaiting || c.Deadline == nil || !c.Deadline.Time.Equal(lab.now.Add(networkRepairTimeout)) {
		t.Errorf("the network: %s, %+v", n.Status.Phase, c)
	}
	if c := b.Status.Confirmation; b.Status.Phase != k4allv1alpha1.NetworkPhaseApplying || c == nil || c.State != confirmationWaiting || c.Deadline != nil {
		t.Errorf("the bridge: %s, %+v", b.Status.Phase, c)
	}
}
