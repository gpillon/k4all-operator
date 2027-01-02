package controller

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

// A machine that waits in Cloister becomes a node (gpillon/k4all#560). The
// operator makes a NodeApproval, whose kind Cloister has for this operator
// alone, and the kickstart in a Secret. Cloister gives the kickstart to the
// machine once, and says in the approval how far the machine is.
const (
	cloisterNamespace = "cloister-system"
	// kickstartKey is the key of the kickstart in its Secret.
	kickstartKey = "kickstart"
	// nodeApprovalOwner owns the one condition that the operator writes in
	// the status of an approval.
	nodeApprovalOwner = "k4all-operator-node-ready"

	// nodeJoinInstall is what is left of the join when a machine may begin
	// at the latest: a node that is installed must still be able to join. In
	// it fit the 10 minutes that Cloister waits for the installer's first
	// word, the installation, the 20 minutes that it may be silent, and the
	// first boot.
	nodeJoinInstall = 90 * time.Minute
	// nodeJoinMachinePoll is how often an approval is looked at. It is not
	// watched: its kind is there only with Cloister.
	nodeJoinMachinePoll = 10 * time.Second
	// nodeJoinUnanswered is when an approval that Cloister has not looked at
	// gets a word, and nodeJoinFirstBoot an installed machine without a node.
	nodeJoinUnanswered = 2 * time.Minute
	nodeJoinFirstBoot  = 10 * time.Minute
)

// The phases of a NodeApproval that decide something here.
const (
	approvalRefused   = "Refused"
	approvalInstalled = "Installed"
	approvalFailed    = "Failed"
)

var (
	cloisterHostKind = schema.GroupVersionKind{Group: "cloister.magesgate.com", Version: "v1alpha1", Kind: "Host"}
	nodeApprovalKind = schema.GroupVersionKind{Group: "k4all.cloister.magesgate.com", Version: "v1alpha1", Kind: "NodeApproval"}
	// k4allRelease: the name of a release goes into an address, and it
	// comes from the annotation of a node.
	k4allRelease = regexp.MustCompile(`\Av[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?\z`)
)

// cloisterHost is what counts here of a Host of Cloister.
type cloisterHost struct {
	Spec struct {
		Approved bool `json:"approved"`
	} `json:"spec"`
	Status struct {
		Start       string `json:"start"`
		StartedFrom string `json:"startedFrom"`
		ClaimedBy   *struct {
			Cluster string `json:"cluster"`
		} `json:"claimedBy"`
		K4all *struct {
			Approval string      `json:"approval"`
			Step     string      `json:"step"`
			NodeName string      `json:"nodeName"`
			Since    metav1.Time `json:"since"`
		} `json:"k4all"`
		Inventory *struct {
			Architecture string `json:"architecture"`
			Disks        []struct {
				ByID    string            `json:"byID"`
				Aliases []string          `json:"aliases"`
				Serial  string            `json:"serial"`
				Size    resource.Quantity `json:"size"`
			} `json:"disks"`
			NICs []struct {
				Name   string `json:"name"`
				MAC    string `json:"mac"`
				Uplink bool   `json:"uplink"`
			} `json:"nics"`
		} `json:"inventory"`
	} `json:"status"`
}

// nodeApproval is a NodeApproval of Cloister.
type nodeApproval struct {
	metav1.ObjectMeta `json:"metadata"`
	Spec              nodeApprovalSpec `json:"spec"`
	Status            struct {
		Phase     string       `json:"phase"`
		Message   string       `json:"message"`
		Progress  int32        `json:"progress"`
		FetchedAt *metav1.Time `json:"fetchedAt"`
	} `json:"status"`
}

type nodeApprovalSpec struct {
	HostName            string                `json:"hostName"`
	Start               string                `json:"start"`
	Disk                nodeApprovalDisk      `json:"disk"`
	Installer           nodeApprovalInstaller `json:"installer"`
	KernelArguments     []string              `json:"kernelArguments,omitempty"`
	KickstartSecretName string                `json:"kickstartSecretName"`
	ExpiresAt           metav1.Time           `json:"expiresAt"`
	AllowNetworkStart   bool                  `json:"allowNetworkStart,omitempty"`
}

