package clusterupgrade

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/upgradegraph"
)

// The two releases of a cluster (k4all#300, section 4): status.nodeRelease,
// the oldest release among the nodes, and status.currentRelease, the release
// whose manifest the cluster last synced.

// The image release of most cases here, and the cluster patch synced on it.
const imageRelease, syncedPatch = "v2.8.0", "v2.8.2"

// cp is an entry of the graph's clusterPatches.
func cp(version, image string, blocked bool) map[string]interface{} {
	return map[string]interface{}{"version": version, "imageRelease": image, "blocked": blocked,
		"manifest":       "https://github.com/gpillon/k4all/releases/download/" + version + "/k4all-release.yaml",
		"manifestSha256": strings.Repeat("a", 64), "notes": "notes of " + version}
}

// stream28 is the 2.8 stream: v2.8.0, a node patch (v2.8.3) and v2.9.0,
// with the given cluster patches.
func stream28(t *testing.T, clusterPatches ...map[string]interface{}) *upgradegraph.Graph {
	t.Helper()
	return streamOf(t, false, clusterPatches...)
}

// reasonNoPath is the reason of the Failed condition for a target that has
// no path.
const reasonNoPath = "NoPath"

// streamOf is stream28, with v2.8.3 blocked or not.
func streamOf(t *testing.T, blocked283 bool, clusterPatches ...map[string]interface{}) *upgradegraph.Graph {
	t.Helper()
	return streamUpTo(t, newMinor, blocked283, clusterPatches...)
}

