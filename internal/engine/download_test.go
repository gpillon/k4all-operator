package engine

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/registry"
	"helm.sh/helm/v3/pkg/repo"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// atOnce are the retries of the operator without its waits.
var atOnce = retries{
	waits:         []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond},
	maxRetryAfter: time.Millisecond,
	window:        time.Minute,
}

// place serves files, and counts the requests for each path. broken, when it
// is not nil, sees every request first, with its number from 1: true when it
// has answered.
type place struct {
	*httptest.Server
	mu     sync.Mutex
	files  map[string]string
	asked  map[string]int
	total  int
	broken func(w http.ResponseWriter, r *http.Request, n int) bool
}

func newPlace(t *testing.T, files map[string]string) *place {
	t.Helper()
	p := &place{files: files, asked: map[string]int{}}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.asked[r.URL.Path]++
		p.total++
		n, broken := p.total, p.broken
		body, ok := p.files[r.URL.Path]
		p.mu.Unlock()
		switch {
		case broken != nil && broken(w, r, n):
		case !ok:
			http.NotFound(w, r)
		default:
			_, _ = w.Write([]byte(body))
		}
	}))
	// Go's client asks again itself when a connection it used before is gone.
	p.Config.SetKeepAlivesEnabled(false)
	t.Cleanup(p.Close)
	return p
}

func (p *place) set(path, body string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.files[path] = body
}

func (p *place) breaks(broken func(w http.ResponseWriter, r *http.Request, n int) bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.broken = broken
}

func (p *place) wantAsked(t *testing.T, step string, want map[string]int) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	for path, n := range want {
		if p.asked[path] != n {
			t.Errorf("%s: %s was asked for %d times, want %d", step, path, p.asked[path], n)
		}
	}
}

// answers sends code to every request for one of paths, or to all of them.
func answers(code int, paths ...string) func(http.ResponseWriter, *http.Request, int) bool {
	return func(w http.ResponseWriter, r *http.Request, _ int) bool {
		for _, path := range paths {
			if r.URL.Path == path {
				w.WriteHeader(code)
				return true
			}
		}
		if len(paths) == 0 {
			w.WriteHeader(code)
		}
		return len(paths) == 0
	}
}

func everySecond(w http.ResponseWriter, _ *http.Request, n int) bool {
	if n%2 == 1 {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	return n%2 == 1
}

func hangUp(w http.ResponseWriter) {
	if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
		_ = conn.Close()
	}
}

func configMap(name, value string) string {
	return fmt.Sprintf("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: %s\n  namespace: default\ndata:\n  value: %q\n", name, value)
}

// sourcesOf is a component with a source for each path.
func sourcesOf(p *place, paths ...string) k4allv1alpha1.ComponentSpec {
	spec := k4allv1alpha1.ComponentSpec{Type: k4allv1alpha1.ComponentTypeManifest, Version: "v1"}
	for _, path := range paths {
		spec.Sources = append(spec.Sources, p.URL+path)
	}
	return spec
}

func newTestApplier() *ManifestApplier {
	m := NewManifestApplier(fake.NewClientBuilder().Build(), logr.Discard())
	m.retries = atOnce
	return m
}

func (m *ManifestApplier) mustApply(t *testing.T, spec k4allv1alpha1.ComponentSpec) {
	t.Helper()
	if _, err := m.Apply(context.Background(), "probe", spec, nil); err != nil {
		t.Fatalf("Apply: %v", err)
	}
}

func (m *ManifestApplier) mustFail(t *testing.T, spec k4allv1alpha1.ComponentSpec, want string) {
	t.Helper()
	if _, err := m.Apply(context.Background(), "probe", spec, nil); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Apply = %v, want %q", err, want)
	}
}

func (m *ManifestApplier) wantValue(t *testing.T, name, want string) {
	t.Helper()
	cm := &corev1.ConfigMap{}
	if err := m.client.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, cm); err != nil || cm.Data["value"] != want {
		t.Errorf("%s has %q (%v), want %q", name, cm.Data["value"], err, want)
	}
}

