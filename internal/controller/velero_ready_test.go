package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

// veleroConfigOn is a ClusterConfig with features.velero enabled.
func veleroConfigOn(velero k4allv1alpha1.VeleroConfig) k4allv1alpha1.ClusterConfig {
	velero.Enabled = true
	return k4allv1alpha1.ClusterConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "k4all-cluster-config", Generation: 4},
		Spec:       k4allv1alpha1.ClusterConfigSpec{Features: k4allv1alpha1.FeaturesConfig{Velero: &velero}},
	}
}

// veleroInRelease is a ReleaseManifest whose velero component, in namespace
// ns, is in state.
func veleroInRelease(ns string, state k4allv1alpha1.ComponentState, message string) *k4allv1alpha1.ReleaseManifest {
	return &k4allv1alpha1.ReleaseManifest{
		ObjectMeta: metav1.ObjectMeta{Name: "k4all"},
		Spec: k4allv1alpha1.ReleaseManifestSpec{Components: map[string]k4allv1alpha1.ComponentSpec{
			"velero": {Type: k4allv1alpha1.ComponentTypeHelm, Version: "12.2.5", Namespace: ns, FeatureGate: "velero"},
		}},
		Status: k4allv1alpha1.ReleaseManifestStatus{Components: map[string]k4allv1alpha1.ComponentStatus{
			"velero": {State: state, Message: message},
		}},
	}
}

func veleroInstalled() *k4allv1alpha1.ReleaseManifest {
	return veleroInRelease("velero", k4allv1alpha1.ComponentStateInstalled, "")
}

// veleroServerDeployment is the server Deployment with its Available
// condition ("" for none).
func veleroServerDeployment(ns string, available metav1.ConditionStatus, message string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("apps/v1")
	u.SetKind("Deployment")
	u.SetNamespace(ns)
	u.SetName("velero")
	u.Object["spec"] = map[string]interface{}{
		"selector": map[string]interface{}{"matchLabels": map[string]interface{}{"name": "velero"}},
		"template": map[string]interface{}{
			"metadata": map[string]interface{}{"labels": map[string]interface{}{"name": "velero"}},
			"spec": map[string]interface{}{"containers": []interface{}{
				map[string]interface{}{"name": "velero", "image": "velero/velero:v1.19.0"}}},
		},
	}
	if available != "" {
		u.Object["status"] = map[string]interface{}{"conditions": []interface{}{map[string]interface{}{
			"type": "Available", "status": string(available), "message": message,
		}}}
	}
	return u
}

// veleroNodeAgent is the node agent DaemonSet, ready on ready of desired
// nodes.
func veleroNodeAgent(ns string, ready, desired int64) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("apps/v1")
	u.SetKind("DaemonSet")
	u.SetNamespace(ns)
	u.SetName("node-agent")
	u.Object["spec"] = map[string]interface{}{
		"selector": map[string]interface{}{"matchLabels": map[string]interface{}{"name": "node-agent"}},
		"template": map[string]interface{}{
			"metadata": map[string]interface{}{"labels": map[string]interface{}{"name": "node-agent"}},
			"spec": map[string]interface{}{"containers": []interface{}{
				map[string]interface{}{"name": "node-agent", "image": "velero/velero:v1.19.0"}}},
		},
	}
	u.Object["status"] = map[string]interface{}{"desiredNumberScheduled": desired, "numberReady": ready}
	return u
}

// storageLocation is a BackupStorageLocation in ns, in phase ("" for not
// validated yet), with Velero's message.
func storageLocation(ns, name, phase, message string, isDefault bool) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("velero.io/v1")
	u.SetKind("BackupStorageLocation")
	u.SetNamespace(ns)
	u.SetName(name)
	u.Object["spec"] = map[string]interface{}{
		"provider": "aws", "default": isDefault,
		"objectStorage": map[string]interface{}{"bucket": "backups"},
	}
	status := map[string]interface{}{}
	if phase != "" {
		status["phase"] = phase
	}
	if message != "" {
		status["message"] = message
	}
	u.Object["status"] = status
	return u
}

// runningVelero is the server available and the node agent on 2 of 2 nodes.
func runningVelero(ns string) []client.Object {
	return []client.Object{
		veleroServerDeployment(ns, metav1.ConditionTrue, "Deployment has minimum availability."),
		veleroNodeAgent(ns, 2, 2),
	}
}

