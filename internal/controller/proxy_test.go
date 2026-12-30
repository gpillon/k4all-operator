package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"helm.sh/helm/v3/pkg/action"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/controller/hooks"
	"github.com/gpillon/k4all-operator/internal/egress"
	"github.com/gpillon/k4all-operator/internal/egress/proxytest"
	"github.com/gpillon/k4all-operator/internal/engine"
	"github.com/gpillon/k4all-operator/internal/upgradegraph"
)

func proxyOf(url string) *k4allv1alpha1.ProxyConfig {
	return &k4allv1alpha1.ProxyConfig{HTTPProxy: url, HTTPSProxy: url}
}

// olderOperatorsHash is the appliedHash of an operator that hashed hashed, a
// form of config, with the values that a hook reads from the cluster mixed in.
func olderOperatorsHash(t *testing.T, r *ReleaseReconciler, name string, spec k4allv1alpha1.ComponentSpec,
	config, hashed k4allv1alpha1.ClusterConfigSpec) string {
	t.Helper()
	hash := r.hashInputs(name, spec, config, nil, hashed)
	reader, ok := r.hookReg.Get(name).(hooks.ClusterInputs)
	if !ok || name == "cdi" { // CDI's hook read nothing
		return hash
	}
	inputs, err := reader.ClusterInputs(context.Background(), spec, config)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if inputs == "" {
		return hash
	}
	sum := sha256.Sum256([]byte(hash + "\n" + inputs))
	return hex.EncodeToString(sum[:])
}

// The hashes of operator v0.8.x, as it computed them, for a cluster without a
// proxy: spec.proxy absent, and with its three fields empty, which is what
// k4all writes into every ClusterConfig. Each is taken over: otherwise the
// upgrade would apply every component of every cluster again.
func TestAppliedHash_WithoutAProxyTheOneOfV08IsTakenOver(t *testing.T) {
	const absent = "0025ab6f2e7933dc1bcb7b0a52adace477c9629189eb35abed57aa046f060108"
	const empty = "10153221052b4cf9c4c56a51668dc8c55d41b56c810b336e780fd1efd69fe23e"
	r := &ReleaseReconciler{Log: logr.Discard()}
	r.hookReg = hooks.NewRegistry(fake.NewClientBuilder().WithScheme(gateScheme(t)).Build(), logr.Discard())
	var config k4allv1alpha1.ClusterConfigSpec
	config.Networking.CNI.Type = calicoCNI
	config.Features.Virt.Enabled = true
	spec := k4allv1alpha1.ComponentSpec{Type: "helm", Version: "1.0.0"}
	noProxyAlone := &k4allv1alpha1.ProxyConfig{NoProxy: "10.0.0.0/8"}

	compared := 0
	for _, name := range hookedComponents {
		for _, tc := range []struct {
			proxy *k4allv1alpha1.ProxyConfig
			want  string
		}{{nil, absent}, {&k4allv1alpha1.ProxyConfig{}, empty}, {noProxyAlone, ""}} {
			config.Proxy = tc.proxy
			v08 := olderOperatorsHash(t, r, name, spec, config, config) // with spec.proxy as it was
			_, older, err := r.appliedHashWithInputs(context.Background(), name, spec, config, nil)
			if err != nil || !slices.Contains(older, v08) {
				t.Errorf("%s with proxy %+v: older hashes %q, %v; want the one of v0.8 among them, %s", name, tc.proxy, older, err, v08)
			}
			// A values revision is in the hash, and changes on purpose.
			if _, revised := r.hookReg.Get(name).(hooks.ValuesRevisioner); !revised && tc.want != "" {
				compared++
				if got := r.hashInputs(name, spec, config, nil, config); got != tc.want {
					t.Errorf("%s with proxy %+v: the hash of v0.8 is %s here, want %s", name, tc.proxy, got, tc.want)
				}
			}
		}
	}
	if compared == 0 {
		t.Error("no hash was compared with one that v0.8 wrote")
	}
}

