package egress

import (
	"errors"
	"net/url"
	"strings"
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

const (
	address = "http://proxy.example.com:3128"
	secret  = "http://operator:pa55word@proxy.example.com:3128"
)

func fromClusterConfig(t *testing.T, proxy k4allv1alpha1.ProxyConfig, direct ...string) Settings {
	t.Helper()
	s, err := FromClusterConfig(&proxy, direct)
	if err != nil {
		t.Fatalf("FromClusterConfig: %v", err)
	}
	return s
}

// k4all writes the three fields empty into every ClusterConfig, and a noProxy
// alone is no proxy: neither turns anything on.
func TestFromClusterConfig_NoProxy(t *testing.T) {
	for name, proxy := range map[string]*k4allv1alpha1.ProxyConfig{
		"absent": nil, "empty": {}, "blanks": {HTTPProxy: " ", HTTPSProxy: " "}, "noProxy alone": {NoProxy: "10.0.0.0/8"},
	} {
		s, err := FromClusterConfig(proxy, []string{"10.96.0.0/16"})
		if err != nil || s != (Settings{}) || s.FromClusterConfig() || s.Env() != nil {
			t.Errorf("%s: %+v, %v; want no settings", name, s, err)
		}
	}
}

// What the admin wrote stays and comes first. What the cluster needs and it
// lacks is added.
func TestFromClusterConfig_CompletesNoProxy(t *testing.T) {
	for name, tc := range map[string]struct{ wrote, want string }{
		"nothing": {"", "127.0.0.1,localhost,.svc,.cluster.local,10.96.0.0/16,192.0.2.0/24"},
		"some": {"registry.example.com, 10.96.0.0/16,.svc",
			"registry.example.com, 10.96.0.0/16,.svc,127.0.0.1,localhost,.cluster.local,192.0.2.0/24"},
		"a comma at the end":  {"a.example,", "a.example,127.0.0.1,localhost,.svc,.cluster.local,10.96.0.0/16,192.0.2.0/24"},
		"nothing goes by one": {"*", "*"},
	} {
		s := fromClusterConfig(t, k4allv1alpha1.ProxyConfig{HTTPSProxy: address, NoProxy: tc.wrote}, "10.96.0.0/16", "192.0.2.0/24", "192.0.2.0/24", "")
		if s.NoProxy != tc.want {
			t.Errorf("%s: noProxy %q, want %q", name, s.NoProxy, tc.want)
		}
	}
	s := fromClusterConfig(t, k4allv1alpha1.ProxyConfig{HTTPSProxy: address}, "10.96.0.0/16")
	for host, through := range map[string]bool{
		"github.com": true, "10.97.0.1": true, "10.96.0.1:443": false, "hangar.hangar.svc": false, "a.b.svc.cluster.local": false, "localhost": false,
	} {
		if proxy, err := s.ProxyFunc()(&url.URL{Scheme: "https", Host: host}); err != nil || (proxy != nil) != through {
			t.Errorf("%s goes through %v (%v), want the proxy: %t", host, proxy, err, through)
		}
	}
}

// An address that is none is named by its field. What it holds can be a
// password, and part of it can pass for the host.
func TestFromClusterConfig_WhatIsNoAddress(t *testing.T) {
	for _, good := range []string{address, address + "/", secret, "proxy.example.com:3128", "https://proxy.example.com", "socks5://10.0.0.1:1080", "http://[fd00::1]:3128",
		"http://user:pa%23ss@proxy.example.com:3128"} {
		if _, err := FromClusterConfig(&k4allv1alpha1.ProxyConfig{HTTPProxy: good}, nil); err != nil {
			t.Errorf("%s: %v", good, err)
		}
	}
	for _, bad := range []string{"http://user:12#hidden@proxy.example.com:3128", "http://user:12/hidden@proxy.example.com:3128",
		"http://user:12?hidden@proxy.example.com:3128", "http://user:hid%zzen@proxy.example.com:3128", "http://user:hidden@", "ftp://hidden.example.com", "http://", "a hidden:3128"} {
		_, err := FromClusterConfig(&k4allv1alpha1.ProxyConfig{HTTPSProxy: bad}, nil)
		if err == nil || !strings.Contains(err.Error(), "spec.proxy.httpsProxy") {
			t.Errorf("%s: %v, want an error that names the field", bad, err)
		} else if strings.Contains(err.Error(), "hid") || strings.Contains(err.Error(), "user") {
			t.Errorf("the error says what the field holds: %v", err)
		}
	}
}

func TestSettings_Env(t *testing.T) {
	s := fromClusterConfig(t, k4allv1alpha1.ProxyConfig{HTTPSProxy: secret, NoProxy: "a.example"}, "10.96.0.0/16")
	got := map[string]string{}
	for _, v := range s.Env() {
		got[v.Name] = v.Value
	}
	noProxy := "a.example,127.0.0.1,localhost,.svc,.cluster.local,10.96.0.0/16"
	want := map[string]string{"HTTPS_PROXY": secret, "https_proxy": secret, "NO_PROXY": noProxy, "no_proxy": noProxy}
	if len(got) != len(want) {
		t.Errorf("env %q, want %q", got, want)
	}
	for name, value := range want {
		if got[name] != value {
			t.Errorf("%s is %q, want %q", name, got[name], value)
		}
	}
}

// The message says which way a download went, with the host of the proxy and
// without its password. The error under it stays the same one.
func TestSettings_Explain(t *testing.T) {
	failed := errors.New("i/o timeout")
	both := fromClusterConfig(t, k4allv1alpha1.ProxyConfig{HTTPProxy: "http://other.example.com:8080", HTTPSProxy: secret, NoProxy: "registry.example.com"})
	for _, tc := range []struct {
		settings     Settings
		source, want string
	}{
		{both, "https://github.com/a.yaml", "i/o timeout (through the proxy proxy.example.com:3128 of the ClusterConfig)"},
		{both, "http://github.com/a.yaml", "i/o timeout (through the proxy other.example.com:8080 of the ClusterConfig)"},
		{both, "oci://ghcr.io/charts/a", "i/o timeout (through the proxy proxy.example.com:3128 of the ClusterConfig)"},
		{both, "https://registry.example.com/a", "i/o timeout (without the proxy proxy.example.com:3128 of the ClusterConfig: its noProxy has registry.example.com)"},
		{fromClusterConfig(t, k4allv1alpha1.ProxyConfig{HTTPProxy: secret}), "https://github.com/a",
			"i/o timeout (without a proxy: spec.proxy.httpsProxy of the ClusterConfig is empty)"},
		{Settings{}, "https://github.com/a", "i/o timeout"},
	} {
		got := tc.settings.Explain(tc.source, failed)
		if got.Error() != tc.want || !errors.Is(got, failed) {
			t.Errorf("%s: %v, want %q", tc.source, got, tc.want)
		}
	}
	if both.Explain("https://github.com/a", nil) != nil {
		t.Error("an explanation without an error")
	}
	t.Setenv("HTTPS_PROXY", secret)
	t.Setenv("https_proxy", "")
	if got, want := FromEnvironment().Explain("https://github.com/a", failed).Error(),
		"i/o timeout (through the proxy proxy.example.com:3128 of the operator's environment)"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}
