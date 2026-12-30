package clusterupgrade

import (
	"encoding/json"
	"strings"
	"testing"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/upgradegraph"
	"k8s.io/apimachinery/pkg/api/meta"
)

// The bootstrap node is lost, and the nodes end an upgrade (k4all#553).

const (
	lostFrom = "v2.8.3"
	lostTo   = "v2.8.5"
	lostNext = "v2.8.6" // it syncs no manifest
)

func syncGraph(t *testing.T) *upgradegraph.Graph {
	t.Helper()
	rel := func(version, kind, minFrom string, syncs bool) map[string]any {
		return map[string]any{"version": version, "kind": kind, "minFrom": minFrom, "kubernetes": "1.36.8",
			"crio": "1.36", "fedora": 45, "syncManifest": syncs}
	}
	doc, err := json.Marshal(map[string]any{"releases": []any{
		rel("v2.8.0", "minor", "v2.7.8", true), rel(lostFrom, "patch", "v2.8.0", true),
		rel(lostTo, "patch", "v2.8.0", true), rel(lostNext, "patch", "v2.8.0", false),
	}})
	if err != nil {
		t.Fatal(err)
	}
	g, err := upgradegraph.Parse(doc)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestDecide_NotSucceededWithoutTheManifest(t *testing.T) {
	pending := "the ReleaseManifest of " + lostTo + " is not synced: its hop was abandoned after the reboot."
	for name, tc := range map[string]struct {
		target, release, manifest string
		change                    func(nodes []Node)
		says                      string // "": Succeeded
	}{
		"nobody applied it":        {release: lostTo, manifest: lostFrom, says: "no node applied the release manifest. To update them, run on c1: sudo k4all-upgrade sync-manifest"},
		"the cluster has it":       {release: lostTo, manifest: lostTo},
		"the cluster is past it":   {release: lostTo, manifest: "v2.8.9"},
		"the release syncs none":   {release: lostNext, manifest: lostTo},
		"no release to compare":    {release: lostTo, manifest: ""},
		"a development build":      {release: lostTo, manifest: "latest"},
		"the nodes went past":      {target: lostFrom, release: lostTo, manifest: "v2.8.0", says: "run on c1: sudo k4all-upgrade sync-manifest"},
		"past, and it has it":      {target: lostFrom, release: lostTo, manifest: lostTo},
		"the first is not Ready":   {release: lostTo, manifest: lostFrom, change: func(n []Node) { n[0].Ready = false }, says: "run on c2: sudo"},
		"none is Ready":            {release: lostTo, manifest: lostFrom, change: func(n []Node) { n[0].Ready, n[1].Ready = false, false }, says: "run on a control plane: sudo"},
		"a control plane gave up":  {release: lostTo, manifest: lostFrom, change: func(n []Node) { n[1].Annotations[k4allv1alpha1.NodeUpgradeMessageAnnotation] = pending }, says: "abandoned on c2 before they were updated"},
		"it gave up, half applied": {release: lostTo, manifest: lostTo, change: func(n []Node) { n[1].Annotations[k4allv1alpha1.NodeUpgradeMessageAnnotation] = pending }, says: "abandoned on c2 before the update of the cluster's components had ended"},
	} {
		t.Run(name, func(t *testing.T) {
			nodes := []Node{node("c1", "control", tc.release), node("c2", "control", tc.release), node("w1", "worker", tc.release)}
			if tc.change != nil {
				tc.change(nodes)
			}
			to := tc.target
			if to == "" {
				to = tc.release
			}
			in := Input{Spec: target(to), Nodes: nodes, Graph: syncGraph(t), Now: now, ManifestRelease: tc.manifest, Generation: 1}
			// the nodes ran the target once, with its manifest
			for i := range nodes {
				if tc.target != "" {
					nodes[i].Annotations[k4allv1alpha1.NodeReleaseAnnotation] = tc.target
				}
			}
			if tc.target != "" {
				in.ManifestRelease = tc.target
				in.Previous, _ = Decide(in)
				in.ManifestRelease = tc.manifest
				for i := range nodes {
					nodes[i].Annotations[k4allv1alpha1.NodeReleaseAnnotation] = tc.release
				}
			}
			status, actions := Decide(in)
			expectActions(t, actions)
			if tc.says == "" {
				if status.Phase != k4allv1alpha1.ClusterUpgradeSucceeded {
					t.Fatalf("%s %q, want Succeeded", status.Phase, status.Message)
				}
				return
			}
			c := meta.FindStatusCondition(status.Conditions, k4allv1alpha1.ConditionFailed)
			if status.Phase != k4allv1alpha1.ClusterUpgradeFailed || c == nil || c.Reason != reasonNotSynced ||
				!strings.Contains(status.Message, tc.says) || !strings.Contains(status.Message, "sudo k4all-upgrade sync-manifest") {
				t.Fatalf("%s %q (%+v), want %q", status.Phase, status.Message, c, tc.says)
			}
			// the command was run
			in.ManifestRelease, in.Previous = tc.release, status
			delete(nodes[1].Annotations, k4allv1alpha1.NodeUpgradeMessageAnnotation)
			if status, _ = Decide(in); status.Phase != k4allv1alpha1.ClusterUpgradeSucceeded {
				t.Errorf("after the sync: %s %q", status.Phase, status.Message)
			}
		})
	}
}

// A hop by hand: the last node syncs the manifest after its reboot, and no node
// is in flight. It is Failed only once k4all-upgrade says that it stopped.
func TestDecide_ASyncByHandIsProgressing(t *testing.T) {
	c1 := node("c1", "control", lostTo)
	c1.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation], c1.Annotations[k4allv1alpha1.NodeUpgradeReasonAnnotation] = "SYNC", "ApplyingManifest"
	in := Input{Spec: target(lostTo), Nodes: []Node{c1, node("w1", "worker", lostTo)}, Graph: syncGraph(t), Now: now, ManifestRelease: lostFrom}
	status, actions := Decide(in)
	expectActions(t, actions)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, "every node runs "+lostTo+", and c1 applies its release manifest (SYNC). "+
		"If that does not end, look there: sudo k4all-upgrade status")
	if meta.IsStatusConditionTrue(status.Conditions, k4allv1alpha1.ConditionFailed) {
		t.Errorf("the conditions are %+v", status.Conditions)
	}
	c1.Annotations[k4allv1alpha1.NodeUpgradeReasonAnnotation] = "Stopped"
	if status, _ = Decide(in); status.Phase != k4allv1alpha1.ClusterUpgradeFailed {
		t.Errorf("stopped: %s %q", status.Phase, status.Message)
	}
	delete(c1.Annotations, k4allv1alpha1.NodeUpgradeReasonAnnotation)
	in.ManifestRelease, in.Previous = lostTo, status
	if status, _ = Decide(in); status.Phase != k4allv1alpha1.ClusterUpgradeSucceeded {
		t.Errorf("with the manifest: %s %q", status.Phase, status.Message)
	}
}