// The proxy says how the operator downloads, not what: a component applied
// under one, by this operator or by v0.8.x, is not applied again for another,
// nor for none. CDI alone is, whose CR has it.
func TestAppliedHash_AChangeOfTheProxyAppliesOnlyCDIAgain(t *testing.T) {
	r := &ReleaseReconciler{Log: logr.Discard()}
	r.hookReg = hooks.NewRegistry(fake.NewClientBuilder().WithScheme(gateScheme(t)).Build(), logr.Discard())
	spec := k4allv1alpha1.ComponentSpec{Type: "helm", Version: "1.0.0"}
	one, two := proxyOf("http://operator:pa55word@one.example.com:3128"), proxyOf("http://two.example.com:3128")
	with := func(proxy *k4allv1alpha1.ProxyConfig, rollout *k4allv1alpha1.NodeRollout) k4allv1alpha1.ClusterConfigSpec {
		var config k4allv1alpha1.ClusterConfigSpec
		config.Networking.CNI.Type = calicoCNI
		config.Proxy = proxy
		config.Nodes = &k4allv1alpha1.NodesConfig{Rollout: rollout}
		return config
	}
	hashOf := func(name string, config k4allv1alpha1.ClusterConfigSpec) (string, []string) {
		t.Helper()
		hash, older, err := r.appliedHashWithInputs(context.Background(), name, spec, config, nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return hash, older
	}

	for _, name := range hookedComponents {
		for _, change := range []struct {
			what     string
			from, to *k4allv1alpha1.ProxyConfig
			by       string // the operator that applied it: this one, or an older one
		}{
			{"a proxy where the field was absent", nil, one, ""}, {"a proxy where the fields were empty", &k4allv1alpha1.ProxyConfig{}, one, ""},
			{"another proxy", one, two, ""}, {"none any more", one, &k4allv1alpha1.ProxyConfig{}, ""}, {"the field removed", one, nil, ""},
			{"the update with a proxy", one, one, "v0.8"}, {"a proxy where the fields were empty", &k4allv1alpha1.ProxyConfig{}, one, "v0.8"},
			{"the update with a proxy", one, one, "v0.6"}, {"a proxy where the fields were empty", &k4allv1alpha1.ProxyConfig{}, one, "v0.6"},
		} {
			for _, rollout := range []*k4allv1alpha1.NodeRollout{nil, {Paused: true}} {
				before := with(change.from, rollout)
				applied, _ := hashOf(name, before)
				switch change.by { // what each hashed: see olderHookedConfigs
				case "v0.8":
					applied = olderOperatorsHash(t, r, name, spec, before, with(change.from, nil))
				case "v0.6":
					applied = olderOperatorsHash(t, r, name, spec, before, before)
				}
				st := k4allv1alpha1.ComponentStatus{AppliedHash: applied}
				hash, older := hashOf(name, with(change.to, rollout))
				adoptOlderHash(&st, hash, older)
				if again := st.AppliedHash != hash; again != (name == "cdi") {
					t.Errorf("%s, %s (rollout %+v, applied by %q): applied again: %t", name, change.what, rollout, change.by, again)
				}
			}
		}
	}
}

// setProxy writes spec.proxy of the ClusterConfig.
func setProxy(t *testing.T, c client.Client, proxy *k4allv1alpha1.ProxyConfig) {
	t.Helper()
	cc := &k4allv1alpha1.ClusterConfig{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: "k4all-cluster-config"}, cc); err != nil {
		t.Fatal(err)
	}
	cc.Spec.Proxy = proxy
	if err := c.Update(context.Background(), cc); err != nil {
		t.Fatal(err)
	}
}

