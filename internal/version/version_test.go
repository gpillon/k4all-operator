package version

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type here struct{}

// The linker says nothing about a variable that does not exist, and the
// operator would not know what it is.
func TestDockerfile_SetsVersion(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "-X " + reflect.TypeFor[here]().PkgPath() + ".Version=${VERSION}"; !strings.Contains(string(raw), want) {
		t.Errorf("the Dockerfile does not have %q", want)
	}
}

func TestRelease(t *testing.T) {
	defer func(v string) { Version = v }(Version)
	for v, want := range map[string]string{"": "", "latest": "", "v0.10.0": "v0.10.0", "v0.9.0-alpha.309.1": "v0.9.0-alpha.309.1"} {
		if Version = v; Release() != want {
			t.Errorf("Release() of %q = %q, want %q", v, Release(), want)
		}
	}
	if !Same("v0.10.0", "0.10.0") || Same("v0.10.0", "v0.10.1") {
		t.Error("Same")
	}
}
