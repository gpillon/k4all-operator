package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The probe of an NFS class goes through the class: the driver's node plugin
// mounts with its own nfs-utils, which behaves differently from the host's,
// so a privileged pod with its own mount would test the wrong thing. It runs
// when an entry is added or changed in how its volumes are made or mounted
// (nfsProbeHash), and when the ClusterConfig annotation
// k4all.magesgate.com/nfs-probe names the entry. One probe per class at a
// time; a change during a probe starts it again. Its steps, one Sync after
// the other:
//  1. a TCP connect to <server>:2049 from the operator: no volume is made
//     against a server that does not answer (failed CreateVolume calls leave
//     hard mounts in the controller);
//  2. csi-driver-nfs running: its controller available, a node plugin Ready;
//  3. a 1Mi RWX claim of the class in csi-nfs, bound within a minute;
//  4. pod 1, on a node whose csi-nfs-node is Ready, root without privileges
//     but CHOWN: creates a file, chowns it to 4242:4243, stats it;
//  5. pod 2, on a second such node once pod 1 ended, root without any
//     capability: stats the file and removes it (on a single node, pod 1
//     removes it);
//  6. the claim deleted (its volume set to Delete first when the class
//     retains them), so the driver removes the folder as for any volume.
//
// The pods report through their termination message, so the operator reads
// no logs. Their image is the operator's tools image.
const (
	nfsProbePort   = "2049"
	nfsDialTimeout = 3 * time.Second
	probeRecheck   = 5 * time.Second
	driverTimeout  = 10 * time.Minute
	// claimTimeout is longer than the driver's own timeout of a mount in
	// CreateVolume (110 s, csi-driver-nfs v4.13.6): before it, a server
	// that takes the connection but never answers the mount has no
	// ProvisioningFailed event to show yet.
	claimTimeout    = 150 * time.Second
	probePodTimeout = 5 * time.Minute

	// probePrefix names the probe's claim (probePrefix + entry) and pods
	// (claim + "-1", "-2").
	probePrefix = "k4all-nfs-probe-"
	// probeKeyPrefix is the state key of an entry's probe record.
	probeKeyPrefix = "probe."

	// The owner the probe gives its file, and the ones that mean nobody.
	probeOwner = "4242:4243"

	// The driver's controller and node plugin, as the chart names them.
	nfsControllerDeployment = "csi-nfs-controller"
	nfsNodeAppLabel         = "csi-nfs-node"
)

// The steps of a running probe.
const (
	stepDriver  = "driver"
	stepClaim   = "claim"
	stepFirst   = "first"
	stepSecond  = "second"
	stepCleanup = "cleanup"
)

// stepWords says what a running probe waits for, in its status message.
var stepWords = map[string]string{
	stepDriver: "waiting for csi-driver-nfs to run",
	stepClaim:  "waiting for the probe's volume",
	stepFirst:  "waiting for the probe pod on the first node",
	stepSecond: "waiting for the probe pod on the second node",
}

// probeRecord is the state of an entry's probe, kept in the hook's state.
type probeRecord struct {
	// Hash is the nfsProbeHash of the entry the probe runs or ran for.
	Hash string `json:"hash"`
	// Step is where a running probe is; empty once it is over.
	Step string `json:"step,omitempty"`
	// Started is when the probe started, Since when its step did.
	Started time.Time `json:"started"`
	Since   time.Time `json:"since"`
	// Nodes are the nodes of the pods, in order.
	Nodes []string `json:"nodes,omitempty"`
	// First is pod 1's report, while pod 2 runs.
	First *probeOutput `json:"first,omitempty"`
	// Result is the outcome, once known (the cleanup may still run).
	Result *probeResult `json:"result,omitempty"`
}

// measuring tells whether the probe runs and has no result yet.
func (r *probeRecord) measuring() bool {
	return r != nil && r.Step != "" && r.Step != stepCleanup
}

// probeResult is a probe's outcome (NFSProbeStatus).
type probeResult struct {
	Reachable  bool      `json:"reachable"`
	Owners     string    `json:"owners,omitempty"`
	LabeledNFS bool      `json:"labeledNFS,omitempty"`
	At         time.Time `json:"at"`
	Message    string    `json:"message,omitempty"`
}

// probeOutput is what a probe pod reports: each step "ok" or its error; the
// owner and the SELinux context of the file as stat prints them.
type probeOutput struct {
	Node    string `json:"node,omitempty"`
	Create  string `json:"create,omitempty"`
	Chown   string `json:"chown,omitempty"`
	Owner   string `json:"owner,omitempty"`
	Context string `json:"context,omitempty"`
	Remove  string `json:"remove,omitempty"`
	// Fault is why the pod gave no report (it did not run its script).
	Fault string `json:"fault,omitempty"`
}