// k4all-operator#263: eight sources, and a server that answers every second
// request with 503. The component is Installed at its first try.
func TestReconcileComponent_AServerThatIsBusyNowAndThen(t *testing.T) {
	p := newPlace(t, map[string]string{})
	p.breaks(everySecond)
	paths := make([]string, 8)
	for i := range paths {
		paths[i] = fmt.Sprintf("/%d.yaml", i)
		p.set(paths[i], configMap(fmt.Sprintf("cm-%d", i), "v"))
	}
	e := New(fake.NewClientBuilder().Build(), nil, logr.Discard(), "")
	e.manifest.retries = atOnce

	st, err := e.ReconcileComponent(context.Background(), "probe", sourcesOf(p, paths...), nil)

	if err != nil || st.State != k4allv1alpha1.ComponentStateInstalled {
		t.Fatalf("%s (%s), %v; want it Installed", st.State, st.Message, err)
	}
	e.manifest.wantValue(t, "cm-7", "v")
}

// Busy and broken servers are asked four times, the others once. The error
// names the URL and the answer, and is the same at the next try.
func TestManifestApply_WhichAnswersAreAskedForAgain(t *testing.T) {
	for code, want := range map[int]int{
		http.StatusTooManyRequests: 4, http.StatusInternalServerError: 4, http.StatusBadGateway: 4,
		http.StatusServiceUnavailable: 4, http.StatusGatewayTimeout: 4,
		http.StatusNotFound: 1, http.StatusGone: 1, http.StatusForbidden: 1, http.StatusUnauthorized: 1,
		http.StatusBadRequest: 1, http.StatusNotImplemented: 1,
	} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			p := newPlace(t, map[string]string{})
			p.breaks(answers(code))
			spec, m := sourcesOf(p, "/a.yaml"), newTestApplier()

			_, first := m.Apply(context.Background(), "probe", spec, nil)
			p.wantAsked(t, "the first try", map[string]int{"/a.yaml": want})
			_, second := m.Apply(context.Background(), "probe", spec, nil)

			says := fmt.Sprintf("fetch %s/a.yaml: HTTP %d from %s/a.yaml", p.URL, code, p.URL)
			if first == nil || second == nil || !strings.HasPrefix(first.Error(), says) || first.Error() != second.Error() {
				t.Errorf("%v, then %v; want %q both times", first, second, says)
			}
			if gone := code == http.StatusNotFound || code == http.StatusGone; errors.Is(first, errSourceGone) != gone {
				t.Errorf("%v: said to be gone: %t, want %t", first, !gone, gone)
			}
		})
	}
}

// A connection that breaks is asked again, also in the middle of the body,
// and so is a server that is not there yet.
func TestManifestApply_ANetworkThatBreaks(t *testing.T) {
	for name, broken := range map[string]func(http.ResponseWriter){
		"no answer": hangUp,
		"half a body": func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", "1000")
			_, _ = w.Write([]byte("apiVersion: v1\n"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPlace(t, map[string]string{"/a.yaml": configMap("a", "v")})
			p.breaks(func(w http.ResponseWriter, _ *http.Request, n int) bool {
				if n <= 2 {
					broken(w)
				}
				return n <= 2
			})
			m := newTestApplier()
			m.mustApply(t, sourcesOf(p, "/a.yaml"))
			m.wantValue(t, "a", "v")
		})
	}
	t.Run("connection refused", func(t *testing.T) {
		p := newPlace(t, nil)
		p.Close()
		calls := 0
		m := newTestApplier()
		err := m.retries.do(context.Background(), func() error {
			calls++
			_, err := m.fetchOnce(context.Background(), p.URL)
			return err
		})
		if err == nil || calls != 4 {
			t.Errorf("asked %d times (%v), want 4", calls, err)
		}
	})
}

