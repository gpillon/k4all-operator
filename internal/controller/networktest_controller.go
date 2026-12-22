package controller

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

const (
	// networkTestLabel on a runner pod names its NetworkTest.
	networkTestLabel = "network.k4all.magesgate.com/test"
	// networkTestTimeout is how long a test may run before the operator
	// ends it with what it has.
	networkTestTimeout = 4 * time.Minute
	// networkTestPodDeadline is how long a test's pod may run, in seconds:
	// the kubelet ends it should the operator be gone.
	networkTestPodDeadline = 300
	// networkTestPoll is how often a running test is looked at.
	networkTestPoll = 3 * time.Second
	// networkTestsKept is how many finished tests stay; older ones are
	// deleted.
	networkTestsKept = 20
)

// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=networktests,verbs=get;list;watch;patch;delete
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=networktests/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups="",resources=pods/log,verbs=get

// NetworkTestReconciler runs the NetworkTests: one pod per node (the
// NodeRunner) pings the other nodes and the targets on the tested network,
// and the results go into the test's status. One test runs at a time.
// A test needs nothing of the CNI: it is host interfaces and ping.
type NetworkTestReconciler struct {
	client.Client
	APIReader client.Reader
	Recorder  events.EventRecorder
	Runner    *NodeRunner
	// Now is time.Now unless a test sets it.
	Now func() time.Time
}

func (r *NetworkTestReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *NetworkTestReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// SetupWithManager watches the tests and their pods.
func (r *NetworkTestReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// A test's pod names it in its owner reference: its label holds the
	// name shortened to a label value.
	ofTest := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
		if _, mine := obj.GetLabels()[networkTestLabel]; !mine || obj.GetNamespace() != r.Runner.Namespace {
			return nil
		}
		for _, owner := range obj.GetOwnerReferences() {
			if owner.Kind == "NetworkTest" && owner.APIVersion == k4allv1alpha1.GroupVersion.String() {
				return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: owner.Name}}}
			}
		}
		return nil
	})
	return ctrl.NewControllerManagedBy(mgr).
		For(&k4allv1alpha1.NetworkTest{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&corev1.Pod{}, ofTest).
		Named("networktest").
		Complete(r)
}

// testFinished tells whether a test is over.
func testFinished(t *k4allv1alpha1.NetworkTest) bool {
	switch t.Status.Phase {
	case k4allv1alpha1.NetworkTestSucceeded, k4allv1alpha1.NetworkTestFailed, k4allv1alpha1.NetworkTestError:
		return true
	}
	return false
}

