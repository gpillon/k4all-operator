// Package proxytest is a real HTTP proxy for the tests of the downloads. It is
// the only way to the hosts that it knows: their names mean nothing outside of
// it, so an answer from one of them came through the proxy.
package proxytest

import (
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

// Proxy forwards requests for http:// addresses, and tunnels (CONNECT) the
// others.
type Proxy struct {
	*httptest.Server
	mu    sync.Mutex
	hosts map[string]string
	login string
	asked []string
}

// New starts a proxy that knows hosts: "downloads.example:80" to the address
// of the test server behind it.
func New(t testing.TB, hosts map[string]string) *Proxy {
	t.Helper()
	p := &Proxy{hosts: hosts}
	p.Server = httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(p.Close)
	return p
}

// WantLogin makes the proxy refuse who does not send user and password, and
// returns its address with them.
func (p *Proxy) WantLogin(user, password string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.login = "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
	return strings.Replace(p.URL, "http://", "http://"+user+":"+password+"@", 1)
}

// Host is the host and port of the proxy.
func (p *Proxy) Host() string { return strings.TrimPrefix(p.URL, "http://") }

// Asked are the requests since the last call: "GET http://host/path", or
// "CONNECT host:port".
func (p *Proxy) Asked() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	asked := p.asked
	p.asked = nil
	return asked
}

// WantAsked fails the test when a request for what is not among those since
// the last call.
func (p *Proxy) WantAsked(t testing.TB, step string, want ...string) {
	t.Helper()
	asked := p.Asked()
	for _, w := range want {
		if !slices.Contains(asked, w) {
			t.Errorf("%s: the proxy was asked %q, want %q", step, asked, w)
		}
	}
	if len(want) == 0 && len(asked) > 0 {
		t.Errorf("%s: the proxy was asked %q, want nothing", step, asked)
	}
}

func (p *Proxy) serve(w http.ResponseWriter, r *http.Request) {
	what := r.Method + " " + r.URL.String()
	host := r.URL.Host
	if r.Method == http.MethodConnect {
		what, host = "CONNECT "+r.Host, r.Host
	} else if !strings.Contains(host, ":") {
		host += ":80"
	}
	p.mu.Lock()
	p.asked = append(p.asked, what)
	behind, known := p.hosts[host]
	refused := p.login != "" && r.Header.Get("Proxy-Authorization") != p.login
	p.mu.Unlock()
	switch {
	case refused:
		w.WriteHeader(http.StatusProxyAuthRequired)
	case !known:
		w.WriteHeader(http.StatusForbidden)
	case r.Method == http.MethodConnect:
		tunnel(w, behind)
	default:
		forward(w, r, behind)
	}
}

func forward(w http.ResponseWriter, r *http.Request, behind string) {
	r = r.Clone(r.Context())
	r.RequestURI = ""
	r.Header.Del("Proxy-Authorization")
	transport := &http.Transport{DisableCompression: true, DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, behind)
		}}
	answer, err := transport.RoundTrip(r)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer func() { _ = answer.Body.Close() }()
	for name, values := range answer.Header {
		w.Header()[name] = values
	}
	w.WriteHeader(answer.StatusCode)
	_, _ = io.Copy(w, answer.Body)
}

func tunnel(w http.ResponseWriter, behind string) {
	server, err := net.Dial("tcp", behind)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	client, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		_ = server.Close()
		return
	}
	_, _ = io.WriteString(client, "HTTP/1.1 200 OK\r\n\r\n")
	go func() {
		_, _ = io.Copy(server, client)
		_ = server.Close()
	}()
	go func() {
		_, _ = io.Copy(client, server)
		_ = client.Close()
	}()
}