type nodeApprovalDisk struct {
	Path   string `json:"path"`
	Serial string `json:"serial,omitempty"`
	Bytes  int64  `json:"bytes"`
}

type nodeApprovalInstaller struct {
	Release    string `json:"release"`
	ListURL    string `json:"listURL"`
	ListSHA256 string `json:"listSHA256"`
}

// begun: the machine has its data, or the approval is over. Cloister lets
// nobody take it back while the machine is installed.
func (a *nodeApproval) begun() bool {
	return a.Status.FetchedAt != nil || a.Status.Phase == approvalInstalled || a.Status.Phase == approvalFailed
}

// nodeApproval reads the approval of a request from the API server. nil when
// there is none, also when Cloister does not have the kind.
func (r *NodeJoinReconciler) nodeApproval(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest) (*nodeApproval, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(nodeApprovalKind)
	err := r.reader().Get(ctx, types.NamespacedName{Namespace: cloisterNamespace, Name: nodeJoinObject(join)}, u)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	a := &nodeApproval{}
	return a, runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, a)
}

// machineTimes: the end of the join, and when the machine must have begun.
// Both follow from the request alone, so a restart changes neither.
func machineTimes(join *k4allv1alpha1.NodeJoinRequest, ttl time.Duration) (expires, begin metav1.Time) {
	expires = metav1.NewTime(join.CreationTimestamp.Add(ttl).UTC().Truncate(time.Second))
	return expires, metav1.NewTime(expires.Add(-nodeJoinInstall))
}

const nothingErased = " Nothing was erased."

// ofTheDisk is nothingErased for a machine. Other requests have no disk.
func ofTheDisk(join *k4allv1alpha1.NodeJoinRequest) string {
	if join.Spec.Machine == nil {
		return ""
	}
	return nothingErased
}

// openMachine makes the token, the approval and the kickstart of a request
// for a machine. Each of them is looked for first: an operator that stopped
// between two of them goes on with the next one.
func (r *NodeJoinReconciler) openMachine(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest, target joinTarget, ttl time.Duration) (time.Duration, error) {
	expires, begin := machineTimes(join, ttl)
	fail := func(message string) (time.Duration, error) {
		return r.close(ctx, join, k4allv1alpha1.NodeJoinFailed, message+nothingErased)
	}
	approval, err := r.nodeApproval(ctx, join)
	if err != nil {
		return 0, err
	}
	token, id, err := r.machineToken(ctx, join)
	if err != nil {
		return 0, err
	}
	if approval != nil {
		kickstarts, err := r.secrets(ctx, cloisterNamespace, join)
		if err != nil {
			return 0, err
		}
		if approval.begun() || (token != "" && len(kickstarts) > 0) {
			// All was made, and only the status of the request was not written.
			return time.Second, r.machineOpened(ctx, join, approval, id, ttl)
		}
	}
	if !r.now().Before(begin.Time) {
		return r.close(ctx, join, k4allv1alpha1.NodeJoinExpired, "The machine could not begin an hour and a half before the end of the request."+
			nothingErased+" Make a new request.")
	}
	host, refusal, err := r.machineForRole(ctx, join)
	if err != nil {
		return 0, err
	} else if refusal != "" {
		return fail(refusal)
	}
	card, kernelCard, refusal := machineCard(join.Spec.Machine.Network, host)
	if refusal != "" {
		return fail(refusal)
	}
	arguments, err := installerNetwork(join.Spec.Machine.Network, kernelCard)
	if err != nil {
		return fail("The machine cannot be installed: " + err.Error() + ".")
	}
	list, message, wait, err := r.machineInstaller(ctx, host.Status.Inventory.Architecture)
	if err != nil {
		return 0, err
	} else if wait {
		join.Status.Phase, join.Status.Message = k4allv1alpha1.NodeJoinPending, message+nothingErased
		return nodeJoinIdle, nil
	} else if message != "" {
		return fail(message)
	}
	certificateKey, wait, requeue, err := r.certificateKey(ctx, join)
	if wait || err != nil {
		return requeue, err
	}

	wanted := nodeApprovalSpec{HostName: join.Spec.Machine.Host, Start: join.Spec.Machine.Start,
		Disk: nodeApprovalDisk{Path: join.Spec.Machine.Disk.Path, Serial: join.Spec.Machine.Disk.Serial,
			Bytes: join.Spec.Machine.Disk.Size.Value()},
		Installer:       nodeApprovalInstaller{Release: list.release, ListURL: list.url, ListSHA256: list.sha256},
		KernelArguments: arguments, KickstartSecretName: nodeJoinObject(join), ExpiresAt: begin,
		AllowNetworkStart: networkStartAllowed(join)}
	if approval != nil && (token == "" || !equality.Semantic.DeepEqual(approval.Spec, wanted)) {
		// Half made, for what is not true any more: from the beginning.
		_, err := r.clean(ctx, join)
		return time.Second, err
	}
	if token == "" {
		if token, id, err = newBootstrapToken(); err != nil {
			return 0, err
		}
	}
	// Before anything is written, the token too.
	kickstart, err := machineKickstart(join.Name, join.Spec.Role, join.Spec.Machine, list.image, card, target, token, certificateKey, expires.Time)
	if err != nil {
		return fail("The machine cannot be installed: " + err.Error() + ".")
	}
	secret := bootstrapTokenSecret(token, expires.Time)
	if err := r.own(join, secret); err != nil {
		return 0, err
	}
	if err := r.Create(ctx, secret); err != nil && !apierrors.IsAlreadyExists(err) {
		return 0, fmt.Errorf("create the bootstrap token: %w", err)
	}
	if approval == nil {
		if approval, err = r.createApproval(ctx, join, wanted); err != nil {
			return 0, err
		}
	}
	// Last: without its kickstart Cloister gives the machine nothing.
	if err := r.createKickstart(ctx, join, approval, kickstart); err != nil {
		return 0, err
	}
	return time.Second, r.machineOpened(ctx, join, approval, id, ttl)
}

