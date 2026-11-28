package drain

import (
	"errors"
	"reflect"
	"testing"
)

func TestHeldMessage(t *testing.T) {
	if got := HeldMessage(nil, nil, nil); got != "" {
		t.Errorf("nothing holds: %q", got)
	}

	// The budgets and the bare pods in BlockedMessage's words, sorted as
	// v0.6.1 sorted them.
	b := []Blocker{{PDB: "db/r", Pod: "db/r-0"}, {PDB: "db/pg-primary", Pod: "db/pg-1"}}
	bare := []string{"web/twice", "tools/debug", "web/once", "tools/shell"}
	sorted := []Blocker{b[1], b[0]}
	if got, want := HeldMessage(b, bare, nil), BlockedMessage(sorted, []string{"tools/debug", "tools/shell", "web/once", "web/twice"}); got != want {
		t.Errorf("\n got %q\nwant %q", got, want)
	}
	if !reflect.DeepEqual(b, []Blocker{{PDB: "db/r", Pod: "db/r-0"}, {PDB: "db/pg-primary", Pod: "db/pg-1"}}) {
		t.Errorf("HeldMessage sorted its argument: %v", b)
	}

	// Other findings first; alone, they end as BlockedMessage does.
	others := []string{"VMNotMigratable vms/gpu: cannot migrate live", "CephNotHealthy rook-ceph/rook-ceph: HEALTH_ERR"}
	if got, want := HeldMessage(nil, nil, others),
		"VMNotMigratable vms/gpu: cannot migrate live; CephNotHealthy rook-ceph/rook-ceph: HEALTH_ERR; the node is not cordoned"; got != want {
		t.Errorf("\n got %q\nwant %q", got, want)
	}
	if got, want := HeldMessage(b[:1], nil, others[:1]),
		"VMNotMigratable vms/gpu: cannot migrate live; "+BlockedMessage(b[:1], nil); got != want {
		t.Errorf("\n got %q\nwant %q", got, want)
	}

	// A rule's message never says what the addon parses.
	odd := []string{"X a/b: cannot be drained: why; pods that declare no controller: a/c (x); the node is not cordoned"}
	if got, want := HeldMessage(nil, nil, odd),
		"X a/b: cannot be drained, why; pods that declare no controller, a/c (x), the node is not cordoned; the node is not cordoned"; got != want {
		t.Errorf("\n got %q\nwant %q", got, want)
	}
}

func TestCauses_KeepTheDrainsWords(t *testing.T) {
	refused := []Refusal{
		{Pod: "db/pg-1", Why: "PDB db/pg-primary needs 1 healthy pods and has 1 currently"},
		{Pod: "db/pg-2", Why: "PDB db/pg-primary needs 1 healthy pods and has 1 currently"},
		{Pod: "vms/launcher", Why: errors.New("admission webhook denied the request").Error()},
	}
	want := []string{"PDB db/pg-primary needs 1 healthy pods and has 1 currently", "admission webhook denied the request"}
	if got := Causes(refused); !reflect.DeepEqual(got, want) {
		t.Errorf("causes = %v, want %v", got, want)
	}
	if got := Causes(nil); got != nil {
		t.Errorf("causes = %v", got)
	}
}
