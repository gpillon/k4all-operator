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
	"bufio"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// The readiness specs (gpillon/k4all-operator#62): what holds each node's
// drain, the answers that let it go, the remediations k4all applies for it
// and puts back after the hop, on a three-node cluster with the real
// CloudNativePG operator. The first worker runs a single-instance
// CloudNativePG cluster on a volume bound to it; the second runs one
// replica under a budget that never lets it go, and a pod no controller
// owns. Run 1 answers with approvals (v2.6.2), run 2 with a mode auto in
// the ClusterConfig (v2.6.3); in run 2 the replica pdb-scale-up adds never
// gets ready, a Retry right after the put-back applies the fix again before
// any cordon while that replica is still terminating (k4all-operator#116),
// it fails again, and another fix is approved instead (k4all-operator#96).
// The specs read only API objects, Events and metrics.

const (
	readinessNamespace = "k4all-e2e-readiness"
	approvalsRelease   = "v2.6.2" // run 1: the fixes are approved
	autoRelease        = "v2.6.3" // run 2: a mode auto in the ClusterConfig

	// CloudNativePG, from its release manifest.
	cnpgVersion  = "1.30.2"
	cnpgManifest = "https://github.com/cloudnative-pg/cloudnative-pg/releases/download/v" + cnpgVersion +
		"/cnpg-" + cnpgVersion + ".yaml"
	cnpgLease = "db9c8771.cnpg.io" // its leader election

	metricsService = "k4all-operator-controller-manager-metrics-service"
	clusterConfig  = "k4all-cluster-config"
	trackInterval  = time.Second

	cnpgMaintenanceWindow = "cnpg-maintenance-window"
	pdbScaleUp            = "pdb-scale-up"
	pdbRelax              = "pdb-relax-for-node"
	acknowledge           = "acknowledge"

	// readyGate is the readiness gate of web's pods in run 2: a pod is
	// Ready once the suite sets its condition, so that the replica
	// pdb-scale-up adds never is.
	readyGate = "e2e.k4all.magesgate.com/ready"
	// webStopSeconds is the grace period of web's pods in run 2, whose
	// container ignores SIGTERM: a pod of web the put-back removes is
	// Terminating that long (k4all-operator#116).
	webStopSeconds = 120
)

// The objects the findings and remediations are about.
var (
	pgRef = k4allv1alpha1.ObjectRef{Group: "postgresql.cnpg.io", Kind: "Cluster",
		Namespace: readinessNamespace, Name: "pg"}
	webRef    = k4allv1alpha1.ObjectRef{Group: "apps", Kind: "Deployment", Namespace: readinessNamespace, Name: "web"}
	webPDBRef = k4allv1alpha1.ObjectRef{Group: "policy", Kind: "PodDisruptionBudget",
		Namespace: readinessNamespace, Name: "web"}
	bareRef = k4allv1alpha1.ObjectRef{Kind: "Pod", Namespace: readinessNamespace, Name: "bare"}
	cuRef   = k4allv1alpha1.ObjectRef{Group: k4allv1alpha1.GroupVersion.Group, Kind: "ClusterUpgrade",
		Name: k4allv1alpha1.ClusterUpgradeName}
)

// resources are the kubectl names of the kinds the remediations change.
var resources = map[string]string{
	"Cluster": "clusters.postgresql.cnpg.io", "Deployment": "deployments.apps", "Pod": "pods",
	"PodDisruptionBudget": "poddisruptionbudgets.policy",
}

// readinessSpecs declares the readiness specs, in the Ordered container of
// the suite: agent and order are set by its BeforeAll.
func readinessSpecs(agent **fakeAgent, order *[]string) {
	s := &readiness{agentp: agent, orderp: order}
	BeforeAll(s.setUp)
	AfterAll(s.tearDown)

	It("reports what holds each node before an upgrade, and a check-readiness request moves no pod", s.preview)

	// Run 1: approvals.
	It("holds the first worker for its database, not cordoned, until an approval", s.heldForTheDatabase)
	It("applies the approved maintenance window on the Cluster, then drains the node", s.appliesTheWindow)
	It("puts the window back once the node is done, before the next node starts", s.restoresTheWindow)
	It("holds the second worker for its budget and its bare pod until both are answered", s.heldForTheBudget)
	It("succeeds with every change put back", s.succeeds(approvalsRelease))

	// Run 2: a mode auto.
	It("applies the window by itself in mode auto, and a new leader finds it on the Cluster", s.appliesAuto)
	It("ignores the approvals of the previous release, and refuses auto where the catalog does not allow it",
		s.ignoresOldApprovals)
	It("goes on once the approvals name the new release", s.approvesAgain)
	It("applies the fix again before any cordon on a Retry, while the replica the put-back removes terminates",
		s.retriesBeforeTheCordon)
	It("holds the second worker with RemediationFailed, not cordoned, when the replica it adds is never ready",
		s.heldByAFailedFix)
	It("applies the other fix once approved, the failed approval still standing, then drains the node",
		s.appliesTheOtherFix)
	It("succeeds again with every change put back", s.succeeds(autoRelease))
}

// readiness is the state the readiness specs share.
type readiness struct {
	agentp *(*fakeAgent)
	orderp *[]string
	// The nodes in upgrade order.
	bootstrap, first, second string
	token                    string
	track                    *tracker
	// The pods of the readiness namespace and their UIDs, before run 1.
	uids map[string]string
}

func (s *readiness) agent() *fakeAgent { return *s.agentp }

func (s *readiness) setUp() {
	order := *s.orderp
	s.bootstrap, s.first, s.second = order[0], order[1], order[2]

	By("installing CloudNativePG " + cnpgVersion + " on the bootstrap node")
	kubectlMustSucceed("apply", "--server-side", "-f", cnpgManifest)
	// On the bootstrap node no worker drain moves it, and the API server
	// reaches its webhook on its own node: it answers every change k4all
	// makes to the Cluster.
	kubectlMustSucceed("patch", "deployment", "-n", "cnpg-system", "cnpg-controller-manager", "--type=strategic", "-p",
		`{"spec":{"template":{"spec":{"nodeSelector":{"node-role.kubernetes.io/control-plane":""},`+
			`"tolerations":[{"key":"node-role.kubernetes.io/control-plane","operator":"Exists","effect":"NoSchedule"}]}}}}`)
	kubectlMustSucceed("rollout", "status", "-n", "cnpg-system", "deployment/cnpg-controller-manager", "--timeout=5m")
	// The rollout is over while the pod the patch replaced still terminates,
	// with the leader lease. A Cluster made then is that pod's: killed after
	// it made the instance's volume and before the initdb Job, it leaves a
	// Cluster its successor never starts (k4all-operator#134).
	Eventually(func(g Gomega) {
		pods, err := kubectl("get", "pods", "-n", "cnpg-system", "-l", "app.kubernetes.io/name=cloudnative-pg",
			"-o", "jsonpath={.items[*].metadata.name}")
		g.Expect(err).NotTo(HaveOccurred(), pods)
		g.Expect(strings.Fields(pods)).To(HaveLen(1), "CloudNativePG operator pods: %s", pods)
		leader, err := kubectl("get", "lease", "-n", "cnpg-system", cnpgLease, "-o", "jsonpath={.spec.holderIdentity}")
		g.Expect(err).NotTo(HaveOccurred(), leader)
		g.Expect(leader).To(HavePrefix(pods+"_"), "the holder of the leader lease")
	}, 2*time.Minute, pollInterval).Should(Succeed())

	By("starting a single-instance cluster on " + s.first)
	s.onlyOn(s.first, func() {
		// The webhook takes a moment to serve after the rollout.
		Eventually(func() error {
			_, err := kubectl("apply", "-f", "test/e2e-upgrade/testdata/readiness-cnpg.yaml")
			return err
		}, 2*time.Minute, pollInterval).Should(Succeed())
		kubectlMustSucceed("wait", "-n", readinessNamespace, "cluster.postgresql.cnpg.io/pg", "--for=condition=Ready",
			"--timeout=10m")
	})
	Expect(podNode("pg-1")).To(Equal(s.first))

	By("running one budgeted replica and a bare pod on " + s.second)
	s.onlyOn(s.second, func() {
		kubectlMustSucceed("apply", "-f", "test/e2e-upgrade/testdata/readiness-apps.yaml")
		kubectlMustSucceed("rollout", "status", "-n", readinessNamespace, "deployment/web", "--timeout=3m")
	})
	s.barePod()
	s.token = kubectlMustSucceed("create", "token", "metrics-reader", "-n", readinessNamespace, "--duration=3h")

	s.track = &tracker{stop: make(chan struct{}), done: make(chan struct{}), paths: map[string][]string{},
		records: map[string][]string{}}
	go s.track.run()
}