func (r *NodeJoinReconciler) machineOpened(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest, a *nodeApproval, tokenID string, ttl time.Duration) error {
	host := &unstructured.Unstructured{}
	host.SetGroupVersionKind(cloisterHostKind)
	err := r.reader().Get(ctx, types.NamespacedName{Namespace: cloisterNamespace, Name: a.Spec.HostName}, host)
	if client.IgnoreNotFound(err) != nil && !meta.IsNoMatchError(err) {
		return err
	}
	of := func(field string) string {
		value, _, _ := unstructured.NestedString(host.Object, "status", "inventory", field)
		return value
	}
	expires, begin := machineTimes(join, ttl)
	join.Status = k4allv1alpha1.NodeJoinRequestStatus{Phase: k4allv1alpha1.NodeJoinReady, ExpiresAt: &expires, TokenID: tokenID,
		Message: "Waits for Cloister to look at the approval of the machine " + a.Spec.HostName + ".",
		Machine: &k4allv1alpha1.NodeJoinHostStatus{Approval: a.Name, Release: a.Spec.Installer.Release, SerialNumber: of("serialNumber"),
			Manufacturer: of("manufacturer"), Product: of("product"), BeginBefore: &begin}}
	r.showApproval(join, a)
	return nil
}

// machineToken is the token that the request has already.
func (r *NodeJoinReconciler) machineToken(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest) (token, id string, err error) {
	secrets, err := r.secrets(ctx, kubeSystemNamespace, join)
	if err != nil || len(secrets) == 0 {
		return "", "", err
	}
	id = string(secrets[0].Data["token-id"])
	return id + "." + string(secrets[0].Data["token-secret"]), id, nil
}

func (r *NodeJoinReconciler) createApproval(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest, spec nodeApprovalSpec) (*nodeApproval, error) {
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&spec)
	if err != nil {
		return nil, err
	}
	u := &unstructured.Unstructured{Object: map[string]any{"spec": content}}
	u.SetGroupVersionKind(nodeApprovalKind)
	u.SetNamespace(cloisterNamespace)
	u.SetName(nodeJoinObject(join))
	if err := r.own(join, u); err != nil {
		return nil, err
	}
	if err := r.Create(ctx, u); err != nil {
		return nil, fmt.Errorf("create the approval of the machine: %w", err)
	}
	return &nodeApproval{ObjectMeta: metav1.ObjectMeta{Name: u.GetName(), UID: u.GetUID(), CreationTimestamp: u.GetCreationTimestamp()},
		Spec: spec}, nil
}