// A cluster whose only way out is a proxy, from its installation: the
// components come through it, and CDI's importers get it. Then spec.proxy
// changes, step by step, under the same reconciler: only CDI is applied
// again, and what an admin writes into importProxy stays.
func TestReconcile_AClusterBehindAProxy(t *testing.T) {
	const objects = `apiVersion: v1
kind: ConfigMap
metadata: {name: behind-a-proxy, namespace: default}
data: {a: b}
`
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServer(http.Dir("testdata/upstream")))
	mux.HandleFunc("/nmstate.yaml", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(objects)) })
	charts := t.TempDir()
	mux.Handle("/charts/", http.StripPrefix("/charts/", http.FileServer(http.Dir(charts))))
	place := httptest.NewServer(mux)
	t.Cleanup(place.Close)
	hosts := map[string]string{"downloads.example:80": strings.TrimPrefix(place.URL, "http://")}
	one, two, env := proxytest.New(t, hosts), proxytest.New(t, hosts), proxytest.New(t, hosts)
	const base = "http://downloads.example"
	writeTakeoverRepo(t, charts, base+"/charts")
	const cdiAsked, nmstateAsked = "GET " + base + "/cdi/v1.66.1/cdi-cr.yaml", "GET " + base + "/nmstate.yaml"
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
		t.Setenv(name, "")
	}

	c, r := componentOnEnvtest(t, "cdi", k4allv1alpha1.ComponentSpec{Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1.66.1",
		Sources: []string{base + "/cdi/{{ version }}/cdi-cr.yaml"}, Namespace: "cdi"}, k4allv1alpha1.ComponentStatus{})
	setComponent(t, c, "nmstate", k4allv1alpha1.ComponentSpec{Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1", Sources: []string{base + "/nmstate.yaml"}})
	setVirt(t, c, nil)
	cdiCR.deleteOnCleanup(t, c)
	t.Cleanup(func() {
		_ = c.Delete(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "behind-a-proxy", Namespace: "default"}})
	})
	setComponent(t, c, "probe", k4allv1alpha1.ComponentSpec{Type: k4allv1alpha1.ComponentTypeHelm, Namespace: takeoverNamespace,
		Version: takeoverVersion, Repo: base + "/charts", Chart: takeoverChart})
	ensureNamespace(t, c, takeoverNamespace)

	// The operator's clients, Helm's too, as cmd/main.go makes them.
	direct, err := egress.WithoutProxy(r.RestConfig)
	if err != nil {
		t.Fatal(err)
	}
	r.RestConfig = direct
	if r.Client, err = NewClient(direct, client.Options{Scheme: r.Scheme}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = action.NewUninstall(helmAs(t, direct, helmCLI)).Run("probe")
		_ = os.RemoveAll(filepath.Join(os.TempDir(), "k4all-helm-cache", takeoverChart))
	})

	login := one.WantLogin("operator", "pa55word")
	importProxy := func(step string, want map[string]string) {
		t.Helper()
		got, _, err := unstructured.NestedStringMap(cdiCR.get(t, c).Object, "spec", "config", "importProxy")
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"HTTPProxy", "HTTPSProxy", "noProxy", "trustedCAProxy"} {
			if got[name] != want[name] {
				t.Errorf("%s: importProxy %s is %q, want %q", step, name, got[name], want[name])
			}
		}
	}
	const noProxy = "127.0.0.1,localhost,.svc,.cluster.local,10.96.0.0/16,10.100.0.0/18" // with Calico's pods
	installed := func(step string) {
		t.Helper()
		reconcileProbe(t, r)
		for _, name := range []string{"cdi", "nmstate", "probe"} {
			if st := componentStatus(t, c, name); st.InstalledVersion == "" || st.State == k4allv1alpha1.ComponentStateFailed {
				t.Fatalf("%s: %s is %s (%s)", step, name, st.State, st.Message)
			}
		}
	}

	setProxy(t, c, proxyOf(login))
	installed("the installation")
	one.WantAsked(t, "the installation", cdiAsked, nmstateAsked, "GET "+base+"/charts/index.yaml",
		"GET "+base+"/charts/"+takeoverChart+"-"+takeoverVersion+".tgz")
	importProxy("the installation", map[string]string{"HTTPProxy": login, "HTTPSProxy": login, "noProxy": noProxy})

	reconcileProbe(t, r)
	one.WantAsked(t, "nothing changed")
	const readable = "every account of the cluster can read them in the CDIConfig"
	if st := componentStatus(t, c, "cdi"); !strings.HasPrefix(st.Message, engine.InstalledMessage+". ") ||
		!strings.Contains(st.Message, readable) || strings.Contains(st.Message, "pa55word") {
		t.Errorf("a proxy with a password: cdi says %q, want that %s", st.Message, readable)
	}

	setProxy(t, c, proxyOf(two.URL))
	installed("another proxy")
	one.WantAsked(t, "another proxy: the one before")
	if asked := two.Asked(); !slices.Equal(asked, []string{cdiAsked}) {
		t.Errorf("another proxy: asked %q, want CDI alone", asked)
	}
	if st := componentStatus(t, c, "cdi"); st.Message != engine.InstalledMessage {
		t.Errorf("a proxy without a password: cdi says %q", st.Message)
	}
	importProxy("another proxy", map[string]string{"HTTPProxy": two.URL, "HTTPSProxy": two.URL, "noProxy": noProxy})

	// The admin's own address for https, and the certificate authority that
	// k4all does not know of, stay, whatever spec.proxy says.
	const mine = "http://images.example.com:8080"
	cdiCR.patchByHand(t, c, `{"spec":{"config":{"importProxy":{"HTTPSProxy":"`+mine+`","trustedCAProxy":"site-ca"}}}}`)
	setProxy(t, c, proxyOf(login))
	installed("a field of the admin's")
	importProxy("a field of the admin's", map[string]string{"HTTPProxy": login, "HTTPSProxy": mine, "noProxy": noProxy, "trustedCAProxy": "site-ca"})

	// No proxy in the ClusterConfig: what k4all wrote goes, and the
	// operator takes the one of its environment.
	one.Asked()
	t.Setenv("HTTP_PROXY", env.URL)
	setProxy(t, c, &k4allv1alpha1.ProxyConfig{})
	installed("no proxy")
	importProxy("no proxy", map[string]string{"HTTPSProxy": mine, "trustedCAProxy": "site-ca"})
	one.WantAsked(t, "no proxy: the one before")
	if asked := env.Asked(); !slices.Equal(asked, []string{cdiAsked}) {
		t.Errorf("no proxy: that of the environment was asked %q, want CDI alone", asked)
	}

	// The importProxy is the admin's alone: spec.proxy does not concern CDI.
	setProxy(t, c, proxyOf(two.URL))
	installed("an importProxy of the admin's")
	importProxy("an importProxy of the admin's", map[string]string{"HTTPSProxy": mine, "trustedCAProxy": "site-ca"})
	two.WantAsked(t, "an importProxy of the admin's")
}

