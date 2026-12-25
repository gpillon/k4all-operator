package controller

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"

	"github.com/gpillon/k4all-operator/internal/controller/hooks"
)

// The Deployment names the images that the operator starts by itself, and they
// are the defaults in Go: an operator that is started another way (go run, a
// test) uses the same ones.
func TestManagerManifest_NamesTheHelperImages(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "manager", "manager.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var args []string
	for _, doc := range strings.Split(string(raw), "\n---\n") {
		var d appsv1.Deployment
		if err := yaml.Unmarshal([]byte(doc), &d); err != nil {
			t.Fatal(err)
		}
		if d.Kind != "Deployment" {
			continue
		}
		for _, c := range d.Spec.Template.Spec.Containers {
			args = append(args, c.Args...)
		}
	}
	for _, want := range []string{
		"--node-runner-image=" + DefaultNodeRunnerImage,
		"--tools-image=" + hooks.DefaultToolsImage,
	} {
		if !slices.Contains(args, want) {
			t.Errorf("config/manager/manager.yaml does not have %q; its arguments: %q", want, args)
		}
	}
}
