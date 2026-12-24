package hooks

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/engine"
)

// dedicatedIP is a Cilium cluster whose Traefik has an address from MetalLB.
func dedicatedIP(config k4allv1alpha1.ClusterConfigSpec) k4allv1alpha1.ClusterConfigSpec {
	config.Ingress.Traefik = &k4allv1alpha1.TraefikIngressConfig{DedicatedIP: "192.0.2.30", IsDefault: true}
	return config
}

// metalLBDeployment is MetalLB's controller, applied by manager.
func metalLBDeployment(manager string) *appsv1.Deployment {
	return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "metallb-system", Name: "controller",
		ManagedFields: []metav1.ManagedFieldsEntry{{Manager: manager, Operation: metav1.ManagedFieldsOperationApply, APIVersion: "apps/v1",
			FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1(`{"f:spec":{"f:replicas":{}}}`)}}}}
}

// managedClient is a fake client that gives the managedFields of its objects,
// as the API server does.
func managedClient(objs ...client.Object) client.Client {
	return fake.NewClientBuilder().WithReturnManagedFields().WithObjects(objs...).Build()
}

// gpillon/k4all#176: Cilium's LB IPAM leaves the LoadBalancer Services
// without a class to MetalLB for as long as k4all runs MetalLB, and has
// Cilium's default otherwise.
func TestCiliumHook_LBIPAMLeavesTheServicesWithoutAClassToMetalLB(t *testing.T) {
	kubeVIP := dedicatedIP(ciliumConfig(false, false))
	kubeVIP.Cluster.HA.Type = haTypeKubeVIP
	nginx := ciliumConfig(false, false)
	nginx.Ingress.Nginx = &k4allv1alpha1.NginxIngressConfig{DedicatedIP: "192.0.2.30"}

	// Its last pods still go, and Cilium does not wait for them.
	going := metalLBDeployment(engine.FieldManager)
	now := metav1.NewTime(configChange)
	going.DeletionTimestamp, going.Finalizers = &now, []string{"foregroundDeletion"}

	for _, tc := range []struct {
		name    string
		config  k4allv1alpha1.ClusterConfigSpec
		objects []client.Object
		want    interface{}
		inputs  string
	}{
		{"no dedicated IP, no MetalLB", ciliumConfig(false, false), nil, nil, ""},
		{"a dedicated IP, MetalLB not there yet", dedicatedIP(ciliumConfig(false, false)), nil, "none", ""},
		{"a dedicated IP, MetalLB there", dedicatedIP(ciliumConfig(false, false)),
			[]client.Object{metalLBDeployment(engine.FieldManager)}, "none", ""},
		{"the nginx settings of an old ClusterConfig", nginx, nil, "none", ""},
		// kube-vip announces Traefik's address, but MetalLB runs, and clears
		// what others give to a Service without a class.
		{"a dedicated IP that kube-vip announces", kubeVIP, nil, "none", ""},
		{"no dedicated IP any more, MetalLB still there", ciliumConfig(false, false),
			[]client.Object{metalLBDeployment(engine.FieldManager)}, "none", "metallb-left"},
		{"no dedicated IP any more, MetalLB being deleted", ciliumConfig(false, false), []client.Object{going}, nil, ""},
		{"a MetalLB that is not k4all's", ciliumConfig(false, false),
			[]client.Object{metalLBDeployment("kubectl-client-side-apply")}, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			h := NewCiliumHook(managedClient(append(tc.objects, kubeProxyDaemonSet())...), logr.Discard())
			values, err := h.PreInstall(ctx, "cilium", ciliumComponent, tc.config, map[string]interface{}{})
			if err != nil {
				t.Fatal(err)
			}
			if got := values["defaultLBServiceIPAM"]; got != tc.want {
				t.Errorf("defaultLBServiceIPAM = %v, want %v", got, tc.want)
			}
			expectSchemasTake(t, "cilium", values)
			if inputs, err := h.ClusterInputs(ctx, ciliumComponent, tc.config); err != nil || inputs != tc.inputs {
				t.Errorf("ClusterInputs = %q, %v; want %q", inputs, err, tc.inputs)
			}
		})
	}
}

// The operators up to v0.7.5 applied Cilium with the revisions 1 to 4 and
// without the value. Nothing else changes for a cluster whose release and
// ClusterConfig stay the same: with one of those revisions it would keep the
// applied hash it has, and never get the value.
func TestCiliumHook_ClustersFromBeforeTheLBIPAMValueApplyCiliumAgain(t *testing.T) {
	revision := NewCiliumHook(nil, logr.Discard()).ValuesRevision()
	if slices.Contains([]string{"", "1", "2", "3", "4"}, revision) {
		t.Errorf("values revision %q: an operator without defaultLBServiceIPAM had it already", revision)
	}
}