func (s *readiness) tearDown() {
	if s.track != nil {
		close(s.track.stop)
		<-s.track.done
		s.track.report()
	}
	if m, err := scrape(s.token); err == nil {
		for _, k := range m.keys() {
			if strings.HasPrefix(k, "k4all_") {
				_, _ = fmt.Fprintf(GinkgoWriter, "metric %s %v\n", k, m[k])
			}
		}
	}
	for _, args := range [][]string{
		{"get", "cluster.postgresql.cnpg.io", "-n", readinessNamespace, "pg", "-o", "yaml"},
		{"get", "pods,jobs,pvc,pdb,deployments", "-n", readinessNamespace, "-o", "wide"},
		{"get", "pods,leases", "-n", "cnpg-system", "-o", "wide"},
		{"get", "events.events.k8s.io", "-n", readinessNamespace, "-o",
			"custom-columns=REASON:.reason,REGARDING:.regarding.name,NOTE:.note"},
		{"get", "events.events.k8s.io", "-n", "default", "-o", "custom-columns=REASON:.reason,NOTE:.note"},
		{"get", "clusterconfig", clusterConfig, "-o", "jsonpath={.status.conditions}"},
		{"logs", "-n", "cnpg-system", "deployment/cnpg-controller-manager", "--tail=50"},
	} {
		out, _ := kubectl(args...)
		_, _ = fmt.Fprintf(GinkgoWriter, "\n=== kubectl %s ===\n%s\n", strings.Join(args, " "), out)
	}
}

// onlyOn runs fn with the other worker cordoned: the pods it starts land on
// node, as the bootstrap node's taint keeps them off it.
func (s *readiness) onlyOn(node string, fn func()) {
	other := s.first
	if node == s.first {
		other = s.second
	}
	kubectlMustSucceed("cordon", other)
	defer kubectlMustSucceed("uncordon", other)
	fn()
}

// barePod starts the pod no controller owns on the second worker.
func (s *readiness) barePod() {
	pod := map[string]interface{}{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]interface{}{"name": bareRef.Name, "namespace": readinessNamespace},
		"spec": map[string]interface{}{
			"nodeName":                      s.second,
			"terminationGracePeriodSeconds": 1,
			"containers": []map[string]interface{}{{
				"name": "sleep", "image": "busybox:1.37", "command": []string{"sleep", "infinity"},
			}},
		},
	}
	applyObject(pod)
	kubectlMustSucceed("wait", "-n", readinessNamespace, "pod/"+bareRef.Name, "--for=condition=Ready", "--timeout=2m")
}

// ── Before the upgrade ──────────────────────────────────────────────────

func (s *readiness) preview() {
	s.uids = podUIDs()
	asked := time.Now().Truncate(time.Second)
	kubectlMustSucceed("annotate", "clusterupgrade", k4allv1alpha1.ClusterUpgradeName,
		k4allv1alpha1.ClusterUpgradeCheckReadinessAnnotation+"=now", "--overwrite")
	var report *k4allv1alpha1.ReadinessReport
	Eventually(func(g Gomega) {
		cu, err := clusterUpgrade()
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(cu.Annotations).NotTo(HaveKey(k4allv1alpha1.ClusterUpgradeCheckReadinessAnnotation))
		g.Expect(cu.Status.Readiness).NotTo(BeNil())
		g.Expect(cu.Status.Readiness.CheckedAt.Time).NotTo(BeTemporally("<", asked))
		report = cu.Status.Readiness
	}, 2*time.Minute, pollInterval).Should(Succeed())

	By("finding the single-instance database on " + s.first + ", the budget and the bare pod on " + s.second)
	Expect(report.DryRun).To(BeTrue(), "the check asked for evicts every pod in dry run")
	db := findingOf(nodeReport(report, s.first).Findings, "CNPGSingleInstance")
	expectDatabaseFinding(db)
	Expect(blocking(nodeReport(report, s.bootstrap).Findings)).To(BeEmpty())
	Expect(blocking(nodeReport(report, s.first).Findings)).To(ConsistOf("CNPGSingleInstance"))
	Expect(blocking(nodeReport(report, s.second).Findings)).To(ConsistOf("BarePod", "PDBNeverAllows"))
	expectBudgetFindings(nodeReport(report, s.second).Findings)

	By("evicting nothing")
	Expect(podUIDs()).To(Equal(s.uids))

	By("counting the findings in k4all_upgrade_findings")
	Eventually(func(g Gomega) {
		m, err := scrape(s.token)
		g.Expect(err).NotTo(HaveOccurred())
		for _, node := range []string{s.first, s.second} {
			g.Expect(m.get("k4all_upgrade_findings", "node", node, "severity", "Blocks")).
				To(BeNumerically("==", nodeReport(report, node).Summary.Blocks), node)
		}
	}, time.Minute, pollInterval).Should(Succeed())
}

// expectDatabaseFinding checks the finding of the single-instance
// CloudNativePG cluster: it blocks, about the Cluster, with its volume
// bound to the node, and offers CloudNativePG's three fixes in mode ask.
func expectDatabaseFinding(f *k4allv1alpha1.Finding) {
	ExpectWithOffset(1, f).NotTo(BeNil())
	ExpectWithOffset(1, f.Severity).To(Equal(k4allv1alpha1.FindingBlocks))
	ExpectWithOffset(1, f.Object).To(Equal(pgRef))
	ExpectWithOffset(1, f.Message).To(ContainSubstring("PDB pg-primary allows no disruption"))
	ExpectWithOffset(1, f.Message).To(ContainSubstring("its volume is bound to this node"))
	ExpectWithOffset(1, options(f)).To(Equal([]string{
		"cnpg-disable-pdb ask " + refText(pgRef), cnpgMaintenanceWindow + " ask " + refText(pgRef),
		"cnpg-add-replica ask " + refText(pgRef),
	}))
}

// expectBudgetFindings checks the findings of the second worker: the
// budget offers one replica more (or the budget relaxed), the bare pod the
// answer that changes nothing.
func expectBudgetFindings(findings []k4allv1alpha1.Finding) {
	budget := findingOf(findings, "PDBNeverAllows")
	ExpectWithOffset(1, budget).NotTo(BeNil())
	ExpectWithOffset(1, budget.Object).To(Equal(webPDBRef))
	ExpectWithOffset(1, options(budget)).To(Equal([]string{
		pdbScaleUp + " ask " + refText(webRef), "pdb-relax-for-node ask " + refText(webPDBRef),
	}))
	bare := findingOf(findings, "BarePod")
	ExpectWithOffset(1, bare).NotTo(BeNil())
	ExpectWithOffset(1, bare.Severity).To(Equal(k4allv1alpha1.FindingBlocks))
	ExpectWithOffset(1, bare.Object).To(Equal(bareRef))
	ExpectWithOffset(1, options(bare)).To(Equal([]string{acknowledge + " ask " + refText(bareRef)}))
}

// ── Run 1: approvals ────────────────────────────────────────────────────