// streamUpTo is streamOf without the releases after last: the graph of the
// release that was Latest before them.
func streamUpTo(t *testing.T, last string, blocked283 bool, clusterPatches ...map[string]interface{}) *upgradegraph.Graph {
	t.Helper()
	rel := func(version, kind, minFrom, kubernetes string) map[string]interface{} {
		return map[string]interface{}{"version": version, "kind": kind, "minFrom": minFrom,
			"kubernetes": kubernetes, "crio": kubernetes[:4], "fedora": 45, "blocked": blocked283 && version == nodePatch}
	}
	var releases []interface{}
	for _, r := range []map[string]interface{}{
		rel("v2.7.8", "patch", "v2.7.0", "1.36.6"),
		rel("v2.8.0", "minor", "v2.7.8", "1.36.6"),
		rel(nodePatch, "patch", "v2.8.0", "1.36.7"),
		rel(newMinor, "minor", "v2.8.0", "1.37.2"),
	} {
		if !after(r["version"].(string), last) {
			releases = append(releases, r)
		}
	}
	doc, err := json.Marshal(map[string]interface{}{"schema": 1, "clusterPatches": clusterPatches, "releases": releases})
	if err != nil {
		t.Fatal(err)
	}
	g, err := upgradegraph.Parse(doc)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// blocked283 is stream28 with the node release v2.8.3 blocked.
func blocked283(t *testing.T, clusterPatches ...map[string]interface{}) *upgradegraph.Graph {
	t.Helper()
	return streamOf(t, true, clusterPatches...)
}

// graph28 has two cluster patches of v2.8.0 and one of v2.8.3.
func graph28(t *testing.T) *upgradegraph.Graph {
	return stream28(t, cp("v2.8.1", "v2.8.0", false), cp("v2.8.2", "v2.8.0", false), cp(newestPatch, nodePatch, false))
}

// nodesAt are a bootstrap node, a control plane and a worker at those
// releases, in that order.
func nodesAt(bootstrap, control, worker string) []Node {
	return []Node{node("w-0", "worker", worker), node("cp-1", "control", control), node("cp-0", "bootstrap", bootstrap)}
}

func TestStatus_TheTwoReleasesOfACluster(t *testing.T) {
	status, actions := Decide(Input{Nodes: threeNodes("v2.8.0"), ManifestRelease: "v2.8.2", Graph: graph28(t), Now: now})

	expectActions(t, actions)
	if status.NodeRelease != imageRelease || status.CurrentRelease != syncedPatch {
		t.Errorf("nodeRelease %q, currentRelease %q; want v2.8.0 (the nodes' image) and v2.8.2 (the cluster patch the cluster synced)",
			status.NodeRelease, status.CurrentRelease)
	}
	info := status.CurrentReleaseInfo
	if info == nil || info.Version != syncedPatch || !info.ClusterPatch || info.Kind != "patch" || info.Kubernetes != "1.36.6" {
		t.Errorf("currentReleaseInfo = %+v, want the cluster patch v2.8.2, kind patch, with the Kubernetes of its image release", info)
	}
	for _, n := range status.Nodes {
		if n.Release != imageRelease {
			t.Errorf("node %s release = %s, want v2.8.0: a node's release is its image's", n.Name, n.Release)
		}
	}
}

// A rollout with mixed nodes, step by step: a cluster on v2.8.0 with the
// cluster patch v2.8.2 hops to the node patch v2.8.3, then syncs v2.8.4.
func TestStatus_NodeReleaseAndCurrentReleaseInARolloutWithMixedNodes(t *testing.T) {
	for _, c := range []struct {
		name                  string
		nodes                 []Node
		manifest              string
		nodeRelease, current  string
		currentIsClusterPatch bool
	}{
		{"before the hop", nodesAt("v2.8.0", "v2.8.0", "v2.8.0"), "v2.8.2", "v2.8.0", "v2.8.2", true},
		{"the bootstrap node rebooted, its sync has not run", nodesAt(nodePatch, "v2.8.0", "v2.8.0"), "v2.8.2", "v2.8.0", "v2.8.2", true},
		// The manifest is the node patch's now. That is no cluster patch
		// of v2.8.0, which two nodes still run.
		{"the bootstrap node synced the node patch", nodesAt(nodePatch, "v2.8.0", "v2.8.0"), nodePatch, "v2.8.0", "v2.8.0", false},
		{"one node left", nodesAt(nodePatch, nodePatch, "v2.8.0"), nodePatch, "v2.8.0", "v2.8.0", false},
		{"every node hopped", nodesAt(nodePatch, nodePatch, nodePatch), nodePatch, nodePatch, nodePatch, false},
		{"the cluster patch of the node patch is synced", nodesAt(nodePatch, nodePatch, nodePatch), newestPatch, nodePatch, newestPatch, true},
		// A node from an older ISO joins: it is behind, and v2.8.4 is no
		// cluster patch of its release.
		{"a node joins from the ISO of v2.8.0", nodesAt(nodePatch, nodePatch, "v2.8.0"), newestPatch, "v2.8.0", "v2.8.0", false},
		{"the manifest is behind the nodes", nodesAt("v2.8.0", "v2.8.0", "v2.8.0"), "v2.7.8", "v2.8.0", "v2.8.0", false},
		{"the manifest is the nodes' release", nodesAt("v2.8.0", "v2.8.0", "v2.8.0"), "v2.8.0", "v2.8.0", "v2.8.0", false},
		{"the manifest names no release", nodesAt("v2.8.0", "v2.8.0", "v2.8.0"), "", "v2.8.0", "v2.8.0", false},
		{"the manifest names no version", nodesAt("v2.8.0", "v2.8.0", "v2.8.0"), "latest", "v2.8.0", "v2.8.0", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			status, _ := Decide(Input{Nodes: c.nodes, ManifestRelease: c.manifest, Graph: graph28(t), Now: now})
			if status.NodeRelease != c.nodeRelease || status.CurrentRelease != c.current {
				t.Errorf("nodeRelease %q, currentRelease %q; want %q and %q", status.NodeRelease, status.CurrentRelease, c.nodeRelease, c.current)
			}
			if info := status.CurrentReleaseInfo; info == nil || info.Version != c.current || info.ClusterPatch != c.currentIsClusterPatch {
				t.Errorf("currentReleaseInfo = %+v, want %s (cluster patch: %v)", info, c.current, c.currentIsClusterPatch)
			}
		})
	}
}

// What tells a cluster patch of the nodes' release from any other imageTag.
func TestStatus_CurrentReleaseNamesOnlyAClusterPatchOfTheNodesRelease(t *testing.T) {
	onlyOne := stream28(t, cp("v2.8.1", "v2.8.0", false))
	for _, c := range []struct {
		name     string
		graph    *upgradegraph.Graph
		manifest string
		want     string
	}{
		{"a blocked cluster patch the cluster synced", stream28(t, cp("v2.8.1", "v2.8.0", true), cp("v2.8.2", "v2.8.0", false)), "v2.8.1", "v2.8.1"},
		// Latest went back to a release whose graph does not list it.
		{"not listed, before the next node release", onlyOne, "v2.8.2", "v2.8.2"},
		{"not listed, the next node release or after", onlyOne, "v2.8.5", "v2.8.0"},
		{"not listed, in the next stream", onlyOne, "v2.9.1", "v2.8.0"},
		{"a node release", onlyOne, nodePatch, "v2.8.0"},
		{"a cluster patch of another image release", stream28(t, cp(newestPatch, nodePatch, false)), newestPatch, "v2.8.0"},
		{"the tag without its v", graph28(t), "2.8.2", "v2.8.2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			status, _ := Decide(Input{Nodes: threeNodes("v2.8.0"), ManifestRelease: c.manifest, Graph: c.graph, Now: now})
			if status.NodeRelease != imageRelease || status.CurrentRelease != c.want {
				t.Errorf("nodeRelease %q, currentRelease %q; want v2.8.0 and %s", status.NodeRelease, status.CurrentRelease, c.want)
			}
		})
	}

	// No node release after the nodes': any later version is the cluster's.
	last, _ := Decide(Input{Nodes: threeNodes(newMinor), ManifestRelease: "v2.9.2", Graph: onlyOne, Now: now})
	if last.CurrentRelease != "v2.9.2" {
		t.Errorf("currentRelease = %q on the last node release, want v2.9.2", last.CurrentRelease)
	}
}

