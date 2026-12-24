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

package e2eupgrade

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os/exec"
	"sort"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// A cluster patch (k4all#300): a release with no OS image. Its ClusterUpgrade
// is the cluster step alone: the operator asks the sync node with
// upgrade-target and cordons, drains and reboots no node; the node's
// k4all-upgrade syncs the cluster patch's manifest and answers upgrade-done.
// The specs run after the plain upgrade, on nodes that all run v2.6.1, with a
// graph of their own (testdata/graph.yaml, upgrade-graph-cluster-patch.json)
// and the ReleaseManifest of v2.6.1 in the cluster.

const (
	clusterPatchGraphURL = "http://graph.k4all-e2e-upgrade.svc.cluster.local/upgrade-graph-cluster-patch.json"
	// The cluster patches of that graph, both on the image release v2.6.1:
	// the first one is blocked.
	blockedPatch = "v2.6.4"
	clusterPatch = "v2.6.5"
	// The cluster's ReleaseManifest.
	manifestName  = "k4all"
	drainingLabel = "k4all.magesgate.com/draining"
)

// clusterPatches are the cluster patches of that graph: what the fake agent
// answers with a sync and no hop.
var clusterPatches = map[string]bool{blockedPatch: true, clusterPatch: true}

// syncRecord is what the fake agent saw on its node when it started the sync
// of a cluster patch.
type syncRecord struct {
	node, release string
	cordoned      bool // spec.unschedulable
	marked        bool // upgrade-cordoned
	draining      bool // the draining label
}

// clusterSync answers an upgrade-target that names a cluster patch, as
// k4all-upgrade does on the node that syncs: no STAGE, no REBOOT and no
// pause gate. In one pass it notes what it found on its node and reports
// SYNC; in the next it puts the cluster patch's manifest in the cluster
// (here: the ReleaseManifest's imageTag) and answers upgrade-done. Its
// release stays the image release.
func (a *fakeAgent) clusterSync(n corev1.Node, target string) error {
	if n.Annotations[k4allv1alpha1.NodeUpgradePhaseAnnotation] != hostSync {
		_, marked := n.Annotations[k4allv1alpha1.NodeUpgradeCordonedAnnotation]
		_, draining := n.Labels[drainingLabel]
		a.mu.Lock()
		a.syncs = append(a.syncs, syncRecord{node: n.Name, release: target, cordoned: n.Spec.Unschedulable,
			marked: marked, draining: draining})
		a.mu.Unlock()
		return annotate(n.Name, k4allv1alpha1.NodeUpgradePhaseAnnotation+"="+hostSync)
	}
	if out, err := kubectl("patch", "releasemanifest", manifestName, "--type=merge",
		"-p", `{"spec":{"osImage":{"imageTag":"`+target+`"}}}`); err != nil {
		return fmt.Errorf("sync the manifest of %s: %s", target, out)
	}
	if err := annotate(n.Name, k4allv1alpha1.NodeUpgradePhaseAnnotation+"-"); err != nil {
		return err
	}
	return annotate(n.Name, k4allv1alpha1.NodeUpgradeDoneAnnotation+"="+target)
}

// syncsSeen are the syncs of a cluster patch the agent started, in order.
func (a *fakeAgent) syncsSeen() []syncRecord {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]syncRecord(nil), a.syncs...)
}

// applyManifest installs the cluster's ReleaseManifest for release: no
// component, so the operator installs nothing, and the imageTag the release
// job stamps.
func applyManifest(release string) {
	manifest := map[string]interface{}{
		"apiVersion": k4allv1alpha1.GroupVersion.String(),
		"kind":       "ReleaseManifest",
		"metadata":   map[string]interface{}{"name": manifestName},
		"spec": map[string]interface{}{
			"osImage": map[string]string{
				"name": "k4all-bootc", "repository": "ghcr.io/gpillon/k4all-bootc", "imageTag": release,
			},
			"components": map[string]interface{}{},
		},
	}
	data, err := json.Marshal(manifest)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Dir, cmd.Stdin = root, bytes.NewReader(data)
	out, err := cmd.CombinedOutput()
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "apply the ReleaseManifest: %s", out)
}

// workloadPods are the names of the pods of the workload a drain would move.
func workloadPods() ([]string, error) {
	pods := &corev1.PodList{}
	if err := getJSON(pods, "get", "pods", "-n", testNamespace, "-l", "app=workload"); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(pods.Items))
	for _, p := range pods.Items {
		names = append(names, p.Name+" on "+p.Spec.NodeName)
	}
	sort.Strings(names)
	return names, nil
}

