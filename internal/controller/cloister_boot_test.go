package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

const cloisterBootNS = "cloister-boot-walk"

// The files of a Cloister release, cut down. ConfigMaps stand in for its
// Deployments: "controller" is in both files under one name, "rights" only
// with hosted clusters, "boot" is the boot server's own.
const (
	cloisterClusterFile = `apiVersion: v1
kind: Namespace
metadata: {name: cloister-boot-walk}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: controller, namespace: cloister-boot-walk, labels: {app.kubernetes.io/component: controller}}
data: {hosted-clusters: "true", image: cloister}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: rights, namespace: cloister-boot-walk, labels: {app.kubernetes.io/component: controller}}
`
	cloisterBootAloneFile = `apiVersion: v1
kind: Namespace
metadata: {name: cloister-boot-walk}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: controller, namespace: cloister-boot-walk, labels: {app.kubernetes.io/component: controller}}
data: {hosted-clusters: "false"}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: boot, namespace: cloister-boot-walk, labels: {app.kubernetes.io/component: boot}}
`
)

// cloisterBootWalk is a cluster on a release with Cloister, and with its boot
// server when bootVersion is set. Only v1 of Cloister has the boot server's file.
func cloisterBootWalk(t *testing.T, bootVersion string) *bootWalk {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/cloister-cluster.yaml":
			_, _ = w.Write([]byte(cloisterClusterFile))
		case "/v1/cloister-boot-alone.yaml":
			_, _ = w.Write([]byte(cloisterBootAloneFile))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	components := cloisterComponents()
	cloister := components["cloister"]
	cloister.InlineManifests, cloister.Source = nil, srv.URL+"/{{ version }}/cloister-cluster.yaml"
	components["cloister"] = cloister
	if bootVersion != "" {
		components["cloister-boot"] = k4allv1alpha1.ComponentSpec{
			Type: k4allv1alpha1.ComponentTypeManifest, Version: bootVersion, FeatureGate: "cloisterBootServer",
			DependsOn: []string{"cloister"}, Source: srv.URL + "/{{ version }}/cloister-boot-alone.yaml",
		}
	}

	withTestCRD(t, "cloister-cut-down.yaml", "hostedclusters.cloister.magesgate.com")
	cfg, s := envtestConfig(t), gateScheme(t)
	c, err := client.New(cfg, client.Options{Scheme: s})
	if err != nil {
		t.Fatal(err)
	}
	createAll(t, c,
		&k4allv1alpha1.ClusterConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "k4all-cluster-config"},
			Spec: k4allv1alpha1.ClusterConfigSpec{
				Networking: k4allv1alpha1.NetworkingConfig{CNI: k4allv1alpha1.CNIConfig{Type: "calico"}},
			},
		},
		&k4allv1alpha1.ReleaseManifest{
			ObjectMeta: metav1.ObjectMeta{Name: "k4all"}, Spec: k4allv1alpha1.ReleaseManifestSpec{Components: components},
		})
	t.Cleanup(func() {
		for _, name := range []string{"controller", "rights", "boot"} {
			_ = c.Delete(context.Background(), cloisterMap(name))
		}
		_ = c.Delete(context.Background(), componentObject("cloister-engine"))
	})
	return &bootWalk{t: t, c: c, r: &ReleaseReconciler{Client: c, Scheme: s, RestConfig: cfg, Log: logr.Discard()}}
}

func cloisterMap(name string) *corev1.ConfigMap {
	return &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cloisterBootNS}}
}

type bootWalk struct {
	t *testing.T
	c client.Client
	r *ReleaseReconciler
}

// turn sets the two switches of features.cloister and reconciles once.
func (w *bootWalk) turn(hosted, boot bool) {
	w.t.Helper()
	config := w.config()
	config.Spec.Features.Cloister = &k4allv1alpha1.CloisterConfig{
		Enabled: hosted, BootServer: &k4allv1alpha1.CloisterBootServerConfig{Enabled: boot},
	}
	if err := w.c.Update(context.Background(), config); err != nil {
		w.t.Fatal(err)
	}
	reconcileProbe(w.t, w.r)
}

