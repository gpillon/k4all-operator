package upgradegraph

import (
	"crypto/sha1" //nolint:gosec // a git blob id, not a secret
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	shipped05 "github.com/gpillon/k4all-operator/internal/upgradegraph/shipped/v0_5"
	shipped07 "github.com/gpillon/k4all-operator/internal/upgradegraph/shipped/v0_7"
)

// The readers before v0.8.0 and the list "clusterPatches" (k4all#300,
// section 2): every published operator reads only "releases", so a graph
// with cluster patches gives it the answers it gives without them. The two
// readers are the shipped bytes (internal/upgradegraph/shipped).

// shippedBlobs are the git blob ids of internal/upgradegraph/graph.go at the
// tags: `git rev-parse v0.5.8:internal/upgradegraph/graph.go` and the same
// for v0.7.5.
var shippedBlobs = map[string]string{
	"shipped/v0_5/graph.go": "b5553ed324761e0084ca668e72faa74b5a84cfea",
	"shipped/v0_7/graph.go": "008e4619bab8da6ff8ba8f23f75b9c8f761dfd5b",
}

func TestShippedReaders_AreTheBytesOfTheirTags(t *testing.T) {
	for path, want := range shippedBlobs {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha1.Sum(append([]byte(fmt.Sprintf("blob %d\x00", len(data))), data...)) //nolint:gosec // as above
		if got := hex.EncodeToString(sum[:]); got != want {
			t.Errorf("%s has git blob id %s, want %s: the copy was edited", path, got, want)
		}
	}
}

// answers are what a reader says of a graph, as text: the releases it read,
// the plan between each pair of versions, and what is newer than each.
type answers map[string]string

// reader is one graph reader: its Parse, then Plan and Newer as versions.
type reader struct {
	name  string
	parse func(t *testing.T, data []byte) (releases []string, plan func(current, target string) ([]string, error), newer func(current string) []string, err error)
}

var readers = []reader{
	{"v0.5.8", func(t0 *testing.T, data []byte) ([]string, func(string, string) ([]string, error), func(string) []string, error) {
		g, err := shipped05.Parse(data)
		if err != nil {
			return nil, nil, nil, err
		}
		names := func(rs []shipped05.Release) []string {
			out := make([]string, 0, len(rs))
			for _, r := range rs {
				out = append(out, asJSON(t0, r))
			}
			return out
		}
		return names(g.Releases), func(current, target string) ([]string, error) {
			path, err := g.Plan(current, target)
			return names(path), err
		}, func(current string) []string { return names(g.Newer(current)) }, nil
	}},
	{"v0.7.5", func(t0 *testing.T, data []byte) ([]string, func(string, string) ([]string, error), func(string) []string, error) {
		g, err := shipped07.Parse(data)
		if err != nil {
			return nil, nil, nil, err
		}
		names := func(rs []shipped07.Release) []string {
			out := make([]string, 0, len(rs))
			for _, r := range rs {
				out = append(out, asJSON(t0, r))
			}
			return out
		}
		return names(g.Releases), func(current, target string) ([]string, error) {
			path, err := g.Plan(current, target)
			return names(path), err
		}, func(current string) []string { return names(g.Newer(current)) }, nil
	}},
}