// probeScript is what a probe pod runs. With K4ALL_PROBE_CREATE=1 it creates
// the file and chowns it; with K4ALL_PROBE_REMOVE=1 it removes it. It always
// stats it. One "key=value" line per step goes to the termination message.
const probeScript = `f=/probe/k4all-nfs-probe
{
if [ "$K4ALL_PROBE_CREATE" = 1 ]; then
  if e=$(touch "$f" 2>&1); then echo create=ok; else echo "create=$e"; fi
  if e=$(chown ` + probeOwner + ` "$f" 2>&1); then echo chown=ok; else echo "chown=$e"; fi
fi
echo "owner=$(stat -c %u:%g "$f" 2>&1)"
echo "context=$(stat -c %C "$f" 2>/dev/null)"
if [ "$K4ALL_PROBE_REMOVE" = 1 ]; then
  if e=$(rm -f "$f" 2>&1); then echo remove=ok; else echo "remove=$e"; fi
fi
} 2>&1 | cut -c1-400 > /dev/termination-log
`

// parseProbeOutput reads a probe pod's termination message.
func parseProbeOutput(message string) probeOutput {
	var out probeOutput
	for _, line := range strings.Split(message, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch key {
		case "create":
			out.Create = value
		case "chown":
			out.Chown = value
		case "owner":
			out.Owner = value
		case "context":
			out.Context = value
		case "remove":
			out.Remove = value
		}
	}
	return out
}

// ownerPattern is an owner as stat -c %u:%g prints it.
var ownerPattern = regexp.MustCompile(`^[0-9]+:[0-9]+$`)

// nobodyUID tells whether an owner "uid:gid" is nobody's (99 on older
// systems, 65534).
func nobodyUID(owner string) bool {
	uid, _, _ := strings.Cut(owner, ":")
	return uid == "65534" || uid == "99"
}

// selinuxType is the type of an SELinux context ("user:role:type:level");
// empty when label is none (a node without SELinux prints "?").
func selinuxType(label string) string {
	parts := strings.Split(label, ":")
	if len(parts) < 4 {
		return ""
	}
	return parts[2]
}

// probeOutcome is the result of the reports of pod 1 (first) and pod 2
// (second; nil on a single node):
//   - numeric: the chown worked, and 4242:4243 reads back on every node;
//   - names: the chown fails with EINVAL, or the owner reads back as nobody:
//     the server maps NFSv4 owners to names and refuses numeric ones;
//   - squashed: the chown fails with EPERM and the file belongs to 65534
//     (root_squash);
//   - broken: anything else, with the step and the error.
//
// labeledNFS: a context that is not nfs_t, on either node: the server
// exports SELinux labels.
func probeOutcome(first probeOutput, second *probeOutput) (owners string, labeled bool, message string) {
	reports := []probeOutput{first}
	if second != nil {
		reports = append(reports, *second)
	}
	var notes []string
	for _, r := range reports {
		if t := selinuxType(r.Context); t != "" && t != "nfs_t" {
			labeled = true
			notes = append(notes, fmt.Sprintf("the server exports SELinux labels (%s on %s): volumes shared by "+
				"several pods break there; use NFS 4.1", r.Context, r.Node))
			break
		}
	}
	// On a labeled export CRI-O relabels the volume for each pod: the second
	// pod may not even read the file. The owners are then pod 1's.
	if labeled && second != nil && !ownerPattern.MatchString(second.Owner) && second.Fault == "" {
		notes = append(notes, fmt.Sprintf("the probe pod on %s could not read the file: %s", second.Node, second.Owner))
		reports = reports[:1]
		second = nil
	}
	last := reports[len(reports)-1]
	if last.Remove != "" && last.Remove != "ok" {
		notes = append(notes, fmt.Sprintf("the probe could not remove its file on %s: %s", last.Node, last.Remove))
	}
	result := func(owners, message string) (string, bool, string) {
		parts := make([]string, 0, 1+len(notes))
		for _, part := range append([]string{message}, notes...) {
			if part != "" {
				parts = append(parts, part)
			}
		}
		return owners, labeled, strings.Join(parts, "; ")
	}
	for _, r := range reports {
		if r.Fault != "" {
			return result(k4allv1alpha1.NFSOwnersBroken, r.Fault)
		}
	}
	switch {
	case first.Create != "ok":
		return result(k4allv1alpha1.NFSOwnersBroken,
			fmt.Sprintf("the probe pod on %s could not create a file: %s", first.Node, first.Create))
	case first.Chown == "ok":
		for _, r := range reports {
			switch {
			case r.Owner == probeOwner:
				continue
			case nobodyUID(r.Owner):
				return result(k4allv1alpha1.NFSOwnersNames, fmt.Sprintf("the owner %s reads back as %s on %s: "+
					"the server maps NFSv4 owners to names", probeOwner, r.Owner, r.Node))
			case ownerPattern.MatchString(r.Owner):
				return result(k4allv1alpha1.NFSOwnersBroken,
					fmt.Sprintf("the owner %s reads back as %s on %s", probeOwner, r.Owner, r.Node))
			default:
				return result(k4allv1alpha1.NFSOwnersBroken,
					fmt.Sprintf("the probe pod on %s could not read the file: %s", r.Node, r.Owner))
			}
		}
		return result(k4allv1alpha1.NFSOwnersNumeric, "")
	case strings.Contains(first.Chown, "Invalid argument"):
		return result(k4allv1alpha1.NFSOwnersNames, fmt.Sprintf("chown to %s: Invalid argument: the server maps "+
			"NFSv4 owners to names, and refuses numeric ones", probeOwner))
	case strings.Contains(first.Chown, "Operation not permitted") && nobodyUID(first.Owner):
		return result(k4allv1alpha1.NFSOwnersSquashed, fmt.Sprintf("root is squashed: chown to %s is not "+
			"permitted, and the file belongs to %s: apps running as root cannot chown", probeOwner, first.Owner))
	default:
		return result(k4allv1alpha1.NFSOwnersBroken, fmt.Sprintf("chown to %s on %s: %s (the file belongs to %s)",
			probeOwner, first.Node, first.Chown, first.Owner))
	}
}