// createKickstart writes the Secret of the approval. It goes with the
// approval, also without the operator.
func (r *NodeJoinReconciler) createKickstart(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest, a *nodeApproval, kickstart []byte) error {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: cloisterNamespace, Name: a.Spec.KickstartSecretName},
		Data: map[string][]byte{kickstartKey: kickstart}}
	if err := r.own(join, secret); err != nil {
		return err
	}
	secret.OwnerReferences = []metav1.OwnerReference{{APIVersion: nodeApprovalKind.GroupVersion().String(), Kind: nodeApprovalKind.Kind,
		Name: a.Name, UID: a.UID}}
	if err := r.Create(ctx, secret); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create the Secret with the kickstart: %w", err)
	}
	return nil
}

// machineHost reads the machine of a request. A refusal says why it cannot be
// installed for this request, in words for a person; it is final.
func (r *NodeJoinReconciler) machineHost(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest) (host *cloisterHost, refusal string, err error) {
	m := join.Spec.Machine
	if m == nil {
		return nil, "The request names no machine.", nil
	}
	if message := checkAnswers(&k4allv1alpha1.NodeProfile{Name: m.Name, Disk: m.Disk.Path, Network: m.Network, User: m.User}); message != "" {
		return nil, message + ".", nil
	}
	if refusal, err = r.nameTaken(ctx, m.Name); refusal != "" || err != nil {
		return nil, refusal, err
	}
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(cloisterHostKind)
	err = r.reader().Get(ctx, types.NamespacedName{Namespace: cloisterNamespace, Name: m.Host}, u)
	switch {
	case meta.IsNoMatchError(err):
		return nil, "This cluster has no Cloister, which keeps the machines that wait: turn on its boot server.", nil
	case apierrors.IsNotFound(err):
		return nil, fmt.Sprintf("Cloister has no machine %s (any more).", m.Host), nil
	case err != nil:
		return nil, "", err
	}
	host = &cloisterHost{}
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(u.Object, host); err != nil {
		return nil, "", fmt.Errorf("read the Host %s: %w", m.Host, err)
	}
	approvals := &unstructured.UnstructuredList{}
	approvals.SetGroupVersionKind(nodeApprovalKind)
	err = r.reader().List(ctx, approvals, client.InNamespace(cloisterNamespace))
	if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
		return nil, "The Cloister of this cluster is too old to give a machine to the cluster itself: update Cloister.", nil
	} else if err != nil {
		return nil, "", err
	}
	if refusal, err = r.machineTaken(ctx, join, host, approvals.Items); refusal != "" || err != nil {
		return nil, refusal, err
	}
	switch {
	case host.Status.Start == "":
		return nil, fmt.Sprintf("Cloister does not say which start of the machine %s this is: it started before Cloister was updated. "+
			"Start it again from its boot media, look at it, and make a new request.", m.Host), nil
	case host.Status.Start != m.Start:
		return nil, fmt.Sprintf("The machine %s started again since this request was written, so it can have other disks. "+
			"Look at it and make a new request.", m.Host), nil
	case host.Status.StartedFrom == "":
		return nil, fmt.Sprintf("Cloister does not say how the machine %s started. Update Cloister, start the machine again from its boot media, "+
			"look at it, and make a new request.", m.Host), nil
	case host.Status.StartedFrom != startedFromMedia && !networkStartAllowed(join):
		how := "over the network"
		if host.Status.StartedFrom == "Baseboard" {
			how = "through its baseboard controller, which fetched the boot media over the network"
		}
		if join.Spec.Role == k4allv1alpha1.NodeJoinControl {
			return nil, fmt.Sprintf("The machine %s started %s. Nobody can tell whether somebody on the way changed what it runs, and a control plane "+
				"gets the certificates of this cluster. So it is taken only when it started from a boot media that you downloaded and wrote yourself, "+
				"also when the request allows a start from the network. Start it from one and make a new request, or make it a worker.", m.Host, how), nil
		}
		return nil, fmt.Sprintf("The machine %s started %s. Nobody can tell whether somebody on the way changed what it runs, and it would get the "+
			"join data of this cluster. Start it from a boot media that you downloaded and wrote yourself. If you trust that network, make a new "+
			"request, and allow a start from the network in it.", m.Host, how), nil
	case host.Status.Inventory == nil:
		return nil, fmt.Sprintf("The machine %s has not told Cloister its hardware.", m.Host), nil
	}
	return host, machineDisk(m, host), nil
}

