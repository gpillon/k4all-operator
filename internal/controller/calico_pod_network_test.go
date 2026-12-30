package controller

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// gpillon/k4all-operator#213: k4all's release has Calico's Installation with
// its default pod network. A cluster with another one
// (spec.cluster.podNetwork) had the release's in its Installation at every
// apply of Calico, until the hook's PostInstall wrote the cluster's. These
// tests watch every write of the Installation on a real API server (envtest).

const (
	releasePodNetwork = "10.100.0.1/18" // in k4all's release, and the default
	ownPodNetwork     = "10.200.0.0/16"
)

// releaseInstallation is the Installation as k4all's release has it.
const releaseInstallation = `apiVersion: operator.tigera.io/v1
kind: Installation
metadata:
  name: default
spec:
  flexVolumePath: /opt/libexec/kubernetes/kubelet-plugins/volume/exec/
  calicoNetwork:
    ipPools:
      - blockSize: 22
        cidr: 10.100.0.1/18
        encapsulation: VXLANCrossSubnet
        natOutgoing: Enabled
        nodeSelector: all()
`

const releaseAPIServer = `apiVersion: operator.tigera.io/v1
kind: APIServer
metadata:
  name: default
spec: {}
`

// newPodNetworkLab is a cluster that asks for cni, not installed yet, with
// podNetwork in its ClusterConfig and manifests as Calico's in the release.
func newPodNetworkLab(t *testing.T, cni, podNetwork string, manifests ...string) *cniLab {
	t.Helper()
	lab := newCalicoLab(t)
	lab.editConfig(func(spec *k4allv1alpha1.ClusterConfigSpec) {
		spec.Networking.CNI.Type = cni
		spec.Cluster.PodNetwork = podNetwork
	})
	lab.editCalico(func(spec *k4allv1alpha1.ComponentSpec) { spec.InlineManifests = manifests })
	return lab
}

func (l *cniLab) editConfig(edit func(*k4allv1alpha1.ClusterConfigSpec)) {
	l.t.Helper()
	cc := l.config()
	edit(&cc.Spec)
	if err := l.c.Update(context.Background(), cc); err != nil {
		l.t.Fatal(err)
	}
}

// editCalico edits Calico's component in the release.
func (l *cniLab) editCalico(edit func(*k4allv1alpha1.ComponentSpec)) {
	l.t.Helper()
	rm := &k4allv1alpha1.ReleaseManifest{}
	if err := l.c.Get(context.Background(), types.NamespacedName{Name: "k4all"}, rm); err != nil {
		l.t.Fatal(err)
	}
	spec := rm.Spec.Components[calicoCNI]
	edit(&spec)
	rm.Spec.Components[calicoCNI] = spec
	if err := l.c.Update(context.Background(), rm); err != nil {
		l.t.Fatal(err)
	}
}

// watchPools watches the Installation. The function it returns gives the
// pod networks of every state the Installation had since the last call, each
// change once.
func (l *cniLab) watchPools() func() []string {
	l.t.Helper()
	watching, err := client.NewWithWatch(envtestConfig(l.t), client.Options{Scheme: l.c.Scheme()})
	if err != nil {
		l.t.Fatal(err)
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(calicoInstallationGVK.GroupVersion().WithKind("InstallationList"))
	if err := l.c.List(context.Background(), list); err != nil {
		l.t.Fatal(err)
	}
	events, err := watching.Watch(context.Background(), list,
		&client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: list.GetResourceVersion()}})
	if err != nil {
		l.t.Fatal(err)
	}
	l.t.Cleanup(events.Stop)
	last := ""
	if len(list.Items) > 0 {
		last = list.Items[0].GetResourceVersion()
	}
	return func() []string {
		l.t.Helper()
		var seen []string
		timeout := time.After(10 * time.Second)
		for now := l.readInstallation().GetResourceVersion(); last != now; {
			select {
			case e := <-events.ResultChan():
				installation, ok := e.Object.(*unstructured.Unstructured)
				if !ok || e.Type == watch.Deleted {
					l.t.Fatalf("watching the Installation: %s %v", e.Type, e.Object)
				}
				last = installation.GetResourceVersion()
				if network := podNetworks(l.t, installation); len(seen) == 0 || seen[len(seen)-1] != network {
					seen = append(seen, network)
				}
			case <-timeout:
				l.t.Fatalf("the watch did not reach the Installation's resourceVersion %s", now)
			}
		}
		return seen
	}
}