// A place that hangs until the client gives up is not asked again: it would
// hold the reconcile for four timeouts.
func TestManifestApply_APlaceThatHangsIsAskedOnce(t *testing.T) {
	p := newPlace(t, map[string]string{})
	p.breaks(func(_ http.ResponseWriter, r *http.Request, _ int) bool {
		<-r.Context().Done()
		return true
	})
	m := newTestApplier()
	m.httpClient.Timeout = 100 * time.Millisecond
	m.retries.window = 50 * time.Millisecond

	m.mustFail(t, sourcesOf(p, "/a.yaml"), "Client.Timeout")

	p.wantAsked(t, "a place that hangs", map[string]int{"/a.yaml": 1})
}

// The operator stops, or a caller gives a component only so much time: the
// wait ends at once, with what the server said.
func TestManifestApply_AWaitEndsWithItsContext(t *testing.T) {
	p := newPlace(t, map[string]string{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p.breaks(func(w http.ResponseWriter, _ *http.Request, _ int) bool {
		w.WriteHeader(http.StatusServiceUnavailable)
		time.AfterFunc(50*time.Millisecond, cancel)
		return true
	})
	m := newTestApplier()
	m.retries = retries{waits: []time.Duration{20 * time.Second}, window: time.Hour}

	started := time.Now()
	_, err := m.Apply(ctx, "probe", sourcesOf(p, "/a.yaml"), nil)

	if err == nil || !strings.Contains(err.Error(), "HTTP 503") {
		t.Errorf("Apply = %v, want the answer of the server", err)
	}
	if took := time.Since(started); took > 10*time.Second {
		t.Errorf("it took %s", took)
	}
	p.wantAsked(t, "cancelled in the wait", map[string]int{"/a.yaml": 1})
}

// The server says when to come back. It is believed, up to a bound.
func TestRetries_RetryAfter(t *testing.T) {
	for name, tc := range map[string]struct {
		header   string
		at, most time.Duration
	}{
		"said":            {header: "1", at: time.Second, most: 5 * time.Second},
		"too long":        {header: "3600", at: 100 * time.Millisecond, most: 100 * time.Millisecond},
		"not in seconds":  {header: "Wed, 21 Oct 2026 07:28:00 GMT", at: 20 * time.Millisecond, most: time.Hour},
		"nothing is said": {at: 20 * time.Millisecond, most: time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPlace(t, map[string]string{"/a.yaml": configMap("a", "v")})
			var asked []time.Time
			p.breaks(func(w http.ResponseWriter, _ *http.Request, n int) bool {
				asked = append(asked, time.Now())
				if n == 1 {
					if tc.header != "" {
						w.Header().Set("Retry-After", tc.header)
					}
					w.WriteHeader(http.StatusTooManyRequests)
				}
				return n == 1
			})
			m := newTestApplier()
			m.retries = retries{waits: []time.Duration{20 * time.Millisecond}, maxRetryAfter: tc.most, window: time.Minute}

			m.mustApply(t, sourcesOf(p, "/a.yaml"))

			if len(asked) != 2 {
				t.Fatalf("asked %d times, want 2", len(asked))
			}
			if waited := asked[1].Sub(asked[0]); waited < tc.at || waited > tc.at+10*time.Second {
				t.Errorf("waited %s, want about %s", waited, tc.at)
			}
		})
	}
}

// A try goes on where the last one stopped. Once the component is applied,
// what is behind its URLs is read again.
func TestManifestApply_TheNextTryKeepsWhatWasRead(t *testing.T) {
	p := newPlace(t, map[string]string{"/a.yaml": configMap("a", "old"), "/b.yaml": configMap("b", "old"), "/c.yaml": configMap("c", "old")})
	spec, m := sourcesOf(p, "/a.yaml", "/b.yaml", "/c.yaml"), newTestApplier()
	p.breaks(answers(http.StatusServiceUnavailable, "/c.yaml"))
	m.mustFail(t, spec, "/c.yaml: HTTP 503")
	p.wantAsked(t, "the first try", map[string]int{"/a.yaml": 1, "/b.yaml": 1, "/c.yaml": 4})

	p.breaks(nil)
	m.mustApply(t, spec)
	p.wantAsked(t, "the second try", map[string]int{"/a.yaml": 1, "/b.yaml": 1, "/c.yaml": 5})
	m.wantValue(t, "a", "old")
	if len(m.kept.components) != 0 {
		t.Errorf("%d components are kept after an apply that worked", len(m.kept.components))
	}

	p.set("/a.yaml", configMap("a", "new"))
	m.mustApply(t, spec)
	p.wantAsked(t, "the apply after a good one", map[string]int{"/a.yaml": 2, "/b.yaml": 2, "/c.yaml": 6})
	m.wantValue(t, "a", "new")
}

// What was read for a try is not applied when something says that it may have
// changed: each case reads the first source, which has changed, again.
func TestManifestApply_NothingStaleIsApplied(t *testing.T) {
	for name, change := range map[string]func(e *Engine, spec *k4allv1alpha1.ComponentSpec){
		"a force-resync": func(e *Engine, _ *k4allv1alpha1.ComponentSpec) { e.ForgetDownloads() },
		"another spec": func(_ *Engine, spec *k4allv1alpha1.ComponentSpec) {
			spec.InlineManifests = []string{configMap("inline", "v")}
		},
		"another version": func(_ *Engine, spec *k4allv1alpha1.ComponentSpec) { spec.Version = "v2" },
		"an uninstall": func(e *Engine, spec *k4allv1alpha1.ComponentSpec) {
			if err := e.manifest.Delete(context.Background(), "probe", *spec, false); err != nil {
				panic(err)
			}
		},
		"a long time": func(e *Engine, _ *k4allv1alpha1.ComponentSpec) {
			for url, source := range e.manifest.kept.components["probe"].sources {
				source.read = source.read.Add(-keptSourceAge)
				e.manifest.kept.components["probe"].sources[url] = source
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newPlace(t, map[string]string{"/a.yaml": configMap("a", "old"), "/b.yaml": configMap("b", "v")})
			spec := sourcesOf(p, "/a.yaml", "/b.yaml")
			e := New(fake.NewClientBuilder().Build(), nil, logr.Discard(), "")
			e.manifest.retries = atOnce
			p.breaks(answers(http.StatusServiceUnavailable, "/b.yaml"))
			e.manifest.mustFail(t, spec, "HTTP 503")
			if len(e.manifest.kept.components["probe"].sources) != 1 {
				t.Fatal("the source that was read is not kept: the test proves nothing")
			}
			p.breaks(nil)
			p.set("/a.yaml", configMap("a", "new"))

			change(e, &spec)
			e.manifest.mustApply(t, spec)

			e.manifest.wantValue(t, "a", "new")
		})
	}
}

// A source that is no manifest, or whose object cannot be applied, is read
// again by the next try: it can be repaired behind its URL.
func TestManifestApply_ASourceThatDoesNotApplyIsNotKept(t *testing.T) {
	for name, wrong := range map[string]string{
		"no YAML":                  "kind: [\n",
		"an object without a name": "apiVersion: v1\nkind: ConfigMap\ndata: {}\n", // no name
	} {
		t.Run(name, func(t *testing.T) {
			p := newPlace(t, map[string]string{"/a.yaml": wrong})
			spec, m := sourcesOf(p, "/a.yaml"), newTestApplier()
			m.mustFail(t, spec, "")
			p.set("/a.yaml", configMap("a", "repaired"))
			m.mustApply(t, spec)
			m.wantValue(t, "a", "repaired")
		})
	}
}

// What is kept has a bound for all components together. What does not fit is
// not kept, and what is kept already stays.
func TestKeptSources_HaveABound(t *testing.T) {
	k, spec := &keptSources{}, k4allv1alpha1.ComponentSpec{Version: "v1"}
	most := make([]byte, keptSourcesSize-10)
	k.add("one", spec, "a", most)
	k.add("two", spec, "b", make([]byte, 11))
	k.add("two", spec, "c", make([]byte, 10))
	for _, tc := range []struct {
		component, url string
		want           bool
	}{{"one", "a", true}, {"two", "b", false}, {"two", "c", true}, {"one", "c", false}} {
		if _, ok := k.get(tc.component, spec, tc.url); ok != tc.want {
			t.Errorf("%s of %s kept: %t, want %t", tc.url, tc.component, ok, tc.want)
		}
	}
}

// Two components at a time, under the race detector.
func TestKeptSources_TogetherFromManyPlaces(t *testing.T) {
	k, spec := &keptSources{}, k4allv1alpha1.ComponentSpec{Version: "v1"}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 100 {
				name, url := fmt.Sprint(i%2), fmt.Sprint(j%5)
				k.add(name, spec, url, []byte("x"))
				k.get(name, spec, url)
				if j%50 == 0 {
					k.forget(name)
					k.forgetAll()
				}
			}
		})
	}
	wg.Wait()
}