func veleroReady(t *testing.T, config k4allv1alpha1.ClusterConfig, rm *k4allv1alpha1.ReleaseManifest,
	objects ...client.Object) (metav1.Condition, bool) {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(gateScheme(t)).WithObjects(objects...).Build()
	r := &ReleaseReconciler{Client: c, Log: logr.Discard()}
	return r.veleroReadyCondition(context.Background(), &config, rm)
}

func expectVeleroReady(t *testing.T, cond metav1.Condition, set bool, status metav1.ConditionStatus,
	reason string, fragments ...string) {
	t.Helper()
	if !set {
		t.Fatalf("no VeleroReady condition, want %s (%s)", status, reason)
	}
	if cond.Type != k4allv1alpha1.ConditionVeleroReady {
		t.Errorf("type %q, want %q", cond.Type, k4allv1alpha1.ConditionVeleroReady)
	}
	if cond.Status != status || cond.Reason != reason {
		t.Errorf("VeleroReady = %s (%s), want %s (%s): %s", cond.Status, cond.Reason, status, reason, cond.Message)
	}
	if cond.ObservedGeneration != 4 {
		t.Errorf("observedGeneration %d, want the ClusterConfig's 4", cond.ObservedGeneration)
	}
	for _, f := range fragments {
		if !strings.Contains(cond.Message, f) {
			t.Errorf("message %q\nlacks %q", cond.Message, f)
		}
	}
}

// Without features.velero, or with it off, there is no VeleroReady.
func TestVeleroReady_NoneWithoutVelero(t *testing.T) {
	for name, velero := range map[string]*k4allv1alpha1.VeleroConfig{
		"no velero field": nil,
		"enabled false":   {Enabled: false},
	} {
		config := veleroConfigOn(k4allv1alpha1.VeleroConfig{})
		config.Spec.Features.Velero = velero
		if cond, set := veleroReady(t, config, veleroInstalled(), runningVelero("velero")...); set {
			t.Errorf("%s: VeleroReady %s (%s), want none", name, cond.Status, cond.Reason)
		}
	}
}

// A release that does not ship Velero says so; one installing it says how
// far it is.
func TestVeleroReady_BeforeVeleroIsInstalled(t *testing.T) {
	config := veleroConfigOn(k4allv1alpha1.VeleroConfig{})
	cond, set := veleroReady(t, config, &k4allv1alpha1.ReleaseManifest{ObjectMeta: metav1.ObjectMeta{Name: "k4all"}})
	expectVeleroReady(t, cond, set, metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroNotInRelease,
		"ReleaseManifest k4all has no velero component")

	cond, set = veleroReady(t, config, veleroInRelease("velero", k4allv1alpha1.ComponentStateFailed, "helm install: timed out"))
	expectVeleroReady(t, cond, set, metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroInstallFailed,
		"velero is Failed: helm install: timed out")

	cond, set = veleroReady(t, config, veleroInRelease("velero", "", ""))
	expectVeleroReady(t, cond, set, metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroInstalling, "velero is Pending")
}

// A velero component the operator does not manage says so, whatever its
// state: not Installing forever.
func TestVeleroReady_NotManaged(t *testing.T) {
	config := veleroConfigOn(k4allv1alpha1.VeleroConfig{})
	for mgmt, state := range map[k4allv1alpha1.ComponentManagement]k4allv1alpha1.ComponentState{
		k4allv1alpha1.ComponentManagementUnmanaged: k4allv1alpha1.ComponentStateUnmanaged,
		k4allv1alpha1.ComponentManagementRemoved:   k4allv1alpha1.ComponentStateRemoved,
	} {
		rm := veleroInRelease("velero", state, "")
		spec := rm.Spec.Components["velero"]
		spec.Management = mgmt
		rm.Spec.Components["velero"] = spec
		cond, set := veleroReady(t, config, rm, runningVelero("velero")...)
		expectVeleroReady(t, cond, set, metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroNotManaged,
			"velero with management "+string(mgmt), "neither installs nor checks it", "velero is "+string(state))
	}
}