// readProbeRecord is an entry's probe record; nil when it has none.
func readProbeRecord(st *nfsState, entry string) *probeRecord {
	raw, ok := st.data[probeKeyPrefix+entry]
	if !ok {
		return nil
	}
	rec := &probeRecord{}
	if err := json.Unmarshal([]byte(raw), rec); err != nil {
		return nil
	}
	return rec
}

func (h *NFSHook) writeProbeRecord(ctx context.Context, st *nfsState, entry string, rec *probeRecord) error {
	if rec == nil {
		return h.writeState(ctx, st, probeKeyPrefix+entry, nil)
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	value := string(raw)
	if st.data[probeKeyPrefix+entry] == value {
		return nil
	}
	return h.writeState(ctx, st, probeKeyPrefix+entry, &value)
}

// syncProbes starts, moves on and finishes the probes of synced, the
// entries whose class this Sync made; entries are all of the ClusterConfig.
// The records of entries removed go, with their probe. It asks to run again
// soon while a probe runs, and removes the ClusterConfig's nfs-probe
// annotation once the probes it asks for have started.
func (h *NFSHook) syncProbes(ctx context.Context, synced, entries []k4allv1alpha1.NFSClass, st *nfsState) (time.Duration, error) {
	inSpec := map[string]bool{}
	for _, e := range entries {
		inSpec[e.Name] = true
	}
	var gone []string
	for key := range st.data {
		if entry, ok := strings.CutPrefix(key, probeKeyPrefix); ok && !inSpec[entry] {
			gone = append(gone, entry)
		}
	}
	sort.Strings(gone)
	if len(gone) > 0 {
		if err := h.stopProbes(ctx, gone); err != nil {
			return 0, err
		}
		for _, entry := range gone {
			if err := h.writeProbeRecord(ctx, st, entry, nil); err != nil {
				return 0, err
			}
		}
	}

	asked, config, err := h.probesAsked(ctx)
	if err != nil {
		return 0, err
	}
	started := map[string]bool{}
	var after time.Duration
	for _, e := range synced {
		rec, start, write, err := h.syncProbe(ctx, e, readProbeRecord(st, e.Name), asked[e.Name])
		if err != nil {
			return after, err
		}
		started[e.Name] = start
		if !write {
			continue
		}
		if rec.Step != "" || (asked[e.Name] && !start) {
			after = probeRecheck
		}
		if err := h.writeProbeRecord(ctx, st, e.Name, rec); err != nil {
			return after, err
		}
	}
	probed := map[string]bool{}
	for _, e := range synced {
		probed[e.Name] = true
	}
	return after, h.probesStarted(ctx, config, asked, started, probed)
}

// syncProbe moves the probe of e on from its record rec, and starts a new
// one when e changed or asked says so. It returns the record, whether a
// probe runs now for e's settings (started, for the request), and whether
// the record is to be written.
func (h *NFSHook) syncProbe(ctx context.Context, e k4allv1alpha1.NFSClass, rec *probeRecord, asked bool) (
	_ *probeRecord, started, write bool, err error) {
	hash := nfsProbeHash(e)
	// A probe that only cleans up finishes first: a request for a new one,
	// or a change, can then start it in this same Sync.
	if rec != nil && rec.Step == stepCleanup && rec.Hash == hash {
		if rec, err = h.advanceProbe(ctx, e, rec); err != nil {
			return rec, false, false, err
		}
		write = true
	}
	switch {
	case rec != nil && rec.Step != "" && rec.Hash != hash:
		h.log.Info("the class changed during its probe: starting it again", "storageClass", e.Name)
	case rec.measuring():
		rec, err = h.advanceProbe(ctx, e, rec)
		return rec, true, true, err
	case rec != nil && rec.Step == stepCleanup:
		return rec, false, write, nil // still cleaning up
	case rec == nil || rec.Hash != hash || asked:
	default:
		return rec, false, write, nil
	}
	if err := h.stopProbes(ctx, []string{e.Name}); err != nil {
		return rec, false, write, err
	}
	return h.startProbe(ctx, e, hash), true, true, nil
}

// probesAsked reads the ClusterConfig's nfs-probe annotation: the entries it
// names, and the ClusterConfig (nil without the annotation).
func (h *NFSHook) probesAsked(ctx context.Context) (map[string]bool, *k4allv1alpha1.ClusterConfig, error) {
	list := &k4allv1alpha1.ClusterConfigList{}
	if err := h.client.List(ctx, list); err != nil {
		if kindNotServed(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("list ClusterConfigs: %w", err)
	}
	for i := range list.Items {
		value, ok := list.Items[i].Annotations[k4allv1alpha1.NFSProbeAnnotation]
		if !ok {
			continue
		}
		asked := map[string]bool{}
		for _, name := range strings.Split(value, ",") {
			if name = strings.TrimSpace(name); name != "" {
				asked[name] = true
			}
		}
		return asked, &list.Items[i], nil
	}
	return nil, nil, nil
}

// probesStarted removes the nfs-probe annotation once every entry it names
// has its probe started; a name that is not an entry probed (none of that
// name, or skipped) counts as done. The removal holds only if the
// annotation is still the one read: a new request in between stays.
func (h *NFSHook) probesStarted(ctx context.Context, config *k4allv1alpha1.ClusterConfig,
	asked, started, probed map[string]bool) error {
	if config == nil {
		return nil
	}
	for name := range asked {
		if probed[name] && !started[name] {
			return nil
		}
	}
	value := config.Annotations[k4allv1alpha1.NFSProbeAnnotation]
	path := "/metadata/annotations/" + strings.ReplaceAll(strings.ReplaceAll(k4allv1alpha1.NFSProbeAnnotation, "~", "~0"), "/", "~1")
	patch, err := json.Marshal([]map[string]interface{}{
		{"op": "test", "path": path, "value": value},
		{"op": "remove", "path": path},
	})
	if err != nil {
		return err
	}
	if err := h.client.Patch(ctx, config, client.RawPatch(types.JSONPatchType, patch)); err != nil {
		if apierrors.IsInvalid(err) || apierrors.IsConflict(err) {
			return nil // changed in between: read again at the next Sync
		}
		return fmt.Errorf("remove the annotation %s: %w", k4allv1alpha1.NFSProbeAnnotation, err)
	}
	h.log.Info("NFS probes started", "asked", value)
	return nil
}

// startProbe starts the probe of e: the TCP connect, then the wait for the
// driver. An unreachable server ends it there.
func (h *NFSHook) startProbe(ctx context.Context, e k4allv1alpha1.NFSClass, hash string) *probeRecord {
	now := h.now()
	rec := &probeRecord{Hash: hash, Started: now, Since: now}
	dialCtx, cancel := context.WithTimeout(ctx, nfsDialTimeout)
	defer cancel()
	address := net.JoinHostPort(e.Server, nfsProbePort)
	conn, err := h.dial(dialCtx, "tcp", address)
	if err != nil {
		h.log.Info("NFS probe: the server does not answer", "storageClass", e.Name, "address", address, "error", err)
		rec.Result = &probeResult{At: now, Message: fmt.Sprintf("cannot reach %s from the operator: %v", address, err)}
		return rec
	}
	_ = conn.Close()
	h.log.Info("NFS probe started", "storageClass", e.Name, "server", e.Server)
	rec.Step = stepDriver
	return rec
}

// advanceProbe moves a running probe on by what the cluster has now.
func (h *NFSHook) advanceProbe(ctx context.Context, e k4allv1alpha1.NFSClass, rec *probeRecord) (*probeRecord, error) {
	p := probeStep{rec: rec, now: h.now()}
	var err error
	switch rec.Step {
	case stepDriver:
		err = h.advanceDriver(ctx, e, &p)
	case stepClaim:
		err = h.advanceClaim(ctx, e, &p)
	case stepFirst, stepSecond:
		err = h.advancePod(ctx, e, &p)
	}
	if err != nil || p.rec.Step != stepCleanup {
		return p.rec, err
	}
	gone, err := h.cleanupProbe(ctx, e.Name)
	if err != nil {
		return p.rec, err
	}
	if gone {
		p.rec.Step = ""
		h.log.Info("NFS probe done", "storageClass", e.Name, "owners", p.rec.Result.Owners,
			"labeledNFS", p.rec.Result.LabeledNFS, "message", p.rec.Result.Message)
	}
	return p.rec, nil
}

// probeStep is a running probe's record as one Sync moves it on, at now.
type probeStep struct {
	rec *probeRecord
	now time.Time
}

func (p *probeStep) next(step string) {
	p.rec.Step = step
	p.rec.Since = p.now
}

// overdue tells whether the step has run longer than limit.
func (p *probeStep) overdue(limit time.Duration) bool {
	return p.now.Sub(p.rec.Since) > limit
}

// finish records the outcome of the reports, and moves to the cleanup.
func (p *probeStep) finish(first probeOutput, second *probeOutput) {
	owners, labeled, message := probeOutcome(first, second)
	p.rec.Result = &probeResult{Reachable: true, Owners: owners, LabeledNFS: labeled, At: p.now, Message: message}
	p.rec.First = nil
	p.next(stepCleanup)
}

func (p *probeStep) broken(message string) { p.finish(probeOutput{Fault: message}, nil) }

// advanceDriver waits for csi-driver-nfs to run, then makes the claim.
func (h *NFSHook) advanceDriver(ctx context.Context, e k4allv1alpha1.NFSClass, p *probeStep) error {
	why, err := h.driverRuns(ctx)
	if err != nil {
		return err
	}
	if why != "" {
		if p.overdue(driverTimeout) {
			p.broken(fmt.Sprintf("csi-driver-nfs did not run within %s: %s", driverTimeout, why))
		}
		return nil
	}
	if err := h.client.Create(ctx, probeClaim(e, p.rec.Hash)); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create the probe's PersistentVolumeClaim %s/%s%s: %w", nfsNamespace, probePrefix, e.Name, err)
	}
	p.next(stepClaim)
	return nil
}

// advanceClaim waits for the claim to be bound, then starts pod 1.
func (h *NFSHook) advanceClaim(ctx context.Context, e k4allv1alpha1.NFSClass, p *probeStep) error {
	claim := probePrefix + e.Name
	pvc := &corev1.PersistentVolumeClaim{}
	found, err := h.getTyped(ctx, "PersistentVolumeClaim", nfsNamespace, claim, pvc)
	switch {
	case err != nil:
		return err
	case !found:
		// Deleted under the probe (the uninstall guard stops probes).
		h.log.Info("the probe's claim is gone: starting the probe again", "storageClass", e.Name)
		p.rec = h.startProbe(ctx, e, p.rec.Hash)
		return nil
	case pvc.Status.Phase != corev1.ClaimBound:
		if p.overdue(claimTimeout) {
			p.broken(fmt.Sprintf("the volume was not provisioned within %s: %s", claimTimeout,
				h.lastEvent(ctx, "PersistentVolumeClaim", claim, "no event from the provisioner")))
		}
		return nil
	}
	nodes, err := h.probeNodes(ctx)
	if err != nil {
		return err
	}
	if len(nodes) == 0 {
		if p.overdue(probePodTimeout) {
			p.broken("no schedulable node runs csi-nfs-node Ready")
		}
		return nil
	}
	p.rec.Nodes = nodes
	if err := h.createProbePod(ctx, e, 1, nodes[0], len(nodes) == 1); err != nil {
		return err
	}
	p.next(stepFirst)
	return nil
}

// advancePod reads the running pod's report once it ended: pod 1's starts
// pod 2 on the second node, the last one gives the result.
func (h *NFSHook) advancePod(ctx context.Context, e k4allv1alpha1.NFSClass, p *probeStep) error {
	index := 1
	if p.rec.Step == stepSecond {
		index = 2
	}
	node := p.rec.Nodes[index-1]
	out, done, err := h.probePodOutput(ctx, e.Name, index, node)
	switch {
	case errors.Is(err, errProbePodGone):
		h.log.Info("the probe's pod is gone: starting the probe again", "storageClass", e.Name)
		if err := h.stopProbes(ctx, []string{e.Name}); err != nil {
			return err
		}
		p.rec = h.startProbe(ctx, e, p.rec.Hash)
		return nil
	case err != nil:
		return err
	case !done:
		if p.overdue(probePodTimeout) {
			p.broken(fmt.Sprintf("the probe pod on %s did not finish within %s: %s", node, probePodTimeout, out.Fault))
		}
		return nil
	case index == 2:
		p.finish(*p.rec.First, &out)
	case len(p.rec.Nodes) < 2 || out.Fault != "" || out.Create != "ok":
		p.finish(out, nil)
	default:
		p.rec.First = &out
		if err := h.createProbePod(ctx, e, 2, p.rec.Nodes[1], true); err != nil {
			return err
		}
		p.next(stepSecond)
	}
	return nil
}

// driverRuns says what csi-driver-nfs still lacks for a probe: its
// controller available, a node plugin Ready; "" when it runs.
func (h *NFSHook) driverRuns(ctx context.Context) (string, error) {
	deploy, err := getUnstructured(ctx, h.client, "apps/v1", "Deployment", nfsNamespace, nfsControllerDeployment)
	if err != nil {
		return "", err
	}
	if deploy == nil {
		return "no Deployment " + nfsNamespace + "/" + nfsControllerDeployment, nil
	}
	if available, _, _ := unstructured.NestedInt64(deploy.Object, "status", "availableReplicas"); available < 1 {
		return "its controller is not available", nil
	}
	nodes, err := h.probeNodes(ctx)
	if err != nil || len(nodes) > 0 {
		return "", err
	}
	return "no schedulable node runs csi-nfs-node Ready", nil
}

// probeNodes are, sorted, up to two schedulable nodes where csi-nfs-node is
// Ready.
func (h *NFSHook) probeNodes(ctx context.Context) ([]string, error) {
	pods := &corev1.PodList{}
	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion("v1")
	list.SetKind("PodList")
	if err := h.client.List(ctx, list, client.InNamespace(nfsNamespace),
		client.MatchingLabels{"app": nfsNodeAppLabel}); err != nil {
		return nil, fmt.Errorf("list the csi-nfs-node pods: %w", err)
	}
	if err := runtimeFromList(list, pods); err != nil {
		return nil, err
	}
	nodes := &corev1.NodeList{}
	if err := h.client.List(ctx, nodes); err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	schedulable := map[string]bool{}
	for _, n := range nodes.Items {
		schedulable[n.Name] = !n.Spec.Unschedulable
	}
	var ready []string
	for _, p := range pods.Items {
		if p.DeletionTimestamp != nil || !schedulable[p.Spec.NodeName] || !podReady(&p) {
			continue
		}
		ready = append(ready, p.Spec.NodeName)
	}
	sort.Strings(ready)
	if len(ready) > 2 {
		ready = ready[:2]
	}
	return ready, nil
}

func podReady(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// runtimeFromList decodes an unstructured list into a typed one.
func runtimeFromList(list *unstructured.UnstructuredList, into interface{}) error {
	return decodeUnstructured(&unstructured.Unstructured{Object: list.UnstructuredContent()}, into)
}

// getTyped reads an object from the API server into obj; false when it is
// not there.
func (h *NFSHook) getTyped(ctx context.Context, kind, namespace, name string, obj interface{}) (bool, error) {
	u, err := getUnstructured(ctx, h.client, "v1", kind, namespace, name)
	if err != nil || u == nil {
		return false, err
	}
	return true, decodeUnstructured(u, obj)
}

// probeLabels are the labels of the probe's claim and pods.
func probeLabels(entry string) map[string]string {
	return map[string]string{componentLabel: NFSComponent, k4allv1alpha1.NFSProbeLabel: entry}
}

// probeClaim is the probe's volume: 1Mi, RWX, of the class.
func probeClaim(e k4allv1alpha1.NFSClass, hash string) *corev1.PersistentVolumeClaim {
	class := e.Name
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:        probePrefix + e.Name,
			Namespace:   nfsNamespace,
			Labels:      probeLabels(e.Name),
			Annotations: map[string]string{"k4all.magesgate.com/nfs-probe-hash": hash},
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			StorageClassName: &class,
			VolumeMode:       ptr.To(corev1.PersistentVolumeFilesystem),
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Mi")},
			},
		},
	}
}

