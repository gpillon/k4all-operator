package engine

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"helm.sh/helm/v3/pkg/repo"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/egress"
	"github.com/gpillon/k4all-operator/internal/egress/proxytest"
)

// TestMain makes the certificate of httptest's servers, which is for
// example.com, one that the system trusts, and takes the proxies of the
// machine away: Go reads both once, at the first use.
func TestMain(m *testing.M) {
	os.Exit(func() int {
		dir, err := os.MkdirTemp("", "engine-test")
		if err != nil {
			panic(err)
		}
		defer func() { _ = os.RemoveAll(dir) }()
		server := httptest.NewTLSServer(nil)
		certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
		server.Close()
		file := filepath.Join(dir, "ca.pem")
		if err := os.WriteFile(file, certificate, 0o600); err != nil {
			panic(err)
		}
		_ = os.Setenv("SSL_CERT_FILE", file)
		for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
			_ = os.Unsetenv(name)
		}
		return m.Run()
	}())
}

const proxyPassword = "pa55word"

// behindProxy is a cluster whose only way out is a proxy with a password: the
// place is https://example.com and http://downloads.example, two hosts that
// only the proxy knows.
type behindProxy struct {
	proxy *proxytest.Proxy
	spec  k4allv1alpha1.ProxyConfig
}

func newBehindProxy(t *testing.T, plain, overTLS *httptest.Server) *behindProxy {
	t.Helper()
	hosts := map[string]string{}
	if plain != nil {
		hosts["downloads.example:80"] = strings.TrimPrefix(plain.URL, "http://")
	}
	if overTLS != nil {
		hosts["example.com:443"] = strings.TrimPrefix(overTLS.URL, "https://")
	}
	b := &behindProxy{proxy: proxytest.New(t, hosts)}
	url := b.proxy.WantLogin("operator", proxyPassword)
	b.spec = k4allv1alpha1.ProxyConfig{HTTPProxy: url, HTTPSProxy: url}
	return b
}

func (b *behindProxy) source() *egress.Source {
	return egress.NewSource(func(context.Context) (egress.Settings, error) {
		return egress.FromClusterConfig(&b.spec, []string{"10.96.0.0/16"})
	})
}

func (b *behindProxy) engine(t *testing.T, c client.Client) *Engine {
	t.Helper()
	e := New(c, nil, logr.Discard(), "tools", Through(b.source()))
	e.manifest.retries = atOnce
	h := newTestInstaller(t)
	e.helm.cacheDir, e.helm.retries = h.cacheDir, atOnce
	return e
}

// overTLS serves what p has as https://example.com.
func overTLS(t *testing.T, p *place) *httptest.Server {
	t.Helper()
	server := httptest.NewTLSServer(p.Config.Handler)
	t.Cleanup(server.Close)
	return server
}

// failsThrough checks the error of a download that a proxy did not carry: it
// names the proxy, and not its password.
func failsThrough(t *testing.T, what string, err error, proxy string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: it works without the proxy: the test proves nothing", what)
		return
	}
	if !strings.Contains(err.Error(), "(through the proxy "+proxy+" of the ClusterConfig)") {
		t.Errorf("%s: %v, want the proxy %s named", what, err, proxy)
	}
	if strings.Contains(err.Error(), proxyPassword) || strings.Contains(err.Error(), "operator:") {
		t.Errorf("%s: the message has the password: %v", what, err)
	}
}

// Manifests, over http and https, come through the proxy, and the version
// that "latest" stands for does. Then the ClusterConfig has another proxy,
// which is down: the next try says so, and one more change repairs it.
func TestEngine_ManifestsComeThroughTheProxy(t *testing.T) {
	p := newPlace(t, map[string]string{"/a.yaml": configMap("a", "v"), "/b.yaml": configMap("b", "v"), "/latest": "v7\n"})
	b := newBehindProxy(t, p.Server, overTLS(t, p))
	e := b.engine(t, fake.NewClientBuilder().Build())
	ctx := context.Background()
	spec := k4allv1alpha1.ComponentSpec{Type: k4allv1alpha1.ComponentTypeManifest, Version: "latest", VersionURL: "https://example.com/latest",
		Sources: []string{"http://downloads.example/a.yaml", "https://example.com/b.yaml"}}

	st, err := e.ReconcileComponent(ctx, "probe", spec, nil)
	if err != nil || st.State != k4allv1alpha1.ComponentStateInstalled || st.InstalledVersion != "v7" {
		t.Fatalf("%+v, %v; want v7 Installed", st, err)
	}
	b.proxy.WantAsked(t, "the install", "GET http://downloads.example/a.yaml", "CONNECT example.com:443")
	e.manifest.wantValue(t, "b", "v")

	right := b.spec
	down := proxytest.New(t, nil)
	down.Close()
	b.spec.HTTPProxy = down.WantLogin("operator", proxyPassword)
	b.spec.HTTPSProxy = b.spec.HTTPProxy
	st, err = e.ReconcileComponent(ctx, "probe", spec, nil)
	failsThrough(t, "a proxy that is down", err, down.Host())
	failsThrough(t, "its status", fmt.Errorf("%s", st.Message), down.Host())
	spec.VersionURL += "/new"
	_, err = e.ReconcileComponent(ctx, "probe", spec, nil)
	failsThrough(t, "the version", err, down.Host())

	b.spec = right
	spec.VersionURL = "https://example.com/latest"
	if _, err := e.ReconcileComponent(ctx, "probe", spec, nil); err != nil {
		t.Errorf("with the right proxy again: %v", err)
	}
	b.proxy.WantAsked(t, "with the right proxy again", "GET http://downloads.example/a.yaml")
}

