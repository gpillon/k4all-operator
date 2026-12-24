package hooks

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/testcrd"
)

// probeCluster is envtest playing csi-driver-nfs and the kubelets around the
// probe: the controller Deployment available, csi-nfs-node Ready on nodes,
// the provisioner binding the claim, the pods ending with a report.
type probeCluster struct {
	t     *testing.T
	c     client.Client
	h     *NFSHook
	clock time.Time
	dials []string
}

func newProbeCluster(t *testing.T, nodes ...string) *probeCluster {
	t.Helper()
	c := nfsEnvtest(t)
	pc := &probeCluster{t: t, c: c, clock: time.Now()}
	pc.h = testNFSHook(c)
	pc.h.now = func() time.Time { return pc.clock }
	pc.h.dial = func(_ context.Context, _, address string) (net.Conn, error) {
		pc.dials = append(pc.dials, address)
		a, b := net.Pipe()
		_ = b.Close()
		return a, nil
	}
	ctx := context.Background()
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: nfsNamespace, Name: nfsControllerDeployment},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "csi-nfs-controller"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "csi-nfs-controller"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "nfs", Image: "nfsplugin"}}},
			},
		},
	}
	if err := c.Create(ctx, deploy); err != nil {
		t.Fatal(err)
	}
	deploy.Status = appsv1.DeploymentStatus{Replicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
	if err := c.Status().Update(ctx, deploy); err != nil {
		t.Fatal(err)
	}
	for _, name := range nodes {
		pc.node(name)
	}
	return pc
}

// node is a node running csi-nfs-node, Ready.
func (pc *probeCluster) node(name string) {
	pc.t.Helper()
	ctx := context.Background()
	if err := pc.c.Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
		pc.t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: nfsNamespace, Name: "csi-nfs-node-" + name,
			Labels: map[string]string{"app": nfsNodeAppLabel}},
		Spec: corev1.PodSpec{NodeName: name, Containers: []corev1.Container{{Name: "nfs", Image: "nfsplugin"}}},
	}
	if err := pc.c.Create(ctx, pod); err != nil {
		pc.t.Fatal(err)
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	if err := pc.c.Status().Update(ctx, pod); err != nil {
		pc.t.Fatal(err)
	}
}

func (pc *probeCluster) sync(config k4allv1alpha1.ClusterConfigSpec) time.Duration {
	pc.t.Helper()
	return syncNFS(pc.t, pc.h, config)
}

// record is the probe record of the test's class.
func (pc *probeCluster) record() *probeRecord {
	pc.t.Helper()
	st, err := pc.h.readState(context.Background())
	if err != nil {
		pc.t.Fatal(err)
	}
	return readProbeRecord(st, testClass)
}

// bind is the provisioner: a volume for the probe's claim, of the class's
// reclaim policy, and the claim bound to it.
func (pc *probeCluster) bind(entry string, reclaim corev1.PersistentVolumeReclaimPolicy) {
	pc.t.Helper()
	ctx := context.Background()
	claim := &corev1.PersistentVolumeClaim{}
	key := types.NamespacedName{Namespace: nfsNamespace, Name: probePrefix + entry}
	if err := pc.c.Get(ctx, key, claim); err != nil {
		pc.t.Fatalf("the probe's claim: %v", err)
	}
	v := pv(pc.t, pc.c, "pvc-"+string(claim.UID), entry, nfsNamespace, claim.Name)
	v.Spec.PersistentVolumeReclaimPolicy = reclaim
	if err := pc.c.Update(ctx, v); err != nil {
		pc.t.Fatal(err)
	}
	claim.Spec.VolumeName = v.Name
	if err := pc.c.Update(ctx, claim); err != nil {
		pc.t.Fatal(err)
	}
	claim.Status.Phase = corev1.ClaimBound
	if err := pc.c.Status().Update(ctx, claim); err != nil {
		pc.t.Fatal(err)
	}
}