// chartArchive is a packed chart probe 1.0.0.
func chartArchive(t *testing.T) string {
	t.Helper()
	path, err := chartutil.Save(&chart.Chart{Metadata: &chart.Metadata{
		APIVersion: chart.APIVersionV2, Name: "probe", Version: "1.0.0"}}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func newTestInstaller(t *testing.T) *HelmInstaller {
	t.Helper()
	for _, dir := range []string{"HELM_CACHE_HOME", "HELM_CONFIG_HOME", "HELM_DATA_HOME", "DOCKER_CONFIG"} {
		t.Setenv(dir, t.TempDir())
	}
	h := NewHelmInstaller(nil, logr.Discard())
	h.cacheDir = t.TempDir()
	h.retries = atOnce
	return h
}

func wantProbeChart(t *testing.T, h *HelmInstaller, spec k4allv1alpha1.ComponentSpec) {
	t.Helper()
	path, err := h.pullChart(context.Background(), spec)
	if err != nil {
		t.Fatalf("pullChart: %v", err)
	}
	if ch, err := loader.Load(path); err != nil || ch.Metadata.Version != "1.0.0" {
		t.Errorf("loaded %+v, %v; want the chart probe 1.0.0", ch, err)
	}
	if rest, _ := filepath.Glob(filepath.Join(h.cacheDir, "*.tgz")); len(rest) != 0 {
		t.Errorf("%v stay in the cache", rest)
	}
}

// chartRepo is a chart repository with probe 1.0.0.
func chartRepo(t *testing.T) (*place, k4allv1alpha1.ComponentSpec) {
	t.Helper()
	archive := chartArchive(t)
	body, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	p := newPlace(t, map[string]string{"/probe-1.0.0.tgz": string(body)})
	index, err := repo.IndexDirectory(filepath.Dir(archive), p.URL)
	if err != nil {
		t.Fatal(err)
	}
	text, err := json.Marshal(index)
	if err != nil {
		t.Fatal(err)
	}
	p.set("/index.yaml", string(text))
	return p, k4allv1alpha1.ComponentSpec{
		Type: k4allv1alpha1.ComponentTypeHelm, Version: "1.0.0", Repo: p.URL, Chart: "probe"}
}

// The index and the chart are asked for again like a manifest, also when the
// connection breaks. The chart is pulled over one that is there.
func TestPullChart_ARepositoryThatIsBusyNowAndThen(t *testing.T) {
	p, spec := chartRepo(t)
	h := newTestInstaller(t)
	p.breaks(everySecond)
	wantProbeChart(t, h, spec)
	p.breaks(func(w http.ResponseWriter, _ *http.Request, n int) bool {
		if n%2 == 1 {
			hangUp(w)
		}
		return n%2 == 1
	})
	wantProbeChart(t, h, spec)
}

// A chart or a version that the repository does not have is not asked for
// again. The error names what is missing, or the URL and the answer.
func TestPullChart_WhatARepositoryDoesNotHave(t *testing.T) {
	for name, tc := range map[string]struct {
		broken         func(http.ResponseWriter, *http.Request, int) bool
		change         func(*k4allv1alpha1.ComponentSpec)
		says           string
		index, archive int
	}{
		"no such version":     {change: func(s *k4allv1alpha1.ComponentSpec) { s.Version = "2.0.0" }, says: `chart "probe" version "2.0.0" not found`, index: 1},
		"no such chart":       {change: func(s *k4allv1alpha1.ComponentSpec) { s.Chart = "other" }, says: `chart "other" version "1.0.0" not found`, index: 1},
		"no repository":       {broken: answers(http.StatusNotFound), says: "/index.yaml : 404", index: 1},
		"the archive is gone": {broken: answers(http.StatusNotFound, "/probe-1.0.0.tgz"), says: "/probe-1.0.0.tgz : 404", index: 1, archive: 1},
		"a busy repository":   {broken: answers(http.StatusServiceUnavailable), says: "/index.yaml : 503", index: 4},
		"a busy archive":      {broken: answers(http.StatusTooManyRequests, "/probe-1.0.0.tgz"), says: "/probe-1.0.0.tgz : 429", index: 1, archive: 4},
	} {
		t.Run(name, func(t *testing.T) {
			p, spec := chartRepo(t)
			p.breaks(tc.broken)
			if tc.change != nil {
				tc.change(&spec)
			}
			if _, err := newTestInstaller(t).pullChart(context.Background(), spec); err == nil || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("pullChart = %v, want %q", err, tc.says)
			}
			p.wantAsked(t, "one pull", map[string]int{"/index.yaml": tc.index, "/probe-1.0.0.tgz": tc.archive})
		})
	}
}

// chartRegistry is an OCI registry with charts/probe:1.0.0.
func chartRegistry(t *testing.T) (*place, k4allv1alpha1.ComponentSpec) {
	t.Helper()
	archive, err := os.ReadFile(chartArchive(t))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	blob := func(mediaType string, body []byte) map[string]any {
		digest := fmt.Sprintf("sha256:%x", sha256.Sum256(body))
		files["/v2/charts/probe/blobs/"+digest] = string(body)
		return map[string]any{"mediaType": mediaType, "digest": digest, "size": len(body)}
	}
	const manifestType = "application/vnd.oci.image.manifest.v1+json"
	manifest, err := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": manifestType,
		"config": blob(registry.ConfigMediaType, []byte(`{"name":"probe","version":"1.0.0"}`)),
		"layers": []any{blob(registry.ChartLayerMediaType, archive)},
	})
	if err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(manifest))
	for _, ref := range []string{"1.0.0", digest} {
		files["/v2/charts/probe/manifests/"+ref] = string(manifest)
	}
	p := newPlace(t, files)
	p.breaks(manifestHeaders(manifestType, digest))
	return p, k4allv1alpha1.ComponentSpec{Type: k4allv1alpha1.ComponentTypeHelmOCI, Version: "1.0.0",
		Repo: "oci://" + strings.TrimPrefix(p.URL, "http://") + "/charts/probe"}
}

func manifestHeaders(mediaType, digest string) func(http.ResponseWriter, *http.Request, int) bool {
	return func(w http.ResponseWriter, r *http.Request, _ int) bool {
		if strings.Contains(r.URL.Path, "/manifests/") {
			w.Header().Set("Content-Type", mediaType)
			w.Header().Set("Docker-Content-Digest", digest)
		}
		return false
	}
}

// A registry whose connection breaks is asked again. A version that it does
// not have is not.
func TestPullChart_ARegistryWhoseConnectionBreaks(t *testing.T) {
	p, spec := chartRegistry(t)
	h := newTestInstaller(t)
	healthy := p.broken
	p.breaks(func(w http.ResponseWriter, r *http.Request, n int) bool {
		if n <= 3 {
			hangUp(w)
			return true
		}
		return healthy(w, r, n)
	})
	wantProbeChart(t, h, spec)

	p.breaks(healthy)
	spec.Version = "2.0.0"
	if _, err := h.pullChart(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "/charts/probe:2.0.0: not found") {
		t.Errorf("pullChart = %v, want the version that is not there", err)
	}
	p.wantAsked(t, "a version that is not there", map[string]int{"/v2/charts/probe/manifests/2.0.0": 1})
}