// Without a graph nothing tells a cluster patch from a node release: the
// last answer stays while nothing moved, and it never appears from nowhere.
func TestStatus_CurrentReleaseWithoutAGraph(t *testing.T) {
	noGraph := errors.New("no route to host")
	prev := func(nodeRelease, current string) k4allv1alpha1.ClusterUpgradeStatus {
		return k4allv1alpha1.ClusterUpgradeStatus{NodeRelease: nodeRelease, CurrentRelease: current}
	}
	for _, c := range []struct {
		name     string
		previous k4allv1alpha1.ClusterUpgradeStatus
		manifest string
		want     string
	}{
		{"it was the cluster's release and nothing moved", prev("v2.8.0", "v2.8.2"), "v2.8.2", "v2.8.2"},
		{"no status yet", k4allv1alpha1.ClusterUpgradeStatus{}, "v2.8.2", "v2.8.0"},
		{"the manifest moved", prev("v2.8.0", "v2.8.2"), nodePatch, "v2.8.0"},
		{"the nodes moved", prev("v2.7.8", "v2.8.2"), "v2.8.2", "v2.8.0"},
		{"it was not the cluster's release", prev("v2.8.0", "v2.8.0"), nodePatch, "v2.8.0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			status, _ := Decide(Input{Nodes: threeNodes("v2.8.0"), ManifestRelease: c.manifest, Previous: c.previous, GraphErr: noGraph, Now: now})
			if status.NodeRelease != imageRelease || status.CurrentRelease != c.want {
				t.Errorf("nodeRelease %q, currentRelease %q; want v2.8.0 and %s", status.NodeRelease, status.CurrentRelease, c.want)
			}
		})
	}
}

// available is status.availableReleases as "version [path]", a cluster
// patch marked with *.
func available(status k4allv1alpha1.ClusterUpgradeStatus) []string {
	out := make([]string, 0, len(status.AvailableReleases))
	for _, r := range status.AvailableReleases {
		mark := ""
		if r.ClusterPatch {
			mark = "*"
		}
		out = append(out, r.Version+mark+" "+r.Kind+" ["+strings.Join(r.Path, " ")+"]")
	}
	return out
}

func TestStatus_AvailableReleasesListTheClusterPatchesWithTheirPath(t *testing.T) {
	for _, c := range []struct {
		name     string
		graph    *upgradegraph.Graph
		nodes    []Node
		manifest string
		want     []string
	}{
		{"on the image release", graph28(t), threeNodes("v2.8.0"), "v2.8.0", []string{
			"v2.8.1* patch [v2.8.1]", "v2.8.2* patch [v2.8.2]", "v2.8.3 patch [v2.8.3]",
			"v2.8.4* patch [v2.8.3 v2.8.4]", "v2.9.0 minor [v2.8.3 v2.9.0]"}},
		{"behind the image release: the hops, then the cluster patch", graph28(t), threeNodes("v2.7.8"), "v2.7.8", []string{
			"v2.8.0 minor [v2.8.0]", "v2.8.1* patch [v2.8.0 v2.8.1]", "v2.8.2* patch [v2.8.0 v2.8.2]", "v2.8.3 patch [v2.8.0 v2.8.3]",
			"v2.8.4* patch [v2.8.0 v2.8.3 v2.8.4]", "v2.9.0 minor [v2.8.0 v2.8.3 v2.9.0]"}},
		{"the cluster synced one: only the newer ones", graph28(t), threeNodes("v2.8.0"), "v2.8.1", []string{
			"v2.8.2* patch [v2.8.2]", "v2.8.3 patch [v2.8.3]", "v2.8.4* patch [v2.8.3 v2.8.4]", "v2.9.0 minor [v2.8.3 v2.9.0]"}},
		// R-9.
		{"a blocked one is skipped and the next takes over",
			stream28(t, cp("v2.8.1", "v2.8.0", false), cp("v2.8.2", "v2.8.0", true), cp(newestPatch, nodePatch, false)),
			threeNodes("v2.8.0"), "v2.8.0", []string{
				"v2.8.1* patch [v2.8.1]", "v2.8.3 patch [v2.8.3]", "v2.8.4* patch [v2.8.3 v2.8.4]", "v2.9.0 minor [v2.8.3 v2.9.0]"}},
		{"a cluster on a blocked one is offered the next",
			stream28(t, cp("v2.8.1", "v2.8.0", true), cp("v2.8.2", "v2.8.0", false)),
			threeNodes("v2.8.0"), "v2.8.1", []string{"v2.8.2* patch [v2.8.2]", "v2.8.3 patch [v2.8.3]", "v2.9.0 minor [v2.8.3 v2.9.0]"}},
		// In the middle of the hop to v2.8.3 the manifest is past the
		// cluster patches of v2.8.0: no sync moves it back.
		{"in a hop, the manifest is past the older cluster patches", graph28(t), nodesAt(nodePatch, "v2.8.0", "v2.8.0"), nodePatch, []string{
			"v2.8.3 patch [v2.8.3]", "v2.8.4* patch [v2.8.3 v2.8.4]", "v2.9.0 minor [v2.8.3 v2.9.0]"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			status, _ := Decide(Input{Nodes: c.nodes, ManifestRelease: c.manifest, Graph: c.graph, Now: now})
			if got := available(status); !reflect.DeepEqual(got, c.want) {
				t.Errorf("availableReleases =\n  %v\nwant\n  %v", got, c.want)
			}
		})
	}
}