const (
	// startedFromMedia is the status.startedFrom of a machine that started
	// from an ISO that somebody downloaded.
	startedFromMedia = "Media"
	diskByPath       = "/dev/disk/by-path/"
)

// machineDisk: the disk of the request is in the inventory, with the serial
// number and the size of the request, and by a name that leads to no other.
func machineDisk(m *k4allv1alpha1.NodeJoinHost, host *cloisterHost) string {
	for i, d := range host.Status.Inventory.Disks {
		if d.ByID != m.Disk.Path && !slices.Contains(d.Aliases, m.Disk.Path) {
			continue
		}
		if d.Serial != m.Disk.Serial {
			return fmt.Sprintf("The disk %s has the serial number %q and not %q: it is not the disk of the request.", m.Disk.Path, d.Serial, m.Disk.Serial)
		}
		if d.Size.Cmp(m.Disk.Size) != 0 {
			return fmt.Sprintf("The disk %s has the size %s and not %s: it is not the disk of the request.", m.Disk.Path, d.Size.String(), m.Disk.Size.String())
		}
		if strings.HasPrefix(m.Disk.Path, diskByPath) {
			return ""
		}
		for j, other := range host.Status.Inventory.Disks {
			if i == j || other.Serial != d.Serial || other.Size.Cmp(d.Size) != 0 {
				continue
			}
			// udev makes the names under by-id of the model and the serial
			// number, and lets the one name lead to one of the two disks.
			name := "The machine has none for it"
			if at := slices.IndexFunc(d.Aliases, func(a string) bool { return strings.HasPrefix(a, diskByPath) }); at >= 0 {
				name = "For this one it is " + d.Aliases[at]
			}
			return fmt.Sprintf("Another disk of the machine has the same serial number and size as %s, so that name can lead to either of them after "+
				"the next start. Name the disk by its place, under /dev/disk/by-path. %s.", m.Disk.Path, name)
		}
		return ""
	}
	return fmt.Sprintf("The machine %s has no disk %s.", m.Host, m.Disk.Path)
}

// machineTaken: a machine has one destination, and one request.
func (r *NodeJoinReconciler) machineTaken(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest, host *cloisterHost, approvals []unstructured.Unstructured) (string, error) {
	name := join.Spec.Machine.Host
	switch {
	case host.Status.ClaimedBy != nil:
		return fmt.Sprintf("The machine %s belongs to the hosted cluster %s.", name, host.Status.ClaimedBy.Cluster), nil
	case host.Spec.Approved:
		return fmt.Sprintf("The machine %s is approved for hosted clusters. Take that approval back in Cloister first.", name), nil
	}
	if k := host.Status.K4all; k != nil && k.Approval != nodeJoinObject(join) && k.Step != approvalFailed {
		return fmt.Sprintf("The machine %s is taken already: it becomes a node of this cluster, or is one (NodeApproval %s).", name, k.Approval), nil
	}
	for i := range approvals {
		a := &nodeApproval{}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(approvals[i].Object, a); err != nil {
			return "", fmt.Errorf("read the NodeApproval %s: %w", approvals[i].GetName(), err)
		}
		if a.Spec.Start != host.Status.Start {
			// For another start of the machine: Cloister gives nothing for it.
			// What it gave before is in the Host, which was looked at above. So
			// the approval of a node that is gone, which stays as long as its
			// request, holds nothing.
			continue
		}
		if a.Spec.HostName == name && a.Name != nodeJoinObject(join) && a.Status.Phase != approvalFailed {
			return fmt.Sprintf("The machine %s is taken already, by the NodeApproval %s.", name, a.Name), nil
		}
	}
	joins := &k4allv1alpha1.NodeJoinRequestList{}
	if err := r.reader().List(ctx, joins); err != nil {
		return "", err
	}
	for i := range joins.Items {
		other := &joins.Items[i]
		if other.UID == join.UID || other.Spec.Machine == nil || other.Spec.Machine.Host != name || joinClosed(other) {
			continue
		}
		first := other.CreationTimestamp.Before(&join.CreationTimestamp) ||
			(other.CreationTimestamp.Equal(&join.CreationTimestamp) && other.Name < join.Name)
		if first || other.Status.Machine != nil {
			return fmt.Sprintf("The request %s is for the machine %s too, and was there first.", other.Name, name), nil
		}
	}
	return "", nil
}

