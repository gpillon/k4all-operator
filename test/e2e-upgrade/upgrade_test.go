/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package e2eupgrade runs a ClusterUpgrade on a multi-node kind cluster
// (kind.yaml). A fake k4all-upgrade in the test process plays the nodes'
// side of the protocol through the same Node annotations. Two sets of specs
// run in turn on one cluster, each with its label: "upgrade", a plain
// upgrade from v2.5.0 to v2.6.1, and "readiness" (readiness_test.go), what
// holds a node's drain and its remediations, from v2.6.1 on. Run alone,
// the readiness specs start the nodes at v2.6.1.
package e2eupgrade

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

func TestE2EUpgrade(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "K4All ClusterUpgrade E2E Suite")
}

const (
	operatorNamespace = "k4all-operator-system"
	operatorName      = "k4all-operator-controller-manager"
	testNamespace     = "k4all-e2e-upgrade"
	// The clusterIP of the Service graph (testdata/graph.yaml).
	graphServer   = "http://10.96.0.200"
	graphURL      = graphServer + "/upgrade-graph.json"
	startRelease  = "v2.5.0"
	targetRelease = "v2.6.1"
	pollInterval  = 5 * time.Second

	// node-type values the fake agent reports.
	roleBootstrap = "bootstrap"
	roleControl   = "control"
	roleWorker    = "worker"
)

var root = projectRoot()

func projectRoot() string {
	dir, _ := os.Getwd()
	for d := dir; d != filepath.Dir(d); d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d
		}
	}
	return dir
}

func kubectl(args ...string) (string, error) {
	cmd := exec.Command("kubectl", args...)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func kubectlMustSucceed(args ...string) string {
	out, err := kubectl(args...)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "kubectl %v: %s", args, out)
	return out
}

func getJSON(into interface{}, args ...string) error {
	out, err := kubectl(append(args, "-o", "json")...)
	if err != nil {
		return fmt.Errorf("kubectl %v: %s", args, out)
	}
	return json.Unmarshal([]byte(out), into)
}

func clusterUpgrade() (*k4allv1alpha1.ClusterUpgrade, error) {
	cu := &k4allv1alpha1.ClusterUpgrade{}
	return cu, getJSON(cu, "get", "clusterupgrade", k4allv1alpha1.ClusterUpgradeName)
}

// ── Fake k4all-upgrade ──────────────────────────────────────────────────

// hopRecord is what the fake agent saw when it started a node's hop.
type hopRecord struct {
	node, release string
	cordoned      bool
	podsLeft      []string // pods the drain should have moved
	back          []string // pods that tolerate the cordon, there when the hop started
	unscheduled   []string // pods Pending on no node, in every namespace
	otherTargets  []string // other nodes asked for a hop at the same time
	syncPod       string   // bootstrap only: how the SYNC pod ended, Ready or Pending
}

// fakeAgent answers upgrade-target like k4all-upgrade (contract §5.4): it
// writes release and node-type, runs a hop in a few seconds through the
// phases STAGE and REBOOT under upgrade-in-progress, then SYNC, then commits
// the release and writes upgrade-done. In the SYNC the bootstrap node waits
// for a pod that can only run on it, as the real one waits for the
// components of the release; past syncTimeout it goes to HOLD.
type fakeAgent struct {
	roles map[string]string // node -> node-type it reports
	from  string            // the release of a node that reports none yet
	stop  chan struct{}
	done  chan struct{}

	mu      sync.Mutex
	hops    []hopRecord
	syncs   []syncRecord       // the syncs of a cluster patch (cluster_patch_test.go)
	running map[string]*hopRun // node -> its running hop
	held    map[string]bool    // nodes whose next hop waits for release()
	errs    []string
}

// hold keeps the next hop of node from starting, its upgrade-target
// unanswered, until release.
func (a *fakeAgent) hold(node string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.held[node] = true
}

func (a *fakeAgent) release(node string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.held, node)
}

// hopsTo are the hops the agent started towards release, in order.
func (a *fakeAgent) hopsTo(release string) []hopRecord {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []hopRecord
	for _, h := range a.hops {
		if h.release == release {
			out = append(out, h)
		}
	}
	return out
}

