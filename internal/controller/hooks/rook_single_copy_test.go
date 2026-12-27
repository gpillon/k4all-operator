package hooks

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/gpillon/k4all-operator/internal/readiness"
)

// gpillon/k4all-operator#125: on pools of one copy no OSD is ever
// ok-to-stop, and from 3 OSDs Rook asks at every reconcile of the
// CephCluster: it never updates them, and the CephCluster stays Progressing.

// continueField is the field that lets Rook update an OSD that is not
// ok-to-stop, as ownedFields names it.
const continueField = "spec.continueUpgradeAfterChecksEvenIfNotHealthy"

// continueUpdates is the CephCluster's continueUpgradeAfterChecksEvenIfNotHealthy,
// and whether it is set.
func continueUpdates(t *testing.T, c client.Client) (on, set bool) {
	t.Helper()
	on, set, err := unstructured.NestedBool(getCephCluster(t, c).Object, "spec", "continueUpgradeAfterChecksEvenIfNotHealthy")
	if err != nil {
		t.Fatal(err)
	}
	return on, set
}

// ownsContinue tells whether manager owns continueUpgradeAfterChecksEvenIfNotHealthy.
func ownsContinue(t *testing.T, c client.Client, manager string) bool {
	t.Helper()
	return slices.Contains(ownedFields(t, getCephCluster(t, c), manager), continueField)
}

// setContinue sets continueUpgradeAfterChecksEvenIfNotHealthy by hand, as
// manager.
func setContinue(t *testing.T, c client.Client, on bool, manager string) {
	t.Helper()
	patch := fmt.Sprintf(`{"spec":{"continueUpgradeAfterChecksEvenIfNotHealthy":%t}}`, on)
	if err := c.Patch(context.Background(), getCephCluster(t, c), client.RawPatch(types.MergePatchType, []byte(patch)),
		client.FieldOwner(manager)); err != nil {
		t.Fatal(err)
	}
}

// setPoolSize sets the replicas of a CephBlockPool, as Cairn would.
func setPoolSize(t *testing.T, c client.Client, name string, size int) {
	t.Helper()
	pool := getObject(t, c, cephAPIVersion, cephBlockPoolKind, rookNamespace, name)
	patch := fmt.Sprintf(`{"spec":{"replicated":{"size":%d}}}`, size)
	if err := c.Patch(context.Background(), pool, client.RawPatch(types.MergePatchType, []byte(patch)),
		client.FieldOwner("cairn")); err != nil {
		t.Fatal(err)
	}
}

// existingSingleCopyCluster is a CephCluster k4all created before v2.7.4 on
// a single node (existingCephCluster), with its vm-pool of one copy.
func existingSingleCopyCluster(t *testing.T, c client.Client) {
	t.Helper()
	existingCephCluster(t, c)
	if err := c.Create(context.Background(), cephBlockPoolObject(rookPlan{PoolSize: 1}),
		client.FieldOwner(seedFieldManager)); err != nil {
		t.Fatal(err)
	}
}

// A fresh single node: every pool keeps one copy, and k4all owns
// continueUpgradeAfterChecksEvenIfNotHealthy true. The seed manager does not:
// k4all's value is told from an admin's by its manager.
func TestRookHook_ContinuesOSDUpdatesOnASingleCopy(t *testing.T) {
	c := rookEnvtest(t)
	rookNodes(t, c, 1)
	forgetRook(t, c)

	syncRookWith(t, c, rookConfig(nil, nil))

	if on, set := continueUpdates(t, c); !on || !set {
		t.Errorf("continueUpgradeAfterChecksEvenIfNotHealthy %t (set %t), want true on pools of one copy", on, set)
	}
	if !ownsContinue(t, c, ownedFieldManager) || ownsContinue(t, c, seedFieldManager) {
		t.Errorf("field managers %v: want %s to own it, and not the seed manager", managers(getCephCluster(t, c)), ownedFieldManager)
	}
}

// From 3 nodes the pools keep 3 copies: Rook's ok-to-stop protects them,
// and k4all sets nothing.
func TestRookHook_LeavesOSDUpdateChecksWithReplicas(t *testing.T) {
	c := rookEnvtest(t)
	rookNodes(t, c, 3)
	forgetRook(t, c)

	syncRookWith(t, c, rookConfig(nil, nil))

	if on, set := continueUpdates(t, c); set {
		t.Errorf("continueUpgradeAfterChecksEvenIfNotHealthy set (%t) on pools of 3 copies", on)
	}
}