// podEnds is the kubelet: the probe pod index ran and wrote report.
func (pc *probeCluster) podEnds(index int, report string) *corev1.Pod {
	pc.t.Helper()
	ctx := context.Background()
	pod := &corev1.Pod{}
	if err := pc.c.Get(ctx, types.NamespacedName{Namespace: nfsNamespace, Name: probePodName(testClass, index)}, pod); err != nil {
		pc.t.Fatalf("probe pod %d: %v", index, err)
	}
	pod.Status.Phase = corev1.PodSucceeded
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "probe", Image: pod.Spec.Containers[0].Image, ImageID: "sha256:0",
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
			ExitCode: 0, Reason: "Completed", Message: report,
		}},
	}}
	if err := pc.c.Status().Update(ctx, pod); err != nil {
		pc.t.Fatal(err)
	}
	return pod
}

// claimFreed removes the pvc-protection finalizer of the probe's claim, as
// the controller does once no pod uses it.
func (pc *probeCluster) claimFreed() {
	pc.t.Helper()
	ctx := context.Background()
	claim := &corev1.PersistentVolumeClaim{}
	key := types.NamespacedName{Namespace: nfsNamespace, Name: probePrefix + testClass}
	if err := pc.c.Get(ctx, key, claim); apierrors.IsNotFound(err) {
		return
	} else if err != nil {
		pc.t.Fatal(err)
	}
	claim.Finalizers = nil
	if err := pc.c.Update(ctx, claim); err != nil && !apierrors.IsNotFound(err) {
		pc.t.Fatal(err)
	}
	err := wait.PollUntilContextTimeout(ctx, 50*time.Millisecond, time.Minute, true,
		func(ctx context.Context) (bool, error) {
			return apierrors.IsNotFound(pc.c.Get(ctx, key, claim)), nil
		})
	if err != nil {
		pc.t.Fatalf("the probe's claim is not gone: %v", err)
	}
}

// expectClaim is the probe's claim: 1Mi RWX of the class, labeled.
func (pc *probeCluster) expectClaim() *corev1.PersistentVolumeClaim {
	pc.t.Helper()
	claim := &corev1.PersistentVolumeClaim{}
	key := types.NamespacedName{Namespace: nfsNamespace, Name: probePrefix + testClass}
	if err := pc.c.Get(context.Background(), key, claim); err != nil {
		pc.t.Fatalf("the probe's claim: %v", err)
	}
	if *claim.Spec.StorageClassName != testClass || claim.Spec.AccessModes[0] != corev1.ReadWriteMany ||
		claim.Spec.Resources.Requests.Storage().String() != "1Mi" || claim.Labels["k4all.magesgate.com/nfs-probe"] != testClass {
		pc.t.Errorf("claim %+v %v: want 1Mi RWX of the class, labeled", claim.Spec, claim.Labels)
	}
	return claim
}

// probe is the status of the probe of the test's class.
func (pc *probeCluster) probe(config k4allv1alpha1.ClusterConfigSpec) *k4allv1alpha1.NFSProbeStatus {
	pc.t.Helper()
	st := classStatus(readStatus(pc.t, pc.c, config, nil), testClass)
	if st == nil {
		pc.t.Fatalf("no status for %s", testClass)
	}
	return st.Probe
}

// expectPodOn fails the test unless pod runs on node with the probe's
// security: root, not privileged, no escalation, ALL dropped, add added.
func expectPodOn(t *testing.T, pod *corev1.Pod, node string, add ...corev1.Capability) {
	t.Helper()
	terms := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if got := terms[0].MatchFields[0].Values; !slices.Equal(got, []string{node}) {
		t.Errorf("pod %s on %v, want %s", pod.Name, got, node)
	}
	sc := pod.Spec.Containers[0].SecurityContext
	if *sc.Privileged || *sc.AllowPrivilegeEscalation || !slices.Equal(sc.Capabilities.Add, add) ||
		!slices.Equal(sc.Capabilities.Drop, []corev1.Capability{"ALL"}) || *pod.Spec.SecurityContext.RunAsUser != 0 {
		t.Errorf("pod %s security %+v: want root, unprivileged, ALL dropped, %v added", pod.Name, sc, add)
	}
}

const numericReport1 = "create=ok\nchown=ok\nowner=4242:4243\ncontext=system_u:object_r:nfs_t:s0\n"
const numericReport2 = "owner=4242:4243\ncontext=system_u:object_r:nfs_t:s0\nremove=ok\n"