// probePodName is the name of the probe's pod index (1 or 2).
func probePodName(entry string, index int) string {
	return probePrefix + entry + "-" + strconv.Itoa(index)
}

// probePod is a probe pod on node: root, not privileged, no privilege
// escalation, every capability dropped; pod 1 adds CHOWN and creates the
// file; remove makes the pod remove it.
func probePod(e k4allv1alpha1.NFSClass, index int, node, image string, remove bool) *corev1.Pod {
	caps := &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}
	env := []corev1.EnvVar{}
	if index == 1 {
		caps.Add = []corev1.Capability{"CHOWN"}
		env = append(env, corev1.EnvVar{Name: "K4ALL_PROBE_CREATE", Value: "1"})
	}
	if remove {
		env = append(env, corev1.EnvVar{Name: "K4ALL_PROBE_REMOVE", Value: "1"})
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      probePodName(e.Name, index),
			Namespace: nfsNamespace,
			Labels:    probeLabels(e.Name),
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                 corev1.RestartPolicyNever,
			AutomountServiceAccountToken:  ptr.To(false),
			EnableServiceLinks:            ptr.To(false),
			TerminationGracePeriodSeconds: ptr.To(int64(5)),
			Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchFields: []corev1.NodeSelectorRequirement{{
						Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{node},
					}}}},
				},
			}},
			// As csi-nfs-node, which runs on every node.
			Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			SecurityContext: &corev1.PodSecurityContext{
				RunAsUser:      ptr.To(int64(0)),
				RunAsGroup:     ptr.To(int64(0)),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name:            "probe",
				Image:           image,
				ImagePullPolicy: corev1.PullIfNotPresent,
				Command:         []string{"/bin/sh", "-c", probeScript},
				Env:             env,
				SecurityContext: &corev1.SecurityContext{
					Privileged:               ptr.To(false),
					AllowPrivilegeEscalation: ptr.To(false),
					Capabilities:             caps,
				},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("10m"),
						corev1.ResourceMemory: resource.MustParse("16Mi"),
					},
					Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")},
				},
				VolumeMounts:             []corev1.VolumeMount{{Name: "volume", MountPath: "/probe"}},
				TerminationMessagePolicy: corev1.TerminationMessageReadFile,
			}},
			Volumes: []corev1.Volume{{
				Name: "volume",
				VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: probePrefix + e.Name,
				}},
			}},
		},
	}
}