// A CephCluster k4all created before v2.7.4 on a single node (its seed is
// create-only) gets it at the next Sync.
func TestRookHook_ContinuesOSDUpdatesOnACephClusterCreatedBefore(t *testing.T) {
	c := rookEnvtest(t)
	rookNodes(t, c, 1)
	forgetRook(t, c)
	existingSingleCopyCluster(t, c)
	if _, set := continueUpdates(t, c); set {
		t.Fatal("the CephCluster of before has continueUpgradeAfterChecksEvenIfNotHealthy already")
	}

	syncRookWith(t, c, rookConfig(nil, nil))

	if on, set := continueUpdates(t, c); !on || !set {
		t.Errorf("continueUpgradeAfterChecksEvenIfNotHealthy %t (set %t), want true on the CephCluster of before", on, set)
	}
	if !ownsContinue(t, c, ownedFieldManager) {
		t.Errorf("field managers %v: want %s to own it", managers(getCephCluster(t, c)), ownedFieldManager)
	}
}

// A pool with more than one copy (an admin's: k4all's pools are
// create-only), or without a replicated size (erasure-coded), takes k4all's
// true away: Rook's ok-to-stop protects those copies again.
func TestRookHook_DropsItsContinueWhenAPoolHasCopies(t *testing.T) {
	c := rookEnvtest(t)
	rookNodes(t, c, 1)
	forgetRook(t, c)
	syncRookWith(t, c, rookConfig(nil, nil))
	if on, _ := continueUpdates(t, c); !on {
		t.Fatal("continueUpgradeAfterChecksEvenIfNotHealthy not true on a fresh single node")
	}

	ec := newObject(cephAPIVersion, cephBlockPoolKind, rookNamespace, "ec-pool")
	ec.Object["spec"] = map[string]interface{}{
		"failureDomain": "osd",
		"erasureCoded":  map[string]interface{}{"dataChunks": int64(2), "codingChunks": int64(1)},
	}
	if err := c.Create(context.Background(), ec, client.FieldOwner("cairn")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), ec) })
	syncRookWith(t, c, rookConfig(nil, nil))
	if on, set := continueUpdates(t, c); set {
		t.Errorf("with an erasure-coded pool: continueUpgradeAfterChecksEvenIfNotHealthy still set (%t)", on)
	}

	deleteObject(t, c, ec)
	isGone(t, c, ec)
	syncRookWith(t, c, rookConfig(nil, nil))
	if on, _ := continueUpdates(t, c); !on {
		t.Fatal("the erasure-coded pool gone: continueUpgradeAfterChecksEvenIfNotHealthy not true again")
	}

	// A data pool of cephfs with 2 copies, and back to one.
	fs := getObject(t, c, cephAPIVersion, cephFilesystemKind, rookNamespace, cephFSName)
	for _, size := range []int{2, 1} {
		patch := fmt.Sprintf(`[{"op":"replace","path":"/spec/dataPools/0/replicated/size","value":%d}]`, size)
		if err := c.Patch(context.Background(), fs, client.RawPatch(types.JSONPatchType, []byte(patch)),
			client.FieldOwner("cairn")); err != nil {
			t.Fatal(err)
		}
		syncRookWith(t, c, rookConfig(nil, nil))
		if on, set := continueUpdates(t, c); set != (size == 1) {
			t.Errorf("cephfs data pool of %d copies: continueUpgradeAfterChecksEvenIfNotHealthy %t (set %t)", size, on, set)
		}
	}

	setPoolSize(t, c, cephPoolName, 3)
	syncRookWith(t, c, rookConfig(nil, nil))
	if on, set := continueUpdates(t, c); set {
		t.Errorf("vm-pool of 3 copies: continueUpgradeAfterChecksEvenIfNotHealthy still set (%t)", on)
	}
	if ownsContinue(t, c, ownedFieldManager) {
		t.Errorf("vm-pool of 3 copies: %s still owns it", ownedFieldManager)
	}
}

// A true set by hand (the way out of #125 before the fix) stays: k4all
// shares it while every pool keeps one copy, and leaves it to its admin once
// a pool has more.
func TestRookHook_KeepsAContinueSetByHand(t *testing.T) {
	c := rookEnvtest(t)
	rookNodes(t, c, 1)
	forgetRook(t, c)
	existingSingleCopyCluster(t, c)
	setContinue(t, c, true, "kubectl-patch")

	syncRookWith(t, c, rookConfig(nil, nil))
	if on, _ := continueUpdates(t, c); !on {
		t.Fatal("the true set by hand is gone")
	}
	if !ownsContinue(t, c, ownedFieldManager) || !ownsContinue(t, c, "kubectl-patch") {
		t.Errorf("field managers %v: want %s and kubectl-patch to own it both", managers(getCephCluster(t, c)), ownedFieldManager)
	}

	setPoolSize(t, c, cephPoolName, 3)
	syncRookWith(t, c, rookConfig(nil, nil))
	if on, set := continueUpdates(t, c); !on || !set {
		t.Errorf("vm-pool of 3 copies: the true set by hand is now %t (set %t)", on, set)
	}
	if ownsContinue(t, c, ownedFieldManager) {
		t.Errorf("vm-pool of 3 copies: %s still owns the admin's true", ownedFieldManager)
	}
}

