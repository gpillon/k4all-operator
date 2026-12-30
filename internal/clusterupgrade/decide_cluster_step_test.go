package clusterupgrade

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/nodesettings"
	"github.com/gpillon/k4all-operator/internal/readiness"
	"github.com/gpillon/k4all-operator/internal/remediation"
)

// The cluster step (k4all#300, "Managed mode: the request and the answer"):
// the operator asks the sync node for a cluster patch with upgrade-target
// alone, and the step is done when that node answers upgrade-done and the
// cluster's ReleaseManifest is at the cluster patch.

// The cluster patch most cases ask for, on imageRelease, and the one before.
const (
	wantedPatch = syncedPatch
	olderPatch  = "v2.8.1"
	// The node patch after imageRelease.
	nodePatch = "v2.8.3"
	// newestPatch is the cluster patch on it.
	newestPatch = "v2.8.4"
	// newMinor is the minor after them.
	newMinor = "v2.9.0"
)

// syncNodeFixture is one Node set of the list the operator and k4all-upgrade
// share for "which Node is the sync node" (the same sets, the same answers
// on both sides).
type syncNodeFixture struct {
	name  string
	nodes []Node
	// The sync node, "" when there is none; fallback: it is no bootstrap
	// node; wait: what the reason names when there is none.
	want     string
	fallback bool
	wait     string
}

func typed(name, role string, ready bool) Node {
	n := Node{Name: name, Ready: ready, Annotations: map[string]string{k4allv1alpha1.NodeReleaseAnnotation: imageRelease}}
	if role != "" {
		n.Annotations[k4allv1alpha1.NodeTypeAnnotation] = role
	}
	return n
}

func labeled(n Node) Node  { n.ControlPlane = true; return n }
func deleting(n Node) Node { n.Deleting = true; return n }

func syncNodeFixtures() []syncNodeFixture {
	return []syncNodeFixture{
		{name: "one bootstrap node, Ready",
			nodes: []Node{typed("w-0", "worker", true), typed("cp-1", "control", true), typed("cp-0", "bootstrap", true)},
			want:  "cp-0"},
		{name: "the bootstrap node is not Ready: it is not passed by",
			nodes: []Node{typed("cp-0", "bootstrap", false), typed("cp-1", "control", true), typed("cp-2", "control", true)},
			wait:  "cp-0 is not Ready"},
		{name: "no bootstrap node: the first Ready control plane by name",
			nodes:    []Node{typed("w-0", "worker", true), typed("cp-2", "control", true), typed("cp-1", "control", true)},
			want:     "cp-1",
			fallback: true},
		{name: "no bootstrap node, the first control plane is not Ready: the next one",
			nodes:    []Node{typed("cp-1", "control", false), typed("cp-2", "control", true), typed("a-worker", "worker", true)},
			want:     "cp-2",
			fallback: true},
		{name: "no bootstrap node, no control plane Ready",
			nodes: []Node{typed("cp-1", "control", false), typed("cp-2", "control", false), typed("w-0", "worker", true)},
			wait:  "cp-1 is not Ready, cp-2 is not Ready"},
		{name: "two nodes annotated bootstrap: the first Ready one by name",
			nodes: []Node{typed("cp-b", "bootstrap", true), typed("cp-a", "bootstrap", true), typed("cp-0", "control", true)},
			want:  "cp-a"},
		{name: "two nodes annotated bootstrap, the first not Ready: the other",
			nodes: []Node{typed("cp-a", "bootstrap", false), typed("cp-b", "bootstrap", true), typed("cp-0", "control", true)},
			want:  "cp-b"},
		{name: "no annotation: the control-plane label makes a control plane",
			nodes:    []Node{typed("w-0", "", true), labeled(typed("m-1", "", true)), labeled(typed("m-0", "", true))},
			want:     "m-0",
			fallback: true},
		{name: "annotated worker with the control-plane label: a control plane still",
			nodes:    []Node{labeled(typed("m-0", "worker", true)), typed("w-0", "worker", true)},
			want:     "m-0",
			fallback: true},
		{name: "the bootstrap node is being deleted: no sync node until its Node is gone",
			nodes: []Node{deleting(typed("cp-0", "bootstrap", true)), typed("cp-1", "control", true)},
			wait:  "cp-0 is being deleted"},
		{name: "no bootstrap node, a control plane being deleted is not Ready",
			nodes:    []Node{deleting(typed("cp-1", "control", true)), typed("cp-2", "control", true)},
			want:     "cp-2",
			fallback: true},
		{name: "only workers",
			nodes: []Node{typed("w-0", "worker", true), typed("w-1", "worker", true)},
			wait:  "no Node is a control plane"},
	}
}