// A proxy that refuses, for its password or for the address, is named.
func TestEngine_AProxyThatRefuses(t *testing.T) {
	p := newPlace(t, map[string]string{"/a.yaml": configMap("a", "v")})
	b := newBehindProxy(t, p.Server, overTLS(t, p))
	ctx := context.Background()
	fetch := func(url string) error {
		_, err := b.engine(t, nil).manifest.fetch(ctx, url)
		return err
	}
	failsThrough(t, "an address that it does not let through", fetch("https://elsewhere.example/a.yaml"), b.proxy.Host())
	b.spec.HTTPProxy = strings.Replace(b.spec.HTTPProxy, "operator:", "somebody:", 1)
	b.spec.HTTPSProxy = b.spec.HTTPProxy
	failsThrough(t, "a wrong login over http", fetch("http://downloads.example/a.yaml"), b.proxy.Host())
	failsThrough(t, "a wrong login over https", fetch("https://example.com/a.yaml"), b.proxy.Host())

	// Not asked four times, and never past the proxy.
	b.spec.HTTPProxy = "http://operator:" + proxyPassword + "#@proxy.example.com"
	asked := 0
	m := b.engine(t, nil).manifest
	err := m.retries.do(ctx, func() error {
		asked++
		_, err := m.fetchOnce(ctx, p.URL+"/a.yaml")
		return err
	})
	if err == nil || asked != 1 || !strings.Contains(err.Error(), "spec.proxy.httpProxy") || strings.Contains(err.Error(), proxyPassword) {
		t.Errorf("an address that is none: asked %d times, %v; want one error that names the field", asked, err)
	}
}

// The objects that a hook deletes itself are read through the proxy too.
func TestManifestObjects_ThroughTheProxy(t *testing.T) {
	p := newPlace(t, map[string]string{"/a.yaml": configMap("a", "v")})
	b := newBehindProxy(t, p.Server, nil)
	objects, err := ManifestObjects(context.Background(), b.source(), k4allv1alpha1.ComponentSpec{Source: "http://downloads.example/a.yaml"})
	if err != nil || len(objects) != 1 {
		t.Fatalf("%v, %v", objects, err)
	}
	b.proxy.WantAsked(t, "the uninstall", "GET http://downloads.example/a.yaml")
}

// A chart of a repository: its index and its archive, over http and https.
func TestPullChart_ARepositoryBehindTheProxy(t *testing.T) {
	for base, asked := range map[string][]string{
		"http://downloads.example": {"GET http://downloads.example/index.yaml", "GET http://downloads.example/probe-1.0.0.tgz"},
		"https://example.com":      {"CONNECT example.com:443"},
	} {
		t.Run(base, func(t *testing.T) {
			p, spec := chartRepo(t)
			archive := t.TempDir()
			if err := os.WriteFile(filepath.Join(archive, "probe-1.0.0.tgz"), []byte(p.files["/probe-1.0.0.tgz"]), 0o600); err != nil {
				t.Fatal(err)
			}
			index, err := repo.IndexDirectory(archive, base)
			if err != nil {
				t.Fatal(err)
			}
			text, err := json.Marshal(index)
			if err != nil {
				t.Fatal(err)
			}
			p.set("/index.yaml", string(text))
			spec.Repo = base
			b := newBehindProxy(t, p.Server, overTLS(t, p))
			e := b.engine(t, nil)

			wantProbeChart(t, e.helm, spec)
			b.proxy.WantAsked(t, "the pull", asked...)

			spec.Version = ""
			b.proxy.Close()
			_, err = e.helm.pullChart(context.Background(), spec)
			failsThrough(t, "the proxy is down", err, b.proxy.Host())
		})
	}
}

