package clusterupgrade

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	"github.com/gpillon/k4all-operator/internal/upgradegraph"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	download      = k4allv1alpha1.NodeUpgradeDownloadAnnotation
	downloadSays  = k4allv1alpha1.NodeUpgradeDownloadStateAnnotation
	next          = "v2.9.0"
	bootstrapNode = "cp-0"
)

// downloadInput is an upgrade to v2.9.0 whose first node runs release, with
// the annotations given, asked since `asked`.
func downloadInput(t *testing.T, release string, asked time.Duration, annotations ...string) Input {
	t.Helper()
	doc, err := json.Marshal(map[string]interface{}{"releases": []interface{}{
		map[string]interface{}{"version": "v2.8.5", "kind": "minor", "minFrom": "v2.7.0", "kubernetes": "1.37.1", "crio": "1.37", "fedora": 45},
		map[string]interface{}{"version": "v2.8.6", "kind": "patch", "minFrom": "v2.8.5", "kubernetes": "1.37.1", "crio": "1.37", "fedora": 45},
		map[string]interface{}{"version": next, "kind": "minor", "minFrom": "v2.8.5", "kubernetes": "1.37.1", "crio": "1.37", "fedora": 45},
	}})
	if err != nil {
		t.Fatal(err)
	}
	g, err := upgradegraph.Parse(doc)
	if err != nil {
		t.Fatal(err)
	}
	nodes := []Node{node(bootstrapNode, "bootstrap", release), node("worker-0", "worker", release)}
	for i := 0; i+1 < len(annotations); i += 2 {
		nodes[0].Annotations[annotations[i]] = annotations[i+1]
	}
	in := Input{Spec: target(next), Nodes: nodes, Graph: g, Now: now}
	if asked > 0 {
		at := metav1.NewTime(now.Add(-asked))
		in.Previous.Nodes = []k4allv1alpha1.NodeUpgradeStatus{{Name: bootstrapNode, DownloadStartedAt: &at}}
	}
	return in
}

func TestDecide_AsksForTheImageBeforeTheCordon(t *testing.T) {
	status, actions := Decide(downloadInput(t, "v2.8.6", 0))
	expectActions(t, actions, Action{Kind: AskDownload, Node: bootstrapNode, Release: next})
	n := status.Nodes[0]
	if n.Phase != k4allv1alpha1.NodeUpgradePending || n.Reason != k4allv1alpha1.NodeReasonDownloading || n.DownloadStartedAt == nil {
		t.Errorf("node = %+v", n)
	}
	if want := "v2.9.0: cp-0 is downloading the image of v2.9.0, before its drain"; status.Message != want {
		t.Errorf("message = %q, want %q", status.Message, want)
	}
}

// The combinations of an old and a new tool, and every answer. The first hop of
// the candidate is its release.
func TestDecide_CordonsOnceTheImageIsThere(t *testing.T) {
	cordon := Action{Kind: Cordon, Node: bootstrapNode}
	for name, tc := range map[string]struct {
		release string
		asked   time.Duration
		says    string
		want    []Action
		reason  k4allv1alpha1.NodeUpgradeReason
	}{
		"an older tool is not asked":          {release: "v2.8.5", want: []Action{cordon}},
		"a candidate is":                      {release: "v2.8.6-rc.1", want: []Action{{Kind: AskDownload, Node: bootstrapNode, Release: "v2.8.6"}}, reason: k4allv1alpha1.NodeReasonDownloading},
		"no answer yet":                       {release: "v2.8.6", asked: 4 * time.Minute, reason: k4allv1alpha1.NodeReasonDownloading},
		"no answer":                           {release: "v2.8.6", asked: 5 * time.Minute, want: []Action{cordon}},
		"the answer to an earlier request":    {release: "v2.8.6", asked: time.Minute, says: "v2.8.7 Done", reason: k4allv1alpha1.NodeReasonDownloading},
		"a long download is waited for":       {release: "v2.8.6", asked: 50 * time.Minute, says: "v2.9.0 Downloading", reason: k4allv1alpha1.NodeReasonDownloading},
		"a failed one holds, nothing drained": {release: "v2.8.6", asked: time.Hour, says: "v2.9.0 Failed: bootc: no route: to host", reason: k4allv1alpha1.NodeReasonDownloadFailed},
		"the image is there, then the cordon": {release: "v2.8.6", asked: 8 * time.Minute, says: "v2.9.0 Done", want: []Action{cordon}},
	} {
		t.Run(name, func(t *testing.T) {
			var annotations []string
			if tc.asked > 0 {
				annotations = append(annotations, download, next)
			}
			if tc.says != "" {
				annotations = append(annotations, downloadSays, tc.says)
			}
			status, actions := Decide(downloadInput(t, tc.release, tc.asked, annotations...))
			expectActions(t, actions, tc.want...)
			if got := status.Nodes[0].Reason; got != tc.reason {
				t.Errorf("reason = %q, want %q", got, tc.reason)
			}
			failed := tc.reason == k4allv1alpha1.NodeReasonDownloadFailed
			if says := strings.Contains(status.Message, "no route: to host"); says != failed {
				t.Errorf("message = %q", status.Message)
			}
			if blocked := conditionReason(status, k4allv1alpha1.ConditionBlocked) == "DownloadFailed"; blocked != failed {
				t.Errorf("conditions = %+v", status.Conditions)
			}
			if status.Phase != k4allv1alpha1.ClusterUpgradeProgressing {
				t.Errorf("phase = %s", status.Phase)
			}
		})
	}
}