func (s *readiness) heldForTheDatabase() {
	s.track.reset()
	kubectlMustSucceed("patch", "clusterupgrade", k4allv1alpha1.ClusterUpgradeName, "--type=merge", "-p",
		`{"spec":{"targetRelease":"`+approvalsRelease+`","drain":{"timeoutMinutes":5,"settleMinutes":1}}}`)

	By("upgrading the bootstrap node, which nothing holds, then holding " + s.first)
	var held k4allv1alpha1.NodeUpgradeStatus
	Eventually(func(g Gomega) {
		cu := s.running(g)
		g.Expect(nodeStatus(cu, s.bootstrap).Release).To(Equal(approvalsRelease))
		held = nodeStatus(cu, s.first)
		g.Expect(held.Phase).To(Equal(k4allv1alpha1.NodeUpgradePending))
		g.Expect(held.Reason).To(Equal(k4allv1alpha1.NodeReasonWaitingForApproval), held.Message)
		blocked := meta.FindStatusCondition(cu.Status.Conditions, k4allv1alpha1.ConditionBlocked)
		g.Expect(blocked).NotTo(BeNil())
		g.Expect(blocked.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(blocked.Reason).To(Equal(string(k4allv1alpha1.NodeReasonWaitingForApproval)))
		g.Expect(cu.Status.Readiness.DryRun).To(BeTrue())
	}, 10*time.Minute, pollInterval).Should(Succeed())
	Expect(held.Blockers).To(HaveLen(1))
	expectDatabaseFinding(&held.Blockers[0])
	// The approval comes once the tracker has seen the node held too.
	Eventually(func() []string { return s.track.path(s.first) }, time.Minute, trackInterval).
		Should(ContainElement("Pending/WaitingForApproval"))
	Expect(cordoned(s.first)).To(BeFalse(), "%s is cordoned while it waits for an approval", s.first)
	Expect(s.agent().hopsTo(approvalsRelease)).To(HaveLen(1))

	By("evicting nothing to find it: the dry run of the primary is refused by its budget")
	Expect(podUIDs()).To(Equal(s.uids))

	By("telling it on the node, in Events and in the metrics")
	verdict := drainReadiness(s.first)
	Expect(verdict.Release).To(Equal(approvalsRelease))
	Expect(verdict.Blocks).To(BeNumerically("==", 1))
	Expect(verdict.First).To(ContainElement(HavePrefix("CNPGSingleInstance " + pgRef.Namespace + "/pg: ")))
	s.expectEvent("DrainBlocked", pgRef, "node "+s.first+": CNPGSingleInstance")
	s.expectEvent("DrainBlocked", cuRef, "node "+s.first+": CNPGSingleInstance")
	s.expectMetrics(map[string]float64{
		series("k4all_upgrade_node_blocked", "node", s.first, "reason", "WaitingForApproval"):  1,
		series("k4all_upgrade_node_blocked", "node", s.second, "reason", "WaitingForApproval"): 0,
		upgradeRemediations: 0,
	})
}

func (s *readiness) appliesTheWindow() {
	By("approving " + cnpgMaintenanceWindow + " for the Cluster, for " + approvalsRelease)
	s.approve(k4allv1alpha1.RemediationApproval{Remediation: cnpgMaintenanceWindow, Target: pgRef,
		Decision: k4allv1alpha1.ApprovalApply, Release: approvalsRelease})

	By("writing the window and its record on the Cluster")
	rec := s.expectRecord(cnpgMaintenanceWindow, pgRef, s.first, approvalsRelease, k4allv1alpha1.RemediationByApproval)
	window := s.window()
	Expect(window).To(HaveKeyWithValue("inProgress", true))
	Expect(window).To(HaveKeyWithValue("reusePVC", true))
	s.expectEvent("RemediationApplied", pgRef, cnpgMaintenanceWindow+" on Cluster "+refName(pgRef)+" (approval)")
	s.expectEvent("RemediationApplied", cuRef, "node "+s.first+", hop "+approvalsRelease+": "+cnpgMaintenanceWindow)

	By("cordoning " + s.first + " once CloudNativePG dropped the primary's budget")
	Eventually(func() bool { return exists("pdb", "pg-primary") }, 3*time.Minute, pollInterval).Should(BeFalse())
	Eventually(func(g Gomega) {
		g.Expect(recordStatus(s.running(g), rec.ID).Phase).To(Equal(k4allv1alpha1.RemediationApplied))
	}, 3*time.Minute, pollInterval).Should(Succeed())
	s.expectMetrics(map[string]float64{upgradeRemediations: 1})

	By("draining it: the instance waits for the node, its volume bound there")
	hop := s.hopOf(approvalsRelease, s.first)
	Expect(hop.cordoned).To(BeTrue())
	Expect(hop.podsLeft).To(BeEmpty(), "pods left on %s at its hop", s.first)
	Expect(hop.unscheduled).To(ContainElement(readinessNamespace + "/pg-1"))
	s.expectPath(s.first, "Pending/WaitingForApproval", "Pending/Remediating", "Draining/")
}

func (s *readiness) restoresTheWindow() {
	By("putting the window back once " + s.first + " is done with its hop")
	rec := s.recordFor(cnpgMaintenanceWindow, s.first, approvalsRelease)
	Eventually(func(g Gomega) {
		cu := s.running(g)
		n := nodeStatus(cu, s.first)
		g.Expect(n.Phase).To(Equal(k4allv1alpha1.NodeUpgradeDone))
		g.Expect(n.Release).To(Equal(approvalsRelease))
		g.Expect(recordStatus(cu, rec.ID).Phase).To(Equal(k4allv1alpha1.RemediationRestored),
			"%+v", recordStatus(cu, rec.ID))
	}, 10*time.Minute, pollInterval).Should(Succeed())
	Expect(cordoned(s.first)).To(BeFalse())
	Expect(s.window()).NotTo(HaveKeyWithValue("inProgress", true))
	Expect(exists("pdb", "pg-primary")).To(BeTrue(), "CloudNativePG gives the primary its budget again")
	Expect(jsonField(pgRef, "{.status.readyInstances}")).To(Equal("1"))
	s.expectClean(pgRef)
	s.expectEvent("RemediationRestored", pgRef, cnpgMaintenanceWindow+" on Cluster "+refName(pgRef))
	s.expectEvent("RemediationRestored", cuRef, "node "+s.first+", hop "+approvalsRelease+": "+cnpgMaintenanceWindow)

	By("starting " + s.second + " only once the window is back")
	s.expectPath(s.first, "Upgrading/", "Done/Restoring", "Done/")
	Expect(s.track.violations()).To(BeEmpty())
}

func (s *readiness) heldForTheBudget() {
	By("holding " + s.second + " for its budget and its bare pod")
	held := s.heldSecond()
	Expect(held.Reason).To(Equal(k4allv1alpha1.NodeReasonDrainBlocked),
		"the bare pod has no fix to approve, only an answer: the node is DrainBlocked")
	s.expectMetrics(map[string]float64{
		series("k4all_upgrade_node_blocked", "node", s.second, "reason", "DrainBlocked"): 1,
		upgradeRemediations: 0,
	})
	s.expectEvent("DrainBlocked", bareRef, "node "+s.second+": BarePod")

	By("approving one replica more for the Deployment, and accepting that the drain deletes the bare pod")
	s.approve(k4allv1alpha1.RemediationApproval{Remediation: pdbScaleUp, Target: webRef,
		Decision: k4allv1alpha1.ApprovalApply, Release: approvalsRelease},
		k4allv1alpha1.RemediationApproval{Remediation: acknowledge, Target: bareRef, Node: s.second,
			Decision: k4allv1alpha1.ApprovalAccept, Release: approvalsRelease})
	s.expectScaledThenBack(approvalsRelease, k4allv1alpha1.RemediationByApproval)
}

// heldSecond waits until the second worker is held, not cordoned, by its
// budget and its bare pod.
func (s *readiness) heldSecond() k4allv1alpha1.NodeUpgradeStatus {
	var held k4allv1alpha1.NodeUpgradeStatus
	Eventually(func(g Gomega) {
		held = nodeStatus(s.running(g), s.second)
		g.Expect(held.Phase).To(Equal(k4allv1alpha1.NodeUpgradePending))
		g.Expect(blocking(held.Blockers)).To(ConsistOf("BarePod", "PDBNeverAllows"), held.Message)
	}, 10*time.Minute, pollInterval).Should(Succeed())
	expectBudgetFindings(held.Blockers)
	Expect(cordoned(s.second)).To(BeFalse(), "%s is cordoned while it is held", s.second)
	return held
}

// expectScaledThenBack follows pdb-scale-up on the second worker: one
// replica more and its record on the Deployment, the drain (the bare pod
// deleted), and after the hop the count and the Deployment as they were.
func (s *readiness) expectScaledThenBack(release string, by k4allv1alpha1.RemediationTrigger) {
	rec := s.expectRecord(pdbScaleUp, webRef, s.second, release, by)
	Eventually(func() string { return jsonField(webRef, "{.spec.replicas}") }, time.Minute, pollInterval).
		Should(Equal("2"))
	s.expectEvent("RemediationApplied", webRef, pdbScaleUp+" on Deployment "+refName(webRef)+" ("+string(by)+")")

	hop := s.hopOf(release, s.second)
	Expect(hop.cordoned).To(BeTrue())
	Expect(hop.podsLeft).To(BeEmpty(), "pods left on %s at its hop", s.second)
	Expect(exists("pod", bareRef.Name)).To(BeFalse(), "the drain deleted the bare pod")

	By("putting the replica count back after the hop")
	Eventually(func() string { return jsonField(webRef, "{.spec.replicas}") }, 5*time.Minute, pollInterval).
		Should(Equal("1"))
	s.expectClean(webRef)
	s.expectEvent("RemediationRestored", webRef, pdbScaleUp+" on Deployment "+refName(webRef))
	Eventually(func() []string { return s.track.record(rec) }, time.Minute, trackInterval).
		Should(containInOrder("Applied", "Restoring"))
}

// succeeds checks the end of an upgrade to release: every node there,
// uncordoned, in order, and every change put back.
func (s *readiness) succeeds(release string) func() {
	return func() {
		Eventually(func(g Gomega) {
			cu := s.running(g)
			g.Expect(cu.Status.Phase).To(Equal(k4allv1alpha1.ClusterUpgradeSucceeded), cu.Status.Message)
			// A record done shows its final phase in the status that ends
			// the upgrade, and goes at the next reconcile.
			for _, r := range cu.Status.Remediations {
				g.Expect(r.Phase).To(BeElementOf(k4allv1alpha1.RemediationRestored, k4allv1alpha1.RemediationSuperseded),
					"%+v", r)
			}
			g.Expect(meta.IsStatusConditionTrue(cu.Status.Conditions, k4allv1alpha1.ConditionBlocked)).To(BeFalse())
		}, 10*time.Minute, pollInterval).Should(Succeed())
		hops := s.agent().hopsTo(release)
		got := make([]string, 0, len(hops))
		for _, h := range hops {
			got = append(got, h.node)
			Expect(h.otherTargets).To(BeEmpty(), "%s started %s while other nodes had a hop", h.node, h.release)
		}
		Expect(got).To(Equal([]string{s.bootstrap, s.first, s.second}))
		for _, n := range []string{s.bootstrap, s.first, s.second} {
			Expect(cordoned(n)).To(BeFalse(), "%s left cordoned", n)
		}
		want := map[string]float64{upgradeRemediations: 0}
		for _, n := range []string{s.first, s.second} {
			for _, reason := range []string{"DrainBlocked", "WaitingForApproval", "Remediating", "Restoring"} {
				want[series("k4all_upgrade_node_blocked", "node", n, "reason", reason)] = 0
			}
		}
		s.expectMetrics(want)
		Expect(s.track.violations()).To(BeEmpty())
	}
}

// ── Run 2: a mode auto ──────────────────────────────────────────────────

func (s *readiness) appliesAuto() {
	By("putting the replica, gated, and a new bare pod back on " + s.second)
	s.gatedWebOn(s.second)
	s.barePod()

	By("setting " + cnpgMaintenanceWindow + " to auto in the ClusterConfig")
	kubectlMustSucceed("apply", "-f", "test/e2e-upgrade/testdata/readiness-config.yaml")
	Eventually(func() string { return unknownRemediation().Reason }, 3*time.Minute, pollInterval).Should(Equal("Known"))

	By("upgrading to " + autoRelease + ": the window is applied without an approval")
	s.track.reset()
	// The first worker's hop waits, so that the operator stops in the
	// middle of it.
	s.agent().hold(s.first)
	kubectlMustSucceed("patch", "clusterupgrade", k4allv1alpha1.ClusterUpgradeName, "--type=merge",
		"-p", `{"spec":{"targetRelease":"`+autoRelease+`"}}`)
	rec := s.expectRecord(cnpgMaintenanceWindow, pgRef, s.first, autoRelease, k4allv1alpha1.RemediationByAuto)
	s.expectEvent("RemediationApplied", pgRef, cnpgMaintenanceWindow+" on Cluster "+refName(pgRef)+" (auto)")
	Eventually(func(g Gomega) {
		g.Expect(nodeStatus(s.running(g), s.first).Phase).To(Equal(k4allv1alpha1.NodeUpgradeUpgrading))
	}, 5*time.Minute, pollInterval).Should(Succeed())

	By("stopping the operator, emptying status.remediations, starting it again: it reads the record on the Cluster")
	kubectlMustSucceed("scale", "deployment", "-n", operatorNamespace, operatorName, "--replicas=0")
	Eventually(func() (string, error) {
		return kubectl("get", "pods", "-n", operatorNamespace, "-l", "control-plane=controller-manager", "-o", "name")
	}, 2*time.Minute, pollInterval).Should(BeEmpty())
	kubectlMustSucceed("patch", "clusterupgrade", k4allv1alpha1.ClusterUpgradeName, "--subresource=status",
		"--type=merge", "-p", `{"status":{"remediations":null}}`)
	cu, err := clusterUpgrade()
	Expect(err).NotTo(HaveOccurred())
	Expect(cu.Status.Remediations).To(BeEmpty())
	kubectlMustSucceed("scale", "deployment", "-n", operatorNamespace, operatorName, "--replicas=1")
	kubectlMustSucceed("rollout", "status", "-n", operatorNamespace, "deployment/"+operatorName, "--timeout=3m")
	Eventually(func(g Gomega) {
		got := recordStatus(s.running(g), rec.ID)
		g.Expect(got.By).To(Equal(k4allv1alpha1.RemediationByAuto))
		g.Expect(got.Phase).To(Equal(k4allv1alpha1.RemediationApplied))
	}, 3*time.Minute, pollInterval).Should(Succeed())
	s.agent().release(s.first)

	By("putting the window back after the hop")
	Eventually(func(g Gomega) {
		g.Expect(recordStatus(s.running(g), rec.ID).Phase).To(Equal(k4allv1alpha1.RemediationRestored))
	}, 10*time.Minute, pollInterval).Should(Succeed())
	Expect(s.window()).NotTo(HaveKeyWithValue("inProgress", true))
	s.expectClean(pgRef)
	s.expectPath(s.first, "Pending/Remediating", "Draining/", "Upgrading/", "Done/Restoring", "Done/")
	Expect(s.track.path(s.first)).NotTo(ContainElement(HaveSuffix("/WaitingForApproval")),
		"%s waited for an approval", s.first)
}

func (s *readiness) ignoresOldApprovals() {
	By("holding " + s.second + ": the approvals of run 1 name " + approvalsRelease)
	s.heldSecond()
	Expect(jsonField(webRef, "{.spec.replicas}")).To(Equal("1"))

	By("refusing " + pdbScaleUp + ": auto, which its catalog entry does not allow")
	kubectlMustSucceed("patch", "clusterconfig", clusterConfig, "--type=merge", "-p",
		`{"spec":{"upgrades":{"remediations":{"`+pdbScaleUp+`":"auto"}}}}`)
	Eventually(func(g Gomega) {
		cond := unknownRemediation()
		g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(cond.Reason).To(Equal(k4allv1alpha1.ReasonAutoNotAllowed))
		g.Expect(cond.Message).To(ContainSubstring(pdbScaleUp))
	}, 3*time.Minute, pollInterval).Should(Succeed())
	checked := time.Now()
	Eventually(func(g Gomega) {
		cu := s.running(g)
		g.Expect(cu.Status.Readiness.CheckedAt.Time).To(BeTemporally(">", checked))
	}, 2*time.Minute, pollInterval).Should(Succeed())
	Consistently(func(g Gomega) {
		cu := s.running(g)
		held := nodeStatus(cu, s.second)
		g.Expect(held.Phase).To(Equal(k4allv1alpha1.NodeUpgradePending))
		g.Expect(options(findingOf(held.Blockers, "PDBNeverAllows"))).
			To(ContainElement(pdbScaleUp + " ask " + refText(webRef)))
		for _, r := range cu.Status.Remediations {
			if r.Hop == autoRelease {
				g.Expect(r.Node).NotTo(Equal(s.second), "a record for %s: %+v", s.second, r)
			}
		}
		g.Expect(jsonField(webRef, "{.spec.replicas}")).To(Equal("1"))
	}, 40*time.Second, pollInterval).Should(Succeed())
	Expect(cordoned(s.second)).To(BeFalse())
}

func (s *readiness) approvesAgain() {
	s.approve(k4allv1alpha1.RemediationApproval{Remediation: pdbScaleUp, Target: webRef,
		Decision: k4allv1alpha1.ApprovalApply, Release: autoRelease},
		k4allv1alpha1.RemediationApproval{Remediation: acknowledge, Target: bareRef, Node: s.second,
			Decision: k4allv1alpha1.ApprovalAccept, Release: autoRelease})
	s.expectRecord(pdbScaleUp, webRef, s.second, autoRelease, k4allv1alpha1.RemediationByApproval)
	Eventually(func() string { return jsonField(webRef, "{.spec.replicas}") }, time.Minute, pollInterval).
		Should(Equal("2"))
	s.expectEvent("RemediationApplied", webRef, pdbScaleUp+" on Deployment "+refName(webRef)+" (approval)")
}

// retriesBeforeTheCordon (k4all-operator#116): the replica pdb-scale-up adds
// never gets ready; after the entry's ready timeout k4all puts the count
// back, and that replica stays Terminating for webStopSeconds (its
// container ignores SIGTERM). A Retry of the failed fix comes meanwhile,
// seconds after the put-back. It drops the failed record, and the fix,
// still approved, must be applied again before the node is cordoned, not
// during its drain. The fix is not let take effect: it fails again
// (heldByAFailedFix).
func (s *readiness) retriesBeforeTheCordon() {
	By("finding the replica " + pdbScaleUp + " added: the pod of web that is not ready")
	extra := unreadyWebPod()

	By("waiting out the ready timeout of " + pdbScaleUp + ", then for the count put back")
	rec := s.recordFor(pdbScaleUp, s.second, autoRelease)
	Eventually(func(g Gomega) {
		got := recordStatus(s.running(g), rec.ID)
		g.Expect(got.Phase).To(Equal(k4allv1alpha1.RemediationFailed), "%+v", got)
	}, 15*time.Minute, trackInterval).Should(Succeed())
	// A Retry read while the record is still on its target drops nothing.
	Eventually(func(g Gomega) {
		g.Expect(jsonField(webRef, "{.spec.replicas}")).To(Equal("1"))
		u := object(g, webRef)
		g.Expect(u.GetLabels()).NotTo(HaveKey(k4allv1alpha1.RemediatedLabel))
		g.Expect(u.GetAnnotations()).NotTo(HaveKey(k4allv1alpha1.RemediationsAnnotation))
	}, 2*time.Minute, trackInterval).Should(Succeed())
	putBack := time.Now()

	By("sending Retry for the failed fix while " + extra + " is still terminating")
	// The ReplicaSet deletes the replica a moment after the count is back.
	Eventually(func(g Gomega) {
		p := webPod(extra)
		if p == nil {
			StopTrying(extra + " is gone before the Retry: no window to test").Now()
		}
		g.Expect(p.DeletionTimestamp).NotTo(BeNil(), "%s is not terminating: the put-back removed another pod", extra)
	}, 30*time.Second, trackInterval).Should(Succeed())
	logBudget("before the Retry", extra)
	cu, err := clusterUpgrade()
	Expect(err).NotTo(HaveOccurred())
	Expect(nodeStatus(cu, s.second).Phase).To(Equal(k4allv1alpha1.NodeUpgradePending), "%s before the Retry", s.second)
	Expect(cordoned(s.second)).To(BeFalse(), "%s cordoned before the Retry", s.second)
	kubectlMustSucceed("annotate", "clusterupgrade", k4allv1alpha1.ClusterUpgradeName,
		k4allv1alpha1.ClusterUpgradeRetryRemediationAnnotation+"="+rec.ID, "--overwrite")
	_, _ = fmt.Fprintf(GinkgoWriter, "Retry of %s sent %s after the put-back\n", rec.ID,
		time.Since(putBack).Round(time.Second))

	By("reading the Retry while " + extra + " is still terminating")
	Eventually(func(g Gomega) {
		cu := s.running(g)
		s.notDrained(g, cu, "once the Retry was sent")
		g.Expect(cu.Annotations).NotTo(HaveKey(k4allv1alpha1.ClusterUpgradeRetryRemediationAnnotation))
	}, time.Minute, trackInterval).Should(Succeed())
	logBudget("once the operator read the Retry", extra)
	p := webPod(extra)
	Expect(p).NotTo(BeNil(), "%s gone once the operator read the Retry: the spec proves nothing", extra)
	Expect(p.DeletionTimestamp).NotTo(BeNil(),
		"%s no longer terminating once the operator read the Retry: the spec proves nothing", extra)
	s.logSecond()

	By("applying the fix again, " + s.second + " not cordoned")
	Eventually(func(g Gomega) {
		cu := s.running(g)
		s.notDrained(g, cu, "before the retried fix was applied again")
		got := recordStatus(cu, rec.ID)
		g.Expect(got.Phase).To(BeElementOf(k4allv1alpha1.RemediationApplying, k4allv1alpha1.RemediationApplied), "%+v", got)
		g.Expect(jsonField(webRef, "{.spec.replicas}")).To(Equal("2"))
	}, 2*time.Minute, trackInterval).Should(Succeed())
	s.logSecond()
	Consistently(func(g Gomega) {
		cu := s.running(g)
		s.notDrained(g, cu, "while the retried fix is awaited")
		g.Expect(nodeStatus(cu, s.second).Phase).To(Equal(k4allv1alpha1.NodeUpgradePending))
	}, 20*time.Second, trackInterval).Should(Succeed())
	Expect(s.track.path(s.second)).NotTo(ContainElement(HavePrefix(string(k4allv1alpha1.NodeUpgradeDraining) + "/")))
}

// notDrained stops g once the second worker is cordoned, or draining or in
// its hop: its drain started before the fix it waits for
// (k4all-operator#116).
func (s *readiness) notDrained(g Gomega, cu *k4allv1alpha1.ClusterUpgrade, when string) {
	n := &corev1.Node{}
	g.Expect(getJSON(n, "get", "node", s.second)).To(Succeed())
	st := nodeStatus(cu, s.second)
	if !n.Spec.Unschedulable && st.Phase != k4allv1alpha1.NodeUpgradeDraining &&
		st.Phase != k4allv1alpha1.NodeUpgradeUpgrading {
		return
	}
	s.logSecond()
	StopTrying(fmt.Sprintf("%s %s: cordoned %v, phase %s/%s, blockers %v: its drain started before the approved "+
		"fix was applied again (k4all-operator#116)", s.second, when, n.Spec.Unschedulable, st.Phase, st.Reason,
		blocking(st.Blockers))).Now()
}

// logSecond writes the second worker's status, its findings in the last
// readiness report and the record of pdb-scale-up.
func (s *readiness) logSecond() {
	cu, err := clusterUpgrade()
	if err != nil {
		_, _ = fmt.Fprintf(GinkgoWriter, "ClusterUpgrade: %v\n", err)
		return
	}
	st := nodeStatus(cu, s.second)
	_, _ = fmt.Fprintf(GinkgoWriter, "%s: phase %s/%s, message %q\n", s.second, st.Phase, st.Reason, st.Message)
	for _, f := range st.Blockers {
		_, _ = fmt.Fprintf(GinkgoWriter, "  blocker %s %s: %s\n", f.Kind, refText(f.Object), f.Message)
	}
	if cu.Status.Readiness != nil {
		_, _ = fmt.Fprintf(GinkgoWriter, "  report checked at %s (dry run %v)\n",
			cu.Status.Readiness.CheckedAt.Format(time.RFC3339), cu.Status.Readiness.DryRun)
		for _, f := range nodeReport(cu.Status.Readiness, s.second).Findings {
			_, _ = fmt.Fprintf(GinkgoWriter, "  finding %s %s %s: %s\n", f.Severity, f.Kind, refText(f.Object), f.Message)
		}
	}
	for _, r := range cu.Status.Remediations {
		if r.Remediation == pdbScaleUp && r.Node == s.second {
			_, _ = fmt.Fprintf(GinkgoWriter, "  record %s %s: %s\n", r.ID, r.Phase, r.Message)
		}
	}
}

// logBudget writes the status of web's budget and its pods, extra among
// them: the disruption controller's arithmetic while extra terminates.
func logBudget(when, extra string) {
	b := &policyv1.PodDisruptionBudget{}
	if err := getJSON(b, "get", "pdb", webPDBRef.Name, "-n", readinessNamespace); err != nil {
		_, _ = fmt.Fprintf(GinkgoWriter, "budget %s %s: %v\n", webPDBRef.Name, when, err)
		return
	}
	st := b.Status
	_, _ = fmt.Fprintf(GinkgoWriter, "budget %s %s: expectedPods %d, currentHealthy %d, desiredHealthy %d, "+
		"disruptionsAllowed %d (observedGeneration %d, generation %d)\n", webPDBRef.Name, when, st.ExpectedPods,
		st.CurrentHealthy, st.DesiredHealthy, st.DisruptionsAllowed, st.ObservedGeneration, b.Generation)
	pods := &corev1.PodList{}
	if err := getJSON(pods, "get", "pods", "-n", readinessNamespace, "-l", "app=web"); err != nil {
		return
	}
	for _, p := range pods.Items {
		_, _ = fmt.Fprintf(GinkgoWriter, "  pod %s on %s: phase %s, ready %v, terminating %v, extra %v\n", p.Name,
			p.Spec.NodeName, p.Status.Phase, podReady(p), p.DeletionTimestamp != nil, p.Name == extra)
	}
}

// unreadyWebPod waits for the one running pod of web that is not Ready nor
// being deleted, the replica pdb-scale-up added, and names it.
func unreadyWebPod() string {
	var name string
	EventuallyWithOffset(1, func(g Gomega) {
		pods := &corev1.PodList{}
		g.Expect(getJSON(pods, "get", "pods", "-n", readinessNamespace, "-l", "app=web")).To(Succeed())
		var unready []string
		for _, p := range pods.Items {
			if p.DeletionTimestamp == nil && !podReady(p) {
				g.Expect(p.Status.Phase).To(Equal(corev1.PodRunning), "pod %s", p.Name)
				g.Expect(p.Spec.TerminationGracePeriodSeconds).To(HaveValue(BeNumerically("==", webStopSeconds)),
					"pod %s", p.Name)
				unready = append(unready, p.Name)
			}
		}
		g.Expect(unready).To(HaveLen(1), "pods of web not ready")
		name = unready[0]
	}, 2*time.Minute, trackInterval).Should(Succeed())
	return name
}

func podReady(p corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// webPod is the pod name of the readiness namespace, nil once it is gone.
func webPod(name string) *corev1.Pod {
	p := &corev1.Pod{}
	out, err := kubectl("get", "pod", name, "-n", readinessNamespace, "--ignore-not-found", "-o", "json")
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), out)
	if out == "" {
		return nil
	}
	ExpectWithOffset(1, json.Unmarshal([]byte(out), p)).To(Succeed())
	return p
}

