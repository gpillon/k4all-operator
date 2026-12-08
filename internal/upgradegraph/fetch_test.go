package upgradegraph

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const graphJSON = `{"schema": 1, "releases": [
  {"version": "v2.5.0", "kind": "minor", "minFrom": "v2.4.0", "kubernetes": "1.35.10", "crio": "1.35", "fedora": 45}]}`

// graphServer serves graphJSON until failing is set, counting the requests.
func graphServer(t *testing.T, failing *atomic.Bool, hits *atomic.Int32) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		if failing.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(graphJSON))
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/upgrade-graph.json"
}

func TestFetcher_ReadsTheGraphOncePerRefresh(t *testing.T) {
	var failing atomic.Bool
	var hits atomic.Int32
	url := graphServer(t, &failing, &hits)
	clock := time.Date(2026, 11, 21, 2, 30, 0, 0, time.UTC)
	f := &Fetcher{Refresh: 10 * time.Minute, Now: func() time.Time { return clock }}

	for range 2 {
		g, err := f.Get(context.Background(), url)
		if err != nil || len(g.Releases) != 1 {
			t.Fatalf("Get = %v, %v; want the one-release graph", g, err)
		}
	}
	if hits.Load() != 1 {
		t.Errorf("%d requests within the refresh interval, want 1", hits.Load())
	}
	clock = clock.Add(11 * time.Minute)
	if _, err := f.Get(context.Background(), url); err != nil || hits.Load() != 2 {
		t.Errorf("after the refresh interval: err %v, %d requests; want a second request", err, hits.Load())
	}
}

// A GitHub outage keeps the last graph read: the upgrade goes on.
func TestFetcher_KeepsTheLastGraphWhenTheServerFails(t *testing.T) {
	var failing atomic.Bool
	var hits atomic.Int32
	url := graphServer(t, &failing, &hits)
	clock := time.Date(2026, 11, 21, 2, 30, 0, 0, time.UTC)
	f := &Fetcher{Refresh: time.Minute, Now: func() time.Time { return clock }}
	if _, err := f.Get(context.Background(), url); err != nil {
		t.Fatal(err)
	}

	failing.Store(true)
	clock = clock.Add(time.Hour)
	if g, err := f.Get(context.Background(), url); err != nil || g == nil {
		t.Errorf("Get during the outage = %v, %v; want the last graph", g, err)
	}
}

func TestFetcher_FailsWithoutAGraphToFallBackOn(t *testing.T) {
	var failing atomic.Bool
	var hits atomic.Int32
	failing.Store(true)
	url := graphServer(t, &failing, &hits)

	if g, err := (&Fetcher{}).Get(context.Background(), url); err == nil {
		t.Errorf("Get = %v, want an error", g)
	}
}

const nextGraphJSON = `{"schema": 1, "releases": [
  {"version": "v2.5.0", "kind": "minor", "minFrom": "v2.4.0", "kubernetes": "1.35.10", "crio": "1.35", "fedora": 45},
  {"version": "v2.5.1", "kind": "patch", "minFrom": "v2.5.0", "kubernetes": "1.35.11", "crio": "1.35", "fedora": 45}]}`

// publishing is a graph URL whose graph changes: publish puts a new one
// behind the same URL, failing makes the server answer 503.
type publishing struct {
	mu      sync.Mutex
	body    string
	failing bool
	hits    int
}

func (p *publishing) serve(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.hits++
		if p.failing {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(p.body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/upgrade-graph.json"
}

func (p *publishing) publish(body string) { p.mu.Lock(); p.body = body; p.mu.Unlock() }
func (p *publishing) fail()               { p.mu.Lock(); p.failing = true; p.mu.Unlock() }
func (p *publishing) requests() int       { p.mu.Lock(); defer p.mu.Unlock(); return p.hits }

// listsNext tells whether g lists v2.5.1, the release nextGraphJSON adds.
func listsNext(g *Graph) bool {
	_, ok := g.Find("v2.5.1")
	return ok
}

// A release published behind the same URL a moment after the last read is
// found by Reread, without waiting for Refresh, even when that last read was
// a regular one a few seconds earlier.
func TestFetcher_RereadFindsAReleasePublishedSinceTheLastRead(t *testing.T) {
	p := &publishing{body: graphJSON}
	url := p.serve(t)
	clock := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	f := &Fetcher{Now: func() time.Time { return clock }}
	if g, err := f.Get(context.Background(), url); err != nil || listsNext(g) {
		t.Fatalf("first Get = %v, %v; want the graph without v2.5.1", g, err)
	}

	p.publish(nextGraphJSON)
	clock = clock.Add(10 * time.Second)
	g, err := f.Reread(context.Background(), url)
	if err != nil || !listsNext(g) {
		t.Fatalf("Reread = %v, %v; want the graph with v2.5.1", g, err)
	}
	if p.requests() != 2 {
		t.Errorf("%d requests, want 2: the Get and the Reread", p.requests())
	}
	// The graph read again is the one Get returns from now on.
	if g, _ := f.Get(context.Background(), url); !listsNext(g) || p.requests() != 2 {
		t.Errorf("Get after the Reread: v2.5.1 listed %v, %d requests; want it listed from the cache", listsNext(g), p.requests())
	}
}

// Reread reads at most once a minute for each URL, whether the read worked
// or not; in between, and when the read fails, it returns the last graph.
func TestFetcher_RereadsAtMostOnceAMinute(t *testing.T) {
	p := &publishing{body: graphJSON}
	url := p.serve(t)
	clock := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	f := &Fetcher{Now: func() time.Time { return clock }}
	if _, err := f.Get(context.Background(), url); err != nil {
		t.Fatal(err)
	}
	reread := func(step string, wantRequests int) {
		t.Helper()
		g, err := f.Reread(context.Background(), url)
		if err != nil || g == nil || len(g.Releases) != 1 {
			t.Errorf("%s: Reread = %v, %v; want the one-release graph", step, g, err)
		}
		if p.requests() != wantRequests {
			t.Errorf("%s: %d requests, want %d", step, p.requests(), wantRequests)
		}
	}

	reread("first", 2)
	clock = clock.Add(30 * time.Second)
	reread("30s later", 2)
	clock = clock.Add(31 * time.Second)
	reread("61s after the first", 3)

	// A failed read counts too: the server is not asked again before the
	// minute is up, and the last graph is returned meanwhile.
	p.fail()
	clock = clock.Add(time.Minute)
	reread("server failing", 4)
	clock = clock.Add(59 * time.Second)
	reread("59s after the failed read", 4)
}

// Reread on a URL never read is a plain read.
func TestFetcher_RereadWithoutAGraphReadsIt(t *testing.T) {
	p := &publishing{body: graphJSON}
	url := p.serve(t)
	if g, err := (&Fetcher{}).Reread(context.Background(), url); err != nil || len(g.Releases) != 1 || p.requests() != 1 {
		t.Errorf("Reread = %v, %v after %d requests; want the graph after 1", g, err, p.requests())
	}
}