// A new class is probed through itself on two nodes: the TCP connect, the
// claim, pod 1 with CHOWN, then pod 2 without, on the other node; a class
// that retains its volumes gets its probe volume set to Delete; the status
// shows the probe running, then its result.
func TestNFSProbe_TwoNodes(t *testing.T) {
	pc := newProbeCluster(t, "node-a", "node-b")
	e := nasEntry()
	e.ReclaimPolicy = reclaimRetain
	config := withEntries(e)

	if after := pc.sync(config); after <= 0 || after > 10*time.Second {
		t.Errorf("Sync asks to run again in %s, want soon while the probe runs", after)
	}
	if !slices.Equal(pc.dials, []string{"nas.example.lan:2049"}) {
		t.Errorf("dials %v, want the server's port 2049", pc.dials)
	}
	if p := pc.probe(config); p == nil || p.Owners != "" || !strings.HasPrefix(p.Message, "probe running") {
		t.Errorf("status %+v while it runs, want a running probe", p)
	}
	pc.sync(config) // the driver runs: the claim
	claim := pc.expectClaim()

	pc.bind(testClass, corev1.PersistentVolumeReclaimRetain)
	pc.sync(config)
	expectPodOn(t, pc.podEnds(1, numericReport1), "node-a", "CHOWN")
	pc.sync(config)
	expectPodOn(t, pc.podEnds(2, numericReport2), "node-b")

	pc.sync(config) // the result, and the cleanup
	if err := pc.c.Get(context.Background(), client.ObjectKeyFromObject(claim), claim); err != nil {
		t.Fatal(err)
	}
	v := &corev1.PersistentVolume{}
	if err := pc.c.Get(context.Background(), types.NamespacedName{Name: claim.Spec.VolumeName}, v); err != nil {
		t.Fatal(err)
	}
	if v.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimDelete {
		t.Errorf("the probe's volume reclaim %s, want Delete before the claim goes", v.Spec.PersistentVolumeReclaimPolicy)
	}
	pc.claimFreed()
	if after := pc.sync(config); after != 0 {
		t.Errorf("Sync asks to run again in %s once the probe is done", after)
	}
	if rec := pc.record(); rec == nil || rec.Step != "" {
		t.Errorf("record %+v, want the probe over", rec)
	}
	p := pc.probe(config)
	if p == nil || !p.Reachable || p.Owners != "numeric" || p.LabeledNFS || p.Message != "" || p.At.IsZero() {
		t.Errorf("status %+v, want reachable, numeric, not labeled", p)
	}
	for _, index := range []int{1, 2} {
		isGone(t, pc.c, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: nfsNamespace, Name: probePodName(testClass, index)}})
	}

	// Nothing changed: no new probe.
	pc.sync(config)
	if len(pc.dials) != 1 {
		t.Errorf("dials %v: a probe ran again with no change", pc.dials)
	}
	// An annotation-only change: no new probe either.
	e.DefaultForVMs = true
	pc.sync(withEntries(e))
	if len(pc.dials) != 1 {
		t.Errorf("dials %v: a probe ran again for defaultForVMs", pc.dials)
	}
}

// On a single node pod 1 reads back and removes the file itself.
func TestNFSProbe_OneNode(t *testing.T) {
	pc := newProbeCluster(t, "node-a")
	config := withEntries(nasEntry())
	pc.sync(config)
	pc.sync(config)
	pc.bind(testClass, corev1.PersistentVolumeReclaimDelete)
	pc.sync(config)
	pod := pc.podEnds(1, numericReport1+"remove=ok\n")
	if !slices.ContainsFunc(pod.Spec.Containers[0].Env, func(e corev1.EnvVar) bool { return e.Name == "K4ALL_PROBE_REMOVE" }) {
		t.Error("pod 1 on a single node does not remove the file")
	}
	pc.sync(config)
	if pod2, err := getUnstructured(context.Background(), pc.c, "v1", "Pod", nfsNamespace, probePodName(testClass, 2)); err != nil || pod2 != nil {
		t.Errorf("pod 2 %v, %v: want none on a single node", pod2 != nil, err)
	}
	pc.claimFreed()
	pc.sync(config)
	if p := pc.probe(config); p == nil || p.Owners != "numeric" {
		t.Errorf("status %+v, want numeric from one node", p)
	}
}

