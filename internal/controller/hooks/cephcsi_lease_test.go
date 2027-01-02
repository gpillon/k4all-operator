package hooks

import (
	"context"
	"reflect"
	"testing"
	"time"

	"helm.sh/helm/v3/pkg/chartutil"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	k4allv1alpha1 "github.com/gpillon/k4all-operator/api/v1alpha1"
)

// controllerArgs are the extra arguments of the controller pods' containers in
// the OperatorConfig that ceph-csi-drivers renders, by container.
func controllerArgs(t *testing.T, values map[string]interface{}) map[string][]string {
	t.Helper()
	obj := map[string]interface{}{}
	if err := yaml.Unmarshal([]byte(renderCephCSIDrivers(t, rookNamespace, values)["operatorConfig.yaml"]), &obj); err != nil {
		t.Fatal(err)
	}
	if obj["kind"] != "OperatorConfig" {
		t.Fatalf("rendered %v, want an OperatorConfig", obj)
	}
	raw, _, err := unstructured.NestedMap(obj, "spec", "driverSpecDefaults", "controllerPlugin", "containerExtraArgs")
	if err != nil {
		t.Fatal(err)
	}
	args := map[string][]string{}
	for container := range raw {
		if args[container], _, err = unstructured.NestedStringSlice(raw, container); err != nil {
			t.Fatal(err)
		}
	}
	return args
}

// With more than one node every sidecar that holds a lease gets k4all's, for
// every driver; on one node none does. The inputs differ, so the component is
// applied again when the second node joins, and by an operator that knows the
// lease. A componentOverride of a container's arguments wins, and one that
// sets the cephcsi image leaves the lease as it is.
func TestCephCSIDriversHook_ShortLeaseWithMoreThanOneNode(t *testing.T) {
	ctx := context.Background()
	apply := func(config k4allv1alpha1.ClusterConfigSpec, nodes ...client.Object) (map[string]interface{}, string) {
		t.Helper()
		now := testNow
		h, _ := cephCSIHook(t, &now, nodes...)
		inputs, err := h.ClusterInputs(ctx, cephCSISpec, config)
		if err != nil {
			t.Fatal(err)
		}
		values, err := h.PreInstall(ctx, CephCSIDriversComponent, cephCSISpec, config, map[string]interface{}{})
		if err != nil {
			t.Fatal(err)
		}
		return values, inputs
	}
	a := amd64Node("a", "v3", testNow.Add(-time.Hour), "boot-a")
	b := amd64Node("b", "v3", testNow.Add(-time.Hour), "boot-b")

	one, oneInputs := apply(k4allv1alpha1.ClusterConfigSpec{}, a.DeepCopy())
	if got := controllerArgs(t, one); len(got) != 0 {
		t.Errorf("one node: arguments %v, want none", got)
	}

	two, twoInputs := apply(k4allv1alpha1.ClusterConfigSpec{}, a.DeepCopy(), b.DeepCopy())
	lease := []string{
		"--leader-election-lease-duration=35s",
		"--leader-election-renew-deadline=30s",
		"--leader-election-retry-period=4s",
	}
	want := map[string][]string{
		"csi-provisioner": lease, "csi-attacher": lease, "csi-resizer": lease, "csi-snapshotter": lease,
	}
	if got := controllerArgs(t, two); !reflect.DeepEqual(got, want) {
		t.Errorf("two nodes: arguments %v, want %v", got, want)
	}
	if oneInputs == twoInputs {
		t.Errorf("inputs %q with one node and with two: the component would not be applied again", oneInputs)
	}

	own := map[string]interface{}{}
	if err := yaml.Unmarshal([]byte(`{operatorConfig: {driverSpecDefaults: {controllerPlugin: {containerExtraArgs:
  {csi-attacher: ["--leader-election-lease-duration=60s"]}}}}}`), &own); err != nil {
		t.Fatal(err)
	}
	want["csi-attacher"] = []string{"--leader-election-lease-duration=60s"}
	if got := controllerArgs(t, chartutil.CoalesceTables(own, two)); !reflect.DeepEqual(got, want) {
		t.Errorf("with an override of the attacher: arguments %v, want %v", got, want)
	}

	image, _ := apply(k4allv1alpha1.ClusterConfigSpec{ComponentOverrides: map[string]k4allv1alpha1.ComponentOverride{
		"rook-ceph": {Values: rawJSON(`{"csi":{"cephcsi":{"repository":"quay.io/cephcsi/cephcsi","tag":"v3.18.2"}}}`)},
	}}, a.DeepCopy(), b.DeepCopy())
	if got := controllerArgs(t, image)["csi-attacher"]; !reflect.DeepEqual(got, lease) {
		t.Errorf("with an override of the image: the attacher's arguments %v, want %v", got, lease)
	}
}

// client-go refuses other relations between the three, and a leader that
// cannot renew must have given up before another one may take the lease: it
// starts to try one retry period after its last renewal.
func TestCephCSILease_TheLeaderGivesUpBeforeTheLeaseEnds(t *testing.T) {
	if cephCSIRetrySeconds*1.2 >= cephCSIRenewSeconds {
		t.Errorf("the retry period %d x 1.2 is not below the renew deadline %d", cephCSIRetrySeconds, cephCSIRenewSeconds)
	}
	if cephCSIRetrySeconds+cephCSIRenewSeconds >= cephCSILeaseSeconds {
		t.Errorf("the leader gives up after %d s, the lease ends after %d",
			cephCSIRetrySeconds+cephCSIRenewSeconds, cephCSILeaseSeconds)
	}
}