// heldByAFailedFix: the replica pdb-scale-up adds never gets ready (its
// readiness gate is never set). After the entry's ready timeout k4all puts
// the count back and holds the node, not cordoned, with a RemediationFailed
// finding, as when the write is refused; the fix is not applied again.
func (s *readiness) heldByAFailedFix() {
	By("waiting out the ready timeout of " + pdbScaleUp)
	rec := s.recordFor(pdbScaleUp, s.second, autoRelease)
	Eventually(func(g Gomega) {
		got := recordStatus(s.running(g), rec.ID)
		g.Expect(got.Phase).To(Equal(k4allv1alpha1.RemediationFailed))
		g.Expect(got.Message).To(HavePrefix("apply failed: not ready after 10 minutes"))
	}, 15*time.Minute, pollInterval).Should(Succeed())

	By("holding " + s.second + " with RemediationFailed, the count put back")
	Eventually(func(g Gomega) {
		held := nodeStatus(s.running(g), s.second)
		g.Expect(held.Phase).To(Equal(k4allv1alpha1.NodeUpgradePending))
		g.Expect(held.Reason).To(Equal(k4allv1alpha1.NodeReasonDrainBlocked))
		f := findingOf(held.Blockers, "RemediationFailed")
		g.Expect(f).NotTo(BeNil(), "blockers %+v", held.Blockers)
		g.Expect(f.Object).To(Equal(webRef))
		g.Expect(f.Message).To(HavePrefix(pdbScaleUp + " failed: not ready after 10 minutes"))
		g.Expect(options(f)).To(ConsistOf(HavePrefix(pdbScaleUp + " ")))
	}, 2*time.Minute, pollInterval).Should(Succeed())
	Eventually(func() string { return jsonField(webRef, "{.spec.replicas}") }, 2*time.Minute, pollInterval).
		Should(Equal("1"))
	s.expectClean(webRef)
	s.expectEvent("RemediationFailed", webRef, pdbScaleUp+" on Deployment "+refName(webRef))
	Consistently(func(g Gomega) {
		held := nodeStatus(s.running(g), s.second)
		g.Expect(held.Phase).To(Equal(k4allv1alpha1.NodeUpgradePending))
		g.Expect(findingOf(held.Blockers, "RemediationFailed")).NotTo(BeNil())
		g.Expect(jsonField(webRef, "{.spec.replicas}")).To(Equal("1"), "the failed fix applied again")
	}, 40*time.Second, pollInterval).Should(Succeed())
	Expect(cordoned(s.second)).To(BeFalse())
	Expect(s.track.violations()).To(BeEmpty())
}