func (h *NFSHook) createProbePod(ctx context.Context, e k4allv1alpha1.NFSClass, index int, node string, remove bool) error {
	pod := probePod(e, index, node, h.toolsImage, remove)
	if err := h.client.Create(ctx, pod); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create the probe pod %s/%s: %w", nfsNamespace, pod.Name, err)
	}
	return nil
}

// errProbePodGone says a probe pod was deleted under the probe.
var errProbePodGone = errors.New("the probe pod is gone")

// probePodOutput reads a probe pod's report once it ended (done). While it
// runs, Fault says what it waits for.
func (h *NFSHook) probePodOutput(ctx context.Context, entry string, index int, node string) (probeOutput, bool, error) {
	name := probePodName(entry, index)
	pod := &corev1.Pod{}
	found, err := h.getTyped(ctx, "Pod", nfsNamespace, name, pod)
	if err != nil {
		return probeOutput{}, false, err
	}
	if !found {
		return probeOutput{}, false, errProbePodGone
	}
	if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
		why := string(pod.Status.Phase)
		for _, cs := range pod.Status.ContainerStatuses {
			if w := cs.State.Waiting; w != nil {
				why = strings.TrimSpace(w.Reason + " " + w.Message)
			}
		}
		why += " (" + h.lastEvent(ctx, "Pod", name, "no event") + ")"
		return probeOutput{Node: node, Fault: why}, false, nil
	}
	for _, cs := range pod.Status.ContainerStatuses {
		t := cs.State.Terminated
		if t == nil {
			continue
		}
		if strings.TrimSpace(t.Message) == "" {
			return probeOutput{Node: node, Fault: fmt.Sprintf("the probe pod on %s ended (%s, exit code %d) "+
				"with no report", node, t.Reason, t.ExitCode)}, true, nil
		}
		out := parseProbeOutput(t.Message)
		out.Node = node
		return out, true, nil
	}
	return probeOutput{Node: node, Fault: fmt.Sprintf("the probe pod on %s ended %s with no report",
		node, pod.Status.Phase)}, true, nil
}

