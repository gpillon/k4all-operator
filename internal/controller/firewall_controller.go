package controller

import (
	"context"
	"fmt"
	"maps"
	"net"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/external"
	"github.com/gpillon/k4all-operator/internal/nodesettings"
)

const (
	// firewallLabel on a runner pod says what it does on its node's
	// firewall: read or apply.
	firewallLabel = "network.k4all.magesgate.com/firewall"
	firewallRead  = "read"
	firewallWrite = "apply"
	// firewallReread is how often a node's firewall is read again when
	// nothing changes: somebody may have changed it on the node.
	firewallReread = 30 * time.Minute
	// firewallChangeGrace is how many seconds a change has to end when its
	// pod is deleted: its two checks of the API server take 38 at most.
	firewallChangeGrace = int64(90)
	// firewallPodTimeout is how long a node's pod may take, and its
	// deadline in seconds.
	firewallPodTimeout  = 2 * time.Minute
	firewallPodDeadline = 150
	firewallPoll        = 3 * time.Second
	// firewallPodGone is how long a deleted pod may stay terminating: its
	// node's kubelet does not confirm the end (the node is not ready, or
	// gone), and the pod is let go.
	firewallPodGone = 2 * time.Minute
	// notEnforced is what a rule says on a node without firewalld.
	notEnforced = "firewalld is not running on this node: every port is open"
	// firewallNodeHeld is what a rule says on a node that is cordoned or in
	// an upgrade, whose firewall is not read or changed now.
	firewallNodeHeld = "the node is cordoned or being upgraded: its firewall is read and changed after that"
	// firewallNodeNotReady is what a rule says on a node that is not ready
	// and does not have the rule's openings.
	firewallNodeNotReady = "the node is not ready: its firewall is read and changed once it is back"
)

// firewallRetries are how soon a node whose change did not start (its API
// server did not answer, its running firewall had unsaved changes, another
// change ran there) is read again, and the change tried again: one wait for
// each try that did not start. After the try that follows the last, k4all
// stops, until a FirewallRule changes, the node comes back, or the operator
// restarts: each try is a privileged pod on the node.
var firewallRetries = []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 30 * time.Minute, 30 * time.Minute}

// firewallRequest is the one request of the firewall reconciler: a node's
// policy is made of every rule.
var firewallRequest = reconcile.Request{NamespacedName: types.NamespacedName{Name: "firewall"}}

// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=firewallrules,verbs=get;list;watch
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=firewallrules/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=nodeconfigs,verbs=get;list;watch
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=nodeconfigs/status,verbs=get;update;patch

// FirewallReconciler opens the ports of the FirewallRules on the nodes'
// firewalld: one policy k4all per node, changed through the NodeRunner one
// node at a time, when the node's policy is not what its rules ask. It
// also reads each node's firewall into NodeConfig.status.firewall, again
// every half hour. A node without firewalld is NotEnforced, not an error.
// Nothing here depends on the CNI.
type FirewallReconciler struct {
	client.Client
	APIReader client.Reader
	Recorder  events.EventRecorder
	Runner    *NodeRunner
	// Now is time.Now unless a test sets it.
	Now func() time.Time

	mu sync.Mutex
	// known is each node's firewall as its last report said, in memory:
	// after a restart every node is read again.
	known map[string]*nodeFirewall
}

// nodeFirewall is what the reconciler knows of a node's firewall.
type nodeFirewall struct {
	report firewallReport
	at     time.Time
	// tried names the policy last applied there, so a change that
	// failed is not tried again until the rules change or the node is
	// read again; failure is why it failed, and failureReason in a word
	// (a FirewallReason*).
	tried         triedPolicy
	failure       string
	failureReason string
	// unread says why the node's firewall could not be read.
	unread string
	// unstarted counts the changes in a row that did not start; asked is
	// what the last was for: another ask starts the count again.
	unstarted int
	asked     firewallAsk
	// stale: the node went away after a change that did not start. It is
	// read again, and the change tried again, once it is back.
	stale bool
	// changing: a change was started, and nobody has read how it went.
	changing bool
}