// The cases of the sync node rule that k4all-upgrade and the operator share
// by copy. testdata/sync-node.json is bootc/tests/upgrade/data/sync-node.json
// of gpillon/k4all at commit 8307005a88a1917bd7a4762880cee93ec1a24aa5 (branch
// v280/cluster-patches-sync, k4all pull request 323), byte for byte: the
// test checks its sha256, so that it changes only by a new copy. Both sides
// must give these answers.
func TestSyncNode_TheCasesSharedWithTheTool(t *testing.T) {
	const copied = "4b4ea643f9c370768945113153723b57218ebf431541dce9518321bc302b2d39"
	data, err := os.ReadFile(filepath.Join("testdata", "sync-node.json"))
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(data)); got != copied {
		t.Fatalf("testdata/sync-node.json has sha256 %s, want %s: it is a copy of k4all's file, never edited here", got, copied)
	}
	var shared struct {
		Cases []struct {
			Name  string `json:"name"`
			Nodes []struct {
				Name              string `json:"name"`
				Ready             bool   `json:"ready"`
				NodeType          string `json:"nodeType"`
				ControlPlaneLabel bool   `json:"controlPlaneLabel"`
				Deleting          bool   `json:"deleting"`
			} `json:"nodes"`
			SyncNode *string `json:"syncNode"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(data, &shared); err != nil {
		t.Fatal(err)
	}
	if len(shared.Cases) < 14 {
		t.Fatalf("%d cases read, want the 14 of the copy or more", len(shared.Cases))
	}
	for _, tc := range shared.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			nodes := make([]Node, 0, len(tc.Nodes))
			for _, n := range tc.Nodes {
				node := Node{Name: n.Name, Ready: n.Ready, ControlPlane: n.ControlPlaneLabel, Deleting: n.Deleting,
					Annotations: map[string]string{}}
				if n.NodeType != "" {
					node.Annotations[k4allv1alpha1.NodeTypeAnnotation] = n.NodeType
				}
				nodes = append(nodes, node)
			}
			want := ""
			if tc.SyncNode != nil {
				want = *tc.SyncNode
			}
			got, _, wait := SyncNode(nodes)
			if got != want {
				t.Errorf("SyncNode = %q, want %q", got, want)
			}
			if (got == "") != (wait != "") {
				t.Errorf("SyncNode = %q with the wait %q: no sync node is a wait with its reason, and a sync node has none", got, wait)
			}
		})
	}
}

func TestSyncNode(t *testing.T) {
	for _, tc := range syncNodeFixtures() {
		t.Run(tc.name, func(t *testing.T) {
			got, fallback, wait := SyncNode(tc.nodes)
			if got != tc.want || fallback != tc.fallback {
				t.Errorf("sync node %q (fallback %v), want %q (fallback %v)", got, fallback, tc.want, tc.fallback)
			}
			if (wait == "") != (tc.want != "") || !strings.Contains(wait, tc.wait) {
				t.Errorf("wait %q, want one that names %q, and none with a sync node", wait, tc.wait)
			}
		})
	}
}

// clusterStepInput is a cluster of threeNodes on imageRelease, whose
// manifest is still the image release's, asked for wantedPatch.
func clusterStepInput(t *testing.T) Input {
	t.Helper()
	return Input{Spec: target(wantedPatch), Nodes: threeNodes(imageRelease), ManifestRelease: imageRelease, Graph: graph28(t), Now: now}
}

// annotate sets annotations on the node name of in.
func annotate(t *testing.T, in *Input, name string, kv ...string) {
	t.Helper()
	for i := range in.Nodes {
		if in.Nodes[i].Name != name {
			continue
		}
		for j := 0; j+1 < len(kv); j += 2 {
			in.Nodes[i].Annotations[kv[j]] = kv[j+1]
		}
		return
	}
	t.Fatalf("no node %s", name)
}

// asked is clusterStepInput after the reconcile that asked cp-0 for
// wantedPatch: the request is on the node, the status is the previous one,
// and the agent had the time of a pass (what the node says is its answer).
func asked(t *testing.T, kv ...string) Input {
	t.Helper()
	in := clusterStepInput(t)
	status, actions := Decide(in)
	expectActions(t, actions, Action{Kind: SetTarget, Node: opNode, Release: wantedPatch})
	in.Previous = status
	annotate(t, &in, opNode, append([]string{k4allv1alpha1.NodeUpgradeTargetAnnotation, wantedPatch}, kv...)...)
	in.Now = now.Add(2 * time.Minute)
	return in
}

func nodeStatus(t *testing.T, status k4allv1alpha1.ClusterUpgradeStatus, name string) k4allv1alpha1.NodeUpgradeStatus {
	t.Helper()
	for _, n := range status.Nodes {
		if n.Name == name {
			return n
		}
	}
	t.Fatalf("no node %s in the status", name)
	return k4allv1alpha1.NodeUpgradeStatus{}
}

func expectBlocked(t *testing.T, status k4allv1alpha1.ClusterUpgradeStatus, on bool, reason string) {
	t.Helper()
	c := condition(status, k4allv1alpha1.ConditionBlocked)
	if c == nil || (c.Status == metav1.ConditionTrue) != on || (on && c.Reason != reason) {
		t.Errorf("Blocked = %+v, want %v %s", c, on, reason)
	}
	if on && c != nil && c.Message != status.Message {
		t.Errorf("Blocked message %q, want the status message %q", c.Message, status.Message)
	}
}

// The request is upgrade-target on the sync node and nothing else: the node
// is not cordoned, not marked upgrade-cordoned, not labeled draining, and no
// pod is evicted.
func TestClusterStep_AsksTheSyncNodeAndCordonsNothing(t *testing.T) {
	status, actions := Decide(clusterStepInput(t))

	expectActions(t, actions, Action{Kind: SetTarget, Node: opNode, Release: wantedPatch})
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, "v2.8.2: asked cp-0 to sync the cluster patch")
	if n := nodeStatus(t, status, opNode); n.Phase != k4allv1alpha1.NodeUpgradeUpgrading || n.DrainStartedAt != nil ||
		n.StartedAt == nil || !n.StartedAt.Time.Equal(now) {
		t.Errorf("cp-0 = %s, drain started %v, started %v; want Upgrading since now, with no drain", n.Phase, n.DrainStartedAt, n.StartedAt)
	}
	for _, name := range []string{"cp-1", "w-0"} {
		if n := nodeStatus(t, status, name); n.Phase != k4allv1alpha1.NodeUpgradeDone {
			t.Errorf("%s is %s, want Done: no node is behind a cluster patch", name, n.Phase)
		}
	}
	expectBlocked(t, status, false, "")
}

// With no Node annotated as the bootstrap node the first Ready control plane
// by name syncs, and the status says so.
func TestClusterStep_WithoutABootstrapNodeAControlPlaneSyncs(t *testing.T) {
	in := clusterStepInput(t)
	in.Nodes = []Node{node("w-0", "worker", imageRelease), node("cp-2", "control", imageRelease), node("cp-1", "control", imageRelease)}
	status, actions := Decide(in)

	expectActions(t, actions, Action{Kind: SetTarget, Node: "cp-1", Release: wantedPatch})
	if want := "no Node is annotated as the bootstrap node: cp-1, the first Ready control plane by name, syncs"; !strings.Contains(status.Message, want) {
		t.Errorf("message %q, want it to say %q", status.Message, want)
	}
}

// "In flight", the second form: a cluster step sets no upgrade-cordoned, so
// the node that carries upgrade-target with no upgrade-cordoned is the one in
// flight. Nothing is asked twice, and nothing else starts.
func TestClusterStep_TheRequestOnANodeIsInFlight(t *testing.T) {
	for phase, message := range map[string]string{
		"":     "v2.8.2: waiting for cp-0 to start the sync of the cluster patch",
		"SYNC": "v2.8.2: cp-0 syncs the cluster patch (SYNC)",
	} {
		in := asked(t, k4allv1alpha1.NodeUpgradePhaseAnnotation, phase)
		status, actions := Decide(in)

		expectActions(t, actions)
		expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, message)
		n := nodeStatus(t, status, opNode)
		if n.Phase != k4allv1alpha1.NodeUpgradeUpgrading || n.HostPhase != phase || n.CompletedAt != nil || !n.StartedAt.Time.Equal(now) {
			t.Errorf("phase %q: cp-0 = %s (%s), started %v, completed %v; want Upgrading since the request", phase, n.Phase, n.HostPhase,
				n.StartedAt, n.CompletedAt)
		}
		if status.CurrentHop != wantedPatch {
			t.Errorf("phase %q: currentHop %q, want v2.8.2", phase, status.CurrentHop)
		}
	}
}

// A sync that waits on the node sets no upgrade-phase: it says why in
// upgrade-message, and the status passes that on. A request the plan no
// longer makes is taken back from a node that has not started, also when its
// phase is PREFLIGHT.
func TestClusterStep_ASyncThatWaitsOnTheNode(t *testing.T) {
	const why = "waiting: cluster patch v2.8.2 waits: the NetworkBridge br-vm is being applied"
	in := asked(t, k4allv1alpha1.NodeUpgradeMessageAnnotation, why)
	status, actions := Decide(in)

	expectActions(t, actions)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, "v2.8.2: cp-0 has not started the sync of the cluster patch: "+why)
	if n := nodeStatus(t, status, opNode); n.Phase != k4allv1alpha1.NodeUpgradeUpgrading || n.Message != why || n.Reason != "" {
		t.Errorf("cp-0 = %s %q (%s), want Upgrading with the node's message and no reason", n.Phase, n.Message, n.Reason)
	}

	in = asked(t, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostPreflight)
	in.Spec.TargetRelease = ""
	_, actions = Decide(in)
	expectActions(t, actions, Action{Kind: ClearRequest, Node: opNode})
}

// A pause, and whatever would hold the start, do not stop a sync that was
// asked for: it finishes, as a hop in flight does.
func TestClusterStep_ARequestInFlightIsNotHeld(t *testing.T) {
	in := asked(t, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostSync)
	in.Spec.Paused = true
	in.NetworkBusy = "the NetworkBridge br-vm is being applied"
	annotate(t, &in, "w-0", k4allv1alpha1.NodeCNISwitchAnnotation, "cilium")
	status, actions := Decide(in)

	expectActions(t, actions)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, "v2.8.2: cp-0 syncs the cluster patch (SYNC)")
}

// Its start waits for a control plane that joins, as for the network.
func TestClusterStep_WaitsForAControlPlaneThatJoins(t *testing.T) {
	in := clusterStepInput(t)
	in.JoinBusy = "waiting for the new control plane of the NodeJoinRequest m"
	status, actions := Decide(in)

	expectActions(t, actions)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, "v2.8.2: "+in.JoinBusy)
}

// "Done", the second form: the node's release never reaches a cluster patch,
// so the step is done when upgrade-done is the target and the manifest's
// imageTag is at the target or after it. Then upgrade-target and
// upgrade-done are removed, and nothing else on the node is touched.
func TestClusterStep_DoneNeedsTheAnswerAndTheManifest(t *testing.T) {
	for name, tc := range map[string]struct {
		done, manifest string
		clear          bool
		message        string
	}{
		"answered and the manifest is at the target": {done: wantedPatch, manifest: wantedPatch, clear: true,
			message: "v2.8.2: synced; taking the request off cp-0"},
		"answered and the manifest is after the target": {done: wantedPatch, manifest: nodePatch, clear: true,
			message: "v2.8.2: synced; taking the request off cp-0"},
		"answered, the manifest is not there yet": {done: wantedPatch, manifest: olderPatch,
			message: "v2.8.2: cp-0 answered upgrade-done; waiting for the cluster's ReleaseManifest to be at v2.8.2"},
		"the manifest is there, the node has not answered": {manifest: wantedPatch,
			message: "v2.8.2: cp-0 syncs the cluster patch (SYNC)"},
		"the answer names another release": {done: olderPatch, manifest: wantedPatch,
			message: "v2.8.2: cp-0 syncs the cluster patch (SYNC)"},
	} {
		t.Run(name, func(t *testing.T) {
			in := asked(t, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostSync)
			if tc.clear {
				// At the end of its sync the node reports no phase.
				annotate(t, &in, opNode, k4allv1alpha1.NodeUpgradePhaseAnnotation, "")
			}
			if tc.done != "" {
				annotate(t, &in, opNode, k4allv1alpha1.NodeUpgradeDoneAnnotation, tc.done)
			}
			in.ManifestRelease = tc.manifest
			status, actions := Decide(in)

			// Not Succeeded while the request is on the node.
			expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, tc.message)
			n := nodeStatus(t, status, opNode)
			if !tc.clear {
				expectActions(t, actions)
				if n.Phase != k4allv1alpha1.NodeUpgradeUpgrading || status.CurrentHop != wantedPatch {
					t.Errorf("cp-0 is %s, currentHop %q; want Upgrading at v2.8.2", n.Phase, status.CurrentHop)
				}
				if want := []string{"v2.8.2* patch InProgress"}; !reflect.DeepEqual(pathOf(status), want) {
					t.Errorf("path = %v, want %v", pathOf(status), want)
				}
				return
			}
			expectActions(t, actions, Action{Kind: ClearRequest, Node: opNode})
			if n.Phase != k4allv1alpha1.NodeUpgradeDone || n.CompletedAt == nil || !n.CompletedAt.Time.Equal(in.Now) {
				t.Errorf("cp-0 is %s, completed %v; want Done now", n.Phase, n.CompletedAt)
			}

			// The request is off the node: Succeeded.
			in.Previous = status
			delete(in.Nodes[2].Annotations, k4allv1alpha1.NodeUpgradeTargetAnnotation)
			delete(in.Nodes[2].Annotations, k4allv1alpha1.NodeUpgradeDoneAnnotation)
			status, actions = Decide(in)
			expectActions(t, actions)
			expectPhase(t, status, k4allv1alpha1.ClusterUpgradeSucceeded, "")
			if want := []string{"v2.8.2* patch Done"}; !reflect.DeepEqual(pathOf(status), want) {
				t.Errorf("path = %v, want %v", pathOf(status), want)
			}
			if status.CurrentRelease != tc.manifest && tc.manifest == wantedPatch {
				t.Errorf("currentRelease %q, want %s", status.CurrentRelease, tc.manifest)
			}
		})
	}
}

// Each thing that holds the start of the cluster step: a wait, never a
// failure. No request is written, the phase stays Progressing, and the
// message and the condition Blocked say what it waits for.
func TestClusterStep_Holds(t *testing.T) {
	ceph := cephNotHealthy
	ceph.Remediations = []k4allv1alpha1.RemediationOption{opt(readiness.CephWaitHealthID, ceph.Object, k4allv1alpha1.RemediationModeAsk)}
	notReady := found(k4allv1alpha1.FindingBlocks, readiness.KindNodeNotReady, ref("", "Node", "", "w-9"),
		"node w-9 is not Ready: the upgrade waits for it")
	for name, tc := range map[string]struct {
		change  func(t *testing.T, in *Input)
		message string
		reason  string
		// The cluster findings on the sync node.
		blockers []k4allv1alpha1.Finding
	}{
		"a node is not Ready": {
			change:  func(_ *testing.T, in *Input) { in.Nodes[0].Ready = false },
			message: "v2.8.2: waiting for w-0 to be Ready"},
		"a node runs a hop of its own (the pause gate)": {
			change:  func(t *testing.T, in *Input) { annotate(t, in, "cp-1", upgradeInProgressAnnotation, nodePatch) },
			message: "v2.8.2: waiting for the hop cp-1 runs on its own (v2.8.3)"},
		"a node downloads the image of a hop of its own (no pause gate yet)": {
			change: func(t *testing.T, in *Input) {
				annotate(t, in, "w-0", k4allv1alpha1.NodeUpgradePhaseAnnotation, "STAGE")
			},
			message: "v2.8.2: waiting for the upgrade that w-0 runs on its own (STAGE)"},
		"another node is in HOLD": {
			change: func(t *testing.T, in *Input) {
				annotate(t, in, "cp-1", k4allv1alpha1.NodeUpgradePhaseAnnotation, hostHold)
			},
			message: "v2.8.2: node cp-1 is in HOLD: " + holdWayOut},
		"a node-settings step runs": {
			change: func(t *testing.T, in *Input) {
				annotate(t, in, "w-0", nodesettings.StepAnnotation, "kubelet")
			},
			message: "v2.8.2: waiting for the node-settings step on w-0"},
		"the node-settings rollout has a record on its target": {
			change:  func(_ *testing.T, in *Input) { in.RolloutBusy = "cnpg-maintenance-window on db/app-pg for w-0" },
			message: "v2.8.2: " + rolloutBusyMessage("cnpg-maintenance-window on db/app-pg for w-0")},
		"a network rollout is in work": {
			change: func(_ *testing.T, in *Input) {
				in.NetworkBusy = NetworkBusy([]NetworkObject{{Kind: "NetworkBridge", Name: "br-vm", Phase: k4allv1alpha1.NetworkPhaseApplying}})
			},
			message: "v2.8.2: the NetworkBridge br-vm is being applied to the nodes (phase Applying): an upgrade waits until the network change is over"},
		"a CNI switch is in work": {
			change: func(t *testing.T, in *Input) {
				annotate(t, in, "cp-1", k4allv1alpha1.NodeCNISwitchAnnotation, "to-cilium")
			},
			message: "v2.8.2: a CNI switch is in work (node cp-1)"},
		"a node is ahead of the image release": {
			change:  func(t *testing.T, in *Input) { annotate(t, in, "w-0", k4allv1alpha1.NodeReleaseAnnotation, nodePatch) },
			message: "v2.8.2: node w-0 runs v2.8.3, and v2.8.2 is a cluster patch of v2.8.0: choose a release of v2.8.3"},
		"a restore that failed": {
			change: func(_ *testing.T, in *Input) {
				in.Catalog = catalog(t)
				rec := k4allv1alpha1.RemediationRecordStatus{ID: "r1", Remediation: window, Target: pgCluster, Node: "w-0",
					Hop: imageRelease, By: k4allv1alpha1.RemediationByApproval, Phase: k4allv1alpha1.RemediationFailed,
					Message: remediation.RestoreFailedPrefix + "the cluster did not come back"}
				in.Previous.Remediations = []k4allv1alpha1.RemediationRecordStatus{rec}
				in.Records = []remediation.Observed{{RemediationRecordStatus: rec}}
			},
			message: "k4all could not put back cnpg-maintenance-window"},
		"no node can sync: the bootstrap node is being deleted": {
			change:  func(_ *testing.T, in *Input) { in.Nodes[2].Deleting = true },
			message: "v2.8.2: no bootstrap node can sync the manifest: cp-0 is being deleted"},
		"a node is not Ready, as the check found it": {
			change:   func(_ *testing.T, in *Input) { in.Readiness = checked(nil, notReady) },
			message:  "v2.8.2: held by the cluster: NodeNotReady w-9: node w-9 is not Ready: the upgrade waits for it",
			blockers: apiFindings(notReady)},
		"Ceph is not healthy": {
			change:   func(_ *testing.T, in *Input) { in.Readiness = checked(nil, ceph) },
			message:  "v2.8.2: held by the cluster: CephNotHealthy rook-ceph/rook-ceph: HEALTH_WARN: OSD_DOWN (1 osds down)",
			reason:   k4allv1alpha1.ReasonCephNotHealthy,
			blockers: apiFindings(ceph)},
		"Ceph is not healthy, accepted for another node": {
			change: func(_ *testing.T, in *Input) {
				in.Readiness = checked(nil, ceph)
				in.Spec.Approvals = []k4allv1alpha1.RemediationApproval{{Remediation: readiness.CephWaitHealthID, Target: ceph.Object,
					Decision: k4allv1alpha1.ApprovalAccept, Node: "cp-1", Release: wantedPatch}}
			},
			message:  "v2.8.2: held by the cluster: CephNotHealthy rook-ceph/rook-ceph: HEALTH_WARN: OSD_DOWN (1 osds down)",
			reason:   k4allv1alpha1.ReasonCephNotHealthy,
			blockers: apiFindings(ceph)},
	} {
		t.Run(name, func(t *testing.T) {
			in := clusterStepInput(t)
			tc.change(t, &in)
			status, actions := Decide(in)

			for _, a := range actions {
				if a.Kind == SetTarget || a.Kind == Cordon {
					t.Errorf("action %s on %s: the cluster step is held", a.Kind, a.Node)
				}
			}
			if !strings.Contains(status.Message, tc.message) {
				t.Errorf("message %q, want %q", status.Message, tc.message)
			}
			if name == "a restore that failed" {
				// It stops the upgrade, as before a hop.
				if status.Phase != k4allv1alpha1.ClusterUpgradeFailed {
					t.Errorf("phase %s, want Failed", status.Phase)
				}
				return
			}
			if status.Phase != k4allv1alpha1.ClusterUpgradeProgressing {
				t.Errorf("phase %s, want Progressing: a wait is no failure", status.Phase)
			}
			reason := tc.reason
			if reason == "" {
				reason = k4allv1alpha1.ReasonClusterStepWaiting
			}
			expectBlocked(t, status, true, reason)
			n := nodeStatus(t, status, opNode)
			if n.Phase != k4allv1alpha1.NodeUpgradeDone {
				t.Errorf("cp-0 is %s, want Done: it runs the image release, and nothing was asked", n.Phase)
			}
			if !reflect.DeepEqual(n.Blockers, tc.blockers) {
				t.Errorf("cp-0 blockers = %+v, want %+v", n.Blockers, tc.blockers)
			}
			if status.CurrentHop != wantedPatch {
				t.Errorf("currentHop %q, want v2.8.2", status.CurrentHop)
			}
		})
	}
}

// spec.paused starts no cluster step.
func TestClusterStep_PausedAsksNothing(t *testing.T) {
	in := clusterStepInput(t)
	in.Spec.Paused = true
	status, actions := Decide(in)

	expectActions(t, actions)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradePaused, "")
	expectBlocked(t, status, false, "")
}

// What does not hold the cluster step: the findings of one node's drain or
// reboot, the cluster findings that only disrupt or inform, the budgets that
// settle after a node, a HOLD the sync node keeps from a sync that is
// superseded, and the ABANDONED an earlier hop left on a node.
func TestClusterStep_WhatDoesNotHold(t *testing.T) {
	ceph := cephNotHealthy
	ceph.Remediations = []k4allv1alpha1.RemediationOption{opt(readiness.CephWaitHealthID, ceph.Object, k4allv1alpha1.RemediationModeAsk)}
	noRedundancy := found(k4allv1alpha1.FindingDisrupts, readiness.KindCephNoRedundancy, ref("ceph.rook.io", "CephBlockPool", "rook-ceph", "one"),
		"pool one keeps one copy")
	for name, change := range map[string]func(t *testing.T, in *Input){
		"the drain findings of the nodes": func(_ *testing.T, in *Input) {
			in.Readiness = checked(map[string][]readiness.Finding{"cp-0": {pdbNeverAllows, barePod}, "w-0": {vmNotMigratable}})
		},
		"cluster findings that inform, and one that disrupts and nobody can answer": func(_ *testing.T, in *Input) {
			in.Spec.Drain.ConfirmDisruptions = true
			in.Readiness = checked(nil, noRedundancy, found(k4allv1alpha1.FindingInfo, readiness.KindPDBShort,
				ref("policy", "PodDisruptionBudget", "web", "web"), "1 of 2 pods healthy"))
		},
		"budgets short of healthy pods after a node finished": func(_ *testing.T, in *Input) {
			done := metav1.NewTime(now.Add(-time.Minute))
			in.Previous.Nodes = []k4allv1alpha1.NodeUpgradeStatus{{Name: "w-0", Phase: k4allv1alpha1.NodeUpgradeDone, CompletedAt: &done}}
			in.UnhealthyPDBs = []PDB{calicoAPIServer}
		},
		"a HOLD on the sync node itself": func(t *testing.T, in *Input) {
			annotate(t, in, opNode, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostHold)
		},
		"ABANDONED left by an earlier hop": func(t *testing.T, in *Input) {
			annotate(t, in, "w-0", k4allv1alpha1.NodeUpgradePhaseAnnotation, hostAbandoned)
		},
		// It may itself wait for what is in work: the two would wait for
		// each other.
		"a hop of another node that has not started (PREFLIGHT)": func(t *testing.T, in *Input) {
			annotate(t, in, "w-0", k4allv1alpha1.NodeUpgradePhaseAnnotation, hostPreflight)
		},
		"Ceph not healthy, accepted for the sync node": func(_ *testing.T, in *Input) {
			in.Readiness = checked(nil, ceph)
			in.Spec.Approvals = []k4allv1alpha1.RemediationApproval{{Remediation: readiness.CephWaitHealthID, Target: ceph.Object,
				Decision: k4allv1alpha1.ApprovalAccept, Node: opNode, Release: wantedPatch}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			in := clusterStepInput(t)
			change(t, &in)
			_, actions := Decide(in)
			expectActions(t, actions, Action{Kind: SetTarget, Node: opNode, Release: wantedPatch})
		})
	}
}

// With drain.confirmDisruptions a cluster finding that disrupts (a Ceph pool
// that stops while an OSD is away) holds the cluster step until an approval
// of this upgrade names its option, for the sync node or for no node: the
// same entry that answers a node's finding before its drain. The sync node
// says WaitingForApproval and lists the finding, as a node does.
func TestClusterStep_ADisruptionWaitsForAnAnswer(t *testing.T) {
	pool := ref("ceph.rook.io", "CephBlockPool", "rook-ceph", "one")
	noRedundancy := func(mode k4allv1alpha1.RemediationMode) readiness.Finding {
		f := found(k4allv1alpha1.FindingDisrupts, readiness.KindCephNoRedundancy, pool, "pool one keeps one copy")
		f.Remediations = []k4allv1alpha1.RemediationOption{opt(readiness.AcknowledgeID, pool, mode)}
		return f
	}
	answer := func(change func(a *k4allv1alpha1.RemediationApproval)) []k4allv1alpha1.RemediationApproval {
		a := k4allv1alpha1.RemediationApproval{Remediation: readiness.AcknowledgeID, Target: pool,
			Decision: k4allv1alpha1.ApprovalAccept, Release: wantedPatch}
		if change != nil {
			change(&a)
		}
		return []k4allv1alpha1.RemediationApproval{a}
	}
	ask := k4allv1alpha1.RemediationModeAsk
	for name, tc := range map[string]struct {
		confirm   bool
		mode      k4allv1alpha1.RemediationMode
		approvals []k4allv1alpha1.RemediationApproval
		also      []readiness.Finding
		// held: the step waits; reason is the Blocked condition's.
		held   bool
		reason string
	}{
		"no answer":                           {confirm: true, mode: ask, held: true},
		"confirmDisruptions is off":           {mode: ask},
		"the option is off":                   {confirm: true, mode: k4allv1alpha1.RemediationModeOff},
		"answered, for no node":               {confirm: true, mode: ask, approvals: answer(nil)},
		"answered, for the sync node":         {confirm: true, mode: ask, approvals: answer(func(a *k4allv1alpha1.RemediationApproval) { a.Node = opNode })},
		"answered, with no decision":          {confirm: true, mode: ask, approvals: answer(func(a *k4allv1alpha1.RemediationApproval) { a.Decision = "" })},
		"an answer for another node":          {confirm: true, mode: ask, held: true, approvals: answer(func(a *k4allv1alpha1.RemediationApproval) { a.Node = "w-0" })},
		"an answer for another release":       {confirm: true, mode: ask, held: true, approvals: answer(func(a *k4allv1alpha1.RemediationApproval) { a.Release = nodePatch })},
		"an answer about another pool":        {confirm: true, mode: ask, held: true, approvals: answer(func(a *k4allv1alpha1.RemediationApproval) { a.Target.Name = "two" })},
		"an answer naming another option":     {confirm: true, mode: ask, held: true, approvals: answer(func(a *k4allv1alpha1.RemediationApproval) { a.Remediation = readiness.CephWaitHealthID })},
		"with a finding that blocks, no wait": {confirm: true, mode: ask, held: true, also: []readiness.Finding{cephNotHealthy}, reason: k4allv1alpha1.ReasonClusterStepWaiting},
	} {
		t.Run(name, func(t *testing.T) {
			in := clusterStepInput(t)
			in.Spec.Drain.ConfirmDisruptions = tc.confirm
			in.Spec.Approvals = tc.approvals
			f := noRedundancy(tc.mode)
			in.Readiness = checked(nil, append(tc.also, f)...)
			status, actions := Decide(in)

			n := nodeStatus(t, status, opNode)
			if !tc.held {
				expectActions(t, actions, Action{Kind: SetTarget, Node: opNode, Release: wantedPatch})
				expectBlocked(t, status, false, "")
				if n.Reason != "" || len(n.Blockers) != 0 {
					t.Errorf("cp-0: reason %q, blockers %+v, want none", n.Reason, n.Blockers)
				}
				return
			}
			expectActions(t, actions)
			if status.Phase != k4allv1alpha1.ClusterUpgradeProgressing {
				t.Errorf("phase %s, want Progressing: a wait is no failure", status.Phase)
			}
			if tc.reason != "" {
				// Ceph's health holds it too: an answer is not all it takes.
				expectBlocked(t, status, true, tc.reason)
				if n.Reason != "" || len(n.Blockers) != 2 || !strings.Contains(status.Message, "v2.8.2: held by the cluster: ") {
					t.Errorf("cp-0: reason %q, blockers %+v, message %q", n.Reason, n.Blockers, status.Message)
				}
				return
			}
			expectBlocked(t, status, true, string(k4allv1alpha1.NodeReasonWaitingForApproval))
			const want = "v2.8.2: waits for an answer before the sync: CephNoRedundancy rook-ceph/one: pool one keeps one copy"
			if status.Message != want {
				t.Errorf("message %q, want %q", status.Message, want)
			}
			if n.Phase != k4allv1alpha1.NodeUpgradeDone || n.Reason != k4allv1alpha1.NodeReasonWaitingForApproval {
				t.Errorf("cp-0 is %s with reason %q, want Done, WaitingForApproval", n.Phase, n.Reason)
			}
			if !reflect.DeepEqual(n.Blockers, []k4allv1alpha1.Finding{f.Finding}) {
				t.Errorf("cp-0 blockers = %+v, want the finding with its option", n.Blockers)
			}
		})
	}
}

// A failure of the sync is HOLD on the node: the node is Failed and the
// upgrade with it, until k4all-upgrade goes on there. A target the node
// cannot take is HOLD with upgrade-reason TargetRejected.
func TestClusterStep_HoldAndTargetRejected(t *testing.T) {
	for name, tc := range map[string]struct {
		reason  string
		want    k4allv1alpha1.NodeUpgradeReason
		message string
	}{
		"HOLD": {want: k4allv1alpha1.NodeReasonHostHold, message: "the components did not settle in 30 minutes"},
		"TargetRejected": {reason: string(k4allv1alpha1.NodeReasonTargetRejected), want: k4allv1alpha1.NodeReasonTargetRejected,
			message: "release v2.8.2 is not in the upgrade graph or is blocked"},
	} {
		t.Run(name, func(t *testing.T) {
			in := asked(t, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostHold, k4allv1alpha1.NodeUpgradeMessageAnnotation, tc.message,
				k4allv1alpha1.NodeUpgradeReasonAnnotation, tc.reason)
			status, actions := Decide(in)

			expectActions(t, actions)
			expectPhase(t, status, k4allv1alpha1.ClusterUpgradeFailed, "cp-0: HOLD: "+tc.message)
			n := nodeStatus(t, status, opNode)
			if n.Phase != k4allv1alpha1.NodeUpgradeFailed || n.Reason != tc.want || n.Message != tc.message {
				t.Errorf("cp-0 = %s/%s %q, want Failed/%s %q", n.Phase, n.Reason, n.Message, tc.want, tc.message)
			}
			if c := condition(status, k4allv1alpha1.ConditionFailed); c == nil || c.Status != metav1.ConditionTrue || c.Reason != string(tc.want) {
				t.Errorf("Failed = %+v, want True %s", c, tc.want)
			}

			// It stays failed, with the request on the node.
			in.Previous = status
			status, actions = Decide(in)
			expectActions(t, actions)
			expectPhase(t, status, k4allv1alpha1.ClusterUpgradeFailed, "cp-0: HOLD: "+tc.message)

			// The retry annotation asks again a node that refused the
			// target; a sync that stopped goes on with resume, on the node.
			in.Retry = true
			_, actions = Decide(in)
			if tc.want == k4allv1alpha1.NodeReasonTargetRejected {
				expectActions(t, actions, Action{Kind: ClearRequest, Node: opNode})
			} else {
				expectActions(t, actions)
			}
			in.Retry = false

			// k4all-upgrade goes on (resume): the upgrade does too.
			annotate(t, &in, opNode, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostSync, k4allv1alpha1.NodeUpgradeMessageAnnotation, "",
				k4allv1alpha1.NodeUpgradeReasonAnnotation, "")
			status, actions = Decide(in)
			expectActions(t, actions)
			expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, "v2.8.2: cp-0 syncs the cluster patch (SYNC)")
			if n := nodeStatus(t, status, opNode); n.Phase != k4allv1alpha1.NodeUpgradeUpgrading || n.Reason != "" {
				t.Errorf("cp-0 = %s/%s, want Upgrading", n.Phase, n.Reason)
			}
		})
	}
}

// A held sync is superseded (R-9 for a cluster in HOLD): when the plan no
// longer asks for the cluster patch on the node, the request is taken back
// at once, and the next reconcile asks for what the plan wants now, although
// the node still says HOLD.
func TestClusterStep_AHeldSyncIsSuperseded(t *testing.T) {
	in := clusterStepInput(t)
	in.Spec.TargetRelease = olderPatch
	status, actions := Decide(in)
	expectActions(t, actions, Action{Kind: SetTarget, Node: opNode, Release: olderPatch})
	in.Previous, in.Now = status, now.Add(2*time.Minute)
	annotate(t, &in, opNode, k4allv1alpha1.NodeUpgradeTargetAnnotation, olderPatch, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostHold,
		k4allv1alpha1.NodeUpgradeMessageAnnotation, "the components did not settle")
	status, _ = Decide(in)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeFailed, "cp-0: HOLD: the components did not settle")

	// v2.8.1 is blocked now, and the admin asks for v2.8.2.
	in.Previous = status
	in.Graph = stream28(t, cp(olderPatch, imageRelease, true), cp(wantedPatch, imageRelease, false))
	in.Spec.TargetRelease = wantedPatch
	status, actions = Decide(in)
	expectActions(t, actions, Action{Kind: ClearRequest, Node: opNode})
	if status.Phase != k4allv1alpha1.ClusterUpgradeProgressing {
		t.Errorf("phase %s %q, want Progressing", status.Phase, status.Message)
	}

	in.Previous = status
	delete(in.Nodes[2].Annotations, k4allv1alpha1.NodeUpgradeTargetAnnotation)
	status, actions = Decide(in)
	expectActions(t, actions, Action{Kind: SetTarget, Node: opNode, Release: wantedPatch})
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, "v2.8.2: asked cp-0 to sync the cluster patch")

	// Until the agent's next pass the node shows the HOLD of the sync of
	// v2.8.1, with its message: that is no answer to the request for v2.8.2.
	in.Previous = status
	annotate(t, &in, opNode, k4allv1alpha1.NodeUpgradeTargetAnnotation, wantedPatch)
	for _, later := range []time.Duration{0, 30 * time.Second, 89 * time.Second} {
		in.Now = now.Add(2*time.Minute + later)
		status, actions = Decide(in)
		expectActions(t, actions)
		expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, "v2.8.2: waiting for cp-0 to start the sync of the cluster patch")
		if n := nodeStatus(t, status, opNode); n.Phase != k4allv1alpha1.NodeUpgradeUpgrading || n.Reason != "" ||
			strings.Contains(n.Message, "did not settle") {
			t.Errorf("%s after the request: cp-0 = %s/%s %q, want Upgrading and not the old sync's message", later, n.Phase, n.Reason, n.Message)
		}
		in.Previous = status
	}
	// After a pass of the agent a HOLD is the node's answer.
	in.Now = now.Add(2*time.Minute + agentPeriod)
	status, _ = Decide(in)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeFailed, "cp-0: HOLD: the components did not settle")
}

// A request that gets no answer waits, with no end by time: the message says
// that the node is not Ready, how long the request has waited, and how it is
// taken back.
func TestClusterStep_ARequestWithNoAnswerSaysHowLongAndWhy(t *testing.T) {
	const (
		waiting  = "v2.8.2: waiting for cp-0 to start the sync of the cluster patch"
		takeBack = " (emptying spec.targetRelease takes the request back)"
		nodeSays = "waiting: cluster patch v2.8.2 waits: node w-0 is not Ready"
	)
	for name, tc := range map[string]struct {
		after    time.Duration
		notReady bool
		why      string
		want     string
	}{
		"just asked":            {after: time.Minute, want: waiting},
		"three minutes":         {after: 3 * time.Minute, want: waiting + "; asked 3 minutes ago" + takeBack},
		"the node is not Ready": {after: time.Minute, notReady: true, want: waiting + "; cp-0 is not Ready"},
		"not Ready for an hour": {after: 61 * time.Minute, notReady: true,
			want: waiting + "; cp-0 is not Ready; asked 1 hour ago" + takeBack},
		"thirty days": {after: 30 * 24 * time.Hour, want: waiting + "; asked 30 days ago" + takeBack},
		"the node says it waits": {after: 10 * time.Minute, why: nodeSays,
			want: "v2.8.2: cp-0 has not started the sync of the cluster patch: " + nodeSays + "; asked 10 minutes ago" + takeBack},
	} {
		t.Run(name, func(t *testing.T) {
			in := asked(t, k4allv1alpha1.NodeUpgradeMessageAnnotation, tc.why)
			in.Now = now.Add(tc.after)
			for i := range in.Nodes {
				if in.Nodes[i].Name == opNode {
					in.Nodes[i].Ready = !tc.notReady
				}
			}
			status, actions := Decide(in)
			expectActions(t, actions)
			expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, tc.want)
			// The time the request was written stays through the wait.
			in.Previous = status
			again, _ := Decide(in)
			expectPhase(t, again, k4allv1alpha1.ClusterUpgradeProgressing, tc.want)
		})
	}
}

// A request the plan no longer makes: one that has not started, or that
// stopped, is taken back; a sync that runs finishes first.
func TestClusterStep_ARequestThePlanNoLongerMakes(t *testing.T) {
	blocked := func(t *testing.T, in *Input) {
		in.Graph = stream28(t, cp(olderPatch, imageRelease, false), cp(wantedPatch, imageRelease, true))
	}
	stop := func(_ *testing.T, in *Input) { in.Spec.TargetRelease = "" }
	for name, tc := range map[string]struct {
		change  func(t *testing.T, in *Input)
		phase   string
		clear   bool
		message string
	}{
		"stopped, not started":                {change: stop, clear: true},
		"stopped, in HOLD":                    {change: stop, phase: hostHold, clear: true},
		"stopped while the sync runs":         {change: stop, phase: hostSync, message: "stopping after cp-0 finishes the sync of v2.8.2"},
		"blocked now, not started":            {change: blocked, clear: true},
		"blocked now, while the sync runs":    {change: blocked, phase: hostSync, message: "stopping after cp-0 finishes the sync of v2.8.2"},
		"another target, while the sync runs": {change: func(_ *testing.T, in *Input) { in.Spec.TargetRelease = nodePatch }, phase: hostSync, message: "stopping after cp-0 finishes the sync of v2.8.2"},
	} {
		t.Run(name, func(t *testing.T) {
			in := asked(t, k4allv1alpha1.NodeUpgradePhaseAnnotation, tc.phase)
			tc.change(t, &in)
			status, actions := Decide(in)

			if tc.clear {
				expectActions(t, actions, Action{Kind: ClearRequest, Node: opNode})
				if n := nodeStatus(t, status, opNode); n.Phase != k4allv1alpha1.NodeUpgradeDone {
					t.Errorf("cp-0 is %s, want Done", n.Phase)
				}
				return
			}
			// No node starts a hop while the sync runs.
			expectActions(t, actions)
			expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, tc.message)
		})
	}
}

// While the graph cannot be read the request stays: that is no stop.
func TestClusterStep_AnUnreadableGraphTakesNothingBack(t *testing.T) {
	in := asked(t, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostSync)
	in.Graph, in.GraphErr = nil, errors.New("GET upgrade-graph.json: 503")
	status, actions := Decide(in)

	expectActions(t, actions)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, "v2.8.2: cp-0 syncs the cluster patch (SYNC)")
}

// A request that is gone before the step is done was removed on the node or
// by hand: the upgrade stops, as for a hop, until the retry annotation.
func TestClusterStep_ARequestRemovedStopsTheUpgrade(t *testing.T) {
	in := asked(t, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostSync, k4allv1alpha1.NodeUpgradeAskedAnnotation, Asked(wantedPatch, wantedPatch))
	delete(in.Nodes[2].Annotations, k4allv1alpha1.NodeUpgradeTargetAnnotation)
	delete(in.Nodes[2].Annotations, k4allv1alpha1.NodeUpgradePhaseAnnotation)
	want := "cp-0: upgrade-target was removed before the sync of v2.8.2 was done" + toGoOn

	for i := 0; i < 2; i++ {
		status, actions := Decide(in)
		expectActions(t, actions)
		expectPhase(t, status, k4allv1alpha1.ClusterUpgradeFailed, want)
		if n := nodeStatus(t, status, opNode); n.Phase != k4allv1alpha1.NodeUpgradeFailed || n.Reason != k4allv1alpha1.NodeReasonAbandoned {
			t.Errorf("cp-0 = %s/%s, want Failed/Abandoned", n.Phase, n.Reason)
		}
		in.Previous = status
	}

	in.Retry = true
	status, actions := Decide(in)
	expectActions(t, actions, Action{Kind: ForgetAsked, Node: opNode}, Action{Kind: SetTarget, Node: opNode, Release: wantedPatch})
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, "v2.8.2: asked cp-0 to sync the cluster patch")
}

// A lost status write after the step was done does not read as a removed
// request: the manifest says the step is done.
func TestClusterStep_ALostStatusWriteAfterDoneIsSucceeded(t *testing.T) {
	in := asked(t, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostSync)
	delete(in.Nodes[2].Annotations, k4allv1alpha1.NodeUpgradeTargetAnnotation)
	delete(in.Nodes[2].Annotations, k4allv1alpha1.NodeUpgradePhaseAnnotation)
	in.ManifestRelease = wantedPatch
	status, actions := Decide(in)

	expectActions(t, actions)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeSucceeded, "")
	if n := nodeStatus(t, status, opNode); n.Phase != k4allv1alpha1.NodeUpgradeDone || n.CompletedAt == nil {
		t.Errorf("cp-0 = %s, completed %v; want Done with its completedAt", n.Phase, n.CompletedAt)
	}
}

// A CNI switch and a network rollout in work hold the next node of a hop
// too: the node is not cordoned.
func TestDecide_ACNISwitchAndANetworkRolloutHoldAHop(t *testing.T) {
	in := Input{Spec: target(firstHop), Nodes: threeNodes("v2.5.0"), Graph: graph(t), Now: now}
	annotate(t, &in, "w-0", k4allv1alpha1.NodeCNISwitchAnnotation, "x")
	status, actions := Decide(in)
	expectActions(t, actions)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, "v2.6.0: a CNI switch is in work (node w-0)")

	// An empty value is no mark.
	annotate(t, &in, "w-0", k4allv1alpha1.NodeCNISwitchAnnotation, "")
	_, actions = Decide(in)
	expectActions(t, actions, Action{Kind: Cordon, Node: opNode})

	in.NetworkBusy = "the ClusterNetwork storage waits for its change to be confirmed (confirmation Waiting): an upgrade waits until the network change is over"
	status, actions = Decide(in)
	expectActions(t, actions)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, "v2.6.0: "+in.NetworkBusy)
	if n := nodeStatus(t, status, opNode); n.Phase != k4allv1alpha1.NodeUpgradePending || n.Message != in.NetworkBusy {
		t.Errorf("cp-0 = %s %q, want Pending with the wait", n.Phase, n.Message)
	}
}

// A node in flight for a hop goes on while the network changes: only the
// start of the next node waits.
func TestDecide_ANodeInFlightIsNotHeldByTheNetwork(t *testing.T) {
	in := upgrading(t, "v2.5.0", k4allv1alpha1.NodeUpgradePhaseAnnotation, "STAGE")
	// Also not when the network says of that very node that its rollout
	// passed it by: a node that reboots in its own hop is not Ready.
	in.NetworkBusy = NetworkBusy([]NetworkObject{{Kind: "NetworkBridge", Name: "br-vm", Phase: k4allv1alpha1.NetworkPhasePending,
		Nodes: []NetworkObjectNode{{Name: "w-0", Phase: k4allv1alpha1.NetworkPhaseReady},
			{Name: opNode, Phase: k4allv1alpha1.NetworkPhasePending, Reason: k4allv1alpha1.NetworkReasonNotReady}}}})
	if !strings.Contains(in.NetworkBusy, "passed by cp-0") {
		t.Fatalf("NetworkBusy = %q, want cp-0 passed by", in.NetworkBusy)
	}
	annotate(t, &in, "w-0", k4allv1alpha1.NodeCNISwitchAnnotation, "x")
	status, _ := Decide(in)
	if n := nodeStatus(t, status, opNode); n.Phase != k4allv1alpha1.NodeUpgradeUpgrading {
		t.Errorf("cp-0 = %s, want Upgrading", n.Phase)
	}
	if strings.Contains(status.Message, "CNI switch") || strings.Contains(status.Message, "NetworkBridge") {
		t.Errorf("message %q: a node in flight waits for neither", status.Message)
	}
}

// What the other rollouts take as busy (k4all#300, "One large thing at a
// time", the other direction): the request of a cluster step, and the phase
// SYNC or HOLD, on any Node.
func TestSyncInWork(t *testing.T) {
	for name, tc := range map[string]struct {
		node string
		kv   []string
		want string
	}{
		"nothing": {},
		"the request of a cluster step": {node: opNode, kv: []string{k4allv1alpha1.NodeUpgradeTargetAnnotation, wantedPatch},
			want: "node cp-0 is asked for the cluster patch v2.8.2"},
		"a sync runs": {node: opNode, kv: []string{k4allv1alpha1.NodeUpgradePhaseAnnotation, hostSync},
			want: "node cp-0 syncs a release manifest (SYNC)"},
		"a sync runs on another control plane": {node: "cp-1", kv: []string{k4allv1alpha1.NodeUpgradePhaseAnnotation, hostSync},
			want: "node cp-1 syncs a release manifest (SYNC)"},
		"a sync stopped": {node: opNode, kv: []string{k4allv1alpha1.NodeUpgradePhaseAnnotation, hostHold},
			want: "node cp-0 is in HOLD: " + holdWayOut},
		"a hop's target, on a cordoned node, is no cluster step": {node: "w-0", kv: []string{k4allv1alpha1.NodeUpgradeTargetAnnotation, nodePatch,
			k4allv1alpha1.NodeUpgradeCordonedAnnotation, k4allv1alpha1.NodeCordonedByOperator}},
		"another phase of a hop is the hop's": {node: "w-0", kv: []string{k4allv1alpha1.NodeUpgradePhaseAnnotation, "STAGE"}},
		"ABANDONED is no work":                {node: "w-0", kv: []string{k4allv1alpha1.NodeUpgradePhaseAnnotation, hostAbandoned}},
	} {
		t.Run(name, func(t *testing.T) {
			in := Input{Nodes: threeNodes(imageRelease)}
			if tc.node != "" {
				annotate(t, &in, tc.node, tc.kv...)
			}
			if got := SyncInWork(in.Nodes); got != tc.want {
				t.Errorf("SyncInWork = %q, want %q", got, tc.want)
			}
		})
	}
}

// The readiness check for a cluster patch alone is about the cluster only,
// with no hop; the check before the request is live, as the one before a
// cordon.
func TestPlanReadiness_AClusterPatchAlone(t *testing.T) {
	p := PlanReadiness(clusterStepInput(t))
	if p.Release != wantedPatch || p.Hops != 0 || !p.ClusterOnly || p.Sync != opNode || p.Next != "" || len(p.Done) != 0 {
		t.Errorf("plan = %+v; want v2.8.2, 0 hops, cluster only, the request due on cp-0, no cordon", p)
	}

	// Held: no request is due, and the check stays about the cluster.
	in := clusterStepInput(t)
	in.NetworkBusy = "busy"
	if p = PlanReadiness(in); p.Sync != "" || !p.ClusterOnly {
		t.Errorf("plan = %+v; want no request due, cluster only", p)
	}

	// No target: the newest release available is a cluster patch of the
	// nodes' release.
	in = clusterStepInput(t)
	in.Spec.TargetRelease = ""
	in.Graph = stream28(t, cp(olderPatch, imageRelease, false), cp(wantedPatch, imageRelease, false))
	in.Graph.Releases = in.Graph.Releases[:2]
	if p = PlanReadiness(in); p.Release != wantedPatch || p.Hops != 0 || !p.ClusterOnly || p.Sync != "" {
		t.Errorf("plan = %+v; want v2.8.2, 0 hops, cluster only", p)
	}

	// A path with a hop before the cluster step: the nodes are checked.
	in = clusterStepInput(t)
	in.Spec.TargetRelease = newestPatch
	if p = PlanReadiness(in); p.Hops != 1 || p.ClusterOnly || p.Sync != "" || p.Next != opNode {
		t.Errorf("plan = %+v; want 1 hop, the nodes checked, the cordon of cp-0 next", p)
	}

	// A hop alone.
	in = clusterStepInput(t)
	in.Spec.TargetRelease = nodePatch
	if p = PlanReadiness(in); p.ClusterOnly || p.Sync != "" {
		t.Errorf("plan = %+v; want the nodes checked", p)
	}
}

// reverting is a NetworkBridge whose change nobody confirmed and is being
// undone, with its nodes waiting for the upgrade: the state in which an
// upgrade and the network would wait for each other.
func reverting() []NetworkObject {
	wait := func(name string) NetworkObjectNode {
		return NetworkObjectNode{Name: name, Phase: k4allv1alpha1.NetworkPhasePending, Reason: k4allv1alpha1.NetworkReasonNodesBusy}
	}
	return []NetworkObject{{Kind: "NetworkBridge", Name: "br-vm", Phase: k4allv1alpha1.NetworkPhasePending, Confirmation: "Reverting",
		Nodes: []NetworkObjectNode{wait("cp-0"), wait("cp-1"), wait("w-0")}}}
}

// An upgrade that a network change holds, with no node in its hop, says so
// in the condition WaitingForNetwork: the network rollout waits while an
// upgrade is Progressing or Paused, and with both waits neither would move,
// nor could the undoing of a change that nobody confirmed run. A node in its
// hop, or asked for a sync, keeps the network off by its own annotations,
// and the condition is not set.
func TestDecide_AnUpgradeHeldByTheNetworkSaysItWaitsForIt(t *testing.T) {
	busy := NetworkBusy(reverting())
	if !strings.Contains(busy, "the NetworkBridge br-vm") || !strings.Contains(busy, "Reverting") {
		t.Fatalf("NetworkBusy = %q, want the bridge that is undone", busy)
	}
	hop := func() Input {
		return Input{Spec: target(firstHop), Nodes: threeNodes("v2.5.0"), Graph: graph(t), Now: now}
	}
	for name, tc := range map[string]struct {
		in    func() Input
		quiet bool // no network change
		phase k4allv1alpha1.ClusterUpgradePhase
		waits bool
	}{
		"a hop that has not started": {in: hop, phase: k4allv1alpha1.ClusterUpgradeProgressing, waits: true},
		"between two nodes of a hop": {in: func() Input {
			in := hop()
			in.Nodes[2].Annotations[k4allv1alpha1.NodeReleaseAnnotation] = firstHop
			return in
		}, phase: k4allv1alpha1.ClusterUpgradeProgressing, waits: true},
		"a paused upgrade": {in: func() Input {
			in := hop()
			in.Spec.Paused = true
			return in
		}, phase: k4allv1alpha1.ClusterUpgradePaused, waits: true},
		"the cluster step, before the sync node is asked": {in: func() Input { return clusterStepInput(t) },
			phase: k4allv1alpha1.ClusterUpgradeProgressing, waits: true},
		"no network change":                    {in: hop, quiet: true, phase: k4allv1alpha1.ClusterUpgradeProgressing},
		"a node in its hop":                    {in: func() Input { return upgrading(t, "v2.5.0") }, phase: k4allv1alpha1.ClusterUpgradeProgressing},
		"the sync node is asked for the patch": {in: func() Input { return asked(t) }, phase: k4allv1alpha1.ClusterUpgradeProgressing},
		"no upgrade is asked for":              {in: func() Input { in := hop(); in.Spec.TargetRelease = ""; return in }, phase: k4allv1alpha1.ClusterUpgradeIdle},
		"the upgrade is over, the target is run": {in: func() Input { in := hop(); in.Nodes = threeNodes(firstHop); return in },
			phase: k4allv1alpha1.ClusterUpgradeSucceeded},
	} {
		t.Run(name, func(t *testing.T) {
			in := tc.in()
			if !tc.quiet {
				in.NetworkBusy = busy
			}
			status, actions := Decide(in)
			if status.Phase != tc.phase {
				t.Fatalf("phase %s %q, want %s", status.Phase, status.Message, tc.phase)
			}
			if got := WaitsForNetwork(status); got != tc.waits {
				t.Errorf("WaitsForNetwork = %v, want %v (%s %q)", got, tc.waits, status.Phase, status.Message)
			}
			c := meta.FindStatusCondition(status.Conditions, k4allv1alpha1.ConditionWaitingForNetwork)
			if c == nil {
				t.Fatal("no condition WaitingForNetwork: it is always written, True or False")
			}
			if tc.waits {
				for _, a := range actions {
					if a.Kind == Cordon || a.Kind == SetTarget {
						t.Errorf("action %+v while the network holds the upgrade", a)
					}
				}
				if c.Reason != k4allv1alpha1.ReasonNetworkChangeInWork || c.Message != busy {
					t.Errorf("condition %s %q, want NetworkChangeInWork with the network's message", c.Reason, c.Message)
				}
			} else if c.Reason == "" || c.Message != "" {
				t.Errorf("condition False with reason %q and message %q, want the phase and no message", c.Reason, c.Message)
			}
		})
	}
}

// While the operator holds components of the release (a CNI half removed,
// two CNIs present: the ReleaseManifest is Ready False, ComponentsHeld), the
// cluster step waits with the operator's message. It is not started, and a
// sync whose node answered is not done: the release is not settled.
func TestClusterStep_WaitsWhileTheOperatorHoldsComponents(t *testing.T) {
	const held = "cilium, calico: left as they are (see the condition CNISwitch)"
	const note = "the operator holds components, the release is not settled: " + held

	in := clusterStepInput(t)
	in.ManifestHeld = held
	status, actions := Decide(in)
	expectActions(t, actions)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, "v2.8.2: "+note)
	if c := meta.FindStatusCondition(status.Conditions, k4allv1alpha1.ConditionBlocked); c == nil || c.Status != metav1.ConditionTrue ||
		c.Reason != k4allv1alpha1.ReasonClusterStepWaiting {
		t.Errorf("Blocked = %+v, want True with reason ClusterStepWaiting", c)
	}

	// The node answered and the manifest is at the cluster patch: still not
	// done, and the request stays on the node.
	in = asked(t, k4allv1alpha1.NodeUpgradeDoneAnnotation, wantedPatch)
	in.ManifestRelease, in.ManifestHeld = wantedPatch, held
	status, actions = Decide(in)
	expectActions(t, actions)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, "v2.8.2: cp-0 answered upgrade-done; "+note)
	if n := nodeStatus(t, status, opNode); n.Phase != k4allv1alpha1.NodeUpgradeUpgrading || n.CompletedAt != nil || n.Message != note {
		t.Errorf("cp-0 = %s %q, completed %v; want Upgrading with the operator's message", n.Phase, n.Message, n.CompletedAt)
	}
	if want := []string{"v2.8.2* patch InProgress"}; !reflect.DeepEqual(pathOf(status), want) || status.CurrentHop != wantedPatch {
		t.Errorf("path = %v, currentHop %q; want the cluster step in progress", pathOf(status), status.CurrentHop)
	}

	// Nothing is held any more: done.
	in.Previous, in.ManifestHeld = status, ""
	status, actions = Decide(in)
	expectActions(t, actions, Action{Kind: ClearRequest, Node: opNode})
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, "v2.8.2: synced; taking the request off cp-0")

	// A hop does not wait for it: k4all-upgrade checks the components on
	// the node, where the hop syncs them.
	hop := Input{Spec: target(firstHop), Nodes: threeNodes("v2.5.0"), Graph: graph(t), Now: now, ManifestHeld: held}
	_, actions = Decide(hop)
	expectActions(t, actions, Action{Kind: Cordon, Node: opNode})
}

// A cluster patch whose version is a prerelease is synced when the
// ClusterUpgrade names it: the sync node is asked for exactly that version,
// and upgrade-done with that version is the answer.
func TestClusterStep_APrereleaseNamedByTheUpgrade(t *testing.T) {
	const rc = "v2.8.2-rc.1"
	in := Input{Spec: target(rc), Nodes: threeNodes(imageRelease), ManifestRelease: imageRelease, Now: now,
		Graph: stream28(t, cp("v2.8.1", imageRelease, false), cp(rc, imageRelease, false))}
	status, actions := Decide(in)
	expectActions(t, actions, Action{Kind: SetTarget, Node: opNode, Release: rc})
	if want := []string{rc + "* patch InProgress"}; !reflect.DeepEqual(pathOf(status), want) {
		t.Errorf("path = %v, want %v", pathOf(status), want)
	}

	in.Previous = status
	annotate(t, &in, opNode, k4allv1alpha1.NodeUpgradeTargetAnnotation, rc, k4allv1alpha1.NodeUpgradeDoneAnnotation, rc)
	in.ManifestRelease = rc
	status, actions = Decide(in)
	expectActions(t, actions, Action{Kind: ClearRequest, Node: opNode})

	in.Previous = status
	delete(in.Nodes[2].Annotations, k4allv1alpha1.NodeUpgradeTargetAnnotation)
	delete(in.Nodes[2].Annotations, k4allv1alpha1.NodeUpgradeDoneAnnotation)
	status, actions = Decide(in)
	expectActions(t, actions)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeSucceeded, "")
	if status.CurrentRelease != rc || len(status.AvailableReleases) == 0 || status.AvailableReleases[0].Version != nodePatch {
		t.Errorf("currentRelease %q, available %v; want the prerelease, and no older cluster patch offered", status.CurrentRelease,
			available(status))
	}
}

// The cluster step is done once: its completedAt, and the sync node's, are
// the time it was done, and later reconciles do not move them.
func TestClusterStep_CompletedAtStaysWhereItWasDone(t *testing.T) {
	in := asked(t, k4allv1alpha1.NodeUpgradeDoneAnnotation, wantedPatch)
	in.ManifestRelease = wantedPatch
	done := in.Now
	status, actions := Decide(in)
	expectActions(t, actions, Action{Kind: ClearRequest, Node: opNode})

	in.Previous = status
	delete(in.Nodes[2].Annotations, k4allv1alpha1.NodeUpgradeTargetAnnotation)
	delete(in.Nodes[2].Annotations, k4allv1alpha1.NodeUpgradeDoneAnnotation)
	for _, later := range []time.Duration{time.Minute, time.Hour, 48 * time.Hour} {
		in.Now = done.Add(later)
		status, actions = Decide(in)
		expectActions(t, actions)
		expectPhase(t, status, k4allv1alpha1.ClusterUpgradeSucceeded, "")
		if len(status.Path) != 1 || status.Path[0].CompletedAt == nil || status.Path[0].StartedAt == nil {
			t.Fatalf("after %s: path %+v, want the cluster step with its times", later, status.Path)
		}
		// Done in the reconcile after the request left the node, at most.
		if at := status.Path[0].CompletedAt.Time; at.After(done.Add(time.Minute)) {
			t.Errorf("after %s: the cluster step's completedAt is %s, want it where the step was done (%s)", later, at, done)
		}
		if at := status.Path[0].StartedAt.Time; !at.Equal(now) {
			t.Errorf("after %s: the cluster step's startedAt is %s, want %s", later, at, now)
		}
		if n := nodeStatus(t, status, opNode); n.CompletedAt == nil || !n.CompletedAt.Time.Equal(done) {
			t.Errorf("after %s: cp-0 completedAt %v, want %s", later, n.CompletedAt, done)
		}
		in.Previous = status
	}

	// The same for a cluster patch the cluster already runs when it is
	// asked for: done at the first reconcile, and it stays there.
	at := Input{Spec: target(wantedPatch), Nodes: threeNodes(imageRelease), ManifestRelease: wantedPatch, Graph: graph28(t), Now: now}
	first, _ := Decide(at)
	at.Previous, at.Now = first, now.Add(time.Hour)
	second, _ := Decide(at)
	if len(first.Path) != 1 || len(second.Path) != 1 || first.Path[0].CompletedAt == nil ||
		!first.Path[0].CompletedAt.Equal(second.Path[0].CompletedAt) {
		t.Errorf("path %+v, then %+v: completedAt moved", first.Path, second.Path)
	}
}

// A hop that waits on the node (the components the operator holds, a network
// change: k4all-upgrade's "waiting:") says why in the status. The node is
// cordoned and drained by then, and its phase alone says PREFLIGHT.
func TestDecide_AHopThatWaitsOnTheNodeSaysWhy(t *testing.T) {
	const why = "waiting: the operator holds components of the release (ComponentsHeld)"
	in := upgrading(t, "v2.5.0", k4allv1alpha1.NodeUpgradePhaseAnnotation, hostPreflight, k4allv1alpha1.NodeUpgradeMessageAnnotation, why)
	status, _ := Decide(in)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, "v2.6.0: cp-0 is upgrading PREFLIGHT: "+why)
	if n := status.Nodes[0]; n.Phase != k4allv1alpha1.NodeUpgradeUpgrading || n.Message != why || n.Reason != "" {
		t.Errorf("cp-0 = %s/%s %q, want Upgrading with the node's message", n.Phase, n.Reason, n.Message)
	}

	in = upgrading(t, "v2.5.0", k4allv1alpha1.NodeUpgradePhaseAnnotation, hostPreflight)
	status, _ = Decide(in)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, "v2.6.0: cp-0 is upgrading PREFLIGHT")
}

// k4all-upgrade gives a held sync up (clear-hold --abandon): it removes the
// request from its Node and says ABANDONED. The step then ends as abandoned,
// also when the manifest names the cluster patch already (the apply was made
// and components failed: the step is not done). The operator does not write
// the request again by itself; the retry annotation does. And the answer to
// that new request, which the node gives at once when the cluster runs the
// cluster patch, does not end the step while a component failed.
func TestClusterStep_ASyncAbandonedOnTheNode(t *testing.T) {
	const (
		onHold = "cluster patch v2.8.2: the components did not settle: metallb failed"
		gaveUp = "the sync of cluster patch v2.8.2 abandoned with clear-hold; it was on hold: " + onHold
		failed = "ComponentsFailed: one or more components failed to reconcile"
	)
	for name, manifest := range map[string]string{"before the apply": imageRelease, "after the apply": wantedPatch} {
		t.Run(name, func(t *testing.T) {
			in := asked(t, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostHold, k4allv1alpha1.NodeUpgradeMessageAnnotation, onHold)
			in.ManifestRelease, in.ManifestUnsettled = manifest, failed
			held, _ := Decide(in)
			expectPhase(t, held, k4allv1alpha1.ClusterUpgradeFailed, "cp-0: HOLD: "+onHold)

			in.Previous = held
			delete(in.Nodes[2].Annotations, k4allv1alpha1.NodeUpgradeTargetAnnotation)
			annotate(t, &in, opNode, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostAbandoned, k4allv1alpha1.NodeUpgradeMessageAnnotation, gaveUp)
			for i := 0; i < 3; i++ {
				status, actions := Decide(in)
				expectActions(t, actions)
				expectPhase(t, status, k4allv1alpha1.ClusterUpgradeFailed, "cp-0: "+gaveUp+toGoOn)
				if n := nodeStatus(t, status, opNode); n.Phase != k4allv1alpha1.NodeUpgradeFailed || n.Reason != k4allv1alpha1.NodeReasonAbandoned {
					t.Errorf("pass %d: cp-0 = %s/%s, want Failed/Abandoned", i, n.Phase, n.Reason)
				}
				if c := condition(status, k4allv1alpha1.ConditionFailed); c == nil || c.Status != metav1.ConditionTrue ||
					c.Reason != string(k4allv1alpha1.NodeReasonAbandoned) {
					t.Errorf("pass %d: Failed = %+v, want True Abandoned", i, c)
				}
				if got := pathOf(status); !reflect.DeepEqual(got, []string{"v2.8.2* patch InProgress"}) {
					t.Errorf("pass %d: path = %v, want the cluster step not done", i, got)
				}
				in.Previous = status
			}

			// A person asks again.
			in.Retry = true
			status, actions := Decide(in)
			expectActions(t, actions, Action{Kind: SetTarget, Node: opNode, Release: wantedPatch})
			expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, "v2.8.2: asked cp-0 to sync the cluster patch")
			in.Retry, in.Previous = false, status
			annotate(t, &in, opNode, k4allv1alpha1.NodeUpgradeTargetAnnotation, wantedPatch)
			if manifest != wantedPatch {
				return
			}

			// The cluster runs the cluster patch: the node answers at once,
			// and does not look at the components.
			annotate(t, &in, opNode, k4allv1alpha1.NodeUpgradeDoneAnnotation, wantedPatch)
			in.Now = in.Now.Add(time.Minute)
			status, actions = Decide(in)
			expectActions(t, actions)
			expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing,
				"v2.8.2: cp-0 answered upgrade-done; the release is not settled: "+failed+unsettledWayOut)
			in.Previous, in.ManifestUnsettled = status, ""
			_, actions = Decide(in)
			expectActions(t, actions, Action{Kind: ClearRequest, Node: opNode})
		})
	}
}

// The two annotations of an abandon are two writes on the node, and a tool
// may stop between them, in either order (v2.7.8 removes the request first;
// later tools say ABANDONED first). The step is never Succeeded on the way,
// and nothing is written on the node.
func TestClusterStep_AnAbandonSeenHalfWay(t *testing.T) {
	const (
		onHold  = "cluster patch v2.8.2: the components did not settle: metallb failed"
		gaveUp  = "the sync of cluster patch v2.8.2 abandoned with clear-hold; it was on hold: " + onHold
		removed = "cp-0: upgrade-target was removed before the sync of v2.8.2 was done"
	)
	for name, manifest := range map[string]string{"before the apply": imageRelease, "after the apply": wantedPatch} {
		held := func(t *testing.T) Input {
			t.Helper()
			in := asked(t, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostHold, k4allv1alpha1.NodeUpgradeMessageAnnotation, onHold)
			in.ManifestRelease = manifest
			status, _ := Decide(in)
			expectPhase(t, status, k4allv1alpha1.ClusterUpgradeFailed, "cp-0: HOLD: "+onHold)
			in.Previous = status
			return in
		}
		abandoned := func(t *testing.T, in Input, want string) k4allv1alpha1.ClusterUpgradeStatus {
			t.Helper()
			status, actions := Decide(in)
			expectActions(t, actions)
			expectPhase(t, status, k4allv1alpha1.ClusterUpgradeFailed, want+toGoOn)
			if n := nodeStatus(t, status, opNode); n.Phase != k4allv1alpha1.NodeUpgradeFailed || n.Reason != k4allv1alpha1.NodeReasonAbandoned {
				t.Errorf("cp-0 = %s/%s, want Failed/Abandoned", n.Phase, n.Reason)
			}
			return status
		}
		t.Run(name+", the request removed first", func(t *testing.T) {
			in := held(t)
			delete(in.Nodes[2].Annotations, k4allv1alpha1.NodeUpgradeTargetAnnotation)
			// The node still says HOLD: not done, at once and at the next
			// pass.
			in.Previous = abandoned(t, in, removed)
			in.Previous = abandoned(t, in, removed)
			annotate(t, &in, opNode, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostAbandoned, k4allv1alpha1.NodeUpgradeMessageAnnotation, gaveUp)
			in.Previous = abandoned(t, in, "cp-0: "+gaveUp)
			abandoned(t, in, "cp-0: "+gaveUp)
		})
		t.Run(name+", ABANDONED first", func(t *testing.T) {
			in := held(t)
			annotate(t, &in, opNode, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostAbandoned, k4allv1alpha1.NodeUpgradeMessageAnnotation, gaveUp)
			// The request is still on the node: the operator waits for its
			// removal, with the node's words, and writes nothing.
			for i := 0; i < 2; i++ {
				status, actions := Decide(in)
				expectActions(t, actions)
				expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing,
					"v2.8.2: cp-0 has not started the sync of the cluster patch: "+gaveUp)
				if n := nodeStatus(t, status, opNode); n.Phase != k4allv1alpha1.NodeUpgradeUpgrading {
					t.Errorf("cp-0 = %s/%s, want Upgrading: its request is on the node", n.Phase, n.Reason)
				}
				in.Previous = status
			}
			delete(in.Nodes[2].Annotations, k4allv1alpha1.NodeUpgradeTargetAnnotation)
			in.Previous = abandoned(t, in, "cp-0: "+gaveUp)
			abandoned(t, in, "cp-0: "+gaveUp)
		})
	}
}

// ABANDONED that an earlier hop left on the sync node is no abandon of a
// sync that was done: the last status has the step done.
func TestClusterStep_AnOldAbandonedHopDoesNotUndoASyncThatWasDone(t *testing.T) {
	in := asked(t, k4allv1alpha1.NodeUpgradeDoneAnnotation, wantedPatch)
	in.ManifestRelease = wantedPatch
	status, actions := Decide(in)
	expectActions(t, actions, Action{Kind: ClearRequest, Node: opNode})

	in.Previous = status
	delete(in.Nodes[2].Annotations, k4allv1alpha1.NodeUpgradeTargetAnnotation)
	delete(in.Nodes[2].Annotations, k4allv1alpha1.NodeUpgradeDoneAnnotation)
	annotate(t, &in, opNode, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostAbandoned,
		k4allv1alpha1.NodeUpgradeMessageAnnotation, "the hop to v2.8.0 was abandoned")
	status, actions = Decide(in)
	expectActions(t, actions)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeSucceeded, "")
}

// unsettledWayOut is what the message of a step that waits for a component
// adds.
const unsettledWayOut = " (repair the component or set it Unmanaged; emptying spec.targetRelease takes the request back)"

// A step that waits, after the node's answer, for a component that failed
// says so in the condition Blocked, and follows the spec meanwhile: a target
// that is emptied or changed takes the request back, as for a sync that has
// not started. A pause does not.
func TestClusterStep_AnUnsettledAnswerFollowsTheSpec(t *testing.T) {
	const failed = "ComponentsFailed: one or more components failed to reconcile (failed: metallb)"
	waiting := func(t *testing.T) Input {
		t.Helper()
		in := asked(t, k4allv1alpha1.NodeUpgradeDoneAnnotation, wantedPatch)
		in.ManifestRelease, in.ManifestUnsettled = wantedPatch, failed
		status, actions := Decide(in)
		expectActions(t, actions)
		want := "v2.8.2: cp-0 answered upgrade-done; the release is not settled: " + failed + unsettledWayOut
		expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, want)
		if c := condition(status, k4allv1alpha1.ConditionBlocked); c == nil || c.Status != metav1.ConditionTrue ||
			c.Reason != k4allv1alpha1.ReasonClusterStepWaiting || c.Message != want {
			t.Errorf("Blocked = %+v, want True %s with the message", c, k4allv1alpha1.ReasonClusterStepWaiting)
		}
		in.Previous = status
		return in
	}
	t.Run("the target emptied", func(t *testing.T) {
		in := waiting(t)
		in.Spec.TargetRelease = ""
		status, actions := Decide(in)
		expectActions(t, actions, Action{Kind: ClearRequest, Node: opNode})
		if status.Phase != k4allv1alpha1.ClusterUpgradeIdle {
			t.Errorf("phase %s %q, want Idle", status.Phase, status.Message)
		}
	})
	t.Run("another target", func(t *testing.T) {
		in := waiting(t)
		in.Spec.TargetRelease = nodePatch
		status, actions := Decide(in)
		expectActions(t, actions, Action{Kind: ClearRequest, Node: opNode})
		if status.Phase != k4allv1alpha1.ClusterUpgradeProgressing {
			t.Errorf("phase %s %q, want Progressing towards v2.8.3", status.Phase, status.Message)
		}
	})
	t.Run("paused", func(t *testing.T) {
		in := waiting(t)
		in.Spec.Paused = true
		_, actions := Decide(in)
		expectActions(t, actions)
	})
	t.Run("settled", func(t *testing.T) {
		in := waiting(t)
		in.ManifestUnsettled = ""
		status, actions := Decide(in)
		expectActions(t, actions, Action{Kind: ClearRequest, Node: opNode})
		expectBlocked(t, status, false, "")
	})
}

// A held sync whose request was taken back (the target emptied) and that is
// asked for again is not Succeeded at once on the manifest it left: the
// release is not settled, the step never was done and the node still says
// HOLD, so the node is asked. With nothing unsettled, or with no node that
// says so, the manifest is enough, as before; and a step the last status has
// done stays done when a component fails later.
func TestClusterStep_AStepThatNeverSettledIsAskedAgain(t *testing.T) {
	const failed = "ComponentsFailed: one or more components failed to reconcile (failed: metallb)"
	in := asked(t, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostHold, k4allv1alpha1.NodeUpgradeMessageAnnotation, "cluster patch v2.8.2: metallb failed")
	in.ManifestRelease, in.ManifestUnsettled = wantedPatch, failed
	held, _ := Decide(in)
	if held.Phase != k4allv1alpha1.ClusterUpgradeFailed {
		t.Fatalf("phase %s %q, want Failed: the sync is on hold", held.Phase, held.Message)
	}
	in.Previous, in.Spec.TargetRelease = held, ""
	idle, actions := Decide(in)
	expectActions(t, actions, Action{Kind: ClearRequest, Node: opNode})
	delete(in.Nodes[2].Annotations, k4allv1alpha1.NodeUpgradeTargetAnnotation)
	in.Previous = idle
	idle, actions = Decide(in)
	expectActions(t, actions)
	if idle.Phase != k4allv1alpha1.ClusterUpgradeIdle {
		t.Fatalf("phase %s %q, want Idle", idle.Phase, idle.Message)
	}

	in.Previous, in.Spec.TargetRelease = idle, wantedPatch
	status, actions := Decide(in)
	expectActions(t, actions, Action{Kind: SetTarget, Node: opNode, Release: wantedPatch})
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeProgressing, "v2.8.2: asked cp-0 to sync the cluster patch")
	if got := pathOf(status); !reflect.DeepEqual(got, []string{"v2.8.2* patch InProgress"}) {
		t.Errorf("path = %v, want the cluster step in progress", got)
	}

	t.Run("nothing unsettled", func(t *testing.T) {
		in := in
		in.ManifestUnsettled = ""
		status, actions := Decide(in)
		expectActions(t, actions)
		expectPhase(t, status, k4allv1alpha1.ClusterUpgradeSucceeded, "")
	})
	t.Run("no node says that its upgrade stopped", func(t *testing.T) {
		in := in
		in.Nodes = threeNodes(imageRelease)
		status, actions := Decide(in)
		expectActions(t, actions)
		expectPhase(t, status, k4allv1alpha1.ClusterUpgradeSucceeded, "")
	})
	t.Run("the sync was abandoned on the node", func(t *testing.T) {
		in := in
		in.Nodes = threeNodes(imageRelease)
		annotate(t, &in, opNode, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostAbandoned)
		_, actions := Decide(in)
		expectActions(t, actions, Action{Kind: SetTarget, Node: opNode, Release: wantedPatch})
	})
	t.Run("a component fails after the step was done", func(t *testing.T) {
		done := Input{Spec: target(wantedPatch), Nodes: threeNodes(imageRelease), ManifestRelease: wantedPatch, Graph: graph28(t), Now: now}
		annotate(t, &done, opNode, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostHold)
		done.Previous, _ = Decide(done)
		done.ManifestUnsettled = failed
		status, actions := Decide(done)
		expectActions(t, actions)
		expectPhase(t, status, k4allv1alpha1.ClusterUpgradeSucceeded, "")
	})
}

// The abandon of a sync is read for the step the last status had open, and
// for no other: a held sync of v2.8.1 whose request is gone says nothing of
// v2.8.2, which the cluster runs.
func TestClusterStep_AnAbandonIsOfTheStepThatWasOpen(t *testing.T) {
	in := clusterStepInput(t)
	in.Spec.TargetRelease = olderPatch
	status, _ := Decide(in)
	in.Previous, in.Now = status, now.Add(2*time.Minute)
	annotate(t, &in, opNode, k4allv1alpha1.NodeUpgradeTargetAnnotation, olderPatch, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostHold)
	held, _ := Decide(in)
	if held.Phase != k4allv1alpha1.ClusterUpgradeFailed || held.CurrentHop != olderPatch {
		t.Fatalf("phase %s, currentHop %q; want the sync of v2.8.1 on hold", held.Phase, held.CurrentHop)
	}
	in.Previous, in.Spec.TargetRelease, in.ManifestRelease = held, wantedPatch, wantedPatch
	delete(in.Nodes[2].Annotations, k4allv1alpha1.NodeUpgradeTargetAnnotation)
	status, actions := Decide(in)
	expectActions(t, actions)
	expectPhase(t, status, k4allv1alpha1.ClusterUpgradeSucceeded, "")
}

// The reasons of the release controller's Ready condition that keep an
// answer from ending the step.
func TestManifestUnsettled(t *testing.T) {
	for reason, want := range map[string]bool{
		"ComponentsFailed": true, "ComponentsUpgrading": true, "ComponentsUninstalling": true,
		"UninstallRefused": false, "AllComponentsReconciled": false, ManifestHeldReason: false, "UpgradeInProgress": false, "": false,
	} {
		if got := ManifestUnsettled(reason); got != want {
			t.Errorf("ManifestUnsettled(%q) = %v, want %v", reason, got, want)
		}
	}
}

// A sync that was abandoned on the node, and then every node hopped past the
// cluster patch on its own: the target was passed, and that wins. The step
// that never came to its end stays in the path, with nothing in progress.
func TestClusterStep_APassedTargetWinsOverAnAbandonedSync(t *testing.T) {
	in := asked(t, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostHold, k4allv1alpha1.NodeUpgradeMessageAnnotation, "cluster patch v2.8.2: metallb failed")
	in.ManifestRelease = wantedPatch
	held, _ := Decide(in)
	in.Previous = held
	delete(in.Nodes[2].Annotations, k4allv1alpha1.NodeUpgradeTargetAnnotation)
	annotate(t, &in, opNode, k4allv1alpha1.NodeUpgradePhaseAnnotation, hostAbandoned)
	abandoned, _ := Decide(in)
	if abandoned.Phase != k4allv1alpha1.ClusterUpgradeFailed {
		t.Fatalf("phase %s %q, want Failed: the sync was abandoned", abandoned.Phase, abandoned.Message)
	}

	in.Previous = abandoned
	for i := range in.Nodes {
		in.Nodes[i].Annotations[k4allv1alpha1.NodeReleaseAnnotation] = nodePatch
	}
	in.ManifestRelease, in.ManifestUnsettled = nodePatch, "ComponentsFailed: one or more components failed to reconcile"
	for i := 0; i < 2; i++ {
		status, actions := Decide(in)
		expectActions(t, actions)
		expectPhase(t, status, k4allv1alpha1.ClusterUpgradeSucceeded, "the cluster runs v2.8.3, past targetRelease v2.8.2: nothing to do")
		if got := pathOf(status); !reflect.DeepEqual(got, []string{"v2.8.2* patch Pending"}) {
			t.Errorf("pass %d: path = %v, want the cluster step kept, and not in progress", i, got)
		}
		in.Previous = status
	}
}
