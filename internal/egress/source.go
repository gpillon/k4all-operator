package egress

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sync"
)

// Source tells the proxies of the downloads, anew for each request: a change
// of the ClusterConfig is there for the next one, without a restart. Without
// a proxy in the ClusterConfig the environment of the process counts. So it
// does for a nil Source.
type Source struct {
	clusterConfig func(context.Context) (Settings, error)
}

// NewSource returns a Source that asks clusterConfig for the settings of the
// ClusterConfig, the zero Settings when it has no proxy.
func NewSource(clusterConfig func(context.Context) (Settings, error)) *Source {
	return &Source{clusterConfig: clusterConfig}
}

// Current returns the settings of now. The error wraps ErrSettings: a
// download does not go past a proxy that cannot be told.
func (s *Source) Current(ctx context.Context) (Settings, error) {
	if s == nil {
		return FromEnvironment(), nil
	}
	settings, err := s.clusterConfig(ctx)
	if err != nil {
		return Settings{}, fmt.Errorf("%w: %w", ErrSettings, err)
	}
	if settings.none() {
		return FromEnvironment(), nil
	}
	return settings, nil
}

// Explain is Settings.Explain with the settings of now.
func (s *Source) Explain(ctx context.Context, source string, err error) error {
	if err == nil {
		return nil
	}
	settings, settingsErr := s.Current(ctx)
	if settingsErr != nil {
		return err
	}
	return settings.Explain(source, err)
}

// Transport is Go's default transport, through the proxies of the Source. It
// can be kept: a change of the settings is there for its next request.
func (s *Source) Transport() http.RoundTripper {
	return &following{source: s, transport: s.Follow(http.DefaultTransport.(*http.Transport).Clone())}
}

// Follow makes t ask the Source which proxy a new connection goes through, and
// returns it. It is for a transport of one download: HTTP/2 uses a connection
// again without asking.
func (s *Source) Follow(t *http.Transport) *http.Transport {
	t.Proxy = func(r *http.Request) (*url.URL, error) {
		settings, err := s.Current(r.Context())
		if err != nil {
			return nil, err
		}
		return settings.ProxyFunc()(r.URL)
	}
	return t
}

// following is a transport that closes the connections that wait for a next
// request when the settings change.
type following struct {
	source    *Source
	transport *http.Transport
	mu        sync.Mutex
	last      Settings
}

func (f *following) RoundTrip(r *http.Request) (*http.Response, error) {
	settings, err := f.source.Current(r.Context())
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	changed := settings != f.last
	f.last = settings
	f.mu.Unlock()
	if changed {
		f.transport.CloseIdleConnections()
	}
	return f.transport.RoundTrip(r)
}