// A server that does not answer on 2049 ends the probe there: no claim is
// made against it.
func TestNFSProbe_Unreachable(t *testing.T) {
	pc := newProbeCluster(t, "node-a")
	pc.h.dial = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("connect: no route to host")
	}
	config := withEntries(nasEntry())
	if after := pc.sync(config); after != 0 {
		t.Errorf("Sync asks to run again in %s after an unreachable server", after)
	}
	p := pc.probe(config)
	if p == nil || p.Reachable || p.Owners != "" || !strings.Contains(p.Message, "no route to host") {
		t.Errorf("status %+v, want unreachable with the error", p)
	}
	claims, err := pc.h.listProbeObjects(context.Background(), "PersistentVolumeClaim", nil)
	if err != nil || len(claims) != 0 {
		t.Errorf("claims %d, %v: want none", len(claims), err)
	}
}

// A claim the provisioner does not bind within a minute is broken, with
// its last event.
func TestNFSProbe_NotProvisioned(t *testing.T) {
	pc := newProbeCluster(t, "node-a")
	config := withEntries(nasEntry())
	pc.sync(config)
	pc.sync(config)
	claim := &corev1.PersistentVolumeClaim{}
	if err := pc.c.Get(context.Background(), types.NamespacedName{Namespace: nfsNamespace, Name: "k4all-nfs-probe-nas"}, claim); err != nil {
		t.Fatal(err)
	}
	event := &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{Namespace: nfsNamespace, Name: "k4all-nfs-probe-nas.1"},
		InvolvedObject: corev1.ObjectReference{Kind: "PersistentVolumeClaim", Namespace: nfsNamespace,
			Name: claim.Name, UID: claim.UID},
		Reason:        "ProvisioningFailed",
		Message:       "failed to provision volume: rpc error: code = Internal desc = mount failed: exit status 32",
		LastTimestamp: metav1.Now(),
		Type:          corev1.EventTypeWarning,
	}
	if err := pc.c.Create(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.c.Delete(context.Background(), event) })
	waiting := event.DeepCopy()
	waiting.Name, waiting.Type, waiting.Reason = "k4all-nfs-probe-nas.2", corev1.EventTypeNormal, "ExternalProvisioning"
	waiting.Message = "Waiting for a volume to be created either by the external provisioner 'nfs.csi.k8s.io'"
	waiting.LastTimestamp = metav1.NewTime(time.Now().Add(time.Second))
	waiting.ResourceVersion, waiting.UID = "", ""
	if err := pc.c.Create(context.Background(), waiting); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.c.Delete(context.Background(), waiting) })

	pc.clock = pc.clock.Add(time.Minute)
	pc.sync(config)
	if rec := pc.record(); rec.Step != stepClaim {
		t.Errorf("step %q a minute in, want still waiting for the claim (the driver's mount timeout is 110 s)", rec.Step)
	}
	pc.clock = pc.clock.Add(2 * time.Minute)
	pc.sync(config)
	pc.claimFreed()
	pc.sync(config)
	p := pc.probe(config)
	if p == nil || p.Owners != "broken" || !strings.Contains(p.Message, "ProvisioningFailed: failed to provision volume") {
		t.Errorf("status %+v, want broken with the provisioner's event", p)
	}
}

// withClusterConfigCRD installs the ClusterConfig CRD for the test.
func (pc *probeCluster) withClusterConfigCRD() {
	pc.t.Helper()
	_, cfg := envtestClient(pc.t)
	opts := envtest.CRDInstallOptions{
		Paths:              []string{filepath.Join("..", "..", "..", "config", "crd", "bases", "k4all.magesgate.com_clusterconfigs.yaml")},
		ErrorIfPathMissing: true,
	}
	if _, err := envtest.InstallCRDs(cfg, opts); err != nil {
		pc.t.Fatal(err)
	}
	pc.t.Cleanup(func() {
		if err := testcrd.Uninstall(pc.t, cfg, opts, time.Minute); err != nil {
			pc.t.Errorf("uninstall the ClusterConfig CRD: %v", err)
		}
	})
}

