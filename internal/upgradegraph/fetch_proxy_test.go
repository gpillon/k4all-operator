package upgradegraph

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/egress"
	"github.com/gpillon/k4all-operator/internal/egress/proxytest"
)

// The graph comes through the proxy of the ClusterConfig, and a failure names
// the proxy without its password.
func TestFetcher_ReadsTheGraphThroughTheProxy(t *testing.T) {
	var failing atomic.Bool
	var hits atomic.Int32
	server := graphServer(t, &failing, &hits)
	proxy := proxytest.New(t, map[string]string{"graph.example:80": strings.TrimSuffix(strings.TrimPrefix(server, "http://"), "/upgrade-graph.json")})
	spec := k4allv1alpha1.ProxyConfig{HTTPProxy: proxy.WantLogin("operator", "pa55word")}
	f := &Fetcher{Egress: egress.NewSource(func(context.Context) (egress.Settings, error) { return egress.FromClusterConfig(&spec, nil) })}
	const url = "http://graph.example/upgrade-graph.json"

	if g, err := f.Get(context.Background(), url); err != nil || len(g.Releases) != 1 {
		t.Fatalf("Get: %+v, %v", g, err)
	}
	proxy.WantAsked(t, "Get", "GET "+url)

	spec.HTTPProxy = strings.Replace(spec.HTTPProxy, "pa55word", "an0ther", 1)
	_, err := f.Get(context.Background(), url+"?again")
	if err == nil || !strings.Contains(err.Error(), "through the proxy "+proxy.Host()) || strings.Contains(err.Error(), "an0ther") {
		t.Errorf("a wrong password: %v, want the proxy's host alone", err)
	}
	if hits.Load() != 1 {
		t.Errorf("the graph was read %d times, want once", hits.Load())
	}
}