// The server first: missing, or not available with the Deployment's own
// message.
func TestVeleroReady_ServerUnavailable(t *testing.T) {
	config := veleroConfigOn(k4allv1alpha1.VeleroConfig{})
	cond, set := veleroReady(t, config, veleroInstalled(), veleroNodeAgent("velero", 2, 2))
	expectVeleroReady(t, cond, set, metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroServerUnavailable,
		"No server (Deployment velero/velero)")

	cond, set = veleroReady(t, config, veleroInstalled(),
		veleroServerDeployment("velero", metav1.ConditionFalse, "Deployment does not have minimum availability."),
		veleroNodeAgent("velero", 2, 2))
	// The Deployment's message loses its full stop inside the "; " list
	// (seen on kind: "availability.; node agents").
	expectVeleroReady(t, cond, set, metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroServerUnavailable,
		"Server (Deployment velero/velero) not available: Deployment does not have minimum availability; "+
			"node agents ready on 2 of 2 nodes")
	if strings.Contains(cond.Message, ".;") {
		t.Errorf("message %q has a full stop before a semicolon", cond.Message)
	}
}

// The node agent must be ready on every node it is scheduled on, and on one
// at least; with nodeAgent false it is not looked at.
func TestVeleroReady_NodeAgents(t *testing.T) {
	config := veleroConfigOn(k4allv1alpha1.VeleroConfig{})
	server := veleroServerDeployment("velero", metav1.ConditionTrue, "")
	location := storageLocation("velero", "default", "Available", "", true)

	cond, set := veleroReady(t, config, veleroInstalled(), server, veleroNodeAgent("velero", 2, 3), location)
	expectVeleroReady(t, cond, set, metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroNodeAgentsNotReady,
		"Server available; node agents ready on 2 of 3 nodes")

	cond, set = veleroReady(t, config, veleroInstalled(), server, veleroNodeAgent("velero", 0, 0), location)
	expectVeleroReady(t, cond, set, metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroNodeAgentsNotReady,
		"node agents ready on 0 of 0 nodes")

	cond, set = veleroReady(t, config, veleroInstalled(), server, location)
	expectVeleroReady(t, cond, set, metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroNodeAgentsNotReady,
		"no node agent (DaemonSet velero/node-agent)")

	off := false
	cond, set = veleroReady(t, veleroConfigOn(k4allv1alpha1.VeleroConfig{NodeAgent: &off}), veleroInstalled(), server, location)
	expectVeleroReady(t, cond, set, metav1.ConditionTrue, k4allv1alpha1.ReasonVeleroReady)
	if strings.Contains(cond.Message, "node agent") {
		t.Errorf("message %q speaks of the node agent, which is off", cond.Message)
	}
}

// Velero runs, and nothing is backed up until Cellar has a location: the
// condition says where to add one. Without Velero's CRDs (being installed
// again), the same.
func TestVeleroReady_NoStorageLocationYet(t *testing.T) {
	config := veleroConfigOn(k4allv1alpha1.VeleroConfig{})
	cond, set := veleroReady(t, config, veleroInstalled(), runningVelero("velero")...)
	expectVeleroReady(t, cond, set, metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroNoStorageLocation,
		"No storage location yet: add one in Cellar. Server available; node agents ready on 2 of 2 nodes")

	base := fake.NewClientBuilder().WithScheme(gateScheme(t)).WithObjects(runningVelero("velero")...).Build()
	c := interceptor.NewClient(base, interceptor.Funcs{
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if list.GetObjectKind().GroupVersionKind().Group == "velero.io" {
				return &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "velero.io", Kind: "BackupStorageLocation"}}
			}
			return cl.List(ctx, list, opts...)
		},
	})
	r := &ReleaseReconciler{Client: c, Log: logr.Discard()}
	cond, set = r.veleroReadyCondition(context.Background(), &config, veleroInstalled())
	expectVeleroReady(t, cond, set, metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroNoStorageLocation)
}

