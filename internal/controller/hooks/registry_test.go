package hooks

import (
	"strings"
	"testing"

	"github.com/go-logr/logr"
)

// A component has one hook. A second one would replace the first without a
// word, and what the first does would be missing on the clusters.
func TestRegistry_ASecondHookForAComponentIsRefused(t *testing.T) {
	r := NewRegistry(nil, logr.Discard())
	r.Register("new", BaseHook{})
	for _, name := range []string{"new", "cilium"} {
		func() {
			defer func() {
				if said, _ := recover().(string); !strings.Contains(said, "component "+name+" has a hook") {
					t.Errorf("a second hook for %s: %q", name, said)
				}
			}()
			r.Register(name, BaseHook{})
		}()
	}
	if _, ok := r.Get("cilium").(*CiliumHook); !ok {
		t.Error("cilium lost its hook")
	}
}