// A cluster patch whose version is a prerelease is in no list of what is
// available, also for a cluster that runs one; a ClusterUpgrade that names
// it is accepted, and its path ends with that cluster step.
func TestStatus_APrereleaseClusterPatchIsNotOfferedAndIsATargetByName(t *testing.T) {
	g := stream28(t, cp("v2.8.1", "v2.8.0", false), cp("v2.8.2-rc.1", "v2.8.0", false), cp("v2.8.2-rc.2", "v2.8.0", false))
	for manifest, want := range map[string][]string{
		"v2.8.0":      {"v2.8.1* patch [v2.8.1]", "v2.8.3 patch [v2.8.3]", "v2.9.0 minor [v2.8.3 v2.9.0]"},
		"v2.8.2-rc.1": {"v2.8.3 patch [v2.8.3]", "v2.9.0 minor [v2.8.3 v2.9.0]"},
	} {
		status, _ := Decide(Input{Nodes: threeNodes("v2.8.0"), ManifestRelease: manifest, Graph: g, Now: now})
		if got := available(status); !reflect.DeepEqual(got, want) {
			t.Errorf("manifest at %s: availableReleases =\n  %v\nwant\n  %v", manifest, got, want)
		}
		if status.CurrentRelease != manifest {
			t.Errorf("manifest at %s: currentRelease %q", manifest, status.CurrentRelease)
		}
	}

	status, _ := Decide(Input{Spec: target("v2.8.2-rc.2"), Nodes: threeNodes("v2.7.8"), ManifestRelease: "v2.7.8", Graph: g, Now: now})
	if want := []string{"v2.8.0 minor InProgress", "v2.8.2-rc.2* patch Pending"}; !reflect.DeepEqual(pathOf(status), want) {
		t.Errorf("path = %v, want %v", pathOf(status), want)
	}
	if status.Phase != k4allv1alpha1.ClusterUpgradeProgressing {
		t.Errorf("phase %s %q, want Progressing: a prerelease named by the ClusterUpgrade is a target", status.Phase, status.Message)
	}
	// A ClusterUpgrade with no target asks for nothing, a prerelease least
	// of all.
	status, actions := Decide(Input{Nodes: threeNodes("v2.8.0"), ManifestRelease: "v2.8.0", Graph: g, Now: now})
	expectActions(t, actions)
	if status.Phase != k4allv1alpha1.ClusterUpgradeIdle || len(status.Path) != 0 {
		t.Errorf("no target: phase %s, path %v; want Idle and no path", status.Phase, pathOf(status))
	}
}

