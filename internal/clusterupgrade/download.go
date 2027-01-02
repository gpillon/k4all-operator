package clusterupgrade

import (
	"slices"
	"strings"
	"time"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The image of a hop is downloaded before its node is cordoned and drained
// (k4all#356): the node is then away for the reboot, not for the download. One
// node at a time, and only once nothing of the node before it is waited for.

const (
	// downloadsFrom is the first k4all release whose k4all-upgrade answers
	// upgrade-download. An older one downloads after the drain.
	downloadsFrom = "v2.8.6"
	// downloadAnswerTime is how long a node may leave upgrade-download without
	// an answer; its agent looks every minute. Then it is drained as if the
	// request did not exist: the hop downloads what misses.
	downloadAnswerTime = 5 * time.Minute

	downloadDone   = "Done"
	downloadFailed = "Failed"
)

// downloadsAhead tells whether the k4all-upgrade of release answers
// upgrade-download; the candidates of a release count as the release.
func downloadsAhead(release string) bool {
	release, _, _ = strings.Cut(release, "-")
	return !older(release, downloadsFrom)
}

// downloadState is the node's answer about the image of release: Downloading,
// Done, or Failed with why; "" when it says nothing about that release.
func downloadState(node Node, release string) (state, why string) {
	of, answer, _ := strings.Cut(node.Annotations[k4allv1alpha1.NodeUpgradeDownloadStateAnnotation], " ")
	if !same(of, release) {
		return "", ""
	}
	state, why, _ = strings.Cut(answer, ": ")
	return state, why
}

// downloadStartedAt is when the node was asked for the image it is asked for
// now, nil when it is not, or is cordoned already.
func downloadStartedAt(node Node, prev k4allv1alpha1.NodeUpgradeStatus) *metav1.Time {
	if node.Annotations[k4allv1alpha1.NodeUpgradeDownloadAnnotation] == "" ||
		node.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != "" {
		return nil
	}
	return prev.DownloadStartedAt
}

// downloadFirst has the next node download the image of hop, and says what
// keeps it from its cordon meanwhile; "" when the image is there, or when the
// node cannot be asked for it.
func downloadFirst(in Input, nodes []Node, status *k4allv1alpha1.ClusterUpgradeStatus, hop string) (string, []Action) {
	i := nextPending(*status)
	if i < 0 || !downloadsAhead(status.Nodes[i].Release) {
		return "", nil
	}
	n := &status.Nodes[i]
	asked := same(nodes[i].Annotations[k4allv1alpha1.NodeUpgradeDownloadAnnotation], hop)
	if !asked || n.DownloadStartedAt == nil {
		started := metav1.NewTime(in.Now)
		n.DownloadStartedAt = &started
	}
	n.Reason, n.Message = k4allv1alpha1.NodeReasonDownloading, "downloading the image of "+hop+", before its drain"
	if !asked {
		return n.Name + " is " + n.Message, []Action{{Kind: AskDownload, Node: n.Name, Release: hop}}
	}
	switch state, why := downloadState(nodes[i], hop); {
	case state == downloadDone, state == "" && in.Now.Sub(n.DownloadStartedAt.Time) >= downloadAnswerTime:
		n.Reason, n.Message = "", ""
		return "", nil
	case state == downloadFailed:
		n.Reason = k4allv1alpha1.NodeReasonDownloadFailed
		n.Message = cut("cannot download the image of " + hop + ": " + why + ". The node is not drained, and tries again by itself")
		return n.Name + " " + n.Message, nil
	}
	return n.Name + " is " + n.Message, nil
}

// forgetDownloads takes upgrade-download back from the nodes that need the
// image no more: the upgrade was stopped, wants another hop or has failed, or
// the node runs the release or is external. An older operator leaves one behind
// too. A node in its hop keeps the request until upgrade-target or its Finish
// replaces it.
func forgetDownloads(in Input, nodes []Node, status k4allv1alpha1.ClusterUpgradeStatus, hop string, actions []Action) []Action {
	if graphUnreadable(in) {
		return nil
	}
	goesOn := status.Phase == k4allv1alpha1.ClusterUpgradeProgressing || status.Phase == k4allv1alpha1.ClusterUpgradePaused
	var out []Action
	for _, n := range nodes {
		asked := n.Annotations[k4allv1alpha1.NodeUpgradeDownloadAnnotation]
		if asked == "" || n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation] != "" ||
			goesOn && !n.External && same(asked, hop) && older(n.Annotations[k4allv1alpha1.NodeReleaseAnnotation], hop) ||
			slices.ContainsFunc(actions, func(a Action) bool { return a.Kind == AskDownload && a.Node == n.Name }) {
			continue
		}
		out = append(out, Action{Kind: ForgetDownload, Node: n.Name})
	}
	return out
}