// A component that failed for the proxy is tried at once with another one,
// and neither its status nor its hash has the password.
func TestReconcile_ARepairedProxyIsTriedAtOnce(t *testing.T) {
	place := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("apiVersion: v1\nkind: ConfigMap\nmetadata: {name: repaired, namespace: default}\n"))
	}))
	t.Cleanup(place.Close)
	proxy := proxytest.New(t, map[string]string{"downloads.example:80": strings.TrimPrefix(place.URL, "http://")})
	right := proxy.WantLogin("operator", "pa55word")
	c, r := componentOnEnvtest(t, "nmstate", k4allv1alpha1.ComponentSpec{Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1",
		Sources: []string{"http://downloads.example/a.yaml"}}, k4allv1alpha1.ComponentStatus{})
	t.Cleanup(func() {
		_ = c.Delete(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "repaired", Namespace: "default"}})
	})
	setProxy(t, c, proxyOf(strings.Replace(right, "pa55word", "an0ther", 1)))

	for range 2 {
		reconcileProbe(t, r)
	}
	proxy.Asked()
	reconcileProbe(t, r)
	proxy.WantAsked(t, "right after two tries that failed")
	st := componentStatus(t, c, "nmstate")
	if st.State != k4allv1alpha1.ComponentStateFailed || !strings.Contains(st.Message, "through the proxy "+proxy.Host()) || strings.Contains(st.Message, "an0ther") {
		t.Errorf("the status is %s (%s), want Failed with the host of the proxy alone", st.State, st.Message)
	}

	setProxy(t, c, proxyOf(right))
	reconcileProbe(t, r)
	if st := componentStatus(t, c, "nmstate"); st.State != k4allv1alpha1.ComponentStateInstalled {
		t.Errorf("with the right password: %s (%s), want Installed at once", st.State, st.Message)
	}
}

