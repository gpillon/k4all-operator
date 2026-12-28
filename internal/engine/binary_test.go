package engine

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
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
