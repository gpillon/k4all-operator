package controller

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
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
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/external"
)

const (
	// nodeJoinLabel on what a request makes (its token, its code, its pod)
	// says whose it is: nodeJoinID. A restart finds everything by it.
	nodeJoinLabel = "k4all.magesgate.com/node-join"
	// nodeJoinRoleLabel on the Secret of the code is the request's role.
	nodeJoinRoleLabel = "k4all.magesgate.com/node-join-role"
	nodeJoinFinalizer = "k4all.magesgate.com/node-join"
	// nodeJoinCertificateKey is the key, in the Secret of the code, of what
	// the uploaded certificates of the cluster are encrypted with.
	nodeJoinCertificateKey = "certificate-key"

	workerRoleLabel = "node-role.kubernetes.io/worker"

	// nodeJoinRegister is how long a machine that got its certificate has to
	// show its Node. Until then its kubelet may still use the token.
	nodeJoinRegister = 2 * time.Minute
	// nodeJoinSlow is when a Node that joined and is not Ready gets a word.
	nodeJoinSlow = 15 * time.Minute
	// nodeJoinUpload is how long the upload of the certificates may take.
	nodeJoinUpload = 5 * time.Minute
	// nodeJoinPoll is how often a step in work is looked at, and
	// nodeJoinIdle an open join that nobody uses.
	nodeJoinPoll = 3 * time.Second
	nodeJoinIdle = time.Minute
)

// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=nodejoinrequests,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=k4all.magesgate.com,resources=nodejoinrequests/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=certificates.k8s.io,resources=certificatesigningrequests,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;create;delete
// +kubebuilder:rbac:groups="",resources=pods/log,verbs=get
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;create;update;delete
// +kubebuilder:rbac:groups=cloister.magesgate.com,resources=hosts,verbs=get;list;delete
// +kubebuilder:rbac:groups=k4all.cloister.magesgate.com,resources=nodeapprovals,verbs=get;list;create;delete
// +kubebuilder:rbac:groups=k4all.cloister.magesgate.com,resources=nodeapprovals/status,verbs=patch

// veleroRestoreLabel is on every object that Velero restored, with the name
// of the restore.
const veleroRestoreLabel = "velero.io/restore-name"

// nodeJoinClock is how far the operator's clock may be ahead of the API
// server's when a join opens.
const nodeJoinClock = 5 * time.Minute

// NodeJoinReconciler opens the cluster for one new node per
// NodeJoinRequest, and closes it again. The request and the Secrets are its
// only state. The code of a join is in one Secret, and in no status, event,
// log or pod.
type NodeJoinReconciler struct {
	client.Client
	APIReader client.Reader
	Recorder  events.EventRecorder
	Runner    *NodeRunner
	// Lock is that of the ClusterUpgrade and the node settings: a control
	// plane joins, or a node is in its step (certificateKey).
	Lock *NodeLock
	// Installers reads what a release says of its installer: from GitHub,
	// through the proxy of the operator's downloads, when nil.
	Installers *InstallerLists
	// Now is time.Now unless a test sets it.
	Now func() time.Time
}

func (r *NodeJoinReconciler) now() time.Time { return clockNow(r.Now) }

func (r *NodeJoinReconciler) reader() client.Reader { return uncached(r.APIReader, r.Client) }

// SetupWithManager watches the requests, the certificates that new nodes
// ask for with a request's token, and the Nodes.
func (r *NodeJoinReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.Add(manager.RunnableFunc(r.keepHosts)); err != nil {
		return err
	}
	requests := func(ctx context.Context, wanted func(*k4allv1alpha1.NodeJoinRequest) bool) []reconcile.Request {
		all := &k4allv1alpha1.NodeJoinRequestList{}
		if err := mgr.GetCache().List(ctx, all); err != nil {
			return nil // the request is looked at again after nodeJoinIdle
		}
		var out []reconcile.Request
		for i := range all.Items {
			if wanted(&all.Items[i]) {
				out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Name: all.Items[i].Name}})
			}
		}
		return out
	}
	ofToken := func(ctx context.Context, obj client.Object) []reconcile.Request {
		csr, ok := obj.(*certificatesv1.CertificateSigningRequest)
		if !ok {
			return nil
		}
		id, ok := strings.CutPrefix(csr.Spec.Username, bootstrapUserPrefix)
		if !ok {
			return nil
		}
		return requests(ctx, func(j *k4allv1alpha1.NodeJoinRequest) bool { return j.Status.TokenID == id })
	}
	ofNode := func(ctx context.Context, obj client.Object) []reconcile.Request {
		return requests(ctx, func(j *k4allv1alpha1.NodeJoinRequest) bool {
			return j.Status.Phase == k4allv1alpha1.NodeJoinReady || (j.Status.NodeName == obj.GetName() && !j.Status.NodeReady)
		})
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&k4allv1alpha1.NodeJoinRequest{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&certificatesv1.CertificateSigningRequest{}, handler.EnqueueRequestsFromMapFunc(ofToken)).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(ofNode), builder.WithPredicates(predicate.Funcs{
			// Not each heartbeat.
			UpdateFunc: func(e event.UpdateEvent) bool {
				before, ok1 := e.ObjectOld.(*corev1.Node)
				after, ok2 := e.ObjectNew.(*corev1.Node)
				return ok1 && ok2 && (nodeReady(before) != nodeReady(after) || isControlPlane(before) != isControlPlane(after))
			},
		})).
		Named("nodejoin").
		Complete(r)
}

