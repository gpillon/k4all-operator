package crdcompat

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Masterminds/semver/v3"
)

// root is the repository root, from this package.
const root = "../.."

// The CRDs this tree generates are an additive change of the ones of the
// release before (ADR-0001 as amended): a change that is not ships in a
// k4all minor, never in a patch, and acknowledgements.yaml names it.
func TestCRDsAreAdditiveSinceThePreviousRelease(t *testing.T) {
	ref, err := PreviousRelease(root)
	if err != nil {
		t.Fatal(err)
	}
	prev, err := CRDsAt(root, ref, "config/crd/bases")
	if err != nil {
		t.Fatal(err)
	}
	next, err := CRDsIn(filepath.Join(root, "config", "crd", "bases"))
	if err != nil {
		t.Fatal(err)
	}
	if len(prev) == 0 || len(next) == 0 {
		t.Fatalf("%d CRDs at %s, %d in config/crd/bases", len(prev), ref, len(next))
	}
	acks, err := ReadAcknowledgements("acknowledgements.yaml")
	if err != nil {
		t.Fatal(err)
	}
	building, err := Building(root)
	if err != nil {
		t.Fatal(err)
	}
	acknowledged, problems := Judge(Compare(prev, next), acks, semver.MustParse(ref), building)
	for _, v := range acknowledged {
		t.Logf("not additive since %s, acknowledged: %s", ref, v)
	}
	for _, p := range problems {
		t.Error(p)
	}
	if len(problems) > 0 {
		t.Log("k4all ADR-0001: a CRD change of k4all-operator fits a k4all patch only when it adds optional " +
			"fields, enum values, status fields, condition types or kinds, without CRD defaults, and new validation " +
			"covers only new fields; anything else ships in a minor, with an entry in " +
			"internal/crdcompat/acknowledgements.yaml that names it")
	}
	t.Logf("%d CRDs compared with %s", len(prev), ref)
}

// gitRepo is a repository of empty commits for PreviousRelease.
type gitRepo struct {
	t   *testing.T
	dir string
}

func newGitRepo(t *testing.T) *gitRepo {
	r := &gitRepo{t: t, dir: t.TempDir()}
	r.git("init", "-q", "-b", "main")
	return r
}

func (r *gitRepo) git(args ...string) {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.invalid",
		"-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}, args...)...)
	cmd.Dir = r.dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		r.t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
}

// commit makes an empty commit with the tags given.
func (r *gitRepo) commit(tags ...string) {
	r.t.Helper()
	r.git("commit", "-q", "--allow-empty", "-m", "commit")
	for _, tag := range tags {
		r.git("tag", tag)
	}
}

func TestPreviousRelease(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(r *gitRepo)
		want  string
	}{
		{"an untagged HEAD builds the next release", func(r *gitRepo) {
			r.commit("v0.6.0")
			r.commit("v0.6.1-rc.1")
			r.commit("v0.6.1", "latest")
			r.commit()
		}, "v0.6.1"},
		{"a prerelease after the release is not one", func(r *gitRepo) {
			r.commit("v0.6.1")
			r.commit("v0.7.0-rc.1")
			r.commit()
		}, "v0.6.1"},
		{"a release build compares with the release before", func(r *gitRepo) {
			r.commit("v0.6.1")
			r.commit("v0.7.0")
		}, "v0.6.1"},
		{"a prerelease build too", func(r *gitRepo) {
			r.commit("v0.6.1")
			r.commit("v0.7.0-rc.2")
		}, "v0.6.1"},
		{"versions compare as versions", func(r *gitRepo) {
			r.commit("v0.9.0")
			r.commit("v0.10.0")
			r.commit()
		}, "v0.10.0"},
		{"a release outside HEAD's history does not count", func(r *gitRepo) {
			r.commit("v0.6.1")
			r.git("checkout", "-q", "-b", "other")
			r.commit("v0.8.0")
			r.git("checkout", "-q", "main")
			r.commit()
		}, "v0.6.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGitRepo(t)
			tc.build(r)
			got, err := PreviousRelease(r.dir)
			if err != nil || got != tc.want {
				t.Fatalf("PreviousRelease = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

// What Judge gets for a tag: a release candidate builds its own version, and
// is compared with the last release, not with the candidate before it.
func TestBuilding(t *testing.T) {
	r := newGitRepo(t)
	r.commit("v0.7.5")
	for _, tc := range []struct{ tag, want string }{
		{"", ""},
		{"v0.8.0-rc.1", "0.8.0-rc.1"},
		{"v0.8.0-rc.2", "0.8.0-rc.2"},
		{"v0.8.0", "0.8.0"},
	} {
		r.commit()
		if tc.tag != "" {
			r.git("tag", tc.tag)
		}
		got := ""
		building, err := Building(r.dir)
		if building != nil {
			got = building.String()
		}
		if err != nil || got != tc.want {
			t.Errorf("tag %q: Building = %q, %v; want %q", tc.tag, got, err, tc.want)
		}
		if previous, err := PreviousRelease(r.dir); err != nil || previous != "v0.7.5" {
			t.Errorf("tag %q: PreviousRelease = %q, %v; want v0.7.5", tc.tag, previous, err)
		}
	}
}

func TestPreviousRelease_NoTagSaysHowToGetThem(t *testing.T) {
	r := newGitRepo(t)
	r.commit("v0.7.0-rc.1", "latest")
	_, err := PreviousRelease(r.dir)
	if err == nil || !strings.Contains(err.Error(), "fetch-depth: 0") {
		t.Fatalf("err %v, want how to fetch the tags", err)
	}
}