// clean: the node was read, and has nothing of k4all's. A node whose
// firewalld does not run is not: its permanent configuration is not known.
func (s *nodeFirewall) clean() bool {
	return s != nil && !s.stale && !s.at.IsZero() && s.unread == "" && s.unstarted == 0 && s.report.Running &&
		len(s.report.runtime()) == 0 && len(s.report.permanent()) == 0
}

// nodeHeld: the node is cordoned, in an upgrade hop or in a node-settings
// step. It gets no firewall pod: its drain would meet the pod, and its
// reboot could end a change halfway.
func nodeHeld(n *corev1.Node) bool {
	_, step := n.Annotations[nodesettings.StepAnnotation]
	return n.Spec.Unschedulable || step || n.Annotations[UpgradeInProgressAnnotation] != "" ||
		n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != ""
}

// nodeHeldChanged passes the updates that hold a node or let it go.
var nodeHeldChanged = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		was, ok1 := e.ObjectOld.(*corev1.Node)
		is, ok2 := e.ObjectNew.(*corev1.Node)
		return ok1 && ok2 && nodeHeld(was) != nodeHeld(is)
	},
	CreateFunc:  func(event.CreateEvent) bool { return false },
	DeleteFunc:  func(event.DeleteEvent) bool { return false },
	GenericFunc: func(event.GenericEvent) bool { return false },
}

// firewallAsk is what a change of a node is made for: its policy, and the
// rules as they are. An edit that leaves the policy as it is asks again.
type firewallAsk struct {
	want  triedPolicy
	rules string
}

// firewallRulesKey names the rules as they are.
func firewallRulesKey(rules []k4allv1alpha1.FirewallRule) string {
	names := make([]string, 0, len(rules))
	for i := range rules {
		names = append(names, fmt.Sprintf("%s/%d", rules[i].UID, rules[i].Generation))
	}
	sort.Strings(names)
	return strings.Join(names, " ")
}

// triedPolicy names the policy of the last change tried on a node; "" when
// none was since the node was last read. The empty policy's hash is "": its
// name is not.
type triedPolicy string

// triedFor names the policy of hash.
func triedFor(hash string) triedPolicy { return triedPolicy("want:" + hash) }

// reread is how long the node's report holds before it is read again.
func (s *nodeFirewall) reread() time.Duration {
	if s != nil && s.unstarted > 0 && !s.gaveUp() {
		return firewallRetries[s.unstarted-1]
	}
	return firewallReread
}

// gaveUp: the change did not start as many times as k4all tries.
func (s *nodeFirewall) gaveUp() bool { return s.unstarted > len(firewallRetries) }

// again forgets the last change, so that it is tried again.
func (s *nodeFirewall) again() { s.tried, s.failure, s.failureReason = "", "", "" }

// settled forgets every try: the next change is a first one.
func (s *nodeFirewall) settled() {
	s.again()
	s.unstarted = 0
}

// applied takes how a change of the node went from its report.
func (s *nodeFirewall) applied(report firewallReport) {
	s.failure, s.failureReason = applyFailure(report), applyFailureReason(report)
	started := true
	switch report.Applied {
	case firewallUnchecked, firewallUnsaved, firewallBusy:
		started = false
	case firewallApplied:
		// tried is not known of a pod an operator before this one started.
		if s.tried != "" && (s.tried != triedFor(firewallHash(report.runtime())) || s.tried != triedFor(firewallHash(report.permanent()))) {
			started = false
			s.failure = "the change was made, and the node's firewall is not what it should be: another change ran on the node meanwhile"
			s.failureReason = k4allv1alpha1.FirewallReasonBusy
		}
	}
	if started {
		s.unstarted = 0
		return
	}
	s.unstarted++
	if s.gaveUp() {
		s.failure += fmt.Sprintf("; tried %d times: k4all does not try again until a FirewallRule changes or the node comes back", s.unstarted)
		return
	}
	s.failure += fmt.Sprintf("; tried again in %d minutes", int(s.reread().Minutes()))
}

