package upgradegraph

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/gpillon/k4all-operator/internal/egress"
)

// maxGraphBytes bounds what is read from the graph URL.
const maxGraphBytes = 4 << 20

// Fetcher reads upgrade graphs over HTTP, at most once per Refresh for each
// URL, and sooner when asked to (Reread). When a read fails it returns the
// last graph it read from that URL.
type Fetcher struct {
	Client  *http.Client     // one with a 30 s timeout, through Egress, when nil
	Egress  *egress.Source   // the proxies of the reads; the environment's when nil
	Refresh time.Duration    // 10 minutes when zero
	Now     func() time.Time // time.Now when nil
	// RereadEvery spaces the reads of Reread for each URL: 1 minute when zero.
	RereadEvery time.Duration

	mu    sync.Mutex
	own   *http.Client // what stands in for Client
	cache map[string]cached
	// rereads is when Reread last read each URL, whether the read worked.
	rereads map[string]time.Time
}

type cached struct {
	graph *Graph
	read  time.Time
}

func (f *Fetcher) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}

// Get returns the graph at url.
func (f *Fetcher) Get(ctx context.Context, url string) (*Graph, error) {
	refresh := f.Refresh
	if refresh == 0 {
		refresh = 10 * time.Minute
	}
	f.mu.Lock()
	last, ok := f.cache[url]
	f.mu.Unlock()
	if ok && f.now().Sub(last.read) < refresh {
		return last.graph, nil
	}
	return f.update(ctx, url)
}

// Reread reads the graph at url again before Refresh is up: for a release the
// graph read last does not list, one published since behind the same URL. It
// reads at most once per RereadEvery for each URL, whether the read worked or
// not; in between it returns what Get does.
func (f *Fetcher) Reread(ctx context.Context, url string) (*Graph, error) {
	every := f.RereadEvery
	if every == 0 {
		every = time.Minute
	}
	now := f.now()
	f.mu.Lock()
	last, tried := f.rereads[url]
	due := !tried || now.Sub(last) >= every
	if due {
		if f.rereads == nil {
			f.rereads = map[string]time.Time{}
		}
		f.rereads[url] = now
	}
	f.mu.Unlock()
	if !due {
		return f.Get(ctx, url)
	}
	return f.update(ctx, url)
}

// update reads the graph at url and keeps it. When the read fails it returns
// the last graph read from url, if any.
func (f *Fetcher) update(ctx context.Context, url string) (*Graph, error) {
	g, err := f.read(ctx, url)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err != nil {
		if last, ok := f.cache[url]; ok {
			return last.graph, nil
		}
		return nil, err
	}
	if f.cache == nil {
		f.cache = map[string]cached{}
	}
	f.cache[url] = cached{graph: g, read: f.now()}
	return g, nil
}

func (f *Fetcher) client() *http.Client {
	if f.Client != nil {
		return f.Client
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.own == nil {
		f.own = &http.Client{Timeout: 30 * time.Second, Transport: f.Egress.Transport()}
	}
	return f.own
}

func (f *Fetcher) read(ctx context.Context, url string) (*Graph, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := f.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", url, f.Egress.Explain(ctx, url, err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, f.Egress.Explain(ctx, url, fmt.Errorf("GET %s: %s", url, resp.Status))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxGraphBytes))
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", url, f.Egress.Explain(ctx, url, err))
	}
	return Parse(data)
}