func conditionReason(status k4allv1alpha1.ClusterUpgradeStatus, kind string) string {
	for _, c := range status.Conditions {
		if c.Type == kind && c.Status == metav1.ConditionTrue {
			return c.Reason
		}
	}
	return ""
}

// The live check of the node, with dry-run evictions, is for a cordon that
// comes next: not while the image is downloaded.
func TestPlanReadiness_ChecksTheNodeOnceTheImageIsThere(t *testing.T) {
	if p := PlanReadiness(downloadInput(t, "v2.8.6", time.Minute, download, next, downloadSays, "v2.9.0 Downloading")); p.Next != "" {
		t.Errorf("next = %q while the image is downloaded", p.Next)
	}
	if p := PlanReadiness(downloadInput(t, "v2.8.6", time.Minute, download, next, downloadSays, "v2.9.0 Done")); p.Next != bootstrapNode {
		t.Errorf("next = %q with the image there", p.Next)
	}
}

func TestDecide_TakesTheRequestForAnImageBack(t *testing.T) {
	forget := Action{Kind: ForgetDownload, Node: bootstrapNode}
	in := func() Input {
		return downloadInput(t, "v2.8.6", time.Minute, download, next, downloadSays, "v2.9.0 Downloading")
	}
	t.Run("the upgrade is cancelled", func(t *testing.T) {
		in := in()
		in.Spec.TargetRelease = ""
		_, actions := Decide(in)
		expectActions(t, actions, forget)
	})
	t.Run("another target asks for its own image", func(t *testing.T) {
		in := downloadInput(t, "v2.8.5", time.Minute, download, next)
		in.Nodes[0].Annotations[k4allv1alpha1.NodeReleaseAnnotation] = next
		_, actions := Decide(in)
		if len(actions) == 0 || !reflect.DeepEqual(actions[0], forget) {
			t.Errorf("actions = %+v, want the request of the node that is there gone", actions)
		}
	})
	t.Run("the node is external", func(t *testing.T) {
		in := in()
		in.Nodes[0].External = true
		in.Nodes = append(in.Nodes, node("cp-9", "control", next))
		in.Spec.Paused = true
		_, actions := Decide(in)
		expectActions(t, actions, forget)
	})
	t.Run("a pause keeps it", func(t *testing.T) {
		in := in()
		in.Spec.Paused = true
		_, actions := Decide(in)
		expectActions(t, actions)
	})
	t.Run("a graph that cannot be read keeps it", func(t *testing.T) {
		in := in()
		in.Graph = nil
		_, actions := Decide(in)
		expectActions(t, actions)
	})
	t.Run("a node that drains keeps it", func(t *testing.T) {
		in := in()
		in.Nodes[0].Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] = k4allv1alpha1.NodeCordonedByOperator
		_, actions := Decide(in)
		expectActions(t, actions, Action{Kind: SetTarget, Node: bootstrapNode, Release: next})
	})
}

func TestDecide_AChangedTargetAsksForTheOtherImage(t *testing.T) {
	in := downloadInput(t, "v2.8.6", time.Hour, download, "v2.8.7", downloadSays, "v2.8.7 Done")
	status, actions := Decide(in)
	expectActions(t, actions, Action{Kind: AskDownload, Node: bootstrapNode, Release: next})
	if got := status.Nodes[0].DownloadStartedAt; got == nil || !got.Time.Equal(now) {
		t.Errorf("downloadStartedAt = %v, want now", got)
	}
}

// One node at a time: the next one is not asked while the one before it is in
// its hop.
func TestDecide_NoDownloadNextToAHop(t *testing.T) {
	in := downloadInput(t, "v2.8.6", 0, k4allv1alpha1.NodeUpgradeCordonedAnnotation, k4allv1alpha1.NodeCordonedByOperator,
		k4allv1alpha1.NodeUpgradeTargetAnnotation, next, k4allv1alpha1.NodeUpgradePhaseAnnotation, "STAGE")
	_, actions := Decide(in)
	expectActions(t, actions)
}