// hopRun is a hop the fake agent is running on a node.
type hopRun struct {
	started, syncStarted time.Time
	record               int // index in fakeAgent.hops
}

const (
	rebootFor   = 4 * time.Second // the fake hop is in REBOOT until then
	syncTimeout = 2 * time.Minute
	hostSync    = "SYNC"
	hostHold    = "HOLD"
)

func (a *fakeAgent) run() {
	defer close(a.done)
	for {
		select {
		case <-a.stop:
			return
		case <-time.After(2 * time.Second):
		}
		if err := a.pass(); err != nil {
			a.mu.Lock()
			a.errs = append(a.errs, err.Error())
			a.mu.Unlock()
		}
	}
}

func annotate(node string, kv ...string) error {
	args := append([]string{"annotate", "node", node, "--overwrite"}, kv...)
	if out, err := kubectl(args...); err != nil {
		return fmt.Errorf("annotate %s: %s", node, out)
	}
	return nil
}

func (a *fakeAgent) pass() error {
	nodes := &corev1.NodeList{}
	if err := getJSON(nodes, "get", "nodes"); err != nil {
		return err
	}
	for _, n := range nodes.Items {
		if err := a.step(n, nodes); err != nil {
			return err
		}
	}
	return nil
}

// step moves the hop of node n on by at most one phase.
func (a *fakeAgent) step(n corev1.Node, nodes *corev1.NodeList) error {
	ann := n.Annotations
	if ann[k4allv1alpha1.NodeReleaseAnnotation] == "" || ann[k4allv1alpha1.NodeExternalAnnotation] == "" {
		// A kind node is no Fedora with CRI-O, and stands for a k4all node.
		return annotate(n.Name, k4allv1alpha1.NodeExternalAnnotation+"=false", k4allv1alpha1.NodeReleaseAnnotation+"="+a.from,
			k4allv1alpha1.NodeTypeAnnotation+"="+a.roles[n.Name])
	}
	target, release := ann[k4allv1alpha1.NodeUpgradeTargetAnnotation], ann[k4allv1alpha1.NodeReleaseAnnotation]
	a.mu.Lock()
	hop, running := a.running[n.Name]
	held := a.held[n.Name]
	a.mu.Unlock()
	switch {
	case target == "" || ann[k4allv1alpha1.NodeUpgradeDoneAnnotation] == target:
		return nil
	case clusterPatches[target]:
		// No hop: a manifest sync, on a node nobody cordoned.
		return a.clusterSync(n, target)
	case target == release && !running:
		return annotate(n.Name, k4allv1alpha1.NodeUpgradeDoneAnnotation+"="+target)
	case !running && held:
		return nil
	case !running:
		a.start(n, target, nodes)
		return annotate(n.Name, "k4all.magesgate.com/upgrade-in-progress="+release+"->"+target,
			k4allv1alpha1.NodeUpgradePhaseAnnotation+"=STAGE")
	case ann[k4allv1alpha1.NodeUpgradePhaseAnnotation] == hostHold:
		return nil // stays there until the test ends
	case time.Since(hop.started) < rebootFor:
		return annotate(n.Name, k4allv1alpha1.NodeUpgradePhaseAnnotation+"=REBOOT")
	case ann[k4allv1alpha1.NodeUpgradePhaseAnnotation] != hostSync:
		// Rebooted healthy on target.
		if a.roles[n.Name] == roleBootstrap {
			if err := createSyncPod(n.Name, target); err != nil {
				return err
			}
		}
		hop.syncStarted = time.Now() // hopRun is the agent goroutine's alone
		return annotate(n.Name, k4allv1alpha1.NodeUpgradePhaseAnnotation+"="+hostSync)
	}
	if a.roles[n.Name] == roleBootstrap {
		ready, err := syncPodReady(target)
		if err != nil {
			return err
		}
		if !ready && time.Since(hop.syncStarted) < syncTimeout {
			return nil
		}
		a.mu.Lock()
		a.hops[hop.record].syncPod = map[bool]string{true: "Ready", false: "Pending"}[ready]
		a.mu.Unlock()
		if !ready {
			return annotate(n.Name, k4allv1alpha1.NodeUpgradePhaseAnnotation+"="+hostHold,
				k4allv1alpha1.NodeUpgradeMessageAnnotation+"=SYNC: pod "+syncPodName(target)+
					" still Pending after "+syncTimeout.String())
		}
		if out, err := kubectl("delete", "pod", "-n", testNamespace, syncPodName(target), "--wait"); err != nil {
			return fmt.Errorf("delete the SYNC pod: %s", out)
		}
	}
	return a.commit(n.Name, target)
}