func (w *bootWalk) config() *k4allv1alpha1.ClusterConfig {
	w.t.Helper()
	config := &k4allv1alpha1.ClusterConfig{}
	if err := w.c.Get(context.Background(), client.ObjectKey{Name: "k4all-cluster-config"}, config); err != nil {
		w.t.Fatal(err)
	}
	return config
}

// expect checks the state of the three components, "" for Skipped, and which
// of Cloister's objects are there: hosted is the controller's, "" for none.
func (w *bootWalk) expect(step string, installed []string, hosted string, there ...string) {
	w.t.Helper()
	for _, name := range []string{"cloister-engine", "cloister", "cloister-boot"} {
		want := k4allv1alpha1.ComponentStateSkipped
		for _, i := range installed {
			if i == name {
				want = k4allv1alpha1.ComponentStateInstalled
			}
		}
		if st := componentStatus(w.t, w.c, name); st.State != want {
			w.t.Errorf("%s: %s is %s (%s), want %s", step, name, st.State, st.Message, want)
		}
	}
	if hosted != "" {
		there = append(there, "controller")
		if got := w.get("controller").Data["hosted-clusters"]; got != hosted {
			w.t.Errorf("%s: the controller has hosted clusters %q, want %q", step, got, hosted)
		}
	}
	for _, name := range []string{"controller", "rights", "boot"} {
		want := false
		for _, n := range there {
			want = want || n == name
		}
		if got := w.get(name).UID != ""; got != want {
			w.t.Errorf("%s: %s there %v, want %v", step, name, got, want)
		}
	}
}

func (w *bootWalk) get(name string) *corev1.ConfigMap {
	w.t.Helper()
	m := cloisterMap(name)
	if err := w.c.Get(context.Background(), client.ObjectKeyFromObject(m), m); err != nil && !apierrors.IsNotFound(err) {
		w.t.Fatal(err)
	}
	return m
}

func cloisterObject(kind, namespace, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("cloister.magesgate.com/v1alpha1")
	u.SetKind(kind)
	u.SetNamespace(namespace)
	u.SetName(name)
	return u
}

// metalOn is spec.metal.enabled of Cloister's own settings.
func (w *bootWalk) metalOn() bool {
	w.t.Helper()
	settings := cloisterObject("CloisterConfig", "", "cloister")
	if err := w.c.Get(context.Background(), client.ObjectKeyFromObject(settings), settings); err != nil {
		w.t.Fatal(err)
	}
	on, _, _ := unstructured.NestedBool(settings.Object, "spec", "metal", "enabled")
	return on
}

// says checks what the condition of the boot server says of hosted clusters.
func (w *bootWalk) says(step, want string) {
	w.t.Helper()
	cond := meta.FindStatusCondition(w.config().Status.Conditions, k4allv1alpha1.ConditionCloisterBootServerReady)
	if cond == nil || cond.Status != metav1.ConditionTrue || !strings.HasSuffix(cond.Message, want) {
		w.t.Errorf("%s: CloisterBootServerReady is %+v, want True and %q", step, cond, want)
	}
}