// lastEvent is the newest event of an object of csi-nfs, "reason: message";
// none when there is no event.
func (h *NFSHook) lastEvent(ctx context.Context, kind, name, none string) string {
	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion("v1")
	list.SetKind("EventList")
	if err := h.client.List(ctx, list, client.InNamespace(nfsNamespace),
		client.MatchingFields{"involvedObject.kind": kind, "involvedObject.name": name}); err != nil {
		h.log.V(1).Info("cannot list the events", "kind", kind, "name", name, "error", err)
		return none
	}
	events := &corev1.EventList{}
	if err := runtimeFromList(list, events); err != nil || len(events.Items) == 0 {
		return none
	}
	when := func(e corev1.Event) time.Time {
		switch {
		case !e.LastTimestamp.IsZero():
			return e.LastTimestamp.Time
		case !e.EventTime.IsZero():
			return e.EventTime.Time
		}
		return e.CreationTimestamp.Time
	}
	sort.SliceStable(events.Items, func(i, j int) bool { return when(events.Items[i]).Before(when(events.Items[j])) })
	// The newest warning says more than the newest event ("Waiting for a
	// volume to be created" comes after every failure).
	e := events.Items[len(events.Items)-1]
	for i := len(events.Items) - 1; i >= 0; i-- {
		if events.Items[i].Type == corev1.EventTypeWarning {
			e = events.Items[i]
			break
		}
	}
	return e.Reason + ": " + e.Message
}

