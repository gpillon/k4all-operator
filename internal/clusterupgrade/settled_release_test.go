package clusterupgrade

import (
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/upgradegraph"
)

// currentRelease names a cluster patch once its sync is done, not from the
// first write of the sync on (#186). A component that changes or fails with no
// sync in work takes nothing back, also when the last status is lost.
func TestStatus_ACurrentReleaseIsSettled(t *testing.T) {
	const (
		failed      = "ComponentsFailed: metallb"
		phaseKey    = k4allv1alpha1.NodeUpgradePhaseAnnotation
		targetKey   = k4allv1alpha1.NodeUpgradeTargetAnnotation
		cordonedKey = k4allv1alpha1.NodeUpgradeCordonedAnnotation
	)
	last := func(nodes, current string) k4allv1alpha1.ClusterUpgradeStatus {
		return k4allv1alpha1.ClusterUpgradeStatus{NodeRelease: nodes, CurrentRelease: current}
	}
	for name, c := range map[string]struct {
		previous         k4allv1alpha1.ClusterUpgradeStatus
		node             []string // annotations of the sync node
		unsettled, held  string
		noGraph, blocked bool
		want             string
	}{
		"the node syncs":                       {previous: last(imageRelease, imageRelease), node: []string{phaseKey, hostSync}, want: imageRelease},
		"the sync stopped":                     {previous: last(imageRelease, imageRelease), node: []string{phaseKey, hostHold}, unsettled: failed, want: imageRelease},
		"the request is on the node":           {previous: last(imageRelease, imageRelease), node: []string{targetKey, syncedPatch}, want: imageRelease},
		"over an earlier cluster patch":        {previous: last(imageRelease, "v2.8.1"), node: []string{phaseKey, hostSync}, want: "v2.8.1"},
		"the last status is of other nodes":    {previous: last("v2.7.8", "v2.7.9"), node: []string{phaseKey, hostSync}, want: imageRelease},
		"no last status, and the node syncs":   {node: []string{phaseKey, hostSync}, want: imageRelease},
		"a request for the next one":           {previous: last(imageRelease, syncedPatch), node: []string{targetKey, "v2.8.9"}, want: syncedPatch},
		"the same, and no last status":         {node: []string{targetKey, "v2.8.9", phaseKey, hostSync}, want: syncedPatch},
		"a hop that stopped, no last status":   {node: []string{targetKey, newMinor, cordonedKey, "true", phaseKey, hostHold}, want: syncedPatch},
		"done":                                 {previous: last(imageRelease, "v2.8.1"), want: syncedPatch},
		"given up after the write":             {previous: last(imageRelease, imageRelease), node: []string{phaseKey, hostAbandoned}, unsettled: failed, want: syncedPatch},
		"a component fails later":              {previous: last(imageRelease, syncedPatch), unsettled: failed, want: syncedPatch},
		"the same, and nobody reads the graph": {previous: last(imageRelease, syncedPatch), unsettled: failed, noGraph: true, want: syncedPatch},
		"a failed component, no last status":   {unsettled: failed, want: syncedPatch},
		"components held, and no last status":  {held: "cilium", want: syncedPatch},
		"the graph is away in the middle":      {previous: last(imageRelease, "v2.8.1"), node: []string{phaseKey, hostSync}, noGraph: true, want: "v2.8.1"},
		"blocked, and the node syncs":          {previous: last(imageRelease, imageRelease), node: []string{phaseKey, hostSync}, blocked: true, want: imageRelease},
		"blocked, no last status":              {blocked: true, want: syncedPatch},
	} {
		t.Run(name, func(t *testing.T) {
			var g *upgradegraph.Graph
			if !c.noGraph {
				g = stream28(t, cp("v2.8.1", imageRelease, false), cp(syncedPatch, imageRelease, c.blocked))
			}
			in := Input{Nodes: threeNodes(imageRelease), ManifestRelease: syncedPatch, ManifestUnsettled: c.unsettled, ManifestHeld: c.held,
				Previous: c.previous, Graph: g, Now: now}
			annotate(t, &in, "cp-0", c.node...)
			status, _ := Decide(in)
			if status.CurrentRelease != c.want || status.NodeRelease != imageRelease {
				t.Errorf("currentRelease %q, nodeRelease %q; want %q and v2.8.0", status.CurrentRelease, status.NodeRelease, c.want)
			}
			if info := status.CurrentReleaseInfo; !c.noGraph && (info == nil || info.Version != c.want) {
				t.Errorf("currentReleaseInfo %+v, want %s", info, c.want)
			}
			// The cluster patch is not offered again meanwhile.
			for _, r := range status.AvailableReleases {
				if r.Version == syncedPatch {
					t.Error("the cluster patch in work is offered")
				}
			}
		})
	}
}

// The whole sync: the release changes in the pass that says Succeeded.
func TestClusterStep_TheReleaseChangesWithTheEndOfTheSync(t *testing.T) {
	in := asked(t, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostSync)
	step := func(what, want string) k4allv1alpha1.ClusterUpgradePhase {
		t.Helper()
		status, _ := Decide(in)
		in.Previous = status
		if status.CurrentRelease != want {
			t.Errorf("%s: currentRelease %q, want %s (%s %q)", what, status.CurrentRelease, want, status.Phase, status.Message)
		}
		return status.Phase
	}
	step("the sync starts", imageRelease)
	in.ManifestRelease, in.ManifestUnsettled = wantedPatch, "ComponentsUpgrading: metallb"
	step("the manifest is written", imageRelease)
	annotate(t, &in, opNode, k4allv1alpha1.NodeUpgradePhaseAnnotation, "", k4allv1alpha1.NodeUpgradeDoneAnnotation, wantedPatch)
	step("the node answered, a component changes", imageRelease)
	in.ManifestUnsettled = ""
	step("the request is being taken off", imageRelease)
	delete(in.Nodes[2].Annotations, k4allv1alpha1.NodeUpgradeTargetAnnotation)
	if phase := step("done", wantedPatch); phase != k4allv1alpha1.ClusterUpgradeSucceeded {
		t.Errorf("%s, want Succeeded with the new release", phase)
	}
	in.ManifestUnsettled = "ComponentsFailed: metallb"
	step("a component fails later", wantedPatch)
}

// A cluster patch that is taken back (blocked) while its components still
// change is no failure of the upgrade that has just synced it.
func TestDecide_ABlockedClusterPatchThatStillSettlesIsNoFailure(t *testing.T) {
	status, actions := Decide(Input{Spec: target(syncedPatch), Nodes: threeNodes(imageRelease), ManifestRelease: syncedPatch,
		ManifestUnsettled: "ComponentsUpgrading: metallb", Graph: stream28(t, cp(syncedPatch, imageRelease, true)), Now: now,
		Previous: k4allv1alpha1.ClusterUpgradeStatus{NodeRelease: imageRelease, CurrentRelease: imageRelease}})
	expectActions(t, actions)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeSucceeded, "")
	if status.CurrentRelease != syncedPatch {
		t.Errorf("Succeeded, and currentRelease is %q", status.CurrentRelease)
	}
}