// A ClusterUpgrade that reached its cluster patch stays Succeeded when the
// patch is blocked afterwards, or leaves the graph: that is how a bad
// cluster patch is taken back (k4all#300, R-9), and the clusters that
// synced it are not Failed. Nothing is asked of a node.
func TestDecide_AClusterPatchThatWasReachedIsNotFailedWhenItIsBlockedOrGone(t *testing.T) {
	// The upgrade to v2.8.2 as it ended, on the graph that offered it.
	reachedIn := Input{Spec: target(syncedPatch), Nodes: threeNodes(imageRelease), ManifestRelease: syncedPatch, Graph: graph28(t), Now: now}
	before, _ := Decide(reachedIn)
	if before.Phase != k4allv1alpha1.ClusterUpgradeSucceeded || !reflect.DeepEqual(pathOf(before), []string{"v2.8.2* patch Done"}) {
		t.Fatalf("before: %s %q, path %v; want Succeeded with the cluster step done", before.Phase, before.Message, pathOf(before))
	}
	for name, g := range map[string]*upgradegraph.Graph{
		"blocked":                             stream28(t, cp("v2.8.1", imageRelease, false), cp(syncedPatch, imageRelease, true)),
		"gone from the graph":                 stream28(t, cp("v2.8.1", imageRelease, false)),
		"no cluster patch is listed any more": stream28(t),
	} {
		t.Run(name, func(t *testing.T) {
			in := reachedIn
			in.Graph, in.Previous, in.Now = g, before, now.Add(time.Hour)
			status, actions := Decide(in)
			expectActions(t, actions)
			expectPhase(t, status, k4allv1alpha1.ClusterUpgradeSucceeded, "")
			if status.CurrentRelease != syncedPatch || status.NodeRelease != imageRelease {
				t.Errorf("currentRelease %q, nodeRelease %q; want v2.8.2 on v2.8.0", status.CurrentRelease, status.NodeRelease)
			}
			if !reflect.DeepEqual(status.Path, before.Path) {
				t.Errorf("path = %v, want the path as it ended: %v", pathOf(status), pathOf(before))
			}
			// A new object that names it on a cluster that runs it: the same.
			in.Previous = k4allv1alpha1.ClusterUpgradeStatus{}
			status, actions = Decide(in)
			expectActions(t, actions)
			expectPhase(t, status, k4allv1alpha1.ClusterUpgradeSucceeded, "")
		})
	}

	// Past it on the same image: v2.8.1 is blocked, the cluster synced v2.8.2.
	in := reachedIn
	in.Spec = target("v2.8.1")
	in.Graph = stream28(t, cp("v2.8.1", imageRelease, true), cp(syncedPatch, imageRelease, false))
	status, actions := Decide(in)
	expectActions(t, actions)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeSucceeded, "")

	// Not reached: a blocked target is still no target, and one that is not
	// listed has no path.
	for name, c := range map[string]struct {
		graph    *upgradegraph.Graph
		manifest string
		nodes    []Node
		target   string
	}{
		"blocked, the cluster is before it": {stream28(t, cp("v2.8.1", imageRelease, false), cp(syncedPatch, imageRelease, true)),
			"v2.8.1", threeNodes(imageRelease), syncedPatch},
		"gone, the cluster is before it": {stream28(t, cp("v2.8.1", imageRelease, false)), "v2.8.1", threeNodes(imageRelease), syncedPatch},
		// A node release is reached by the nodes, not by the manifest.
		"a blocked node release, the manifest is past it on an older image": {
			blocked283(t, cp(newestPatch, imageRelease, false)), newestPatch, threeNodes(imageRelease), nodePatch},
	} {
		t.Run(name, func(t *testing.T) {
			status, actions := Decide(Input{Spec: target(c.target), Nodes: c.nodes, ManifestRelease: c.manifest, Graph: c.graph, Now: now})
			expectActions(t, actions)
			if status.Phase != k4allv1alpha1.ClusterUpgradeFailed {
				t.Errorf("phase %s %q, want Failed: the cluster is not at %s", status.Phase, status.Message, c.target)
			}
		})
	}

	// A node release that every node runs and is then blocked: the same.
	status, actions = Decide(Input{Spec: target(nodePatch), Nodes: threeNodes(nodePatch), ManifestRelease: nodePatch, Graph: blocked283(t), Now: now})
	expectActions(t, actions)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeSucceeded, "")
}