// The storage locations: none Available is False with Velero's reason for
// each; some is True, naming the others; all is Ready. Locations in another
// namespace are not Velero's.
func TestVeleroReady_StorageLocations(t *testing.T) {
	config := veleroConfigOn(k4allv1alpha1.VeleroConfig{})
	unavailable := storageLocation("velero", "minio", "Unavailable",
		"BackupStorageLocation \"minio\" is unavailable: rpc error: AccessDenied.", false) // its full stop goes
	validating := storageLocation("velero", "rgw", "", "", false)
	available := storageLocation("velero", "default", "Available", "", true)
	elsewhere := storageLocation("other", "stray", "Unavailable", "", false)

	cond, set := veleroReady(t, config, veleroInstalled(), append(runningVelero("velero"), unavailable, validating)...)
	expectVeleroReady(t, cond, set, metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroStorageLocationsUnavailable,
		"No storage location is Available: check their bucket and credentials in Cellar.",
		"storage locations Available: 0 of 2 (minio: Unavailable: BackupStorageLocation \"minio\" is unavailable: rpc error: AccessDenied; rgw: not validated yet)",
		"none is the default: a backup must name its location")

	cond, set = veleroReady(t, config, veleroInstalled(), append(runningVelero("velero"), unavailable, available, elsewhere)...)
	expectVeleroReady(t, cond, set, metav1.ConditionTrue, k4allv1alpha1.ReasonVeleroSomeStorageLocationsUnavailable,
		"storage locations Available: 1 of 2 (minio: Unavailable")
	if strings.Contains(cond.Message, "default") || strings.Contains(cond.Message, "stray") {
		t.Errorf("message %q names the Available default or a location of another namespace", cond.Message)
	}

	cond, set = veleroReady(t, config, veleroInstalled(), append(runningVelero("velero"), available)...)
	expectVeleroReady(t, cond, set, metav1.ConditionTrue, k4allv1alpha1.ReasonVeleroReady,
		"Server available; node agents ready on 2 of 2 nodes; storage locations Available: 1 of 1")
	if strings.Contains(cond.Message, "none is the default") {
		t.Errorf("message %q: the location is the default", cond.Message)
	}
}

// Velero in the namespace the release gives it; a long S3 error is cut.
func TestVeleroReady_ReadsTheReleasesNamespace(t *testing.T) {
	config := veleroConfigOn(k4allv1alpha1.VeleroConfig{})
	long := storageLocation("backups", "s3", "Unavailable", strings.Repeat("x", 1000), true)
	cond, set := veleroReady(t, config, veleroInRelease("backups", k4allv1alpha1.ComponentStateInstalled, ""),
		append(runningVelero("backups"), long)...)
	expectVeleroReady(t, cond, set, metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroStorageLocationsUnavailable,
		"s3: Unavailable: "+strings.Repeat("x", 300)+"…")
	if strings.Contains(cond.Message, strings.Repeat("x", 301)) {
		t.Errorf("message of %d bytes keeps the whole S3 error", len(cond.Message))
	}
}

// A read that fails leaves the condition Unknown, with the error.
func TestVeleroReady_CheckFailed(t *testing.T) {
	config := veleroConfigOn(k4allv1alpha1.VeleroConfig{})
	base := fake.NewClientBuilder().WithScheme(gateScheme(t)).Build()
	c := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("connection refused")
		},
	})
	r := &ReleaseReconciler{Client: c, Log: logr.Discard()}
	cond, set := r.veleroReadyCondition(context.Background(), &config, veleroInstalled())
	expectVeleroReady(t, cond, set, metav1.ConditionUnknown, k4allv1alpha1.ReasonVeleroCheckFailed, "connection refused")
}

// The reconcile comes back soon while Velero comes up, and not for
// VeleroReady while it waits on a person (no location, none Available, not
// in the release), is True, or its uninstall is refused or under way.
func TestVeleroComingUp(t *testing.T) {
	for reason, want := range map[string]bool{
		k4allv1alpha1.ReasonVeleroInstalling:                  true,
		k4allv1alpha1.ReasonVeleroCheckFailed:                 true,
		k4allv1alpha1.ReasonVeleroServerUnavailable:           true,
		k4allv1alpha1.ReasonVeleroNodeAgentsNotReady:          true,
		k4allv1alpha1.ReasonVeleroNotInRelease:                false,
		k4allv1alpha1.ReasonVeleroNotManaged:                  false,
		k4allv1alpha1.ReasonVeleroInstallFailed:               false,
		k4allv1alpha1.ReasonVeleroNoStorageLocation:           false,
		k4allv1alpha1.ReasonVeleroStorageLocationsUnavailable: false,
	} {
		conds := []metav1.Condition{{Type: k4allv1alpha1.ConditionVeleroReady, Status: metav1.ConditionFalse, Reason: reason}}
		if got := veleroComingUp(conds); got != want {
			t.Errorf("%s: coming up %v, want %v", reason, got, want)
		}
	}
	for _, reason := range []string{k4allv1alpha1.ReasonVeleroUninstallRefused, k4allv1alpha1.ReasonVeleroUninstalling} {
		conds := []metav1.Condition{{Type: k4allv1alpha1.ConditionVeleroReady, Status: metav1.ConditionFalse, Reason: reason}}
		if veleroComingUp(conds) {
			t.Errorf("%s: coming up, want not (the uninstall's own requeue comes back)", reason)
		}
	}
	for _, reason := range []string{k4allv1alpha1.ReasonVeleroReady, k4allv1alpha1.ReasonVeleroSomeStorageLocationsUnavailable} {
		conds := []metav1.Condition{{Type: k4allv1alpha1.ConditionVeleroReady, Status: metav1.ConditionTrue, Reason: reason}}
		if veleroComingUp(conds) {
			t.Errorf("%s: coming up, want not", reason)
		}
	}
	if veleroComingUp(nil) {
		t.Error("no VeleroReady: coming up, want not")
	}
}