// joinClosed tells whether a request is over.
func joinClosed(j *k4allv1alpha1.NodeJoinRequest) bool {
	switch j.Status.Phase {
	case k4allv1alpha1.NodeJoinJoined, k4allv1alpha1.NodeJoinExpired, k4allv1alpha1.NodeJoinFailed:
		return true
	}
	return false
}

// nodeJoinID names what a request makes: two requests of one name, one
// after the other, are not mixed up.
func nodeJoinID(j *k4allv1alpha1.NodeJoinRequest) string { return hashHex([]byte(j.UID), 10) }

func nodeJoinObject(j *k4allv1alpha1.NodeJoinRequest) string { return "node-join-" + nodeJoinID(j) }

// Reconcile moves a request one step on: open the join, wait for the node,
// close the join.
func (r *NodeJoinReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	join := &k4allv1alpha1.NodeJoinRequest{}
	if err := r.reader().Get(ctx, req.NamespacedName, join); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	deleted := !join.DeletionTimestamp.IsZero()
	if (deleted || joinClosed(join)) && r.nodeReadyOwed(join) <= 0 {
		// A closed request has nothing left, and needs no operator to be
		// deleted.
		if controllerutil.ContainsFinalizer(join, nodeJoinFinalizer) {
			if left, err := r.clean(ctx, join); err != nil || left {
				return ctrl.Result{RequeueAfter: nodeJoinPoll}, err
			}
			if err := r.setFinalizer(ctx, join, false); err != nil {
				return ctrl.Result{}, client.IgnoreNotFound(err)
			}
		}
		if deleted {
			return ctrl.Result{}, nil
		}
	} else if !joinClosed(join) {
		if err := r.setFinalizer(ctx, join, true); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}

	before := join.Status.DeepCopy()
	var requeue time.Duration
	var err error
	switch {
	case joinClosed(join):
		requeue, err = r.lookBack(ctx, join)
	case join.Status.Phase == k4allv1alpha1.NodeJoinReady:
		requeue, err = r.wait(ctx, join)
	default:
		requeue, err = r.open(ctx, join)
	}
	if err == nil && join.Spec.Machine != nil && join.Status.NodeReady && !before.NodeReady {
		// Before the request says it: after that nobody looks again.
		err = r.tellNodeReady(ctx, join)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	requeue = r.untilNodeReady(join, before, requeue)
	if equality.Semantic.DeepEqual(before, &join.Status) {
		return ctrl.Result{RequeueAfter: requeue}, nil
	}
	if err := r.Status().Update(ctx, join); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if before.Phase != join.Status.Phase {
		if r.Recorder != nil && join.Status.Phase != k4allv1alpha1.NodeJoinPending {
			kind := corev1.EventTypeNormal
			if join.Status.Phase == k4allv1alpha1.NodeJoinFailed {
				kind = corev1.EventTypeWarning
			}
			r.Recorder.Eventf(join, nil, kind, "NodeJoin"+join.Status.Phase, "JoinNode", "%s", eventNote(join.Status.Message))
		}
		if joinClosed(join) {
			requeue = time.Second // the finalizer goes
		}
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// nodeReadyOwed is how long a request still waits to tell Cloister that the
// node of its machine is Ready, also when somebody deletes it: with the request
// goes the approval, and the Host would say for ever that it waits for the node.
func (r *NodeJoinReconciler) nodeReadyOwed(join *k4allv1alpha1.NodeJoinRequest) time.Duration {
	if join.Spec.Machine == nil || join.Status.Phase != k4allv1alpha1.NodeJoinJoined || join.Status.NodeReady || join.Status.CompletionTime == nil {
		return 0
	}
	return join.Status.CompletionTime.Add(nodeJoinSlow).Sub(r.now())
}

// untilNodeReady is when a request that waits for its node is looked at again:
// at the end of that time the finalizer goes, whatever became of the node.
func (r *NodeJoinReconciler) untilNodeReady(join *k4allv1alpha1.NodeJoinRequest, before *k4allv1alpha1.NodeJoinRequestStatus, requeue time.Duration) time.Duration {
	left := r.nodeReadyOwed(join)
	if left <= 0 {
		if join.Status.NodeReady && !before.NodeReady {
			return time.Second // the finalizer goes
		}
		return requeue
	}
	if !join.DeletionTimestamp.IsZero() {
		join.Status.Message += " This request goes when Cloister knows that the node is Ready, and at " +
			join.Status.CompletionTime.Add(nodeJoinSlow).UTC().Format(time.RFC3339) + " at the latest."
	}
	return left + time.Second
}

// setFinalizer puts the finalizer on a request, or takes it away. A patch:
// the spec stays as its author wrote it.
func (r *NodeJoinReconciler) setFinalizer(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest, on bool) error {
	base := join.DeepCopy()
	if on && !controllerutil.AddFinalizer(join, nodeJoinFinalizer) {
		return nil
	}
	if !on && !controllerutil.RemoveFinalizer(join, nodeJoinFinalizer) {
		return nil
	}
	status := join.Status.DeepCopy()
	if err := r.Patch(ctx, join, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	join.Status = *status
	return nil
}

// open makes the token and the code of a request. What stands in the way of
// a join is found before a token exists.
func (r *NodeJoinReconciler) open(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest) (time.Duration, error) {
	// Velero marks what it restores, and leaves the status out: a request that
	// was closed long ago looks new.
	if restore := join.Labels[veleroRestoreLabel]; restore != "" {
		return r.close(ctx, join, k4allv1alpha1.NodeJoinFailed, fmt.Sprintf(
			"This request came back from a backup (Velero's restore %s), so it does not open the cluster again. Nothing was made. "+
				"For a new node make a new request.", restore))
	}
	ttl, err := time.ParseDuration(join.Spec.TTL)
	if err != nil {
		return r.close(ctx, join, k4allv1alpha1.NodeJoinFailed, "The time that the join is open cannot be read. Nothing was made.")
	}
	target, err := readJoinTarget(ctx, r.reader())
	if errors.Is(err, errNoDiscovery) {
		return r.close(ctx, join, k4allv1alpha1.NodeJoinFailed, fmt.Sprintf(
			"A new node cannot find this cluster: %v. Nothing was made.", err))
	} else if err != nil {
		return 0, err
	}
	if join.Spec.Form == k4allv1alpha1.NodeJoinMachine {
		return r.openMachine(ctx, join, target, ttl)
	}
	release := ""
	if join.Spec.Form == k4allv1alpha1.NodeJoinProfile {
		var message string
		var wait bool
		if release, message, wait, err = r.profileReady(ctx, join); err != nil {
			return 0, err
		} else if wait {
			join.Status.Phase, join.Status.Message = k4allv1alpha1.NodeJoinPending, message
			return nodeJoinIdle, nil
		} else if message != "" {
			return r.close(ctx, join, k4allv1alpha1.NodeJoinFailed, message)
		}
	}
	certificateKey, wait, requeue, err := r.certificateKey(ctx, join)
	if wait || err != nil {
		return requeue, err
	}

	// A token of an earlier try is in no code that anybody was shown.
	if err := r.deleteSecrets(ctx, kubeSystemNamespace, join); err != nil {
		return 0, err
	}
	// An operator whose clock is behind the API server's would make a token
	// that is over already.
	start := r.now()
	if join.CreationTimestamp.After(start) {
		start = join.CreationTimestamp.Time
	}
	expires := metav1.NewTime(start.Add(ttl).UTC().Truncate(time.Second))
	token, id, err := newBootstrapToken()
	if err != nil {
		return 0, err
	}
	secret := bootstrapTokenSecret(token, expires.Time)
	if err := r.own(join, secret); err != nil {
		return 0, err
	}
	if err := r.Create(ctx, secret); err != nil {
		return 0, fmt.Errorf("create the bootstrap token: %w", err)
	}
	// One whose clock is ahead would leave the cluster open for longer.
	if ahead := start.Sub(secret.CreationTimestamp.Time); !secret.CreationTimestamp.IsZero() && ahead > nodeJoinClock {
		return r.close(ctx, join, k4allv1alpha1.NodeJoinFailed, fmt.Sprintf(
			"The clock of the operator's node is %s ahead of the API server's, so the join would stay open for longer than asked. "+
				"The code is deleted. Set the clocks of the nodes right (chronyc tracking) and make a new request.", ahead.Round(time.Second)))
	}
	data := map[string][]byte{k4allv1alpha1.NodeJoinCodeKey: []byte(base64.StdEncoding.EncodeToString(
		[]byte(target.command(token, certificateKey) + "\n")))}
	if certificateKey != "" {
		data[nodeJoinCertificateKey] = []byte(certificateKey)
	}
	if join.Spec.Form == k4allv1alpha1.NodeJoinProfile {
		file, err := joinVolumeFile(join.Spec, release, target, token, certificateKey, expires.Time)
		if err != nil {
			return 0, err
		}
		data[k4allv1alpha1.NodeJoinVolumeFileKey] = file
		data[k4allv1alpha1.NodeJoinVolumeKey] = joinVolumeImage(file, start)
	}
	if err := r.writeCode(ctx, join, data); err != nil {
		return 0, err
	}

	where := &k4allv1alpha1.NodeJoinSecretReference{Namespace: r.Runner.Namespace, Name: nodeJoinObject(join)}
	join.Status = k4allv1alpha1.NodeJoinRequestStatus{Phase: k4allv1alpha1.NodeJoinReady, ExpiresAt: &expires, TokenID: id,
		SecretRef: where, Message: joinWaits(join.Spec.Role, where, expires)}
	if join.Spec.Form == k4allv1alpha1.NodeJoinProfile {
		join.Status.Message = joinProfileWaits(join, where, release, expires)
	}
	return nodeJoinIdle, nil
}

func joinRoleName(role string) string {
	if role == k4allv1alpha1.NodeJoinControl {
		return "control plane"
	}
	return role
}

// joinWaits is the message of an open join that nobody uses yet.
func joinWaits(role string, where *k4allv1alpha1.NodeJoinSecretReference, expires metav1.Time) string {
	return fmt.Sprintf("Waits for the new %s until %s. Run sudo /var/opt/k4all/bin/join_cluster.sh on it, with the code: "+
		"the key %s of the Secret %s/%s.", joinRoleName(role), expires.UTC().Format(time.RFC3339), k4allv1alpha1.NodeJoinCodeKey, where.Namespace, where.Name)
}

// writeCode puts the code of a join into its Secret: what generate_join.sh
// prints, the join command in base64. A join volume is in the same Secret.
func (r *NodeJoinReconciler) writeCode(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest, data map[string][]byte) error {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: r.Runner.Namespace, Name: nodeJoinObject(join)}}
	err := r.reader().Get(ctx, client.ObjectKeyFromObject(secret), secret)
	if err == nil {
		secret.Data = data
		return r.Update(ctx, secret)
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	secret.Data = data
	if err := r.own(join, secret); err != nil {
		return err
	}
	return r.Create(ctx, secret)
}

// own marks what a request makes. The owner reference is the second fence:
// without an operator, it goes with the request.
func (r *NodeJoinReconciler) own(join *k4allv1alpha1.NodeJoinRequest, obj client.Object) error {
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[managedByLabel] = managedByK4all
	labels[nodeJoinLabel], labels[nodeJoinRoleLabel] = nodeJoinID(join), join.Spec.Role
	obj.SetLabels(labels)
	obj.SetOwnerReferences(nil)
	return controllerutil.SetControllerReference(join, obj, r.Scheme(), controllerutil.WithBlockOwnerDeletion(false))
}

// tokenUse is what the machines did with a request's token: each one asked
// for the certificate of a Node.
type tokenUse struct {
	issued  []*certificatesv1.CertificateSigningRequest // one per Node name, the first first
	names   []string                                    // of issued
	waiting string                                      // a Node name whose certificate nobody approved
}

func (r *NodeJoinReconciler) tokenUse(ctx context.Context, tokenID string) (tokenUse, error) {
	use := tokenUse{}
	if tokenID == "" {
		return use, nil
	}
	all := &certificatesv1.CertificateSigningRequestList{}
	if err := r.reader().List(ctx, all); err != nil {
		return use, err
	}
	sort.SliceStable(all.Items, func(a, b int) bool {
		return all.Items[a].CreationTimestamp.Before(&all.Items[b].CreationTimestamp)
	})
	for i := range all.Items {
		csr := &all.Items[i]
		if csr.Spec.Username != bootstrapUserPrefix+tokenID || csr.Spec.SignerName != certificatesv1.KubeAPIServerClientKubeletSignerName {
			continue
		}
		name := csrNodeName(csr)
		switch {
		case name == "":
		case len(csr.Status.Certificate) == 0:
			use.waiting = name
		case !slices.Contains(use.names, name):
			use.issued, use.names = append(use.issued, csr), append(use.names, name)
		}
	}
	return use, nil
}

// csrNodeName is the Node that a certificate is asked for.
func csrNodeName(csr *certificatesv1.CertificateSigningRequest) string {
	block, _ := pem.Decode(csr.Spec.Request)
	if block == nil {
		return ""
	}
	request, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return ""
	}
	name, ok := strings.CutPrefix(request.Subject.CommonName, "system:node:")
	if !ok || !nodeNamePattern.MatchString(name) {
		return ""
	}
	return name
}

// issuedAt is when a certificate was approved, which is when it was issued
// but for a moment.
func issuedAt(csr *certificatesv1.CertificateSigningRequest) time.Time {
	for _, c := range csr.Status.Conditions {
		if c.Type == certificatesv1.CertificateApproved && !c.LastUpdateTime.IsZero() {
			return c.LastUpdateTime.Time
		}
	}
	return csr.CreationTimestamp.Time
}

// wait looks whether a node used the code of an open join, and closes the
// join when one did or when the time is over.
func (r *NodeJoinReconciler) wait(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest) (time.Duration, error) {
	use, err := r.tokenUse(ctx, join.Status.TokenID)
	if err != nil {
		return 0, err
	}
	if len(use.names) > 1 {
		return r.closeShared(ctx, join, use.names)
	}
	var approval *nodeApproval
	if join.Spec.Machine != nil {
		if approval, err = r.machineApproval(ctx, join); err != nil {
			return 0, err
		}
	}
	if len(use.names) == 1 {
		if join.Spec.Machine != nil {
			if why := wrongMachine(join, approval, use.names[0]); why != "" {
				join.Status.NodeName = use.names[0]
				return r.close(ctx, join, k4allv1alpha1.NodeJoinFailed, why)
			}
		}
		// Not yet with the certificate: the kubelet reads it with the token.
		csr, name := use.issued[0], use.names[0]
		node := &corev1.Node{}
		err := r.reader().Get(ctx, types.NamespacedName{Name: name}, node)
		if client.IgnoreNotFound(err) != nil {
			return 0, err
		}
		found := err == nil
		before := found && node.CreationTimestamp.Before(&csr.CreationTimestamp)
		late := !r.now().Before(issuedAt(csr).Add(nodeJoinRegister))
		switch {
		case found && (!before || late):
			return r.closeJoined(ctx, join, node, before)
		case late:
			join.Status.NodeName = name
			return r.close(ctx, join, k4allv1alpha1.NodeJoinFailed, fmt.Sprintf(
				"A machine got the certificate of the node %s, and no such Node appeared in %s. The code is deleted. "+
					"Look at the kubelet on the machine (journalctl -u kubelet), reset it (kubeadm reset), and make a new request.",
				name, nodeJoinRegister))
		}
		join.Status.Message = fmt.Sprintf("The node %s has its certificate. Waits for its Node.", name)
		return nodeJoinPoll, nil
	}

	if join.Spec.Machine != nil {
		return r.followMachine(ctx, join, approval)
	}
	left := join.Status.ExpiresAt.Sub(r.now())
	if left <= 0 {
		return r.close(ctx, join, k4allv1alpha1.NodeJoinExpired,
			"No node used the code in time. It is deleted: make a new request.")
	}
	tokens, err := r.secrets(ctx, kubeSystemNamespace, join)
	if err != nil {
		return 0, err
	}
	if len(tokens) == 0 {
		return r.close(ctx, join, k4allv1alpha1.NodeJoinExpired,
			"The token of this join was deleted before a node used it, so the code does not work any more. Make a new request.")
	}
	if join.Status.Message, err = r.openMessage(ctx, join); err != nil {
		return 0, err
	}
	if use.waiting != "" {
		join.Status.Message = fmt.Sprintf("The node %s asked for its certificate, and nobody approved it yet. That is done by the "+
			"controller manager in some seconds; if it is not, look at kubectl get csr.", use.waiting)
	}
	return min(left+time.Second, nodeJoinIdle), nil
}

// close deletes what a request made and ends it. A step that is not done
// yet is done again: the request is decided anew, with the same result.
func (r *NodeJoinReconciler) close(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest, phase, message string) (time.Duration, error) {
	left, err := r.clean(ctx, join)
	if err != nil || left {
		return nodeJoinPoll, err
	}
	now := metav1.NewTime(r.now())
	join.Status.Phase, join.Status.Message = phase, message
	join.Status.SecretRef = nil
	if join.Status.CompletionTime == nil {
		join.Status.CompletionTime = &now
	}
	return 0, nil
}

// inOldPlace is said of a node that joined by the name of an older one.
const inOldPlace = " in the place of a Node of that name that was there before"

// closeJoined ends a request that a node used.
func (r *NodeJoinReconciler) closeJoined(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest, node *corev1.Node, before bool) (time.Duration, error) {
	message := node.Name + " joined."
	if before {
		message = node.Name + " joined" + inOldPlace + "."
	}
	// The join is closed first, then the rest.
	requeue, err := r.close(ctx, join, k4allv1alpha1.NodeJoinJoined, message)
	if err != nil || join.Status.Phase != k4allv1alpha1.NodeJoinJoined {
		return requeue, err
	}
	join.Status.NodeName = node.Name
	if _, has := node.Labels[workerRoleLabel]; !has && join.Spec.Role == k4allv1alpha1.NodeJoinWorker {
		base := node.DeepCopy()
		if node.Labels == nil {
			node.Labels = map[string]string{}
		}
		node.Labels[workerRoleLabel] = ""
		if err := r.Patch(ctx, node, client.MergeFrom(base)); client.IgnoreNotFound(err) != nil {
			return 0, fmt.Errorf("label the node %s as a worker: %w", node.Name, err)
		}
	}
	return r.lookAtNode(join, node), nil
}

// closeShared ends a request whose code more than one machine used.
func (r *NodeJoinReconciler) closeShared(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest, names []string) (time.Duration, error) {
	requeue, err := r.close(ctx, join, k4allv1alpha1.NodeJoinFailed, fmt.Sprintf(
		"%d machines used this code, which is for one: %s. It is deleted. If you do not know one of them, somebody else had the code: "+
			"take the machine off the network and delete its Node. Its certificate of the cluster stays valid.",
		len(names), strings.Join(names, ", ")))
	if err == nil && joinClosed(join) {
		join.Status.NodeName, join.Status.OtherNodeNames = names[0], names[1:]
	}
	return requeue, err
}

// lookBack looks at a request that is closed: at the machines that used the
// code in its last moment, and at the Node until it is Ready.
func (r *NodeJoinReconciler) lookBack(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest) (time.Duration, error) {
	use, err := r.tokenUse(ctx, join.Status.TokenID)
	if err != nil {
		return 0, err
	}
	var names []string
	for _, name := range append(append([]string{join.Status.NodeName}, join.Status.OtherNodeNames...), use.names...) {
		if name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if len(names) > 1 {
		if len(names) == len(join.Status.OtherNodeNames)+1 {
			return 0, nil
		}
		return r.closeShared(ctx, join, names)
	}
	if len(names) == 0 || join.Status.NodeReady {
		return 0, nil
	}
	if join.Spec.Machine != nil {
		if why := wrongMachine(join, nil, names[0]); why != "" {
			join.Status.Phase, join.Status.Message, join.Status.NodeName = k4allv1alpha1.NodeJoinFailed, why, names[0]
			return 0, nil
		}
	}
	node := &corev1.Node{}
	if err := r.reader().Get(ctx, types.NamespacedName{Name: names[0]}, node); apierrors.IsNotFound(err) {
		if join.Status.Phase == k4allv1alpha1.NodeJoinJoined {
			join.Status.Message = fmt.Sprintf("%s joined, and its Node was deleted since.", names[0])
		}
		return 0, nil // the Node's event comes here
	} else if err != nil {
		return 0, err
	}
	if join.Status.Phase != k4allv1alpha1.NodeJoinJoined {
		// In the last moment, or its Node came late.
		before := len(use.issued) > 0 && node.CreationTimestamp.Before(&use.issued[0].CreationTimestamp)
		return r.closeJoined(ctx, join, node, before)
	}
	return r.lookAtNode(join, node), nil
}

// lookAtNode says of the Node that joined whether it is Ready.
func (r *NodeJoinReconciler) lookAtNode(join *k4allv1alpha1.NodeJoinRequest, node *corev1.Node) time.Duration {
	joined := node.Name + " joined"
	if strings.Contains(join.Status.Message, inOldPlace) {
		joined += inOldPlace
	}
	// kubeadm labels a control plane when its etcd and its API server are
	// there, at the very end.
	half := join.Spec.Role == k4allv1alpha1.NodeJoinControl && !isControlPlane(node)
	if nodeReady(node) && !half {
		join.Status.NodeReady = true
		join.Status.Message = joined + ". It is Ready."
		return 0
	}
	if left := join.Status.CompletionTime.Add(nodeJoinSlow).Sub(r.now()); left > 0 {
		join.Status.Message = joined + ". It is not Ready yet: its network pods start, which takes some minutes."
		if half {
			join.Status.Message = joined + ". It is no control plane yet: its etcd and its API server start, which takes some minutes."
		}
		return left + time.Second
	}
	if half {
		where := "the output of join_cluster.sh on it"
		if join.Spec.Machine != nil {
			where = "its login prompt, which says why, or at journalctl -u k4all-join on it"
		}
		join.Status.Message = joined + ", but did not become a control plane: look at " + where +
			". To try again, reset it (kubeadm reset), delete its Node, and make a new request."
		return 0
	}
	join.Status.Message = joined + fmt.Sprintf(". It is still not Ready: look at kubectl describe node %s, "+
		"and at the kubelet on the machine (journalctl -u kubelet).", node.Name)
	return 0
}

// secrets are the Secrets of a request in a namespace.
func (r *NodeJoinReconciler) secrets(ctx context.Context, namespace string, join *k4allv1alpha1.NodeJoinRequest) ([]corev1.Secret, error) {
	list := &corev1.SecretList{}
	err := r.reader().List(ctx, list, client.InNamespace(namespace), client.MatchingLabels{nodeJoinLabel: nodeJoinID(join)})
	return list.Items, err
}

func (r *NodeJoinReconciler) deleteSecrets(ctx context.Context, namespace string, join *k4allv1alpha1.NodeJoinRequest) error {
	secrets, err := r.secrets(ctx, namespace, join)
	if err != nil {
		return err
	}
	for i := range secrets {
		if err := r.Delete(ctx, &secrets[i]); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

// clean deletes everything a request made, the token first. left: the pod
// that uploads the certificates still runs, and could upload them after
// they are deleted; to be called again. The approval of a machine goes before
// the token: a machine that begins without a token is erased for nothing.
func (r *NodeJoinReconciler) clean(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest) (left bool, err error) {
	if join.Spec.Machine != nil {
		if left, err := r.revokeApproval(ctx, join); err != nil || left {
			return left, err
		}
		if err := r.deleteSecrets(ctx, cloisterNamespace, join); err != nil {
			return false, err
		}
	}
	if err := r.deleteSecrets(ctx, kubeSystemNamespace, join); err != nil {
		return false, err
	}
	if join.Spec.Role == k4allv1alpha1.NodeJoinControl {
		if left, err := r.cleanUpload(ctx, join); err != nil || left {
			return left, err
		}
	}
	return false, r.deleteSecrets(ctx, r.Runner.Namespace, join)
}

// isControlPlane tells whether a Node has kubeadm's label of one.
func isControlPlane(n *corev1.Node) bool {
	_, labelled := n.Labels["node-role.kubernetes.io/control-plane"]
	return labelled
}

// firstControlPlane is the first Ready control plane by name that was
// installed with k4all: kubeadm runs there, on the host. The pod that uploads
// the certificates runs on it. Its role label alone tells it (isControlPlane):
// the annotation with the type of the node does not count.
func (r *NodeJoinReconciler) firstControlPlane(ctx context.Context) (*corev1.Node, error) {
	nodes := &corev1.NodeList{}
	if err := r.reader().List(ctx, nodes); err != nil {
		return nil, err
	}
	var first *corev1.Node
	k4all, _ := external.Split(nodes.Items)
	for i := range k4all {
		n := &k4all[i]
		if isControlPlane(n) && nodeReady(n) && n.DeletionTimestamp.IsZero() && (first == nil || n.Name < first.Name) {
			first = n
		}
	}
	return first, nil
}

// noSharedAddress says that the cluster can have one control plane only, "" when
// it can take another.
func (r *NodeJoinReconciler) noSharedAddress(ctx context.Context) (string, error) {
	shared, err := hooks.HasControlPlaneEndpoint(ctx, r.reader())
	if err != nil || shared {
		return "", err
	}
	return "This cluster cannot take another control plane: its API has the address of one node, and none that the control " +
		"planes share (kube-vip, or a load balancer). That is chosen when the first node is installed. Nothing was made. Workers can join.", nil
}

// controlPlaneKey is the key of the certificates of the cluster, uploaded
// for the new control plane. "" while the request waits for them, or when it
// failed.
func (r *NodeJoinReconciler) controlPlaneKey(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest) (string, time.Duration, error) {
	fail := func(message string) (string, time.Duration, error) {
		requeue, err := r.close(ctx, join, k4allv1alpha1.NodeJoinFailed, message+ofTheDisk(join))
		return "", requeue, err
	}
	pending := func(message string, requeue time.Duration) (string, time.Duration, error) {
		join.Status.Phase, join.Status.Message = k4allv1alpha1.NodeJoinPending, message+ofTheDisk(join)
		return "", requeue, nil
	}
	// kubeadm keeps one upload: a second one would replace the first.
	codes := &corev1.SecretList{}
	if err := r.reader().List(ctx, codes, client.InNamespace(r.Runner.Namespace),
		client.MatchingLabels{nodeJoinRoleLabel: k4allv1alpha1.NodeJoinControl}); err != nil {
		return "", 0, err
	}
	var mine *corev1.Secret
	for i := range codes.Items {
		if codes.Items[i].Labels[nodeJoinLabel] == nodeJoinID(join) {
			mine = &codes.Items[i]
			continue
		}
		other := "another request"
		if owner := metav1.GetControllerOf(&codes.Items[i]); owner != nil {
			other = "the request " + owner.Name
		}
		return pending(fmt.Sprintf("Waits for %s to end: one control plane joins at a time.", other), nodeJoinPoll*5)
	}
	node, err := r.firstControlPlane(ctx)
	if err != nil {
		return "", 0, err
	}
	if mine == nil {
		if node == nil {
			return pending("Waits for a control plane that is Ready: it has the certificates that the new one needs. A control plane is a node with the label "+
				hooks.ControlPlaneLabel+".", nodeJoinPoll*5)
		}
		key, err := newCertificateKey()
		if err != nil {
			return "", 0, err
		}
		mine = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: r.Runner.Namespace, Name: nodeJoinObject(join)},
			Data: map[string][]byte{nodeJoinCertificateKey: []byte(key)}}
		if err := r.own(join, mine); err != nil {
			return "", 0, err
		}
		if err := r.Create(ctx, mine); err != nil {
			return "", 0, err
		}
	}

	key := string(mine.Data[nodeJoinCertificateKey])
	if certs, err := r.uploadedCertificates(ctx, key); err != nil {
		return "", 0, err
	} else if certs != nil {
		return key, 0, r.Runner.deletePods(ctx, map[string]string{nodeJoinLabel: nodeJoinID(join)})
	}
	late := r.now().Sub(mine.CreationTimestamp.Time) > nodeJoinUpload
	pod := &corev1.Pod{}
	err = r.reader().Get(ctx, types.NamespacedName{Namespace: r.Runner.Namespace, Name: nodeJoinObject(join)}, pod)
	switch {
	case apierrors.IsNotFound(err) && !late && node != nil:
		script, err := r.uploadScript(ctx)
		if err != nil {
			return "", 0, err
		}
		pod = r.Runner.podWithInput(r.Runner.pod(nodeJoinObject(join), node, script, nil, int64(nodeJoinUpload.Seconds())),
			mine.Name, nodeJoinCertificateKey)
		if err := r.own(join, pod); err != nil {
			return "", 0, err
		}
		if err := r.Create(ctx, pod); err != nil {
			return "", 0, err
		}
	case client.IgnoreNotFound(err) != nil:
		return "", 0, err
	case err == nil:
		out := r.Runner.outcome(ctx, pod)
		where := pod.Spec.NodeName
		if held, requeue, err := r.heldByMember(ctx, join, out, where); held {
			return "", requeue, err
		}
		var report struct {
			Exit *int `json:"exit"`
		}
		switch {
		case out.result != "" && json.Unmarshal([]byte(out.result), &report) == nil && report.Exit != nil && *report.Exit != 0:
			return fail(fmt.Sprintf("kubeadm on %s could not upload the certificates of the cluster (exit status %d). Run there: "+
				"sudo kubeadm init phase upload-certs --upload-certs, which says why. Then make a new request.", where, *report.Exit))
		case out.result != "":
			return fail("Another upload took the place of this one's certificates (generate_join.sh control). Make a new request.")
		case out.ended:
			return fail(fmt.Sprintf("The upload of the certificates on %s failed: %s. Make a new request.", where, out.why))
		case late:
			return fail(fmt.Sprintf("The upload of the certificates on %s took longer than %s: %s. Make a new request.", where, nodeJoinUpload, out.why))
		}
	case late:
		return fail(fmt.Sprintf("The certificates of the cluster were not uploaded in %s: no control plane could do it. "+
			"Look whether the control planes are Ready and have the label %s, and make a new request.", nodeJoinUpload, hooks.ControlPlaneLabel))
	}
	stillUploads(join)
	return "", nodeJoinPoll, nil
}

// uploadedCertificates is kubeadm's Secret of the cluster's certificates
// when key opens it, else nil: a request deletes no upload but its own.
func (r *NodeJoinReconciler) uploadedCertificates(ctx context.Context, key string) (*corev1.Secret, error) {
	certs := &corev1.Secret{}
	if err := r.reader().Get(ctx, types.NamespacedName{Namespace: kubeSystemNamespace, Name: kubeadmCertsSecret}, certs); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !opensCertificates(certs.Data, key) {
		return nil, nil
	}
	return certs, nil
}

// cleanUpload ends the upload of a request and deletes what it uploaded.
func (r *NodeJoinReconciler) cleanUpload(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest) (left bool, err error) {
	pods := &corev1.PodList{}
	if err := r.reader().List(ctx, pods, client.InNamespace(r.Runner.Namespace), client.MatchingLabels{nodeJoinLabel: nodeJoinID(join)}); err != nil {
		return false, err
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		if err := r.Delete(ctx, p); client.IgnoreNotFound(err) != nil {
			return false, err
		}
		ended := p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed
		// Not for ever: its node may be gone.
		stuck := !p.DeletionTimestamp.IsZero() && r.now().Sub(p.DeletionTimestamp.Time) > time.Minute
		left = left || (!ended && !stuck)
	}
	if left {
		return true, nil
	}
	codes, err := r.secrets(ctx, r.Runner.Namespace, join)
	if err != nil {
		return false, err
	}
	for i := range codes {
		certs, err := r.uploadedCertificates(ctx, string(codes[i].Data[nodeJoinCertificateKey]))
		if err != nil {
			return false, err
		}
		if certs == nil {
			continue
		}
		// kubeadm's token without any rights, whose end is the end of the
		// certificates.
		for _, owner := range certs.OwnerReferences {
			if owner.Kind != "Secret" || !strings.HasPrefix(owner.Name, bootstrapTokenPrefix) {
				continue
			}
			proxy := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: kubeSystemNamespace, Name: owner.Name}}
			if err := r.Delete(ctx, proxy, client.Preconditions{UID: &owner.UID}); client.IgnoreNotFound(err) != nil && !apierrors.IsConflict(err) {
				return false, err
			}
		}
		if err := r.Delete(ctx, certs, client.Preconditions{UID: &certs.UID, ResourceVersion: &certs.ResourceVersion}); client.IgnoreNotFound(err) != nil {
			return false, err
		}
	}
	return false, nil
}