func (r *FirewallReconciler) now() time.Time { return clockNow(r.Now) }

func (r *FirewallReconciler) reader() client.Reader { return uncached(r.APIReader, r.Client) }

// SetupWithManager watches the rules, the networks they name, the nodes
// and the reconciler's own pods.
func (r *FirewallReconciler) SetupWithManager(mgr ctrl.Manager) error {
	start := make(chan event.GenericEvent, 1)
	start <- event.GenericEvent{Object: &k4allv1alpha1.FirewallRule{}}
	all := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{firewallRequest}
	})
	mine := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetLabels()[firewallLabel] != "" && obj.GetNamespace() == r.Runner.Namespace
	})
	return ctrl.NewControllerManagedBy(mgr).
		Named("firewall").
		WatchesRawSource(source.Channel(start, all)).
		WatchesRawSource(source.Kind(mgr.GetCache(), client.Object(&k4allv1alpha1.FirewallRule{}), all,
			predicate.GenerationChangedPredicate{})).
		WatchesRawSource(source.Kind(mgr.GetCache(), client.Object(&k4allv1alpha1.ClusterNetwork{}), all,
			predicate.GenerationChangedPredicate{})).
		WatchesRawSource(source.Kind(mgr.GetCache(), client.Object(&corev1.Node{}), all,
			predicate.Or(predicate.LabelChangedPredicate{}, nodeReadyChanged, nodeHeldChanged))).
		WatchesRawSource(source.Kind(mgr.GetCache(), client.Object(&corev1.Pod{}), all, mine)).
		Complete(r)
}

// apiServerDefault is the API server's address as the operator's pod
// knows it, for a node whose kubelet.conf does not say.
func apiServerDefault() string {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if net.ParseIP(host) == nil || port == "" {
		return ""
	}
	return net.JoinHostPort(host, port)
}

// firewallPodName is the name of the firewall pod of a node.
func firewallPodName(node string) string { return shortName("k4all-firewall-" + node) }

