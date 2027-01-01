package engine

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// A download that fails leaves the program that is there as it is. Before, the
// page of a 404 became the program, and the component said Installed (#208).
func TestSingleBinaryScript(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tool" {
			http.Error(w, "no such file", http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte("new"))
	}))
	defer server.Close()

	for path, want := range map[string]struct {
		content string
		fails   bool
	}{
		"/tool": {content: "new"},
		"/gone": {content: "old", fails: true},
	} {
		t.Run(path, func(t *testing.T) {
			dir := t.TempDir()
			program := filepath.Join(dir, "virtctl")
			if err := os.WriteFile(program, []byte("old"), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", "-c", singleBinaryScript("virtctl", "virtctl", server.URL+path, "/usr/local/bin"))
			cmd.Env = append(os.Environ(), "TARGET="+dir)
			if out, err := cmd.CombinedOutput(); (err != nil) != want.fails {
				t.Fatalf("error %v, want one: %v\n%s", err, want.fails, out)
			}
			got, err := os.ReadFile(program)
			if err != nil || string(got) != want.content {
				t.Errorf("the program is %q (%v), want %q", got, err, want.content)
			}
			info, err := os.Stat(program)
			if err != nil || (info.Mode().Perm() == 0o755) == want.fails {
				t.Errorf("the program's mode: %v (%v)", info.Mode(), err)
			}
			if files, _ := os.ReadDir(dir); len(files) != 1 {
				t.Errorf("a download that failed stays on the node: %v", files)
			}
		})
	}
}

// jobScript is the script of the Job with which the operator installs a
// component. The Job is not created: nothing waits for it.
func jobScript(t *testing.T, name string, spec k4allv1alpha1.ComponentSpec) string {
	t.Helper()
	var script string
	c := interceptor.NewClient(fake.NewClientBuilder().Build(), interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			if job, ok := obj.(*batchv1.Job); ok {
				script = job.Spec.Template.Spec.Containers[0].Command[2]
			}
			return errors.New("only read")
		},
	})
	_, err := New(c, nil, logr.Discard(), "tools").ReconcileComponent(context.Background(), name, spec, nil)
	if script == "" {
		t.Fatalf("no Job for %s: %v", name, err)
	}
	return script
}

// A program is the build for the node that the Job runs on, whatever the
// architecture of the operator's node is (#302). This test runs on one
// architecture, so one of the two nodes always has another one.
func TestBinaryIsForTheArchitectureOfItsNode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		content := []byte(r.URL.Path)
		if !strings.HasSuffix(r.URL.Path, ".tar.gz") {
			_, _ = w.Write(content)
			return
		}
		zipped := gzip.NewWriter(w)
		archive := tar.NewWriter(zipped)
		_ = archive.WriteHeader(&tar.Header{Name: "cilium", Mode: 0o755, Size: int64(len(content))})
		_, _ = archive.Write(content)
		_ = archive.Close()
		_ = zipped.Close()
	}))
	defer server.Close()

	for name, tool := range map[string]struct{ source, program, build string }{
		"cilium-cli": {"/{{ version }}/cilium-linux-{{ arch }}.tar.gz", "cilium", "/v1/cilium-linux-ARCH.tar.gz"},
		"virtctl":    {"/{{ version }}/virtctl-{{ version }}-linux-{{ arch }}", "virtctl", "/v1/virtctl-v1-linux-ARCH"},
	} {
		script := jobScript(t, name, k4allv1alpha1.ComponentSpec{
			Type: k4allv1alpha1.ComponentTypeBinary, Version: "v1", Source: server.URL + tool.source,
		})
		for machine, arch := range map[string]string{"x86_64": "amd64", "aarch64": "arm64", "riscv64": ""} {
			t.Run(name+" on "+machine, func(t *testing.T) {
				bin, target := t.TempDir(), t.TempDir()
				uname := "#!/bin/sh\necho " + machine + "\n"
				if err := os.WriteFile(filepath.Join(bin, "uname"), []byte(uname), 0o700); err != nil { //nolint:gosec // it is run
					t.Fatal(err)
				}
				program := filepath.Join(target, tool.program)
				if err := os.WriteFile(program, []byte("old"), 0o600); err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command("sh", "-c", script)
				cmd.Env = append(os.Environ(), "TARGET="+target, "TMPDIR="+t.TempDir(), "PATH="+bin+":"+os.Getenv("PATH"))
				out, err := cmd.CombinedOutput()

				want := strings.Replace(tool.build, "ARCH", arch, 1)
				if arch == "" {
					want = "old"
					if err == nil || !strings.Contains(string(out), "no build for the architecture of this node, "+machine) {
						t.Errorf("error %v, want one that names the architecture\n%s", err, out)
					}
				} else if err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
				if got, err := os.ReadFile(program); err != nil || string(got) != want {
					t.Errorf("the program is %q (%v), want %q", got, err, want)
				}
			})
		}
	}
}
