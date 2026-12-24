// Package upgradegraph reads the k4all upgrade graph (upgrade-graph.json,
// published with each release) and plans the hops between two releases.
// The rules are those of k4all-upgrade on the nodes (fcos-k8s
// bootc/overlay/usr/local/bin/k4all-upgrade, plan_path): the operator plans
// the hops it asks the nodes for, so both must pick the same ones.
//
// The graph has two lists. "releases" are the node releases: each one is an
// OS image, and a node reaches it with a hop (a drain and a reboot).
// "clusterPatches" (k4all v2.8.0 on, k4all#300) are the cluster patches: a
// release that changes the cluster's components and keeps the OS image of
// its image release. A plan may end with one cluster patch, after the hops
// to its image release: the cluster step, which no node reboots for.
package upgradegraph

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/Masterminds/semver/v3"
)

// ErrNoPath means the graph has no way from the current release to the target.
var ErrNoPath = errors.New("no upgrade path")

// Release is one entry of the graph: a node release (an entry of
// "releases"), or a cluster patch (an entry of "clusterPatches").
type Release struct {
	Version      string `json:"version"`
	Kind         string `json:"kind"` // minor | patch
	MinFrom      string `json:"minFrom"`
	Kubernetes   string `json:"kubernetes"`
	Crio         string `json:"crio"`
	Fedora       int    `json:"fedora"`
	SyncManifest bool   `json:"syncManifest,omitempty"`
	Blocked      bool   `json:"blocked,omitempty"`
	Digest       string `json:"digest,omitempty"`
	Notes        string `json:"notes,omitempty"`

	// ClusterPatch marks a cluster patch: it has no OS image of its own. Its
	// Kind is "patch", it has no MinFrom (it is reached wherever its image
	// release is), and Kubernetes, Crio and Fedora are its image release's.
	// Never read from an entry of "releases".
	ClusterPatch bool `json:"-"`
	// ImageRelease is the node release whose OS image a cluster patch keeps;
	// empty for a node release.
	ImageRelease string `json:"-"`

	key, minFromKey, imageKey *semver.Version
}

// Graph holds the releases of both lists, each oldest first.
type Graph struct {
	// The node releases.
	Releases []Release
	// The cluster patches a reader can use, blocked or not.
	ClusterPatches []Release
	// Dropped says, for each entry of "clusterPatches" that cannot be used,
	// why it was left out. A broken cluster patch never stops the node
	// releases from being read: hops are planned without it.
	Dropped []string
}

// versionRE is k4all-upgrade's _VERSION_RE: no build metadata, "v" optional.
var versionRE = regexp.MustCompile(`^v?\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`)

func parseVersion(text string) (*semver.Version, error) {
	text = strings.TrimSpace(text)
	if !versionRE.MatchString(text) {
		return nil, fmt.Errorf("not a release version: %q", text)
	}
	return semver.NewVersion(text)
}

func normalize(text string) string {
	text = strings.TrimSpace(text)
	if strings.HasPrefix(text, "v") {
		return text
	}
	return "v" + text
}

// Compare orders two release versions as semver: -1, 0 or 1.
func Compare(a, b string) (int, error) {
	ka, err := parseVersion(a)
	if err != nil {
		return 0, err
	}
	kb, err := parseVersion(b)
	if err != nil {
		return 0, err
	}
	return ka.Compare(kb), nil
}

// Parse reads upgrade-graph.json: {"releases": [...], "clusterPatches":
// [...]} or a bare list of node releases. A broken node release is an
// error, as before. A broken cluster patch is dropped (Graph.Dropped).
func Parse(data []byte) (*Graph, error) {
	var doc struct {
		Releases []json.RawMessage `json:"releases"`
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(data, &doc); err == nil {
		entries = doc.Releases
	} else if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("parse upgrade graph: %w", err)
	}

	g := &Graph{}
	for _, raw := range entries {
		var r Release
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, fmt.Errorf("parse upgrade graph: %w", err)
		}
		if err := r.init(); err != nil {
			return nil, err
		}
		g.Releases = append(g.Releases, r)
	}
	sort.SliceStable(g.Releases, func(i, j int) bool {
		return g.Releases[i].key.LessThan(g.Releases[j].key)
	})
	// The key in its exact spelling only, as k4all-upgrade reads it.
	var exact map[string]json.RawMessage
	if json.Unmarshal(data, &exact) == nil {
		g.readClusterPatches(exact["clusterPatches"])
	}
	return g, nil
}