// A chart of an OCI registry.
func TestPullChart_ARegistryBehindTheProxy(t *testing.T) {
	p, spec := chartRegistry(t)
	b := newBehindProxy(t, nil, overTLS(t, p))
	e := b.engine(t, nil)
	spec.Repo = "oci://example.com/charts/probe"

	wantProbeChart(t, e.helm, spec)
	b.proxy.WantAsked(t, "the pull", "CONNECT example.com:443")

	b.proxy.Close()
	_, err := e.helm.pullChart(context.Background(), spec)
	failsThrough(t, "the proxy is down", err, b.proxy.Host())
}

// jobOf runs the install of a program whose Job ends as says tells, and
// returns that Job.
func jobOf(t *testing.T, source *egress.Source, url string, ends batchv1.JobConditionType) (*batchv1.Job, error) {
	t.Helper()
	var created *batchv1.Job
	c := interceptor.NewClient(fake.NewClientBuilder().Build(), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			job := obj.(*batchv1.Job)
			created = job.DeepCopy()
			job.Status.Conditions = []batchv1.JobCondition{{Type: ends, Status: corev1.ConditionTrue, Message: "it said so"}}
			return c.Create(ctx, job, opts...)
		},
	})
	b := NewBinaryInstaller(c, logr.Discard(), "tools")
	b.egress = source
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	err := b.Install(ctx, "virtctl", k4allv1alpha1.ComponentSpec{Type: k4allv1alpha1.ComponentTypeBinary, Source: url})
	return created, err
}

// The Job that downloads virtctl has the proxy of the ClusterConfig, and curl
// uses it: the script runs here, with the environment of the Job. A download
// that fails names the proxy.
func TestBinaryInstaller_TheJobHasTheProxy(t *testing.T) {
	p := newPlace(t, map[string]string{"/virtctl": "a program"})
	b := newBehindProxy(t, p.Server, nil)
	const url = "http://downloads.example/virtctl"

	job, err := jobOf(t, b.source(), url, batchv1.JobFailed)
	failsThrough(t, "the Job failed", err, b.proxy.Host())
	container := job.Spec.Template.Spec.Containers[0]

	target := t.TempDir()
	cmd := exec.Command("sh", "-c", container.Command[2])
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "TARGET=" + target}
	for _, v := range container.Env {
		cmd.Env = append(cmd.Env, v.Name+"="+v.Value)
	}
	out, err := cmd.CombinedOutput()
	if err != nil || strings.Contains(string(out), proxyPassword) {
		t.Fatalf("the script of the Job: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(filepath.Join(target, "virtctl")); err != nil || string(got) != "a program" {
		t.Errorf("virtctl is %q, %v", got, err)
	}
	b.proxy.WantAsked(t, "curl", "GET "+url)
}

// Without a proxy in the ClusterConfig the Job is what it was, also when the
// operator's own environment has one, and so is the error.
func TestBinaryInstaller_TheJobWithoutAProxy(t *testing.T) {
	const url = "https://example.com/virtctl"
	plain, plainErr := jobOf(t, nil, url, batchv1.JobFailed)
	t.Setenv("HTTPS_PROXY", "http://proxy.example.com:3128")
	job, err := jobOf(t, (&behindProxy{}).source(), url, batchv1.JobFailed)
	before, _ := json.Marshal(plain)
	after, _ := json.Marshal(job)
	if string(before) != string(after) || strings.Contains(string(after), "env") || job.Spec.Template.Spec.Containers[0].Env != nil {
		t.Errorf("the Job is\n%s\nwant\n%s", after, before)
	}
	if err == nil || plainErr == nil || err.Error() != plainErr.Error() || strings.Contains(err.Error(), "proxy") {
		t.Errorf("%v, want %v", err, plainErr)
	}
}

// The engine without a proxy in the ClusterConfig downloads as before.
func TestEngine_WithoutAProxy(t *testing.T) {
	p, spec := chartRepo(t)
	p.set("/a.yaml", configMap("a", "v"))
	b := newBehindProxy(t, p.Server, nil)
	b.spec = k4allv1alpha1.ProxyConfig{}
	e := b.engine(t, fake.NewClientBuilder().Build())
	e.manifest.mustApply(t, sourcesOf(p, "/a.yaml"))
	wantProbeChart(t, e.helm, spec)
	registry, oci := chartRegistry(t)
	wantProbeChart(t, e.helm, oci)
	registry.wantAsked(t, "the pull", map[string]int{"/v2/charts/probe/manifests/1.0.0": 1})
	b.proxy.WantAsked(t, "without a proxy")

	p.breaks(answers(http.StatusForbidden))
	e.manifest.mustFail(t, sourcesOf(p, "/a.yaml"), "HTTP 403")
	if _, err := e.manifest.fetch(context.Background(), p.URL+"/a.yaml"); err == nil || strings.Contains(err.Error(), "proxy") {
		t.Errorf("%v, want nothing about a proxy", err)
	}
}