// componentOverrides.cilium wins over the hook, as for every value.
func TestCiliumHook_LBIPAMCanBeOverridden(t *testing.T) {
	values, err := ciliumPreInstall(t, dedicatedIP(ciliumConfig(false, false)), kubeProxyDaemonSet())
	if err != nil {
		t.Fatal(err)
	}
	values, err = engine.ApplyOverride(values, k4allv1alpha1.ComponentOverride{
		Values: &apiextensionsv1.JSON{Raw: []byte(`{"defaultLBServiceIPAM":"lbipam"}`)}})
	if err != nil || values["defaultLBServiceIPAM"] != "lbipam" {
		t.Errorf("defaultLBServiceIPAM = %v, %v", values["defaultLBServiceIPAM"], err)
	}
}

// Whether MetalLB is still there is never guessed: Cilium is not applied
// while it cannot be read.
func TestCiliumHook_AMetalLBThatCannotBeRead(t *testing.T) {
	ctx := context.Background()
	refused := errors.New("the API server is away")
	c := interceptor.NewClient(fake.NewClientBuilder().WithObjects(kubeProxyDaemonSet()).Build(), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Namespace == metalLBNamespace {
				return refused
			}
			return c.Get(ctx, key, obj, opts...)
		}})
	h := NewCiliumHook(c, logr.Discard())
	if _, err := h.PreInstall(ctx, "cilium", ciliumComponent, ciliumConfig(false, false), map[string]interface{}{}); !errors.Is(err, refused) {
		t.Errorf("PreInstall = %v", err)
	}
	if _, err := h.ClusterInputs(ctx, ciliumComponent, ciliumConfig(false, false)); !errors.Is(err, refused) {
		t.Errorf("ClusterInputs = %v", err)
	}
}

// ciliumOperatorPod is a pod of Deployment cilium-operator.
func ciliumOperatorPod(name string, created time.Time) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: name, UID: types.UID(name),
		CreationTimestamp: metav1.NewTime(created), Labels: map[string]string{"io.cilium/app": "operator", "name": "cilium-operator"}}}
}

// lbIPAMConfig is cilium-config with value, written at written (zero: the
// API server does not say), and restarted the value cilium-operator was last
// restarted for.
func lbIPAMConfig(value, restarted string, written time.Time) *corev1.ConfigMap {
	cm := ciliumConfigMap(map[string]string{ciliumLBIPAMKey: value}, map[string]string{})
	if restarted != "" {
		cm.Annotations[ciliumOperatorLBIPAMAnnotation] = restarted
	}
	if !written.IsZero() {
		at := metav1.NewTime(written)
		cm.ManagedFields = []metav1.ManagedFieldsEntry{{Manager: "helm", Operation: metav1.ManagedFieldsOperationUpdate, APIVersion: "v1",
			Time: &at, FieldsType: "FieldsV1", FieldsV1: metav1.NewFieldsV1(`{"f:data":{"f:default-lb-service-ipam":{}}}`)}}
	}
	return cm
}

// cilium-operator alone reads the value to allocate addresses, at its start:
// k4all restarts the pods from before the change, once, and no agent.
func TestCiliumHook_CiliumOperatorRestartsOnceForItsLBIPAM(t *testing.T) {
	// The API server's times are whole seconds: a pod of the second of the
	// write came with it, and is new.
	before, after := configChange.Add(-time.Hour), configChange
	for _, tc := range []struct {
		name string
		cm   *corev1.ConfigMap
		// left are the pods that stay; recorded is the annotation after.
		left     []string
		recorded string
	}{
		{"MetalLB came", lbIPAMConfig("none", "", configChange), []string{"agent", "new"}, "none"},
		{"MetalLB went", lbIPAMConfig("lbipam", "none", configChange), []string{"agent", "new"}, "lbipam"},
		{"nobody says when it was written", lbIPAMConfig("none", "", time.Time{}), []string{"agent"}, "none"},
		{"restarted for it already", lbIPAMConfig("none", "none", configChange), []string{"agent", "new", "old"}, "none"},
		{"the default from the start", lbIPAMConfig("lbipam", "", configChange), []string{"agent", "new", "old"}, ""},
		{"a chart without the key", ciliumConfigMap(hubbleOff, nil), []string{"agent", "new", "old"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c := managedClient(tc.cm, ciliumOperatorPod("old", before), ciliumOperatorPod("new", after), ciliumAgent("agent", before))
			h := NewCiliumHook(c, logr.Discard())
			for range 2 {
				if _, err := h.Sync(ctx, ciliumComponent, ciliumConfig(false, false)); err != nil {
					t.Fatal(err)
				}
				pods := &corev1.PodList{}
				if err := c.List(ctx, pods); err != nil {
					t.Fatal(err)
				}
				left := make([]string, 0, len(pods.Items))
				for _, p := range pods.Items {
					left = append(left, p.Name)
				}
				slices.Sort(left)
				if !slices.Equal(left, tc.left) {
					t.Errorf("pods left: %v, want %v", left, tc.left)
				}
				if got := readCiliumConfig(t, c).Annotations[ciliumOperatorLBIPAMAnnotation]; got != tc.recorded {
					t.Errorf("recorded %q, want %q", got, tc.recorded)
				}
			}
		})
	}
}