// clusterPatchEntry is an entry of "clusterPatches" as a reader of the
// operator uses it. The published graph may get new fields: those not read
// here are ignored (k4all#300, R-3).
//
// It is read as k4all-upgrade reads it (load_cluster_patches), so that the
// operator offers what the node accepts and nothing else: a key counts only
// in its exact spelling (encoding/json would also take "BLOCKED"); blocked
// is any value that is not empty, false or zero; notes that are no text are
// left out and the entry stays; and an entry that is not blocked needs a
// manifest and its sha256, which the node downloads and checks. A blocked
// entry may have neither: its release job may never have run.
type clusterPatchEntry struct {
	Version, ImageRelease, Notes string
	Blocked                      bool
	// Manifest: the entry names a manifest and 64 hex digits of sha256.
	Manifest bool
}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// readClusterPatchEntry reads one entry of "clusterPatches".
func readClusterPatchEntry(raw json.RawMessage) (clusterPatchEntry, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return clusterPatchEntry{}, errors.New("not a cluster patch: not an object")
	}
	text := func(key string) string {
		var s string
		_ = json.Unmarshal(fields[key], &s) // no text: ""
		return strings.TrimSpace(s)
	}
	e := clusterPatchEntry{Version: text("version"), ImageRelease: text("imageRelease"), Notes: text("notes"),
		Blocked: truthy(fields["blocked"])}
	_, isText := jsonValue(fields["manifest"]).(string)
	e.Manifest = truthy(fields["manifest"]) && (!isText || text("manifest") != "") &&
		sha256Hex.MatchString(strings.ToLower(text("manifestSha256")))
	return e, nil
}

// jsonValue is the value of raw, nil when it is absent, null or no JSON.
func jsonValue(raw json.RawMessage) interface{} {
	var v interface{}
	if len(raw) == 0 || json.Unmarshal(raw, &v) != nil {
		return nil
	}
	return v
}

// truthy tells whether a JSON value counts as true the way k4all-upgrade
// reads it (Python's bool): not absent, null, false, zero, "" or empty.
func truthy(raw json.RawMessage) bool {
	switch v := jsonValue(raw).(type) {
	case nil:
		return false
	case bool:
		return v
	case float64:
		return v != 0
	case string:
		return v != ""
	case []interface{}:
		return len(v) > 0
	case map[string]interface{}:
		return len(v) > 0
	}
	return true
}

// readClusterPatches fills g.ClusterPatches from the "clusterPatches" value
// of the graph, and g.Dropped with the entries it cannot use: one that is no
// object, has no version or no imageRelease, names an image release that is
// not in "releases", is not newer than its image release, has a version
// that "releases" or an earlier entry has too, or is not blocked and has no
// manifest or no sha256 of it.
func (g *Graph) readClusterPatches(raw json.RawMessage) {
	if len(raw) == 0 || string(raw) == "null" {
		return
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		g.Dropped = append(g.Dropped, "clusterPatches is not a list: no cluster patch is read")
		return
	}
	for i, e := range entries {
		r, err := g.clusterPatch(e)
		if err != nil {
			g.Dropped = append(g.Dropped, fmt.Sprintf("clusterPatches[%d]: %v", i, err))
			continue
		}
		g.ClusterPatches = append(g.ClusterPatches, r)
	}
	sort.SliceStable(g.ClusterPatches, func(i, j int) bool {
		return g.ClusterPatches[i].key.LessThan(g.ClusterPatches[j].key)
	})
}

// clusterPatch is the cluster patch of one entry, or why it cannot be used.
func (g *Graph) clusterPatch(raw json.RawMessage) (Release, error) {
	e, err := readClusterPatchEntry(raw)
	if err != nil {
		return Release{}, err
	}
	switch {
	case e.Version == "":
		return Release{}, errors.New("no version")
	case e.ImageRelease == "":
		return Release{}, fmt.Errorf("cluster patch %s has no imageRelease", e.Version)
	}
	key, err := parseVersion(e.Version)
	if err != nil {
		return Release{}, err
	}
	imageKey, err := parseVersion(e.ImageRelease)
	if err != nil {
		return Release{}, fmt.Errorf("cluster patch %s: imageRelease: %w", e.Version, err)
	}
	version := normalize(e.Version)
	image, ok := g.nodeRelease(imageKey)
	switch {
	case !ok:
		return Release{}, fmt.Errorf("cluster patch %s: its image release %s is not in releases", version, normalize(e.ImageRelease))
	case !key.GreaterThan(imageKey):
		return Release{}, fmt.Errorf("cluster patch %s is not newer than its image release %s", version, image.Version)
	}
	if _, ok := g.nodeRelease(key); ok {
		return Release{}, fmt.Errorf("%s is in releases and in clusterPatches", version)
	}
	for _, other := range g.ClusterPatches {
		if other.key.Equal(key) {
			return Release{}, fmt.Errorf("cluster patch %s is listed twice", version)
		}
	}
	if !e.Blocked && !e.Manifest {
		return Release{}, fmt.Errorf("cluster patch %s is not blocked and has no manifest, or no manifestSha256 of 64 hex digits", version)
	}
	// A blocked release blocks its cluster patches (k4all#300, section 1).
	return Release{
		Version: version, Kind: "patch", Blocked: e.Blocked || image.Blocked, Notes: e.Notes,
		Kubernetes: image.Kubernetes, Crio: image.Crio, Fedora: image.Fedora,
		ClusterPatch: true, ImageRelease: image.Version,
		key: key, imageKey: imageKey,
	}, nil
}