// pathOf is status.path as "release kind phase", a cluster step marked *.
// A release is taken out of the graph to stop it fast (k4all#300: Latest
// goes back to the release before the bad one, whose graph does not list
// it). In the middle of its rollout one node runs it and wrote the manifest:
// the upgrade has not reached it, and says NoPath as before cluster patches.
func TestDecide_ANodeReleaseThatLeavesTheGraphInItsRolloutIsNotReached(t *testing.T) {
	noPath := func(t *testing.T, status k4allv1alpha1.ClusterUpgradeStatus) {
		t.Helper()
		c := condition(status, k4allv1alpha1.ConditionFailed)
		if status.Phase != k4allv1alpha1.ClusterUpgradeFailed || c == nil || c.Reason != reasonNoPath {
			t.Errorf("phase %s %q, Failed condition %+v; want Failed with NoPath", status.Phase, status.Message, c)
		}
	}
	rolling := Input{Spec: target(nodePatch), Nodes: nodesAt(nodePatch, imageRelease, imageRelease), ManifestRelease: nodePatch,
		Graph: stream28(t), Now: now}
	before, _ := Decide(rolling)
	if before.Phase != k4allv1alpha1.ClusterUpgradeProgressing || before.NodeRelease != imageRelease || before.CurrentRelease != imageRelease {
		t.Fatalf("before: %s %q, nodeRelease %q, currentRelease %q; want the rollout in progress on v2.8.0",
			before.Phase, before.Message, before.NodeRelease, before.CurrentRelease)
	}
	back := streamUpTo(t, imageRelease, false)

	in := rolling
	in.Graph, in.Previous = back, before
	status, _ := Decide(in)
	noPath(t, status)
	// The manifest's tag is the release of a node: no cluster patch of the
	// release the others run.
	if status.NodeRelease != imageRelease || status.CurrentRelease != imageRelease {
		t.Errorf("nodeRelease %q, currentRelease %q; want v2.8.0 for both: one node of three runs v2.8.3",
			status.NodeRelease, status.CurrentRelease)
	}
	t.Run("a new object", func(t *testing.T) {
		in.Previous = k4allv1alpha1.ClusterUpgradeStatus{}
		status, _ := Decide(in)
		noPath(t, status)
	})
	t.Run("the node rolled back, and the manifest stays", func(t *testing.T) {
		// The last path had v2.8.3 as a hop: the manifest alone does not
		// reach it.
		in := in
		in.Nodes, in.Previous = threeNodes(imageRelease), before
		status, _ := Decide(in)
		noPath(t, status)
	})
	t.Run("a cluster patch that is gone, and a node on another image", func(t *testing.T) {
		// v2.8.2 was synced and v2.8.1 is listed no more; a node hopped to
		// v2.8.3 on its own. Nothing tells that v2.8.1 was a cluster patch.
		status, _ := Decide(Input{Spec: target("v2.8.1"), Nodes: nodesAt(nodePatch, imageRelease, imageRelease),
			ManifestRelease: syncedPatch, Graph: stream28(t), Now: now})
		noPath(t, status)
		if status.CurrentRelease != syncedPatch {
			t.Errorf("currentRelease %q, want v2.8.2: the node ahead is past the manifest's tag", status.CurrentRelease)
		}
	})
	t.Run("every node runs it", func(t *testing.T) {
		in := in
		in.Nodes = threeNodes(nodePatch)
		status, actions := Decide(in)
		expectActions(t, actions)
		expectPhase(t, status, k4allv1alpha1.ClusterUpgradeSucceeded, "")
	})
}

// The path of a target that was reached and has no path any more is the last
// one only when all of it was done.
func TestDecide_AReachedTargetKeepsOnlyAPathThatWasDone(t *testing.T) {
	in := Input{Spec: target(syncedPatch), Nodes: threeNodes(imageRelease), ManifestRelease: syncedPatch, Graph: graph28(t), Now: now}
	before, _ := Decide(in)
	if len(before.Path) != 1 || before.Path[0].Phase != k4allv1alpha1.HopDone {
		t.Fatalf("before: path %v, want the cluster step done", pathOf(before))
	}
	before.Path[0].Phase, before.Path[0].CompletedAt = k4allv1alpha1.HopInProgress, nil
	in.Graph, in.Previous = stream28(t), before
	status, _ := Decide(in)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeSucceeded, "")
	if len(status.Path) != 0 {
		t.Errorf("path = %v, want none: the last path had a step that was not done", pathOf(status))
	}
}

func pathOf(status k4allv1alpha1.ClusterUpgradeStatus) []string {
	out := make([]string, 0, len(status.Path))
	for _, h := range status.Path {
		mark := ""
		if h.ClusterPatch {
			mark = "*"
		}
		out = append(out, h.Release+mark+" "+h.Kind+" "+string(h.Phase))
	}
	return out
}

// The hops before a cluster step run as today, from the nodes' release.
func TestDecide_ThePathToAClusterPatchEndsWithTheClusterStep(t *testing.T) {
	status, actions := Decide(Input{Spec: target(newestPatch), Nodes: threeNodes("v2.8.0"), ManifestRelease: "v2.8.2", Graph: graph28(t), Now: now})

	expectActions(t, actions, Action{Kind: Cordon, Node: "cp-0"})
	if want := []string{"v2.8.3 patch InProgress", "v2.8.4* patch Pending"}; !reflect.DeepEqual(pathOf(status), want) {
		t.Errorf("path = %v, want %v", pathOf(status), want)
	}
	if status.Phase != k4allv1alpha1.ClusterUpgradeProgressing || status.CurrentHop != nodePatch {
		t.Errorf("phase %s, currentHop %s; want Progressing at the hop v2.8.3", status.Phase, status.CurrentHop)
	}
	if status.NodeRelease != imageRelease || status.CurrentRelease != syncedPatch {
		t.Errorf("nodeRelease %q, currentRelease %q; want v2.8.0 and v2.8.2: the hop is planned from the nodes' release",
			status.NodeRelease, status.CurrentRelease)
	}
}