// commit ends the hop: release first, then upgrade-done.
func (a *fakeAgent) commit(node, target string) error {
	if err := annotate(node, k4allv1alpha1.NodeReleaseAnnotation+"="+target,
		"k4all.magesgate.com/upgrade-in-progress-", k4allv1alpha1.NodeUpgradePhaseAnnotation+"-"); err != nil {
		return err
	}
	if err := annotate(node, k4allv1alpha1.NodeUpgradeDoneAnnotation+"="+target); err != nil {
		return err
	}
	a.mu.Lock()
	delete(a.running, node)
	a.mu.Unlock()
	return nil
}

func syncPodName(release string) string {
	return "sync-" + strings.NewReplacer(".", "-").Replace(release)
}

// createSyncPod starts a pod bound to node through the scheduler, like a Job
// of a release component pinned to the bootstrap node: no toleration for
// node.kubernetes.io/unschedulable, so it runs only once the node is
// uncordoned.
func createSyncPod(node, release string) error {
	pod := map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata":   map[string]interface{}{"name": syncPodName(release), "namespace": testNamespace},
		"spec": map[string]interface{}{
			"nodeSelector": map[string]string{corev1.LabelHostname: node},
			"tolerations": []map[string]string{
				{"key": "node-role.kubernetes.io/control-plane", "operator": "Exists"},
			},
			"terminationGracePeriodSeconds": 1,
			"containers": []map[string]interface{}{{
				"name": "sleep", "image": "busybox:1.37", "command": []string{"sleep", "infinity"},
			}},
		},
	}
	data, err := json.Marshal(pod)
	if err != nil {
		return err
	}
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Dir, cmd.Stdin = root, bytes.NewReader(data)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("create the SYNC pod: %s", out)
	}
	return nil
}

func syncPodReady(release string) (bool, error) {
	pod := &corev1.Pod{}
	if err := getJSON(pod, "get", "pod", "-n", testNamespace, syncPodName(release)); err != nil {
		return false, err
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue, nil
		}
	}
	return false, nil
}

// start notes the state of the cluster as node n starts its hop to target.
func (a *fakeAgent) start(n corev1.Node, target string, nodes *corev1.NodeList) {
	rec := hopRecord{node: n.Name, release: target, cordoned: n.Spec.Unschedulable}
	for _, other := range nodes.Items {
		if other.Name != n.Name && other.Annotations[k4allv1alpha1.NodeUpgradeTargetAnnotation] != "" &&
			other.Annotations[k4allv1alpha1.NodeUpgradeDoneAnnotation] == "" {
			rec.otherTargets = append(rec.otherTargets, other.Name)
		}
	}
	pods := &corev1.PodList{}
	if err := getJSON(pods, "get", "pods", "-A", "--field-selector", "spec.nodeName="+n.Name); err == nil {
		for _, p := range pods.Items {
			switch {
			case !movable(p):
			case toleratesCordon(p):
				rec.back = append(rec.back, p.Namespace+"/"+p.Name)
			default:
				rec.podsLeft = append(rec.podsLeft, p.Namespace+"/"+p.Name)
			}
		}
	}
	waiting := &corev1.PodList{}
	err := getJSON(waiting, "get", "pods", "-A", "--field-selector", "spec.nodeName=,status.phase=Pending")
	if err == nil {
		for _, p := range waiting.Items {
			rec.unscheduled = append(rec.unscheduled, p.Namespace+"/"+p.Name)
		}
	}
	a.mu.Lock()
	a.hops = append(a.hops, rec)
	a.running[n.Name] = &hopRun{started: time.Now(), record: len(a.hops) - 1}
	a.mu.Unlock()
}