// nodeRelease is the entry of "releases" with that version, blocked or not.
func (g *Graph) nodeRelease(key *semver.Version) (Release, bool) {
	for _, r := range g.Releases {
		if r.key.Equal(key) {
			return r, true
		}
	}
	return Release{}, false
}

func (r *Release) init() error {
	var missing []string
	for field, value := range map[string]string{
		"version": r.Version, "kind": r.Kind, "minFrom": r.MinFrom,
		"kubernetes": r.Kubernetes, "crio": r.Crio,
	} {
		if value == "" {
			missing = append(missing, field)
		}
	}
	if r.Fedora == 0 {
		missing = append(missing, "fedora")
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("release %s is missing %s", r.Version, strings.Join(missing, ", "))
	}
	r.Version = normalize(r.Version)
	r.MinFrom = normalize(r.MinFrom)
	r.Kubernetes = strings.TrimPrefix(r.Kubernetes, "v")
	var err error
	if r.key, err = parseVersion(r.Version); err != nil {
		return err
	}
	if r.minFromKey, err = parseVersion(r.MinFrom); err != nil {
		return fmt.Errorf("release %s: minFrom: %w", r.Version, err)
	}
	return nil
}

func sameStream(a, b *semver.Version) bool {
	return a.Major() == b.Major() && a.Minor() == b.Minor()
}

func latest(releases []Release) Release {
	best := releases[0]
	for _, r := range releases[1:] {
		if r.key.GreaterThan(best.key) {
			best = r
		}
	}
	return best
}

// Plan returns the releases to visit, in order, from current, the release of
// the nodes, to target ("" or "latest" for the newest node release). It
// never skips a minor release (minFrom), finishes the current X.Y stream
// before crossing into the next one, and never picks a blocked release.
//
// When target names a cluster patch, the plan is the hops to its image
// release and then the cluster patch itself (ClusterPatch true): the cluster
// step, always last and always there. Whether the cluster has synced it
// already is not the graph's to say. A blocked cluster patch is no target,
// and a cluster patch whose image release is older than current has no path:
// it never comes to those nodes.
func (g *Graph) Plan(current, target string) ([]Release, error) {
	if want, err := parseVersion(normalize(target)); err == nil {
		for _, cp := range g.ClusterPatches {
			if cp.key.Equal(want) {
				return g.planClusterPatch(current, cp)
			}
		}
	}
	return g.planHops(current, target)
}

// planClusterPatch is the plan to the cluster patch cp from current.
func (g *Graph) planClusterPatch(current string, cp Release) ([]Release, error) {
	if cp.Blocked {
		return nil, fmt.Errorf("%w: release %s is not in the upgrade graph or is blocked", ErrNoPath, cp.Version)
	}
	cur, err := parseVersion(current)
	if err != nil {
		return nil, err
	}
	if cur.GreaterThan(cp.imageKey) {
		return nil, fmt.Errorf("%w: cluster patch %s keeps the OS image of %s, and the nodes run %s: "+
			"it does not come to them", ErrNoPath, cp.Version, cp.ImageRelease, normalize(current))
	}
	if !cur.LessThan(cp.imageKey) {
		return []Release{cp}, nil
	}
	hops, err := g.planHops(current, cp.ImageRelease)
	if err != nil {
		return nil, fmt.Errorf("%w (%s is the image release of cluster patch %s)", err, cp.ImageRelease, cp.Version)
	}
	return append(hops, cp), nil
}

// planHops is the plan between node releases: the hops from current to
// target, a node release.
func (g *Graph) planHops(current, target string) ([]Release, error) {
	var usable, minors []Release
	for _, r := range g.Releases {
		if !r.Blocked {
			usable = append(usable, r)
		}
		if r.Kind == "minor" {
			minors = append(minors, r)
		}
	}
	if len(usable) == 0 {
		return nil, fmt.Errorf("%w: the upgrade graph has no usable release", ErrNoPath)
	}
	cur, err := parseVersion(current)
	if err != nil {
		return nil, err
	}
	goal, err := findGoal(usable, target)
	if err != nil {
		return nil, err
	}

	path := []Release{}
	curVersion := normalize(current)
	for cur.LessThan(goal.key) {
		next, err := nextHop(usable, minors, cur, curVersion, goal)
		if err != nil {
			return nil, err
		}
		path = append(path, next)
		cur, curVersion = next.key, next.Version
	}
	return path, nil
}