// cleanupProbe deletes the probe's pods and claim, its volume set to Delete
// first; true once they are gone.
func (h *NFSHook) cleanupProbe(ctx context.Context, entry string) (bool, error) {
	if err := h.stopProbes(ctx, []string{entry}); err != nil {
		return false, err
	}
	for _, kind := range []string{"Pod", "PersistentVolumeClaim"} {
		items, err := h.listProbeObjects(ctx, kind, []string{entry})
		if err != nil || len(items) > 0 {
			return false, err
		}
	}
	return true, nil
}

// listProbeObjects lists the probe's pods or claims of the entries (nil:
// every entry).
func (h *NFSHook) listProbeObjects(ctx context.Context, kind string, entries []string) ([]unstructured.Unstructured, error) {
	list := &unstructured.UnstructuredList{}
	list.SetAPIVersion("v1")
	list.SetKind(kind + "List")
	if err := h.client.List(ctx, list, client.InNamespace(nfsNamespace),
		client.HasLabels{k4allv1alpha1.NFSProbeLabel}); err != nil {
		return nil, fmt.Errorf("list the probe's %ss: %w", kind, err)
	}
	if entries == nil {
		return list.Items, nil
	}
	var out []unstructured.Unstructured
	for _, item := range list.Items {
		for _, entry := range entries {
			if item.GetLabels()[k4allv1alpha1.NFSProbeLabel] == entry {
				out = append(out, item)
			}
		}
	}
	return out, nil
}