// The boot server alone, hosted clusters turned on, off again, and all of it
// off: the boot server, the hosts, the boot media and the certificate are the
// same objects all along, untouched, and the engine is there only with hosted
// clusters.
func TestReconcile_CloisterBootServerAloneAndBesideHostedClusters(t *testing.T) {
	w := cloisterBootWalk(t, "v1")
	ctx := context.Background()

	w.turn(false, true)
	w.expect("alone", []string{"cloister-boot"}, "false", "boot")
	if err := w.c.Get(ctx, client.ObjectKeyFromObject(componentObject("cloister-engine")), &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
		t.Errorf("alone: the engine's objects: get = %v, want none", err)
	}
	if cond := meta.FindStatusCondition(w.config().Status.Conditions, k4allv1alpha1.ConditionCloisterBootServerReady); cond == nil ||
		cond.Status != metav1.ConditionTrue {
		t.Errorf("alone: CloisterBootServerReady is %+v, want True", cond)
	}
	if !w.metalOn() {
		t.Error("alone: bare metal is off in Cloister's settings")
	}

	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "cloister-boot-ca", Namespace: cloisterBootNS}}
	host, media := cloisterObject("Host", cloisterBootNS, "m1"), cloisterObject("BootMedia", cloisterBootNS, "rack-a")
	createAll(t, w.c, secret, host, media)
	admins := []client.Object{secret, host, media, w.get("boot")}
	untouched := func(step string) {
		t.Helper()
		for _, was := range admins {
			now := was.DeepCopyObject().(client.Object)
			if err := w.c.Get(ctx, client.ObjectKeyFromObject(was), now); err != nil {
				t.Errorf("%s: %s: %v", step, was.GetName(), err)
			} else if now.GetUID() != was.GetUID() || now.GetResourceVersion() != was.GetResourceVersion() {
				t.Errorf("%s: %s was changed", step, was.GetName())
			}
		}
	}
	controller := w.get("controller").UID
	all := []string{"cloister-engine", "cloister", "cloister-boot"}

	w.turn(true, true)
	w.expect("both", all, "true", "boot", "rights")
	untouched("both")

	// Nothing holds Cloister: it goes in the pass of the edit, and the
	// controller has to lose its rights and hosted clusters all the same.
	w.turn(false, true)
	reconcileProbe(t, w.r)
	w.expect("alone, at once", []string{"cloister-boot"}, "false", "boot")
	untouched("alone, at once")
	w.turn(true, true)
	w.expect("both once more", all, "true", "boot", "rights")

	hosted := cloisterObject("HostedCluster", "", "demo")
	createAll(t, w.c, hosted)
	w.turn(false, true)
	w.expect("held by a hosted cluster", all, "true", "boot", "rights")
	if st := componentStatus(t, w.c, "cloister-engine"); !strings.HasPrefix(st.Message, "uninstall refused: cloister: HostedCluster demo exists") {
		t.Errorf("held: cloister-engine says %q, want the refusal", st.Message)
	}
	untouched("held by a hosted cluster")
	w.says("held by a hosted cluster", "runs beside the hosted clusters")

	if err := deleteNow(w.c, hosted); err != nil {
		t.Fatal(err)
	}
	reconcileProbe(t, w.r)
	w.expect("alone again", []string{"cloister-boot"}, "false", "boot")
	untouched("alone again")
	w.says("alone again", "runs without hosted clusters")
	if got := w.get("controller"); got.UID != controller || got.Data["image"] != "" {
		t.Errorf("alone again: the controller was made anew, or keeps what it had for hosted clusters: %v", got.Data)
	}

	w.turn(false, false)
	admins = admins[:3]
	w.expect("off", nil, "")
	untouched("off")
	ns := &corev1.Namespace{}
	if err := w.c.Get(ctx, client.ObjectKey{Name: cloisterBootNS}, ns); err != nil || ns.DeletionTimestamp != nil {
		t.Errorf("off: the namespace with the hosts is gone or going (%v)", err)
	}
	if cond := meta.FindStatusCondition(w.config().Status.Conditions, k4allv1alpha1.ConditionCloisterBootServerReady); cond != nil {
		t.Errorf("off: CloisterBootServerReady is still %+v", cond)
	}
}

// The boot server turned off beside hosted clusters takes only its own
// objects, also when both go off while a hosted cluster holds Cloister.
func TestReconcile_CloisterBootServerGoesAlone(t *testing.T) {
	w := cloisterBootWalk(t, "v1")
	w.turn(true, true)
	hosted, both := []string{"cloister-engine", "cloister"}, []string{"cloister-engine", "cloister", "cloister-boot"}

	w.turn(true, false)
	w.expect("boot server off", hosted, "true", "rights")
	if w.metalOn() {
		t.Error("boot server off: bare metal is still on in Cloister's settings")
	}

	w.turn(true, true)
	w.expect("on again", both, "true", "rights", "boot")
	createAll(t, w.c, cloisterObject("HostedCluster", "", "demo"))
	w.turn(false, false)
	w.expect("both off, held", hosted, "true", "rights")
}

