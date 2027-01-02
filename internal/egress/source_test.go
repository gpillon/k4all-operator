package egress

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/egress/proxytest"
)

// noEnvironment takes the proxies of the machine that runs the tests away.
func noEnvironment(t *testing.T) {
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
		t.Setenv(name, "")
	}
}

func get(t *testing.T, c *http.Client, url string) (string, error) {
	t.Helper()
	answer, err := c.Get(url)
	if err != nil {
		return "", err
	}
	defer func() { _ = answer.Body.Close() }()
	body, err := io.ReadAll(answer.Body)
	return string(body), err
}

// A change of the settings is there for the next request of the same client:
// a proxy that is set, another one, one that is taken away. Without one the
// environment counts.
func TestSource_FollowsTheSettings(t *testing.T) {
	noEnvironment(t)
	place := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "here") }))
	defer place.Close()
	hosts := map[string]string{"downloads.example:80": strings.TrimPrefix(place.URL, "http://")}
	one, two, env := proxytest.New(t, hosts), proxytest.New(t, hosts), proxytest.New(t, hosts)

	var now k4allv1alpha1.ProxyConfig
	source := NewSource(func(context.Context) (Settings, error) { return FromClusterConfig(&now, nil) })
	client := &http.Client{Transport: source.Transport()}
	const url = "http://downloads.example/a"

	for step, tc := range []struct {
		proxy, environment string
		asked              *proxytest.Proxy
	}{
		{proxy: one.URL, asked: one}, {proxy: two.URL, environment: env.URL, asked: two}, {environment: env.URL, asked: env}, {proxy: one.URL, asked: one},
	} {
		now.HTTPProxy = tc.proxy
		t.Setenv("HTTP_PROXY", tc.environment)
		if body, err := get(t, client, url); err != nil || body != "here" {
			t.Fatalf("step %d: %q, %v", step, body, err)
		}
		for _, p := range []*proxytest.Proxy{one, two, env} {
			if p == tc.asked {
				p.WantAsked(t, "the proxy that is set", "GET "+url)
			} else {
				p.WantAsked(t, "another proxy")
			}
		}
	}

	now.HTTPProxy = ""
	t.Setenv("HTTP_PROXY", "")
	if _, err := get(t, client, url); err == nil {
		t.Error("the download works without a proxy: the test proves nothing")
	}
}

// A connection that waits is not used again when the way changes. Over HTTP/2
// Go would do so: it looks for one to the same server only.
func TestSource_AChangeClosesTheConnectionsThatWait(t *testing.T) {
	noEnvironment(t)
	place := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, r.Proto) }))
	place.EnableHTTP2 = true
	place.StartTLS()
	defer place.Close()
	hosts := map[string]string{"example.com:443": strings.TrimPrefix(place.URL, "https://")}
	one, two := proxytest.New(t, hosts), proxytest.New(t, hosts)
	now := k4allv1alpha1.ProxyConfig{HTTPSProxy: one.URL}
	transport := NewSource(func(context.Context) (Settings, error) { return FromClusterConfig(&now, nil) }).Transport()
	transport.(*following).transport.TLSClientConfig = place.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	client := &http.Client{Transport: transport}

	for _, p := range []*proxytest.Proxy{one, two, one} {
		now.HTTPSProxy = p.URL
		if body, err := get(t, client, "https://example.com/a"); err != nil || body != "HTTP/2.0" {
			t.Fatalf("%q, %v; want an answer over HTTP/2", body, err)
		}
		p.WantAsked(t, "the proxy that is set", "CONNECT example.com:443")
	}
}

// A proxy that cannot be told is not gone past.
func TestSource_SettingsThatCannotBeRead(t *testing.T) {
	noEnvironment(t)
	asked := false
	place := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked = true }))
	defer place.Close()
	source := NewSource(func(context.Context) (Settings, error) { return Settings{}, errors.New("no answer") })
	_, err := get(t, &http.Client{Transport: source.Transport()}, place.URL)
	if !errors.Is(err, ErrSettings) || !strings.Contains(err.Error(), "no answer") || asked {
		t.Errorf("%v (asked directly: %t), want ErrSettings and why", err, asked)
	}
}