// Through a reconcile: VeleroReady is written while Velero is on (here the
// release does not ship it yet, which waits on a person: no poll), and
// removed once it is off.
func TestReconcile_VeleroReadyFollowsTheFeature(t *testing.T) {
	config := veleroConfigOn(k4allv1alpha1.VeleroConfig{})
	config.Generation = 0
	config.Spec.Networking.CNI.Type = calicoCNI
	rm := &k4allv1alpha1.ReleaseManifest{ObjectMeta: metav1.ObjectMeta{Name: "k4all"}}
	s := gateScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(&config, rm).
		WithStatusSubresource(&k4allv1alpha1.ReleaseManifest{}, &k4allv1alpha1.ClusterConfig{}).Build()
	cl := &cluster{t: t, c: c, r: &ReleaseReconciler{Client: c, Scheme: s, Log: logr.Discard()}}

	res := cl.reconcile()
	cond := cl.condition(k4allv1alpha1.ConditionVeleroReady)
	if cond == nil || cond.Reason != k4allv1alpha1.ReasonVeleroNotInRelease {
		t.Fatalf("VeleroReady %+v, want NotInRelease", cond)
	}
	if res.RequeueAfter != resyncInterval {
		t.Errorf("RequeueAfter %s with Velero not in the release, want the resync, %s", res.RequeueAfter, resyncInterval)
	}

	cc := &k4allv1alpha1.ClusterConfig{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(&config), cc); err != nil {
		t.Fatal(err)
	}
	cc.Spec.Features.Velero.Enabled = false
	if err := c.Update(context.Background(), cc); err != nil {
		t.Fatal(err)
	}
	cl.reconcile()
	if cond := cl.condition(k4allv1alpha1.ConditionVeleroReady); cond != nil {
		t.Errorf("Velero off: VeleroReady %s (%s), want it removed", cond.Status, cond.Reason)
	}
}

// veleroConfigOff is a ClusterConfig with features.velero turned off.
func veleroConfigOff() k4allv1alpha1.ClusterConfig {
	config := veleroConfigOn(k4allv1alpha1.VeleroConfig{})
	config.Spec.Features.Velero.Enabled = false
	return config
}

// Velero turned off while it works: its uninstall is refused, and Velero
// runs on. VeleroReady says so, with the refusal (it was removed, and only
// the ReleaseManifest said why Velero still ran); also for velero set to
// management Removed with the feature on. A queued or failed uninstall
// says the uninstall is under way; once uninstalled, no VeleroReady.
func TestVeleroReady_WhileTheUninstallIsRefused(t *testing.T) {
	refusal := "uninstall refused: velero: Velero has work in progress (1 Backup: Backup velero/big-1 (InProgress)), " +
		"and uninstalling velero now would leave it half done: wait for it to finish"
	refused := veleroInRelease("velero", k4allv1alpha1.ComponentStateInstalled, refusal)
	for name, config := range map[string]k4allv1alpha1.ClusterConfig{
		"velero off":                   veleroConfigOff(),
		"velero on, component Removed": veleroConfigOn(k4allv1alpha1.VeleroConfig{}),
	} {
		cond, set := veleroReady(t, config, refused, runningVelero("velero")...)
		expectVeleroReady(t, cond, set, metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroUninstallRefused,
			"velero stays installed: "+refusal)
		if t.Failed() {
			t.Fatalf("%s", name)
		}
	}

	for _, st := range []k4allv1alpha1.ComponentStatus{
		{State: k4allv1alpha1.ComponentStateInstalled, Message: "uninstall queued: waiting for cellar to be uninstalled first"},
		{State: k4allv1alpha1.ComponentStateFailed, Message: "uninstall failed (feature gate disabled): uninstall: timed out"},
	} {
		cond, set := veleroReady(t, veleroConfigOff(), veleroInRelease("velero", st.State, st.Message))
		expectVeleroReady(t, cond, set, metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroUninstalling,
			"velero is being uninstalled: "+st.Message)
	}

	if cond, set := veleroReady(t, veleroConfigOff(),
		veleroInRelease("velero", k4allv1alpha1.ComponentStateSkipped, skippedMessage)); set {
		t.Errorf("Velero off and uninstalled: VeleroReady %s (%s), want none", cond.Status, cond.Reason)
	}
}