// With no hop left the cluster step is the current step. No node is behind
// it, and none is cordoned for it.
func TestDecide_NoNodeIsCordonedForTheClusterStep(t *testing.T) {
	status, actions := Decide(Input{Spec: target("v2.8.2"), Nodes: threeNodes("v2.8.0"), ManifestRelease: "v2.8.0", Graph: graph28(t), Now: now})

	for _, a := range actions {
		if a.Kind == Cordon || a.Kind == Evict {
			t.Errorf("action %s on %s: the cluster step cordons and drains no node", a.Kind, a.Node)
		}
	}
	if want := []string{"v2.8.2* patch InProgress"}; !reflect.DeepEqual(pathOf(status), want) {
		t.Errorf("path = %v, want %v", pathOf(status), want)
	}
	if status.Phase != k4allv1alpha1.ClusterUpgradeProgressing || status.CurrentHop != syncedPatch {
		t.Errorf("phase %s, currentHop %s; want Progressing at v2.8.2", status.Phase, status.CurrentHop)
	}
	for name, phase := range nodePhases(status) {
		if phase == k4allv1alpha1.NodeUpgradePending || phase == k4allv1alpha1.NodeUpgradeDraining {
			t.Errorf("node %s is %s: no node is behind a cluster patch", name, phase)
		}
	}
}

// Succeeded: every node runs the image release, and the manifest's imageTag
// is at the cluster patch or after it.
func TestDecide_AClusterPatchIsReachedWhenTheManifestIsAtItOrAfter(t *testing.T) {
	for _, manifest := range []string{"v2.8.1", "v2.8.2"} {
		status, actions := Decide(Input{Spec: target("v2.8.1"), Nodes: threeNodes("v2.8.0"), ManifestRelease: manifest, Graph: graph28(t), Now: now})
		expectActions(t, actions)
		expectPhase(t, status, k4allv1alpha1.ClusterUpgradeSucceeded, "")
		if want := []string{"v2.8.1* patch Done"}; !reflect.DeepEqual(pathOf(status), want) {
			t.Errorf("manifest %s: path = %v, want %v", manifest, pathOf(status), want)
		}
		if done := status.Path[0].CompletedAt; done == nil || !done.Time.Equal(now) {
			t.Errorf("manifest %s: the cluster step completedAt = %v, want %v", manifest, done, now)
		}
	}
	// Not while a node is behind the image release: its hop comes first.
	status, actions := Decide(Input{Spec: target(newestPatch), Nodes: nodesAt(nodePatch, nodePatch, "v2.8.0"), ManifestRelease: newestPatch, Graph: graph28(t), Now: now})
	if status.Phase != k4allv1alpha1.ClusterUpgradeProgressing || status.CurrentHop != nodePatch {
		t.Errorf("phase %s at %q, want Progressing at the hop v2.8.3 of the node that is behind", status.Phase, status.CurrentHop)
	}
	if want := []string{"v2.8.3 patch InProgress", "v2.8.4* patch Done"}; !reflect.DeepEqual(pathOf(status), want) {
		t.Errorf("path = %v, want %v", pathOf(status), want)
	}
	expectActions(t, actions, Action{Kind: Cordon, Node: "w-0"})
}

func TestDecide_AClusterPatchThatDoesNotComeToTheNodes(t *testing.T) {
	// Older than the nodes' release: a downgrade, as for a node release.
	status, actions := Decide(Input{Spec: target("v2.8.2"), Nodes: threeNodes(nodePatch), ManifestRelease: nodePatch, Graph: graph28(t), Now: now})
	expectActions(t, actions)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeFailed, "targetRelease v2.8.2 is older than the cluster's release v2.8.3")
	if c := condition(status, k4allv1alpha1.ConditionFailed); c == nil || c.Reason != reasonDowngrade {
		t.Errorf("Failed condition = %+v, want reason Downgrade", c)
	}

	// v2.8.3 was blocked after it went out, so v2.8.4 was cut on v2.8.0: a
	// cluster on v2.8.3 gets no cluster patch until the next node patch.
	rel := func(version, kind, minFrom string, blocked bool) map[string]interface{} {
		return map[string]interface{}{"version": version, "kind": kind, "minFrom": minFrom,
			"kubernetes": "1.36.6", "crio": "1.36", "fedora": 45, "blocked": blocked}
	}
	doc, _ := json.Marshal(map[string]interface{}{
		"releases":       []interface{}{rel("v2.8.0", "minor", "v2.7.8", false), rel(nodePatch, "patch", "v2.8.0", true)},
		"clusterPatches": []interface{}{cp(newestPatch, "v2.8.0", false)},
	})
	g, err := upgradegraph.Parse(doc)
	if err != nil {
		t.Fatal(err)
	}
	status, actions = Decide(Input{Spec: target(newestPatch), Nodes: threeNodes(nodePatch), ManifestRelease: nodePatch, Graph: g, Now: now})
	expectActions(t, actions)
	if c := condition(status, k4allv1alpha1.ConditionFailed); c == nil || c.Reason != reasonNoPath || !strings.Contains(status.Message, "keeps the OS image of v2.8.0") {
		t.Errorf("phase %s %q, Failed condition %+v; want Failed with NoPath, naming the image release", status.Phase, status.Message, c)
	}
	if len(available(status)) != 0 {
		t.Errorf("availableReleases = %v, want none for a cluster on a blocked node patch", available(status))
	}
}