// machineCard is the network card of the kickstart, and its name for the
// kernel of the installer. A card that the request names must be in the
// machine. A fixed address without one is for the card that reached Cloister.
func machineCard(n *k4allv1alpha1.NodeProfileNetwork, host *cloisterHost) (card, name, refusal string) {
	const withLink = "link" // the first card with a link
	if n == nil || (n.Interface == "" && n.Address == "") {
		return withLink, "", ""
	}
	cards := make([]string, 0, len(host.Status.Inventory.NICs))
	for _, nic := range host.Status.Inventory.NICs {
		if n.Interface == "" && nic.Uplink {
			return nic.MAC, nic.Name, ""
		}
		if n.Interface != "" && (n.Interface == nic.Name || strings.EqualFold(n.Interface, nic.MAC)) {
			return n.Interface, nic.Name, ""
		}
		cards = append(cards, nic.Name+" ("+nic.MAC+")")
	}
	if n.Interface == "" {
		return "", "", "Cloister does not say through which network card it reached the machine: choose the card that gets the address."
	}
	return "", "", fmt.Sprintf("The machine has no network card %s. It has: %s.", n.Interface, strings.Join(cards, ", "))
}

// machineInstaller is the installer of the release that the nodes run. A
// message means that there is none: for good, or (wait) not yet.
func (r *NodeJoinReconciler) machineInstaller(ctx context.Context, architecture string) (list *installerList, message string, wait bool, err error) {
	release, message, wait, err := r.newNodeRelease(ctx)
	if err != nil || message != "" {
		return nil, message, wait, err
	}
	if !k4allRelease.MatchString(release) {
		return nil, "The nodes do not name a release of k4all in the annotation " + k4allv1alpha1.NodeReleaseAnnotation + ".", false, nil
	}
	lists := r.Installers
	if lists == nil {
		lists = &InstallerLists{Egress: hooks.DownloadSource(r.Client)}
	}
	list, err = lists.get(ctx, release)
	switch {
	case errors.Is(err, errNoInstaller):
		return nil, fmt.Sprintf("The installer of this cluster's release is not known: %s. Use an ISO of k4all for this machine.",
			strings.TrimPrefix(err.Error(), errNoInstaller.Error()+": ")), false, nil
	case err != nil:
		return nil, fmt.Sprintf("The operator cannot read which files the installer of k4all %s has: %v. Its proxy is that of the ClusterConfig, or "+
			"without one that of its own Deployment, which also has its CA certificates. It tries again every minute.", release, err), true, nil
	case !list.has(architecture):
		return nil, fmt.Sprintf("k4all %s has no installer for the architecture of the machine (%q).", list.release, architecture), false, nil
	}
	return list, "", false, nil
}

// showApproval copies what Cloister says into the status of the request.
func (r *NodeJoinReconciler) showApproval(join *k4allv1alpha1.NodeJoinRequest, a *nodeApproval) {
	m := join.Status.Machine
	m.Phase, m.Message, m.Progress = a.Status.Phase, a.Status.Message, a.Status.Progress
	if a.Status.FetchedAt != nil {
		m.FetchedAt = a.Status.FetchedAt
	}
	if m.Phase == approvalInstalled && m.InstalledAt == nil {
		now := metav1.NewTime(r.now())
		m.InstalledAt = &now
	}
}