// Reconcile moves a test one step on: start, collect, finish.
func (r *NetworkTestReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	test := &k4allv1alpha1.NetworkTest{}
	if err := r.reader().Get(ctx, req.NamespacedName, test); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !test.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil // its pods go with it (owner reference)
	}
	before := test.Status.DeepCopy()
	var requeue time.Duration
	var err error
	switch {
	case testFinished(test):
		// A pod that outlived its test is ended here.
		err = r.Runner.deletePods(ctx, map[string]string{networkTestLabel: labelValue(test.Name)})
	case test.Status.Phase == k4allv1alpha1.NetworkTestRunning:
		requeue, err = r.collect(ctx, test)
	default:
		requeue, err = r.start(ctx, test)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if !equality.Semantic.DeepEqual(before, &test.Status) {
		if err := r.Status().Update(ctx, test); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			return ctrl.Result{}, err
		}
		if testFinished(test) && r.Recorder != nil {
			kind := corev1.EventTypeNormal
			if test.Status.Phase != k4allv1alpha1.NetworkTestSucceeded {
				kind = corev1.EventTypeWarning
			}
			r.Recorder.Eventf(test, nil, kind, "Test"+test.Status.Phase, "TestNetwork", "%s", eventNote(test.Status.Message))
		}
	}
	if testFinished(test) {
		if err := r.prune(ctx); err != nil {
			logf.FromContext(ctx).Error(err, "old NetworkTests not deleted")
		}
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// fail ends a test that cannot run.
func (r *NetworkTestReconciler) fail(test *k4allv1alpha1.NetworkTest, why string) {
	now := metav1.NewTime(r.now())
	test.Status.Phase, test.Status.Message = k4allv1alpha1.NetworkTestError, why
	if test.Status.StartTime == nil {
		test.Status.StartTime = &now
	}
	test.Status.CompletionTime = &now
}

// start plans a test and makes its pods; while another test runs it waits.
func (r *NetworkTestReconciler) start(ctx context.Context, test *k4allv1alpha1.NetworkTest) (time.Duration, error) {
	all := &k4allv1alpha1.NetworkTestList{}
	if err := r.reader().List(ctx, all); err != nil {
		return 0, err
	}
	for _, other := range all.Items {
		if other.Name != test.Name && other.Status.Phase == k4allv1alpha1.NetworkTestRunning {
			test.Status.Phase = k4allv1alpha1.NetworkTestPending
			test.Status.Message = fmt.Sprintf("waits for the test %s to end: one test runs at a time", other.Name)
			return networkTestPoll, nil
		}
	}

	var network *k4allv1alpha1.ClusterNetwork
	if test.Spec.Network != "" {
		network = &k4allv1alpha1.ClusterNetwork{}
		if err := r.reader().Get(ctx, types.NamespacedName{Name: test.Spec.Network}, network); apierrors.IsNotFound(err) {
			network = nil
		} else if err != nil {
			return 0, err
		}
	}
	nodes := &corev1.NodeList{}
	if err := r.reader().List(ctx, nodes); err != nil {
		return 0, err
	}
	names := make([]string, 0, len(nodes.Items))
	for _, n := range nodes.Items {
		names = append(names, n.Name)
	}
	configs := &k4allv1alpha1.NodeConfigList{}
	if err := r.reader().List(ctx, configs); err != nil {
		return 0, err
	}
	inventories := map[string]*k4allv1alpha1.NodeNetworkStatus{}
	for i := range configs.Items {
		inventories[configs.Items[i].Name] = configs.Items[i].Status.Network
	}

	plan, err := planNetworkTest(test, network, names, inventories)
	test.Status.Nodes = plan.nodes
	if err != nil {
		r.fail(test, err.Error())
		return 0, nil
	}
	for _, part := range plan.parts {
		script, err := networkTestScript(part)
		if err != nil {
			r.fail(test, err.Error())
			return 0, nil
		}
		pod := r.Runner.pod(networkTestPodName(test, part.node), part.node, script,
			map[string]string{networkTestLabel: labelValue(test.Name), runnerNodeLabel: labelValue(part.node)}, networkTestPodDeadline)
		if err := controllerutil.SetOwnerReference(test, pod, r.Scheme()); err != nil {
			return 0, err
		}
		if err := r.Create(ctx, pod); err != nil && !apierrors.IsAlreadyExists(err) {
			return 0, fmt.Errorf("create the test pod %s: %w", pod.Name, err)
		}
	}
	now := metav1.NewTime(r.now())
	test.Status.Phase, test.Status.StartTime = k4allv1alpha1.NetworkTestRunning, &now
	test.Status.Message = fmt.Sprintf("testing %s from %d nodes", plan.what, len(plan.parts))
	// The summary names the tested network again when the test ends.
	if test.Annotations == nil || test.Annotations[networkTestWhatAnnotation] != plan.what {
		patch := client.MergeFrom(test.DeepCopy())
		if test.Annotations == nil {
			test.Annotations = map[string]string{}
		}
		test.Annotations[networkTestWhatAnnotation] = plan.what
		status := test.Status.DeepCopy()
		if err := r.Patch(ctx, test, patch); err != nil {
			return 0, err
		}
		test.Status = *status
	}
	return networkTestPoll, nil
}

const (
	// networkTestWhatAnnotation on a test is the tested network in words,
	// for the summary.
	networkTestWhatAnnotation = "network.k4all.magesgate.com/tested"
	// runnerNodeLabel on a runner pod names its node, shortened to a label
	// value (labelValue): the node is the pod's nodeName.
	runnerNodeLabel = "network.k4all.magesgate.com/node"
	// labelValueMax is the length of a label value.
	labelValueMax = 63
)

// labelValue is a name as a label value: a node's or an object's name can
// be longer than one.
func labelValue(name string) string { return shortName(name, labelValueMax) }

// networkTestPodName is the name of a test's pod on a node: the test's
// UID keeps two tests of one name apart, and the name short.
func networkTestPodName(test *k4allv1alpha1.NetworkTest, node string) string {
	return shortName("k4all-nettest-"+networkTestInterface(string(test.UID))[len(networkTestInterfacePrefix):]+"-"+node, 63)
}

// shortName is name cut to limit characters, its end replaced by a hash of
// the whole when it is longer. The cut drops the dots and the dashes it
// ends on: the result is still a DNS name and a label value.
func shortName(name string, limit int) string {
	if len(name) <= limit {
		return name
	}
	return strings.TrimRight(name[:limit-9], ".-") + "-" + networkTestInterface(name)[len(networkTestInterfacePrefix):]
}

// collect reads the results of a running test's pods, and ends the test
// once every node has reported, or its time is up.
func (r *NetworkTestReconciler) collect(ctx context.Context, test *k4allv1alpha1.NetworkTest) (time.Duration, error) {
	pods := &corev1.PodList{}
	if err := r.reader().List(ctx, pods, client.InNamespace(r.Runner.Namespace),
		client.MatchingLabels{networkTestLabel: labelValue(test.Name)}); err != nil {
		return 0, err
	}
	byNode := map[string]*corev1.Pod{}
	for i := range pods.Items {
		// Two tests whose names shorten alike: the owner tells them apart.
		if slices.ContainsFunc(pods.Items[i].OwnerReferences, func(o metav1.OwnerReference) bool { return o.UID == test.UID }) {
			byNode[pods.Items[i].Spec.NodeName] = &pods.Items[i]
		}
	}
	mtu := int32(0)
	if test.Spec.MTU != nil {
		mtu = *test.Spec.MTU
	}
	timedOut := test.Status.StartTime != nil && r.now().Sub(test.Status.StartTime.Time) > networkTestTimeout
	var results []k4allv1alpha1.NetworkTestResult
	nodes := append([]k4allv1alpha1.NetworkTestNode(nil), test.Status.Nodes...)
	waiting, reported := 0, 0
	for i := range nodes {
		node := &nodes[i]
		if node.Message != "" {
			continue // it does not take part
		}
		pod := byNode[node.Name]
		out := runnerOutcome{ended: true, why: "its test pod is gone"}
		if pod != nil {
			out = r.Runner.outcome(ctx, pod)
		}
		switch {
		case out.result != "":
			report, parsed, err := parseTestReport(out.result, mtu)
			switch {
			case err != nil:
				node.Message = err.Error()
			case report.Error != "":
				node.Message = report.Error
			default:
				reported++
				results = append(results, parsed...)
			}
		case out.ended || timedOut:
			node.Message = "no result: " + out.why
			if out.why == "" {
				node.Message = "no result in time"
			}
		default:
			waiting++
		}
	}
	if waiting > 0 {
		return networkTestPoll, nil
	}
	sort.SliceStable(results, func(a, b int) bool {
		if results[a].From != results[b].From {
			return results[a].From < results[b].From
		}
		if results[a].Kind != results[b].Kind {
			return results[a].Kind < results[b].Kind
		}
		return results[a].To < results[b].To
	})
	now := metav1.NewTime(r.now())
	test.Status.Nodes, test.Status.Results, test.Status.CompletionTime = nodes, results, &now
	if reported == 0 {
		test.Status.Phase = k4allv1alpha1.NetworkTestError
		test.Status.Message = "no node could run the test"
		for _, n := range nodes {
			if n.Message != "" {
				test.Status.Message = fmt.Sprintf("no node could run the test; %s: %s", n.Name, n.Message)
				break
			}
		}
	} else {
		test.Status.Phase, test.Status.Message = summarizeNetworkTest(test.Annotations[networkTestWhatAnnotation], nodes, results)
	}
	// The pods end now: their scripts remove the temporary interfaces.
	return 0, r.Runner.deletePods(ctx, map[string]string{networkTestLabel: labelValue(test.Name)})
}

// prune deletes the finished tests but the last networkTestsKept.
func (r *NetworkTestReconciler) prune(ctx context.Context) error {
	all := &k4allv1alpha1.NetworkTestList{}
	if err := r.reader().List(ctx, all); err != nil {
		return err
	}
	var done []k4allv1alpha1.NetworkTest
	for _, t := range all.Items {
		if testFinished(&t) && t.DeletionTimestamp.IsZero() {
			done = append(done, t)
		}
	}
	sort.SliceStable(done, func(a, b int) bool {
		ta, tb := done[a].Status.CompletionTime, done[b].Status.CompletionTime
		if ta == nil || tb == nil || ta.Equal(tb) {
			return done[a].CreationTimestamp.After(done[b].CreationTimestamp.Time)
		}
		return ta.After(tb.Time)
	})
	for i := networkTestsKept; i < len(done); i++ {
		if err := r.Delete(ctx, &done[i]); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}