// A blocked cluster patch is no target; the next one is.
func TestDecide_ABlockedClusterPatchIsNoTarget(t *testing.T) {
	g := stream28(t, cp("v2.8.1", "v2.8.0", true), cp("v2.8.2", "v2.8.0", false))
	status, actions := Decide(Input{Spec: target("v2.8.1"), Nodes: threeNodes("v2.8.0"), ManifestRelease: "v2.8.0", Graph: g, Now: now})
	expectActions(t, actions)
	if c := condition(status, k4allv1alpha1.ConditionFailed); c == nil || c.Reason != reasonNoPath {
		t.Errorf("phase %s %q, Failed condition %+v; want Failed with NoPath", status.Phase, status.Message, c)
	}
	status, _ = Decide(Input{Spec: target("v2.8.2"), Nodes: threeNodes("v2.8.0"), ManifestRelease: "v2.8.0", Graph: g, Now: now})
	if status.Phase != k4allv1alpha1.ClusterUpgradeProgressing || status.CurrentHop != syncedPatch {
		t.Errorf("phase %s at %q, want Progressing at v2.8.2", status.Phase, status.CurrentHop)
	}
}

// A node the operator cordoned for a hop, when the target becomes a cluster
// patch of the release the nodes run: it is let go, as when the upgrade has
// no hop left, and never asked for the cluster patch as if it were a hop.
func TestDecide_ANodeCordonedForAHopIsLetGoBeforeTheClusterStep(t *testing.T) {
	nodes := threeNodes("v2.8.0")
	nodes[2].Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] = k4allv1alpha1.NodeCordonedByOperator
	nodes[2].Unschedulable = true
	status, actions := Decide(Input{Spec: target("v2.8.2"), Nodes: nodes, ManifestRelease: "v2.8.0", Graph: graph28(t), Now: now,
		Pods: map[string][]Pod{"cp-0": appPods(2, now)}})

	expectActions(t, actions, Action{Kind: Finish, Node: "cp-0"})
	if status.Nodes[0].Phase != k4allv1alpha1.NodeUpgradeDone {
		t.Errorf("cp-0 is %s, want Done: its drain ends", status.Nodes[0].Phase)
	}
}

// The readiness report counts the hops, and the cluster step is none.
func TestPlanReadiness_TheClusterStepIsNoHop(t *testing.T) {
	p := PlanReadiness(Input{Spec: target(newestPatch), Nodes: threeNodes("v2.8.0"), ManifestRelease: "v2.8.0", Graph: graph28(t), Now: now})
	if p.Release != newestPatch || p.Hops != 1 || p.Next != opNode {
		t.Errorf("plan = release %s, %d hops, next %q; want v2.8.4, 1 hop (v2.8.3), next cp-0", p.Release, p.Hops, p.Next)
	}
	// No target: the newest release available is the cluster patch v2.8.4.
	g := stream28(t, cp(newestPatch, nodePatch, false))
	p = PlanReadiness(Input{Nodes: threeNodes("v2.8.0"), ManifestRelease: "v2.8.0", Graph: g, Now: now})
	if p.Release != newMinor || p.Hops != 2 {
		t.Errorf("plan = release %s, %d hops; want v2.9.0, 2 hops", p.Release, p.Hops)
	}
	onlyPatches := stream28(t, cp("v2.9.1", newMinor, false))
	p = PlanReadiness(Input{Nodes: threeNodes(nodePatch), ManifestRelease: nodePatch, Graph: onlyPatches, Now: now})
	if p.Release != "v2.9.1" || p.Hops != 1 {
		t.Errorf("plan = release %s, %d hops; want v2.9.1, 1 hop (v2.9.0) before the cluster step", p.Release, p.Hops)
	}
}