// Reconcile moves the nodes' firewall one step on: it reads the pod that
// runs, or starts the next node's.
func (r *FirewallReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.known == nil {
		r.known = map[string]*nodeFirewall{}
	}
	rules := &k4allv1alpha1.FirewallRuleList{}
	if err := r.reader().List(ctx, rules); err != nil {
		return ctrl.Result{}, fmt.Errorf("list FirewallRules: %w", err)
	}
	nodes := &corev1.NodeList{}
	if err := r.reader().List(ctx, nodes); err != nil {
		return ctrl.Result{}, fmt.Errorf("list Nodes: %w", err)
	}
	sort.Slice(nodes.Items, func(a, b int) bool { return nodes.Items[a].Name < nodes.Items[b].Name })
	networks := &k4allv1alpha1.ClusterNetworkList{}
	if err := r.reader().List(ctx, networks); err != nil {
		return ctrl.Result{}, fmt.Errorf("list ClusterNetworks: %w", err)
	}
	cidrs := map[string]string{}
	for _, n := range networks.Items {
		cidrs[n.Name] = n.Spec.CIDR
	}

	// What each rule opens, on which nodes, and what each node should
	// have. A rule that cannot be resolved opens nothing new, and closes
	// nothing either: each node keeps what it has of it (keeps).
	invalid := map[string]string{}
	opens := map[string][]firewallEntry{}
	selectors := map[string]labels.Selector{}
	keeps := map[string]firewallKeep{}
	for i := range rules.Items {
		rule := &rules.Items[i]
		if !rule.DeletionTimestamp.IsZero() {
			continue
		}
		selector, err := nodeSelectorOf(rule.Spec.NodeSelector)
		if err != nil {
			invalid[rule.Name], keeps[rule.Name] = err.Error(), firewallKeep{of: keptBy(rule)}
			continue
		}
		entries, why := firewallRuleEntries(rule, cidrs)
		if why != "" {
			invalid[rule.Name], keeps[rule.Name] = why, firewallKeep{on: selector, of: keptBy(rule)}
			continue
		}
		opens[rule.Name], selectors[rule.Name] = entries, selector
	}
	wanted := map[string][]firewallEntry{}
	for _, node := range nodes.Items {
		var entries []firewallEntry
		for i := range rules.Items {
			name := rules.Items[i].Name
			if selector, valid := selectors[name]; valid && selector.Matches(labels.Set(node.Labels)) {
				entries = append(entries, opens[name]...)
			}
			if keep, unresolved := keeps[name]; unresolved {
				entries = append(entries, keep.from(&node, r.known[node.Name])...)
			}
		}
		wanted[node.Name] = firewallPolicy(entries)
	}

	k4all, _ := external.Split(nodes.Items)
	active, requeue, err := r.step(ctx, firewallOrder(k4all), wanted, firewallRulesKey(rules.Items))
	if err != nil {
		return ctrl.Result{}, err
	}
	for i := range rules.Items {
		rule := &rules.Items[i]
		if !rule.DeletionTimestamp.IsZero() {
			continue
		}
		before := rule.Status.DeepCopy()
		r.ruleStatus(rule, nodes.Items, invalid[rule.Name], selectors[rule.Name], opens[rule.Name], wanted, active)
		if equality.Semantic.DeepEqual(before, &rule.Status) {
			continue
		}
		if err := r.Status().Update(ctx, rule); err != nil {
			if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			return ctrl.Result{}, err
		}
		if rule.Status.Phase == k4allv1alpha1.FirewallPhaseFailed && before.Phase != rule.Status.Phase && r.Recorder != nil {
			r.Recorder.Eventf(rule, nil, corev1.EventTypeWarning, "FirewallFailed", "OpenPorts", "%s", eventNote(rule.Status.Message))
		}
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// firewallOrder are the nodes in the order their firewalls change, the node
// network's (rolloutRank): the bootstrap node last.
func firewallOrder(nodes []corev1.Node) []corev1.Node {
	out := slices.Clone(nodes)
	sort.SliceStable(out, func(a, b int) bool {
		if ra, rb := rolloutRank(resolveNodeType(&out[a])), rolloutRank(resolveNodeType(&out[b])); ra != rb {
			return ra < rb
		}
		return out[a].Name < out[b].Name
	})
	return out
}

// step reads the firewall pod that runs, or starts the next one: never two
// at a time. A pod that is going holds its node only: a node whose kubelet
// does not confirm its end holds it for firewallPodGone, then the pod is
// let go. It returns the node whose policy is being changed ("" for none)
// and how soon to look again.
func (r *FirewallReconciler) step(ctx context.Context, nodes []corev1.Node, wanted map[string][]firewallEntry,
	rules string) (string, time.Duration, error) {
	pods := &corev1.PodList{}
	if err := r.reader().List(ctx, pods, client.InNamespace(r.Runner.Namespace), client.HasLabels{firewallLabel}); err != nil {
		return "", 0, err
	}
	sort.Slice(pods.Items, func(a, b int) bool { return pods.Items[a].Name < pods.Items[b].Name })
	going := map[string]bool{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.DeletionTimestamp.IsZero() {
			continue
		}
		going[pod.Spec.NodeName] = true
		if r.now().Sub(pod.DeletionTimestamp.Time) > firewallPodGone {
			logf.FromContext(ctx).Info("let go of a firewall pod its node does not end", "pod", pod.Name, "node", pod.Spec.NodeName)
			if err := r.Delete(ctx, pod, client.GracePeriodSeconds(0)); err != nil && !apierrors.IsNotFound(err) {
				return "", 0, err
			}
		}
	}
	for i := range pods.Items {
		if pods.Items[i].DeletionTimestamp.IsZero() {
			return r.finish(ctx, &pods.Items[i])
		}
	}
	return r.next(ctx, nodes, wanted, rules, going)
}

// finish reads what a firewall pod found on its node, and deletes it.
func (r *FirewallReconciler) finish(ctx context.Context, pod *corev1.Pod) (string, time.Duration, error) {
	node, applying := pod.Spec.NodeName, pod.Labels[firewallLabel] == firewallWrite
	out := r.Runner.outcome(ctx, pod)
	late := r.now().Sub(pod.CreationTimestamp.Time) > firewallPodTimeout
	if out.result == "" && !out.ended && !late {
		if applying {
			return node, firewallPoll, nil
		}
		return "", firewallPoll, nil
	}
	state := r.known[node]
	if state == nil {
		state = &nodeFirewall{}
		r.known[node] = state
	}
	state.at, state.unread, state.stale, state.changing = r.now(), "", false, false
	report, err := parseFirewallReport(out.result)
	switch {
	case out.result == "":
		state.unread = "the node's firewall could not be read: " + out.why
		if out.why == "" {
			state.unread = "the node's firewall could not be read in time"
		}
	case err != nil:
		state.unread = err.Error()
	default:
		state.report = report
		if applying {
			state.applied(report)
		}
		if err := r.writeNodeStatus(ctx, node, report); err != nil {
			return "", 0, err
		}
	}
	if state.unread != "" && applying {
		state.failure, state.failureReason = state.unread, k4allv1alpha1.FirewallReasonReadFailed
	}
	logf.FromContext(ctx).Info("node firewall", "node", node, "what", pod.Labels[firewallLabel], "running", state.report.Running,
		"applied", state.report.Applied, "unread", state.unread)
	if err := r.Delete(ctx, pod); err != nil && !apierrors.IsNotFound(err) {
		return "", 0, err
	}
	return "", firewallPoll, nil
}

// next starts the pod of the next node that needs one: a node is read
// before it is changed, and read again from time to time; without any rule
// a node that is clean is left alone. A node that is not ready, that is
// held (nodeHeld), or whose last pod is still going, is passed by. rules
// names the rules as they are.
func (r *FirewallReconciler) next(ctx context.Context, nodes []corev1.Node, wanted map[string][]firewallEntry, rules string,
	going map[string]bool) (string, time.Duration, error) {
	next := firewallReread
	for i := range nodes {
		node := &nodes[i]
		state, away := r.known[node.Name], !nodeReady(node) || nodeHeld(node)
		if going[node.Name] || away {
			if state != nil && state.unread != "" {
				state.at = time.Time{} // read it at once when it is back
			}
			if state != nil && state.unstarted > 0 && away {
				state.settled()
				state.stale = true
			}
			next = min(next, nmstatePoll)
			continue
		}
		if state != nil && state.changing {
			state.stale = true // its pod was ended, by a drain say, before it was read
		}
		if rules == "" && state.clean() {
			continue
		}
		if age := r.age(state); state == nil || state.stale || age >= state.reread() {
			if state != nil && !state.gaveUp() {
				state.again()
			}
			return "", firewallPoll, r.run(ctx, node, nil)
		} else if left := state.reread() - age; left < next {
			next = left
		}
		if state.unread != "" || !state.report.Running {
			continue
		}
		want := firewallHash(wanted[node.Name])
		if ask := (firewallAsk{want: triedFor(want), rules: rules}); state.unstarted > 0 && state.asked != ask {
			state.settled()
		}
		if firewallHash(state.report.runtime()) == want && firewallHash(state.report.permanent()) == want {
			state.settled()
			continue
		}
		if state.tried == triedFor(want) {
			continue // it failed: not again until something changes
		}
		state.again()
		state.tried, state.changing = triedFor(want), true
		state.asked = firewallAsk{want: state.tried, rules: rules}
		apply := &firewallApply{wanted: wanted[node.Name], runtime: state.report.runtime(), permanent: state.report.permanent()}
		return node.Name, firewallPoll, r.run(ctx, node, apply)
	}
	// Nodes that are gone are forgotten.
	maps.DeleteFunc(r.known, func(name string, _ *nodeFirewall) bool {
		return !slices.ContainsFunc(nodes, func(n corev1.Node) bool { return n.Name == name })
	})
	return "", next, nil
}

// firewallKeep is what a rule that cannot be resolved keeps on the nodes:
// on those its nodeSelector takes (every node when the selector is not
// valid), the openings of the node's policy it may have made.
type firewallKeep struct {
	on labels.Selector
	of func(firewallEntry) bool
}

// from are the openings a node keeps; none when the node has not been read.
func (k firewallKeep) from(node *corev1.Node, state *nodeFirewall) []firewallEntry {
	if state == nil || state.unread != "" || (k.on != nil && !k.on.Matches(labels.Set(node.Labels))) {
		return nil
	}
	var out []firewallEntry
	for _, e := range append(state.report.runtime(), state.report.permanent()...) {
		if k.of(e) {
			out = append(out, e)
		}
	}
	return out
}

// keptBy tells which openings of a node an unresolvable rule may have
// made: those of its ports, whatever their source; every opening when its
// ports cannot be read either. The source is not compared, although this
// keeps the openings of a deleted rule on the same ports too, until the
// rule is resolved: the sources may be what cannot be resolved (a network
// that is gone, or whose CIDR changed), and those the rule says now need
// not be those its openings were made with (it was edited, and nothing
// remembers what it said). A source that does not match would close an
// opening in use.
func keptBy(rule *k4allv1alpha1.FirewallRule) func(firewallEntry) bool {
	ports := map[string]bool{}
	for _, p := range rule.Spec.Ports {
		entries, why := firewallRuleEntries(&k4allv1alpha1.FirewallRule{Spec: k4allv1alpha1.FirewallRuleSpec{
			Ports: []k4allv1alpha1.FirewallPort{p}}}, nil)
		if why != "" {
			return func(firewallEntry) bool { return true }
		}
		for _, e := range entries {
			ports[e.ports+"/"+e.protocol] = true
		}
	}
	return func(e firewallEntry) bool { return e.raw == "" && ports[e.ports+"/"+e.protocol] }
}

// age is how old a node's report is.
func (r *FirewallReconciler) age(state *nodeFirewall) time.Duration {
	if state == nil {
		return firewallReread
	}
	return r.now().Sub(state.at)
}

// applyFailure says why a change failed, "" when it did not.
func applyFailure(report firewallReport) string {
	switch report.Applied {
	case firewallApplied, "":
		return ""
	case firewallCheckFailed:
		return "with the change the node no longer reached the API server: the change was taken back"
	case firewallUnchecked:
		return "the node did not reach the API server before the change (or has no curl to tell): nothing was " +
			"changed, since nothing could tell whether the change cuts it off"
	case firewallUnsaved:
		return "the running firewall has changes its permanent configuration lacks, which the one reload that " +
			"brings the policy " + k4allv1alpha1.FirewallPolicyName + " would drop: nothing was changed; make them " +
			"permanent (firewall-cmd --runtime-to-permanent) or drop them (firewall-cmd --reload)"
	case firewallBusy:
		return "another change of the node's firewall was still running: nothing was changed"
	}
	return "firewalld refused the change, which was taken back: " + strings.TrimPrefix(report.Applied, "error: ")
}

// applyFailureReason is the FirewallReason* of a change that failed, "" when
// it did not.
func applyFailureReason(report firewallReport) string {
	switch report.Applied {
	case firewallApplied, "":
		return ""
	case firewallCheckFailed:
		return k4allv1alpha1.FirewallReasonCheckFailed
	case firewallUnchecked:
		return k4allv1alpha1.FirewallReasonUnchecked
	case firewallUnsaved:
		return k4allv1alpha1.FirewallReasonUnsaved
	case firewallBusy:
		return k4allv1alpha1.FirewallReasonBusy
	}
	return k4allv1alpha1.FirewallReasonRefused
}

// run starts the firewall pod of a node: a read, or with apply a change.
func (r *FirewallReconciler) run(ctx context.Context, node *corev1.Node, apply *firewallApply) error {
	script, err := firewallScript(node.Name, apply, apiServerDefault())
	if err != nil {
		return err
	}
	what := firewallRead
	if apply != nil {
		what = firewallWrite
	}
	pod := r.Runner.pod(firewallPodName(node.Name), node, script,
		map[string]string{firewallLabel: what, runnerNodeLabel: shortName(node.Name)}, firewallPodDeadline)
	if apply != nil {
		// A change goes on after TERM (firewallBody): it has the time to end.
		pod.Spec.TerminationGracePeriodSeconds = ptr.To(firewallChangeGrace)
	}
	if err := r.Create(ctx, pod); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create the firewall pod %s: %w", pod.Name, err)
	}
	return nil
}

// writeNodeStatus writes a node's report into its NodeConfig's
// status.firewall; observedAt moves when something else changed, or the
// report is a new read after firewallReread.
func (r *FirewallReconciler) writeNodeStatus(ctx context.Context, node string, report firewallReport) error {
	nc := &k4allv1alpha1.NodeConfig{}
	if err := r.reader().Get(ctx, types.NamespacedName{Name: node}, nc); err != nil {
		return client.IgnoreNotFound(err)
	}
	status := report.status()
	now := metav1.NewTime(r.now())
	status.ObservedAt = &now
	if old := nc.Status.Firewall; old != nil && old.ObservedAt != nil && now.Sub(old.ObservedAt.Time) < firewallReread {
		was := old.DeepCopy()
		was.ObservedAt = status.ObservedAt
		if equality.Semantic.DeepEqual(was, status) {
			return nil
		}
	}
	base := nc.DeepCopy()
	nc.Status.Firewall = status
	return r.Status().Patch(ctx, nc, client.MergeFrom(base))
}

// ruleStatus sets a rule's status from what the nodes have. selector is
// the rule's nodeSelector, nil when the rule is invalid; applying is the
// node whose policy is being changed now.
func (r *FirewallReconciler) ruleStatus(rule *k4allv1alpha1.FirewallRule, nodes []corev1.Node, invalid string,
	selector labels.Selector, entries []firewallEntry, wanted map[string][]firewallEntry, applying string) {
	rule.Status.ObservedGeneration = rule.Generation
	rule.Status.Nodes = nil
	if invalid != "" {
		rule.Status.Phase, rule.Status.Message = k4allv1alpha1.FirewallPhaseFailed, invalid+"; the nodes keep their current openings"
		meta.SetStatusCondition(&rule.Status.Conditions, phaseReadyCondition(rule.Status.Phase == k4allv1alpha1.FirewallPhaseReady, rule.Status.Phase, rule.Status.Message, rule.Generation))
		return
	}
	count := map[string]int{}
	first := map[string]string{}
	for _, node := range nodes {
		entry := firewallNodeEntry(&node, r.known[node.Name], selector, entries, wanted[node.Name], applying)
		rule.Status.Nodes = append(rule.Status.Nodes, entry)
		count[entry.Phase]++
		if first[entry.Phase] == "" {
			first[entry.Phase] = fmt.Sprintf("node %s: %s", node.Name, entry.Message)
		}
	}
	concerned := len(nodes) - count[k4allv1alpha1.FirewallPhaseSkipped]
	done := count[k4allv1alpha1.FirewallPhaseReady] + count[k4allv1alpha1.FirewallPhaseNotEnforced]
	rule.Status.Phase = k4allv1alpha1.FirewallPhaseReady
	rule.Status.Message = fmt.Sprintf("open on %d of %d nodes", count[k4allv1alpha1.FirewallPhaseReady], concerned)
	if n := count[k4allv1alpha1.FirewallPhaseNotEnforced]; n > 0 {
		rule.Status.Message += fmt.Sprintf("; firewalld does not run on %d (every port is open there)", n)
	}
	for _, phase := range []string{k4allv1alpha1.FirewallPhaseFailed, k4allv1alpha1.FirewallPhaseApplying, k4allv1alpha1.FirewallPhasePending} {
		if count[phase] > 0 {
			rule.Status.Phase = phase
			rule.Status.Message = fmt.Sprintf("%d of %d nodes done; %s", done, concerned, first[phase])
			break
		}
	}
	if concerned == 0 {
		rule.Status.Message = "no node is concerned"
	}
	meta.SetStatusCondition(&rule.Status.Conditions, phaseReadyCondition(rule.Status.Phase == k4allv1alpha1.FirewallPhaseReady, rule.Status.Phase, rule.Status.Message, rule.Generation))
}

// firewallNodeEntry is a rule's status on one node: state is what the
// reconciler knows of the node's firewall (nil when nothing), entries the
// rule's openings, wanted the node's whole policy, applying the node whose
// policy is being changed now.
func firewallNodeEntry(node *corev1.Node, state *nodeFirewall, selector labels.Selector, entries, wanted []firewallEntry,
	applying string) k4allv1alpha1.FirewallNodeStatus {
	entry := func(phase, reason, message string) k4allv1alpha1.FirewallNodeStatus {
		return k4allv1alpha1.FirewallNodeStatus{Name: node.Name, Phase: phase, Reason: reason, Message: message}
	}
	read := state != nil && !state.at.IsZero()
	switch {
	case external.Is(node):
		return entry(k4allv1alpha1.FirewallPhaseSkipped, k4allv1alpha1.FirewallReasonOutsideSelector, external.LeftAlone)
	case !selector.Matches(labels.Set(node.Labels)):
		return entry(k4allv1alpha1.FirewallPhaseSkipped, k4allv1alpha1.FirewallReasonOutsideSelector, "")
	case !read && !nodeReady(node):
		return entry(k4allv1alpha1.FirewallPhasePending, k4allv1alpha1.FirewallReasonNotReady, firewallNodeNotReady)
	case !read && nodeHeld(node):
		return entry(k4allv1alpha1.FirewallPhasePending, k4allv1alpha1.FirewallReasonNotReady, firewallNodeHeld)
	case !read:
		return entry(k4allv1alpha1.FirewallPhasePending, k4allv1alpha1.FirewallReasonUnread, "the node's firewall has not been read yet")
	case state.unread != "":
		return entry(k4allv1alpha1.FirewallPhaseFailed, k4allv1alpha1.FirewallReasonReadFailed, state.unread)
	case !state.report.Running:
		return entry(k4allv1alpha1.FirewallPhaseNotEnforced, k4allv1alpha1.FirewallReasonNotEnforced, notEnforced)
	case len(missing(entries, state.report.runtime())) == 0 && len(missing(entries, state.report.permanent())) == 0:
		return entry(k4allv1alpha1.FirewallPhaseReady, "", "")
	case !nodeReady(node):
		return entry(k4allv1alpha1.FirewallPhasePending, k4allv1alpha1.FirewallReasonNotReady, firewallNodeNotReady)
	case applying == node.Name:
		return entry(k4allv1alpha1.FirewallPhaseApplying, k4allv1alpha1.FirewallReasonApplying, "")
	case nodeHeld(node):
		return entry(k4allv1alpha1.FirewallPhasePending, k4allv1alpha1.FirewallReasonNotReady, firewallNodeHeld)
	case state.failure != "" && state.tried == triedFor(firewallHash(wanted)):
		return entry(k4allv1alpha1.FirewallPhaseFailed, state.failureReason, state.failure)
	case len(missing(entries, state.report.runtime())) == 0:
		return entry(k4allv1alpha1.FirewallPhaseApplying, k4allv1alpha1.FirewallReasonNotPermanent,
			"open now; not yet in the firewall's permanent configuration")
	}
	return entry(k4allv1alpha1.FirewallPhasePending, k4allv1alpha1.FirewallReasonWaitsForTurn, "waits for its turn: one node at a time")
}

// missing are the entries of want that have lacks.
func missing(want, have []firewallEntry) []firewallEntry {
	add, _ := firewallDiff(have, want)
	return add
}
