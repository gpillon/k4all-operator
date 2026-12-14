package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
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
	expectVeleroReady(t, cond, set, metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroInstalling,
		"velero is Failed: helm install: timed out")

	cond, set = veleroReady(t, config, veleroInRelease("velero", "", ""))
	expectVeleroReady(t, cond, set, metav1.ConditionFalse, k4allv1alpha1.ReasonVeleroInstalling, "velero is Pending")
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

// The reconcile comes back soon while Velero comes up, and at the resync
// while it waits on a person (no location, none Available, not in the
// release) or is True.
func TestVeleroComingUp(t *testing.T) {
	for reason, want := range map[string]bool{
		k4allv1alpha1.ReasonVeleroInstalling:                  true,
		k4allv1alpha1.ReasonVeleroCheckFailed:                 true,
		k4allv1alpha1.ReasonVeleroServerUnavailable:           true,
		k4allv1alpha1.ReasonVeleroNodeAgentsNotReady:          true,
		k4allv1alpha1.ReasonVeleroNotInRelease:                false,
		k4allv1alpha1.ReasonVeleroNoStorageLocation:           false,
		k4allv1alpha1.ReasonVeleroStorageLocationsUnavailable: false,
	} {
		conds := []metav1.Condition{{Type: k4allv1alpha1.ConditionVeleroReady, Status: metav1.ConditionFalse, Reason: reason}}
		if got := veleroComingUp(conds); got != want {
			t.Errorf("%s: coming up %v, want %v", reason, got, want)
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