// appliesTheOtherFix: an Apply approval of the budget's other fix, with the
// failed one's still there, applies it; the node drains, and the budget is
// put back after the hop.
func (s *readiness) appliesTheOtherFix() {
	By("approving " + pdbRelax + ", the approval of " + pdbScaleUp + " still standing")
	s.approve(k4allv1alpha1.RemediationApproval{Remediation: pdbRelax, Target: webPDBRef,
		Decision: k4allv1alpha1.ApprovalApply, Release: autoRelease})
	rec := s.expectRecord(pdbRelax, webPDBRef, s.second, autoRelease, k4allv1alpha1.RemediationByApproval)
	hop := s.hopOf(autoRelease, s.second)
	Expect(hop.cordoned).To(BeTrue())
	Expect(hop.podsLeft).To(BeEmpty(), "pods left on %s at its hop", s.second)
	Expect(exists("pod", bareRef.Name)).To(BeFalse(), "the drain deleted the bare pod")

	// The node is the last of the upgrade: the status that ends it shows
	// the record Restored, and the next reconcile takes the record out. A
	// poll may see it Restored or not at all; the Event stays.
	By("putting the budget back after the hop")
	Eventually(func(g Gomega) {
		g.Expect(recordStatus(s.running(g), rec.ID).Phase).To(
			BeElementOf(k4allv1alpha1.RemediationRestored, k4allv1alpha1.RemediationPhase("")))
	}, 10*time.Minute, pollInterval).Should(Succeed())
	s.expectEvent("RemediationRestored", cuRef, "node "+s.second+", hop "+autoRelease+": "+pdbRelax)
	s.expectClean(webPDBRef)
	Expect(jsonField(webPDBRef, "{.spec.minAvailable}")).To(Equal("1"))
	s.expectPath(s.second, "Pending/Remediating", "Pending/DrainBlocked", "Pending/Remediating", "Draining/")
}