// countingGraph is a graph that cannot be read, and counts who asks.
type countingGraph struct{ asked atomic.Int32 }

func (g *countingGraph) Get(context.Context, string) (*upgradegraph.Graph, error) {
	g.asked.Add(1)
	return nil, errors.New("no way out")
}
func (g *countingGraph) Reread(ctx context.Context, url string) (*upgradegraph.Graph, error) {
	return g.Get(ctx, url)
}

// The graph is read again as soon as the proxy changes, and not for another
// change of the ClusterConfig.
func TestClusterUpgrade_ReadsTheGraphAgainWhenTheProxyChanges(t *testing.T) {
	s := gateScheme(t)
	b := newUpgradeTestbed(t, upgradeNode("px-cp", "bootstrap", imageRelease))
	b.releaseManifest(clusterPatch)
	cc := &k4allv1alpha1.ClusterConfig{ObjectMeta: metav1.ObjectMeta{Name: "k4all-cluster-config"},
		Spec: k4allv1alpha1.ClusterConfigSpec{Networking: k4allv1alpha1.NetworkingConfig{CNI: k4allv1alpha1.CNIConfig{Type: calicoCNI}}}}
	createAll(t, b.c, cc)

	mgr, err := ctrl.NewManager(envtestConfig(t), ctrl.Options{Scheme: s, Metrics: metricsserver.Options{BindAddress: "0"},
		Controller: ctrlconfig.Controller{SkipNameValidation: ptr.To(true)}})
	if err != nil {
		t.Fatal(err)
	}
	graphs := &countingGraph{}
	r := &ClusterUpgradeReconciler{Client: mgr.GetClient(), Scheme: s, APIReader: mgr.GetAPIReader(),
		Graphs: graphs, Self: types.NamespacedName{Namespace: "default", Name: "k4all-operator"}}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = mgr.Start(ctx) }()
	if err := b.c.Create(ctx, &k4allv1alpha1.ClusterUpgrade{ObjectMeta: metav1.ObjectMeta{Name: k4allv1alpha1.ClusterUpgradeName}}); client.IgnoreAlreadyExists(err) != nil {
		t.Fatal(err)
	}
	// quiet returns how often the graph was read once nobody asks any more.
	quiet := func() int32 {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
			before := graphs.asked.Load()
			time.Sleep(time.Second)
			if before > 0 && graphs.asked.Load() == before {
				return before
			}
		}
		t.Fatal("the graph is read again and again")
		return 0
	}

	before := quiet()
	cc.Spec.Features.Virt.Enabled = true
	if err := b.c.Update(ctx, cc); err != nil {
		t.Fatal(err)
	}
	if after := quiet(); after != before {
		t.Errorf("read %d times for a change of the features, want none", after-before)
	}
	setProxy(t, b.c, proxyOf("http://proxy.example.com:3128"))
	for deadline := time.Now().Add(10 * time.Second); graphs.asked.Load() == before; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the graph is not read again although the proxy changed")
		}
	}
}
