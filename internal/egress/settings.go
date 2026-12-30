// Package egress is the operator's way out of the cluster: the proxy that its
// downloads go through (Settings, Source), and the client of the API server,
// which never goes through one (WithoutProxy).
package egress

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"golang.org/x/net/http/httpproxy"
	corev1 "k8s.io/api/core/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// ErrSettings is wrapped by the error of a download that was not tried,
// because its proxy cannot be told. The next try finds the same.
var ErrSettings = errors.New("the proxy of the downloads cannot be told")

// AddressError is a field of spec.proxy that holds no address of a proxy. It
// does not say what the field holds: that can be a password.
type AddressError struct{ Field string }

func (e AddressError) Error() string {
	return "spec.proxy." + e.Field + " of the ClusterConfig is not the address of a proxy, like http://proxy.example.com:3128"
}

// Settings are the proxies of the downloads at one moment. The zero value has
// none. The addresses can hold a password: they go into no message, log or
// status, only the host does (Explain).
type Settings struct {
	httpproxy.Config
	// fromCluster: of spec.proxy of the ClusterConfig, not of the
	// environment of the operator's process.
	fromCluster bool
}

// IsSet tells whether spec.proxy of a ClusterConfig names a proxy. A noProxy
// alone is none: k4all writes the three fields empty into every
// ClusterConfig.
func IsSet(proxy *k4allv1alpha1.ProxyConfig) bool {
	return proxy != nil && (strings.TrimSpace(proxy.HTTPProxy) != "" || strings.TrimSpace(proxy.HTTPSProxy) != "")
}

// alwaysDirect are the names that every cluster reaches without a proxy.
var alwaysDirect = []string{"127.0.0.1", "localhost", ".svc", ".cluster.local"}

// FromClusterConfig are the settings of spec.proxy: noProxy is what the admin
// wrote, then alwaysDirect and direct, the networks and addresses of the
// cluster, that it lacks. The error is an AddressError.
func FromClusterConfig(proxy *k4allv1alpha1.ProxyConfig, direct []string) (Settings, error) {
	if !IsSet(proxy) {
		return Settings{}, nil
	}
	s := Settings{fromCluster: true}
	s.HTTPProxy, s.HTTPSProxy = strings.TrimSpace(proxy.HTTPProxy), strings.TrimSpace(proxy.HTTPSProxy)
	for _, field := range []struct{ name, value string }{{"httpProxy", s.HTTPProxy}, {"httpsProxy", s.HTTPSProxy}} {
		if field.value != "" && !isProxyAddress(field.value) {
			return Settings{}, AddressError{Field: field.name}
		}
	}
	s.NoProxy = completed(proxy.NoProxy, append(slices.Clone(alwaysDirect), direct...))
	return s, nil
}

// completed is noProxy with the entries that it lacks. A "*" alone, nothing
// goes through a proxy, stays alone: curl reads it only then.
func completed(noProxy string, entries []string) string {
	var out []string
	if noProxy = strings.Trim(noProxy, ", \t\n"); noProxy != "" {
		out = append(out, noProxy)
	}
	if noProxy == "*" {
		return noProxy
	}
	has := strings.FieldsFunc(noProxy, func(r rune) bool { return r == ',' || r == ' ' })
	for _, entry := range entries {
		if entry != "" && !slices.Contains(has, entry) {
			has, out = append(has, entry), append(out, entry)
		}
	}
	return strings.Join(out, ",")
}

// isProxyAddress tells whether value is an address that Go and curl both take
// for a proxy: scheme://[user:password@]host[:port], or without the scheme,
// which is then http. Anything after the host is most often a password with a
// character that must be escaped (#, /, ?): what stands before it would pass
// for the host.
func isProxyAddress(value string) bool {
	if !strings.Contains(value, "://") {
		value = "http://" + value
	}
	u, err := url.Parse(value)
	return err == nil && slices.Contains([]string{"http", "https", "socks5", "socks5h"}, u.Scheme) &&
		u.Hostname() != "" && (u.Path == "" || u.Path == "/") && u.RawQuery == "" && !u.ForceQuery && !strings.Contains(value, "#")
}

// FromEnvironment are the settings of the operator's process: what every Go
// program takes when nothing else is said.
func FromEnvironment() Settings { return Settings{Config: *httpproxy.FromEnvironment()} }

// none tells whether no download goes through a proxy.
func (s Settings) none() bool { return s.HTTPProxy == "" && s.HTTPSProxy == "" }

// FromClusterConfig tells whether the settings are those of the
// ClusterConfig: only these reach the pods and Jobs that the operator makes.
func (s Settings) FromClusterConfig() bool { return s.fromCluster && !s.none() }

// Env are the settings as the environment of a container that downloads, none
// when they are not the ClusterConfig's. curl reads http_proxy in small
// letters only, other programs the names in capitals.
func (s Settings) Env() []corev1.EnvVar {
	if !s.FromClusterConfig() {
		return nil
	}
	var env []corev1.EnvVar
	for _, v := range []corev1.EnvVar{
		{Name: "HTTP_PROXY", Value: s.HTTPProxy}, {Name: "HTTPS_PROXY", Value: s.HTTPSProxy}, {Name: "NO_PROXY", Value: s.NoProxy},
	} {
		if v.Value != "" {
			env = append(env, v, corev1.EnvVar{Name: strings.ToLower(v.Name), Value: v.Value})
		}
	}
	return env
}

// Explain adds to the error of a download from source which way it went, when
// a proxy is set: through the proxy, or past it and why. It names the host of
// the proxy, never its user and password.
func (s Settings) Explain(source string, err error) error {
	if err == nil || s.none() || errors.Is(err, ErrSettings) {
		return err
	}
	u, parseErr := url.Parse(source)
	if parseErr != nil {
		return err
	}
	if u.Scheme == "oci" {
		u.Scheme = "https"
	}
	of, field, address := "the operator's environment", "HTTP_PROXY", s.HTTPProxy
	if u.Scheme == "https" {
		field, address = "HTTPS_PROXY", s.HTTPSProxy
	}
	noProxy := "NO_PROXY"
	if s.fromCluster {
		of, noProxy = "the ClusterConfig", "noProxy"
		field = map[string]string{"HTTP_PROXY": "spec.proxy.httpProxy", "HTTPS_PROXY": "spec.proxy.httpsProxy"}[field]
	}
	if address == "" {
		return fmt.Errorf("%w (without a proxy: %s of %s is empty)", err, field, of)
	}
	proxy, proxyErr := s.ProxyFunc()(u)
	switch {
	case proxyErr != nil:
		return err
	case proxy == nil:
		return fmt.Errorf("%w (without the proxy %s of %s: its %s has %s)", err, hostOf(address), of, noProxy, u.Hostname())
	}
	return fmt.Errorf("%w (through the proxy %s of %s)", err, proxy.Host, of)
}

// hostOf is the host and port of the address of a proxy.
func hostOf(address string) string {
	if !strings.Contains(address, "://") {
		address = "http://" + address
	}
	if u, err := url.Parse(address); err == nil {
		return u.Host
	}
	return ""
}
