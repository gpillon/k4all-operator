package egress

import (
	"context"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
)

const hostile = "EGRESS_TEST_HOSTILE_ENVIRONMENT"

// The address of the API server inside of a cluster. The proxy of a site
// cannot reach it.
const apiAddress = "10.96.0.1:443"

// Go reads the environment's proxies once for a process, so the test runs in
// one of its own: with a proxy, and a NO_PROXY that lacks the network of the
// Services. The ClusterConfig is in no client's config, so it cannot change
// this.
func TestWithoutProxy_AHostileEnvironment(t *testing.T) {
	if os.Getenv(hostile) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestWithoutProxy_AHostileEnvironment$", "-test.v")
		cmd.Env = append(os.Environ(), hostile+"=yes", "HTTPS_PROXY=http://proxy.example.com:3128", "https_proxy=http://proxy.example.com:3128",
			"HTTP_PROXY=http://proxy.example.com:3128", "NO_PROXY=127.0.0.1,localhost,.svc,.cluster.local", "no_proxy=127.0.0.1,localhost,.svc,.cluster.local")
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "--- PASS: TestWithoutProxy_AHostileEnvironment") {
			t.Fatalf("in the hostile environment: %v\n%s", err, out)
		}
		return
	}

	var connections atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"NodeList","apiVersion":"v1","items":[]}`))
	}))
	server.EnableHTTP2 = true
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.StartTLS()
	defer server.Close()

	var mu sync.Mutex
	var dialled []string
	config := &rest.Config{
		Host: "https://" + apiAddress, BearerToken: "token",
		TLSClientConfig: rest.TLSClientConfig{ServerName: "example.com",
			CAData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})},
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			mu.Lock()
			dialled = append(dialled, address)
			mu.Unlock()
			if address != apiAddress {
				return nil, errors.New("no such host")
			}
			return (&net.Dialer{}).DialContext(ctx, network, strings.TrimPrefix(server.URL, "https://"))
		},
	}
	nodes := func(config *rest.Config) error {
		dialled = nil
		clients, err := kubernetes.NewForConfig(config)
		if err != nil {
			return err
		}
		_, err = clients.CoreV1().Nodes().List(context.Background(), metav1.ListOptions{})
		return err
	}

	if err := nodes(config); err == nil || len(dialled) == 0 || dialled[0] != "proxy.example.com:3128" {
		t.Fatalf("a client without WithoutProxy: %v, went to %q; the environment is not hostile, and the test proves nothing", err, dialled)
	}

	direct, err := WithoutProxy(config)
	if err != nil {
		t.Fatal(err)
	}
	connections.Store(0)
	if err := nodes(direct); err != nil || len(dialled) != 1 || dialled[0] != apiAddress {
		t.Errorf("List: %v, went to %q, want %s alone", err, dialled, apiAddress)
	}
	// Helm makes a client for each object: they share the one connection.
	for range 5 {
		if err := nodes(rest.CopyConfig(direct)); err != nil || len(dialled) != 0 {
			t.Errorf("another client: %v, connected to %q", err, dialled)
		}
	}
	other, err := metadata.NewForConfig(direct)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Resource(schema.GroupVersionResource{Version: "v1", Resource: "nodes"}).Get(context.Background(), "a", metav1.GetOptions{}); err != nil &&
		strings.Contains(err.Error(), "proxy") {
		t.Errorf("the metadata client: %v", err)
	}
	if n := connections.Load(); n != 1 {
		t.Errorf("%d connections for all clients, want 1", n)
	}
}

// A kubeconfig can name the server without its scheme, and has client
// certificates: the scheme came from them.
func TestWithoutProxy_AHostWithoutAScheme(t *testing.T) {
	config := &rest.Config{Host: "10.0.0.1:6443", TLSClientConfig: rest.TLSClientConfig{Insecure: true}}
	direct, err := WithoutProxy(config)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(direct.Host, "https://10.0.0.1:6443") || config.Transport != nil || !config.Insecure {
		t.Errorf("host %q, want https; the config given: %+v, want it as it was", direct.Host, config)
	}
}