// installProbe stands in for the velero hook: its PreInstall, which runs
// before Helm, reads VeleroReady as the API server has it then.
type installProbe struct {
	hooks.BaseHook
	c    client.Client
	ran  bool
	seen *metav1.Condition
}

func (p *installProbe) PreInstall(ctx context.Context, _ string, _ k4allv1alpha1.ComponentSpec,
	_ k4allv1alpha1.ClusterConfigSpec, values map[string]interface{}) (map[string]interface{}, error) {
	p.ran = true
	cc := &k4allv1alpha1.ClusterConfig{}
	if err := p.c.Get(ctx, types.NamespacedName{Name: "k4all-cluster-config"}, cc); err != nil {
		return nil, err
	}
	p.seen = meta.FindStatusCondition(cc.Status.Conditions, k4allv1alpha1.ConditionVeleroReady)
	return values, nil
}

// VeleroReady says VeleroInstalling while Helm installs Velero: before, it
// was written at the end of the reconcile only, once the install was over,
// and a Velero turned on had none meanwhile. Also when the install is
// tried again after a failure; an upgrade of a running Velero leaves the
// condition as it is until the end of the reconcile.
func TestReconcile_VeleroReadySaysInstallingBeforeHelmRuns(t *testing.T) {
	ready := &metav1.Condition{Type: k4allv1alpha1.ConditionVeleroReady, Status: metav1.ConditionTrue,
		Reason: k4allv1alpha1.ReasonVeleroReady, Message: "Server available", LastTransitionTime: metav1.Now()}
	failed := &metav1.Condition{Type: k4allv1alpha1.ConditionVeleroReady, Status: metav1.ConditionFalse,
		Reason: k4allv1alpha1.ReasonVeleroInstallFailed, Message: "velero is Failed: timed out", LastTransitionTime: metav1.Now()}
	for _, tc := range []struct {
		name          string
		status        k4allv1alpha1.ComponentStatus
		before        *metav1.Condition
		reason, about string
	}{
		{name: "first install", reason: k4allv1alpha1.ReasonVeleroInstalling, about: "velero is Installing"},
		{
			name: "again after a failure", before: failed,
			status: k4allv1alpha1.ComponentStatus{State: k4allv1alpha1.ComponentStateFailed, Message: "timed out"},
			reason: k4allv1alpha1.ReasonVeleroInstalling, about: "velero is Installing",
		},
		{
			name: "an upgrade of a running Velero", before: ready,
			status: k4allv1alpha1.ComponentStatus{State: k4allv1alpha1.ComponentStateInstalled, AppliedHash: "older"},
			reason: k4allv1alpha1.ReasonVeleroReady, about: "Server available",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A type the engine does not know: Helm is never reached, and
			// the apply fails at once, after PreInstall.
			cl := newCluster(t, map[string]k4allv1alpha1.ComponentSpec{
				"velero": {Type: "unsupported", Version: "1", FeatureGate: "velero"},
			}, map[string]k4allv1alpha1.ComponentStatus{"velero": tc.status})
			ctx := context.Background()
			cc := &k4allv1alpha1.ClusterConfig{}
			if err := cl.c.Get(ctx, types.NamespacedName{Name: "k4all-cluster-config"}, cc); err != nil {
				t.Fatal(err)
			}
			cc.Spec.Features.Velero = &k4allv1alpha1.VeleroConfig{Enabled: true}
			if err := cl.c.Update(ctx, cc); err != nil {
				t.Fatal(err)
			}
			if tc.before != nil {
				cc.Status.Conditions = []metav1.Condition{*tc.before}
				if err := cl.c.Status().Update(ctx, cc); err != nil {
					t.Fatal(err)
				}
			}
			probe := &installProbe{c: cl.c}
			cl.r.hookReg = hooks.NewRegistry(cl.c, logr.Discard())
			cl.r.hookReg.Register("velero", probe)

			cl.reconcile()

			if !probe.ran {
				t.Fatal("velero's PreInstall did not run")
			}
			if probe.seen == nil || probe.seen.Reason != tc.reason || probe.seen.Message != tc.about {
				t.Errorf("VeleroReady while Helm would run: %+v, want %s (%s)", probe.seen, tc.reason, tc.about)
			}
			if after := cl.condition(k4allv1alpha1.ConditionVeleroReady); after == nil ||
				after.Reason != k4allv1alpha1.ReasonVeleroInstallFailed || !strings.HasPrefix(after.Message, "velero is Failed") {
				t.Errorf("VeleroReady after the failed apply: %+v, want InstallFailed (velero is Failed: ...)", after)
			}
		})
	}
}