// k4all-upgrade says when nothing works on a hop any more: the upgrade does not
// say that the node finishes it (k4all-operator#222).
func TestDecide_AStoppedHopIsNotFinishing(t *testing.T) {
	says := "the upgrade is not running: no k4all-upgrade works on this hop. `sudo k4all-upgrade resume` continues it"
	stopped := []string{k4allv1alpha1.NodeUpgradePhaseAnnotation, "STAGE", k4allv1alpha1.NodeUpgradeReasonAnnotation, "Stopped",
		k4allv1alpha1.NodeUpgradeMessageAnnotation, "stopped: " + says}
	for name, tc := range map[string]struct {
		on      []string
		cleared bool
		want    string
	}{
		"stopped, the target cleared": {on: stopped, cleared: true, want: firstHop + ": stopped on cp-0 in STAGE: " + says},
		"stopped":                     {on: stopped, want: firstHop + ": stopped on cp-0 in STAGE: " + says},
		"at work, the target cleared": {on: stopped[:2], cleared: true, want: "stopping after cp-0 finishes its hop"},
		"it applies the manifest": {on: []string{k4allv1alpha1.NodeUpgradePhaseAnnotation, hostSync, k4allv1alpha1.NodeUpgradeReasonAnnotation, "ApplyingManifest"},
			cleared: true, want: "stopping after cp-0 finishes its hop"},
	} {
		t.Run(name, func(t *testing.T) {
			in := upgrading(t, "v2.5.0", tc.on...)
			if tc.cleared {
				in.Spec.TargetRelease = ""
			}
			status, _ := Decide(in)
			expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, tc.want)
		})
	}
}
