package egress

import (
	"fmt"
	"net/http"
	"net/url"

	"k8s.io/client-go/rest"
)

// WithoutProxy returns config for clients that go straight to the API server,
// whatever the environment and the ClusterConfig say: a NO_PROXY without the
// network of the Services would send them to the proxy, and the operator would
// do nothing any more while its pod is Ready.
//
// A rest.Config with a Proxy function is not enough: client-go shares one
// connection among the clients of a config, and does not when it has such a
// function. Helm makes a client for each object of a chart. So the one
// transport is made here, and config carries it in place of its TLS settings.
func WithoutProxy(config *rest.Config) (*rest.Config, error) {
	never := func(*http.Request) (*url.URL, error) { return nil, nil }
	direct := rest.CopyConfig(config)
	if direct.Transport != nil {
		return direct, nil // its own way already
	}
	if direct.ExecProvider != nil || direct.AuthProvider != nil {
		// A developer's kubeconfig: its plugin sets the TLS settings of each
		// client.
		direct.Proxy = never
		return direct, nil
	}
	// A host without a scheme takes it from the TLS settings.
	host, _, err := rest.DefaultServerUrlFor(config)
	if err != nil {
		return nil, fmt.Errorf("the address of the API server: %w", err)
	}
	transport, err := rest.TransportFor(&rest.Config{
		TLSClientConfig: config.TLSClientConfig, DisableCompression: config.DisableCompression, Dial: config.Dial, Proxy: never,
	})
	if err != nil {
		return nil, fmt.Errorf("the connection to the API server: %w", err)
	}
	direct.Host = host.String()
	direct.Transport, direct.TLSClientConfig, direct.Dial, direct.Proxy = transport, rest.TLSClientConfig{}, nil, nil
	return direct, nil
}