// uninstallProbe is a hook that uninstalls its component, and notes the
// VeleroReady of the ClusterConfig meanwhile.
type uninstallProbe struct {
	installProbe
	fails error
}

func (p *uninstallProbe) Remove(ctx context.Context, _ k4allv1alpha1.ComponentSpec, _ k4allv1alpha1.ClusterConfigSpec) error {
	p.ran = true
	cc := &k4allv1alpha1.ClusterConfig{}
	if err := p.c.Get(ctx, types.NamespacedName{Name: "k4all-cluster-config"}, cc); err != nil {
		return err
	}
	p.seen = meta.FindStatusCondition(cc.Status.Conditions, k4allv1alpha1.ConditionVeleroReady)
	return p.fails
}

// VeleroReady leaves Ready before Velero is uninstalled, and goes with it: it
// said Ready until the end of the reconcile (#136).
func TestReconcile_VeleroReadySaysUninstallingBeforeItGoes(t *testing.T) {
	for name, fails := range map[string]error{"it goes": nil, "it fails": errors.New("no answer")} {
		t.Run(name, func(t *testing.T) {
			cl := newCluster(t, map[string]k4allv1alpha1.ComponentSpec{
				"velero": {Type: "unsupported", Version: "1", FeatureGate: "velero"},
			}, map[string]k4allv1alpha1.ComponentStatus{"velero": {State: k4allv1alpha1.ComponentStateInstalled, InstalledVersion: "1"}})
			ctx := context.Background()
			cc := &k4allv1alpha1.ClusterConfig{}
			if err := cl.c.Get(ctx, types.NamespacedName{Name: "k4all-cluster-config"}, cc); err != nil {
				t.Fatal(err)
			}
			cc.Status.Conditions = []metav1.Condition{{Type: k4allv1alpha1.ConditionVeleroReady, Status: metav1.ConditionTrue,
				Reason: k4allv1alpha1.ReasonVeleroReady, Message: "Server available", LastTransitionTime: metav1.Now()}}
			if err := cl.c.Status().Update(ctx, cc); err != nil {
				t.Fatal(err)
			}
			probe := &uninstallProbe{installProbe: installProbe{c: cl.c}, fails: fails}
			cl.r.hookReg = hooks.NewRegistry(cl.c, logr.Discard())
			cl.r.hookReg.Register("velero", probe)

			cl.reconcile()

			if !probe.ran || probe.seen == nil || probe.seen.Status != metav1.ConditionFalse || probe.seen.Reason != k4allv1alpha1.ReasonVeleroUninstalling {
				t.Errorf("VeleroReady while velero is uninstalled: %+v, want VeleroUninstalling", probe.seen)
			}
			after := cl.condition(k4allv1alpha1.ConditionVeleroReady)
			if fails == nil && after != nil {
				t.Errorf("VeleroReady of a Velero that is gone: %+v", after)
			}
			if fails != nil && (after == nil || after.Reason != k4allv1alpha1.ReasonVeleroUninstalling || !strings.Contains(after.Message, "no answer")) {
				t.Errorf("VeleroReady after the uninstall failed: %+v", after)
			}
		})
	}
}

// setMinio changes the status of the BackupStorageLocation minio in ns.
func setMinio(t *testing.T, c client.Client, ns, phase, message string) {
	t.Helper()
	u := storageLocation(ns, "minio", "", "", false)
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(u), u); err != nil {
		t.Fatal(err)
	}
	u.Object["status"] = map[string]interface{}{"phase": phase, "message": message}
	if err := c.Update(context.Background(), u); err != nil {
		t.Fatal(err)
	}
}