// findGoal returns the usable release target names, or the newest one.
func findGoal(usable []Release, target string) (Release, error) {
	if target == "" || target == "latest" {
		return latest(usable), nil
	}
	want, err := parseVersion(normalize(target))
	if err != nil {
		return Release{}, err
	}
	for _, r := range usable {
		if r.key.Equal(want) {
			return r, nil
		}
	}
	return Release{}, fmt.Errorf("%w: release %s is not in the upgrade graph or is blocked", ErrNoPath, normalize(target))
}

// nextHop picks the release a node at cur switches to next on the way to goal.
func nextHop(usable, minors []Release, cur *semver.Version, curVersion string, goal Release) (Release, error) {
	options := make([]Release, 0, len(usable))
	var inStream, crossing []Release
	for _, r := range usable {
		if !cur.LessThan(r.key) || r.key.GreaterThan(goal.key) || r.minFromKey.GreaterThan(cur) ||
			skipsMinor(minors, cur, r) {
			continue
		}
		options = append(options, r)
		if sameStream(r.key, cur) {
			inStream = append(inStream, r)
		} else {
			crossing = append(crossing, r)
		}
	}
	if len(options) == 0 {
		return Release{}, fmt.Errorf("%w: no release can be reached from %s on the way to %s", ErrNoPath, curVersion, goal.Version)
	}
	// Finish the stream: a newer usable release of it that no hop reaches
	// from here (its minFrom comes after a blocked patch, say) stops the
	// plan instead of being left behind.
	var newerInStream []Release
	for _, r := range usable {
		if sameStream(r.key, cur) && r.key.GreaterThan(cur) {
			newerInStream = append(newerInStream, r)
		}
	}
	if len(crossing) > 0 && len(newerInStream) > 0 && len(inStream) == 0 {
		tip := latest(newerInStream)
		return Release{}, fmt.Errorf("%w: cannot leave %s before reaching %s, the latest patch of its stream, and no hop reaches it from %s (minFrom %s)",
			ErrNoPath, curVersion, tip.Version, curVersion, tip.MinFrom)
	}
	if len(inStream) > 0 && len(crossing) > 0 {
		return latest(inStream), nil
	}
	return latest(options), nil
}

// skipsMinor tells whether a minor release lies strictly between cur and r.
func skipsMinor(minors []Release, cur *semver.Version, r Release) bool {
	for _, m := range minors {
		if cur.LessThan(m.key) && m.key.LessThan(r.key) {
			return true
		}
	}
	return false
}

// Newer returns the releases after current that are not blocked, oldest
// first: the node releases and the cluster patches (ClusterPatch true), in
// version order. A blocked cluster patch is skipped, and the next one takes
// over (k4all#300, R-9). So is a cluster patch whose version is a
// prerelease (v2.8.1-rc.1): nothing offers or chooses it, also for a cluster
// that runs one; it is reached only by its name (Plan, Find).
func (g *Graph) Newer(current string) []Release {
	cur, err := parseVersion(current)
	if err != nil {
		return nil
	}
	var out []Release
	for _, list := range [][]Release{g.Releases, g.ClusterPatches} {
		for _, r := range list {
			if r.ClusterPatch && r.key.Prerelease() != "" {
				continue
			}
			if !r.Blocked && r.key.GreaterThan(cur) {
				out = append(out, r)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].key.LessThan(out[j].key) })
	return out
}

// Find returns the release named version, a node release or a cluster
// patch, blocked or not.
func (g *Graph) Find(version string) (Release, bool) {
	want, err := parseVersion(normalize(version))
	if err != nil {
		return Release{}, false
	}
	for _, list := range [][]Release{g.Releases, g.ClusterPatches} {
		for _, r := range list {
			if r.key.Equal(want) {
				return r, true
			}
		}
	}
	return Release{}, false
}

// NextNodeRelease returns the first node release after version, blocked or
// not: the release whose OS image comes next. False when there is none.
func (g *Graph) NextNodeRelease(version string) (Release, bool) {
	cur, err := parseVersion(normalize(version))
	if err != nil {
		return Release{}, false
	}
	for _, r := range g.Releases {
		if r.key.GreaterThan(cur) {
			return r, true
		}
	}
	return Release{}, false
}