// The setting on a release whose Cloister cannot run the boot server alone:
// nothing is installed, and the condition says what is missing.
func TestReconcile_CloisterBootServerNotInTheRelease(t *testing.T) {
	w := cloisterBootWalk(t, "")
	w.turn(false, true)
	for _, name := range []string{"cloister-engine", "cloister"} {
		if st := componentStatus(t, w.c, name); st.State != k4allv1alpha1.ComponentStateSkipped {
			t.Errorf("%s is %s, want Skipped", name, st.State)
		}
	}
	cond := meta.FindStatusCondition(w.config().Status.Conditions, k4allv1alpha1.ConditionCloisterBootServerReady)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != k4allv1alpha1.ReasonCloisterBootServerNotInRelease ||
		!strings.Contains(cond.Message, "has no component cloister-boot") || !strings.Contains(cond.Message, "(v1)") {
		t.Errorf("CloisterBootServerReady is %+v, want False, NotInRelease, with what is missing", cond)
	}
	on := w.config().Spec
	if got := appliedConfig(on, map[string]k4allv1alpha1.ComponentSpec{}); got.Features.Cloister.BootServer != nil {
		t.Error("Headlamp would get Cloister's console with nothing behind it")
	}
	if on.Features.Cloister.BootServer == nil {
		t.Error("the ClusterConfig itself was changed")
	}
}

// A component that names a Cloister without the file: nothing is applied.
func TestReconcile_CloisterBootServerOfAnOldCloister(t *testing.T) {
	w := cloisterBootWalk(t, "v0")
	w.turn(false, true)
	if st := componentStatus(t, w.c, hooks.CloisterBootComponent); st.State != k4allv1alpha1.ComponentStateFailed {
		t.Errorf("cloister-boot is %s (%s), want Failed", st.State, st.Message)
	}
	if w.get("controller").UID != "" || w.get("boot").UID != "" {
		t.Error("a part of the boot server was applied")
	}
	cond := meta.FindStatusCondition(w.config().Status.Conditions, k4allv1alpha1.ConditionCloisterBootServerReady)
	if cond == nil || cond.Reason != k4allv1alpha1.ReasonCloisterBootServerInstallFailed || !strings.Contains(cond.Message, "cloister-boot-alone.yaml") {
		t.Errorf("CloisterBootServerReady is %+v, want InstallFailed with the file that is missing", cond)
	}
}

// The new field reaches Go code as sent, and a Go client adds none.
func TestCloisterAPI_BootServer(t *testing.T) {
	c := envtestClient(t)
	ctx := context.Background()
	sent := minimalClusterConfig("")
	sent.SetGenerateName("cloister-boot-api-")
	if err := unstructured.SetNestedMap(sent.Object, map[string]interface{}{"enabled": true}, cloisterPath...); err != nil {
		t.Fatal(err)
	}
	createAll(t, c, sent)
	typed := &k4allv1alpha1.ClusterConfig{}
	if err := c.Get(ctx, types.NamespacedName{Name: sent.GetName()}, typed); err != nil {
		t.Fatal(err)
	}
	if typed.Spec.Features.Cloister.BootServer != nil {
		t.Errorf("a boot server nobody asked for: %+v", typed.Spec.Features.Cloister.BootServer)
	}
	if err := c.Update(ctx, typed); err != nil {
		t.Fatal(err)
	}
	got := readBack(t, c, sent)
	if v, found, _ := unstructured.NestedFieldNoCopy(got.Object, append(cloisterPath, "bootServer")...); found {
		t.Errorf("a Go client update wrote bootServer: %v", v)
	}
	if err := unstructured.SetNestedField(got.Object, true, append(cloisterPath, "bootServer", "enabled")...); err != nil {
		t.Fatal(err)
	}
	if err := c.Update(ctx, got); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, types.NamespacedName{Name: sent.GetName()}, typed); err != nil {
		t.Fatal(err)
	}
	if b := typed.Spec.Features.Cloister.BootServer; b == nil || !b.Enabled {
		t.Errorf("bootServer decoded %+v, want enabled", b)
	}
}