// wrongMachine: the token of a request for a machine is in the kickstart
// alone, which Cloister gives to that machine once. So a node with the token
// is that machine, but for these two.
func wrongMachine(join *k4allv1alpha1.NodeJoinRequest, a *nodeApproval, node string) string {
	why := ""
	switch {
	case join.Spec.Machine.Name != "" && node != join.Spec.Machine.Name:
		why = "the machine of the request was to be " + join.Spec.Machine.Name
	case (a == nil || a.Status.FetchedAt == nil) && (join.Status.Machine == nil || join.Status.Machine.FetchedAt == nil):
		why = "the machine of the request did not have them yet"
	default:
		return ""
	}
	more := ""
	if join.Spec.Role == k4allv1alpha1.NodeJoinControl {
		more = " The same data open the certificates of the cluster: whoever has those keeps control of it, also when the node is gone."
	}
	return fmt.Sprintf("The node %s used the join data of this request, and %s. So somebody else had them: take that machine off the network "+
		"and delete its Node. Its certificate of the cluster stays valid.%s", node, why, more)
}

// followMachine looks how far the machine of an open request is, while no
// node has used its token.
func (r *NodeJoinReconciler) followMachine(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest, approval *nodeApproval) (time.Duration, error) {
	m := join.Status.Machine
	begin := metav1.NewTime(join.Status.ExpiresAt.Add(-nodeJoinInstall))
	untouched := m.FetchedAt == nil
	end := func(phase, message string) (time.Duration, error) {
		if untouched {
			message += nothingErased
		}
		return r.close(ctx, join, phase, message+" Make a new request.")
	}
	switch {
	case untouched && !r.now().Before(begin.Time):
		return end(k4allv1alpha1.NodeJoinExpired, "The machine did not begin until "+begin.UTC().Format(time.RFC3339)+", an hour and a half before the end of the join.")
	case !r.now().Before(join.Status.ExpiresAt.Time):
		return end(k4allv1alpha1.NodeJoinExpired, "The machine got its data, and no node joined in time. Look at the screen of the machine.")
	case m.Phase == approvalFailed:
		return end(k4allv1alpha1.NodeJoinFailed, "The installation failed: "+said(m.Message)+" The join data are not valid any more.")
	case approval == nil && !untouched:
		return end(k4allv1alpha1.NodeJoinFailed, "The approval of the machine in Cloister is gone, so nobody can tell how far it is. Look at its screen.")
	}
	tokens, err := r.secrets(ctx, kubeSystemNamespace, join)
	if err != nil {
		return 0, err
	}
	if len(tokens) == 0 {
		return end(k4allv1alpha1.NodeJoinFailed, "The token of this join was deleted before the node used it, so the machine cannot join.")
	}
	if untouched && approval != nil && join.Spec.Role == k4allv1alpha1.NodeJoinControl {
		if lost, err := r.controlPlaneLost(ctx, join); err != nil {
			return 0, err
		} else if lost != "" {
			// Only the approval as it was read: a machine that began in this
			// moment keeps its join data.
			if left, err := r.takeBack(ctx, approval); err != nil || left {
				return nodeJoinPoll, err
			}
			return end(k4allv1alpha1.NodeJoinFailed, "The cluster cannot take the machine as a control plane any more. "+lost)
		}
	}
	if approval == nil || m.Phase == approvalRefused {
		// Cloister looks again until the end. What cannot get better ends now.
		_, refusal, err := r.machineHost(ctx, join)
		switch {
		case err != nil:
			return 0, err
		case refusal != "":
			return end(k4allv1alpha1.NodeJoinFailed, refusal)
		case approval == nil:
			return end(k4allv1alpha1.NodeJoinFailed, "The approval of the machine in Cloister was deleted.")
		}
	}

	host := join.Spec.Machine.Host
	switch m.Phase {
	case "":
		join.Status.Message = "Waits for Cloister to look at the approval of the machine " + host + "."
		if r.now().Sub(approval.CreationTimestamp.Time) > nodeJoinUnanswered {
			join.Status.Message = "Cloister does not answer: look at its pods (kubectl -n " + cloisterNamespace + " get pods). Nothing happens to the machine " + host + " until then."
		}
	case approvalRefused:
		join.Status.Message = "Cloister does not give the machine " + host + " yet: " + said(m.Message) + " It looks again until " + begin.UTC().Format(time.RFC3339) + "."
	case approvalInstalled:
		join.Status.Message = "The disk is written. Waits for the node, which starts from it and joins by itself."
		if r.now().Sub(m.InstalledAt.Time) > nodeJoinFirstBoot {
			join.Status.Message = fmt.Sprintf("The disk was written at %s, and no node has asked to join since. Look at the screen of the machine %s: does it start "+
				"from the disk %s? Its login prompt says why it cannot join, and so do k4all-upgrade status and journalctl -u k4all-join on it.",
				m.InstalledAt.UTC().Format(time.RFC3339), host, join.Spec.Machine.Disk.Path)
		}
	default:
		join.Status.Message = said(m.Message)
		if m.FetchedAt != nil {
			join.Status.Message = fmt.Sprintf("The machine is being installed (%d %%). %s", m.Progress, said(m.Message))
		}
	}
	return nodeJoinMachinePoll, nil
}

