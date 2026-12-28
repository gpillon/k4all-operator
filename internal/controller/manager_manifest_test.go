package controller

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

// managerPod is the pod of the operator's Deployment.
func managerPod(t *testing.T) corev1.PodSpec {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "manager", "manager.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range strings.Split(string(raw), "\n---\n") {
		var d appsv1.Deployment
		if err := yaml.Unmarshal([]byte(doc), &d); err != nil {
			t.Fatal(err)
		}
		if d.Kind == "Deployment" {
			return d.Spec.Template.Spec
		}
	}
	t.Fatal("config/manager/manager.yaml has no Deployment")
	return corev1.PodSpec{}
}

// The operator repairs the cluster's network, CoreDNS included, so its
// downloads must not need it (#229).
func TestManagerManifest_AsksTheDNSOfTheNode(t *testing.T) {
	if got := managerPod(t).DNSPolicy; got != corev1.DNSDefault {
		t.Errorf("dnsPolicy %q, want %q: the node's DNS servers", got, corev1.DNSDefault)
	}
}

// The Deployment names the images that the operator starts by itself, and they
// are the defaults in Go: an operator that is started another way (go run, a
// test) uses the same ones.
func TestManagerManifest_NamesTheHelperImages(t *testing.T) {
	var args []string
	for _, c := range managerPod(t).Containers {
		args = append(args, c.Args...)
	}
	// A tag for readers, and the digest that decides: a tag can move (#208).
	pinned := regexp.MustCompile(`:[\w.-]+@sha256:[0-9a-f]{64}$`)
	for _, want := range []string{
		"--node-runner-image=" + DefaultNodeRunnerImage,
		"--tools-image=" + hooks.DefaultToolsImage,
	} {
		if !slices.Contains(args, want) {
			t.Errorf("config/manager/manager.yaml does not have %q; its arguments: %q", want, args)
		}
		if !pinned.MatchString(want) {
			t.Errorf("%q does not have a tag and a digest", want)
		}
	}
}