// The records k4all patches on cilium-config do not move the time its data was
// written, on a real API server: Helm writes the data under another field
// manager (the name of the operator's binary, "manager"), so each has its own
// managedFields entry. A cilium-operator pod that came with the data stays.
func TestCiliumHook_ItsRecordsDoNotMoveWhenTheDataWasWritten(t *testing.T) {
	ctx := context.Background()
	c, _ := envtestClient(t)
	ns := envtestNamespace("lb-ipam")
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
		t.Fatal(err)
	}
	cm := lbIPAMConfig("lbipam", "", time.Time{})
	cm.Namespace = ns
	helm := client.WithFieldOwner(c, "manager")
	if err := helm.Create(ctx, cm); err != nil {
		t.Fatal(err)
	}
	spec := ciliumComponent
	spec.Namespace = ns
	h := NewCiliumHook(client.WithFieldOwner(c, engine.FieldManager), logr.Discard())
	h.remember(h.ciliumConfig(ctx, spec))
	cm.Data = map[string]string{ciliumLBIPAMKey: "none"}
	if err := helm.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	pod := ciliumOperatorPod("new", time.Time{})
	pod.Namespace, pod.UID = ns, ""
	pod.Spec.Containers = []corev1.Container{{Name: "cilium-operator", Image: "example.test/cilium-operator"}}
	if err := c.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	written := dataWrittenAt(cm)

	time.Sleep(2100 * time.Millisecond) // managedFields has whole seconds
	if err := h.PostInstall(ctx, spec, ciliumConfig(false, false)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Sync(ctx, spec, ciliumConfig(false, false)); err != nil {
		t.Fatal(err)
	}

	after, err := h.ciliumConfig(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	for _, annotation := range []string{ciliumConfigChangedKeysAnnotation, ciliumOperatorLBIPAMAnnotation} {
		if after.Annotations[annotation] == "" {
			t.Errorf("%s is not recorded: %v", annotation, after.Annotations)
		}
	}
	if got := dataWrittenAt(after); written.IsZero() || !got.Equal(written) {
		t.Errorf("the data was written at %s, and at %s after the records", written, got)
	}
	left := &corev1.Pod{}
	if err := c.Get(ctx, client.ObjectKeyFromObject(pod), left); err != nil || left.DeletionTimestamp != nil {
		t.Errorf("the pod that came with the data was restarted: %v", err)
	}
}

// A cilium-operator that could not be restarted is tried again: the value is
// recorded only once it was.
func TestCiliumHook_ARestartOfCiliumOperatorThatFailsIsTriedAgain(t *testing.T) {
	ctx := context.Background()
	refused := errors.New("no")
	fail := true
	base := fake.NewClientBuilder().WithReturnManagedFields().
		WithObjects(lbIPAMConfig("none", "", configChange), ciliumOperatorPod("old", agentsStart)).Build()
	h := NewCiliumHook(interceptor.NewClient(base, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if fail {
				return refused
			}
			return c.Delete(ctx, obj, opts...)
		}}), logr.Discard())
	if _, err := h.Sync(ctx, ciliumComponent, ciliumConfig(false, false)); !errors.Is(err, refused) {
		t.Errorf("Sync = %v", err)
	}
	if got := readCiliumConfig(t, base).Annotations[ciliumOperatorLBIPAMAnnotation]; got != "" {
		t.Errorf("recorded %q before the restart", got)
	}
	fail = false
	if _, err := h.Sync(ctx, ciliumComponent, ciliumConfig(false, false)); err != nil {
		t.Fatal(err)
	}
	if got := readCiliumConfig(t, base).Annotations[ciliumOperatorLBIPAMAnnotation]; got != "none" {
		t.Errorf("recorded %q after it", got)
	}
}

// The agents need no restart for the value: no message asks for one, and a
// bridge does not wait for one. Another setting in the same apply still asks.
func TestCiliumHook_NoAgentRestartsForTheLBIPAM(t *testing.T) {
	none := with(plainConfig, ciliumLBIPAMKey, "none")
	for name, tc := range map[string]struct {
		data map[string]string
		asks bool
	}{
		"the value alone":     {none, false},
		"and another setting": {with(none, "enable-hubble", "true"), true},
	} {
		t.Run(name, func(t *testing.T) {
			l := newCiliumLab(t, recordedConfig(with(plainConfig, ciliumLBIPAMKey, "lbipam")), agentOn("n1", "a", agentsStart))
			l.writtenAt = agentsStart.Add(-time.Hour)
			l.writes(tc.data)
			l.records()
			_, err := l.h.Sync(context.Background(), ciliumComponent, ciliumConfig(false, false))
			var waiting Waiting
			if errors.As(err, &waiting) != tc.asks || (err != nil && !tc.asks) {
				t.Errorf("Sync = %v, asks for the agents' restart: want %t", err, tc.asks)
			}

			l.now = l.now.Add(time.Hour)
			l.writes(with(tc.data, ciliumDevicesKey, "br0", ciliumForceDetectionKey, "true"), "br0")
			l.records()
			want := CiliumToRestart
			if tc.asks {
				want = CiliumWaits
			}
			if got := l.wait("n1"); got.Step != want {
				t.Errorf("a bridge after it: %+v, want %q", got, want)
			}
		})
	}
}