// gatedWebOn rolls web out again on node with the readiness gate, and sets
// the gate of its new pod: that one is Ready, a replica added later is not.
// Its container ignores SIGTERM, with a grace period of webStopSeconds: a
// pod of web being deleted stays Terminating that long.
func (s *readiness) gatedWebOn(node string) {
	s.onlyOn(node, func() {
		kubectlMustSucceed("patch", "deployment", "web", "-n", readinessNamespace, "--type=strategic", "-p",
			`{"spec":{"template":{"spec":{"readinessGates":[{"conditionType":"`+readyGate+`"}],`+
				`"terminationGracePeriodSeconds":`+strconv.Itoa(webStopSeconds)+`,`+
				`"containers":[{"name":"sleep","command":["sh","-c","trap '' TERM; while true; do sleep 5; done"]}]}}}}`)
		var pod string
		Eventually(func(g Gomega) {
			pods := &corev1.PodList{}
			g.Expect(getJSON(pods, "get", "pods", "-n", readinessNamespace, "-l", "app=web")).To(Succeed())
			pod = ""
			for _, p := range pods.Items {
				if p.DeletionTimestamp == nil && len(p.Spec.ReadinessGates) > 0 && p.Status.Phase == corev1.PodRunning {
					pod = p.Name
				}
			}
			g.Expect(pod).NotTo(BeEmpty(), "no gated pod of web running")
		}, 3*time.Minute, pollInterval).Should(Succeed())
		kubectlMustSucceed("patch", "pod", pod, "-n", readinessNamespace, "--subresource=status", "--type=strategic", "-p",
			`{"status":{"conditions":[{"type":"`+readyGate+`","status":"True"}]}}`)
		kubectlMustSucceed("rollout", "status", "-n", readinessNamespace, "deployment/web", "--timeout=3m")
	})
	Expect(podNodeOf("app=web")).To(Equal(node))
}

// podNodeOf is the node of the one pod of the readiness namespace with
// selector that is not being deleted.
func podNodeOf(selector string) string {
	pods := &corev1.PodList{}
	ExpectWithOffset(1, getJSON(pods, "get", "pods", "-n", readinessNamespace, "-l", selector)).To(Succeed())
	var nodes []string
	for _, p := range pods.Items {
		if p.DeletionTimestamp == nil {
			nodes = append(nodes, p.Spec.NodeName)
		}
	}
	ExpectWithOffset(1, nodes).To(HaveLen(1), "pods of %s", selector)
	return nodes[0]
}

// ── Checks ──────────────────────────────────────────────────────────────

// running reads the ClusterUpgrade, and stops trying once it failed.
func (s *readiness) running(g Gomega) *k4allv1alpha1.ClusterUpgrade {
	cu, err := clusterUpgrade()
	g.Expect(err).NotTo(HaveOccurred())
	if cu.Status.Phase == k4allv1alpha1.ClusterUpgradeFailed {
		StopTrying("the upgrade failed: " + cu.Status.Message).Now()
	}
	return cu
}

// approve adds approvals to spec.approvals.
func (s *readiness) approve(approvals ...k4allv1alpha1.RemediationApproval) {
	cu, err := clusterUpgrade()
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	patch, err := json.Marshal(map[string]interface{}{"spec": map[string]interface{}{
		"approvals": append(cu.Spec.Approvals, approvals...)}})
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	kubectlMustSucceed("patch", "clusterupgrade", k4allv1alpha1.ClusterUpgradeName, "--type=merge", "-p", string(patch))
}