// toleratesCordon: its controller may put such a pod back on the cordoned
// node, so the drain cannot be expected to have moved it (kubectl drain
// does not wait for it either).
func toleratesCordon(p corev1.Pod) bool {
	for _, t := range p.Spec.Tolerations {
		if t.Operator == corev1.TolerationOpExists && (t.Key == "" || t.Key == corev1.TaintNodeUnschedulable) &&
			(t.Effect == "" || t.Effect == corev1.TaintEffectNoSchedule) {
			return true
		}
	}
	return false
}

// movable is a pod the drain must have moved: not a DaemonSet or static pod,
// not finished, not the operator.
func movable(p corev1.Pod) bool {
	if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed ||
		p.Namespace == operatorNamespace {
		return false
	}
	if _, mirror := p.Annotations[corev1.MirrorPodAnnotationKey]; mirror {
		return false
	}
	for _, o := range p.OwnerReferences {
		if o.Kind == "DaemonSet" {
			return false
		}
	}
	return true
}

// ── Specs ───────────────────────────────────────────────────────────────

// The labels of the two sets of specs.
const (
	labelUpgrade   = "upgrade"
	labelReadiness = "readiness"
)

var _ = Describe("ClusterUpgrade", Ordered, func() {
	var agent *fakeAgent
	var order []string // nodes in upgrade order: bootstrap, control, worker

	BeforeAll(func() {
		By("deploying the operator from dist/install.yaml")
		kubectlMustSucceed("apply", "-f", "dist/install.yaml")
		kubectlMustSucceed("rollout", "status", "-n", operatorNamespace, "deployment/"+operatorName, "--timeout=5m")

		By("serving the upgrade graph and running a workload to drain")
		kubectlMustSucceed("apply", "-f", "test/e2e-upgrade/testdata/graph.yaml")
		kubectlMustSucceed("apply", "-f", "test/e2e-upgrade/testdata/workload.yaml")
		kubectlMustSucceed("rollout", "status", "-n", testNamespace, "deployment/graph", "--timeout=3m")
		kubectlMustSucceed("rollout", "status", "-n", testNamespace, "deployment/workload", "--timeout=3m")
		kubectlMustSucceed("rollout", "status", "-n", testNamespace, "deployment/comes-back", "--timeout=3m")

		By("starting the fake k4all-upgrade on every node")
		nodes := &corev1.NodeList{}
		Expect(getJSON(nodes, "get", "nodes")).To(Succeed())
		roles := map[string]string{}
		var workers []string
		for _, n := range nodes.Items {
			if _, cp := n.Labels["node-role.kubernetes.io/control-plane"]; cp {
				roles[n.Name] = roleBootstrap
				order = append([]string{n.Name}, order...)
			} else {
				workers = append(workers, n.Name)
			}
		}
		Expect(order).To(HaveLen(1), "kind.yaml has one control plane")
		Expect(workers).To(HaveLen(2), "kind.yaml has two workers")
		// kind names them <cluster>-worker and <cluster>-worker2: the first
		// plays a control plane, to check the order of the three roles.
		if workers[0] > workers[1] {
			workers[0], workers[1] = workers[1], workers[0]
		}
		roles[workers[0]], roles[workers[1]] = roleControl, roleWorker
		order = append(order, workers...)
		// The readiness specs go on from where the plain upgrade ends.
		from := startRelease
		if !Label(labelUpgrade).MatchesLabelFilter(GinkgoLabelFilter()) {
			from = targetRelease
		}
		agent = &fakeAgent{
			roles: roles, from: from, stop: make(chan struct{}), done: make(chan struct{}),
			running: map[string]*hopRun{}, held: map[string]bool{},
		}
		go agent.run()

		By("pointing the ClusterUpgrade the operator created at the test graph")
		Eventually(func() error {
			_, err := kubectl("patch", "clusterupgrade", k4allv1alpha1.ClusterUpgradeName, "--type=merge",
				"-p", `{"spec":{"graphUrl":"`+graphURL+`"}}`)
			return err
		}, 2*time.Minute, pollInterval).Should(Succeed(), "the operator never created the ClusterUpgrade")
	})

	AfterAll(func() {
		if agent != nil {
			close(agent.stop)
			<-agent.done
			for _, h := range agent.hops {
				_, _ = fmt.Fprintf(GinkgoWriter,
					"hop %s on %s: cordoned=%v podsLeft=%v back=%v unscheduled=%v others=%v syncPod=%s\n",
					h.release, h.node, h.cordoned, h.podsLeft, h.back, h.unscheduled, h.otherTargets, h.syncPod)
			}
			for _, e := range agent.errs {
				_, _ = fmt.Fprintf(GinkgoWriter, "fake agent: %s\n", e)
			}
		}
		for _, args := range [][]string{
			{"get", "clusterupgrade", k4allv1alpha1.ClusterUpgradeName, "-o", "yaml"},
			{"get", "nodes", "-o",
				"custom-columns=NAME:.metadata.name,UNSCHEDULABLE:.spec.unschedulable,ANNOTATIONS:.metadata.annotations"},
			{"get", "pods", "-A", "-o", "wide"},
			{"logs", "-n", operatorNamespace, "deployment/" + operatorName, "--tail=200"},
		} {
			out, _ := kubectl(args...)
			_, _ = fmt.Fprintf(GinkgoWriter, "\n=== kubectl %s ===\n%s\n", strings.Join(args, " "), out)
		}
	})

	// Nothing holds a drain.
	Context("from v2.5.0 to v2.6.1", Label(labelUpgrade), func() {
		It("should report the cluster's release and the releases it can move to", func() {
			Eventually(func(g Gomega) {
				cu, err := clusterUpgrade()
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(cu.Status.Phase).To(Equal(k4allv1alpha1.ClusterUpgradeIdle))
				g.Expect(cu.Status.CurrentRelease).To(Equal(startRelease))
				available := make([]string, 0, len(cu.Status.AvailableReleases))
				for _, r := range cu.Status.AvailableReleases {
					available = append(available, r.Version)
				}
				g.Expect(available).To(Equal([]string{"v2.6.0", targetRelease, approvalsRelease, autoRelease}))
				g.Expect(cu.Status.Nodes).To(HaveLen(3))
			}, 3*time.Minute, pollInterval).Should(Succeed())
		})

		It("should upgrade one drained node at a time, bootstrap first, every node a hop before the next", func() {
			kubectlMustSucceed("patch", "clusterupgrade", k4allv1alpha1.ClusterUpgradeName, "--type=merge",
				// A drain stuck on comes-back fails in minutes, not after the default 30.
				"-p", `{"spec":{"targetRelease":"`+targetRelease+`","drain":{"timeoutMinutes":3}}}`)

			Eventually(func(g Gomega) {
				cu, err := clusterUpgrade()
				g.Expect(err).NotTo(HaveOccurred())
				if cu.Status.Phase == k4allv1alpha1.ClusterUpgradeFailed {
					StopTrying("the upgrade failed: " + cu.Status.Message).Now()
				}
				g.Expect(cu.Status.Phase).To(Equal(k4allv1alpha1.ClusterUpgradeSucceeded),
					"%s: %s", cu.Status.Phase, cu.Status.Message)
			}, 20*time.Minute, pollInterval).Should(Succeed())

			By("checking the order of the hops")
			agent.mu.Lock()
			hops := append([]hopRecord(nil), agent.hops...)
			agent.mu.Unlock()
			got := make([]string, 0, len(hops))
			want := make([]string, 0, 2*len(order))
			for _, h := range hops {
				got = append(got, h.release+" "+h.node)
			}
			for _, release := range []string{"v2.6.0", targetRelease} {
				for _, n := range order {
					want = append(want, release+" "+n)
				}
			}
			Expect(got).To(Equal(want))

			By("checking each node was cordoned and drained, alone, when its hop started")
			for _, h := range hops {
				Expect(h.cordoned).To(BeTrue(), "%s started %s uncordoned", h.node, h.release)
				Expect(h.podsLeft).To(BeEmpty(), "%s started %s with pods to move", h.node, h.release)
				Expect(h.otherTargets).To(BeEmpty(), "%s started %s while other nodes had a hop", h.node, h.release)
			}

			By("checking the bootstrap node took pods again in its SYNC, past the reboot")
			for _, h := range hops {
				if h.node == order[0] {
					Expect(h.syncPod).To(Equal("Ready"), "the SYNC pod of %s on %s", h.release, h.node)
				}
			}

			By("checking the nodes are uncordoned and the protocol annotations cleared")
			nodes := &corev1.NodeList{}
			Expect(getJSON(nodes, "get", "nodes")).To(Succeed())
			for _, n := range nodes.Items {
				Expect(n.Spec.Unschedulable).To(BeFalse(), "%s left cordoned", n.Name)
				Expect(n.Annotations).To(HaveKeyWithValue(k4allv1alpha1.NodeReleaseAnnotation, targetRelease))
				for _, key := range []string{
					k4allv1alpha1.NodeUpgradeTargetAnnotation,
					k4allv1alpha1.NodeUpgradeDoneAnnotation,
					k4allv1alpha1.NodeUpgradeCordonedAnnotation,
				} {
					Expect(n.Annotations).NotTo(HaveKey(key), "%s keeps %s", n.Name, key)
				}
			}

			cu, err := clusterUpgrade()
			Expect(err).NotTo(HaveOccurred())
			path := make([]string, 0, len(cu.Status.Path))
			for _, h := range cu.Status.Path {
				Expect(h.StartedAt).NotTo(BeNil(), "hop %s has no startedAt", h.Release)
				Expect(h.CompletedAt).NotTo(BeNil(), "hop %s has no completedAt", h.Release)
				path = append(path, h.Release+" "+h.Kind+" "+string(h.Phase))
			}
			Expect(path).To(Equal([]string{"v2.6.0 minor Done", targetRelease + " patch Done"}))
			// Every node ran the last hop: each has its times, from that hop
			// (k4all-operator#120).
			last := cu.Status.Path[len(cu.Status.Path)-1]
			Expect(cu.Status.Nodes).To(HaveLen(len(order)))
			for _, n := range cu.Status.Nodes {
				Expect(n.Phase).To(Equal(k4allv1alpha1.NodeUpgradeDone), "%s", n.Name)
				Expect(n.StartedAt).NotTo(BeNil(), "%s has no startedAt", n.Name)
				Expect(n.CompletedAt).NotTo(BeNil(), "%s has no completedAt", n.Name)
				Expect(n.StartedAt.Before(last.StartedAt)).To(BeFalse(),
					"%s started at %v, before the hop %s (%v)", n.Name, n.StartedAt, last.Release, last.StartedAt)
				Expect(n.CompletedAt.Before(n.StartedAt)).To(BeFalse(),
					"%s completed at %v, before it started (%v)", n.Name, n.CompletedAt, n.StartedAt)
			}
			Expect(meta.IsStatusConditionTrue(cu.Status.Conditions, k4allv1alpha1.ConditionSucceeded)).To(BeTrue())
			Expect(meta.IsStatusConditionTrue(cu.Status.Conditions, k4allv1alpha1.ConditionGraphAvailable)).To(BeTrue())
			kubectlMustSucceed("rollout", "status", "-n", testNamespace, "deployment/workload", "--timeout=3m")
		})
	})

	// A release with no OS image: one node syncs it, none is cordoned
	// (cluster_patch_test.go).
	Context("a cluster patch, from v2.6.1", Label(labelUpgrade), func() {
		clusterPatchSpecs(&agent, &order)
	})

	// What holds a drain, and the remediations (readiness_test.go).
	Context("readiness and remediations, from v2.6.1", Label(labelReadiness), func() {
		readinessSpecs(&agent, &order)
	})
})