// podNetworks are the CIDRs of the Installation's pools.
func podNetworks(t *testing.T, installation *unstructured.Unstructured) string {
	t.Helper()
	pools, _, err := unstructured.NestedSlice(installation.Object, "spec", "calicoNetwork", "ipPools")
	if err != nil {
		t.Fatal(err)
	}
	cidrs := make([]string, 0, len(pools))
	for _, pool := range pools {
		cidr, _, _ := unstructured.NestedString(pool.(map[string]interface{}), "cidr")
		cidrs = append(cidrs, cidr)
	}
	return strings.Join(cidrs, " ")
}

// A new cluster has its own pod network in the Installation from the first
// write, whatever the release's Calico looks like.
func TestCalicoPodNetwork_ANewClusterHasItsOwnFromTheFirstWrite(t *testing.T) {
	const noPools = `apiVersion: operator.tigera.io/v1
kind: Installation
metadata:
  name: default
spec:
  variant: Calico
`
	secondPool := releaseInstallation + `      - blockSize: 26
        cidr: 10.101.0.0/18
`
	for _, tc := range []struct {
		name, podNetwork string
		manifests        []string
		want             string
	}{
		{"none in the ClusterConfig", "", []string{releaseInstallation, releaseAPIServer}, releasePodNetwork},
		{"the default", releasePodNetwork, []string{releaseInstallation, releaseAPIServer}, releasePodNetwork},
		{"its own", ownPodNetwork, []string{releaseInstallation, releaseAPIServer}, ownPodNetwork},
		{"its own, one manifest of two documents", ownPodNetwork, []string{releaseAPIServer + "---\n" + releaseInstallation}, ownPodNetwork},
		{"its own, a release without a pool", ownPodNetwork, []string{noPools, releaseAPIServer}, ownPodNetwork},
		{"its own, a release with two pools", ownPodNetwork, []string{secondPool, releaseAPIServer}, ownPodNetwork},
		{"its own, a release without an Installation", ownPodNetwork, []string{releaseAPIServer}, ownPodNetwork},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lab := newPodNetworkLab(t, calicoCNI, tc.podNetwork, tc.manifests...)
			lab.operator(lab.calicoHook())
			seen := lab.watchPools()

			lab.reconcile()

			if got := seen(); !slices.Equal(got, []string{tc.want}) {
				t.Errorf("the Installation's pod network was %q one after the other, want %s only", got, tc.want)
			}
			pools, _, _ := unstructured.NestedSlice(lab.readInstallation().Object, "spec", "calicoNetwork", "ipPools")
			want := []interface{}{map[string]interface{}{
				"blockSize": int64(22), "cidr": tc.want, "encapsulation": "VXLANCrossSubnet",
				"natOutgoing": "Enabled", "nodeSelector": "all()",
				"disableBGPExport": false, // the CRD's default
			}}
			if !reflect.DeepEqual(pools, want) {
				t.Errorf("ipPools = %v, want %v", pools, want)
			}
			lab.wantCalicoInstalled("after the install")
			lab.wantNoWrite("after the install")
		})
	}
}

// A cluster that runs: the operator's upgrade applies nothing, and then no
// apply of Calico, whatever asks for it, writes the release's pod network.
func TestCalicoPodNetwork_AnApplyDoesNotWriteTheReleases(t *testing.T) {
	lab := newPodNetworkLab(t, calicoCNI, ownPodNetwork, releaseInstallation, releaseAPIServer)
	lab.operator(lab.calicoHookV081())
	lab.reconcile()
	lab.tigeraDefaults()
	lab.reconcile()
	lab.wantCalicoInstalled("with operator v0.8.1")
	before := lab.status(calicoCNI)

	lab.operator(lab.calicoHook())
	applied := lab.recordApplies()
	seen := lab.watchPools()
	lab.reconcile()
	lab.reconcile()

	if len(*applied) != 0 {
		t.Errorf("the operator's upgrade applied components again: %v", *applied)
	}
	lab.wantCalicoTakenOver("at the operator's upgrade", before)
	// Sync writes the method once (#209), and no pool.
	if got := seen(); !slices.Equal(got, []string{ownPodNetwork}) {
		t.Errorf("at the operator's upgrade the Installation's pod network was %q, want %s", got, ownPodNetwork)
	}

	// Nor does a feature that Calico does not follow apply it (#182).
	isCalicos := func(obj string) bool { return strings.Contains(obj, `"operator.tigera.io/v1"`) }
	lab.editConfig(func(spec *k4allv1alpha1.ClusterConfigSpec) { spec.Features.OVSCNI.Enabled = true })
	lab.reconcile()
	if slices.ContainsFunc(*applied, isCalicos) {
		t.Errorf("a feature turned on applied Calico again: %v", *applied)
	}

	for _, tc := range []struct {
		name string
		do   func()
	}{
		{"a componentOverride of calico", func() {
			lab.editConfig(func(spec *k4allv1alpha1.ClusterConfigSpec) {
				spec.ComponentOverrides = map[string]k4allv1alpha1.ComponentOverride{
					calicoCNI: {Values: &apiextensionsv1.JSON{Raw: []byte(`{"any":"value"}`)}},
				}
			})
		}},
		{"a new version in the release", func() { lab.release("v2", calicoCNI) }},
		{"a forced resync", func() {
			rm := &k4allv1alpha1.ReleaseManifest{}
			if err := lab.c.Get(context.Background(), types.NamespacedName{Name: "k4all"}, rm); err != nil {
				t.Fatal(err)
			}
			rm.Annotations = map[string]string{ForceResyncAnnotation: calicoCNI}
			if err := lab.c.Update(context.Background(), rm); err != nil {
				t.Fatal(err)
			}
			lab.reconcile() // it takes the annotation; the next one applies
		}},
	} {
		// A write in between, so that an apply which changes nothing is one.
		lab.writeMethod("kubectl-patch", method{"interface": "ovs-bridge"})
		seen()
		*applied = nil
		tc.do()

		lab.reconcile()

		installations := slices.DeleteFunc(slices.Clone(*applied), func(obj string) bool {
			return !strings.Contains(obj, `"kind":"Installation"`)
		})
		if len(installations) != 1 || !strings.Contains(installations[0], ownPodNetwork) {
			t.Errorf("%s: the Installations applied are %q, want one, with %s", tc.name, installations, ownPodNetwork)
		}
		if got := seen(); slices.Contains(got, releasePodNetwork) {
			t.Errorf("%s: the Installation's pod network was %q one after the other, want %s only", tc.name, got, ownPodNetwork)
		}
		if got := podNetworks(t, lab.readInstallation()); got != ownPodNetwork {
			t.Errorf("%s: the Installation's pod network is %s, want %s", tc.name, got, ownPodNetwork)
		}
		lab.wantCalicoInstalled(tc.name)
	}
}