// recordFor is the record of remediation for node and hop in
// status.remediations; it fails when there is none.
func (s *readiness) recordFor(remediation, node, hop string) k4allv1alpha1.RemediationRecordStatus {
	cu, err := clusterUpgrade()
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	for _, r := range cu.Status.Remediations {
		if r.Remediation == remediation && r.Node == node && r.Hop == hop {
			return r
		}
	}
	Fail(fmt.Sprintf("no record of %s for %s in hop %s: %+v", remediation, node, hop, cu.Status.Remediations))
	return k4allv1alpha1.RemediationRecordStatus{}
}

// expectRecord waits for the record of remediation on target, for node and
// hop, in status.remediations and on the target: the label, the record in
// the annotation (by), the field manager k4all-remediation.
func (s *readiness) expectRecord(remediation string, target k4allv1alpha1.ObjectRef, node, hop string,
	by k4allv1alpha1.RemediationTrigger) k4allv1alpha1.RemediationRecordStatus {
	var rec k4allv1alpha1.RemediationRecordStatus
	EventuallyWithOffset(1, func(g Gomega) {
		cu := s.running(g)
		found := false
		for _, r := range cu.Status.Remediations {
			if r.Remediation == remediation && r.Node == node && r.Hop == hop {
				rec, found = r, true
			}
		}
		g.Expect(found).To(BeTrue(), "status.remediations: %+v", cu.Status.Remediations)
		g.Expect(rec.Target).To(Equal(target))
		g.Expect(rec.By).To(Equal(by))
		g.Expect(rec.Phase).To(BeElementOf(k4allv1alpha1.RemediationApplying, k4allv1alpha1.RemediationApplied))

		u := object(g, target)
		g.Expect(u.GetLabels()).To(HaveKeyWithValue(k4allv1alpha1.RemediatedLabel, "true"))
		records, err := k4allv1alpha1.DecodeRemediationRecords(u.GetAnnotations()[k4allv1alpha1.RemediationsAnnotation])
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(records).To(HaveLen(1))
		g.Expect(records[0].ID).To(Equal(rec.ID))
		g.Expect(records[0].Remediation).To(Equal(remediation))
		g.Expect(records[0].Node).To(Equal(node))
		g.Expect(records[0].Hop).To(Equal(hop))
		g.Expect(records[0].By).To(Equal(by))
		g.Expect(managers(u)).To(ContainElement(k4allv1alpha1.RemediationFieldManager))
	}, 5*time.Minute, pollInterval).Should(Succeed())
	return rec
}

// expectClean checks that no record is left on target.
func (s *readiness) expectClean(target k4allv1alpha1.ObjectRef) {
	EventuallyWithOffset(1, func(g Gomega) {
		u := object(g, target)
		g.Expect(u.GetLabels()).NotTo(HaveKey(k4allv1alpha1.RemediatedLabel))
		g.Expect(u.GetAnnotations()).NotTo(HaveKey(k4allv1alpha1.RemediationsAnnotation))
	}, time.Minute, pollInterval).Should(Succeed())
}

// expectEvent waits for an Event of reason about regarding whose note has
// note in it.
func (s *readiness) expectEvent(reason string, regarding k4allv1alpha1.ObjectRef, note string) {
	namespace := regarding.Namespace
	if namespace == "" {
		namespace = "default"
	}
	EventuallyWithOffset(1, func(g Gomega) {
		list := &eventsv1.EventList{}
		g.Expect(getJSON(list, "get", "events.events.k8s.io", "-n", namespace)).To(Succeed())
		var notes []string
		for _, e := range list.Items {
			if e.Reason == reason && e.Regarding.Kind == regarding.Kind && e.Regarding.Name == regarding.Name {
				notes = append(notes, e.Note)
			}
		}
		g.Expect(notes).To(ContainElement(ContainSubstring(note)), "%s Events of %s", reason, refText(regarding))
	}, 2*time.Minute, pollInterval).Should(Succeed())
}

// upgradeRemediations is the series of the ClusterUpgrade's active
// remediations: its operation is empty.
var upgradeRemediations = series("k4all_remediations_active", "operation", "")

// expectMetrics waits until the operator's metrics have the values of want.
func (s *readiness) expectMetrics(want map[string]float64) {
	EventuallyWithOffset(1, func(g Gomega) {
		m, err := scrape(s.token)
		g.Expect(err).NotTo(HaveOccurred())
		for k, v := range want {
			g.Expect(m).To(HaveKeyWithValue(k, v))
		}
	}, 2*time.Minute, pollInterval).Should(Succeed())
}

// window is spec.nodeMaintenanceWindow of the Cluster.
func (s *readiness) window() map[string]interface{} {
	u := &unstructured.Unstructured{}
	ExpectWithOffset(1, getJSON(&u.Object, "get", resources[pgRef.Kind], pgRef.Name, "-n", pgRef.Namespace)).To(Succeed())
	w, _, _ := unstructured.NestedMap(u.Object, "spec", "nodeMaintenanceWindow")
	return w
}

// expectPath waits until the tracker has seen node go through want, in that
// order. A spec checks the path right after its own wait on the
// ClusterUpgrade, and the tracker reads the ClusterUpgrade only every
// trackInterval: the last change may not be in the path yet.
func (s *readiness) expectPath(node string, want ...string) {
	EventuallyWithOffset(1, func() []string { return s.track.path(node) }, time.Minute, trackInterval).
		Should(containInOrder(want...))
}

// hopOf waits for the fake agent to start node's hop to release.
func (s *readiness) hopOf(release, node string) hopRecord {
	var hop hopRecord
	EventuallyWithOffset(1, func(g Gomega) {
		s.running(g)
		found := false
		for _, h := range s.agent().hopsTo(release) {
			if h.node == node {
				hop, found = h, true
			}
		}
		g.Expect(found).To(BeTrue(), "no hop of %s to %s", node, release)
	}, 10*time.Minute, pollInterval).Should(Succeed())
	return hop
}

// ── Reading the cluster ─────────────────────────────────────────────────

func nodeStatus(cu *k4allv1alpha1.ClusterUpgrade, name string) k4allv1alpha1.NodeUpgradeStatus {
	for _, n := range cu.Status.Nodes {
		if n.Name == name {
			return n
		}
	}
	return k4allv1alpha1.NodeUpgradeStatus{}
}

func recordStatus(cu *k4allv1alpha1.ClusterUpgrade, id string) k4allv1alpha1.RemediationRecordStatus {
	for _, r := range cu.Status.Remediations {
		if r.ID == id {
			return r
		}
	}
	return k4allv1alpha1.RemediationRecordStatus{}
}

func nodeReport(r *k4allv1alpha1.ReadinessReport, name string) k4allv1alpha1.NodeReadiness {
	for _, n := range r.Nodes {
		if n.Name == name {
			return n
		}
	}
	return k4allv1alpha1.NodeReadiness{}
}

func findingOf(findings []k4allv1alpha1.Finding, kind string) *k4allv1alpha1.Finding {
	for i := range findings {
		if findings[i].Kind == kind {
			return &findings[i]
		}
	}
	return nil
}

// blocking are the kinds of the findings that block.
func blocking(findings []k4allv1alpha1.Finding) []string {
	var out []string
	for _, f := range findings {
		if f.Severity == k4allv1alpha1.FindingBlocks {
			out = append(out, f.Kind)
		}
	}
	return out
}

// options are a finding's options: "<remediation> <mode> <target>".
func options(f *k4allv1alpha1.Finding) []string {
	if f == nil {
		return nil
	}
	out := make([]string, 0, len(f.Remediations))
	for _, o := range f.Remediations {
		out = append(out, o.Remediation+" "+string(o.Mode)+" "+refText(o.Target))
	}
	return out
}

func refText(r k4allv1alpha1.ObjectRef) string {
	return r.Group + "/" + r.Kind + " " + r.Namespace + "/" + r.Name
}

// refName is how the remediations' Events name an object.
func refName(r k4allv1alpha1.ObjectRef) string {
	return r.Namespace + "/" + r.Name
}

func object(g Gomega, ref k4allv1alpha1.ObjectRef) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	g.Expect(getJSON(&u.Object, "get", resources[ref.Kind], ref.Name, "-n", ref.Namespace,
		"--show-managed-fields")).To(Succeed())
	return u
}

// managers are the field managers of an object.
func managers(u *unstructured.Unstructured) []string {
	out := make([]string, 0, len(u.GetManagedFields()))
	for _, m := range u.GetManagedFields() {
		out = append(out, m.Manager)
	}
	return out
}

// jsonField reads one field of an object through a JSONPath template.
func jsonField(ref k4allv1alpha1.ObjectRef, template string) string {
	out, _ := kubectl("get", resources[ref.Kind], ref.Name, "-n", ref.Namespace, "-o", "jsonpath="+template)
	return out
}