// stopProbes deletes the probe pods and claims of the entries (nil: every
// entry). A claim's volume is set to Delete first: the driver then removes
// it as any volume, whatever the class's reclaim policy.
func (h *NFSHook) stopProbes(ctx context.Context, entries []string) error {
	pods, err := h.listProbeObjects(ctx, "Pod", entries)
	if err != nil {
		return err
	}
	for i := range pods {
		if pods[i].GetDeletionTimestamp() != nil {
			continue
		}
		if err := h.client.Delete(ctx, &pods[i]); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete the probe pod %s: %w", pods[i].GetName(), err)
		}
	}
	claims, err := h.listProbeObjects(ctx, "PersistentVolumeClaim", entries)
	if err != nil {
		return err
	}
	for i := range claims {
		if volume, _, _ := unstructured.NestedString(claims[i].Object, "spec", "volumeName"); volume != "" {
			pv, err := getUnstructured(ctx, h.client, "v1", "PersistentVolume", "", volume)
			if err != nil {
				return err
			}
			if pv != nil {
				if err := h.probeVolumeToDelete(ctx, pv); err != nil {
					return err
				}
			}
		}
		if claims[i].GetDeletionTimestamp() != nil {
			continue
		}
		if err := h.client.Delete(ctx, &claims[i]); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete the probe's PersistentVolumeClaim %s: %w", claims[i].GetName(), err)
		}
	}
	return nil
}

// isProbeVolume tells whether a PersistentVolume is the probe's: bound to
// a probe claim of csi-nfs.
func isProbeVolume(pv *unstructured.Unstructured) bool {
	ns, _, _ := unstructured.NestedString(pv.Object, "spec", "claimRef", "namespace")
	name, _, _ := unstructured.NestedString(pv.Object, "spec", "claimRef", "name")
	return ns == nfsNamespace && strings.HasPrefix(name, probePrefix)
}

// probeVolumeToDelete sets the probe's volume to Delete, the only change
// k4all makes to a PersistentVolume: a class that retains its volumes would
// otherwise leave the probe's.
func (h *NFSHook) probeVolumeToDelete(ctx context.Context, pv *unstructured.Unstructured) error {
	policy, _, _ := unstructured.NestedString(pv.Object, "spec", "persistentVolumeReclaimPolicy")
	if policy == string(corev1.PersistentVolumeReclaimDelete) {
		return nil
	}
	patch := []byte(`{"spec":{"persistentVolumeReclaimPolicy":"Delete"}}`)
	if err := h.client.Patch(ctx, pv, client.RawPatch(types.MergePatchType, patch)); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("set the probe's PersistentVolume %s to Delete: %w", pv.GetName(), err)
	}
	return nil
}
