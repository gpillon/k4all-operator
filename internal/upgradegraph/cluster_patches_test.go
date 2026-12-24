package upgradegraph

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
)

// The cluster patches of the upgrade graph (k4all#300): the list
// "clusterPatches" next to "releases".

// fixture is testdata/upgrade-graph-cluster-patches.json, a graph as the
// release job publishes it: the 2.8 stream with a node patch (v2.8.3) after
// two cluster patches of v2.8.0, and a cluster patch (v2.8.4) as the last
// release before a minor.
func fixture(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/upgrade-graph-cluster-patches.json")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// stream28 are the node releases of the fixture.
var stream28 = []entry{
	release("v2.7.8", "patch", "v2.7.0", "1.36.6", "1.36", 45),
	release("v2.8.0", "minor", "v2.7.8", "1.36.6", "1.36", 45),
	release("v2.8.3", "patch", "v2.8.0", "1.36.7", "1.36", 45),
	release("v2.9.0", "minor", "v2.8.0", "1.37.2", "1.37", 46),
}

// clusterPatch is an entry of "clusterPatches" as the release job writes it.
func clusterPatch(version, image string, extra ...interface{}) entry {
	e := entry{"version": version, "imageRelease": image, "blocked": false,
		"manifest":       "https://github.com/gpillon/k4all/releases/download/" + version + "/k4all-release.yaml",
		"manifestSha256": strings.Repeat("a", 64)}
	for i := 0; i+1 < len(extra); i += 2 {
		e[extra[i].(string)] = extra[i+1]
	}
	return e
}

// patches28 are the cluster patches of the fixture.
func patches28() []interface{} {
	return []interface{}{
		clusterPatch("v2.8.1", "v2.8.0"), clusterPatch("v2.8.2", "v2.8.0"), clusterPatch("v2.8.4", "v2.8.3"),
	}
}

// graphDoc is upgrade-graph.json with those releases and that value of
// "clusterPatches" (nil: the graph has no such key, as before k4all v2.8.0).
func graphDoc(t *testing.T, releases []entry, clusterPatches interface{}) []byte {
	t.Helper()
	doc := map[string]interface{}{"schema": 1, "image": "ghcr.io/gpillon/k4all-bootc", "releases": releases}
	if clusterPatches != nil {
		doc["clusterPatches"] = clusterPatches
	}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func parse(t *testing.T, data []byte) *Graph {
	t.Helper()
	g, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func versions(releases []Release) []string {
	out := make([]string, 0, len(releases))
	for _, r := range releases {
		out = append(out, r.Version)
	}
	return out
}

// clusterSteps are the versions of releases that are cluster patches.
func clusterSteps(releases []Release) []string {
	out := []string{}
	for _, r := range releases {
		if r.ClusterPatch {
			out = append(out, r.Version)
		}
	}
	return out
}

func TestParse_ReadsTheClusterPatchesNextToTheReleases(t *testing.T) {
	g := parse(t, fixture(t))

	if got, want := versions(g.Releases), []string{"v2.7.8", "v2.8.0", "v2.8.3", "v2.9.0"}; !reflect.DeepEqual(got, want) {
		t.Errorf("releases = %v, want %v: a cluster patch is no node release", got, want)
	}
	if got, want := versions(g.ClusterPatches), []string{"v2.8.1", "v2.8.2", "v2.8.4"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("clusterPatches = %v, want %v", got, want)
	}
	if len(g.Dropped) != 0 {
		t.Errorf("dropped = %v, want none", g.Dropped)
	}
	cp := g.ClusterPatches[2]
	if !cp.ClusterPatch || cp.Kind != "patch" || cp.ImageRelease != "v2.8.3" || cp.MinFrom != "" || cp.Notes != "operator v0.8.2" {
		t.Errorf("v2.8.4 = %+v, want a cluster patch of kind patch on v2.8.3, with no minFrom and its notes", cp)
	}
	// It keeps the OS image of its image release.
	if cp.Kubernetes != "1.36.7" || cp.Crio != "1.36" || cp.Fedora != 45 {
		t.Errorf("v2.8.4 has Kubernetes %s, CRI-O %s, Fedora %d; want those of v2.8.3 (1.36.7, 1.36, 45)",
			cp.Kubernetes, cp.Crio, cp.Fedora)
	}
	for _, r := range g.Releases {
		if r.ClusterPatch || r.ImageRelease != "" {
			t.Errorf("node release %s is marked as a cluster patch", r.Version)
		}
	}
	if r, ok := g.Find("v2.8.2"); !ok || !r.ClusterPatch {
		t.Errorf("Find(v2.8.2) = %+v, %v; want the cluster patch", r, ok)
	}
}

func TestPlan_MayEndWithOneClusterStep(t *testing.T) {
	g := parse(t, fixture(t))
	for _, c := range []struct {
		current, target string
		want            []string
		cluster         []string
	}{
		// On its image release, the cluster patch is the whole plan.
		{"v2.8.0", "v2.8.2", []string{"v2.8.2"}, []string{"v2.8.2"}},
		// Behind it: the hops to the image release, then the cluster step.
		{"v2.7.8", "v2.8.2", []string{"v2.8.0", "v2.8.2"}, []string{"v2.8.2"}},
		{"v2.7.8", "v2.8.4", []string{"v2.8.0", "v2.8.3", "v2.8.4"}, []string{"v2.8.4"}},
		{"v2.8.3", "v2.8.4", []string{"v2.8.4"}, []string{"v2.8.4"}},
		// A cluster patch is skippable: no plan to a node release visits one.
		{"v2.8.0", "v2.8.3", []string{"v2.8.3"}, []string{}},
		{"v2.7.8", "", []string{"v2.8.0", "v2.8.3", "v2.9.0"}, []string{}},
		{"v2.7.8", "latest", []string{"v2.8.0", "v2.8.3", "v2.9.0"}, []string{}},
	} {
		path, err := g.Plan(c.current, c.target)
		if err != nil {
			t.Errorf("Plan(%s, %q): %v", c.current, c.target, err)
			continue
		}
		if got := versions(path); !reflect.DeepEqual(got, c.want) {
			t.Errorf("Plan(%s, %q) = %v, want %v", c.current, c.target, got, c.want)
		}
		if got := clusterSteps(path); !reflect.DeepEqual(got, c.cluster) {
			t.Errorf("Plan(%s, %q): cluster steps %v, want %v", c.current, c.target, got, c.cluster)
		}
		if n := len(path); n > 0 && len(c.cluster) == 1 && !path[n-1].ClusterPatch {
			t.Errorf("Plan(%s, %q) = %v: the cluster step is not the last one", c.current, c.target, versions(path))
		}
	}
}

func TestPlan_AClusterPatchDoesNotComeToNodesPastItsImageRelease(t *testing.T) {
	g := parse(t, fixture(t))
	_, err := g.Plan("v2.8.3", "v2.8.2")
	if !errors.Is(err, ErrNoPath) || !strings.Contains(err.Error(), "keeps the OS image of v2.8.0") {
		t.Errorf("Plan(v2.8.3, v2.8.2): err = %v, want ErrNoPath naming the image release v2.8.0", err)
	}
}

func TestPlan_NoWayToTheImageReleaseIsNoWayToTheClusterPatch(t *testing.T) {
	// Nodes on v2.6.0 are below the oldest release the graph can start
	// from: they cannot reach v2.8.0, so v2.8.1 has no path for them.
	g := parse(t, graphDoc(t, stream28, patches28()))
	if _, err := g.Plan("v2.6.0", "v2.8.1"); !errors.Is(err, ErrNoPath) || !strings.Contains(err.Error(), "image release of cluster patch v2.8.1") {
		t.Errorf("Plan(v2.6.0, v2.8.1): err = %v, want ErrNoPath that names the cluster patch", err)
	}
}

// A blocked release blocks its cluster patches (k4all#300, section 1), as
// k4all-upgrade reads it: v2.8.4 is not offered and is no target, also for
// nodes that run v2.8.3 already. The graph still knows it, for a cluster
// that runs it.
func TestBlockedImageRelease_BlocksItsClusterPatches(t *testing.T) {
	releases := append([]entry(nil), stream28...)
	releases[2] = release("v2.8.3", "patch", "v2.8.0", "1.36.7", "1.36", 45, "blocked", true)
	g := parse(t, graphDoc(t, releases, patches28()))
	if len(g.Dropped) != 0 {
		t.Fatalf("dropped %v, want none: the entry is read, and blocked", g.Dropped)
	}
	for from, want := range map[string][]string{"v2.8.0": {"v2.8.1", "v2.8.2"}, "v2.8.3": {}} {
		if got := clusterSteps(g.Newer(from)); !reflect.DeepEqual(got, want) {
			t.Errorf("Newer(%s): cluster patches %v, want %v: the image release of v2.8.4 is blocked", from, got, want)
		}
		if _, err := g.Plan(from, "v2.8.4"); !errors.Is(err, ErrNoPath) {
			t.Errorf("Plan(%s, v2.8.4): err = %v, want ErrNoPath", from, err)
		}
	}
	if r, ok := g.Find("v2.8.4"); !ok || !r.Blocked || !r.ClusterPatch || r.ImageRelease != "v2.8.3" {
		t.Errorf("Find(v2.8.4) = %+v, %v; want the cluster patch of v2.8.3, blocked", r, ok)
	}
}

// An entry is read as k4all-upgrade reads it, so the operator offers what
// the node accepts: a key counts in its exact spelling only, blocked is any
// value that is not empty, false or zero, and notes that are no text do not
// drop the entry.
func TestParse_AnEntryIsReadAsTheNodeToolReadsIt(t *testing.T) {
	doc := graphDoc(t, stream28, []interface{}{
		// Go's JSON would take BLOCKED for blocked, and Version for version.
		clusterPatch("v2.8.1", "v2.8.0", "BLOCKED", true, "Version", "v2.8.9", "ImageRelease", "v2.8.3", "Notes", "not these"),
		clusterPatch("v2.8.2", "v2.8.0", "blocked", "yes", "notes", []string{"a", "list"}),
		clusterPatch("v2.8.4", "v2.8.3", "blocked", 0, "notes", 7),
		clusterPatch("v2.8.5", "v2.8.3", "blocked", nil, "manifestSha256", strings.Repeat("AB", 32)),
	})
	g := parse(t, doc)
	if len(g.Dropped) != 0 {
		t.Fatalf("dropped %v, want none", g.Dropped)
	}
	got := map[string]bool{}
	for _, r := range g.ClusterPatches {
		got[r.Version+" on "+r.ImageRelease+" notes="+r.Notes] = r.Blocked
	}
	want := map[string]bool{"v2.8.1 on v2.8.0 notes=": false, "v2.8.2 on v2.8.0 notes=": true, "v2.8.4 on v2.8.3 notes=": false,
		"v2.8.5 on v2.8.3 notes=": false}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("cluster patches (blocked) = %v, want %v", got, want)
	}

	// The list too is read under its exact key.
	var top map[string]interface{}
	if err := json.Unmarshal(graphDoc(t, stream28, nil), &top); err != nil {
		t.Fatal(err)
	}
	top["ClusterPatches"] = patches28()
	other, err := json.Marshal(top)
	if err != nil {
		t.Fatal(err)
	}
	if g := parse(t, other); len(g.ClusterPatches) != 0 || len(g.Dropped) != 0 {
		t.Errorf("a key ClusterPatches gave %v (dropped %v), want nothing read", versions(g.ClusterPatches), g.Dropped)
	}
}

func TestNewer_ListsTheClusterPatchesInVersionOrder(t *testing.T) {
	g := parse(t, fixture(t))
	newer := g.Newer("v2.8.0")
	if got, want := versions(newer), []string{"v2.8.1", "v2.8.2", "v2.8.3", "v2.8.4", "v2.9.0"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Newer(v2.8.0) = %v, want %v", got, want)
	}
	if got, want := clusterSteps(newer), []string{"v2.8.1", "v2.8.2", "v2.8.4"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Newer(v2.8.0): cluster patches %v, want %v", got, want)
	}
	// From a cluster patch, the cluster's release: only what is after it.
	if got, want := versions(g.Newer("v2.8.2")), []string{"v2.8.3", "v2.8.4", "v2.9.0"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Newer(v2.8.2) = %v, want %v", got, want)
	}
}

// A cluster patch whose version is a prerelease is never offered: Newer
// skips it as it skips a blocked one, also from another prerelease. It is
// read, and reached by its exact name only.
func TestPrereleaseClusterPatch_IsNotOfferedAndIsReachedByName(t *testing.T) {
	g := parse(t, graphDoc(t, stream28, []interface{}{
		clusterPatch("v2.8.1", "v2.8.0"), clusterPatch("v2.8.2-rc.1", "v2.8.0"), clusterPatch("v2.8.2-rc.2", "v2.8.0"),
		clusterPatch("v2.8.4-rc.1", "v2.8.3", "blocked", true),
	}))
	if len(g.Dropped) != 0 {
		t.Fatalf("dropped %v, want every entry read", g.Dropped)
	}
	for current, want := range map[string][]string{
		"v2.7.8":      {"v2.8.0", "v2.8.1", "v2.8.3", "v2.9.0"},
		"v2.8.0":      {"v2.8.1", "v2.8.3", "v2.9.0"},
		"v2.8.1":      {"v2.8.3", "v2.9.0"},
		"v2.8.2-rc.1": {"v2.8.3", "v2.9.0"},
	} {
		if got := versions(g.Newer(current)); !reflect.DeepEqual(got, want) {
			t.Errorf("Newer(%s) = %v, want %v: no prerelease cluster patch", current, got, want)
		}
	}
	// By name: the plan, with the hops before it; the version is passed on
	// as it is written.
	expectPath(t, plan(t, g, "v2.8.0", "v2.8.2-rc.1"), "v2.8.2-rc.1")
	expectPath(t, plan(t, g, "v2.7.8", "v2.8.2-rc.2"), "v2.8.0", "v2.8.2-rc.2")
	if hops, err := g.Plan("v2.8.0", "v2.8.2-rc.2"); err != nil || len(hops) != 1 || !hops[0].ClusterPatch {
		t.Errorf("Plan to v2.8.2-rc.2 = %v, %v; want one cluster step", versions(hops), err)
	}
	if r, ok := g.Find("v2.8.2-rc.1"); !ok || !r.ClusterPatch || r.ImageRelease != "v2.8.0" || r.Version != "v2.8.2-rc.1" {
		t.Errorf("Find(v2.8.2-rc.1) = %+v, %v; want the cluster patch of v2.8.0", r, ok)
	}
	// A blocked one is refused by name too.
	if _, err := g.Plan("v2.8.3", "v2.8.4-rc.1"); !errors.Is(err, ErrNoPath) {
		t.Errorf("Plan to blocked v2.8.4-rc.1: err = %v, want ErrNoPath", err)
	}
	// "latest" and no target are never a cluster patch, a prerelease or not.
	for _, target := range []string{"", "latest"} {
		if hops, err := g.Plan("v2.8.0", target); err != nil || len(hops) == 0 || len(clusterSteps(hops)) != 0 {
			t.Errorf("Plan(v2.8.0, %q) = %v, %v; want hops and no cluster step", target, versions(hops), err)
		}
	}
}

// R-3: a reader ignores the fields it does not know inside an entry, so the
// automation of k4all#230 can add one without a new minor.
func TestParse_UnknownFieldsInAClusterPatchChangeNoAnswer(t *testing.T) {
	plain := parse(t, graphDoc(t, stream28, patches28()))
	withFields := parse(t, graphDoc(t, stream28, []interface{}{
		clusterPatch("v2.8.1", "v2.8.0", "track", "stable", "bumps", []interface{}{map[string]interface{}{"component": "k4all-operator", "to": "v0.8.1"}}),
		clusterPatch("v2.8.2", "v2.8.0", "promotedAt", "2027-01-16T02:31:07Z", "weight", 3, "kind", "minor", "minFrom", "v2.9.0"),
		clusterPatch("v2.8.4", "v2.8.3", "x-anything", map[string]interface{}{"nested": []interface{}{1, "two", nil}}, "kubernetes", "9.9.9"),
	}))

	if len(withFields.Dropped) != 0 {
		t.Errorf("dropped = %v, want none: an unknown field breaks no entry", withFields.Dropped)
	}
	if !reflect.DeepEqual(plain, withFields) {
		t.Errorf("the graph with unknown fields differs:\n got %+v\nwant %+v", withFields.ClusterPatches, plain.ClusterPatches)
	}
	for _, c := range [][2]string{{"v2.7.8", "v2.8.2"}, {"v2.8.0", "v2.8.1"}, {"v2.7.8", "v2.8.4"}, {"v2.7.8", ""}} {
		expectPath(t, plan(t, withFields, c[0], c[1]), plan(t, plain, c[0], c[1])...)
	}
	if got, want := versions(withFields.Newer("v2.8.0")), versions(plain.Newer("v2.8.0")); !reflect.DeepEqual(got, want) {
		t.Errorf("Newer(v2.8.0) = %v with unknown fields, %v without", got, want)
	}
}

// R-9: a blocked cluster patch is skipped and the next one takes over; a
// cluster that runs a blocked one stays there and is offered the next.
func TestBlockedClusterPatch_IsSkippedAndTheNextTakesOver(t *testing.T) {
	g := parse(t, graphDoc(t, stream28, []interface{}{
		clusterPatch("v2.8.1", "v2.8.0", "blocked", true), clusterPatch("v2.8.2", "v2.8.0"), clusterPatch("v2.8.4", "v2.8.3"),
	}))

	if got, want := clusterSteps(g.Newer("v2.8.0")), []string{"v2.8.2", "v2.8.4"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Newer(v2.8.0): cluster patches %v, want %v (v2.8.1 is blocked)", got, want)
	}
	if _, err := g.Plan("v2.8.0", "v2.8.1"); !errors.Is(err, ErrNoPath) || !strings.Contains(err.Error(), "is blocked") {
		t.Errorf("Plan to blocked v2.8.1: err = %v, want ErrNoPath", err)
	}
	expectPath(t, plan(t, g, "v2.8.0", "v2.8.2"), "v2.8.2")
	// The cluster on v2.8.1: the graph still knows its release, and the
	// next cluster patch is ahead of it.
	if r, ok := g.Find("v2.8.1"); !ok || !r.Blocked || !r.ClusterPatch || r.ImageRelease != "v2.8.0" {
		t.Errorf("Find(v2.8.1) = %+v, %v; want the blocked cluster patch of v2.8.0", r, ok)
	}
	if got := versions(g.Newer("v2.8.1")); len(got) == 0 || got[0] != "v2.8.2" {
		t.Errorf("Newer(v2.8.1) = %v, want v2.8.2 first", got)
	}
}

// Its release job may never have run: a blocked entry may have no manifest
// and no manifestSha256. That is not a broken entry.
func TestParse_ABlockedClusterPatchMayHaveNoManifest(t *testing.T) {
	g := parse(t, graphDoc(t, stream28, []interface{}{
		entry{"version": "v2.8.1", "imageRelease": "v2.8.0", "blocked": true, "notes": "never went out"},
		clusterPatch("v2.8.2", "v2.8.0"),
	}))
	if len(g.Dropped) != 0 {
		t.Errorf("dropped = %v, want none", g.Dropped)
	}
	if got, want := versions(g.ClusterPatches), []string{"v2.8.1", "v2.8.2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("clusterPatches = %v, want %v", got, want)
	}
	if got, want := clusterSteps(g.Newer("v2.8.0")), []string{"v2.8.2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Newer(v2.8.0): cluster patches %v, want %v", got, want)
	}
}

// One bad cluster patch must not stop hops: the entry is dropped, with its
// reason, and the node releases are planned as without it.
func TestParse_ABrokenClusterPatchIsDroppedAndNodePlanningGoesOn(t *testing.T) {
	base := parse(t, graphDoc(t, stream28, nil))
	good := clusterPatch("v2.8.2", "v2.8.0")
	for _, c := range []struct {
		name   string
		broken interface{}
		why    string
	}{
		{"only a version", entry{"version": "v2.8.1"}, "no imageRelease"},
		{"no version", entry{"imageRelease": "v2.8.0"}, "no version"},
		{"an empty object", entry{}, "no version"},
		{"a string", "v2.8.1", "not a cluster patch"},
		{"a number", 281, "not a cluster patch"},
		{"null", nil, "not a cluster patch"},
		{"a list", []interface{}{"v2.8.1", "v2.8.0"}, "not a cluster patch"},
		{"a version of the wrong type", entry{"version": 2.8, "imageRelease": "v2.8.0"}, "no version"},
		// The node downloads the manifest of a cluster patch and checks its
		// sha256: without them the entry is no target there, so it is none
		// here. A blocked entry may have neither.
		{"not blocked, no manifest", entry{"version": "v2.8.1", "imageRelease": "v2.8.0"}, "has no manifest"},
		{"not blocked, an empty manifest", clusterPatch("v2.8.1", "v2.8.0", "manifest", "  "), "has no manifest"},
		{"not blocked, a manifest of the wrong type", clusterPatch("v2.8.1", "v2.8.0", "manifest", false), "has no manifest"},
		{"not blocked, no sha256", entry{"version": "v2.8.1", "imageRelease": "v2.8.0", "manifest": "https://example.com/m.yaml"},
			"no manifestSha256"},
		{"not blocked, a sha256 that is too short", clusterPatch("v2.8.1", "v2.8.0", "manifestSha256", strings.Repeat("a", 63)), "no manifestSha256"},
		{"not blocked, a sha256 that is no hex", clusterPatch("v2.8.1", "v2.8.0", "manifestSha256", strings.Repeat("g", 64)), "no manifestSha256"},
		{"blocked is an empty text, so not blocked, and no manifest", clusterPatch("v2.8.1", "v2.8.0", "blocked", "", "manifest", ""),
			"has no manifest"},
		{"a version that is none", clusterPatch("2.8", "v2.8.0"), "not a release version"},
		{"an image release that is none", clusterPatch("v2.8.1", "the-last-one"), "imageRelease"},
		{"an image release that is not in releases", clusterPatch("v2.8.1", "v2.8.9"), "is not in releases"},
		{"an image release that is itself a cluster patch", clusterPatch("v2.8.5", "v2.8.2"), "is not in releases"},
		{"a version that is also in releases", clusterPatch("v2.8.3", "v2.8.0"), "in releases and in clusterPatches"},
		{"a version that is not after its image release", clusterPatch("v2.8.1", "v2.8.3"), "not newer than its image release"},
		{"a version listed twice", clusterPatch("2.8.2", "v2.8.0", "notes", "again"), "listed twice"},
	} {
		t.Run(c.name, func(t *testing.T) {
			g, err := Parse(graphDoc(t, stream28, []interface{}{good, c.broken}))
			if err != nil {
				t.Fatalf("Parse: %v; a broken cluster patch must not fail the graph", err)
			}
			if len(g.Dropped) != 1 || !strings.Contains(g.Dropped[0], c.why) || !strings.HasPrefix(g.Dropped[0], "clusterPatches[1]: ") {
				t.Errorf("dropped = %q, want one entry, clusterPatches[1], that says %q", g.Dropped, c.why)
			}
			if got, want := versions(g.ClusterPatches), []string{"v2.8.2"}; !reflect.DeepEqual(got, want) {
				t.Errorf("clusterPatches = %v, want %v: the good entry stays", got, want)
			}
			if !reflect.DeepEqual(g.Releases, base.Releases) {
				t.Errorf("releases = %v, want those of the graph without the list", versions(g.Releases))
			}
			for _, from := range []string{"v2.7.8", "v2.8.0", "v2.8.3"} {
				expectPath(t, plan(t, g, from, ""), plan(t, base, from, "")...)
			}
			expectPath(t, plan(t, g, "v2.7.8", "v2.8.2"), "v2.8.0", "v2.8.2")
		})
	}
}

func TestParse_AClusterPatchesValueThatIsNoListIsDropped(t *testing.T) {
	base := parse(t, graphDoc(t, stream28, nil))
	for _, value := range []interface{}{"v2.8.1", 3, true, entry{"version": "v2.8.1", "imageRelease": "v2.8.0"}} {
		g, err := Parse(graphDoc(t, stream28, value))
		if err != nil {
			t.Fatalf("Parse with clusterPatches %v: %v", value, err)
		}
		if len(g.ClusterPatches) != 0 || len(g.Dropped) != 1 || !strings.Contains(g.Dropped[0], "not a list") {
			t.Errorf("clusterPatches %v: read %v, dropped %q; want none read and one reason", value, versions(g.ClusterPatches), g.Dropped)
		}
		expectPath(t, plan(t, g, "v2.7.8", ""), plan(t, base, "v2.7.8", "")...)
	}
	// An empty list, and a graph from before v2.8.0, have nothing to drop.
	for _, value := range []interface{}{[]interface{}{}, nil} {
		if g := parse(t, graphDoc(t, stream28, value)); len(g.ClusterPatches) != 0 || len(g.Dropped) != 0 {
			t.Errorf("clusterPatches %v: read %v, dropped %q; want nothing", value, versions(g.ClusterPatches), g.Dropped)
		}
	}
}

// A broken node release still fails the whole graph, as before.
func TestParse_ABrokenNodeReleaseStillFails(t *testing.T) {
	releases := append(append([]entry(nil), stream28...), entry{"version": "v2.9.1"})
	if _, err := Parse(graphDoc(t, releases, patches28())); err == nil || !strings.Contains(err.Error(), "release v2.9.1 is missing") {
		t.Errorf("Parse: err = %v, want the missing fields of v2.9.1", err)
	}
}