// askProbe creates a ClusterConfig whose nfs-probe annotation is names.
func (pc *probeCluster) askProbe(names string) *k4allv1alpha1.ClusterConfig {
	pc.t.Helper()
	cc := &k4allv1alpha1.ClusterConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "nfs-probe-on-demand",
			Annotations: map[string]string{k4allv1alpha1.NFSProbeAnnotation: names}},
		Spec: k4allv1alpha1.ClusterConfigSpec{Networking: k4allv1alpha1.NetworkingConfig{
			CNI: k4allv1alpha1.CNIConfig{Type: "calico"}}},
	}
	err := wait.PollUntilContextTimeout(context.Background(), 100*time.Millisecond, time.Minute, true,
		func(ctx context.Context) (bool, error) { return pc.c.Create(ctx, cc) == nil, nil })
	if err != nil {
		pc.t.Fatalf("create the ClusterConfig: %v", err)
	}
	pc.t.Cleanup(func() {
		_ = pc.c.Delete(context.Background(), cc)
		_ = wait.PollUntilContextTimeout(context.Background(), 100*time.Millisecond, time.Minute, true,
			func(ctx context.Context) (bool, error) {
				return apierrors.IsNotFound(pc.c.Get(ctx, client.ObjectKeyFromObject(cc), &k4allv1alpha1.ClusterConfig{})), nil
			})
	})
	return cc
}

// The ClusterConfig annotation k4all.magesgate.com/nfs-probe asks for a new
// probe of the classes it names; the operator removes it once they started.
func TestNFSProbe_OnDemand(t *testing.T) {
	pc := newProbeCluster(t, "node-a")
	pc.withClusterConfigCRD()
	pc.h.dial = func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("refused") }
	config := withEntries(nasEntry())
	pc.sync(config)
	if len(pc.dials) != 0 {
		t.Fatal("dials counted with the refusing dialer")
	}

	cc := pc.askProbe("nas, nosuchclass")

	before := pc.record()
	pc.clock = pc.clock.Add(time.Minute)
	pc.sync(config)
	after := pc.record()
	if after == nil || after.Result == nil || !after.Result.At.After(before.Result.At) {
		t.Errorf("record %+v after the request, want a new probe (was %+v)", after, before)
	}
	if err := pc.c.Get(context.Background(), client.ObjectKeyFromObject(cc), cc); err != nil {
		t.Fatal(err)
	}
	if v, ok := cc.Annotations[k4allv1alpha1.NFSProbeAnnotation]; ok {
		t.Errorf("annotation %q kept, want it removed once the probe started", v)
	}
}

// A request that comes while the probe cleans up starts the next probe in
// the Sync that ends the cleanup, and the annotation goes then.
func TestNFSProbe_AskedDuringTheCleanup(t *testing.T) {
	pc := newProbeCluster(t, "node-a")
	pc.withClusterConfigCRD()
	config := withEntries(nasEntry())
	pc.sync(config)
	pc.sync(config)
	pc.bind(testClass, corev1.PersistentVolumeReclaimDelete)
	pc.sync(config)
	pc.podEnds(1, numericReport1+"remove=ok\n")
	pc.sync(config) // the result; the claim stays until it is freed
	if rec := pc.record(); rec.Step != stepCleanup {
		t.Fatalf("step %q, want the cleanup", rec.Step)
	}

	cc := pc.askProbe(testClass)
	pc.claimFreed()
	pc.clock = pc.clock.Add(time.Minute)
	pc.sync(config)
	if rec := pc.record(); !rec.measuring() || !rec.Started.Equal(pc.clock) {
		t.Errorf("record %+v, want a new probe started at %s", rec, pc.clock)
	}
	if err := pc.c.Get(context.Background(), client.ObjectKeyFromObject(cc), cc); err != nil {
		t.Fatal(err)
	}
	if v, ok := cc.Annotations[k4allv1alpha1.NFSProbeAnnotation]; ok {
		t.Errorf("annotation %q kept, want it removed once the probe started", v)
	}
}