// exists tells whether an object of the readiness namespace exists.
func exists(resource, name string) bool {
	out, err := kubectl("get", resource, name, "-n", readinessNamespace, "--ignore-not-found", "-o", "name")
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), out)
	return out != ""
}

func podNode(name string) string {
	out, _ := kubectl("get", "pod", name, "-n", readinessNamespace, "-o", "jsonpath={.spec.nodeName}")
	return out
}

// podUIDs are the pods of the readiness namespace and their UIDs.
func podUIDs() map[string]string {
	pods := &corev1.PodList{}
	ExpectWithOffset(1, getJSON(pods, "get", "pods", "-n", readinessNamespace)).To(Succeed())
	out := map[string]string{}
	for _, p := range pods.Items {
		out[p.Name] = string(p.UID)
	}
	return out
}

func cordoned(node string) bool {
	n := &corev1.Node{}
	ExpectWithOffset(1, getJSON(n, "get", "node", node)).To(Succeed())
	return n.Spec.Unschedulable
}

// drainReadiness is the drain-readiness annotation of a node.
func drainReadiness(node string) k4allv1alpha1.DrainReadiness {
	n := &corev1.Node{}
	ExpectWithOffset(1, getJSON(n, "get", "node", node)).To(Succeed())
	d, err := k4allv1alpha1.DecodeDrainReadiness(n.Annotations[k4allv1alpha1.NodeDrainReadinessAnnotation])
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	return d
}

// unknownRemediation is the ClusterConfig condition UnknownRemediation.
func unknownRemediation() metav1.Condition {
	cc := &k4allv1alpha1.ClusterConfig{}
	if err := getJSON(cc, "get", "clusterconfig", clusterConfig); err != nil {
		return metav1.Condition{}
	}
	if c := meta.FindStatusCondition(cc.Status.Conditions, k4allv1alpha1.ConditionUnknownRemediation); c != nil {
		return *c
	}
	return metav1.Condition{}
}

func applyObject(obj map[string]interface{}) {
	data, err := json.Marshal(obj)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Dir, cmd.Stdin = root, strings.NewReader(string(data))
	out, err := cmd.CombinedOutput()
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), string(out))
}

// containInOrder matches a list that holds want in that order, with other
// elements between.
func containInOrder(want ...string) OmegaMatcher {
	return WithTransform(func(got []string) bool {
		i := 0
		for _, g := range got {
			if i < len(want) && g == want[i] {
				i++
			}
		}
		return i == len(want)
	}, BeTrue())
}

// ── Metrics ─────────────────────────────────────────────────────────────

// metricValues are the samples of a scrape, by series: name{label="v",...}.
type metricValues map[string]float64

func (m metricValues) get(name string, labels ...string) float64 { return m[series(name, labels...)] }

func (m metricValues) keys() []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// series names a series as the text format writes it, its labels sorted.
func series(name string, labels ...string) string {
	pairs := make([]string, 0, len(labels)/2)
	for i := 0; i+1 < len(labels); i += 2 {
		pairs = append(pairs, labels[i]+`="`+labels[i+1]+`"`)
	}
	return name + "{" + strings.Join(pairs, ",") + "}"
}

var forwarding = regexp.MustCompile(`Forwarding from 127\.0\.0\.1:(\d+)`)

// scrape reads the operator's metrics through a port-forward of its metrics
// Service, with a token of the metrics-reader ServiceAccount: the endpoint
// authenticates and authorizes every request.
func scrape(token string) (metricValues, error) {
	cmd := exec.Command("kubectl", "port-forward", "-n", operatorNamespace, "svc/"+metricsService, ":8443")
	cmd.Dir = root
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	port := make(chan string, 1)
	go func() {
		lines := bufio.NewScanner(stdout)
		for lines.Scan() {
			if m := forwarding.FindStringSubmatch(lines.Text()); m != nil {
				port <- m[1]
				break
			}
		}
		_, _ = io.Copy(io.Discard, stdout)
	}()
	var p string
	select {
	case p = <-port:
	case <-time.After(30 * time.Second):
		return nil, fmt.Errorf("kubectl port-forward of %s did not start", metricsService)
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		// The metrics endpoint serves a self-signed certificate.
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
	}}
	req, err := http.NewRequest(http.MethodGet, "https://127.0.0.1:"+p+"/metrics", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET /metrics: %s", resp.Status)
	}
	out := metricValues{}
	lines := bufio.NewScanner(resp.Body)
	lines.Buffer(make([]byte, 64*1024), 1024*1024)
	for lines.Scan() {
		line := lines.Text()
		i := strings.LastIndexByte(line, ' ')
		if strings.HasPrefix(line, "#") || i < 0 {
			continue
		}
		if v, err := strconv.ParseFloat(line[i+1:], 64); err == nil {
			out[line[:i]] = v
		}
	}
	return out, lines.Err()
}

// ── Tracker ─────────────────────────────────────────────────────────────

// tracker follows the ClusterUpgrade every trackInterval, so that the specs
// see the steps that last a reconcile or two: each node's phase/reason and
// each record's phase, every change once, and what must never be: a node
// cordoned while it is held, or a node draining or in its hop while k4all
// puts back what it changed for another one.
type tracker struct {
	stop, done chan struct{}

	mu      sync.Mutex
	paths   map[string][]string // node -> "<phase>/<reason>"
	records map[string][]string // "<remediation> <node> <hop>" -> phases
	never   []string
	// early has the nodes that the last pass saw cordoned while held.
	early map[string]bool
}

func (t *tracker) run() {
	defer close(t.done)
	for {
		select {
		case <-t.stop:
			return
		case <-time.After(trackInterval):
		}
		t.pass()
	}
}

func (t *tracker) pass() {
	cu, err := clusterUpgrade()
	nodes := &corev1.NodeList{}
	if err != nil || getJSON(nodes, "get", "nodes") != nil {
		return
	}
	cordon := map[string]bool{}
	for _, n := range nodes.Items {
		cordon[n.Name] = n.Spec.Unschedulable
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	restoring := map[string]bool{}
	for _, r := range cu.Status.Remediations {
		key := r.Remediation + " " + r.Node + " " + r.Hop
		t.records[key] = appendChange(t.records[key], string(r.Phase))
		if r.Phase == k4allv1alpha1.RemediationRestoring {
			restoring[r.Node] = true
		}
	}
	// The operator cordons first and writes its status after, and a pass reads
	// the two one after the other: a cordon that comes in between looks early
	// once. Only one that the next pass sees too is.
	early := map[string]bool{}
	defer func() { t.early = early }()
	for _, n := range cu.Status.Nodes {
		t.paths[n.Name] = appendChange(t.paths[n.Name], string(n.Phase)+"/"+string(n.Reason))
		held := n.Reason == k4allv1alpha1.NodeReasonWaitingForApproval || n.Reason == k4allv1alpha1.NodeReasonDrainBlocked
		if n.Phase == k4allv1alpha1.NodeUpgradePending && held && cordon[n.Name] {
			early[n.Name] = true
			if t.early[n.Name] {
				t.never = append(t.never, fmt.Sprintf("%s cordoned while %s", n.Name, n.Reason))
			}
		}
		if n.Phase == k4allv1alpha1.NodeUpgradeDraining || n.Phase == k4allv1alpha1.NodeUpgradeUpgrading {
			for other := range restoring {
				if other != n.Name {
					t.never = append(t.never, fmt.Sprintf("%s %s while a record of %s is Restoring", n.Name, n.Phase, other))
				}
			}
		}
	}
}

func appendChange(list []string, s string) []string {
	if len(list) > 0 && list[len(list)-1] == s {
		return list
	}
	return append(list, s)
}

// reset starts the paths and records again, for the next upgrade.
func (t *tracker) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.paths, t.records = map[string][]string{}, map[string][]string{}
}

func (t *tracker) path(node string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.paths[node]...)
}

func (t *tracker) record(r k4allv1alpha1.RemediationRecordStatus) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.records[r.Remediation+" "+r.Node+" "+r.Hop]...)
}

func (t *tracker) violations() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.never...)
}

func (t *tracker) report() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for n, p := range t.paths {
		_, _ = fmt.Fprintf(GinkgoWriter, "path of %s: %s\n", n, strings.Join(p, " -> "))
	}
	for r, p := range t.records {
		_, _ = fmt.Fprintf(GinkgoWriter, "record %s: %s\n", r, strings.Join(p, " -> "))
	}
	for _, v := range t.never {
		_, _ = fmt.Fprintf(GinkgoWriter, "never: %s\n", v)
	}
}
