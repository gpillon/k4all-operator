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

// Package e2enfs runs NFS StorageClasses (gpillon/k4all-operator#63) on a
// two-node kind cluster (kind.yaml) with an NFS server in the cluster:
// csi-driver-nfs with the release's values, the snapshot controller, a
// class from the ClusterConfig, its probe, an RWX volume on two nodes, a
// snapshot and its restore, the default class, and nfs turned off.
package e2enfs

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

func TestE2ENFS(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "K4All NFS E2E Suite")
}

const (
	operatorNamespace = "k4all-operator-system"
	operatorName      = "k4all-operator-controller-manager"
	releaseManifest   = "k4all"
	clusterConfig     = "k4all-cluster-config"
	class             = "nfs-e2e"
	workloads         = "nfs-e2e"
	pollInterval      = 5 * time.Second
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

// jsonPath reads one field of an object.
func jsonPath(path string, object ...string) string {
	return jsonTemplate("{"+path+"}", object...)
}

// jsonTemplate prints an object through a JSONPath template.
func jsonTemplate(template string, object ...string) string {
	out, _ := kubectl(append(append([]string{"get"}, object...), "-o", "jsonpath="+template)...)
	return out
}

func component(name string) string {
	return jsonTemplate(fmt.Sprintf("{.status.components.%s.state}/{.status.components.%s.message}", name, name),
		"releasemanifest", releaseManifest)
}

func nfsStatus() *k4allv1alpha1.NFSStatus {
	cc := &k4allv1alpha1.ClusterConfig{}
	out, err := kubectl("get", "clusterconfig", clusterConfig, "-o", "json")
	if err != nil || json.Unmarshal([]byte(out), cc) != nil {
		return nil
	}
	return cc.Status.Features.NFS
}

func classProbe() *k4allv1alpha1.NFSProbeStatus {
	st := nfsStatus()
	if st == nil {
		return nil
	}
	for _, c := range st.Classes {
		if c.Name == class {
			return c.Probe
		}
	}
	return nil
}

func isDefaultClass(name string) string {
	return jsonPath(`.metadata.annotations.storageclass\.kubernetes\.io/is-default-class`, "storageclass", name)
}

func podPhase(name string) string {
	return jsonPath(".status.phase", "pod", name, "-n", workloads)
}

func gone(object ...string) func() bool {
	return func() bool {
		out, err := kubectl(append(append([]string{"get"}, object...), "--ignore-not-found", "-o", "name")...)
		return err == nil && out == ""
	}
}

var _ = Describe("NFS StorageClasses", Ordered, func() {
	BeforeAll(func() {
		By("deploying the operator")
		kubectlMustSucceed("apply", "-f", "dist/install.yaml")
		Eventually(func() string {
			return jsonPath(".status.conditions[?(@.type=='Available')].status",
				"deployment", operatorName, "-n", operatorNamespace)
		}, 3*time.Minute, pollInterval).Should(Equal("True"))

		By("running an NFS server in the cluster")
		kubectlMustSucceed("apply", "-f", "test/e2e-nfs/testdata/nfs-server.yaml")
		kubectlMustSucceed("rollout", "status", "deployment/nfs-server", "-n", "nfs-server", "--timeout=5m")
		By("waiting until a pod reaches it through its Service, as the operator's probe does")
		kubectlMustSucceed("run", "nfs-server-check", "-n", "nfs-server", "--restart=Never",
			"--image=registry.k8s.io/e2e-test-images/busybox:1.36.1-1", "--",
			"sh", "-c", "until nc -z -w 2 10.96.200.49 2049; do sleep 1; done")
		kubectlMustSucceed("wait", "-n", "nfs-server", "--for=jsonpath={.status.phase}=Succeeded",
			"pod/nfs-server-check", "--timeout=3m")
		kubectlMustSucceed("delete", "pod", "nfs-server-check", "-n", "nfs-server", "--wait=false")

		By("installing the ClusterConfig and the ReleaseManifest")
		kubectlMustSucceed("apply", "-f", "test/e2e-nfs/testdata/clusterconfig.yaml")
		kubectlMustSucceed("apply", "-f", "test/e2e-nfs/testdata/releasemanifest.yaml")
	})

	It("installs csi-driver-nfs and the snapshot controller", func() {
		Eventually(func() string {
			return jsonPath(".status.conditions[?(@.type=='Ready')].status", "releasemanifest", releaseManifest)
		}, 10*time.Minute, pollInterval).Should(Equal("True"), func() string {
			return "components: " + jsonPath(".status.components", "releasemanifest", releaseManifest)
		})
		Expect(component("csi-driver-nfs")).To(HavePrefix("Installed/"))
		Expect(component("snapshot-controller")).To(HavePrefix("Installed/"))
		kubectlMustSucceed("rollout", "status", "daemonset/csi-nfs-node", "-n", "csi-nfs", "--timeout=5m")
		kubectlMustSucceed("rollout", "status", "deployment/csi-nfs-controller", "-n", "csi-nfs", "--timeout=5m")
	})

	It("makes the class, its Secret and the VolumeSnapshotClass nfs", func() {
		Eventually(func() string {
			return jsonTemplate(`{.provisioner} {.metadata.labels.k4all\.magesgate\.com/component} `+
				`{.metadata.annotations.k4all\.magesgate\.com/nfs-class} {.mountOptions}`, "storageclass", class)
		}, 2*time.Minute, pollInterval).Should(Equal(`nfs.csi.k8s.io csi-driver-nfs nfs-e2e ["nfsvers=4.1","hard"]`))
		Expect(jsonPath(".data.mountOptions", "secret", class+"-mount-options", "-n", "csi-nfs")).
			To(Equal("bmZzdmVycz00LjEsaGFyZA==")) // nfsvers=4.1,hard
		Expect(jsonPath(".driver", "volumesnapshotclass", "nfs")).To(Equal("nfs.csi.k8s.io"))
	})

	It("probes the server through the class: numeric owners, no labels on kind", func() {
		Eventually(func(g Gomega) {
			p := classProbe()
			g.Expect(p).NotTo(BeNil())
			g.Expect(p.Owners).NotTo(BeEmpty(), "probe: %+v", p)
			g.Expect(p.Reachable).To(BeTrue(), "probe: %+v", p)
			g.Expect(p.Owners).To(Equal(k4allv1alpha1.NFSOwnersNumeric), "probe: %+v", p)
			g.Expect(p.LabeledNFS).To(BeFalse())
		}, 10*time.Minute, pollInterval).Should(Succeed())
		By("leaving no probe object behind")
		Eventually(gone("pvc,pods", "-n", "csi-nfs", "-l", "k4all.magesgate.com/nfs-probe"), 3*time.Minute, pollInterval).
			Should(BeTrue())
	})

	It("probes again on demand", func() {
		before := classProbe().At
		kubectlMustSucceed("annotate", "clusterconfig", clusterConfig, "k4all.magesgate.com/nfs-probe="+class, "--overwrite")
		Eventually(func() string {
			return jsonPath(`.metadata.annotations.k4all\.magesgate\.com/nfs-probe`, "clusterconfig", clusterConfig)
		}, 2*time.Minute, pollInterval).Should(BeEmpty())
		Eventually(func(g Gomega) {
			p := classProbe()
			g.Expect(p).NotTo(BeNil())
			g.Expect(p.At.After(before.Time)).To(BeTrue(), "probe %+v, before %s", p, before)
			g.Expect(p.Owners).To(Equal(k4allv1alpha1.NFSOwnersNumeric), "probe: %+v", p)
		}, 10*time.Minute, pollInterval).Should(Succeed())
	})

	It("shares an RWX volume between pods on two nodes", func() {
		kubectlMustSucceed("apply", "-f", "test/e2e-nfs/testdata/workload.yaml")
		for _, pod := range []string{"writer", "reader"} {
			Eventually(func() string { return podPhase(pod) }, 5*time.Minute, pollInterval).Should(Equal("Running"),
				func() string { out, _ := kubectl("describe", "pod", pod, "-n", workloads); return out })
		}
		Expect(jsonPath(".spec.nodeName", "pod", "writer", "-n", workloads)).
			NotTo(Equal(jsonPath(".spec.nodeName", "pod", "reader", "-n", workloads)))
		Eventually(func() string {
			out, _ := kubectl("exec", "-n", workloads, "reader", "--", "cat", "/data/hello")
			return out
		}, 2*time.Minute, pollInterval).Should(HavePrefix("written-on-"))

		// The count is written by a reconcile after the volume is bound: no
		// event of the volume starts one, the resync (5 minutes) does.
		Eventually(func(g Gomega) {
			nfs := nfsStatus()
			g.Expect(nfs).NotTo(BeNil())
			g.Expect(nfs.Classes).NotTo(BeEmpty(), "status: %+v", nfs)
			g.Expect(nfs.Classes[0].PersistentVolumes).To(BeNumerically("==", 1), "status: %+v", nfs)
		}, 7*time.Minute, pollInterval).Should(Succeed())
	})

	It("snapshots the volume and restores it", func() {
		kubectlMustSucceed("apply", "-f", "test/e2e-nfs/testdata/snapshot.yaml")
		Eventually(func() string {
			return jsonPath(".status.readyToUse", "volumesnapshot", "shared-snap", "-n", workloads)
		}, 5*time.Minute, pollInterval).Should(Equal("true"))
		Eventually(func() string { return podPhase("restored-reader") }, 5*time.Minute, pollInterval).Should(Equal("Running"),
			func() string { out, _ := kubectl("describe", "pvc", "restored", "-n", workloads); return out })
		out := kubectlMustSucceed("exec", "-n", workloads, "restored-reader", "--", "cat", "/data/hello")
		Expect(out).To(HavePrefix("written-on-"))
	})

	It("makes the class the default, and gives it up when cleared", func() {
		kubectlMustSucceed("patch", "clusterconfig", clusterConfig, "--type=merge",
			"-p", `{"spec":{"storage":{"defaultClass":"`+class+`"}}}`)
		Eventually(func() string { return isDefaultClass(class) }, 2*time.Minute, pollInterval).Should(Equal("true"))
		kubectlMustSucceed("patch", "clusterconfig", clusterConfig, "--type=merge", "-p", `{"spec":{"storage":null}}`)
		Eventually(func() string { return isDefaultClass(class) }, 2*time.Minute, pollInterval).Should(Equal("false"))
	})

	It("keeps the driver while its volumes exist, and removes k4all's objects after", func() {
		kubectlMustSucceed("patch", "clusterconfig", clusterConfig, "--type=merge",
			"-p", `{"spec":{"features":{"nfs":{"enabled":false}}}}`)
		// The reconciler names the component of the group that refuses.
		refused := `^Installed/uninstall refused: (csi-driver-nfs: )?\d+ PersistentVolumes? ` +
			`(and \d+ VolumeSnapshotContents? )?of nfs\.csi\.k8s\.io exists?`
		Eventually(func() string { return component("csi-driver-nfs") }, 3*time.Minute, pollInterval).
			Should(MatchRegexp(refused))
		Expect(jsonPath(".provisioner", "storageclass", class)).To(Equal("nfs.csi.k8s.io"))

		By("deleting the volumes and the snapshot")
		kubectlMustSucceed("delete", "pod", "--all", "-n", workloads, "--wait=false")
		kubectlMustSucceed("delete", "volumesnapshot", "--all", "-n", workloads, "--wait=false")
		kubectlMustSucceed("delete", "pvc", "--all", "-n", workloads, "--wait=false")
		Eventually(gone("pv"), 5*time.Minute, pollInterval).Should(BeTrue(), func() string {
			out, _ := kubectl("get", "pv,volumesnapshotcontents", "-o", "wide")
			return out
		})

		By("uninstalling csi-driver-nfs, then the snapshot controller")
		Eventually(func() string { return component("csi-driver-nfs") }, 5*time.Minute, pollInterval).
			Should(HavePrefix("Skipped/"))
		Eventually(func() string { return component("snapshot-controller") }, 5*time.Minute, pollInterval).
			Should(HavePrefix("Skipped/"))
		for _, object := range [][]string{
			{"storageclass", class},
			{"volumesnapshotclass", "nfs"},
			{"secret", class + "-mount-options", "-n", "csi-nfs"},
			{"configmap", "k4all-nfs-state", "-n", "csi-nfs"},
			{"daemonset", "csi-nfs-node", "-n", "csi-nfs"},
		} {
			Eventually(gone(object...), time.Minute, pollInterval).Should(BeTrue(), "%v is left", object)
		}
		Expect(kubectlMustSucceed("get", "storageclass,secret,configmap", "-A",
			"-l", "k4all.magesgate.com/component=csi-driver-nfs", "-o", "name")).To(BeEmpty())
	})

	AfterAll(func() {
		for _, args := range [][]string{
			{"get", "releasemanifest", releaseManifest, "-o", "jsonpath={.status}"},
			{"get", "clusterconfig", clusterConfig, "-o", "jsonpath={.status.features}"},
			{"get", "pods,pvc", "-A", "-o", "wide"},
			{"get", "pv,storageclass,volumesnapshotclass,volumesnapshotcontents", "-o", "wide"},
			{"get", "events", "-n", "csi-nfs", "--sort-by=.lastTimestamp"},
			{"logs", "-n", operatorNamespace, "deployment/" + operatorName, "--tail=300"},
			{"logs", "-n", "csi-nfs", "deployment/csi-nfs-controller", "-c", "nfs", "--tail=100"},
			{"logs", "-n", "nfs-server", "deployment/nfs-server", "--tail=50"},
			{"logs", "-n", "nfs-server", "deployment/nfs-server", "--previous", "--tail=50"},
			{"describe", "pods", "-n", "nfs-server"},
		} {
			out, _ := kubectl(args...)
			_, _ = fmt.Fprintf(GinkgoWriter, "\n=== kubectl %s ===\n%s\n", strings.Join(args, " "), out)
		}
	})
})