// While every pool keeps one copy k4all owns the field: a false set from a
// console is put back to true, or Rook would stall again (#125).
func TestRookHook_PutsBackContinueOnASingleCopy(t *testing.T) {
	c := rookEnvtest(t)
	rookNodes(t, c, 1)
	forgetRook(t, c)
	syncRookWith(t, c, rookConfig(nil, nil))
	setContinue(t, c, false, "Headlamp")

	syncRookWith(t, c, rookConfig(nil, nil))

	if on, _ := continueUpdates(t, c); !on {
		t.Error("the false set from a console stays on pools of one copy, want true back")
	}
}

// A CephCluster k4all found is its admin's: nothing is set on it, one copy
// or not.
func TestRookHook_LeavesTheOSDUpdateChecksOfAFoundCephCluster(t *testing.T) {
	c := rookEnvtest(t)
	rookNodes(t, c, 1)
	forgetRook(t, c)
	byHand := cephClusterObject(rookPlan{Mons: 1, Mgrs: 1, PoolSize: 1}, RookSettings{}, rookSpec.Image)
	if err := c.Create(context.Background(), byHand, client.FieldOwner("kubectl-client-side-apply")); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(context.Background(), cephBlockPoolObject(rookPlan{PoolSize: 1}),
		client.FieldOwner("kubectl-client-side-apply")); err != nil {
		t.Fatal(err)
	}

	syncRookWith(t, c, rookConfig(nil, nil))

	if on, set := continueUpdates(t, c); set {
		t.Errorf("continueUpgradeAfterChecksEvenIfNotHealthy set (%t) on a CephCluster k4all found", on)
	}
}

// The pools of each Rook kind, and whether each keeps one copy. An object
// store on shared pools (CephBlockPools) makes none of its own, also with
// the empty specs Rook's own writes leave.
func TestPoolSpecsKeepOneCopy(t *testing.T) {
	pool := func(size int64) map[string]interface{} {
		return map[string]interface{}{"replicated": map[string]interface{}{"size": size}}
	}
	ec := map[string]interface{}{"erasureCoded": map[string]interface{}{"dataChunks": int64(2), "codingChunks": int64(1)}}
	empty := map[string]interface{}{
		"replicated":   map[string]interface{}{"size": int64(0)},
		"erasureCoded": map[string]interface{}{"dataChunks": int64(0), "codingChunks": int64(0)},
	}
	type verdict struct{ one, isPool bool }
	for name, tc := range map[string]struct {
		kind string
		spec map[string]interface{}
		want []verdict
	}{
		"block pool of one copy":   {cephBlockPoolKind, pool(1), []verdict{{true, true}}},
		"block pool of 3 copies":   {cephBlockPoolKind, pool(3), []verdict{{false, true}}},
		"erasure-coded block pool": {cephBlockPoolKind, ec, []verdict{{false, true}}},
		"filesystem": {cephFilesystemKind, map[string]interface{}{
			"metadataPool": pool(1),
			"dataPools":    []interface{}{pool(1), ec},
		}, []verdict{{true, true}, {true, true}, {false, true}}},
		"object store": {cephObjectStoreKind, map[string]interface{}{"metadataPool": pool(1), "dataPool": pool(2)},
			[]verdict{{true, true}, {false, true}}},
		"object store on shared pools": {cephObjectStoreKind, map[string]interface{}{
			"sharedPools": map[string]interface{}{"metadataPoolName": "meta", "dataPoolName": "data"},
		}, nil},
		"object store on shared pools, empty specs": {cephObjectStoreKind, map[string]interface{}{
			"metadataPool": empty, "dataPool": empty,
		}, []verdict{{false, false}, {false, false}}},
		"object zone": {cephObjectZoneKind, map[string]interface{}{"metadataPool": pool(1), "dataPool": ec},
			[]verdict{{true, true}, {false, true}}},
	} {
		t.Run(name, func(t *testing.T) {
			obj := newObject(cephAPIVersion, tc.kind, rookNamespace, "x")
			obj.Object["spec"] = tc.spec
			var got []verdict
			for _, p := range readiness.CephPoolSpecs(obj) {
				one, isPool := readiness.KeepsOneCopy(p)
				got = append(got, verdict{one, isPool})
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("pools %v, want %v", got, tc.want)
			}
		})
	}
}
