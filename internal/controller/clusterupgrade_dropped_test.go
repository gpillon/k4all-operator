package controller

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"

	"github.com/gpillon/k4all-operator/internal/upgradegraph"
)

// The entries of the graph's clusterPatches that cannot be used are logged
// once per change of the list, not at every reconcile.
func TestClusterUpgrade_DroppedClusterPatchesAreLoggedOncePerChange(t *testing.T) {
	var lines []string
	ctx := logr.NewContext(context.Background(), funcr.New(func(_, args string) { lines = append(lines, args) }, funcr.Options{}))
	graphWith := func(clusterPatches ...interface{}) *upgradegraph.Graph {
		doc, _ := json.Marshal(map[string]interface{}{
			"releases": []map[string]interface{}{
				{"version": imageRelease, "kind": "minor", "minFrom": "v2.7.8", "kubernetes": "1.36.6", "crio": "1.36", "fedora": 45}},
			"clusterPatches": clusterPatches,
		})
		g, err := upgradegraph.Parse(doc)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	broken := map[string]interface{}{"version": clusterPatch}
	other := map[string]interface{}{"version": nextPatch, "imageRelease": "v2.9.9"}
	r := &ClusterUpgradeReconciler{}
	expect := func(n int, last string) {
		t.Helper()
		if len(lines) != n {
			t.Fatalf("%d log lines, want %d: %q", len(lines), n, lines)
		}
		if n > 0 && !strings.Contains(lines[n-1], last) {
			t.Errorf("last line %q, want it to name %q", lines[n-1], last)
		}
	}

	r.warnDropped(ctx, "https://example.com/graph.json", graphWith())
	expect(0, "")
	for i := 0; i < 3; i++ {
		r.warnDropped(ctx, "https://example.com/graph.json", graphWith(broken))
	}
	expect(1, "cluster patch "+clusterPatch+" has no imageRelease")
	if !strings.Contains(lines[0], "warning: ") || !strings.Contains(lines[0], "https://example.com/graph.json") {
		t.Errorf("line %q, want a warning that names the graph", lines[0])
	}
	// A graph that cannot be read now says nothing new.
	r.warnDropped(ctx, "https://example.com/graph.json", nil)
	expect(1, "")
	r.warnDropped(ctx, "https://example.com/graph.json", graphWith(broken, other))
	r.warnDropped(ctx, "https://example.com/graph.json", graphWith(broken, other))
	expect(2, "v2.9.9 is not in releases")
	r.warnDropped(ctx, "https://example.com/graph.json", graphWith())
	r.warnDropped(ctx, "https://example.com/graph.json", graphWith())
	expect(3, "all read again")
}