// asJSON is a release as its JSON: its exported fields, the same for every
// reader (the cluster patch marks of this one are not part of it).
func asJSON(t *testing.T, release interface{}) string {
	t.Helper()
	data, err := json.Marshal(release)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// probes are the versions the answers are asked for: every release of the
// 2.8 fixture, node release or cluster patch, one before and one after.
var probes = []string{"v2.7.0", "v2.7.8", "v2.8.0", "v2.8.1", "v2.8.2", "v2.8.3", "v2.8.4", "v2.9.0", "v2.9.1"}

func ask(t *testing.T, r reader, data []byte) answers {
	t.Helper()
	releases, plan, newer, err := r.parse(t, data)
	if err != nil {
		t.Fatalf("%s: Parse: %v", r.name, err)
	}
	out := answers{"releases": strings.Join(releases, "\n")}
	for _, current := range probes {
		out["newer than "+current] = strings.Join(newer(current), "\n")
		for _, target := range append([]string{"", "latest"}, probes...) {
			path, err := plan(current, target)
			answer := strings.Join(path, "\n")
			if err != nil {
				answer = "error: " + err.Error()
			}
			out[fmt.Sprintf("plan %s to %q", current, target)] = answer
		}
	}
	return out
}

// graphVariants are the "clusterPatches" values of the check of k4all#300.
func graphVariants() map[string]interface{} {
	return map[string]interface{}{
		"an empty list":       []interface{}{},
		"the cluster patches": patches28(),
		"a cluster patch with unknown fields": []interface{}{clusterPatch("v2.8.1", "v2.8.0",
			"track", "stable", "kind", "minor", "minFrom", "v2.9.0", "kubernetes", "9.9.9", "digest", "sha256:0")},
		"a blocked one and a second one": []interface{}{clusterPatch("v2.8.1", "v2.8.0", "blocked", true), clusterPatch("v2.8.2", "v2.8.0")},
		"a blocked one with no manifest": []interface{}{entry{"version": "v2.8.1", "imageRelease": "v2.8.0", "blocked": true}},
		"broken entries": []interface{}{entry{"version": "v2.8.1"}, entry{}, "v2.8.2", 284, nil,
			clusterPatch("v2.8.3", "v2.8.0"), clusterPatch("v2.8.1", "v2.6.0")},
		"not a list": "v2.8.1",
	}
}

func TestShippedReaders_GiveTheSameAnswersWithAndWithoutClusterPatches(t *testing.T) {
	without := graphDoc(t, stream28, nil)
	variants := map[string][]byte{"the published fixture": fixture(t)}
	for name, value := range graphVariants() {
		variants[name] = graphDoc(t, stream28, value)
	}
	for _, r := range readers {
		want := ask(t, r, without)
		for name, data := range variants {
			got := ask(t, r, data)
			if name == "the published fixture" {
				// The fixture's releases carry digest, notes and
				// syncManifest: compare it with itself, less the list.
				want := ask(t, r, withoutClusterPatches(t, data))
				expectSameAnswers(t, r.name+", "+name, got, want)
				continue
			}
			expectSameAnswers(t, r.name+", "+name, got, want)
		}
	}
}

func expectSameAnswers(t *testing.T, what string, got, want answers) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: %d answers, want %d", what, len(got), len(want))
	}
	for question, answer := range want {
		if got[question] != answer {
			t.Errorf("%s: %s:\n got %s\nwant %s", what, question, got[question], answer)
		}
	}
}

// withoutClusterPatches is the graph data less its "clusterPatches" key.
func withoutClusterPatches(t *testing.T, data []byte) []byte {
	t.Helper()
	var doc struct {
		Schema   int     `json:"schema"`
		Image    string  `json:"image"`
		Releases []entry `json:"releases"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Releases) == 0 {
		t.Fatal("the graph has no releases")
	}
	return graphDoc(t, doc.Releases, nil)
}

// A published operator asked for a cluster patch finds no such release: the
// ClusterUpgrade ends in NoPath, and no node is asked for anything.
func TestShippedReaders_DoNotKnowAClusterPatch(t *testing.T) {
	data := fixture(t)
	for _, r := range readers {
		_, plan, _, err := r.parse(t, data)
		if err != nil {
			t.Fatalf("%s: Parse: %v", r.name, err)
		}
		for _, current := range []string{"v2.7.8", "v2.8.0"} {
			if _, err := plan(current, "v2.8.1"); err == nil || !strings.Contains(err.Error(), "release v2.8.1 is not in the upgrade graph or is blocked") {
				t.Errorf("%s: plan %s to v2.8.1: err = %v, want no path", r.name, current, err)
			}
		}
	}
}

// This reader plans the node releases as the published ones do, with the
// list and without it: cluster patches add answers, they change none.
func TestPlan_NodeReleasesAreAsThePublishedReadersPlanThem(t *testing.T) {
	data := fixture(t)
	g := parse(t, data)
	_, shippedPlan, _, err := readers[len(readers)-1].parse(t, data)
	if err != nil {
		t.Fatal(err)
	}
	nodeReleases := []string{"v2.7.0", "v2.7.8", "v2.8.0", "v2.8.3", "v2.9.0", "v2.9.1"}
	for _, current := range nodeReleases {
		for _, target := range append([]string{"", "latest"}, nodeReleases...) {
			want, wantErr := shippedPlan(current, target)
			path, err := g.Plan(current, target)
			got := make([]string, 0, len(path))
			for _, r := range path {
				got = append(got, asJSON(t, r))
			}
			if (err == nil) != (wantErr == nil) || (err != nil && (err.Error() != wantErr.Error() || errors.Is(err, ErrNoPath) != errors.Is(wantErr, shipped07.ErrNoPath))) {
				t.Errorf("Plan(%s, %q): err = %v, the published reader's %v", current, target, err, wantErr)
			}
			if err == nil && !reflect.DeepEqual(got, want) {
				t.Errorf("Plan(%s, %q) = %v, the published reader's %v", current, target, got, want)
			}
		}
	}
}