// clusterPatchSpecs declares the specs of the cluster step, in the Ordered
// container of the suite: agent and order are set by its BeforeAll.
func clusterPatchSpecs(agent **fakeAgent, order *[]string) {
	BeforeAll(func() {
		By("installing the manifest of the image release, " + targetRelease)
		applyManifest(targetRelease)
		By("pointing the ClusterUpgrade at a graph that lists cluster patches")
		kubectlMustSucceed("patch", "clusterupgrade", k4allv1alpha1.ClusterUpgradeName, "--type=merge",
			"-p", `{"spec":{"targetRelease":"","graphUrl":"`+clusterPatchGraphURL+`"}}`)
	})

	AfterAll(func() {
		if *agent != nil {
			for _, s := range (*agent).syncsSeen() {
				_, _ = fmt.Fprintf(GinkgoWriter, "sync of %s on %s: cordoned=%v upgrade-cordoned=%v draining=%v\n",
					s.release, s.node, s.cordoned, s.marked, s.draining)
			}
		}
		out, _ := kubectl("get", "releasemanifest", manifestName, "-o", "yaml")
		_, _ = fmt.Fprintf(GinkgoWriter, "\n=== the ReleaseManifest ===\n%s\n", out)
		// The specs that follow have the graph of the suite and no manifest.
		_, _ = kubectl("patch", "clusterupgrade", k4allv1alpha1.ClusterUpgradeName, "--type=merge",
			"-p", `{"spec":{"targetRelease":"","graphUrl":"`+graphURL+`"}}`)
		_, _ = kubectl("delete", "releasemanifest", manifestName, "--ignore-not-found")
	})

	It("should report the nodes' release, the cluster's release, and the cluster patch that is not blocked", func() {
		Eventually(func(g Gomega) {
			cu, err := clusterUpgrade()
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cu.Status.Phase).To(Equal(k4allv1alpha1.ClusterUpgradeIdle), "%s: %s", cu.Status.Phase, cu.Status.Message)
			g.Expect(cu.Status.NodeRelease).To(Equal(targetRelease))
			g.Expect(cu.Status.CurrentRelease).To(Equal(targetRelease))
			g.Expect(cu.Status.AvailableReleases).To(HaveLen(1), "only %s: %s is blocked", clusterPatch, blockedPatch)
			r := cu.Status.AvailableReleases[0]
			g.Expect(r.Version).To(Equal(clusterPatch))
			g.Expect(r.ClusterPatch).To(BeTrue())
			g.Expect(r.Kind).To(Equal("patch"))
			g.Expect(r.Path).To(Equal([]string{clusterPatch}), "no hop: every node runs its image release")
		}, 3*time.Minute, pollInterval).Should(Succeed())

		By("checking the verdict for the cluster patch: on the sync node, with no hop and no node in the report")
		kubectlMustSucceed("annotate", "clusterupgrade", k4allv1alpha1.ClusterUpgradeName, "--overwrite",
			k4allv1alpha1.ClusterUpgradeCheckReadinessAnnotation+"=now")
		Eventually(func(g Gomega) {
			cu, err := clusterUpgrade()
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cu.Status.Readiness).NotTo(BeNil())
			g.Expect(cu.Status.Readiness.Release).To(Equal(clusterPatch))
			g.Expect(cu.Status.Readiness.Hops).To(BeZero())
			g.Expect(cu.Status.Readiness.Nodes).To(BeEmpty())
			g.Expect(cu.Status.Readiness.DryRun).To(BeFalse(), "a cluster patch drains no node: no dry-run eviction")
			nodes := &corev1.NodeList{}
			g.Expect(getJSON(nodes, "get", "nodes")).To(Succeed())
			for _, n := range nodes.Items {
				d, err := k4allv1alpha1.DecodeDrainReadiness(n.Annotations[k4allv1alpha1.NodeDrainReadinessAnnotation])
				if n.Name == (*order)[0] {
					g.Expect(err).NotTo(HaveOccurred(), "the sync node has no verdict")
					g.Expect(d.Release).To(Equal(clusterPatch))
					g.Expect(d.Blocks).To(BeZero(), "%v", d.First)
				} else if err == nil {
					g.Expect(d.Release).NotTo(Equal(clusterPatch), "%s has a verdict for the cluster patch", n.Name)
				}
			}
		}, 3*time.Minute, pollInterval).Should(Succeed())
	})

	It("should ask the sync node for the cluster patch, and cordon or drain no node", func() {
		before, err := workloadPods()
		Expect(err).NotTo(HaveOccurred())
		Expect(before).NotTo(BeEmpty())
		hopsBefore := len((*agent).hopsTo(clusterPatch))

		kubectlMustSucceed("patch", "clusterupgrade", k4allv1alpha1.ClusterUpgradeName, "--type=merge",
			"-p", `{"spec":{"targetRelease":"`+clusterPatch+`"}}`)

		// No node is unschedulable at any time while the step runs.
		Eventually(func(g Gomega) {
			nodes := &corev1.NodeList{}
			g.Expect(getJSON(nodes, "get", "nodes")).To(Succeed())
			for _, n := range nodes.Items {
				if n.Spec.Unschedulable {
					StopTrying(n.Name + " is cordoned during a cluster step").Now()
				}
			}
			cu, err := clusterUpgrade()
			g.Expect(err).NotTo(HaveOccurred())
			if cu.Status.Phase == k4allv1alpha1.ClusterUpgradeFailed {
				StopTrying("the upgrade failed: " + cu.Status.Message).Now()
			}
			g.Expect(cu.Status.Phase).To(Equal(k4allv1alpha1.ClusterUpgradeSucceeded),
				"%s: %s", cu.Status.Phase, cu.Status.Message)
		}, 10*time.Minute, time.Second).Should(Succeed())

		By("checking the sync node alone was asked, uncordoned and unmarked")
		syncs := (*agent).syncsSeen()
		Expect(syncs).To(HaveLen(1))
		Expect(syncs[0].node).To(Equal((*order)[0]), "the sync node is the bootstrap node")
		Expect(syncs[0].release).To(Equal(clusterPatch))
		Expect(syncs[0].cordoned).To(BeFalse(), "the sync node was cordoned")
		Expect(syncs[0].marked).To(BeFalse(), "the sync node had upgrade-cordoned")
		Expect(syncs[0].draining).To(BeFalse(), "the sync node had the draining label")
		Expect((*agent).hopsTo(clusterPatch)).To(HaveLen(hopsBefore), "a node ran a hop to the cluster patch")

		By("checking no pod was moved")
		after, err := workloadPods()
		Expect(err).NotTo(HaveOccurred())
		Expect(after).To(Equal(before))

		By("checking the nodes keep the image release, and the request and its answer are gone")
		nodes := &corev1.NodeList{}
		Expect(getJSON(nodes, "get", "nodes")).To(Succeed())
		for _, n := range nodes.Items {
			Expect(n.Spec.Unschedulable).To(BeFalse(), "%s is cordoned", n.Name)
			Expect(n.Annotations).To(HaveKeyWithValue(k4allv1alpha1.NodeReleaseAnnotation, targetRelease))
			Expect(n.Labels).NotTo(HaveKey(drainingLabel), "%s", n.Name)
			for _, key := range []string{
				k4allv1alpha1.NodeUpgradeTargetAnnotation,
				k4allv1alpha1.NodeUpgradeDoneAnnotation,
				k4allv1alpha1.NodeUpgradeCordonedAnnotation,
			} {
				Expect(n.Annotations).NotTo(HaveKey(key), "%s keeps %s", n.Name, key)
			}
		}

		By("checking the status: the cluster runs the cluster patch, the nodes their image release")
		cu, err := clusterUpgrade()
		Expect(err).NotTo(HaveOccurred())
		Expect(cu.Status.CurrentRelease).To(Equal(clusterPatch))
		Expect(cu.Status.NodeRelease).To(Equal(targetRelease))
		Expect(cu.Status.Path).To(HaveLen(1))
		step := cu.Status.Path[0]
		Expect(step.Release).To(Equal(clusterPatch))
		Expect(step.ClusterPatch).To(BeTrue())
		Expect(step.Kind).To(Equal("patch"))
		Expect(step.Phase).To(Equal(k4allv1alpha1.HopDone))
		Expect(step.StartedAt).NotTo(BeNil())
		Expect(step.CompletedAt).NotTo(BeNil())
		Expect(cu.Status.AvailableReleases).To(BeEmpty(),
			"nothing newer: %s is synced and %s is blocked", clusterPatch, blockedPatch)
		for _, n := range cu.Status.Nodes {
			Expect(n.Phase).To(Equal(k4allv1alpha1.NodeUpgradeDone), "%s", n.Name)
			Expect(n.Release).To(Equal(targetRelease), "%s", n.Name)
		}
		Expect(meta.IsStatusConditionTrue(cu.Status.Conditions, k4allv1alpha1.ConditionSucceeded)).To(BeTrue())
		Expect(meta.IsStatusConditionTrue(cu.Status.Conditions, k4allv1alpha1.ConditionBlocked)).To(BeFalse())
	})
}