// said is a sentence of Cloister, with an end.
func said(message string) string {
	message = strings.TrimSpace(message)
	if message == "" || strings.HasSuffix(message, ".") {
		return message
	}
	return message + "."
}

// machineApproval reads the approval of an open request into its status, and
// deletes the kickstart as soon as the machine has it, or never will.
func (r *NodeJoinReconciler) machineApproval(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest) (*nodeApproval, error) {
	if join.Status.Machine == nil {
		join.Status.Machine = &k4allv1alpha1.NodeJoinHostStatus{Approval: nodeJoinObject(join)}
	}
	approval, err := r.nodeApproval(ctx, join)
	if err != nil || approval == nil {
		return nil, err
	}
	r.showApproval(join, approval)
	if approval.begun() {
		return approval, r.deleteSecrets(ctx, cloisterNamespace, join)
	}
	return approval, nil
}

// revokeApproval takes back an approval whose machine has nothing yet. left:
// the approval changed in this moment, and is to be looked at again. One that
// has begun stays: it says what became of the machine, and goes with the
// request.
func (r *NodeJoinReconciler) revokeApproval(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest) (left bool, err error) {
	approval, err := r.nodeApproval(ctx, join)
	if err != nil || approval == nil || approval.begun() || !approval.DeletionTimestamp.IsZero() {
		return false, err
	}
	return r.takeBack(ctx, approval)
}

// takeBack deletes an approval as it was read. left: it changed since.
func (r *NodeJoinReconciler) takeBack(ctx context.Context, approval *nodeApproval) (left bool, err error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(nodeApprovalKind)
	u.SetNamespace(cloisterNamespace)
	u.SetName(approval.Name)
	err = r.Delete(ctx, u, client.Preconditions{UID: &approval.UID, ResourceVersion: &approval.ResourceVersion})
	if apierrors.IsConflict(err) || apierrors.IsForbidden(err) || apierrors.IsInvalid(err) {
		return true, nil
	}
	return false, client.IgnoreNotFound(err)
}

// tellNodeReady tells Cloister that the machine runs a Ready node.
func (r *NodeJoinReconciler) tellNodeReady(ctx context.Context, join *k4allv1alpha1.NodeJoinRequest) error {
	u := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"conditions": []any{map[string]any{
		"type": "NodeReady", "status": "True", "reason": "NodeReady", "message": join.Status.NodeName,
		"lastTransitionTime": r.now().UTC().Format(time.RFC3339)}}}}}
	u.SetGroupVersionKind(nodeApprovalKind)
	u.SetNamespace(cloisterNamespace)
	u.SetName(nodeJoinObject(join))
	err := r.Status().Apply(ctx, client.ApplyConfigurationFromUnstructured(u), client.FieldOwner(nodeApprovalOwner), client.ForceOwnership)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil // nobody is there to be told
	}
	return err
}