// An apply that fails after the Installation leaves the cluster's pod
// network there: PostInstall does not run then, at any try.
func TestCalicoPodNetwork_AnApplyThatFailsLeavesTheClusters(t *testing.T) {
	lab := newPodNetworkLab(t, calicoCNI, ownPodNetwork, releaseInstallation, releaseAPIServer)
	lab.operator(lab.calicoHook())
	lab.reconcile()
	lab.wantCalicoInstalled("after the install")
	seen := lab.watchPools()

	// The APIServer comes after the Installation, and its patch does not
	// apply.
	lab.editCalico(func(spec *k4allv1alpha1.ComponentSpec) {
		spec.Patches = []k4allv1alpha1.ComponentPatch{{
			Target: k4allv1alpha1.PatchTarget{Kind: "APIServer", Name: "default"},
			Type:   k4allv1alpha1.PatchTypeJSON,
			Patch:  `[{"op":"remove","path":"/spec/none"}]`,
		}}
	})
	for range 2 {
		lab.reconcile()
		if st := lab.status(calicoCNI); st.State != k4allv1alpha1.ComponentStateFailed {
			t.Fatalf("calico is %s (%s), want Failed: the test needs an apply that fails", st.State, st.Message)
		}
		if got := podNetworks(t, lab.readInstallation()); got != ownPodNetwork {
			t.Errorf("after an apply that failed the Installation's pod network is %s, want %s", got, ownPodNetwork)
		}
	}
	if got := seen(); slices.Contains(got, releasePodNetwork) {
		t.Errorf("the Installation's pod network was %q one after the other, want %s only", got, ownPodNetwork)
	}
}

// From Cilium to Calico: refused while Cilium is there; once a person has
// removed it, Calico comes with the cluster's pod network.
func TestCalicoPodNetwork_CalicoInThePlaceOfCilium(t *testing.T) {
	lab := newPodNetworkLab(t, ciliumCNI, ownPodNetwork, releaseInstallation, releaseAPIServer)
	lab.operator(lab.calicoHook())
	lab.reconcile()
	if !lab.has(lab.ciliumConfig()) || lab.has(lab.installation()) {
		t.Fatal("the install with Cilium did not leave Cilium alone on the cluster")
	}
	seen := lab.watchPools()

	lab.ask(calicoCNI)
	lab.reconcile()
	if lab.has(lab.installation()) {
		t.Fatal("Calico was installed next to Cilium")
	}
	if err := lab.c.Delete(context.Background(), lab.ciliumConfig()); err != nil {
		t.Fatal(err)
	}
	lab.reconcile()

	if got := seen(); !slices.Equal(got, []string{ownPodNetwork}) {
		t.Errorf("the Installation's pod network was %q one after the other, want %s only", got, ownPodNetwork)
	}
	lab.wantCalicoInstalled("in the place of Cilium")
}