// While VeleroReady waits on the storage locations (none, none Available,
// some not Available), the reconcile records them, in Velero's namespace,
// for the locations poll; otherwise it clears the record, and the poll
// lists nothing.
func TestVeleroReady_RecordsTheLocationsItWaitsOn(t *testing.T) {
	ctx := context.Background()
	config := veleroConfigOn(k4allv1alpha1.VeleroConfig{})
	rm := veleroInRelease("backups", k4allv1alpha1.ComponentStateInstalled, "")
	c := fake.NewClientBuilder().WithScheme(gateScheme(t)).WithObjects(append(runningVelero("backups"),
		storageLocation("backups", "minio", "Unavailable", "AccessDenied", true))...).Build()
	r := &ReleaseReconciler{Client: c, Log: logr.Discard()}

	cond, _ := r.veleroReadyCondition(ctx, &config, rm)
	seen := r.veleroLocations.Load()
	if cond.Reason != k4allv1alpha1.ReasonVeleroStorageLocationsUnavailable || seen == nil ||
		seen.namespace != "backups" || seen.key != "minio Unavailable true" {
		t.Errorf("%s: recorded %+v, want minio Unavailable in backups", cond.Reason, seen)
	}

	setMinio(t, c, "backups", "Available", "")
	cond, _ = r.veleroReadyCondition(ctx, &config, rm)
	if seen := r.veleroLocations.Load(); cond.Reason != k4allv1alpha1.ReasonVeleroReady || seen != nil {
		t.Errorf("%s: recorded %+v, want nothing once Ready", cond.Reason, seen)
	}

	setMinio(t, c, "backups", "Unavailable", "")
	r.veleroReadyCondition(ctx, &config, rm)
	if r.veleroLocations.Load() == nil {
		t.Fatal("nothing recorded with the location Unavailable again")
	}
	off := veleroConfigOff()
	if _, set := r.veleroReadyCondition(ctx, &off, rm); set || r.veleroLocations.Load() != nil {
		t.Errorf("Velero off: recorded %+v, want nothing", r.veleroLocations.Load())
	}
}

// The poll's check: one List of the storage locations, while VeleroReady
// waits on them, and none otherwise. It sees a location added, or one that
// turns Available or default; not a new message from Velero on one (an S3
// error's request ID changes at each validation).
func TestVeleroLocationsMoved(t *testing.T) {
	ctx := context.Background()
	minio := storageLocation("velero", "minio", "Unavailable", "AccessDenied, request 1", true)
	base := fake.NewClientBuilder().WithScheme(gateScheme(t)).WithObjects(minio).Build()
	lists := 0
	c := interceptor.NewClient(base, interceptor.Funcs{
		List: func(ctx context.Context, cl client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			lists++
			return cl.List(ctx, list, opts...)
		},
	})
	r := &ReleaseReconciler{Client: c, Log: logr.Discard()}

	if r.veleroLocationsMoved(ctx) || lists != 0 {
		t.Fatalf("nothing recorded: moved, or %d Lists; want neither", lists)
	}
	r.veleroLocations.Store(&veleroLocationsSeen{namespace: "velero",
		key: veleroLocationsKey([]unstructured.Unstructured{*minio})})
	if r.veleroLocationsMoved(ctx) || lists != 1 {
		t.Fatalf("the same locations: moved, or %d Lists; want not moved, 1 List", lists)
	}
	setMinio(t, base, "velero", "Unavailable", "AccessDenied, request 2")
	if r.veleroLocationsMoved(ctx) {
		t.Error("only Velero's message changed: moved, want not")
	}
	setMinio(t, base, "velero", "Available", "")
	if !r.veleroLocationsMoved(ctx) {
		t.Error("the location turned Available: not moved")
	}
	setMinio(t, base, "velero", "Unavailable", "AccessDenied")
	if err := base.Create(ctx, storageLocation("velero", "rgw", "", "", false)); err != nil {
		t.Fatal(err)
	}
	if !r.veleroLocationsMoved(ctx) {
		t.Error("a location added: not moved")
	}
}

// The poll asks for a reconcile through its channel when the locations
// moved, and stops with the manager.
func TestPollVeleroLocations_AsksForAReconcile(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(gateScheme(t)).
		WithObjects(storageLocation("velero", "minio", "Available", "", true)).Build()
	r := &ReleaseReconciler{Client: c, Log: logr.Discard(), veleroPoll: make(chan event.GenericEvent, 1)}
	r.veleroLocations.Store(&veleroLocationsSeen{namespace: "velero"}) // seen: none yet

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.pollVeleroLocations(ctx, 10*time.Millisecond) }()
	select {
	case <-r.veleroPoll:
	case <-time.After(5 * time.Second):
		t.Error("no reconcile asked within 5s of a location added")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("poll ended with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("the poll goes on after its context ended")
	}
}
