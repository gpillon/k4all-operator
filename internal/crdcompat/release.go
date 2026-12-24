package crdcompat

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Masterminds/semver/v3"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

// releaseTag is a release or prerelease tag: v1.2.3, v1.2.3-rc.1.
var releaseTag = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)

// PreviousRelease returns the release the CRDs of HEAD are compared with,
// in the git repository at dir: the newest tag vX.Y.Z (not a prerelease) in
// HEAD's history below the version being built. The version being built is
// HEAD's own tag when it has one (v0.7.0, v0.7.0-rc.1: the previous release
// of both is v0.6.1); an untagged HEAD builds the next release, so any
// release in its history counts.
func PreviousRelease(dir string) (string, error) {
	building, err := Building(dir)
	if err != nil {
		return "", err
	}
	merged, err := git(dir, "tag", "--merged", "HEAD")
	if err != nil {
		return "", err
	}
	var best *tag
	for _, t := range versions(merged) {
		if t.v.Prerelease() != "" || (building != nil && !t.v.LessThan(building)) {
			continue
		}
		if best == nil || t.v.GreaterThan(best.v) {
			best = &t
		}
	}
	if best == nil {
		return "", fmt.Errorf("no release tag in the history of HEAD in %s: fetch the tags "+
			"(git fetch --tags; in CI, actions/checkout with fetch-depth: 0)", dir)
	}
	return best.name, nil
}

// Building returns the version HEAD's own tag builds, in the git repository
// at dir: the newest one when it has several, nil when it has none.
func Building(dir string) (*semver.Version, error) {
	head, err := git(dir, "tag", "--points-at", "HEAD")
	if err != nil {
		return nil, err
	}
	var building *semver.Version
	for _, t := range versions(head) {
		if building == nil || t.v.GreaterThan(building) {
			building = t.v
		}
	}
	return building, nil
}

type tag struct {
	name string
	v    *semver.Version
}

func versions(out string) []tag {
	var tags []tag
	for _, name := range strings.Fields(out) {
		if !releaseTag.MatchString(name) {
			continue
		}
		if v, err := semver.NewVersion(name); err == nil {
			tags = append(tags, tag{name: name, v: v})
		}
	}
	return tags
}

// CRDsAt reads the CRDs of the YAML files in dir (relative to the
// repository root) at the git ref, in the repository at repo.
func CRDsAt(repo, ref, dir string) ([]apiextensionsv1.CustomResourceDefinition, error) {
	files, err := git(repo, "ls-tree", "--name-only", ref+":"+dir)
	if err != nil {
		return nil, err
	}
	var crds []apiextensionsv1.CustomResourceDefinition
	for _, f := range strings.Fields(files) {
		if !strings.HasSuffix(f, ".yaml") {
			continue
		}
		data, err := git(repo, "show", ref+":"+path.Join(dir, f))
		if err != nil {
			return nil, err
		}
		got, err := parseCRDs(data)
		if err != nil {
			return nil, fmt.Errorf("%s:%s: %w", ref, path.Join(dir, f), err)
		}
		crds = append(crds, got...)
	}
	return crds, nil
}

// CRDsIn reads the CRDs of the YAML files in dir.
func CRDsIn(dir string) ([]apiextensionsv1.CustomResourceDefinition, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, err
	}
	var crds []apiextensionsv1.CustomResourceDefinition
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		got, err := parseCRDs(string(data))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		crds = append(crds, got...)
	}
	return crds, nil
}

func parseCRDs(data string) ([]apiextensionsv1.CustomResourceDefinition, error) {
	var crds []apiextensionsv1.CustomResourceDefinition
	for _, doc := range strings.Split("\n"+data, "\n---") {
		if strings.TrimSpace(doc) == "" {
			continue
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.UnmarshalStrict([]byte(doc), &crd); err != nil {
			return nil, err
		}
		if crd.Kind != "CustomResourceDefinition" {
			return nil, fmt.Errorf("a %s, not a CustomResourceDefinition", crd.Kind)
		}
		crds = append(crds, crd)
	}
	return crds, nil
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}
